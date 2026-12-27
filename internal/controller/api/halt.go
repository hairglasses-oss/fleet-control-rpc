package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// Halter is implemented by a Store that keeps the fleet HALT. It is
// optional: with a Store that lacks it the /v1/halt routes answer 501 and
// /v1/run is not gated.
type Halter interface {
	HaltState(ctx context.Context) (*model.HaltRecord, error)
	RaiseHalt(ctx context.Context, rec model.HaltRecord) error
	ClearHalt(ctx context.Context, by string, at time.Time) (bool, error)
}

// SchemaHalt is the GET/POST/DELETE /v1/halt reply schema.
const SchemaHalt = "fleet.halt.v1"

const (
	minHaltTTL = 60
	maxHaltTTL = 86400
)

type haltBody struct {
	Reason string `json:"reason"`
	TTLS   *int   `json:"ttl_s"`
}

// haltDoc is the reply. While a HALT is in force its record is inline; once
// it is cleared or has expired, halted is false and the record moves to last.
type haltDoc struct {
	Schema     string            `json:"schema"`
	Halted     bool              `json:"halted"`
	Reason     string            `json:"reason,omitempty"`
	RaisedBy   string            `json:"raised_by,omitempty"`
	RaisedAt   *time.Time        `json:"raised_at,omitempty"`
	ExpiresAt  *time.Time        `json:"expires_at,omitempty"`
	RemainingS *int64            `json:"remaining_s,omitempty"`
	Last       *model.HaltRecord `json:"last,omitempty"`
	Cleared    *bool             `json:"cleared,omitempty"`
	// FleetSteer is the harness HALT file on the controller host
	// (bin/hg-fleet-halt). /v1/run honours it too; only a person at a TTY
	// clears it (hg-fleet-halt clear), never DELETE /v1/halt.
	FleetSteer *steerHalt `json:"fleet_steer_halt,omitempty"`
	// PlacementsRefused is true while either HALT stops POST /v1/run, or
	// while either state cannot be read.
	PlacementsRefused bool   `json:"placements_refused"`
	Note              string `json:"note"`
}

