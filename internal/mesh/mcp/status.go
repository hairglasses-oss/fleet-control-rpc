package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/relay"
)

// Relay status verdicts.
const (
	StatusConverged = "CONVERGED"
	StatusDrift     = "DRIFT"
	StatusUnknown   = "UNKNOWN"
)

// statusProbeTimeout bounds each of the three GETs a host gets.
const statusProbeTimeout = 5 * time.Second

// RelayRow is what one relay said about itself, read over HTTP from this host.
// A pointer field is nil when the relay did not serve that figure; it is never
// filled with a zero that was not read.
type RelayRow struct {
	Host string `json:"host"`
	Addr string `json:"addr,omitempty"`
	// Skipped is set for a host the placement-exclusion exclusion refuses; nothing was sent.
	Skipped string `json:"skipped,omitempty"`
	// Reachable: /healthz answered 200 with a healthz document.
	Reachable bool `json:"reachable"`
	// ReportedHost is the host name in the relay's own /healthz. It differs
	// from Host when the address in config belongs to another relay.
	ReportedHost string `json:"reported_host,omitempty"`
	// Metrics: "ok", "absent" (404: a build older than /metrics), or "error".
	Metrics  string `json:"metrics,omitempty"`
	Revision string `json:"revision,omitempty"`
	// Modified is the build's vcs.modified label: "true", "false" or "unknown".
	Modified         string `json:"modified,omitempty"`
	UptimeS          *int64 `json:"uptime_s,omitempty"`
	Sessions         *int   `json:"sessions,omitempty"`
	InboundAccept    *int64 `json:"inbound_accept,omitempty"`
	InboundHold      *int64 `json:"inbound_hold,omitempty"`
	InboundRefuse    *int64 `json:"inbound_refuse,omitempty"`
	InboundUnknown   *int64 `json:"inbound_unknown,omitempty"`
	ScanErrors       *int64 `json:"scan_errors,omitempty"`
	PublishOK        *int64 `json:"publish_ok,omitempty"`
	PublishErrors    *int64 `json:"publish_errors,omitempty"`
	PublishLastOKAge *int64 `json:"publish_last_ok_age_s,omitempty"`
	// PublishNever: the relay served the last-success gauge and it was 0.
	PublishNever bool `json:"publish_never,omitempty"`
	// Publication and Scan are absent on older relays; absence is not healthy.
	Publication *relay.PublicationHealth `json:"publication,omitempty"`
	Scan        *relay.ScanHealth        `json:"scan,omitempty"`
	// SessionsHTTP is the code THIS host got on /v1/sessions: 200 admitted,
	// 403 denied by the relay's whois policy, 0 no answer.
	SessionsHTTP int      `json:"sessions_http"`
	Errors       []string `json:"errors,omitempty"`
}

// RelayStatusReport is the answer of `fleet-mesh status` and fleet_relay_status.
type RelayStatusReport struct {
	Verdict    string     `json:"verdict"`
	Reason     string     `json:"reason"`
	From       string     `json:"from"`
	ObservedAt time.Time  `json:"observed_at"`
	Revision   string     `json:"revision,omitempty"` // the common revision when CONVERGED, the majority one on DRIFT
	Rows       []RelayRow `json:"rows"`
	Note       string     `json:"note"`
}

const relayStatusNote = "CONVERGED describes running revisions only, not discovery, publication, enrolled identities or message delivery. Each row is the relay's own /healthz and /metrics, not what is installed on disk. Missing publication/scan fields on older relays are UNKNOWN, never inferred healthy from zero counters. sessions_http is this host's view only (200 admitted, 403 denied); the negative control from an unadmitted node needs a second vantage point. Reads only: nothing is sent to a session."

