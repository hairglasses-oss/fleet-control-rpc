package api

import (
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// maxDrainReason bounds the operator's reason, in characters.
const maxDrainReason = 200

// drainBody is the POST /v1/hosts/{hid}/drain body.
type drainBody struct {
	Reason string `json:"reason"`
	// Notify false drains without messaging the host's sessions. Absent keeps
	// today's behavior (notify) on a new drain and leaves the setting alone on a
	// host already draining; a non-boolean is a 400 (json decode).
	Notify *bool `json:"notify"`
}

// drainHostView is the /v1/hosts entry plus the two fields an operator needs
// after a state change. /v1/hosts itself is unchanged.
type drainHostView struct {
	hostView
	StateReason string    `json:"state_reason"`
	StateSince  time.Time `json:"state_since"`
}

type drainDoc struct {
	Schema      string          `json:"schema"`
	GeneratedAt time.Time       `json:"generated_at"`
	Hosts       []drainHostView `json:"hosts"`
}

// authOperator enforces the rule for the operator host routes: any tailnet
// node carrying tag:agent-host or tag:svc, not only the host itself. It writes
// the 403 and returns false otherwise.
func (s *Server) authOperator(w http.ResponseWriter, r *http.Request) (Node, bool) {
	node, _ := NodeFrom(r.Context())
	if node.HasTag("tag:"+model.TagAgentHost) || node.HasTag("tag:"+model.TagSvc) {
		return node, true
	}
	writeErr(w, http.StatusForbidden, "node "+node.Name+" may not change host state")
	return node, false
}

func validDrainReason(reason string) bool {
	if reason == "" || utf8.RuneCountInString(reason) > maxDrainReason {
		return false
	}
	for _, c := range reason {
		if unicode.IsControl(c) {
			return false
		}
	}
	return true
}

// quietFlag is &false for a host draining quietly, nil otherwise, so the field
// is omitted unless the drain is quiet.
func quietFlag(h model.Host) *bool {
	if h.State == model.HostDraining && h.QuietDrain {
		f := false
		return &f
	}
	return nil
}

// writeHostDoc answers 200 with the host as /v1/hosts renders it, plus the
// state reason and the time the state began.
func (s *Server) writeHostDoc(w http.ResponseWriter, r *http.Request, hid string) {
	ctx := r.Context()
	sn, err := s.Store.Snapshot(ctx, hid)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	now := s.now()
	v, err := s.buildHostView(ctx, sn, now)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, drainDoc{
		Schema: model.SchemaHosts, GeneratedAt: now.UTC(),
		Hosts: []drainHostView{{hostView: v, StateReason: sn.Host.StateReason, StateSince: sn.Host.StateSince}},
	})
}

// handleDrain puts a host into state draining: no new placements land there.
// Running work, sessions and units are untouched; the drain notifier tells the
// host's sessions on its next tick. Draining a host that is already draining
// changes neither state_since nor the reason (so nobody is notified twice).
// "notify": false drains without messaging the sessions (default true). On a
// host already draining the notify setting is kept unless the body carries
// "notify" explicitly, in which case it is replaced; the notifier's record of
// who was told is untouched, so turning notify back on after sessions were told
// tells only the sessions not yet told.
func (s *Server) handleDrain(w http.ResponseWriter, r *http.Request) {
	node, ok := s.authOperator(w, r)
	if !ok {
		return
	}
	hid := s.canonicalHostHid(r.Context(), r.PathValue("hid"))
	h, err := s.Store.Host(r.Context(), hid)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	var body drainBody
	if !decodeBody(w, r, &body) {
		return
	}
	reason := strings.TrimSpace(body.Reason)
	if !validDrainReason(reason) {
		writeErr(w, http.StatusBadRequest, "reason is required, at most 200 characters, no control characters")
		return
	}
	// Only an active host can be drained. offline, mobile and unverified are
	// set and cleared by their own signals (MarkOffline flips a draining host
	// to offline; a heartbeat returns a verified host to active; a probe
	// reading host=alwayson for store.MobileClearAfter lifts mobile), so a drain
	// written over them would answer 200 and be undone on the next tick.
	if h.State != model.HostDraining && h.State != model.HostActive {
		writeErr(w, http.StatusConflict, "host is "+h.State+", not active; only an active host can be drained")
		return
	}
	if h.State != model.HostDraining || body.Notify != nil {
		if err := s.Store.SetHostDrain(r.Context(), hid, reason, body.Notify, s.now()); err != nil {
			s.storeErr(w, err)
			return
		}
		s.logf("drain %s: requested by node %s (was %s, notify %s)", hid, node.Name, h.State, notifyWord(body.Notify))
	}
	s.writeHostDoc(w, r, hid)
}

// handleUndrain returns a draining host to active, only when it carries a
// verification record. Anything else is a 409: a host that is not draining
// (including mobile and offline, which clear on their own signals) is left alone.
func (s *Server) handleUndrain(w http.ResponseWriter, r *http.Request) {
	node, ok := s.authOperator(w, r)
	if !ok {
		return
	}
	hid := s.canonicalHostHid(r.Context(), r.PathValue("hid"))
	h, err := s.Store.Host(r.Context(), hid)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	switch {
	case h.State != model.HostDraining:
		writeErr(w, http.StatusConflict, "host is "+h.State+", not draining")
		return
	case h.VerifiedAt == nil:
		writeErr(w, http.StatusConflict, "host has no verified receipt")
		return
	}
	if err := s.Store.SetHostState(r.Context(), hid, model.HostActive, "undrained by "+node.Name, s.now()); err != nil {
		s.storeErr(w, err)
		return
	}
	s.logf("undrain %s: requested by node %s", hid, node.Name)
	s.writeHostDoc(w, r, hid)
}

func notifyWord(n *bool) string {
	switch {
	case n == nil:
		return "default"
	case *n:
		return "true"
	}
	return "false"
}
