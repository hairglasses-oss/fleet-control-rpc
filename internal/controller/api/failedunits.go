package api

import (
	"context"
	"math"
	"net/http"
	"sort"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// GET /v1/units/failed: failed systemd units per host, as episodes, and
// the MTTR of the episodes that recovered inside the window. The episodes are
// built by internal/controller/store/failedunits.go from the units.failed.*
// probe facts (internal/probe/failedunits.go);

// FailedUnitsReader is implemented by a store that keeps failed-unit episodes.
type FailedUnitsReader interface {
	FailedUnitEpisodes(ctx context.Context, since time.Time) ([]model.FailedUnitEpisode, error)
}

// SchemaFailedUnits names the document shape.
const SchemaFailedUnits = "fleet.failed-units.v1"

const (
	failedUnitsDefaultWindow = 7 * 24 * time.Hour
	failedUnitsMaxWindow     = 90 * 24 * time.Hour
	failedUnitsNote          = "recovered = systemd stopped listing the unit as failed (restart, reset-failed, or transient unit collected); MTTR = recovered_at - first_seen over episodes recovered inside the window; first_seen_source controller means systemd gave no time and the first observation is used, so the duration is a lower bound"
)

type failedUnitRow struct {
	Scope           string     `json:"scope"`
	Unit            string     `json:"unit"`
	FirstSeen       time.Time  `json:"first_seen"`
	FirstSeenSource string     `json:"first_seen_source"`
	LastSeen        time.Time  `json:"last_seen"`
	RecoveredAt     *time.Time `json:"recovered_at,omitempty"`
	DurationS       int64      `json:"duration_s"`
}

type failedUnitsHost struct {
	Hid       string          `json:"hid"`
	Open      []failedUnitRow `json:"open"`
	Recovered []failedUnitRow `json:"recovered"`
}

type failedUnitsMTTR struct {
	N     int    `json:"n"`
	MeanS *int64 `json:"mean_s"`
	P50S  *int64 `json:"p50_s"`
	P90S  *int64 `json:"p90_s"`
	MaxS  *int64 `json:"max_s"`
}

type failedUnitsDoc struct {
	Schema      string            `json:"schema"`
	GeneratedAt time.Time         `json:"generated_at"`
	WindowS     int64             `json:"window_s"`
	OpenN       int               `json:"open_n"`
	RecoveredN  int               `json:"recovered_n"`
	MTTR        failedUnitsMTTR   `json:"mttr"`
	Hosts       []failedUnitsHost `json:"hosts"`
	Note        string            `json:"note"`
}

func (s *Server) handleFailedUnits(w http.ResponseWriter, r *http.Request) {
	if bad := unknownParam(r, "window", "hid"); bad != "" {
		writeErr(w, http.StatusBadRequest, bad)
		return
	}
	rd, ok := s.Store.(FailedUnitsReader)
	if !ok {
		writeErr(w, http.StatusNotImplemented, "this store keeps no failed-unit episodes")
		return
	}
	window := failedUnitsDefaultWindow
	if v := r.URL.Query().Get("window"); v != "" {
		d, err := parseWindow(v)
		if err != nil || d <= 0 || d > failedUnitsMaxWindow {
			writeErr(w, http.StatusBadRequest, "window must be a duration such as 24h or 7d, at most 90d")
			return
		}
		window = d
	}
	onlyHid := r.URL.Query().Get("hid")
	now := s.now().UTC()
	eps, err := rd.FailedUnitEpisodes(r.Context(), now.Add(-window))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	doc := failedUnitsDoc{
		Schema: SchemaFailedUnits, GeneratedAt: now, WindowS: int64(window / time.Second),
		Hosts: []failedUnitsHost{}, Note: failedUnitsNote,
	}
	byHid := map[string]*failedUnitsHost{}
	var durs []int64
	for _, e := range eps {
		if onlyHid != "" && e.Hid != onlyHid {
			continue
		}
		h := byHid[e.Hid]
		if h == nil {
			h = &failedUnitsHost{Hid: e.Hid, Open: []failedUnitRow{}, Recovered: []failedUnitRow{}}
			byHid[e.Hid] = h
		}
		row := failedUnitRow{
			Scope: e.Scope, Unit: e.Unit, FirstSeen: e.FirstSeen, FirstSeenSource: e.FirstSeenSource,
			LastSeen: e.LastSeen, RecoveredAt: e.RecoveredAt,
		}
		end := now
		if e.RecoveredAt != nil {
			end = *e.RecoveredAt
		}
		row.DurationS = int64(math.Max(0, end.Sub(e.FirstSeen).Seconds()))
		if e.RecoveredAt == nil {
			h.Open = append(h.Open, row)
			doc.OpenN++
		} else {
			h.Recovered = append(h.Recovered, row)
			doc.RecoveredN++
			durs = append(durs, row.DurationS)
		}
	}
	for _, h := range byHid {
		doc.Hosts = append(doc.Hosts, *h)
	}
	sort.Slice(doc.Hosts, func(i, j int) bool { return doc.Hosts[i].Hid < doc.Hosts[j].Hid })
	doc.MTTR = mttrOf(durs)
	writeJSON(w, http.StatusOK, doc)
}

// parseWindow accepts a Go duration or a whole number of days ("7d").
func parseWindow(v string) (time.Duration, error) {
	if n := len(v); n > 1 && v[n-1] == 'd' {
		d, err := time.ParseDuration(v[:n-1] + "h")
		if err != nil {
			return 0, err
		}
		return d * 24, nil
	}
	return time.ParseDuration(v)
}

// mttrOf summarizes recovered durations (nearest-rank percentiles); every
// figure is null when nothing recovered.
func mttrOf(durs []int64) failedUnitsMTTR {
	m := failedUnitsMTTR{N: len(durs)}
	if len(durs) == 0 {
		return m
	}
	sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
	var sum int64
	for _, d := range durs {
		sum += d
	}
	rank := func(p float64) *int64 {
		i := int(math.Ceil(p*float64(len(durs)))) - 1
		if i < 0 {
			i = 0
		}
		v := durs[i]
		return &v
	}
	mean := sum / int64(len(durs))
	mx := durs[len(durs)-1]
	m.MeanS, m.P50S, m.P90S, m.MaxS = &mean, rank(0.5), rank(0.9), &mx
	return m
}