// RelayStatus reads every configured peer plus this host (or one named host)
// and judges whether the relays run one clean build. It sends three GETs per
// host and nothing else.
func (m *Mesh) RelayStatus(ctx context.Context, host string) RelayStatusReport {
	type target struct{ name, addr, skipped, err string }
	var targets []target
	if host != "" {
		if err := relay.CheckProbeExcluded(host, host); err != nil {
			targets = append(targets, target{name: host, skipped: err.Error()})
		} else {
			canon, addr, err := m.peerResolve(ctx, host)
			switch {
			case errors.Is(err, relay.ErrExcludedHost):
				targets = append(targets, target{name: host, skipped: err.Error()})
			case err != nil:
				targets = append(targets, target{name: host, err: err.Error()})
			default:
				targets = append(targets, target{name: canon, addr: addr})
			}
		}
	} else {
		names := m.peerNames()
		if _, ok := m.Cfg.Peers[m.Cfg.Host]; !ok && m.Cfg.Host != "" && m.Cfg.Listen != "" {
			names = append(names, m.Cfg.Host)
			sort.Strings(names)
		}
		for _, n := range names {
			if err := relay.CheckProbeExcluded(n, n); err != nil {
				targets = append(targets, target{name: n, skipped: err.Error()})
				continue
			}
			addr, ok := m.Cfg.Peers[n]
			if !ok {
				addr = m.Cfg.Listen
			}
			targets = append(targets, target{name: n, addr: addr})
		}
	}
	rows := make([]RelayRow, len(targets))
	var wg sync.WaitGroup
	now := time.Now()
	if m.Now != nil {
		now = m.Now()
	}
	for i, t := range targets {
		rows[i] = RelayRow{Host: t.name, Addr: t.addr, Skipped: t.skipped}
		if t.err != "" {
			rows[i].Errors = []string{t.err}
		}
		if t.addr == "" {
			continue
		}
		wg.Add(1)
		go func(row *RelayRow) {
			defer wg.Done()
			m.probeRelay(ctx, row, now)
		}(&rows[i])
	}
	wg.Wait()
	rep := RelayStatusReport{From: m.Cfg.Host, ObservedAt: now.UTC(), Rows: rows, Note: relayStatusNote}
	rep.Verdict, rep.Reason, rep.Revision = judgeRelays(rows)
	return rep
}

