package place

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

type fakeVS struct {
	snaps  []model.HostSnapshot
	writes []string
	failOn string
}

func (f *fakeVS) Snapshots(context.Context) ([]model.HostSnapshot, error) { return f.snaps, nil }

func (f *fakeVS) host(hid string) *model.Host {
	for i := range f.snaps {
		if f.snaps[i].Host.Hid == hid {
			return &f.snaps[i].Host
		}
	}
	return nil
}

func (f *fakeVS) SetVerification(_ context.Context, hid string, at *time.Time, digest string, _ time.Time) error {
	if f.failOn == hid {
		return errors.New("boom")
	}
	h := f.host(hid)
	h.VerifiedAt, h.VerifyDigest = at, digest
	if at == nil {
		f.writes = append(f.writes, "clear "+hid)
	} else {
		f.writes = append(f.writes, "verify "+hid+" "+digest)
	}
	return nil
}

func (f *fakeVS) SetHostState(_ context.Context, hid, state, reason string, _ time.Time) error {
	f.host(hid).State = state
	f.writes = append(f.writes, "state "+hid+" "+state+" "+reason)
	return nil
}

func hostIn(hid, state string, verified *time.Time, digest string) model.HostSnapshot {
	return model.HostSnapshot{Host: model.Host{Hid: hid, State: state, VerifiedAt: verified, VerifyDigest: digest}}
}

func TestSyncVerification(t *testing.T) {
	vt := t0.Add(-time.Hour)
	pass := Receipt{OK: true, VerifiedAt: vt, Digest: "sha256:aa"}
	waived := Receipt{OK: true, VerifiedAt: vt, Digest: "sha256:bb", Waiver: "S6 boot-chain waiver: 2 rows"}
	bad := Receipt{Reason: "receipt verdict MISMATCH exit 1"}
	f := &fakeVS{snaps: []model.HostSnapshot{
		hostIn("new", model.HostUnverified, nil, ""),           // PASS -> verify + active
		hostIn("waiv", model.HostUnverified, nil, ""),          // waiver -> verify + active, reason names waiver
		hostIn("same", model.HostActive, ptr(vt), "sha256:aa"), // unchanged -> no write
		hostIn("lost", model.HostActive, ptr(vt), "sha256:aa"), // receipt bad -> clear + unverified
		hostIn("drain", model.HostDraining, nil, ""),           // PASS but draining -> verify only
		hostIn("off", model.HostOffline, ptr(vt), "sha256:aa"), // bad, offline -> clear only
		hostIn("none", model.HostUnverified, nil, ""),          // bad, already unverified -> nothing
	}}
	rcs := map[string]Receipt{"new": pass, "waiv": waived, "same": pass, "lost": bad, "drain": pass, "off": bad, "none": bad}
	lines, err := SyncVerification(context.Background(), f, func(h string) Receipt { return rcs[h] }, t0)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"verify new sha256:aa", "state new active receipt PASS",
		"verify waiv sha256:bb", "state waiv active receipt S6 boot-chain waiver: 2 rows",
		"clear lost", "state lost unverified receipt: receipt verdict MISMATCH exit 1",
		"verify drain sha256:aa",
		"clear off",
	}
	if strings.Join(f.writes, "\n") != strings.Join(want, "\n") {
		t.Fatalf("writes:\n%s\nwant:\n%s", strings.Join(f.writes, "\n"), strings.Join(want, "\n"))
	}
	if len(lines) != len(want) {
		t.Fatalf("lines %d != writes %d: %v", len(lines), len(want), lines)
	}
	// Idempotent: a second pass over the updated store writes nothing.
	f.writes = nil
	if lines, err := SyncVerification(context.Background(), f, func(h string) Receipt { return rcs[h] }, t0); err != nil || len(f.writes) != 0 || len(lines) != 0 {
		t.Fatalf("second pass wrote %v lines %v err %v", f.writes, lines, err)
	}
}

// Red control: a changed digest alone (same verified_at) must re-record.
func TestSyncVerificationDigestChange(t *testing.T) {
	vt := t0.Add(-time.Hour)
	f := &fakeVS{snaps: []model.HostSnapshot{hostIn("h", model.HostActive, ptr(vt), "sha256:old")}}
	if _, err := SyncVerification(context.Background(), f, func(string) Receipt {
		return Receipt{OK: true, VerifiedAt: vt, Digest: "sha256:new"}
	}, t0); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 1 || f.writes[0] != "verify h sha256:new" {
		t.Fatalf("writes %v", f.writes)
	}
}

func TestSyncVerificationStoreError(t *testing.T) {
	f := &fakeVS{snaps: []model.HostSnapshot{hostIn("h", model.HostUnverified, nil, "")}, failOn: "h"}
	_, err := SyncVerification(context.Background(), f, func(string) Receipt { return Receipt{OK: true, VerifiedAt: t0} }, t0)
	if err == nil || f.host("h").State != model.HostUnverified {
		t.Fatalf("err=%v state=%s: a failed verify write must not activate the host", err, f.host("h").State)
	}
}
