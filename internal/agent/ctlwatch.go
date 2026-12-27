package agent

import (
	"errors"
	"fmt"
	"time"
)

// SchemaControllerStatus is the schema of <state-dir>/controller.json.
const SchemaControllerStatus = "fleet.agent.controller.v1"

// ControllerAlertAfter is how long heartbeat posts must keep failing before
// the agent reads the controller as unreachable and logs one ALERT line.
const ControllerAlertAfter = 5 * time.Minute

// Controller liveness states as one agent sees them.
const (
	CtlOK          = "ok"          // the newest post was accepted (2xx)
	CtlRefused     = "refused"     // the controller answered the newest post with a 4xx: up, but this host's heartbeat was rejected
	CtlDegraded    = "degraded"    // posts failing for less than ControllerAlertAfter
	CtlUnreachable = "unreachable" // posts failing for ControllerAlertAfter or longer
)

// ControllerStatus is the agent's view of the controller, rewritten after
// every heartbeat post so a local reader (a status line, fleet-host-alert, an
// operator) can see a controller outage from any host even while the
// controller itself cannot report anything. It never affects running work.
type ControllerStatus struct {
	Schema string `json:"schema"`
	Hid    string `json:"hid"`
	State  string `json:"state"`
	// LastOK is the newest post the controller answered (below 500, so a
	// refused post counts); nil until one has been answered in this process.
	LastOK *time.Time `json:"last_ok"`
	// FailingSince is the first failed post of the current outage; nil when
	// the newest post succeeded.
	FailingSince        *time.Time `json:"failing_since"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	// RefusedSince is the first post of the current run of refused (4xx)
	// posts; only an accepted post clears it, so an outage in the middle of a
	// refusal does not restart the run. nil when no refusal is on record.
	RefusedSince        *time.Time `json:"refused_since"`
	ConsecutiveRefusals int        `json:"consecutive_refusals"`
	LastError           string     `json:"last_error,omitempty"`
	AlertAfterS         int        `json:"alert_after_s"`
	ObservedAt          time.Time  `json:"observed_at"`

	// refusalAlerted is set once the current refusal run has logged its ALERT
	// line, so a run logs it exactly once.
	refusalAlerted bool
}

// controllerAnswered reports whether a heartbeat post's error still proves
// the controller is up: nil, or an HTTP status below 500 (it answered and
// refused the body, which is not an outage).
func controllerAnswered(err error) bool {
	if err == nil {
		return true
	}
	var se *HTTPStatusError
	return errors.As(err, &se) && se.Code < 500
}

// noteController folds one heartbeat post result into the agent's controller
// view at now, writes controller.json, and logs exactly one ALERT line when
// an outage reaches ControllerAlertAfter and one line when it ends. A run of
// refused (4xx) posts is timed the same way: one ALERT line when the run
// reaches ControllerAlertAfter, one line when a post is accepted again.
func (a *Agent) noteController(postErr error, now time.Time) {
	now = now.UTC()
	a.ctlMu.Lock()
	st := &a.ctl
	st.Schema, st.Hid, st.AlertAfterS, st.ObservedAt = SchemaControllerStatus, a.Hid, int(ControllerAlertAfter/time.Second), now
	var logLine string
	if controllerAnswered(postErr) {
		if st.State == CtlUnreachable && st.FailingSince != nil {
			logLine = fmt.Sprintf("controller reachable again after %s of failed heartbeats (since %s)",
				now.Sub(*st.FailingSince).Round(time.Second), st.FailingSince.Format(time.RFC3339))
		}
		t := now
		st.State, st.LastOK, st.FailingSince, st.ConsecutiveFailures, st.LastError = CtlOK, &t, nil, 0, ""
		if postErr != nil {
			// Answered with a 4xx: not an outage, but this host's heartbeats
			// renew nothing until the refusal is fixed (a host read 403 while its file said ok).
			st.State, st.LastError = CtlRefused, truncate(postErr.Error(), 300)
			if st.RefusedSince == nil {
				since := now
				st.RefusedSince = &since
			}
			st.ConsecutiveRefusals++
			// A refused host looks healthy from its own unit (active, exit 0)
			// while the controller sees it as lost: node-5 ran hours like
			// that after a registry rename. Say so once.
			if !st.refusalAlerted && now.Sub(*st.RefusedSince) >= ControllerAlertAfter {
				st.refusalAlerted = true
				refused := fmt.Sprintf("ALERT controller refuses this host's heartbeats: %d posts refused since %s (%s): %s",
					st.ConsecutiveRefusals, st.RefusedSince.Format(time.RFC3339), now.Sub(*st.RefusedSince).Round(time.Second), st.LastError)
				if logLine != "" {
					logLine += "\n"
				}
				logLine += refused
			}
		} else {
			if st.refusalAlerted && st.RefusedSince != nil {
				accepted := fmt.Sprintf("controller accepts this host's heartbeats again after %s of refused posts (since %s)",
					now.Sub(*st.RefusedSince).Round(time.Second), st.RefusedSince.Format(time.RFC3339))
				if logLine != "" {
					logLine += "\n"
				}
				logLine += accepted
			}
			st.RefusedSince, st.ConsecutiveRefusals, st.refusalAlerted = nil, 0, false
		}
	} else {
		if st.FailingSince == nil {
			t := now
			st.FailingSince = &t
		}
		st.ConsecutiveFailures++
		st.LastError = truncate(postErr.Error(), 300)
		if now.Sub(*st.FailingSince) >= ControllerAlertAfter {
			if st.State != CtlUnreachable {
				logLine = fmt.Sprintf("ALERT controller unreachable: %d heartbeat posts failed since %s (%s): %s",
					st.ConsecutiveFailures, st.FailingSince.Format(time.RFC3339), now.Sub(*st.FailingSince).Round(time.Second), st.LastError)
			}
			st.State = CtlUnreachable
		} else {
			st.State = CtlDegraded
		}
	}
	snap := *st
	a.ctlMu.Unlock()
	if logLine != "" {
		a.logf("%s", logLine)
	}
	if err := a.writeAtomic("controller.json", snap); err != nil {
		a.logTick("controller-status", err)
	}
}

// logf writes one line to the agent log under the same lock as logTick.
func (a *Agent) logf(format string, args ...any) {
	if a.Log == nil {
		return
	}
	a.logMu.Lock()
	defer a.logMu.Unlock()
	fmt.Fprintf(a.Log, format+"\n", args...)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
