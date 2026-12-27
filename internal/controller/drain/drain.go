// Package drain tells the sessions on a draining or mobile host that the host
// stopped taking placements. It only sends
// messages: nothing is stopped, killed, signalled or migrated, and nothing is
// persisted. The notifier remembers, in memory, which sessions it has already
// told for the current state_since of each host, so a controller restart tells
// them once more. That is the accepted cost of keeping this best-effort.
package drain

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // Pacific times in the message must not depend on the host's zoneinfo
	"unicode"
	"unicode/utf8"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/relay"
)

// DefaultRelayPort is where fleet-mesh listens on every host.
const DefaultRelayPort = 7420

// Verdicts the notifier records itself. Anything else is the relay's own
// verdict, verbatim: QUEUED, NO_SESSION, DENIED, RATE_LIMITED and so on.
const (
	VerdictUnreachable = "UNREACHABLE" // the POST did not complete
	VerdictUnknown     = "UNKNOWN"     // the relay answered with something that is not a Result
	VerdictSkipped     = "SKIPPED"     // no address to send to
)

// maxReason bounds the reason quoted in the message, in characters.
const maxReason = 200

// The relay's per-sender limit (fleet-mesh, confirmed with the relay owner): a burst of relayBurst posts, then one per second, 429
// RATE_LIMITED beyond that. The notifier retries nothing, so a host with more
// sessions than the burst is paced instead of leaving the tail untold.
const (
	relayBurst = 50
	relayPace  = time.Second
)

// Event is one recorded outcome. QUEUED means the relay accepted the message
// into its queue; it is never evidence that the session read it.
type Event struct {
	At         time.Time `json:"at"`
	Hid        string    `json:"hid"`
	State      string    `json:"state"` // the host state that triggered it: draining | mobile
	StateSince time.Time `json:"state_since"`
	SessionID  string    `json:"session_id,omitempty"` // empty for a host-level event
	Verdict    string    `json:"verdict"`
	Reason     string    `json:"reason,omitempty"`
	HTTPStatus int       `json:"http_status,omitempty"`
	// MsgID is the relay's wire msg_id when it answered with one, and Relay
	// the relay base URL it came from: the delivery ledger polls
	// Relay+/v1/status/MsgID for the receiving session's own status frame.
	MsgID string `json:"msg_id,omitempty"`
	Relay string `json:"relay,omitempty"`
}

// Notifier posts one drain message per session per host transition.
type Notifier struct {
	Store model.Store
	// Post sends body to url and returns the HTTP status and reply body. A
	// non-nil error means the exchange did not complete. The caller owns the
	// timeout (main uses an http.Client with 10 s).
	Post      func(ctx context.Context, url string, body []byte) (status int, resp []byte, err error)
	RelayPort int // default DefaultRelayPort
	FromHost  string
	Now       func() time.Time
	Logf      func(string, ...any)
	Evidence  func(Event)
	// Sleep waits d or until ctx ends; nil means a real timer. Tests inject one.
	Sleep func(ctx context.Context, d time.Duration)

	mu       sync.Mutex
	notified map[string]*told     // hid -> sessions told for one state_since
	skipped  map[string]time.Time // hid -> state_since a no-address skip was recorded for
	stale    map[string]time.Time // hid -> state_since a stale-list deferral was recorded for
	quiet    map[string]time.Time // hid -> state_since a quiet-drain skip was recorded for
}

// told is the set of sessions already messaged for one (hid, state_since).
type told struct {
	since    time.Time
	sessions map[string]bool
}

func (n *Notifier) now() time.Time {
	if n.Now != nil {
		return n.Now()
	}
	return time.Now()
}

func (n *Notifier) logf(format string, args ...any) {
	if n.Logf != nil {
		n.Logf(format, args...)
	}
}

