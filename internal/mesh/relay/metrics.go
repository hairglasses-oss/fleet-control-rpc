package relay

import (
	"fmt"
	"io"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/discover"
)

// Closed label sets. A value outside a set is counted as "other", so a label
// can never carry a host, a session or a message id.
var (
	metricVerdicts = []string{"QUEUED", "HELD", "DROPPED_DUPLICATE", "DENIED", "NO_SESSION", "AMBIGUOUS", "INVALID", "RATE_LIMITED", "REFUSED", "REFUSED_BY_RECEIVER", "UNKNOWN", "other"}
	metricWheres   = []string{"sessions", "status", "inbox", "other"}
	metricPublish  = []string{"ok", "http_error", "transport_error", "request_error"}
	metricInbound  = []string{discover.InboundAccept, discover.InboundHold, discover.InboundRefuse, discover.InboundUnknown}
)

// relayMetrics holds the relay's counters. The zero value is ready to use.
type relayMetrics struct {
	mu             sync.Mutex
	messages       map[string]uint64
	auth           map[string]uint64 // "<where>|<allowed>"
	publish        map[string]uint64
	publishOK      time.Time
	publishAttempt time.Time
	publishSource  time.Time
	publishResult  string
	publishHTTP    int
}

func closed(set []string, v string) string {
	for _, s := range set {
		if s == v {
			return v
		}
	}
	return "other"
}

func (m *relayMetrics) countMessage(verdict string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.messages == nil {
		m.messages = map[string]uint64{}
	}
	m.messages[closed(metricVerdicts, verdict)]++
}

func (m *relayMetrics) countAuth(where string, allowed bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.auth == nil {
		m.auth = map[string]uint64{}
	}
	m.auth[closed(metricWheres, where)+"|"+fmt.Sprint(allowed)]++
}

func (m *relayMetrics) countPublish(result string, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.publish == nil {
		m.publish = map[string]uint64{}
	}
	m.publish[result]++
	m.publishResult = result
	if result == "ok" {
		m.publishOK = now
	}
}

// buildRevision is the binary's vcs.revision and vcs.modified, "unknown" when
// the build carried none (go test, -buildvcs=false).
func buildRevision() (rev, modified string) {
	rev, modified = "unknown", "unknown"
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				modified = s.Value
			}
		}
	}
	return rev, modified
}

