package probe

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The iperf3 measurement is a FACT about the net axis, never an input to its
// label: the label value and its logic live in collectNet and do not read
// anything here. A failed, absent, skipped or cached iperf3 run never makes a
// label unknown and never adds to Report.Errors (the fleet standard, Network
// layer: "iperf3 -t 5 against the nearest alwayson host once an hour").
//
// Facts published on every report (fixed vocabulary):
//
//	net.iperf3_state    observed | unknown | skipped
//	net.iperf3_reason   a code from the lists below; empty when observed
//	net.iperf3_peer     the target, when one is configured and valid
//	net.iperf3_mbps     megabits per second, two decimals (observed only)
//	net.iperf3_at       RFC 3339 UTC time of the live run that produced the result
//	net.iperf3_age_s    seconds from net.iperf3_at to this report (0 = live now)
//	net.iperf3_detail   short printable-ASCII message when unknown (iperf3's own error text)
//
// skipped reasons: disabled, no_peer, bad_peer, no_state_path, exec_disabled.
// unknown reasons: timeout, run_failed, iperf3_error, bad_json, no_bandwidth,
// server_busy (the peer's iperf3 server was serving another host's test).
const (
	factIperf3State  = "net.iperf3_state"
	factIperf3Reason = "net.iperf3_reason"
	factIperf3Peer   = "net.iperf3_peer"
	factIperf3Mbps   = "net.iperf3_mbps"
	factIperf3At     = "net.iperf3_at"
	factIperf3Age    = "net.iperf3_age_s"
	factIperf3Detail = "net.iperf3_detail"

	// StateSkipped marks a measurement that was not attempted (iperf3 only; a
	// label is observed or unknown).
	StateSkipped = "skipped"

	// DefaultIperf3Interval is the standard's cadence: once an hour.
	DefaultIperf3Interval = time.Hour
)

// iperf3BusyRetry is how long a server_busy result is kept before the next
// live attempt. One iperf3 server serves one test at a time, and every host on
// a site pings the same alwayson peer: two agents restarted together would
// otherwise collide at the same minute of every hour, forever. A short retry
// moves the loser a few minutes off the winner's phase.
var iperf3BusyRetry = 3 * time.Minute

// iperf3Timeout bounds one run: -t 5 plus connect and teardown. RealSource may
// impose a shorter deadline (its --timeout); the earlier one wins.
var iperf3Timeout = 15 * time.Second

