package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/discover"
)

func TestVerifiedExecutionNeedsQualifiedSourceAndDestination(t *testing.T) {
	if strictIntakePaused {
		t.Skip("strict intake paused")
	}
	const dst = "00000000-0000-4000-8000-000000000001"
	const src = "00000000-0000-4000-8000-000000000002"
	const listOnly = "00000000-0000-4000-8000-000000000003"
	f := newFix(t, nil, nil)
	r := f.r
	r.mailbox = testMailbox(t)
	r.bindingProc.Root = t.TempDir()
	dir := filepath.Join(r.bindingProc.Root, "501")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "stat"), []byte("501 (codex) S "+strings.Repeat("0 ", 18)+"123"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte("codex\x00app-server\x00"), 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	r.cfg.ProviderBindings = filepath.Join(t.TempDir(), "bindings.json")
	evidence := discover.ProviderBindings{Schema: "fleet.provider-bindings.v1", Host: r.cfg.Host, Source: "native-session-owner", ObservedAt: now, ExpiresAt: now.Add(5 * time.Minute)}
	for _, id := range []string{dst, src} {
		evidence.Bindings = append(evidence.Bindings, discover.ProviderBinding{Provider: discover.ToolCodex, ThreadID: id, PID: 501, ProcStart: "123", MailboxConsent: true})
	}
	b, err := json.Marshal(evidence)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.cfg.ProviderBindings, b, 0600); err != nil {
		t.Fatal(err)
	}
	locals, err := discover.BindNativeOwners(r.cfg.ProviderBindings, r.cfg.Host, r.bindingProc, now, nil)
	if err != nil || len(locals) != 2 {
		t.Fatal(locals, err)
	}
	bare := locals[0]
	bare.SessionID, bare.ThreadID, bare.Name, bare.MailboxEnabled, bare.IdentitySource = listOnly, listOnly, "listed", false, ""
	r.locals = append(locals, bare)
	addr := strings.TrimPrefix(f.srv.URL, "http://")
	send := func(target, from string) (Result, int) {
		t.Helper()
		res, code, err := PostInbox(context.Background(), nil, addr, target, Inbound{RequireReply: true, FromHost: r.cfg.Host, FromSession: from, FromName: "sender", Body: "fixture", MsgID: "m-" + target[len(target)-2:] + from[len(from)-2:], CorrelationID: "c-" + target[len(target)-2:] + from[len(from)-2:]})
		if err != nil {
			t.Fatal(err)
		}
		return res, code
	}
	if res, code := send(dst, src); code != 202 || res.Verdict != "ACCEPTED" {
		t.Fatalf("qualified pair refused: %d %+v", code, res)
	}
	written := len(r.mailbox.messages)
	for _, c := range []struct{ name, target, from string }{
		{"list-only destination", listOnly, src},
		{"list-only source", dst, listOnly},
		{"unknown local source", dst, "00000000-0000-4000-8000-0000000000ff"},
	} {
		res, code := send(c.target, c.from)
		if code != 409 || res.Verdict != "REFUSED" || len(r.mailbox.messages) != written {
			t.Fatalf("%s: %d %+v writes=%d/%d", c.name, code, res, len(r.mailbox.messages), written)
		}
	}
}

func TestListedWithoutLocalPreservesUnknown(t *testing.T) {
	f := newFix(t, nil, nil)
	f.r.mu.Lock()
	f.r.locals = nil // reproduce report/local identity disagreement without a send retry
	f.r.mu.Unlock()
	response, err := http.Get(f.srv.URL + "/v1/sessions")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var listed sessionsSnapshot
	if err := json.NewDecoder(response.Body).Decode(&listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Sessions) == 0 || listed.Sessions[0].SessionID != "sid-a" || listed.Discovery.State != "success" {
		t.Fatalf("%+v", listed)
	}
	res, code := post(t, f.srv.URL, Inbound{FromHost: "node-1", FromSession: "sender", Body: "one attempt", MsgID: "sid-a"})
	if code != 503 || res.Verdict != "UNKNOWN" || res.Stage != "resolve" || res.Delivery != "not_attempted" || res.ReceiverHost != "node-2" || res.Target != "sid-a" || res.Discovery == nil || !res.Discovery.ObservedAt.Equal(listed.ObservedAt) || res.Discovery.Generation != listed.Discovery.Generation {
		t.Fatalf("%d %+v", code, res)
	}
	select {
	case <-f.got:
		t.Fatal("inconsistent listed identity was dialed")
	default:
	}
}

