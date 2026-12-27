package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// Maintainer is implemented by a Store that keeps maintenance windows.
// Optional: with a Store that lacks it the /v1/maintenance routes answer 501
// and placement sees no windows.
type Maintainer interface {
	AddMaintenance(ctx context.Context, m model.MaintenanceWindow) error
	OpenMaintenance(ctx context.Context) ([]model.MaintenanceWindow, error)
	MaintenanceWindows(ctx context.Context, since time.Time) ([]model.MaintenanceWindow, error)
	Maintenance(ctx context.Context, id string) (model.MaintenanceWindow, error)
	CancelMaintenance(ctx context.Context, id, by string, now time.Time) error
	MarkMaintenanceDrained(ctx context.Context, id string, at time.Time, owned bool) error
	ReleaseMaintenance(ctx context.Context, id string, at time.Time, note string) error
}

// SchemaMaintenance is the schema of a maintenance window document and of the
// list; SchemaMaintenanceList wraps the list.
const (
	SchemaMaintenance     = "fleet.maintenance.v1"
	SchemaMaintenanceList = "fleet.maintenance.list.v1"
	// maintenanceListBack is how long a released window stays on the list.
	maintenanceListBack = 24 * time.Hour
)

type maintenanceBody struct {
	Hid        string `json:"hid"`
	Start      string `json:"start"`
	End        string `json:"end"`
	Reason     string `json:"reason"`
	DrainLeadS *int   `json:"drain_lead_s"`
	Notify     *bool  `json:"notify"`
}

type maintenanceView struct {
	Schema string `json:"schema"`
	model.MaintenanceWindow
	State      string    `json:"state"`
	DrainAt    time.Time `json:"drain_at"`
	BlocksFrom time.Time `json:"blocks_from"`
	Blocking   bool      `json:"blocking"`
}

func maintView(m model.MaintenanceWindow, now time.Time) maintenanceView {
	return maintenanceView{
		Schema: SchemaMaintenance, MaintenanceWindow: m, State: m.State(now),
		DrainAt: m.DrainAt().UTC(), BlocksFrom: m.Start.Add(-model.MaintenanceHorizon).UTC(),
		Blocking: m.Blocks(now),
	}
}

type maintenanceList struct {
	Schema      string            `json:"schema"`
	GeneratedAt time.Time         `json:"generated_at"`
	HorizonH    float64           `json:"horizon_h"`
	Windows     []maintenanceView `json:"windows"`
	Note        string            `json:"note"`
}

const maintenanceNote = "a window refuses placements on its host from blocks_from (start minus the 12h30m scope runtime backstop) to end; " +
	"the controller drains the host at drain_at and returns it to active at end only when it drained an active host and the host is still draining for this window"

func (s *Server) maintainer(w http.ResponseWriter) (Maintainer, bool) {
	mt, ok := s.Store.(Maintainer)
	if !ok {
		writeErr(w, http.StatusNotImplemented, "store keeps no maintenance windows")
	}
	return mt, ok
}

// handleMaintenanceAdd books a window: POST /v1/maintenance.
func (s *Server) handleMaintenanceAdd(w http.ResponseWriter, r *http.Request) {
	node, ok := s.authOperator(w, r)
	if !ok {
		return
	}
	mt, ok := s.maintainer(w)
	if !ok {
		return
	}
	var body maintenanceBody
	if !decodeBody(w, r, &body) {
		return
	}
	now := s.now()
	h, err := s.Store.Host(r.Context(), body.Hid)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	start, err1 := time.Parse(time.RFC3339, body.Start)
	end, err2 := time.Parse(time.RFC3339, body.End)
	reason := strings.TrimSpace(body.Reason)
	lead := int(model.DefaultMaintenanceDrainLead / time.Second)
	if body.DrainLeadS != nil {
		lead = *body.DrainLeadS
	}
	switch {
	case err1 != nil || err2 != nil:
		writeErr(w, http.StatusBadRequest, "start and end must be RFC 3339 times")
		return
	case start.Before(now.Add(-model.MaintenanceStartSlack)):
		writeErr(w, http.StatusBadRequest, "start is in the past")
		return
	case start.After(now.Add(model.MaxMaintenanceAhead)):
		writeErr(w, http.StatusBadRequest, "start is more than 30 days ahead")
		return
	case !end.After(start):
		writeErr(w, http.StatusBadRequest, "end must be after start")
		return
	case end.Sub(start) > model.MaxMaintenanceLength:
		writeErr(w, http.StatusBadRequest, "a window is at most 7 days long")
		return
	case !validDrainReason(reason):
		writeErr(w, http.StatusBadRequest, "reason is required, at most 200 characters, no control characters")
		return
	case lead < 0 || time.Duration(lead)*time.Second > model.MaxMaintenanceDrainLead:
		writeErr(w, http.StatusBadRequest, "drain_lead_s must be 0..86400")
		return
	}
	m := model.MaintenanceWindow{
		ID: "mw-" + NewPlacementID(now, s.rnd()), Hid: h.Hid, Start: start.UTC(), End: end.UTC(), Reason: reason,
		DrainLeadS: lead, Notify: body.Notify == nil || *body.Notify, CreatedBy: node.Name, CreatedAt: now.UTC(),
	}
	if err := mt.AddMaintenance(r.Context(), m); err != nil {
		if errors.Is(err, model.ErrConflict) {
			writeErr(w, http.StatusConflict, err.Error()) // the overlapping window or the open cap; no remote text
			return
		}
		s.storeErr(w, err)
		return
	}
	s.logf("maintenance %s: booked on %s by node %s, %s to %s (drain lead %ds)", m.ID, m.Hid, node.Name,
		m.Start.Format(time.RFC3339), m.End.Format(time.RFC3339), m.DrainLeadS)
	writeJSON(w, http.StatusCreated, maintView(m, now))
}

