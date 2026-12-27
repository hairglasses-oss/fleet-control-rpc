package api

import (
	"net/http"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func (s *Server) handleSpend(w http.ResponseWriter, r *http.Request) {
	rawHid := r.PathValue("hid")
	hid := s.canonicalHostHid(r.Context(), rawHid)
	if !s.authHost(w, r, hid) {
		return
	}
	var report accounting.Report
	if !decodeBody(w, r, &report) {
		return
	}
	if _, err := accounting.Project(report.Binding, report.Native); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := s.Store.RecordProviderSpend(r.Context(), hid, report, s.now()); err != nil {
		s.storeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	m, err := s.Store.AccountingMetrics(r.Context(), s.now())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	m.Rejections = s.rej.snapshot()
	m.HostAuthDenials = s.authDeny.snapshot()
	m.HeartbeatOutcomes = s.recon.totals()
	m.DuplicatePlacements = len(s.units.duplicates(s.now()))
	m.DuplicatePlacementsDetected = s.units.detectedTotal()
	m.GenerationChanges = s.gens.totals()
	if m.SessionsPastDeadline, err = s.pastDeadline(r.Context(), s.now()); err != nil {
		s.storeErr(w, err)
		return
	}
	m.DeadlineStops = s.dlStops.snapshot()
	if m.Hosts, err = s.hostCounts(r.Context(), s.now()); err != nil {
		s.storeErr(w, err)
		return
	}
	if s.RelayPolls != nil {
		m.RelayPolls = s.RelayPolls.Snapshot()
	}
	if ns, ok := s.Store.(model.NoticeStore); ok {
		if m.Notices, err = ns.NoticeCounts(r.Context(), s.now().Add(-accounting.NoticeGaugeWindow)); err != nil {
			s.storeErr(w, err)
			return
		}
		if m.Notices == nil {
			m.Notices = map[[2]string]int64{}
		}
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	if err := accounting.WritePrometheus(w, m); err != nil {
		s.logf("metrics write: %v", err)
	}
}

func (s *Server) handleMetricSessions(w http.ResponseWriter, r *http.Request) {
	m, err := s.Store.AccountingMetrics(r.Context(), s.now())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"schema": "fleet.metric-sessions.v1", "session_slots": m.Sessions, "omitted": m.SessionsOmitted})
}