// WriteMetrics writes the relay's state in Prometheus text format 0.0.4.
// Every series of a closed label set is emitted, zeros included, so a rate()
// over a series that has not fired yet is 0 and not absent.
func (r *Relay) WriteMetrics(w io.Writer, now time.Time) error {
	var b strings.Builder
	metric := func(name, kind, help string) { fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind) }
	m := &r.metrics
	m.mu.Lock()
	metric("fleet_mesh_messages_total", "counter", "Inbox requests answered by this relay, by verdict.")
	for _, v := range metricVerdicts {
		fmt.Fprintf(&b, "fleet_mesh_messages_total{verdict=%q} %d\n", v, m.messages[v])
	}
	metric("fleet_mesh_auth_total", "counter", "Tailscale whois decisions, by endpoint and outcome.")
	for _, wh := range metricWheres {
		for _, a := range []string{"true", "false"} {
			fmt.Fprintf(&b, "fleet_mesh_auth_total{where=%q,allowed=%q} %d\n", wh, a, m.auth[wh+"|"+a])
		}
	}
	metric("fleet_mesh_publish_total", "counter", "Session report publishes to the controller, by result.")
	for _, p := range metricPublish {
		fmt.Fprintf(&b, "fleet_mesh_publish_total{result=%q} %d\n", p, m.publish[p])
	}
	metric("fleet_mesh_publish_last_success_timestamp_seconds", "gauge", "Unix time of the last accepted publish; 0 when none yet.")
	last := int64(0)
	if !m.publishOK.IsZero() {
		last = m.publishOK.Unix()
	}
	fmt.Fprintf(&b, "fleet_mesh_publish_last_success_timestamp_seconds %d\n", last)
	m.mu.Unlock()

	ph := r.PublicationHealth(now)
	metric("fleet_mesh_publish_configured", "gauge", "1 when a publication target is configured; 0 is not a failed publication.")
	configured := 0
	if ph.Configured {
		configured = 1
	}
	fmt.Fprintf(&b, "fleet_mesh_publish_configured %d\n", configured)
	metric("fleet_mesh_publish_state", "gauge", "Advertisement health only; never proof of provider message delivery.")
	for _, state := range []string{"unconfigured", "never_attempted", "success", "stale", "refused", "failed", "unknown"} {
		active := 0
		if ph.State == state {
			active = 1
		}
		fmt.Fprintf(&b, "fleet_mesh_publish_state{state=%q} %d\n", state, active)
	}
	metric("fleet_mesh_publish_last_attempt_timestamp_seconds", "gauge", "Last advertisement attempt; zero means never attempted.")
	attempt := int64(0)
	if ph.LastAttempt != nil {
		attempt = ph.LastAttempt.Unix()
	}
	fmt.Fprintf(&b, "fleet_mesh_publish_last_attempt_timestamp_seconds %d\n", attempt)
	metric("fleet_mesh_publish_source_timestamp_seconds", "gauge", "Source scan time of the last attempted advertisement; not its upload time.")
	source := int64(0)
	if ph.LastSource != nil {
		source = ph.LastSource.Unix()
	}
	fmt.Fprintf(&b, "fleet_mesh_publish_source_timestamp_seconds %d\n", source)

	rep := r.Report()
	byTool := map[string]int{}
	for _, s := range rep.Sessions {
		byTool[s.Tool+"|"+s.Inbox]++
	}
	metric("fleet_mesh_sessions", "gauge", "Sessions in the last discovery scan, by tool and inbox kind.")
	for _, tool := range []string{discover.ToolClaude, discover.ToolCodex, discover.ToolAgy, "cline"} {
		for _, inbox := range []string{discover.InboxUDS, discover.InboxTmux, discover.InboxNone} {
			fmt.Fprintf(&b, "fleet_mesh_sessions{tool=%q,inbox=%q} %d\n", tool, inbox, byTool[tool+"|"+inbox])
		}
	}
	c := discover.CensusInbound(rep.Sessions)
	metric("fleet_mesh_sessions_inbound", "gauge", "Claude sessions with an inbox socket, by derived crossSessionInbound.")
	for _, v := range metricInbound {
		n := map[string]int{discover.InboundAccept: c.Accept, discover.InboundHold: c.Hold, discover.InboundRefuse: c.Refuse, discover.InboundUnknown: c.Unknown}[v]
		fmt.Fprintf(&b, "fleet_mesh_sessions_inbound{inbound=%q} %d\n", v, n)
	}
	metric("fleet_mesh_scan_timestamp_seconds", "gauge", "Unix time of the last discovery scan; 0 when none yet.")
	scan := int64(0)
	if !rep.ObservedAt.IsZero() {
		scan = rep.ObservedAt.Unix()
	}
	fmt.Fprintf(&b, "fleet_mesh_scan_timestamp_seconds %d\n", scan)
	metric("fleet_mesh_scan_errors", "gauge", "Sources the last discovery scan could not read.")
	fmt.Fprintf(&b, "fleet_mesh_scan_errors %d\n", len(rep.Errors))
	metric("fleet_mesh_uptime_seconds", "gauge", "Seconds since this relay process started.")
	fmt.Fprintf(&b, "fleet_mesh_uptime_seconds %d\n", int64(now.Sub(r.start).Seconds()))
	rev, mod := buildRevision()
	metric("fleet_mesh_build_info", "gauge", "Always 1; the labels name the commit this binary was built from.")
	fmt.Fprintf(&b, "fleet_mesh_build_info{revision=%q,modified=%q} 1\n", rev, mod)
	_, err := io.WriteString(w, b.String())
	return err
}