// handleMaintenanceList answers GET /v1/maintenance: open windows and those
// released in the last 24 h, by start. It reads only.
func (s *Server) handleMaintenanceList(w http.ResponseWriter, r *http.Request) {
	if bad := unknownParam(r); bad != "" {
		writeErr(w, http.StatusBadRequest, bad)
		return
	}
	mt, ok := s.maintainer(w)
	if !ok {
		return
	}
	now := s.now()
	ws, err := mt.MaintenanceWindows(r.Context(), now.Add(-maintenanceListBack))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	doc := maintenanceList{
		Schema: SchemaMaintenanceList, GeneratedAt: now.UTC(), HorizonH: model.MaintenanceHorizon.Hours(),
		Windows: []maintenanceView{}, Note: maintenanceNote,
	}
	for _, m := range ws {
		doc.Windows = append(doc.Windows, maintView(m, now))
	}
	writeJSON(w, http.StatusOK, doc)
}

// handleMaintenanceGet answers GET /v1/maintenance/{id}.
func (s *Server) handleMaintenanceGet(w http.ResponseWriter, r *http.Request) {
	mt, ok := s.maintainer(w)
	if !ok {
		return
	}
	m, err := mt.Maintenance(r.Context(), r.PathValue("id"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, maintView(m, s.now()))
}

// handleMaintenanceCancel cancels a window: DELETE /v1/maintenance/{id}. A
// drain the window made is released on the next tick.
func (s *Server) handleMaintenanceCancel(w http.ResponseWriter, r *http.Request) {
	node, ok := s.authOperator(w, r)
	if !ok {
		return
	}
	mt, ok := s.maintainer(w)
	if !ok {
		return
	}
	id := r.PathValue("id")
	now := s.now()
	if err := mt.CancelMaintenance(r.Context(), id, node.Name, now); err != nil {
		s.storeErr(w, err)
		return
	}
	m, err := mt.Maintenance(r.Context(), id)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	s.logf("maintenance %s: cancelled by node %s", id, node.Name)
	writeJSON(w, http.StatusOK, maintView(m, now))
}

// fillMaintenance sets each snapshot's Maintenance to the host's earliest open
// window that blocks a placement at now. A read failure is returned: placing
// on a host whose windows cannot be read could land work inside one.
func (s *Server) fillMaintenance(ctx context.Context, snaps []model.HostSnapshot, now time.Time) error {
	mt, ok := s.Store.(Maintainer)
	if !ok {
		return nil
	}
	ws, err := mt.OpenMaintenance(ctx)
	if err != nil {
		return err
	}
	for i := range snaps {
		for _, m := range ws { // by start, so the first blocking one is the earliest
			if m.Hid == snaps[i].Host.Hid && m.Blocks(now) {
				m := m
				snaps[i].Maintenance = &m
				break
			}
		}
	}
	return nil
}

// maintNotes remembers, per window, the last condition the tick logged, so a
// host that stays offline through its drain time is logged once, not on every
// tick.
type maintNotes struct {
	mu   sync.Mutex
	last map[string]string
}

func (n *maintNotes) once(id, note string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.last == nil {
		n.last = map[string]string{}
	}
	if n.last[id] == note {
		return false
	}
	n.last[id] = note
	return true
}

// MaintenanceTick is the controller tick hook for maintenance windows: it
// drains a window's host at drain time and releases the window when it ends
// or is cancelled. It changes host state only through SetHostDrain and
// SetHostState, the routes' own store calls, and never touches a running
// placement.
func (s *Server) MaintenanceTick(ctx context.Context) {
	mt, ok := s.Store.(Maintainer)
	if !ok {
		return
	}
	now := s.now()
	ws, err := mt.OpenMaintenance(ctx)
	if err != nil {
		s.logf("maintenance tick: %v", err)
		return
	}
	for _, m := range ws {
		if m.Over(now) {
			s.releaseMaintenance(ctx, mt, m, now)
		} else if m.DrainedAt == nil && !now.Before(m.DrainAt()) {
			s.drainForMaintenance(ctx, mt, m, now)
		}
	}
}

func (s *Server) drainForMaintenance(ctx context.Context, mt Maintainer, m model.MaintenanceWindow, now time.Time) {
	h, err := s.Store.Host(ctx, m.Hid)
	if err != nil {
		if s.maint.once(m.ID, "host-read") {
			s.logf("maintenance %s: read host %s: %v; retrying each tick", m.ID, m.Hid, err)
		}
		return
	}
	switch h.State {
	case model.HostActive:
		notify := m.Notify
		if err := s.Store.SetHostDrain(ctx, m.Hid, model.MaintenanceDrainReason(m), &notify, now); err != nil {
			if s.maint.once(m.ID, "drain-err") {
				s.logf("maintenance %s: drain %s: %v; retrying each tick", m.ID, m.Hid, err)
			}
			return
		}
		if err := mt.MarkMaintenanceDrained(ctx, m.ID, now, true); err != nil {
			s.logf("maintenance %s: record drain: %v", m.ID, err)
			return
		}
		s.logf("maintenance %s: drained %s for the window %s to %s (notify %v)", m.ID, m.Hid,
			m.Start.Format(time.RFC3339), m.End.Format(time.RFC3339), m.Notify)
	case model.HostDraining:
		// Someone else's drain: the window leaves it alone, now and at its end.
		if err := mt.MarkMaintenanceDrained(ctx, m.ID, now, false); err != nil {
			s.logf("maintenance %s: record drain: %v", m.ID, err)
			return
		}
		s.logf("maintenance %s: %s already draining (%s); the window will not undrain it", m.ID, m.Hid, h.StateReason)
	default:
		if s.maint.once(m.ID, "state-"+h.State) {
			s.logf("maintenance %s: %s is %s; it is drained if it turns active before the window ends", m.ID, m.Hid, h.State)
		}
	}
}

func (s *Server) releaseMaintenance(ctx context.Context, mt Maintainer, m model.MaintenanceWindow, now time.Time) {
	how := "ended"
	if m.CancelledAt != nil {
		how = "cancelled"
	}
	var note string
	switch {
	case m.DrainedAt == nil:
		note = how + " before any drain"
	case !m.DrainOwned:
		note = how + "; the host was already draining for another reason, left as is"
	default:
		h, err := s.Store.Host(ctx, m.Hid)
		if err != nil {
			if s.maint.once(m.ID, "release-read") {
				s.logf("maintenance %s: read host %s: %v; retrying each tick", m.ID, m.Hid, err)
			}
			return
		}
		switch {
		case h.State != model.HostDraining || h.StateReason != model.MaintenanceDrainReason(m):
			note = how + "; host is " + h.State + " (" + h.StateReason + "), not this window's drain, left as is"
		case h.VerifiedAt == nil:
			note = how + "; host has no verified receipt, left draining"
		default:
			if err := s.Store.SetHostState(ctx, m.Hid, model.HostActive, "maintenance "+m.ID+" "+how, now); err != nil {
				if s.maint.once(m.ID, "undrain-err") {
					s.logf("maintenance %s: undrain %s: %v; retrying each tick", m.ID, m.Hid, err)
				}
				return
			}
			note = how + "; host returned to active"
		}
	}
	if err := mt.ReleaseMaintenance(ctx, m.ID, now, note); err != nil {
		s.logf("maintenance %s: release: %v", m.ID, err)
		return
	}
	s.logf("maintenance %s: %s: %s", m.ID, m.Hid, note)
}