func TestListedIDWithoutLocalNeverFallsBackToAnotherName(t *testing.T) {
	f := newFix(t, nil, nil)
	f.r.mu.Lock()
	// The listed ID lost its private row. Another session's display name is
	// identical to that ID and even has mailbox consent: it must not receive.
	other := f.r.locals[1]
	other.Name, other.MailboxEnabled = "sid-a", true
	f.r.locals = []discover.Local{other}
	f.r.mu.Unlock()
	res, code := post(t, f.srv.URL, Inbound{FromHost: "node-1", FromSession: "sender", Body: "wrong recipient control", MsgID: "sid-a"})
	if code != 503 || res.Verdict != "UNKNOWN" || res.Stage != "resolve" || res.ToSession != "" || res.Delivery != "not_attempted" {
		t.Fatalf("listed ID fell back to another name: %d %+v", code, res)
	}
	select {
	case <-f.got:
		t.Fatal("another session was dialed")
	default:
	}
}

func TestAbsenceRequiresFreshCompleteDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		at          time.Time
		errors      []string
		code        int
	}{
		{"fresh complete", "success", time.Now(), nil, 404},
		{"zero timestamp", "unknown", time.Time{}, nil, 503},
		{"future", "unknown", time.Now().Add(time.Hour), nil, 503},
		{"stale", "stale", time.Now().Add(-time.Hour), nil, 503},
		{"partial", "partial", time.Now(), []string{"source unavailable"}, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFix(t, nil, nil)
			f.r.mu.Lock()
			f.r.report.ObservedAt, f.r.report.Errors = tc.at, tc.errors
			f.r.mu.Unlock()
			res, code := post(t, f.srv.URL, Inbound{FromHost: "node-1", FromSession: "sender", Body: "no retry", MsgID: "absent"})
			want := "UNKNOWN"
			if tc.code == 404 {
				want = "NO_SESSION"
			}
			if code != tc.code || res.Verdict != want || res.Discovery == nil || res.Discovery.State != tc.state || res.Delivery != "not_attempted" || res.Reply != "not_observed" {
				t.Fatalf("%d %+v", code, res)
			}
		})
	}
}

func TestTargetExactIDPrecedenceAndDuplicateAmbiguity(t *testing.T) {
	f := newFix(t, nil, nil)
	f.r.mu.Lock()
	f.r.locals[1].Name = "sid-a" // another session's name must not steal an ID
	f.r.mu.Unlock()
	if local, why, _ := f.r.resolveTarget("sid-a"); why != "" || local.SessionID != "sid-a" {
		t.Fatalf("%+v %s", local, why)
	}
	f.r.mu.Lock()
	f.r.locals = append(f.r.locals, f.r.locals[0])
	f.r.mu.Unlock()
	if _, why, _ := f.r.resolveTarget("sid-a"); why != "AMBIGUOUS" {
		t.Fatalf("duplicate ID chose an arbitrary process: %s", why)
	}
	res, code := post(t, f.srv.URL, Inbound{FromHost: "node-1", FromSession: "sender", Body: "no arbitrary route", MsgID: "sid-a"})
	if code != 409 || res.Verdict != "AMBIGUOUS" {
		t.Fatalf("%d %+v", code, res)
	}
}

func TestListedIdentityCanDisappearInNextDiscovery(t *testing.T) {
	f := newFix(t, nil, nil)
	f.r.mu.Lock()
	f.r.report.ObservedAt = time.Now().Add(-time.Second)
	f.r.mu.Unlock()
	listed := f.r.sessionSnapshot()
	f.r.disc = func(context.Context) (discover.Report, []discover.Local) {
		return discover.Report{Schema: discover.Schema, Host: "node-2", ObservedAt: time.Now()}, nil
	}
	f.r.Rescan(context.Background())
	res, code := post(t, f.srv.URL, Inbound{FromHost: "node-1", FromSession: "sender", Body: "do not fall back to name", MsgID: "sid-a"})
	if res.Discovery == nil || !res.Discovery.ObservedAt.After(listed.ObservedAt) || res.Discovery.Generation != listed.Discovery.Generation+1 || code != 404 || res.Verdict != "NO_SESSION" {
		t.Fatalf("%d %+v", code, res)
	}
}