// iperf3PeerRE keeps a flag value from becoming an iperf3 option or carrying
// shell/URL syntax: hostnames, MagicDNS names, IPv4 and IPv6 literals only.
var iperf3PeerRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]*$`)

// iperf3Entry is the persisted result of the last live attempt, failures
// included, so a dead target is retried once per interval and not every tick.
type iperf3Entry struct {
	Peer   string    `json:"peer"`
	At     time.Time `json:"at"`
	State  string    `json:"state"` // observed | unknown
	Mbps   float64   `json:"mbps,omitempty"`
	Reason string    `json:"reason,omitempty"`
	Detail string    `json:"detail,omitempty"`
}

// memAttempts remembers the last attempt per state path for the case where the
// state file cannot be written (read-only home): without it every 60 s tick
// would start another 5 s bandwidth test.
var (
	memMu       sync.Mutex
	memAttempts = map[string]iperf3Entry{}
)

// DefaultIperf3StatePath is $XDG_STATE_HOME/fleet-host-probe/iperf3.json, else
// $XDG_STATE_HOME/fleet-host-probe/iperf3.json; empty when neither is known.
func DefaultIperf3StatePath(getenv func(string) string) string {
	if x := getenv("XDG_STATE_HOME"); x != "" {
		return filepath.Join(x, "fleet-host-probe", "iperf3.json")
	}
	if h := getenv("HOME"); h != "" {
		return filepath.Join(h, ".local", "state", "fleet-host-probe", "iperf3.json")
	}
	return ""
}

type iperf3Sum struct {
	BitsPerSecond float64 `json:"bits_per_second"`
}

type iperf3Result struct {
	Error string `json:"error"`
	End   struct {
		SumReceived *iperf3Sum `json:"sum_received"`
		SumSent     *iperf3Sum `json:"sum_sent"`
	} `json:"end"`
}

// parseIperf3 returns megabits per second from `iperf3 -J` output: the
// receiver's figure, falling back to the sender's. A non-empty "error" field
// is an error whatever else the document holds.
func parseIperf3(out []byte) (mbps float64, errText string, err error) {
	var r iperf3Result
	if e := json.Unmarshal(out, &r); e != nil {
		return 0, "", errors.New("bad_json")
	}
	if r.Error != "" {
		return 0, r.Error, errors.New("iperf3_error")
	}
	for _, s := range []*iperf3Sum{r.End.SumReceived, r.End.SumSent} {
		if s != nil && s.BitsPerSecond > 0 && !math.IsInf(s.BitsPerSecond, 0) && !math.IsNaN(s.BitsPerSecond) {
			return s.BitsPerSecond / 1e6, "", nil
		}
	}
	return 0, "", errors.New("no_bandwidth")
}

// cleanDetail makes a short single-line, printable-ASCII evidence string.
func cleanDetail(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 120 {
		s = strings.TrimSpace(s[:120])
	}
	return s
}

// readIperf3Entry returns the newer of the on-disk entry and the in-memory one
// (kept when a write failed), so an old file plus a failing write cannot make
// every tick re-run the test.
func readIperf3Entry(path string) (iperf3Entry, bool) {
	var disk iperf3Entry
	diskOK := false
	if b, err := os.ReadFile(path); err == nil && json.Unmarshal(b, &disk) == nil && !disk.At.IsZero() &&
		(disk.State == StateObserved || disk.State == StateUnknown) {
		diskOK = true
	}
	memMu.Lock()
	mem, memOK := memAttempts[path]
	memMu.Unlock()
	switch {
	case diskOK && memOK:
		if mem.At.After(disk.At) {
			return mem, true
		}
		return disk, true
	case diskOK:
		return disk, true
	default:
		return mem, memOK
	}
}

// writeIperf3Entry writes the state file atomically with mode 0600. On failure
// it keeps the entry in memory so this process still rate-limits.
func writeIperf3Entry(path string, e iperf3Entry) error {
	err := func() error {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		b, err := json.Marshal(e)
		if err != nil {
			return err
		}
		f, err := os.CreateTemp(filepath.Dir(path), ".iperf3-*.tmp") // 0600
		if err != nil {
			return err
		}
		tmp := f.Name()
		_, werr := f.Write(append(b, '\n'))
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr == nil {
			werr = os.Rename(tmp, path)
		}
		if werr != nil {
			_ = os.Remove(tmp)
		}
		return werr
	}()
	memMu.Lock()
	defer memMu.Unlock()
	if err != nil {
		memAttempts[path] = e
	} else {
		delete(memAttempts, path)
	}
	return err
}

func publishSkipped(facts map[string]string, reason, peer string) {
	facts[factIperf3State] = StateSkipped
	facts[factIperf3Reason] = reason
	if peer != "" {
		facts[factIperf3Peer] = peer
	}
}

func publishEntry(facts map[string]string, e iperf3Entry, now time.Time) {
	facts[factIperf3State] = e.State
	facts[factIperf3Peer] = e.Peer
	facts[factIperf3At] = e.At.UTC().Format(time.RFC3339)
	age := now.Sub(e.At)
	if age < 0 {
		age = 0
	}
	facts[factIperf3Age] = strconv.FormatInt(int64(age/time.Second), 10)
	if e.State == StateObserved {
		facts[factIperf3Mbps] = strconv.FormatFloat(e.Mbps, 'f', 2, 64)
	} else {
		facts[factIperf3Reason] = e.Reason
		if e.Detail != "" {
			facts[factIperf3Detail] = e.Detail
		}
	}
}

// collectIperf3 publishes the iperf3 facts and returns the same keys as
// evidence for the net label. It touches facts only; it cannot fail a label.
//
// netValue is this tick's observed net label ("" when unknown). On a relay
// path the test is skipped: the fleet standard allows control traffic and SSH
// only over DERP or a peer relay, never a 5 s bulk transfer.
func collectIperf3(ctx context.Context, src Source, o Options, now time.Time, facts map[string]string, netValue string) map[string]string {
	peer := o.PingPeer
	switch {
	case o.Iperf3Interval <= 0:
		publishSkipped(facts, "disabled", "")
	case peer == "":
		publishSkipped(facts, "no_peer", "")
	case !iperf3PeerRE.MatchString(peer):
		publishSkipped(facts, "bad_peer", "")
	case o.Iperf3State == "":
		publishSkipped(facts, "no_state_path", peer)
	case netValue == "relay":
		publishSkipped(facts, "relay_path", peer)
	default:
		runIperf3(ctx, src, o, peer, now, facts)
	}
	ev := map[string]string{}
	for k, v := range facts {
		if strings.HasPrefix(k, "net.iperf3_") {
			ev[strings.TrimPrefix(k, "net.")] = v
		}
	}
	return ev
}

func runIperf3(ctx context.Context, src Source, o Options, peer string, now time.Time, facts map[string]string) {
	// A cached result within the interval is re-published with its original
	// timestamp and iperf3 is not run. A future-dated or other-peer entry is
	// ignored and replaced.
	if e, ok := readIperf3Entry(o.Iperf3State); ok && e.Peer == peer {
		ttl := o.Iperf3Interval
		if e.Reason == "server_busy" && ttl > iperf3BusyRetry {
			ttl = iperf3BusyRetry
		}
		if age := now.Sub(e.At); age >= 0 && age < ttl {
			publishEntry(facts, e, now)
			return
		}
	}

	rctx, cancel := context.WithTimeout(ctx, iperf3Timeout)
	defer cancel()
	out, err := src.Run(rctx, "iperf3", "-c", peer, "-t", "5", "-J", "--connect-timeout", "3000")
	if errors.Is(err, ErrNoExec) {
		publishSkipped(facts, "exec_disabled", peer)
		return
	}
	e := iperf3Entry{Peer: peer, At: now.UTC(), State: StateUnknown}
	mbps, errText, perr := parseIperf3(out)
	switch {
	case err != nil:
		// iperf3 -J reports a failed connect as JSON on stdout with a non-zero
		// exit; keep its message as detail when it parses.
		switch {
		case rctx.Err() != nil:
			e.Reason, e.Detail = "timeout", rctx.Err().Error()
		case errors.Is(err, context.DeadlineExceeded) || errText == "" && strings.Contains(err.Error(), "signal: killed"):
			// RealSource applies its own, shorter timeout inside Run and the
			// killed child surfaces as "signal: killed", not as rctx.Err().
			e.Reason, e.Detail = "timeout", err.Error()
		case errText != "":
			e.Reason, e.Detail = "run_failed", errText
		default:
			e.Reason, e.Detail = "run_failed", err.Error()
		}
	case perr != nil:
		e.Reason, e.Detail = perr.Error(), errText
	default:
		e.State, e.Mbps = StateObserved, mbps
	}
	// iperf3 3.x: "the server is busy running a test. try again later", either
	// as a non-zero exit with a JSON error or as an error field.
	if e.State == StateUnknown && strings.Contains(errText, "server is busy") {
		e.Reason = "server_busy"
	}
	e.Detail = cleanDetail(e.Detail)
	// A failed write is not a failed measurement: the result is published and
	// rate-limited from memory.
	_ = writeIperf3Entry(o.Iperf3State, e)
	publishEntry(facts, e, now)
}
