package place

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

var s6on = ReceiptPolicy{AdmitS6Only: true}

// mismatchObj is a MISMATCH exit 1 receipt whose MISMATCH rows have the given
// ids, plus one MATCH row; counts are consistent unless the caller edits them.
func mismatchObj(host string, at time.Time, ids ...string) map[string]any {
	o := passObj(host, at)
	o["verdict"] = "MISMATCH"
	o["exit"] = json.Number("1")
	rows := []any{map[string]any{"id": "S0.identity.hostname", "want": "x", "have": "x", "status": "MATCH"}}
	for _, id := range ids {
		rows = append(rows, map[string]any{"id": id, "want": "a", "have": "b", "status": "MISMATCH"})
	}
	o["rows"] = rows
	o["counts"] = map[string]any{"match": json.Number("1"), "mismatch": json.Number(fmt.Sprint(len(ids))), "unknown": json.Number("0"), "info": json.Number("0")}
	return o
}

func readWith(t *testing.T, obj map[string]any, pol ReceiptPolicy) Receipt {
	t.Helper()
	dir := t.TempDir()
	writeReceipt(t, dir, "node-2", signed(t, obj))
	return ReadReceiptPolicy(dir, "node-2", t0, pol)
}

var bootIDs = []string{"S6a.sbctl.status", "S6b.cryptenroll.tpm2", "S6c.crypttab.tpm2", "T6a.sd-encrypt.dropin", "T6b.sbctl.sign-hook"}

func TestS6PolicyOffKeepsVerdictRule(t *testing.T) {
	rc := readWith(t, mismatchObj("node-2", t0.Add(-time.Hour), bootIDs...), ReceiptPolicy{})
	if rc.OK || rc.Reason != "receipt verdict MISMATCH exit 1" || rc.Waiver != "" {
		t.Fatalf("policy off: OK=%v reason=%q waiver=%q", rc.OK, rc.Reason, rc.Waiver)
	}
	// ReadReceipt is the zero policy.
	dir := t.TempDir()
	writeReceipt(t, dir, "node-2", signed(t, mismatchObj("node-2", t0.Add(-time.Hour), bootIDs...)))
	if rc := ReadReceipt(dir, "node-2", t0); rc.OK {
		t.Fatal("ReadReceipt admitted an S6-only MISMATCH receipt")
	}
}

// A receipt whose verdict was changed to PASS after the probe ran keeps its
// rows and counts, and its unkeyed digest can be recomputed by whoever changed
// it (signed() does exactly that). The rows are the evidence, so the reader
// refuses it under either policy and never applies the S6 waiver to it.
func TestPassVerdictContradictedByRows(t *testing.T) {
	relabel := func(ids ...string) map[string]any {
		o := mismatchObj("node-2", t0.Add(-time.Hour), ids...)
		o["verdict"] = "PASS"
		o["exit"] = json.Number("0")
		return o
	}
	rows := []struct {
		name   string
		obj    func() map[string]any
		reason string
	}{
		{
			"relabelled, counts kept", func() map[string]any { return relabel("S1.root.layout", "S5.sshd.disabled") },
			"receipt verdict PASS contradicts its rows: counts.mismatch=2",
		},
		{
			"relabelled, boot-chain rows only", func() map[string]any { return relabel(bootIDs...) },
			"receipt verdict PASS contradicts its rows: counts.mismatch=5",
		},
		{"relabelled, counts zeroed", func() map[string]any {
			o := relabel("S1.root.layout", "S5.sshd.disabled")
			o["counts"].(map[string]any)["mismatch"] = json.Number("0")
			return o
		}, "receipt verdict PASS contradicts its rows: 2 rows not MATCH: S1.root.layout MISMATCH, S5.sshd.disabled MISMATCH"},
		{"unknown count", func() map[string]any {
			o := passObj("node-2", t0.Add(-time.Hour))
			o["counts"].(map[string]any)["unknown"] = json.Number("4")
			return o
		}, "receipt verdict PASS contradicts its rows: counts.unknown=4"},
		{"unknown row", func() map[string]any {
			o := passObj("node-2", t0.Add(-time.Hour))
			o["rows"] = append(o["rows"].([]any), map[string]any{"id": "S6a.hook.systemd", "status": "UNKNOWN"})
			return o
		}, "receipt verdict PASS contradicts its rows: 1 rows not MATCH: S6a.hook.systemd UNKNOWN"},
	}
	for _, r := range rows {
		for _, pol := range []ReceiptPolicy{{}, s6on} {
			rc := readWith(t, r.obj(), pol)
			if rc.OK || rc.Reason != r.reason || rc.Waiver != "" {
				t.Errorf("%s (s6=%v): OK=%v reason=%q waiver=%q, want %q", r.name, pol.AdmitS6Only, rc.OK, rc.Reason, rc.Waiver, r.reason)
			}
		}
	}
	// Control: the same reader still admits an honest PASS receipt.
	for _, pol := range []ReceiptPolicy{{}, s6on} {
		if rc := readWith(t, passObj("node-2", t0.Add(-time.Hour)), pol); !rc.OK {
			t.Errorf("honest PASS refused (s6=%v): %s", pol.AdmitS6Only, rc.Reason)
		}
	}
}

