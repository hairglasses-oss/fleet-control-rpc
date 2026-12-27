package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// network reach is not authority. These nodes all pass whois, as an
// admin-owned untagged laptop (studio-host-5) did.
const (
	addrUntagged = "198.51.100.40:41000"
	addrSvcB02   = "198.51.100.20:41000"
)

func authzRig(t *testing.T) *rig {
	t.Helper()
	r := rigWithHost(t, &fakeLauncher{res: agent.LaunchResult{State: "started"}}, chosen("node-2"))
	wt := StaticWhois{}
	for k, v := range whoisTable {
		wt[k] = v
	}
	wt["198.51.100.40"] = Node{Name: "studio-host-5", IP: "198.51.100.40"}
	wt["198.51.100.20"] = Node{Name: "unraid", Tags: []string{"tag:svc"}, IP: "198.51.100.20"}
	r.srv.Whois = wt
	r.h = r.srv.Handler()
	return r
}

// TestUntaggedCallerRefusedEverywhere is the table: every route but
// healthz answers 403 to an untagged node, and nothing reaches the store.
func TestUntaggedCallerRefusedEverywhere(t *testing.T) {
	routes := []struct{ method, path, body string }{
		{"GET", "/v1/hosts", ""},
		{"GET", "/v1/services", ""},
		{"GET", "/metrics", ""},
		{"GET", "/v1/placements", ""},
		{"GET", "/v1/placements/p1", ""},
		{"DELETE", "/v1/placements/p1", ""},
		{"GET", "/v1/sessions", ""},
		{"GET", "/v1/resolve?name=node-2", ""},
		{"GET", "/v1/fleet", ""},
		{"GET", "/v1/accounting/sessions", ""},
		{"POST", "/v1/run", ""},
		{"PUT", "/v1/hosts/node-2", "{}"},
		{"POST", "/v1/hosts/node-2/heartbeat", "{}"},
		{"PUT", "/v1/hosts/node-2/sessions", "{}"},
		{"PUT", "/v1/hosts/node-2/providers", "{}"},
		{"POST", "/v1/hosts/node-2/drain", "{}"},
		{"POST", "/v1/hosts/node-2/undrain", "{}"},
		{"POST", "/v1/hosts/node-2/spend", "{}"},
		{"GET", "/no/such/route", ""},
	}
	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			r := authzRig(t)
			var body any
			if rt.path == "/v1/run" {
				body = runReq(nil)
			} else if rt.body != "" {
				body = rt.body
			}
			w := r.do(rt.method, rt.path, addrUntagged, body)
			if w.Code != http.StatusForbidden {
				t.Fatalf("code %d %q, want 403", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), "node studio-host-5 is untagged") {
				t.Errorf("body %q", w.Body.String())
			}
			if c := r.store.calls(); len(c) != 0 {
				t.Errorf("refused call reached the store: %v", c)
			}
		})
	}
	r := authzRig(t)
	if w := r.do("GET", "/v1/healthz", addrUntagged, nil); w.Code != http.StatusOK {
		t.Errorf("healthz from an untagged node: %d, want 200", w.Code)
	}
}

// TestRunNeedsAgentHostOrSvc: mobile may read but never place; svc may place.
func TestRunNeedsAgentHostOrSvc(t *testing.T) {
	r := authzRig(t)
	if w := r.do("GET", "/v1/hosts", addrMobile, nil); w.Code != http.StatusOK {
		t.Errorf("mobile read /v1/hosts: %d %q, want 200", w.Code, w.Body.String())
	}
	w := r.do("POST", "/v1/run", addrMobile, runReq(nil))
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "may not place work") {
		t.Fatalf("mobile run: %d %q, want 403", w.Code, w.Body.String())
	}
	if len(r.store.order) != 0 {
		t.Fatalf("mobile run created placements %v", r.store.order)
	}
	r = authzRig(t)
	if w := r.do("POST", "/v1/run", addrSvcB02, runReq(nil)); w.Code != http.StatusCreated {
		t.Fatalf("svc run: %d %q, want 201", w.Code, w.Body.String())
	}
}

// TestRunHolderPrefixIsWhoisName: the self-asserted host part is replaced.
func TestRunHolderPrefixIsWhoisName(t *testing.T) {
	cases := map[string]string{
		"node-1/api-worker":    "studio-host/api-worker",
		"evil-host/api-worker": "studio-host/api-worker",
		"api-worker":           "studio-host/api-worker",
		"x/y/z":                "studio-host/y/z",
		"node-1/":              "studio-host",
	}
	for in, want := range cases {
		r := authzRig(t)
		w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["holder"] = in }))
		if w.Code != http.StatusCreated {
			t.Fatalf("%q: code %d %q", in, w.Code, w.Body.String())
		}
		if len(r.store.acquires) != 1 || strings.Split(r.store.acquires[0], "|")[2] != want {
			t.Errorf("holder %q -> acquires %v, want holder %q", in, r.store.acquires, want)
		}
	}
}

