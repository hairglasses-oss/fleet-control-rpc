package api

import (
	"net/http"
	"strconv"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// SchemaNotices is GET /v1/notices (delivery ledger).
const SchemaNotices = "fleet.notices.v1"

// noticesMaxWindow and noticesMaxLimit bound one read.
const (
	noticesMaxWindow = 7 * 24 * time.Hour
	noticesMaxLimit  = 500
)

// handleNotices lists the controller's drain and completion notices, newest
// first, with each row's weakest proven state. ?window= (Go duration, default
// 24h, at most 7d) and ?limit= (default 100, at most 500). A store without
// the ledger answers 501.
func (s *Server) handleNotices(w http.ResponseWriter, r *http.Request) {
	ns, ok := s.Store.(model.NoticeStore)
	if !ok {
		writeErr(w, http.StatusNotImplemented, "this controller's store keeps no notice ledger")
		return
	}
	window := 24 * time.Hour
	if v := r.URL.Query().Get("window"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 || d > noticesMaxWindow {
			writeErr(w, 400, "window must be a positive Go duration up to 168h")
			return
		}
		window = d
	}
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 || n > noticesMaxLimit {
			writeErr(w, 400, "limit must be 1..500")
			return
		}
		limit = n
	}
	now := s.now()
	rows, err := ns.Notices(r.Context(), now.Add(-window), limit)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if rows == nil {
		rows = []model.Notice{}
	}
	counts := map[string]int{}
	for _, st := range model.NoticeStates {
		counts[st] = 0
	}
	for _, n := range rows {
		counts[n.State]++
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"schema": SchemaNotices, "generated_at": now.UTC(), "window_s": int64(window / time.Second),
		"note":   "queued is the most a send proves; receiver_reported carries the receiving session's own peer_message_status text verbatim",
		"counts": counts, "notices": rows,
	})
}