func TestS6PolicyAdmitsBootChainOnly(t *testing.T) {
	rc := readWith(t, mismatchObj("node-2", t0.Add(-time.Hour), bootIDs...), s6on)
	if !rc.OK {
		t.Fatalf("S6-only receipt refused: %s", rc.Reason)
	}
	if rc.Waiver != "S6 boot-chain waiver: 5 rows" || strings.Join(rc.Waived, ",") != strings.Join(bootIDs, ",") {
		t.Fatalf("waiver=%q waived=%v", rc.Waiver, rc.Waived)
	}
	if rc.Verdict != "MISMATCH" || rc.Exit != 1 || !rc.VerifiedAt.Equal(t0.Add(-time.Hour).Truncate(time.Second)) {
		t.Fatalf("fields: %+v", rc)
	}
}

func TestS6PolicyRefusals(t *testing.T) {
	at := t0.Add(-time.Hour)
	for _, tc := range []struct {
		name string
		obj  func() map[string]any
		want string
	}{
		{
			"row outside S6", func() map[string]any { return mismatchObj("node-2", at, "S6a.x", "S1.subvol.data") },
			"receipt verdict MISMATCH exit 1; 1 mismatch rows outside S6/T6: S1.subvol.data",
		},
		{
			"many outside", func() map[string]any { return mismatchObj("node-2", at, "S1.a", "S2.b", "T2.c", "S5.d", "S6a.x") },
			"receipt verdict MISMATCH exit 1; 4 mismatch rows outside S6/T6: S1.a, S2.b, T2.c, +1 more",
		},
		{
			"S61 is not S6", func() map[string]any { return mismatchObj("node-2", at, "S61.x") },
			"receipt verdict MISMATCH exit 1; 1 mismatch rows outside S6/T6: S61.x",
		},
		{
			"S16 is not S6", func() map[string]any { return mismatchObj("node-2", at, "S16a.x") },
			"receipt verdict MISMATCH exit 1; 1 mismatch rows outside S6/T6: S16a.x",
		},
		{"unknown row", func() map[string]any {
			o := mismatchObj("node-2", at, "S6a.x")
			o["rows"] = append(o["rows"].([]any), map[string]any{"id": "S6b.y", "status": "UNKNOWN"})
			return o
		}, "receipt verdict MISMATCH exit 1; s6 waiver refused: row S6b.y status UNKNOWN (receipt counts: match=1, mismatch=1, unknown=0)"},
		{"counts.unknown", func() map[string]any {
			o := mismatchObj("node-2", at, "S6a.x")
			o["counts"].(map[string]any)["unknown"] = json.Number("1")
			return o
		}, "receipt verdict MISMATCH exit 1; s6 waiver refused: counts.unknown=1 (receipt counts: match=1, mismatch=1, unknown=1)"},
		{"counts.mismatch inconsistent", func() map[string]any {
			o := mismatchObj("node-2", at, "S6a.x")
			o["counts"].(map[string]any)["mismatch"] = json.Number("2")
			return o
		}, "receipt verdict MISMATCH exit 1; s6 waiver refused: counts.mismatch=2 but 1 MISMATCH rows (receipt counts: match=1, mismatch=2, unknown=0)"},
		{
			"no mismatch rows", func() map[string]any { return mismatchObj("node-2", at) },
			"receipt verdict MISMATCH exit 1; s6 waiver refused: verdict MISMATCH with no MISMATCH rows (receipt counts: match=1, mismatch=0, unknown=0)",
		},
		{"no rows", func() map[string]any {
			o := mismatchObj("node-2", at, "S6a.x")
			delete(o, "rows")
			return o
		}, "receipt verdict MISMATCH exit 1; s6 waiver refused: rows missing (receipt counts: match=1, mismatch=1, unknown=0)"},
		{"no counts", func() map[string]any {
			o := mismatchObj("node-2", at, "S6a.x")
			delete(o, "counts")
			return o
		}, "receipt verdict MISMATCH exit 1; s6 waiver refused: counts missing"},
		{"exit 2", func() map[string]any {
			o := mismatchObj("node-2", at, "S6a.x")
			o["exit"] = json.Number("2")
			return o
		}, "receipt verdict MISMATCH exit 2"},
		{"verdict UNKNOWN", func() map[string]any {
			o := mismatchObj("node-2", at, "S6a.x")
			o["verdict"] = "UNKNOWN"
			return o
		}, "receipt verdict UNKNOWN exit 1"},
		{
			"stale", func() map[string]any { return mismatchObj("node-2", t0.Add(-8*24*time.Hour), "S6a.x") },
			"receipt stale 192h0m0s",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rc := readWith(t, tc.obj(), s6on)
			if rc.OK || rc.Reason != tc.want || rc.Waiver != "" {
				t.Fatalf("OK=%v waiver=%q reason=%q\nwant reason %q", rc.OK, rc.Waiver, rc.Reason, tc.want)
			}
		})
	}
}

