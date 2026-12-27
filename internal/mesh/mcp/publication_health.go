package mcp

import (
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/relay"
	"time"
)

// Remote wall clocks can differ slightly. This tolerance is not a freshness
// extension: observations older than the advertised window remain stale.
const diagnosticClockSkew = 5 * time.Second

func validDiagnosticWindow(seconds int64) bool {
	return seconds >= 30 && seconds <= int64((1<<63-1)/time.Second)
}

func diagnosticTimeValid(at *time.Time, now time.Time) bool {
	return at != nil && !at.IsZero() && !at.After(now.Add(diagnosticClockSkew))
}

// Remote diagnostic strings are untrusted: never print arbitrary labels or
// response bodies through the read-only status tool.
func safePublication(p *relay.PublicationHealth, now time.Time) *relay.PublicationHealth {
	if p == nil {
		return nil
	}
	h := *p
	switch h.State {
	case "unconfigured", "never_attempted", "success", "stale", "refused", "failed", "unknown":
	default:
		h.State = "unknown"
	}
	h.RetryOwner = "next_discovery_tick; one bounded PUT; no message resend"
	if h.State == "success" {
		switch {
		case !h.Configured || !validDiagnosticWindow(h.StaleAfterS) || h.LastHTTP < 200 || h.LastHTTP >= 300:
			h.State = "unknown"
		case !diagnosticTimeValid(h.LastAttempt, now) || !diagnosticTimeValid(h.LastSuccess, now) || !diagnosticTimeValid(h.LastSource, now):
			h.State = "unknown"
		case h.LastSource.After(h.LastAttempt.Add(diagnosticClockSkew)) || h.LastAttempt.After(h.LastSuccess.Add(diagnosticClockSkew)):
			h.State = "unknown"
		case now.Sub(*h.LastSuccess) > time.Duration(h.StaleAfterS)*time.Second || now.Sub(*h.LastSource) > time.Duration(h.StaleAfterS)*time.Second:
			h.State = "stale"
		}
	}
	return &h
}

func safeScan(s *relay.ScanHealth, now time.Time, staleAfterS int64) *relay.ScanHealth {
	if s == nil {
		return nil
	}
	h := *s
	switch h.State {
	case "success", "partial", "stale", "unknown":
	default:
		h.State = "unknown"
	}
	h.Issues = nil
	for n, i := range s.Issues {
		if n >= 16 {
			break
		}
		if i.Provider != "native" || i.Phase != "binding_metadata" {
			i.Provider, i.Phase, i.Code = "unknown", "discovery", "source_unavailable"
		} else {
			switch i.Code {
			case "metadata_unsafe", "metadata_malformed", "metadata_stale_or_wrong_owner_host", "evidence_expired_or_invalid", "invalid_or_duplicate_thread":
			default:
				i.Provider, i.Phase, i.Code = "unknown", "discovery", "source_unavailable"
			}
		}
		h.Issues = append(h.Issues, i)
	}
	switch {
	case h.ProcessOnly < 0 || h.NativeQualified < 0 || h.MailboxConsenting < 0 || !diagnosticTimeValid(&h.ObservedAt, now):
		h.State = "unknown"
	case !validDiagnosticWindow(staleAfterS):
		// A scan without a trustworthy freshness threshold cannot be fresh.
		h.State = "unknown"
	case now.Sub(h.ObservedAt) > time.Duration(staleAfterS)*time.Second:
		h.State = "stale"
	case len(s.Issues) > 0 && h.State == "success":
		h.State = "partial"
	}
	return &h
}
