package relayrev

import (
	"context"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// countingFetch answers every URL with a valid build and records which MagicDNS
// names were requested, so a test can say exactly who was (not) polled.
func countingFetch() (Fetch, func() []string) {
	var mu sync.Mutex
	var got []string
	f := func(_ context.Context, url string) (int, []byte, error) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, strings.TrimPrefix(strings.SplitN(url, ":7420", 2)[0], "http://"))
		return 200, []byte(okBody), nil
	}
	return f, func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := append([]string(nil), got...)
		sort.Strings(out)
		return out
	}
}

func enrolledStore() *snapStore {
	mk := func(hid, name, alias string) model.HostSnapshot {
		return model.HostSnapshot{Host: model.Host{
			Hid: hid, RegistryName: name, SSHAlias: alias, Tag: model.TagAgentHost, MagicDNS: hid + ".example",
		}}
	}
	return &snapStore{snaps: []model.HostSnapshot{
		mk("node-1", "studio-host", "node-1"),
		mk("node-2", "studio-host-2", "node-2"),
		mk("node-3", "studio-host-3", "node-3"),
	}}
}

func pollWith(t *testing.T, enrolled []string) (*Poller, []string) {
	t.Helper()
	f, polled := countingFetch()
	p := newPoller(enrolledStore(), f, &clock{t: t0})
	p.Enrolled = enrolled
	if err := p.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	return p, polled()
}

func TestEnrolledEmptyPollsEveryAgentHost(t *testing.T) {
	p, polled := pollWith(t, ParseEnrolled(" , "))
	if want := []string{"node-1.example", "node-2.example", "node-3.example"}; !reflect.DeepEqual(polled, want) {
		t.Fatalf("polled %v, want %v", polled, want)
	}
	if !p.Applicable(model.Host{Hid: "anything"}) {
		t.Fatal("empty Enrolled must make every host applicable")
	}
}

func TestEnrolledListedHostIsPolled(t *testing.T) {
	p, polled := pollWith(t, ParseEnrolled("node-1"))
	if want := []string{"node-1.example"}; !reflect.DeepEqual(polled, want) {
		t.Fatalf("polled %v, want %v", polled, want)
	}
	if _, ok := p.Observation("node-1"); !ok {
		t.Fatal("listed host has no observation")
	}
}

// TestEnrolledUnlistedAgentHostIsNotFetched: the counting fake sees no request
// for node-3, and the poller keeps no observation for it.
func TestEnrolledUnlistedAgentHostIsNotFetched(t *testing.T) {
	p, polled := pollWith(t, ParseEnrolled("studio-host,studio-host-2"))
	if want := []string{"node-1.example", "node-2.example"}; !reflect.DeepEqual(polled, want) {
		t.Fatalf("polled %v, want %v", polled, want)
	}
	if _, ok := p.Observation("node-3"); ok {
		t.Fatal("unlisted host has an observation")
	}
	if p.Applicable(model.Host{Hid: "node-3", RegistryName: "studio-host-3", SSHAlias: "node-3", Tag: model.TagAgentHost}) {
		t.Fatal("node-3 must not be applicable")
	}
}

func TestEnrolledMatchIsCaseInsensitiveOnEveryName(t *testing.T) {
	list := ParseEnrolled(" STUDIO-HOST , Node-2,studio-host-3 ")
	for _, tc := range []struct {
		name string
		h    model.Host
		want bool
	}{
		{"registry name, upper-case entry", model.Host{Hid: "zz1", RegistryName: "studio-host"}, true},
		{"hid, mixed-case entry", model.Host{Hid: "NODE-2"}, true},
		{"ssh alias", model.Host{Hid: "zz3", RegistryName: "x", SSHAlias: "STUDIO-HOST-3"}, true},
		{"no name listed", model.Host{Hid: "node-4", RegistryName: "studio-host-4", SSHAlias: "node-4"}, false},
		{"empty names never match", model.Host{}, false},
	} {
		p := &Poller{Enrolled: list}
		if got := p.Applicable(tc.h); got != tc.want {
			t.Errorf("%s: Applicable = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestEnrolledForgetsHostRemovedFromList: a host that stops being enrolled
// loses its stored observation, so /v1/hosts cannot keep serving a stale build.
func TestEnrolledForgetsHostRemovedFromList(t *testing.T) {
	f, _ := countingFetch()
	c := &clock{t: t0}
	p := newPoller(enrolledStore(), f, c)
	if err := p.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.Observation("node-3"); !ok {
		t.Fatal("node-3 not polled before narrowing")
	}
	p.Enrolled = ParseEnrolled("node-1")
	if err := p.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.Observation("node-3"); ok {
		t.Fatal("node-3 observation survived leaving the list")
	}
}