func (n *Notifier) sleep(ctx context.Context, d time.Duration) {
	if n.Sleep != nil {
		n.Sleep(ctx, d)
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func (n *Notifier) port() int {
	if n.RelayPort > 0 {
		return n.RelayPort
	}
	return DefaultRelayPort
}

func (n *Notifier) record(ev Event) {
	n.logf("drain: host=%s session=%s verdict=%s http=%d reason=%s", ev.Hid, ev.SessionID, ev.Verdict, ev.HTTPStatus, ev.Reason)
	if n.Evidence != nil {
		n.Evidence(ev)
	}
}

// address returns the host part to dial: MagicDNS name, else tailnet IP.
func address(h model.Host) string {
	if a := strings.TrimSuffix(strings.TrimSpace(h.MagicDNS), "."); a != "" {
		return a
	}
	return strings.TrimSpace(h.TailnetIP)
}

// Address is the host part the controller dials for h's relay: the MagicDNS
// name, else the tailnet IP, empty when the host has neither.
func Address(h model.Host) string { return address(h) }

func notifiable(state string) bool { return state == model.HostDraining || state == model.HostMobile }

// Check reads every host snapshot and, for each host in state draining or
// mobile, messages the sessions it has not yet told for that host's current
// state_since. Every session gets its own post and its own recorded verdict:
// one session's transport failure does not stop the posts to the others. It
// never retries within one state_since: a failed post is recorded and left.
// A host whose session list is stale (its relay has not published within
// model.SessionsStaleOver) is not messaged at all: the deferral is recorded
// once and the sessions are told on the first check that sees a fresh list,
// so nobody is messaged from a list that may name ended sessions or miss new
// ones. Sessions that appear later on the same draining host are told once as
// they appear. A host that leaves the state is forgotten, so a later drain
// notifies again. A draining host whose operator asked for a quiet drain
// (notify=false) is recorded once and not messaged. Check never stops, signals or changes anything.
func (n *Notifier) Check(ctx context.Context) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.notified == nil {
		n.notified = map[string]*told{}
		n.skipped = map[string]time.Time{}
	}
	if n.stale == nil {
		n.stale = map[string]time.Time{}
	}
	if n.quiet == nil {
		n.quiet = map[string]time.Time{}
	}
	snaps, err := n.Store.Snapshots(ctx)
	if err != nil {
		return fmt.Errorf("drain: snapshots: %w", err)
	}
	sort.Slice(snaps, func(i, j int) bool { return snaps[i].Host.Hid < snaps[j].Host.Hid })
	var firstErr error
	for _, sn := range snaps {
		h := sn.Host
		if !notifiable(h.State) {
			delete(n.notified, h.Hid)
			delete(n.skipped, h.Hid)
			delete(n.stale, h.Hid)
			delete(n.quiet, h.Hid)
			continue
		}
		if h.State == model.HostDraining && h.QuietDrain {
			// The operator drained with notify=false: nobody is messaged. The record
			// of who was told stays, so turning notify back on tells only the rest.
			if !n.quiet[h.Hid].Equal(h.StateSince) {
				n.quiet[h.Hid] = h.StateSince
				n.record(Event{
					At: n.now(), Hid: h.Hid, State: h.State, StateSince: h.StateSince, Verdict: VerdictSkipped,
					Reason: "quiet drain (notify=false): sessions are not messaged",
				})
			}
			continue
		}
		delete(n.quiet, h.Hid) // notify is on again: a later quiet stretch is recorded again
		if err := n.checkHost(ctx, h); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (n *Notifier) checkHost(ctx context.Context, h model.Host) error {
	if cur := n.notified[h.Hid]; cur != nil && !cur.since.Equal(h.StateSince) {
		delete(n.notified, h.Hid) // a new transition: tell everyone again
	}
	now := n.now()
	addr := address(h)
	if addr == "" {
		if !n.skipped[h.Hid].Equal(h.StateSince) {
			n.skipped[h.Hid] = h.StateSince
			n.record(Event{
				At: now, Hid: h.Hid, State: h.State, StateSince: h.StateSince, Verdict: VerdictSkipped,
				Reason: "host has no magicdns name and no tailnet ip",
			})
		}
		return nil
	}
	sessions, stale, err := n.Store.Sessions(ctx, h.Hid, now)
	if err != nil {
		return fmt.Errorf("drain: sessions of %s: %w", h.Hid, err)
	}
	if stale {
		// Nobody is marked told: the sessions are messaged once a fresh list
		// arrives. The deferral is recorded once per stale stretch.
		if !n.stale[h.Hid].Equal(h.StateSince) {
			n.stale[h.Hid] = h.StateSince
			n.record(Event{
				At: now, Hid: h.Hid, State: h.State, StateSince: h.StateSince, Verdict: VerdictSkipped,
				Reason: fmt.Sprintf("session list stale (the host's relay has not published within %s); deferred until a fresh list arrives", model.SessionsStaleOver),
			})
		}
		return nil
	}
	delete(n.stale, h.Hid) // fresh again: a later stale stretch is recorded again
	cur := n.notified[h.Hid]
	if cur == nil {
		cur = &told{since: h.StateSince, sessions: map[string]bool{}}
		n.notified[h.Hid] = cur
	}
	text := Message(h)
	sent := 0
	for _, se := range sessions {
		if se.SessionID == "" || cur.sessions[se.SessionID] {
			continue
		}
		cur.sessions[se.SessionID] = true // marked before the post: no retry, whatever happens
		if sent >= relayBurst {
			n.sleep(ctx, relayPace) // past the relay's burst: one post per second
		}
		// Each session is attempted: an UNREACHABLE for one is that post's
		// outcome, recorded as attempted, and says nothing about the next.
		n.record(n.send(ctx, h, addr, se.SessionID, text))
		sent++
	}
	return nil
}

func (n *Notifier) send(ctx context.Context, h model.Host, addr, sessionID, text string) Event {
	ev := Event{At: n.now(), Hid: h.Hid, State: h.State, StateSince: h.StateSince, SessionID: sessionID}
	base := "http://" + net.JoinHostPort(addr, strconv.Itoa(n.port()))
	endpoint := base + "/v1/inbox/" + url.PathEscape(sessionID)
	body, err := json.Marshal(relay.Inbound{FromHost: n.FromHost, FromSession: "fleet-controller", FromName: "fleet-controller", Body: text})
	if err != nil {
		ev.Verdict, ev.Reason = VerdictUnknown, "could not encode the message: "+err.Error()
		return ev
	}
	if n.Post == nil {
		ev.Verdict, ev.Reason = VerdictUnreachable, "no Post function configured"
		return ev
	}
	status, resp, err := n.Post(ctx, endpoint, body)
	ev.HTTPStatus = status
	if err != nil {
		ev.Verdict, ev.Reason = VerdictUnreachable, err.Error()
		return ev
	}
	var res relay.Result
	if err := json.NewDecoder(bytes.NewReader(resp)).Decode(&res); err != nil || res.Verdict == "" {
		ev.Verdict, ev.Reason = VerdictUnknown, fmt.Sprintf("relay answered HTTP %d with a body that is not a result", status)
		return ev
	}
	ev.Verdict, ev.Reason = res.Verdict, res.Reason
	if res.MsgID != "" {
		ev.MsgID, ev.Relay = res.MsgID, base
	}
	if res.Verdict == "QUEUED" {
		ev.Reason = strings.TrimSpace("queued by the relay, not shown delivered or read. " + res.Reason)
	}
	return ev
}

// Message is the text posted to each session.
func Message(h model.Host) string {
	what := "draining"
	if h.State == model.HostMobile {
		what = "draining as mobile"
	}
	return fmt.Sprintf("host %s is %s (reason %s, since %s): no new placements will land here; "+
		"your session is not being stopped or migrated; checkpoint your work (commit your branch, write your handoff) "+
		"and expect no new fleet_run placements on this host.",
		h.Hid, what, cleanReason(h.StateReason), pacific(h.StateSince))
}

// cleanReason makes the stored reason safe to quote on one line.
func cleanReason(r string) string {
	r = strings.Map(func(c rune) rune {
		if unicode.IsControl(c) {
			return ' '
		}
		return c
	}, strings.TrimSpace(r))
	if r == "" {
		return "none given"
	}
	if utf8.RuneCountInString(r) > maxReason {
		r = string([]rune(r)[:maxReason])
	}
	return r
}

// Pacific renders t in US Pacific time, 12-hour, with the zone (shared with
// the completion notifier).
func Pacific(t time.Time) string { return pacific(t) }

// pacific renders t in US Pacific time, 12-hour, with the zone.
func pacific(t time.Time) string {
	if t.IsZero() {
		return "an unknown time"
	}
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		return t.UTC().Format("Jan 2, 2006 3:04 PM") + " UTC"
	}
	return t.In(loc).Format("Jan 2, 2006 3:04 PM MST")
}
