// Package notify tells a job's requester that the job ended. On the
// first job-exit settlement the controller posts one plain-text message (state,
// exit code, artifact URL if any) to the holder's session through the relay on
// the holder's host, the same transport the drain notifier uses.
//
// The holder is "<whois node name>/<session>" (the host part is whois
// derived, never caller supplied). The message is text for a session to read;
// the relay delivers it as a peer message and nothing is executed. Nothing here
// retries: one settlement, one post, one recorded verdict.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/drain"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/relay"
)

// The relay's per-sender limit (see drain: a burst of 50, then one per second).
// Completion posts share the controller's sender identity with drain posts, so
// they keep a margin below the burst.
const (
	burst = 25
	pace  = time.Second
	// maxTold bounds the in-memory record of placements already messaged.
	maxTold = 4096
)

// Event is one recorded outcome. QUEUED means the relay accepted the message
// into its queue; it is never evidence that the session read it.
type Event struct {
	At          time.Time `json:"at"`
	PlacementID string    `json:"placement_id"`
	HolderHost  string    `json:"holder_host,omitempty"`
	Session     string    `json:"session,omitempty"`
	Verdict     string    `json:"verdict"`
	Reason      string    `json:"reason,omitempty"`
	HTTPStatus  int       `json:"http_status,omitempty"`
	// MsgID/Relay: as drain.Event (the delivery ledger polls them).
	MsgID string `json:"msg_id,omitempty"`
	Relay string `json:"relay,omitempty"`
}

// Completion posts one message per settled job placement.
type Completion struct {
	Store model.Store
	// Post sends body to url and returns the HTTP status and reply body; the
	// caller owns the timeout.
	Post      func(ctx context.Context, url string, body []byte) (status int, resp []byte, err error)
	RelayPort int // default drain.DefaultRelayPort
	FromHost  string
	Now       func() time.Time
	Logf      func(string, ...any)
	Evidence  func(Event)
	// Sleep waits d or until ctx ends; nil means a real timer.
	Sleep func(ctx context.Context, d time.Duration)

	mu     sync.Mutex
	told   map[string]bool
	order  []string
	tokens float64
	last   time.Time
}

