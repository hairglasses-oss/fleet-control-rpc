package api

import (
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// quietOf reads state_notify from the one host in a drain response; present
// reports whether the key was in the JSON at all.
func quietOf(t *testing.T, body map[string]any) (val, present bool) {
	t.Helper()
	h := body["hosts"].([]any)[0].(map[string]any)
	v, ok := h["state_notify"]
	if !ok {
		return false, false
	}
	return v.(bool), true
}

func TestDrainNotifyField(t *testing.T) {
	reason := map[string]any{"reason": "node-2 overloaded"}
	withNotify := func(v any) map[string]any { return map[string]any{"reason": "node-2 overloaded", "notify": v} }

	t.Run("notify false drains quietly and the response says so", func(t *testing.T) {
		r := drainRig(t)
		w := r.do("POST", "/v1/hosts/node-2/drain", addrSvc, withNotify(false))
		if w.Code != 200 {
			t.Fatalf("%d %q", w.Code, w.Body.String())
		}
		if v, ok := quietOf(t, decode(t, w)); !ok || v {
			t.Errorf("state_notify = %v present %v, want false present", v, ok)
		}
		if !r.store.hosts["node-2"].QuietDrain || r.store.hosts["node-2"].State != model.HostDraining {
			t.Errorf("host %+v", r.store.hosts["node-2"])
		}
	})

	t.Run("default and notify true keep today's behavior and omit the field", func(t *testing.T) {
		for name, body := range map[string]map[string]any{"absent": reason, "true": withNotify(true)} {
			r := drainRig(t)
			w := r.do("POST", "/v1/hosts/node-2/drain", addrSvc, body)
			if w.Code != 200 {
				t.Fatalf("%s: %d %q", name, w.Code, w.Body.String())
			}
			if _, ok := quietOf(t, decode(t, w)); ok {
				t.Errorf("%s: state_notify present", name)
			}
			if r.store.hosts["node-2"].QuietDrain {
				t.Errorf("%s: host is quiet", name)
			}
		}
	})

	t.Run("400 for a non-boolean notify, and nothing changes", func(t *testing.T) {
		for name, v := range map[string]any{"string": "no", "number": 0, "null-ish object": map[string]any{}} {
			r := drainRig(t)
			if w := r.do("POST", "/v1/hosts/node-2/drain", addrSvc, withNotify(v)); w.Code != 400 {
				t.Errorf("%s: %d %q", name, w.Code, w.Body.String())
			}
			if len(r.store.hostStates) != 0 || len(r.store.drains) != 0 {
				t.Errorf("%s: state changed by a bad body", name)
			}
		}
	})

	t.Run("re-drain without notify keeps the quiet setting", func(t *testing.T) {
		r := drainRig(t)
		r.do("POST", "/v1/hosts/node-2/drain", addrSvc, withNotify(false))
		w := r.do("POST", "/v1/hosts/node-2/drain", addrSvc, reason)
		if w.Code != 200 {
			t.Fatalf("%d", w.Code)
		}
		if v, ok := quietOf(t, decode(t, w)); !ok || v {
			t.Errorf("quiet setting lost by a re-drain with no notify (%v %v)", v, ok)
		}
		if len(r.store.drains) != 1 {
			t.Errorf("SetHostDrain called %d times, want 1", len(r.store.drains))
		}
	})

	t.Run("re-drain with an explicit notify replaces it and keeps state_since and reason", func(t *testing.T) {
		r := drainRig(t)
		r.do("POST", "/v1/hosts/node-2/drain", addrSvc, withNotify(false))
		since := r.store.hosts["node-2"].StateSince
		w := r.do("POST", "/v1/hosts/node-2/drain", addrSvc, map[string]any{"reason": "a different reason", "notify": true})
		if w.Code != 200 {
			t.Fatalf("%d", w.Code)
		}
		if _, ok := quietOf(t, decode(t, w)); ok {
			t.Error("state_notify still present after notify true")
		}
		h := r.store.hosts["node-2"]
		if h.QuietDrain || !h.StateSince.Equal(since) || h.StateReason != "node-2 overloaded" {
			t.Errorf("host %+v", h)
		}
		// ... and the other way: a normal drain turned quiet later.
		r2 := drainRig(t)
		r2.do("POST", "/v1/hosts/node-2/drain", addrSvc, reason)
		if w := r2.do("POST", "/v1/hosts/node-2/drain", addrSvc, withNotify(false)); w.Code != 200 || !r2.store.hosts["node-2"].QuietDrain {
			t.Errorf("late quiet: %d %+v", w.Code, r2.store.hosts["node-2"])
		}
	})

	t.Run("409 still wins over notify on a non-active host", func(t *testing.T) {
		r := drainRig(t)
		h := r.store.hosts["node-2"]
		h.State = model.HostMobile
		r.store.hosts["node-2"] = h
		if w := r.do("POST", "/v1/hosts/node-2/drain", addrSvc, withNotify(false)); w.Code != 409 {
			t.Errorf("%d", w.Code)
		}
	})

	t.Run("GET /v1/hosts shows state_notify only for a quiet drain", func(t *testing.T) {
		r := drainRig(t)
		r.do("POST", "/v1/hosts/node-2/drain", addrSvc, withNotify(false))
		h := r.store.hosts["node-2"]
		if v := quietFlag(h); v == nil || *v {
			t.Errorf("quiet draining host: %v", v)
		}
		h.State = model.HostActive // undrain resets the flag in the real store; a quiet flag on a non-draining host is never shown
		if v := quietFlag(h); v != nil {
			t.Errorf("non-draining host shows %v", *v)
		}
	})
}