func TestResolutionEvidenceDoesNotOverrideRefusal(t *testing.T) {
	f := newFix(t, nil, nil)
	setInbound(f, "sid-a", discover.InboundRefuse, discover.InboundSourceUser, "refuse")
	res, code := post(t, f.srv.URL, Inbound{FromHost: "node-1", FromSession: "sender", Body: "never dial", MsgID: "sid-a"})
	if code != 502 || res.Verdict != "REFUSED_BY_RECEIVER" || res.Discovery == nil {
		t.Fatalf("%d %+v", code, res)
	}
	select {
	case <-f.got:
		t.Fatal("refused receiver was dialed")
	default:
	}
}

func TestUnreadableCandidatesAreNotEvidenceOfAbsence(t *testing.T) {
	for _, reason := range []string{"liveness UNKNOWN: unavailable", "no procStart; liveness undeterminable", "unreadable: denied", "not json: incomplete", "pid dead or reused (starttime mismatch)", "spare pool process (unclaimed bg-spare), hidden like ListAgents"} {
		t.Run(reason, func(t *testing.T) {
			f := newFix(t, nil, nil)
			f.r.mu.Lock()
			f.r.report.Skipped = []discover.Skipped{{Source: "/private/path/not/exposed", Reason: reason}}
			f.r.mu.Unlock()
			_, why, snapshot := f.r.resolveTarget("absent")
			definiteSkip := reason == "pid dead or reused (starttime mismatch)" || reason == "spare pool process (unclaimed bg-spare), hidden like ListAgents"
			if definiteSkip {
				if why != "NO_SESSION" || snapshot.State != "success" {
					t.Fatalf("definite skip not absence: %s %+v", why, snapshot)
				}
			} else if why != "UNKNOWN" || snapshot.State != "partial" || len(snapshot.Issues) != 1 || snapshot.Issues[0].Code != "source_unavailable" {
				t.Fatalf("unknown skip became absence: %s %+v", why, snapshot)
			}
		})
	}
}

func TestStaleKnownIdentityIsNotDialed(t *testing.T) {
	f := newFix(t, nil, nil)
	f.r.mu.Lock()
	f.r.report.ObservedAt = time.Now().Add(-time.Hour)
	f.r.mu.Unlock()
	res, code := post(t, f.srv.URL, Inbound{FromHost: "node-1", FromSession: "sender", Body: "stale target", MsgID: "sid-a"})
	if code != 503 || res.Verdict != "UNKNOWN" || res.Stage != "resolve" || res.Delivery != "not_attempted" {
		t.Fatalf("%d %+v", code, res)
	}
	select {
	case <-f.got:
		t.Fatal("stale identity was dialed")
	default:
	}
}

func TestResolutionAndDeliveryFailuresStayDistinct(t *testing.T) {
	f := newFix(t, nil, nil)
	for _, tc := range []struct {
		target, verdict, stage string
		code                   int
	}{
		{"absent", "NO_SESSION", "resolve", 404},
		{"sid-d", "NO_SESSION", "dispatch", 409}, // row exists, no endpoint
		{"sid-c", "UNKNOWN", "deliver", 504},     // cached socket disappeared
	} {
		res, code := post(t, f.srv.URL, Inbound{FromHost: "node-1", FromSession: "sender", Body: "fixture " + tc.target, MsgID: tc.target})
		if code != tc.code || res.Verdict != tc.verdict || res.Stage != tc.stage || res.Target != tc.target || res.ReceiverHost != "node-2" || res.Discovery == nil {
			t.Fatalf("%s: %d %+v", tc.target, code, res)
		}
		if tc.stage == "resolve" && res.Delivery != "not_attempted" {
			t.Fatalf("resolve failure claimed an attempt: %+v", res)
		}
		if tc.stage == "deliver" && res.Delivery != "unknown" {
			t.Fatalf("native attempt outcome was invented: %+v", res)
		}
	}
}

func TestPartialScanDoesNotInventConsentOrBlockKnownRefusal(t *testing.T) {
	f := newFix(t, nil, nil)
	f.r.mu.Lock()
	f.r.report.Errors = []string{"provider binding metadata stale or wrong owner/host"}
	f.r.mu.Unlock()
	setInbound(f, "sid-a", discover.InboundRefuse, discover.InboundSourceUser, "refuse")
	res, code := post(t, f.srv.URL, Inbound{FromHost: "node-1", FromSession: "sender", Body: "partial known refusal", MsgID: "sid-a"})
	if code != 502 || res.Verdict != "REFUSED_BY_RECEIVER" || res.Stage != "dispatch" || res.Discovery == nil || res.Discovery.State != "partial" || res.Discovery.Issues[0].Code != "metadata_stale_or_wrong_owner_host" {
		t.Fatalf("%d %+v", code, res)
	}
}