func (c *Completion) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Completion) sleep(ctx context.Context, d time.Duration) {
	if c.Sleep != nil {
		c.Sleep(ctx, d)
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func (c *Completion) record(ev Event) Event {
	if c.Logf != nil {
		c.Logf("completion: placement=%s holder_host=%s verdict=%s http=%d reason=%s", ev.PlacementID, ev.HolderHost, ev.Verdict, ev.HTTPStatus, ev.Reason)
	}
	if c.Evidence != nil {
		c.Evidence(ev)
	}
	return ev
}

// take spends one send token, waiting for the next one when the burst is used
// up. Called with c.mu held, so posts are serialized.
func (c *Completion) take(ctx context.Context) {
	now := c.now()
	if c.last.IsZero() {
		c.tokens = burst
	} else if d := now.Sub(c.last); d > 0 {
		c.tokens += float64(d) / float64(pace)
		if c.tokens > burst {
			c.tokens = burst
		}
	}
	c.last = now
	if c.tokens < 1 {
		c.sleep(ctx, pace)
		c.tokens = 1
		c.last = c.now()
	}
	c.tokens--
}

// hostFor finds the fleet host a holder's node name refers to: its hid,
// registry name, ssh alias or the first label of its MagicDNS name.
func hostFor(snaps []model.HostSnapshot, node string) (model.Host, bool) {
	for _, sn := range snaps {
		h := sn.Host
		first, _, _ := strings.Cut(strings.TrimSpace(h.MagicDNS), ".")
		if node == h.Hid || node == h.RegistryName || node == h.SSHAlias || (first != "" && node == first) {
			return h, true
		}
	}
	return model.Host{}, false
}

// Message is the text posted to the holder. It carries the placement's own
// facts only: no command, cwd or environment.
func Message(p model.Placement, r accounting.ExitReceipt) string {
	artifact := "no artifact recorded"
	if r.ArtifactURL != nil {
		artifact = "artifact " + *r.ArtifactURL
	}
	ran := r.EndedAt.Sub(r.StartedAt).Round(time.Second)
	if ran < 0 {
		ran = 0
	}
	return fmt.Sprintf("fleet job %s on host %s ended: state %s, exit code %d, ran %s, ended %s; %s. "+
		"Sent by fleet-controller as plain text; it asks for nothing and approves nothing.",
		p.PlacementID, p.Hid, p.State, r.ExitCode, ran, drain.Pacific(r.EndedAt), artifact)
}

// JobExited posts the completion message for a job placement that was just
// settled by receipt r. It posts at most once per placement for the life of
// the process, never retries, and returns the recorded event. It changes no
// placement, lease or ledger state.
func (c *Completion) JobExited(ctx context.Context, p model.Placement, r accounting.ExitReceipt) Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	ev := Event{At: c.now(), PlacementID: p.PlacementID}
	if c.told == nil {
		c.told = map[string]bool{}
	}
	if c.told[p.PlacementID] {
		ev.Verdict, ev.Reason = drain.VerdictSkipped, "already messaged for this placement"
		return ev // a repeat is not recorded twice
	}
	c.told[p.PlacementID] = true // marked before the post: no retry, whatever happens
	c.order = append(c.order, p.PlacementID)
	if len(c.order) > maxTold {
		delete(c.told, c.order[0])
		c.order = c.order[1:]
	}
	if p.Kind != "job" {
		ev.Verdict, ev.Reason = drain.VerdictSkipped, "not a job placement"
		return c.record(ev)
	}
	node, session, _ := strings.Cut(strings.TrimSpace(p.Request.Holder), "/")
	ev.HolderHost, ev.Session = node, session
	if node == "" || session == "" {
		ev.Verdict, ev.Reason = drain.VerdictSkipped, "holder names no session"
		return c.record(ev)
	}
	snaps, err := c.Store.Snapshots(ctx)
	if err != nil {
		ev.Verdict, ev.Reason = drain.VerdictUnknown, "snapshots unreadable: "+err.Error()
		return c.record(ev)
	}
	h, ok := hostFor(snaps, node)
	if !ok {
		ev.Verdict, ev.Reason = drain.VerdictSkipped, "holder host is not a known fleet host"
		return c.record(ev)
	}
	addr := drain.Address(h)
	if addr == "" {
		ev.Verdict, ev.Reason = drain.VerdictSkipped, "holder host has no magicdns name and no tailnet ip"
		return c.record(ev)
	}
	if c.Post == nil {
		ev.Verdict, ev.Reason = drain.VerdictUnreachable, "no Post function configured"
		return c.record(ev)
	}
	port := c.RelayPort
	if port <= 0 {
		port = drain.DefaultRelayPort
	}
	body, err := json.Marshal(relay.Inbound{FromHost: c.FromHost, FromSession: "fleet-controller", FromName: "fleet-controller", Body: Message(p, r)})
	if err != nil {
		ev.Verdict, ev.Reason = drain.VerdictUnknown, "could not encode the message: "+err.Error()
		return c.record(ev)
	}
	c.take(ctx)
	base := "http://" + net.JoinHostPort(addr, strconv.Itoa(port))
	endpoint := base + "/v1/inbox/" + url.PathEscape(session)
	status, resp, err := c.Post(ctx, endpoint, body)
	ev.HTTPStatus = status
	if err != nil {
		ev.Verdict, ev.Reason = drain.VerdictUnreachable, err.Error()
		return c.record(ev)
	}
	var res relay.Result
	if err := json.NewDecoder(bytes.NewReader(resp)).Decode(&res); err != nil || res.Verdict == "" {
		ev.Verdict, ev.Reason = drain.VerdictUnknown, fmt.Sprintf("relay answered HTTP %d with a body that is not a result", status)
		return c.record(ev)
	}
	ev.Verdict, ev.Reason = res.Verdict, res.Reason
	if res.MsgID != "" {
		ev.MsgID, ev.Relay = res.MsgID, base
	}
	if res.Verdict == "QUEUED" {
		ev.Reason = strings.TrimSpace("queued by the relay, not shown delivered or read. " + res.Reason)
	}
	return c.record(ev)
}
