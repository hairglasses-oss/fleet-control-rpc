package api

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

const (
	addrSvc     = "198.51.100.20:41000"
	addrNode1op = "198.51.100.1:41001"
	addrStrang  = "198.51.100.30:41000"
)

// drainRig is a rig whose whois also knows a tag:svc node and a user-owned
// node with no tag, and whose host node-2 is verified and active.
func drainRig(t *testing.T) *rig {
	t.Helper()
	r := newRig(t, &fakeLauncher{})
	r.srv.Whois = StaticWhois{
		"198.51.100.1":  {Name: "studio-host", Tags: []string{"tag:agent-host"}, IP: "198.51.100.1"},
		"198.51.100.9":  {Name: "laptop", Tags: []string{"tag:mobile"}, IP: "198.51.100.9"},
		"198.51.100.20": {Name: "unraid", Tags: []string{"tag:svc"}, IP: "198.51.100.20"},
		"198.51.100.30": {Name: "someone", Tags: nil, IP: "198.51.100.30"},
	}
	verified := t0.Add(-time.Hour)
	h := r.store.hosts["node-2"]
	h.VerifiedAt = &verified
	h.StateSince = t0.Add(-time.Hour)
	r.store.hosts["node-2"] = h
	r.store.snapshotFromHosts = true
	return r
}

func TestDrainEndpoint(t *testing.T) {
	good := map[string]any{"reason": "operator maintenance window"}

	t.Run("a tag:svc node drains and gets the updated host", func(t *testing.T) {
		r := drainRig(t)
		w := r.do("POST", "/v1/hosts/node-2/drain", addrSvc, good)
		if w.Code != 200 {
			t.Fatalf("%d %q", w.Code, w.Body.String())
		}
		body := decode(t, w)
		hosts := body["hosts"].([]any)
		if body["schema"] != model.SchemaHosts || len(hosts) != 1 {
			t.Fatalf("body %v", body)
		}
		h := hosts[0].(map[string]any)
		if h["hid"] != "node-2" || h["state"] != "draining" || h["state_reason"] != "operator maintenance window" ||
			h["state_since"] != "2026-11-08T01:30:00Z" {
			t.Errorf("host %v", h)
		}
		if len(r.store.hostStates) != 1 || r.store.hostStates[0] != (hostStateCall{"node-2", model.HostDraining, "operator maintenance window"}) {
			t.Errorf("SetHostState calls %v", r.store.hostStates)
		}
	})

	t.Run("409 when the host is offline, mobile or unverified: those states clear on their own signals", func(t *testing.T) {
		for _, state := range []string{model.HostOffline, model.HostMobile, model.HostUnverified} {
			r := drainRig(t)
			h := r.store.hosts["node-2"]
			h.State = state
			r.store.hosts["node-2"] = h
			w := r.do("POST", "/v1/hosts/node-2/drain", addrSvc, good)
			if w.Code != 409 || !strings.Contains(w.Body.String(), state) {
				t.Errorf("%s: %d %q", state, w.Code, w.Body.String())
			}
			if len(r.store.hostStates) != 0 {
				t.Errorf("%s: state changed", state)
			}
		}
	})

	t.Run("another agent-host node may drain a host, not only the host itself", func(t *testing.T) {
		r := drainRig(t)
		if w := r.do("POST", "/v1/hosts/node-2/drain", addrNode1op, good); w.Code != 200 {
			t.Fatalf("%d %q", w.Code, w.Body.String())
		}
	})

	t.Run("a second drain keeps state_since so nobody is notified twice", func(t *testing.T) {
		r := drainRig(t)
		r.do("POST", "/v1/hosts/node-2/drain", addrSvc, good)
		w := r.do("POST", "/v1/hosts/node-2/drain", addrSvc, map[string]any{"reason": "another reason"})
		if w.Code != 200 {
			t.Fatalf("%d", w.Code)
		}
		if len(r.store.hostStates) != 1 {
			t.Errorf("SetHostState called %d times", len(r.store.hostStates))
		}
	})

	t.Run("403 for a mobile node, an untagged node and an unknown node", func(t *testing.T) {
		for name, addr := range map[string]string{"mobile": addrMobile, "untagged": addrStrang, "unknown": addrNobody} {
			r := drainRig(t)
			if w := r.do("POST", "/v1/hosts/node-2/drain", addr, good); w.Code != 403 {
				t.Errorf("%s: %d %q", name, w.Code, w.Body.String())
			}
			if len(r.store.hostStates) != 0 {
				t.Errorf("%s: state changed by a refused caller", name)
			}
		}
	})

	t.Run("404 for an unknown hid", func(t *testing.T) {
		r := drainRig(t)
		if w := r.do("POST", "/v1/hosts/nope/drain", addrSvc, good); w.Code != 404 {
			t.Errorf("%d %q", w.Code, w.Body.String())
		}
	})

	t.Run("400 for a bad body", func(t *testing.T) {
		bodies := map[string]any{
			"missing reason":     map[string]any{},
			"blank reason":       map[string]any{"reason": "   "},
			"too long":           map[string]any{"reason": strings.Repeat("x", 201)},
			"control character":  map[string]any{"reason": "line one\nline two"},
			"not json":           "this is not json",
			"trailing documents": `{"reason":"a"}{"reason":"b"}`,
		}
		for name, b := range bodies {
			r := drainRig(t)
			if w := r.do("POST", "/v1/hosts/node-2/drain", addrSvc, b); w.Code != 400 {
				t.Errorf("%s: %d %q", name, w.Code, w.Body.String())
			}
			if len(r.store.hostStates) != 0 {
				t.Errorf("%s: state changed by a bad body", name)
			}
		}
	})

	t.Run("a 200-character reason is accepted", func(t *testing.T) {
		r := drainRig(t)
		if w := r.do("POST", "/v1/hosts/node-2/drain", addrSvc, map[string]any{"reason": strings.Repeat("é", 200)}); w.Code != 200 {
			t.Errorf("%d %q", w.Code, w.Body.String())
		}
	})

	t.Run("503 with the flag off", func(t *testing.T) {
		r := drainRig(t)
		r.srv.Flag = func() bool { return false }
		if w := r.do("POST", "/v1/hosts/node-2/drain", addrSvc, good); w.Code != 503 {
			t.Errorf("%d", w.Code)
		}
	})

	t.Run("a store failure is a 500 that leaks nothing", func(t *testing.T) {
		r := drainRig(t)
		r.store.hostStateErr = errors.New("db locked: secret-path")
		w := r.do("POST", "/v1/hosts/node-2/drain", addrSvc, good)
		if w.Code != 500 || strings.Contains(w.Body.String(), "secret-path") {
			t.Errorf("%d %q", w.Code, w.Body.String())
		}
	})
}

