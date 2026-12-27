package relay

import (
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/discover"
)

// PublicationHealth describes advertisements only, never message delivery.
// No target URL, response body or session identifier is exposed here.
type PublicationHealth struct {
	State       string     `json:"state"`
	Configured  bool       `json:"configured"`
	LastAttempt *time.Time `json:"last_attempt,omitempty"`
	LastSuccess *time.Time `json:"last_success,omitempty"`
	LastSource  *time.Time `json:"last_source_observed_at,omitempty"`
	LastHTTP    int        `json:"last_http,omitempty"`
	StaleAfterS int64      `json:"stale_after_s"`
	TimeoutS    int64      `json:"timeout_s"`
	RetryOwner  string     `json:"retry_owner"`
}

// ScanIssue is a closed attribution, not the discovery error's raw text.
type ScanIssue struct {
	Provider string    `json:"provider"`
	Phase    string    `json:"phase"`
	Code     string    `json:"code"`
	At       time.Time `json:"at"`
}

type ScanHealth struct {
	State             string      `json:"state"`
	ObservedAt        time.Time   `json:"observed_at"`
	Issues            []ScanIssue `json:"issues,omitempty"`
	ProcessOnly       int         `json:"process_only"`
	NativeQualified   int         `json:"native_qualified"`
	MailboxConsenting int         `json:"mailbox_consenting"`
}

func (m *relayMetrics) startPublish(now, source time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.publishAttempt, m.publishSource = now, source
	m.publishResult, m.publishHTTP = "pending", 0
}

func (m *relayMetrics) publishResponse(code int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.publishHTTP = code
}

func timePointer(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func (r *Relay) PublicationHealth(now time.Time) PublicationHealth {
	staleAfter := 3 * time.Duration(r.cfg.DiscoverEvery)
	if staleAfter < 30*time.Second {
		staleAfter = 30 * time.Second
	}
	h := PublicationHealth{State: "unconfigured", Configured: r.cfg.FCPURL != "",
		StaleAfterS: int64(staleAfter / time.Second), TimeoutS: 10,
		RetryOwner: "next_discovery_tick; one bounded PUT; no message resend"}
	m := &r.metrics
	m.mu.Lock()
	defer m.mu.Unlock()
	h.LastAttempt, h.LastSuccess, h.LastSource = timePointer(m.publishAttempt), timePointer(m.publishOK), timePointer(m.publishSource)
	h.LastHTTP = m.publishHTTP
	if !h.Configured {
		return h
	}
	switch {
	case m.publishAttempt.IsZero():
		h.State = "never_attempted"
	case m.publishAttempt.After(now) || m.publishSource.After(now) || m.publishOK.After(now):
		h.State = "unknown"
	case m.publishHTTP == 401 || m.publishHTTP == 403:
		h.State = "refused"
	case m.publishResult == "transport_error" || m.publishResult == "http_error" || m.publishResult == "request_error":
		h.State = "failed"
	case m.publishResult != "ok":
		h.State = "unknown"
	case m.publishSource.IsZero() || m.publishOK.IsZero():
		h.State = "unknown"
	case now.Sub(m.publishOK) > staleAfter || now.Sub(m.publishSource) > staleAfter:
		h.State = "stale"
	default:
		h.State = "success"
	}
	return h
}

func safeScanIssue(raw string, at time.Time) ScanIssue {
	i := ScanIssue{Provider: "unknown", Phase: "discovery", Code: "source_unavailable", At: at}
	// Match only known native diagnostics. Unrecognized text is never echoed.
	codes := map[string]string{
		"provider binding metadata must be private regular bounded file": "metadata_unsafe",
		"provider binding metadata malformed":                            "metadata_malformed",
		"provider binding metadata stale or wrong owner/host":            "metadata_stale_or_wrong_owner_host",
		"native binding evidence expired or invalid":                     "evidence_expired_or_invalid",
		"provider binding invalid or duplicate logical thread":           "invalid_or_duplicate_thread",
	}
	if code, ok := codes[raw]; ok {
		i.Provider, i.Phase, i.Code = "native", "binding_metadata", code
		return i
	}
	if strings.HasPrefix(raw, "tmux:") {
		i.Provider, i.Phase, i.Code = "tmux", "pane_qualification", "tmux_unavailable"
	}
	return i
}

// DiagnoseScan is reporting only: it never qualifies identity or changes consent.
func DiagnoseScan(rep discover.Report, now time.Time, staleAfter time.Duration) ScanHealth {
	h := ScanHealth{State: "success", ObservedAt: rep.ObservedAt}
	for _, raw := range rep.Errors {
		h.Issues = append(h.Issues, safeScanIssue(raw, rep.ObservedAt))
	}
	for _, s := range rep.Sessions {
		if s.IdentitySource == "native_owner_pid_start" {
			h.NativeQualified++
		} else if s.ProcessID != "" || (s.Tool == discover.ToolAgy && s.PID > 0 && s.ProcStart != "") {
			h.ProcessOnly++
		}
		if s.MailboxEnabled {
			h.MailboxConsenting++
		}
	}
	switch {
	case rep.ObservedAt.IsZero() || rep.ObservedAt.After(now):
		h.State = "unknown"
	case now.Sub(rep.ObservedAt) > staleAfter:
		h.State = "stale"
	case len(rep.Errors) > 0:
		h.State = "partial"
	}
	return h
}
