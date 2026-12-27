package api

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/relayrev"
)

type fakeRelay map[string]relayrev.Observation

func (f fakeRelay) Observation(hid string) (relayrev.Observation, bool) {
	o, ok := f[hid]
	return o, ok
}

// TestHostsRelayShape: relay is omitted for a host never polled and for a
// server with no observer; present with revision, modified and observed_at; a
// failed poll keeps the revision and adds a short error.
func TestHostsRelayShape(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	at := time.Date(2026, 11, 8, 1, 0, 0, 0, time.UTC)
	mk := func(hid string) model.HostSnapshot {
		return model.HostSnapshot{Host: model.Host{Hid: hid, RegistryName: hid, Tag: model.TagAgentHost, State: model.HostUnverified}}
	}
	r.store.snaps = []model.HostSnapshot{mk("node-1"), mk("node-2"), mk("node-3"), mk("node-4")}
	get := func() []map[string]json.RawMessage {
		t.Helper()
		w := r.do("GET", "/v1/hosts", addrMobile, nil)
		if w.Code != 200 {
			t.Fatalf("code %d", w.Code)
		}
		var doc struct {
			Hosts []map[string]json.RawMessage `json:"hosts"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil || len(doc.Hosts) != 4 {
			t.Fatalf("doc %v %s", err, w.Body.String())
		}
		return doc.Hosts
	}
	for i, h := range get() {
		if _, ok := h["relay"]; ok {
			t.Fatalf("host %d has relay with no observer: %s", i, h["relay"])
		}
	}
	r.srv.Relay = fakeRelay{
		"node-1": {Revision: "12345678", Modified: false, ObservedAt: at},
		"node-2": {Revision: "12345678", Modified: true, ObservedAt: at, Error: "timeout"},
		"node-3": {ObservedAt: at, Error: "unreachable"},
	}
	hosts := get()
	want := []string{
		`{"state":"ok","revision":"12345678","modified":false,"observed_at":"2026-11-08T01:00:00Z"}`,
		`{"state":"error","revision":"12345678","modified":true,"observed_at":"2026-11-08T01:00:00Z","error":"timeout"}`,
		`{"state":"error","observed_at":"2026-11-08T01:00:00Z","error":"unreachable"}`,
	}
	for i, w := range want {
		if got := string(hosts[i]["relay"]); got != w {
			t.Fatalf("host %d relay = %s, want %s", i, got, w)
		}
	}
	if _, ok := hosts[3]["relay"]; ok {
		t.Fatalf("never-polled host has relay: %s", hosts[3]["relay"])
	}
}

// fakeEnrolledRelay is a RelayObserver that also reports which hosts have a
// relay, like relayrev.Poller with -relay-hosts set.
type fakeEnrolledRelay struct {
	fakeRelay
	enrolled map[string]bool
}

func (f fakeEnrolledRelay) Applicable(h model.Host) bool { return f.enrolled[h.Hid] }

// TestHostsRelayNotApplicable: an agent-host outside the enrolled list reads
// {"state":"not_applicable","reason":"not_enrolled"} and nothing else; polled
// hosts gain state ok or error beside the existing fields; an excluded host
// still has no relay object.
func TestHostsRelayNotApplicable(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	at := time.Date(2026, 11, 8, 1, 0, 0, 0, time.UTC)
	mk := func(hid, tag string) model.HostSnapshot {
		return model.HostSnapshot{Host: model.Host{Hid: hid, RegistryName: hid, Tag: tag, State: model.HostUnverified}}
	}
	r.store.snaps = []model.HostSnapshot{mk("node-1", model.TagAgentHost), mk("node-2", model.TagAgentHost), mk("node-3", model.TagAgentHost), mk("zlap", model.TagMobile)}
	r.srv.Relay = fakeEnrolledRelay{
		fakeRelay: fakeRelay{
			"node-1": {Revision: "12345678", ObservedAt: at},
			"node-2": {ObservedAt: at, Error: "unreachable"},
			// A stale observation for an unenrolled host must not leak through.
			"node-3": {Revision: "old", ObservedAt: at},
		},
		enrolled: map[string]bool{"node-1": true, "node-2": true},
	}
	w := r.do("GET", "/v1/hosts", addrMobile, nil)
	if w.Code != 200 {
		t.Fatalf("code %d", w.Code)
	}
	var doc struct {
		Hosts []map[string]json.RawMessage `json:"hosts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil || len(doc.Hosts) != 4 {
		t.Fatalf("doc %v %s", err, w.Body.String())
	}
	want := []string{
		`{"state":"ok","revision":"12345678","modified":false,"observed_at":"2026-11-08T01:00:00Z"}`,
		`{"state":"error","observed_at":"2026-11-08T01:00:00Z","error":"unreachable"}`,
		`{"state":"not_applicable","reason":"not_enrolled"}`,
	}
	for i, w := range want {
		if got := string(doc.Hosts[i]["relay"]); got != w {
			t.Fatalf("host %d relay = %s, want %s", i, got, w)
		}
	}
	if _, ok := doc.Hosts[3]["relay"]; ok {
		t.Fatalf("mobile host has relay: %s", doc.Hosts[3]["relay"])
	}
}
