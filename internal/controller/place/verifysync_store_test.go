package place_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/place"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/store"
)

// Against the real sqlite store: the waived node-2 receipt activates the host,
// a second tick writes nothing (verified_at round-trips), and a receipt that
// goes bad takes the host back to unverified.
func TestSyncVerificationRealStore(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "fcp.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 11, 8, 11, 0, 0, 0, time.UTC)
	if err := st.EnsureHost(ctx, model.RegistryHost{Hid: "node-2", RegistryName: "studio-host-2", SSHAlias: "studio-host-2"}, now); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(b []byte) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, "node-2"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "node-2", "latest.json"), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(place.S6OnlyNode2ForTest(t))
	read := func(hid string) place.Receipt {
		return place.ReadReceiptPolicy(dir, hid, now, place.ReceiptPolicy{AdmitS6Only: true})
	}
	state := func() model.Host {
		t.Helper()
		snaps, err := st.Snapshots(ctx)
		if err != nil || len(snaps) != 1 {
			t.Fatalf("snapshots: %v %d", err, len(snaps))
		}
		return snaps[0].Host
	}

	lines, err := place.SyncVerification(ctx, st, read, now)
	if err != nil || len(lines) != 2 {
		t.Fatalf("first sync: %v %v", lines, err)
	}
	h := state()
	if h.State != model.HostActive || h.VerifiedAt == nil || h.VerifyDigest == "" || h.StateReason != "receipt S6 boot-chain waiver: 12 rows" {
		t.Fatalf("after sync: %+v", h)
	}
	if lines, err := place.SyncVerification(ctx, st, read, now); err != nil || len(lines) != 0 {
		t.Fatalf("second sync not idempotent: %v %v", lines, err)
	}
	// Policy off: the same receipt is refused and the host drops back.
	lines, err = place.SyncVerification(ctx, st, func(hid string) place.Receipt { return place.ReadReceipt(dir, hid, now) }, now)
	if err != nil || len(lines) != 2 {
		t.Fatalf("policy-off sync: %v %v", lines, err)
	}
	if h := state(); h.State != model.HostUnverified || h.VerifiedAt != nil {
		t.Fatalf("after policy off: %+v", h)
	}
}