func TestUndrainEndpoint(t *testing.T) {
	draining := func(r *rig) {
		h := r.store.hosts["node-2"]
		h.State, h.StateReason = model.HostDraining, "maintenance"
		r.store.hosts["node-2"] = h
	}

	t.Run("a verified draining host returns to active", func(t *testing.T) {
		r := drainRig(t)
		draining(r)
		w := r.do("POST", "/v1/hosts/node-2/undrain", addrSvc, nil)
		if w.Code != 200 {
			t.Fatalf("%d %q", w.Code, w.Body.String())
		}
		h := decode(t, w)["hosts"].([]any)[0].(map[string]any)
		if h["state"] != "active" || h["state_reason"] != "undrained by unraid" {
			t.Errorf("host %v", h)
		}
		if len(r.store.hostStates) != 1 || r.store.hostStates[0].State != model.HostActive {
			t.Errorf("SetHostState calls %v", r.store.hostStates)
		}
	})

	t.Run("409 when the host is not draining", func(t *testing.T) {
		for _, state := range []string{model.HostActive, model.HostMobile, model.HostOffline, model.HostUnverified} {
			r := drainRig(t)
			h := r.store.hosts["node-2"]
			h.State = state
			r.store.hosts["node-2"] = h
			if w := r.do("POST", "/v1/hosts/node-2/undrain", addrSvc, nil); w.Code != 409 {
				t.Errorf("%s: %d %q", state, w.Code, w.Body.String())
			}
			if len(r.store.hostStates) != 0 {
				t.Errorf("%s: state changed", state)
			}
		}
	})

	t.Run("409 when the draining host has no verified receipt", func(t *testing.T) {
		r := drainRig(t)
		draining(r)
		h := r.store.hosts["node-2"]
		h.VerifiedAt = nil
		r.store.hosts["node-2"] = h
		w := r.do("POST", "/v1/hosts/node-2/undrain", addrSvc, nil)
		if w.Code != 409 || len(r.store.hostStates) != 0 {
			t.Errorf("%d %q, state calls %v", w.Code, w.Body.String(), r.store.hostStates)
		}
	})

	t.Run("403 404 503", func(t *testing.T) {
		r := drainRig(t)
		draining(r)
		if w := r.do("POST", "/v1/hosts/node-2/undrain", addrMobile, nil); w.Code != 403 {
			t.Errorf("mobile: %d", w.Code)
		}
		if w := r.do("POST", "/v1/hosts/nope/undrain", addrSvc, nil); w.Code != 404 {
			t.Errorf("unknown hid: %d", w.Code)
		}
		r.srv.Flag = func() bool { return false }
		if w := r.do("POST", "/v1/hosts/node-2/undrain", addrSvc, nil); w.Code != 503 {
			t.Errorf("flag off: %d", w.Code)
		}
		if len(r.store.hostStates) != 0 {
			t.Errorf("state changed by a refused call: %v", r.store.hostStates)
		}
	})
}
