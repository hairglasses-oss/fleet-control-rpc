package api

import (
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// adviseMemory is what GET /v1/advise remembers between calls, in memory only:
// the recent load samples per host (for hysteresis and stable_for_s) and
// short-lived reservations posted by placers. A controller restart forgets
// both, which errs toward less advice, never toward a wrong pick: an empty
// history falls back to the single latest reading, and a forgotten reservation
// only makes a host look as free as its heartbeat says.
type adviseMemory struct {
	mu      sync.Mutex
	samples map[string][]loadSample
	resv    map[string][]reservation
}

// loadSample is one heartbeat's load reading. A nil field was not read.
type loadSample struct {
	At     time.Time
	PerCPU *float64
	PSI60  *float64
}

type reservation struct {
	ID        string    `json:"id"`
	Holder    string    `json:"holder"`
	By        string    `json:"by"`
	Weight    int       `json:"weight"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

const (
	// sampleWindow bounds the history kept per host: long enough for any
	// min_stable_s a caller may ask (adviseMaxStable), short enough to stay small.
	sampleWindow   = 20 * time.Minute
	maxSamples     = 64
	maxReservePer  = 32
	maxHolder      = 120
	defaultResvTTL = 300
	minResvTTL     = 30
	maxResvTTL     = 900
	maxResvWeight  = 8
	// reserveLoad is the load one reservation unit stands for until it expires:
	// a just-started lane shows up in the 1-minute load average only after a
	// while, which is the gap a second placer would otherwise pile into.
	reserveLoad = 1.0
)

// record keeps one heartbeat's reading. Out-of-range values are dropped, as
// the store drops them.
func (m *adviseMemory) record(hid string, hb agent.Heartbeat, now time.Time) {
	smp := loadSample{At: now}
	if r, ok := model.LoadPerCPU(hb.Load1, hb.NProc); ok {
		smp.PerCPU = &r
	}
	if hb.Pressure != nil && hb.Pressure.CPUSomeAvg60 != nil {
		if v := *hb.Pressure.CPUSomeAvg60; v >= 0 && v <= 100 && !math.IsNaN(v) {
			smp.PSI60 = &v
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.samples == nil {
		m.samples = map[string][]loadSample{}
	}
	h := append(m.samples[hid], smp)
	m.samples[hid] = pruneSamples(h, now)
}

func pruneSamples(h []loadSample, now time.Time) []loadSample {
	i := 0
	for i < len(h) && now.Sub(h[i].At) > sampleWindow {
		i++
	}
	h = h[i:]
	if len(h) > maxSamples {
		h = h[len(h)-maxSamples:]
	}
	return append([]loadSample(nil), h...)
}

// history returns a copy of the host's samples inside the window.
func (m *adviseMemory) history(hid string, now time.Time) []loadSample {
	m.mu.Lock()
	defer m.mu.Unlock()
	return pruneSamples(m.samples[hid], now)
}

// reserved returns the host's unexpired reservations, oldest first, and drops
// the expired ones.
func (m *adviseMemory) reserved(hid string, now time.Time) []reservation {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.liveLocked(hid, now)
}

func (m *adviseMemory) liveLocked(hid string, now time.Time) []reservation {
	var live []reservation
	for _, r := range m.resv[hid] {
		if now.Before(r.ExpiresAt) {
			live = append(live, r)
		}
	}
	if m.resv != nil {
		m.resv[hid] = live
	}
	return append([]reservation(nil), live...)
}

func (m *adviseMemory) add(hid string, r reservation) (total int, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.resv == nil {
		m.resv = map[string][]reservation{}
	}
	live := m.liveLocked(hid, r.CreatedAt)
	if len(live) >= maxReservePer {
		return weightOf(live), false
	}
	m.resv[hid] = append(live, r)
	return weightOf(m.resv[hid]), true
}

func (m *adviseMemory) release(hid, id string, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	live := m.liveLocked(hid, now)
	for i, r := range live {
		if r.ID == id {
			m.resv[hid] = append(live[:i:i], live[i+1:]...)
			return true
		}
	}
	return false
}

func weightOf(rs []reservation) int {
	n := 0
	for _, r := range rs {
		n += r.Weight
	}
	return n
}

// quietState runs a Schmitt trigger over the samples: a host becomes quiet on
// a sample under both limits and stops being quiet only on a sample at or over
// a limit times (1+margin). A sample missing either value resets it. It
// returns the final state and, when quiet, since when.
func quietState(h []loadSample, maxLoad, maxPSI, margin float64) (quiet bool, since time.Time) {
	for _, s := range h {
		if s.PerCPU == nil || s.PSI60 == nil {
			quiet = false
			continue
		}
		switch {
		case !quiet && *s.PerCPU < maxLoad && *s.PSI60 < maxPSI:
			quiet, since = true, s.At
		case quiet && (*s.PerCPU >= maxLoad*(1+margin) || *s.PSI60 >= maxPSI*(1+margin)):
			quiet = false
		}
	}
	return quiet, since
}

type reserveBody struct {
	Holder string `json:"holder"`
	TTLS   *int   `json:"ttl_s"`
	Weight *int   `json:"weight"`
}

// SchemaReservation is the POST /v1/hosts/{hid}/reserve reply schema.
const SchemaReservation = "fleet.reservation.v1"

// handleReserve records a short-lived reservation on a host: a placer that is
// about to start work there says so, and GET /v1/advise counts it until it
// expires. It places, leases and launches nothing.
func (s *Server) handleReserve(w http.ResponseWriter, r *http.Request) {
	node, ok := s.authOperator(w, r)
	if !ok {
		return
	}
	hid := r.PathValue("hid")
	if _, err := s.Store.Host(r.Context(), hid); err != nil {
		s.storeErr(w, err)
		return
	}
	var body reserveBody
	if !decodeBody(w, r, &body) {
		return
	}
	holder := strings.TrimSpace(body.Holder)
	if holder == "" || utf8.RuneCountInString(holder) > maxHolder || strings.ContainsFunc(holder, func(c rune) bool { return c < 0x20 || c == 0x7f }) {
		writeErr(w, http.StatusBadRequest, "holder is required, at most 120 characters, no control characters")
		return
	}
	ttl, weight := defaultResvTTL, 1
	if body.TTLS != nil {
		ttl = *body.TTLS
	}
	if body.Weight != nil {
		weight = *body.Weight
	}
	if ttl < minResvTTL || ttl > maxResvTTL {
		writeErr(w, http.StatusBadRequest, "ttl_s must be 30 to 900")
		return
	}
	if weight < 1 || weight > maxResvWeight {
		writeErr(w, http.StatusBadRequest, "weight must be 1 to 8")
		return
	}
	now := s.now().UTC()
	res := reservation{
		ID: "rsv-" + NewPlacementID(now, s.rnd()), Holder: holder, By: node.Name, Weight: weight,
		CreatedAt: now, ExpiresAt: now.Add(time.Duration(ttl) * time.Second),
	}
	total, ok := s.adv.add(hid, res)
	if !ok {
		writeErr(w, http.StatusTooManyRequests, "host already holds 32 live reservations")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"schema": SchemaReservation, "hid": hid, "reservation": res, "reserved_total": total,
		"note": "advice only: GET /v1/advise counts this reservation until it expires; nothing is placed, leased or launched, and a controller restart forgets it",
	})
}

func (s *Server) handleReleaseReservation(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authOperator(w, r); !ok {
		return
	}
	hid, id := r.PathValue("hid"), r.PathValue("id")
	if !s.adv.release(hid, id, s.now()) {
		writeErr(w, http.StatusNotFound, "no live reservation "+id+" on "+hid)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"released": true, "hid": hid, "id": id})
}

// sortReservations orders a copy by expiry, soonest first, for display.
func sortReservations(rs []reservation) []reservation {
	out := append([]reservation{}, rs...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].ExpiresAt.Before(out[j].ExpiresAt) })
	return out
}