func TestRunRefusesSharedCwd(t *testing.T) {
	cases := map[string]bool{ // cwd -> refused
		"/shared":                    true,
		"/shared/":                   true,
		"/shared/models":             true,
		"/shared/reference/repo":     true,
		"/shared/../shared/x":        true,
		"/shared/handoff":            false,
		"/shared/handoff/node-2/abc": false,
		"/shared/handoffx":           true,
		"/sharedx/work":              false,
		"/data/work":                 false,
		"":                           false,
	}
	for cwd, refused := range cases {
		r := authzRig(t)
		w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["cwd"] = cwd }))
		if refused && (w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "cwd under /shared")) {
			t.Errorf("cwd %q: %d %q, want 400", cwd, w.Code, w.Body.String())
		}
		if !refused && w.Code != http.StatusCreated {
			t.Errorf("cwd %q: %d %q, want 201", cwd, w.Code, w.Body.String())
		}
	}
}

func TestRunMemoryClampedToHostClass(t *testing.T) {
	cases := []struct {
		class     string
		max, high int64
		wantMax   int64
		wantHigh  int64
	}{
		{"xl", 64 << 30, 0, 24 << 30, agent.DefaultMemoryHigh}, // 96 GiB / 4
		{"l", 64 << 30, 40 << 30, 12 << 30, 10 << 30},          // 48 GiB / 4; high cut to 5/6 of max
		{"m", 0, 0, 6 << 30, 5 << 30},                          // 24 GiB / 4 = floor; default 12 GiB clamped
		{"m", 4 << 30, 3 << 30, 4 << 30, 3 << 30},              // below the cap: kept
		{"", 16 << 30, 0, agent.DefaultMemoryMax, agent.DefaultMemoryHigh},
	}
	for _, c := range cases {
		l := &fakeLauncher{res: agent.LaunchResult{State: "started"}}
		r := rigWithHost(t, l, chosen("node-2"))
		if c.class != "" {
			r.store.snaps[0].Labels = map[string]model.Label{"mem": {Axis: "mem", Value: c.class}}
		}
		w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) {
			if c.max != 0 {
				m["memory_max_bytes"] = c.max
			}
			if c.high != 0 {
				m["memory_high_bytes"] = c.high
			}
		}))
		if w.Code != http.StatusCreated || len(l.specs) != 1 {
			t.Fatalf("class %q: %d %q", c.class, w.Code, w.Body.String())
		}
		if s := l.specs[0]; s.MemoryMaxBytes != c.wantMax || s.MemoryHighBytes != c.wantHigh {
			t.Errorf("class %q max %d high %d: got max %d high %d, want %d %d", c.class, c.max, c.high, s.MemoryMaxBytes, s.MemoryHighBytes, c.wantMax, c.wantHigh)
		}
	}
}

func TestRunAttachIsFullSSHLine(t *testing.T) {
	r := authzRig(t)
	r.store.snaps[0].Host.SSHAlias = "node-2"
	w := r.do("POST", "/v1/run", addrNode1, runReq(nil))
	if w.Code != http.StatusCreated {
		t.Fatalf("code %d %q", w.Code, w.Body.String())
	}
	b := decode(t, w)
	id := onlyID(t, r)
	if b["attach"] != "ssh -t node-2 tmux -L agent-"+id+" attach" || b["attach_hint"] != "tmux -L agent-"+id+" attach" {
		t.Errorf("attach %q attach_hint %q", b["attach"], b["attach_hint"])
	}
	// GET resolves the alias from the store: registry name when no ssh_alias.
	g := decode(t, r.do("GET", "/v1/placements/"+id, addrNode1, nil))
	if g["attach"] != "ssh -t studio-host-2 tmux -L agent-"+id+" attach" {
		t.Errorf("GET attach %q", g["attach"])
	}
}

// TestMemCapFloor: no current mem class sits below 24 GiB, so the 6 GiB
// floor is reached only through a smaller class; pin it with one.
func TestMemCapFloor(t *testing.T) {
	memClassRAM["tiny"] = 8 << 30
	defer delete(memClassRAM, "tiny")
	snap := &model.HostSnapshot{Labels: map[string]model.Label{"mem": {Axis: "mem", Value: "tiny"}}}
	if got := memCap(snap); got != memSeatFloor {
		t.Errorf("memCap(8 GiB host) = %d, want floor %d", got, memSeatFloor)
	}
}