// steerHalt is the fleet-steer HALT file as the controller reads it.
type steerHalt struct {
	Path   string `json:"path"`
	State  string `json:"state"` // clear | halted | unknown
	Reason string `json:"reason,omitempty"`
	At     string `json:"at,omitempty"`
	By     string `json:"by,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// readSteerHalt reads the harness HALT file (JSON {reason, at, by}). Absent is
// clear; any other read failure is unknown. A file that exists but does not
// parse is still halted: the file's existence is the HALT.
func readSteerHalt(path string) *steerHalt {
	if path == "" {
		return nil
	}
	v := &steerHalt{Path: path}
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		v.State = "clear"
		return v
	}
	if err != nil {
		v.State, v.Detail = "unknown", err.Error()
		return v
	}
	defer f.Close()
	v.State = "halted"
	b, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		v.Detail = "unreadable body: " + err.Error()
		return v
	}
	var body struct{ Reason, At, By string }
	if json.Unmarshal(b, &body) != nil {
		v.Detail = "body is not JSON"
		return v
	}
	trim := func(s string, n int) string {
		if r := []rune(s); len(r) > n {
			return string(r[:n])
		}
		return s
	}
	v.Reason, v.At, v.By = trim(body.Reason, 200), trim(body.At, 64), trim(body.By, 120)
	return v
}

// steerView adds the fleet-steer HALT to a reply and sets PlacementsRefused.
func (s *Server) steerView(d *haltDoc) {
	d.FleetSteer = readSteerHalt(s.FleetSteerHaltFile)
	d.PlacementsRefused = d.Halted || (d.FleetSteer != nil && d.FleetSteer.State != "clear")
}

const haltNote = "HALT stops new placements (POST /v1/run) only; running work, heartbeats, drains and reads are untouched; it ends at expires_at without a timer"

func haltView(rec *model.HaltRecord, now time.Time) haltDoc {
	d := haltDoc{Schema: SchemaHalt, Note: haltNote}
	if !rec.Active(now) {
		d.Last = rec
		return d
	}
	raised, expires := rec.RaisedAt, rec.ExpiresAt
	rem := int64(expires.Sub(now) / time.Second)
	d.Halted, d.Reason, d.RaisedBy = true, rec.Reason, rec.RaisedBy
	d.RaisedAt, d.ExpiresAt, d.RemainingS = &raised, &expires, &rem
	return d
}

func (s *Server) halter(w http.ResponseWriter) (Halter, bool) {
	h, ok := s.Store.(Halter)
	if !ok {
		writeErr(w, http.StatusNotImplemented, "this store keeps no fleet HALT")
	}
	return h, ok
}

func (s *Server) handleHaltGet(w http.ResponseWriter, r *http.Request) {
	h, ok := s.halter(w)
	if !ok {
		return
	}
	rec, err := h.HaltState(r.Context())
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "HALT state unknown")
		return
	}
	d := haltView(rec, s.now())
	s.steerView(&d)
	writeJSON(w, http.StatusOK, d)
}

// handleHaltRaise admits the same callers as drain (authOperator).
func (s *Server) handleHaltRaise(w http.ResponseWriter, r *http.Request) {
	node, ok := s.authOperator(w, r)
	if !ok {
		return
	}
	h, ok := s.halter(w)
	if !ok {
		return
	}
	var body haltBody
	if !decodeBody(w, r, &body) {
		return
	}
	if !validDrainReason(body.Reason) {
		writeErr(w, http.StatusBadRequest, "reason is required, at most 200 characters, no control characters")
		return
	}
	if body.TTLS == nil || *body.TTLS < minHaltTTL || *body.TTLS > maxHaltTTL {
		writeErr(w, http.StatusBadRequest, "ttl_s is required, 60 to 86400")
		return
	}
	now := s.now().UTC()
	rec := model.HaltRecord{
		Reason: body.Reason, RaisedBy: node.Name, RaisedAt: now,
		ExpiresAt: now.Add(time.Duration(*body.TTLS) * time.Second),
	}
	if err := h.RaiseHalt(r.Context(), rec); err != nil {
		s.storeErr(w, err)
		return
	}
	s.logf("fleet HALT raised by %s for %ds: %s", node.Name, *body.TTLS, body.Reason)
	d := haltView(&rec, now)
	s.steerView(&d)
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) handleHaltClear(w http.ResponseWriter, r *http.Request) {
	node, ok := s.authOperator(w, r)
	if !ok {
		return
	}
	h, ok := s.halter(w)
	if !ok {
		return
	}
	now := s.now().UTC()
	was, err := h.ClearHalt(r.Context(), node.Name, now)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	rec, err := h.HaltState(r.Context())
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "HALT state unknown")
		return
	}
	if was {
		s.logf("fleet HALT cleared by %s", node.Name)
	}
	d := haltView(rec, now)
	d.Cleared = &was
	s.steerView(&d)
	writeJSON(w, http.StatusOK, d)
}

// haltRefusal is the /v1/run gate: a non-empty message means answer 503 and
// place nothing. A store that cannot answer is a refusal (cannot determine,
// must deny).
func (s *Server) haltRefusal(ctx context.Context, now time.Time) string {
	if st := readSteerHalt(s.FleetSteerHaltFile); st != nil {
		switch st.State {
		case "halted":
			why := st.Reason
			if why == "" {
				why = st.Detail
			}
			return "HALTED by fleet-steer HALT file " + st.Path + ": " + why
		case "unknown":
			return "HALT state unknown: fleet-steer HALT file " + st.Path + ": " + st.Detail
		}
	}
	h, ok := s.Store.(Halter)
	if !ok {
		return ""
	}
	rec, err := h.HaltState(ctx)
	if err != nil {
		return "HALT state unknown"
	}
	if rec.Active(now) {
		return "HALTED: " + rec.Reason + " (until " + rec.ExpiresAt.UTC().Format(time.RFC3339) + ")"
	}
	return ""
}

// fillLiveSessions sets each snapshot's LiveSessions from its last fresh
// session list. A stale or unreadable list leaves it nil (unknown is not
// a rejection).
func (s *Server) fillLiveSessions(ctx context.Context, snaps []model.HostSnapshot, now time.Time) {
	for i := range snaps {
		rows, stale, err := s.Store.Sessions(ctx, snaps[i].Host.Hid, now)
		if err != nil || stale {
			continue
		}
		n := len(rows)
		snaps[i].LiveSessions = &n
	}
}
