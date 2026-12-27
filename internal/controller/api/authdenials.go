package api

import (
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
)

// authDenialLogEvery is how often one (node, hid, reason) refusal is logged
// again while it keeps happening. A host agent posts a heartbeat every 30 s, so
// a stuck FLEET_HID otherwise writes ~120 identical lines an hour.
const authDenialLogEvery = 15 * time.Minute

// authDenialLogKeys caps the throttle's key set.
const authDenialLogKeys = 256

// authDenials is the process-local fleet_host_auth_denials_total counter plus
// the throttle for its log line. Its zero value is ready to use.
type authDenials struct {
	mu     sync.Mutex
	n      map[string]int64
	logged map[string]authDenialLog // key node|hid|reason
}

type authDenialLog struct {
	at         time.Time // last line written
	suppressed int64     // refusals since that line
}

// add counts one refusal under reason (an unknown reason counts as "other")
// and reports whether a log line is due for this node, hid and reason, with
// the number of refusals the throttle has held back since the last line.
func (a *authDenials) add(reason, node, hid string, now time.Time) (logNow bool, suppressed int64) {
	if !slices.Contains(accounting.HostAuthDenialReasons, reason) {
		reason = "other"
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.n == nil {
		a.n = map[string]int64{}
		a.logged = map[string]authDenialLog{}
	}
	a.n[reason]++
	key := strings.ToLower(node) + "|" + strings.ToLower(hid) + "|" + reason
	l, seen := a.logged[key]
	if seen && now.Sub(l.at) < authDenialLogEvery {
		l.suppressed++
		a.logged[key] = l
		return false, 0
	}
	if !seen && len(a.logged) >= authDenialLogKeys {
		// The hid is caller-chosen (unknown_hid), so the key set is bounded:
		// drop quiet keys first, and start over if every key is recent.
		for k, v := range a.logged {
			if now.Sub(v.at) >= authDenialLogEvery {
				delete(a.logged, k)
			}
		}
		if len(a.logged) >= authDenialLogKeys {
			clear(a.logged)
		}
	}
	a.logged[key] = authDenialLog{at: now}
	return true, l.suppressed
}

func (a *authDenials) snapshot() map[string]int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make(map[string]int64, len(a.n))
	for k, v := range a.n {
		out[k] = v
	}
	return out
}
