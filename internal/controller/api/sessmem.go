package api

import (
	"context"
	"math"
	"net/http"
	"sort"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

// GET /v1/sessions/memory: the measured memory of agent sessions
// across the fleet, from the per-host samples the store keeps
// (internal/controller/store/sessmem.go, internal/probe/sessmem.go), and the
// seat size those measurements suggest.

// SessMemReader is implemented by a store that keeps per-session memory samples.
type SessMemReader interface {
	SessMemSamples(ctx context.Context, since time.Time) ([]model.SessMemSample, error)
}

// SchemaSessionMemory names the document shape.
const SchemaSessionMemory = "fleet.session-memory.v1"

const (
	sessMemDefaultWindow = 7 * 24 * time.Hour
	sessMemMaxWindow     = 14 * 24 * time.Hour
	// sessMemSeatFactor is the headroom over the measured p95 in the advisory
	// seat size; the seat formula itself is unchanged (probe.DefaultSeatBytes).
	sessMemSeatFactor = 1.5
	sessMemNote       = "each observation is one session's process-tree memory (Pss, or RSS where basis is rss) in one 5-minute sample, so percentiles are time-weighted over live sessions; a host lists at most its 64 largest sessions per tool, which biases percentiles upward; seat.suggested_gib = ceil(p95 x 1.5) and is advisory: placement still uses probe.DefaultSeatBytes"
)

type sessMemStats struct {
	Tool         string `json:"tool"`
	Samples      int    `json:"samples"`
	Observations int    `json:"observations"`
	Hosts        int    `json:"hosts"`
	P50MiB       *int   `json:"p50_mib"`
	P95MiB       *int   `json:"p95_mib"`
	P99MiB       *int   `json:"p99_mib"`
	MaxMiB       *int   `json:"max_mib"`
}

type sessMemHost struct {
	Hid      string         `json:"hid"`
	LatestAt time.Time      `json:"latest_at"`
	Basis    string         `json:"basis"`
	Sessions map[string]int `json:"sessions"`
}

type sessMemSeat struct {
	CurrentGiB   float64  `json:"current_gib"`
	P95MiB       *int     `json:"p95_mib"`
	SuggestedGiB *int     `json:"suggested_gib"`
	HeadroomX    *float64 `json:"headroom_x"` // current seat / p95
}

type sessMemDoc struct {
	Schema      string         `json:"schema"`
	GeneratedAt time.Time      `json:"generated_at"`
	WindowS     int64          `json:"window_s"`
	BasisMixed  bool           `json:"basis_mixed"`
	All         sessMemStats   `json:"all"`
	Tools       []sessMemStats `json:"tools"`
	Hosts       []sessMemHost  `json:"hosts"`
	Seat        sessMemSeat    `json:"seat"`
	Note        string         `json:"note"`
}

func (s *Server) handleSessionMemory(w http.ResponseWriter, r *http.Request) {
	if bad := unknownParam(r, "window", "hid", "tool"); bad != "" {
		writeErr(w, http.StatusBadRequest, bad)
		return
	}
	rd, ok := s.Store.(SessMemReader)
	if !ok {
		writeErr(w, http.StatusNotImplemented, "this store keeps no session memory samples")
		return
	}
	window := sessMemDefaultWindow
	if v := r.URL.Query().Get("window"); v != "" {
		d, err := parseWindow(v)
		if err != nil || d <= 0 || d > sessMemMaxWindow {
			writeErr(w, http.StatusBadRequest, "window must be a duration such as 24h or 7d, at most 14d")
			return
		}
		window = d
	}
	onlyHid, onlyTool := r.URL.Query().Get("hid"), r.URL.Query().Get("tool")
	if onlyTool != "" && !model.IsToolName(onlyTool) {
		writeErr(w, http.StatusBadRequest, "tool must be one of claude, codex, agy, cline")
		return
	}
	now := s.now().UTC()
	rows, err := rd.SessMemSamples(r.Context(), now.Add(-window))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	type acc struct {
		samples int
		hosts   map[string]bool
		vals    []int
	}
	per := map[string]*acc{}
	all := &acc{hosts: map[string]bool{}}
	hosts := map[string]*sessMemHost{}
	bases := map[string]bool{}
	for _, row := range rows {
		if onlyHid != "" && row.Hid != onlyHid {
			continue
		}
		h := hosts[row.Hid]
		if h == nil || row.At.After(h.LatestAt) {
			h = &sessMemHost{Hid: row.Hid, LatestAt: row.At, Basis: row.Basis, Sessions: map[string]int{}}
			hosts[row.Hid] = h
		}
		if row.At.Equal(h.LatestAt) && row.Tool != "" {
			h.Sessions[row.Tool] = row.N
		}
		if row.Tool == "" || (onlyTool != "" && row.Tool != onlyTool) {
			continue
		}
		bases[row.Basis] = true
		a := per[row.Tool]
		if a == nil {
			a = &acc{hosts: map[string]bool{}}
			per[row.Tool] = a
		}
		for _, x := range []*acc{a, all} {
			x.samples++
			x.hosts[row.Hid] = true
			x.vals = append(x.vals, row.MiB...)
		}
	}
	stats := func(tool string, a *acc) sessMemStats {
		st := sessMemStats{Tool: tool, Samples: a.samples, Observations: len(a.vals), Hosts: len(a.hosts)}
		if len(a.vals) == 0 {
			return st
		}
		sort.Ints(a.vals)
		st.P50MiB, st.P95MiB, st.P99MiB = nearestRank(a.vals, 0.5), nearestRank(a.vals, 0.95), nearestRank(a.vals, 0.99)
		mx := a.vals[len(a.vals)-1]
		st.MaxMiB = &mx
		return st
	}
	doc := sessMemDoc{
		Schema: SchemaSessionMemory, GeneratedAt: now, WindowS: int64(window / time.Second),
		BasisMixed: len(bases) > 1, Tools: []sessMemStats{}, Hosts: []sessMemHost{}, Note: sessMemNote,
	}
	doc.All = stats("all", all)
	for _, t := range model.ToolNames {
		if a, ok := per[t]; ok {
			doc.Tools = append(doc.Tools, stats(t, a))
		}
	}
	for _, h := range hosts {
		doc.Hosts = append(doc.Hosts, *h)
	}
	sort.Slice(doc.Hosts, func(i, j int) bool { return doc.Hosts[i].Hid < doc.Hosts[j].Hid })
	cur := float64(probe.DefaultSeatBytes) / (1 << 30)
	doc.Seat = sessMemSeat{CurrentGiB: cur, P95MiB: doc.All.P95MiB}
	if p := doc.All.P95MiB; p != nil && *p > 0 {
		g := int(math.Ceil(float64(*p) * sessMemSeatFactor / 1024))
		hx := math.Round(cur*1024/float64(*p)*10) / 10
		doc.Seat.SuggestedGiB, doc.Seat.HeadroomX = &g, &hx
	}
	writeJSON(w, http.StatusOK, doc)
}

// nearestRank is the p-th percentile of sorted vals (nearest rank).
func nearestRank(sorted []int, p float64) *int {
	i := int(math.Ceil(p*float64(len(sorted)))) - 1
	if i < 0 {
		i = 0
	}
	v := sorted[i]
	return &v
}