// TestS6RefusalNamesMismatchCount: the node-1 receipt (63 MISMATCH,
// 2 UNKNOWN) was refused with "counts.unknown=2" alone, which read as two rows
// from placeable. The refusal must carry the receipt's mismatch count.
func TestS6RefusalNamesMismatchCount(t *testing.T) {
	ids := make([]string, 63)
	for i := range ids {
		ids[i] = fmt.Sprintf("S%d.row%d", 1+i%5, i)
	}
	o := mismatchObj("node-2", t0.Add(-time.Hour), ids...)
	o["rows"] = append(o["rows"].([]any),
		map[string]any{"id": "S7.a", "status": "UNKNOWN"}, map[string]any{"id": "S7.b", "status": "UNKNOWN"})
	o["counts"].(map[string]any)["unknown"] = json.Number("2")
	rc := readWith(t, o, s6on)
	if rc.OK || !strings.Contains(rc.Reason, "mismatch=63") || !strings.Contains(rc.Reason, "unknown=2") {
		t.Fatalf("OK=%v reason=%q: want mismatch=63 and unknown=2 named", rc.OK, rc.Reason)
	}
}

func TestS6PolicyTamperedDigest(t *testing.T) {
	dir := t.TempDir()
	raw := signed(t, mismatchObj("node-2", t0.Add(-time.Hour), "S6a.x"))
	raw = []byte(strings.Replace(string(raw), `"S6a.x"`, `"S6a.y"`, 1))
	writeReceipt(t, dir, "node-2", raw)
	if rc := ReadReceiptPolicy(dir, "node-2", t0, s6on); rc.OK || rc.Reason != "receipt digest mismatch" {
		t.Fatalf("tampered: OK=%v reason=%q", rc.OK, rc.Reason)
	}
}

// The live node-2 receipt has 53 MISMATCH rows outside
// the boot chain, so the waiver refuses it. Flipping those rows to MATCH and
// re-signing leaves an S6-only receipt the waiver admits.
func TestS6PolicyLiveNode2(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "node-2-mismatch-latest.json"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 8, 11, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	writeReceipt(t, dir, "node-2", raw)
	rc := ReadReceiptPolicy(dir, "node-2", now, s6on)
	if rc.OK || !strings.HasPrefix(rc.Reason, "receipt verdict MISMATCH exit 1; 53 mismatch rows outside S6/T6: S1.") {
		t.Fatalf("live node-2: OK=%v reason=%q", rc.OK, rc.Reason)
	}

	writeReceipt(t, dir, "node-2", S6OnlyNode2ForTest(t))
	rc = ReadReceiptPolicy(dir, "node-2", now, s6on)
	if !rc.OK || rc.Waiver != "S6 boot-chain waiver: 12 rows" || len(rc.Waived) != 12 {
		t.Fatalf("derived S6-only node-2: OK=%v waiver=%q reason=%q", rc.OK, rc.Waiver, rc.Reason)
	}
	if rc := ReadReceipt(dir, "node-2", now); rc.OK {
		t.Fatal("derived S6-only node-2 admitted with the policy off")
	}
}

func TestEligibleCarriesWaiver(t *testing.T) {
	rc := okReceipt("node-2")
	rc.Waiver = "S6 boot-chain waiver: 3 rows"
	c := Eligible(snapOf("node-2"), model.Request{}, t0, rc)
	if !c.Eligible || c.ReceiptWaiver != rc.Waiver {
		t.Fatalf("eligible=%v waiver=%q reasons=%v", c.Eligible, c.ReceiptWaiver, c.Reasons)
	}
	if c := Eligible(snapOf("node-2"), model.Request{}, t0, okReceipt("node-2")); c.ReceiptWaiver != "" {
		t.Fatalf("PASS receipt carried waiver %q", c.ReceiptWaiver)
	}
}

// S6OnlyNode2ForTest returns the live node-2 receipt with every non-boot-chain
// MISMATCH row flipped to MATCH, counts fixed and re-signed (12 S6/T6 rows
// remain). Exported to the external test package only (this is a _test file).
func S6OnlyNode2ForTest(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "node-2-mismatch-latest.json"))
	if err != nil {
		t.Fatal(err)
	}
	obj := mustObj(t, string(raw))
	delete(obj, "digest")
	kept := 0
	for _, r := range obj["rows"].([]any) {
		m := r.(map[string]any)
		if m["status"] != "MISMATCH" {
			continue
		}
		g, _, _ := strings.Cut(m["id"].(string), ".")
		if bootChainGroup.MatchString(g) {
			kept++
		} else {
			m["status"] = "MATCH"
		}
	}
	obj["counts"].(map[string]any)["mismatch"] = json.Number(fmt.Sprint(kept))
	return signed(t, obj)
}