// probeRelay fills one row from the relay at row.Addr.
func (m *Mesh) probeRelay(ctx context.Context, row *RelayRow, now time.Time) {
	var wg sync.WaitGroup
	var mu sync.Mutex
	fail := func(format string, a ...any) {
		mu.Lock()
		row.Errors = append(row.Errors, fmt.Sprintf(format, a...))
		mu.Unlock()
	}
	get := func(path string, limit int64) (int, []byte, error) {
		c, cancel := context.WithTimeout(ctx, statusProbeTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(c, http.MethodGet, "http://"+row.Addr+path, nil)
		if err != nil {
			return 0, nil, err
		}
		resp, err := m.client().Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(io.LimitReader(resp.Body, limit))
		return resp.StatusCode, b, err
	}
	wg.Add(3)
	go func() {
		defer wg.Done()
		code, b, err := get("/healthz", 64<<10)
		if err != nil {
			fail("healthz: %v", err)
			return
		}
		var h struct {
			Host        string                   `json:"host"`
			Sessions    *int                     `json:"sessions"`
			UptimeS     *int64                   `json:"uptime_s"`
			Publication *relay.PublicationHealth `json:"publication"`
			Scan        *relay.ScanHealth        `json:"scan"`
		}
		if code != 200 || json.Unmarshal(b, &h) != nil || h.Host == "" {
			fail("healthz: HTTP %d, not a healthz document", code)
			return
		}
		// Freshness and clock skew are relative to receipt, not probe start:
		// transport latency must not consume the remote clock-skew allowance.
		receivedAt := time.Now()
		if m.Now != nil {
			receivedAt = m.Now()
		}
		mu.Lock()
		row.Reachable, row.ReportedHost, row.Sessions = true, h.Host, h.Sessions
		row.Publication = safePublication(h.Publication, receivedAt)
		staleAfterS := int64(0)
		if h.Publication != nil {
			staleAfterS = h.Publication.StaleAfterS
		}
		row.Scan = safeScan(h.Scan, receivedAt, staleAfterS)
		if row.UptimeS == nil {
			row.UptimeS = h.UptimeS
		}
		mu.Unlock()
	}()
	go func() {
		defer wg.Done()
		code, b, err := get("/metrics", 1<<20)
		if err != nil {
			mu.Lock()
			row.Metrics = "error"
			mu.Unlock()
			fail("metrics: %v", err)
			return
		}
		if code == 404 {
			mu.Lock()
			row.Metrics = "absent"
			mu.Unlock()
			fail("metrics: HTTP 404, this relay predates /metrics")
			return
		}
		samples, perr := relay.ParseMetrics(strings.NewReader(string(b)))
		if code != 200 || perr != nil {
			mu.Lock()
			row.Metrics = "error"
			mu.Unlock()
			fail("metrics: HTTP %d", code)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		row.Metrics = "ok"
		val := func(name string, labels map[string]string) *int64 {
			s, ok := relay.FindSample(samples, name, labels)
			if !ok {
				return nil
			}
			v := int64(s.Value)
			return &v
		}
		if bi, ok := relay.FindSample(samples, "fleet_mesh_build_info", nil); ok {
			row.Revision, row.Modified = cleanLabel(bi.Labels["revision"]), cleanLabel(bi.Labels["modified"])
		}
		if up := val("fleet_mesh_uptime_seconds", nil); up != nil {
			row.UptimeS = up
		}
		row.InboundAccept = val("fleet_mesh_sessions_inbound", map[string]string{"inbound": "accept"})
		row.InboundHold = val("fleet_mesh_sessions_inbound", map[string]string{"inbound": "hold"})
		row.InboundRefuse = val("fleet_mesh_sessions_inbound", map[string]string{"inbound": "refuse"})
		row.InboundUnknown = val("fleet_mesh_sessions_inbound", map[string]string{"inbound": "unknown"})
		row.ScanErrors = val("fleet_mesh_scan_errors", nil)
		row.PublishOK = val("fleet_mesh_publish_total", map[string]string{"result": "ok"})
		he, te := val("fleet_mesh_publish_total", map[string]string{"result": "http_error"}), val("fleet_mesh_publish_total", map[string]string{"result": "transport_error"})
		if he != nil && te != nil {
			sum := *he + *te
			// Older relays do not export request_error. Preserve their known
			// aggregate while including construction failures on newer relays.
			if re := val("fleet_mesh_publish_total", map[string]string{"result": "request_error"}); re != nil {
				sum += *re
			}
			row.PublishErrors = &sum
		}
		if last := val("fleet_mesh_publish_last_success_timestamp_seconds", nil); last != nil {
			if *last == 0 {
				row.PublishNever = true
			} else {
				age := now.Unix() - *last
				row.PublishLastOKAge = &age
			}
		}
	}()
	go func() {
		defer wg.Done()
		code, _, err := get("/v1/sessions", 4<<20)
		if err != nil {
			return // healthz already carries the transport error
		}
		mu.Lock()
		row.SessionsHTTP = code
		mu.Unlock()
	}()
	wg.Wait()
	sort.Strings(row.Errors)
}

// cleanLabel keeps a label value that is short and plain; anything else is
// remote text this tool will not echo.
func cleanLabel(v string) string {
	if v == "" || len(v) > 64 {
		return ""
	}
	for _, c := range v {
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '.', c == '_', c == '-':
		default:
			return ""
		}
	}
	return v
}

// judgeRelays is the verdict rule. DRIFT is a proven difference and wins over
// UNKNOWN; CONVERGED needs every probed relay to be read in full.
func judgeRelays(rows []RelayRow) (verdict, reason, revision string) {
	var unknown, dirty []string
	byRev := map[string][]string{}
	probed := 0
	for _, r := range rows {
		if r.Skipped != "" {
			continue
		}
		probed++
		switch {
		case !r.Reachable:
			unknown = append(unknown, r.Host+" unreachable")
		case r.Metrics != "ok":
			unknown = append(unknown, r.Host+" serves no /metrics")
		case r.Revision == "" || r.Revision == "unknown":
			unknown = append(unknown, r.Host+" reports no revision")
		default:
			byRev[r.Revision] = append(byRev[r.Revision], r.Host)
			switch r.Modified {
			case "false":
			case "true":
				dirty = append(dirty, r.Host+" modified=true")
			default:
				unknown = append(unknown, r.Host+" modified is not known")
			}
		}
	}
	if probed == 0 {
		return StatusUnknown, "no relay was probed", ""
	}
	revs := make([]string, 0, len(byRev))
	for rev := range byRev {
		revs = append(revs, rev)
	}
	// Majority first; a tie breaks on the revision text so the answer is stable.
	sort.Slice(revs, func(i, j int) bool {
		if len(byRev[revs[i]]) != len(byRev[revs[j]]) {
			return len(byRev[revs[i]]) > len(byRev[revs[j]])
		}
		return revs[i] < revs[j]
	})
	if len(revs) > 0 {
		revision = revs[0]
	}
	var drift []string
	if len(revs) > 1 {
		tie := len(byRev[revs[0]]) == len(byRev[revs[1]])
		for i, rev := range revs {
			if i == 0 && !tie {
				continue
			}
			for _, h := range byRev[rev] {
				drift = append(drift, h+" runs "+short(rev))
			}
		}
		if !tie {
			drift = append(drift, fmt.Sprintf("%d of %d run %s", len(byRev[revs[0]]), probed, short(revs[0])))
		}
	}
	drift = append(drift, dirty...)
	if len(drift) > 0 {
		reason = strings.Join(drift, "; ")
		if len(unknown) > 0 {
			reason += "; not read: " + strings.Join(unknown, ", ")
		}
		return StatusDrift, reason, revision
	}
	if len(unknown) > 0 {
		return StatusUnknown, strings.Join(unknown, "; "), revision
	}
	return StatusConverged, fmt.Sprintf("%d of %d relays run %s, modified=false", len(byRev[revision]), probed, short(revision)), revision
}

func short(rev string) string {
	if len(rev) > 8 {
		return rev[:8]
	}
	return rev
}
