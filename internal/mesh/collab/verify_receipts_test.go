package collab

import (
	"os"
	"testing"
)

func TestVerifyReceiptsMissingTracking(t *testing.T) {
	svc := &Service{StateDir: t.TempDir()}
	missing, err := svc.VerifyReceipts([]string{"native-message"})
	if err != nil || missing.Count != 1 || missing.WeakestState != "unknown" {
		t.Fatalf("absent store: %+v, err=%v", missing, err)
	}
	row := missing.Receipts[0]
	if row.MsgID != "native-message" || row.WeakestState != "unknown" || row.Error != "receipt_not_found" || row.Queued || row.Delivered || row.Read || row.ClaimedOrVerified {
		t.Fatalf("untracked row: %+v", row)
	}
	if err := svc.SaveReceipts([]DeliveryReceipt{
		{MsgID: "queued-message", Queued: true},
		{MsgID: "failed-message", Error: "transport refused"},
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		ids  []string
		want string
	}{
		{[]string{"queued-message"}, "queued"},
		{[]string{"failed-message"}, "failed"},
		{[]string{"queued-message", "native-message"}, "unknown"},
		{[]string{"failed-message", "native-message"}, "failed"},
		{[]string{"aaa-missing", "failed-message"}, "failed"},
	} {
		got, err := svc.VerifyReceipts(tc.ids)
		if err != nil || got.WeakestState != tc.want {
			t.Errorf("lookup %v: got %+v, err=%v, want %s", tc.ids, got, err, tc.want)
		}
	}
}

func TestVerifyReceiptsUnreadableLedger(t *testing.T) {
	svc := &Service{StateDir: t.TempDir()}
	if err := os.WriteFile(svc.receiptFilePath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, ids := range [][]string{nil, {"native-message"}} {
		if got, err := svc.VerifyReceipts(ids); err == nil {
			t.Errorf("invalid ledger treated as readable: %+v", got)
		}
	}
}
