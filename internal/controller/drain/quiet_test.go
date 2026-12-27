package drain

import (
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func quietRig(t *testing.T) *rig {
	t.Helper()
	r := newRig(t)
	r.host.QuietDrain = true
	r.st.setHost(r.host)
	r.st.setSessions("node-2", "s-one", "s-two")
	return r
}

// A host draining with notify=false messages nobody and records the skip once.
func TestQuietDrainMessagesNobody(t *testing.T) {
	r := quietRig(t)
	r.check(t)
	r.check(t)
	if got := r.stub.requests(); len(got) != 0 {
		t.Fatalf("quiet drain messaged sessions: %+v", got)
	}
	if len(r.events) != 1 || r.events[0].Verdict != VerdictSkipped || r.events[0].Hid != "node-2" {
		t.Fatalf("events %+v, want one skipped event", r.events)
	}
}

// The default drain still notifies, with the quiet host beside it unaffected.
func TestNormalDrainStillNotifiesNextToQuietHost(t *testing.T) {
	r := quietRig(t)
	h := r.host
	h.Hid, h.QuietDrain = "node-3", false
	r.st.setHost(h)
	r.st.setSessions("node-3", "s-three")
	r.check(t)
	got := r.stub.requests()
	if len(got) != 1 || got[0].Path != "POST /v1/inbox/s-three" {
		t.Fatalf("requests %+v, want only node-3's session", got)
	}
}

// Mobile always notifies, even if a stale quiet flag were set on the row.
func TestMobileAlwaysNotifies(t *testing.T) {
	r := newRig(t)
	h := r.host
	h.Hid, h.State, h.QuietDrain = "ag-mobile", model.HostMobile, true
	r.st.setHost(h)
	r.st.setSessions("ag-mobile", "s-mobile")
	r.check(t)
	var mobile int
	for _, p := range r.stub.requests() {
		if p.Path == "POST /v1/inbox/s-mobile" {
			mobile++
		}
	}
	if mobile != 1 {
		t.Fatalf("mobile host messaged %d times, want 1: %+v", mobile, r.stub.requests())
	}
}

// Turning notify back on for a host still draining tells the sessions, once;
// turning it off after they were told sends nothing more and a later flip back
// does not repeat the messages.
func TestQuietFlagToggledOnTheSameDrain(t *testing.T) {
	r := quietRig(t)
	r.check(t)
	if n := len(r.stub.requests()); n != 0 {
		t.Fatalf("%d posts while quiet", n)
	}
	h := r.host
	h.QuietDrain = false
	r.st.setHost(h)
	r.check(t)
	if n := len(r.stub.requests()); n != 2 {
		t.Fatalf("%d posts after notify on, want 2", n)
	}
	h.QuietDrain = true
	r.st.setHost(h)
	r.st.setSessions("node-2", "s-one", "s-two", "s-late")
	r.check(t)
	if n := len(r.stub.requests()); n != 2 {
		t.Fatalf("%d posts after notify off again, want still 2", n)
	}
	h.QuietDrain = false
	r.st.setHost(h)
	r.check(t)
	if n := len(r.stub.requests()); n != 3 {
		t.Fatalf("%d posts after notify on again, want 3 (only s-late is new)", n)
	}
}

// A new drain after the host left the state is recorded again.
func TestQuietSkipRecordedAgainOnANewDrain(t *testing.T) {
	r := quietRig(t)
	r.check(t)
	h := r.host
	h.State = model.HostActive
	r.st.setHost(h)
	r.check(t)
	h.State, h.StateSince = model.HostDraining, since.Add(time.Hour)
	r.st.setHost(h)
	r.check(t)
	if len(r.events) != 2 {
		t.Fatalf("events %+v, want a skip per drain", r.events)
	}
	if n := len(r.stub.requests()); n != 0 {
		t.Fatalf("%d posts", n)
	}
}
