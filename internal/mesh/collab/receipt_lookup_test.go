package collab

import (
	"os"
	"testing"
)

func TestReceiptLookupEvidence(t *testing.T) {
	svc := &Service{StateDir: t.TempDir()}
	entries, err := svc.readVerificationLedger()
	if err != nil {
		t.Fatal(err)
	}
	if got := lookupReceipt(entries, "native-message"); got.MsgID != "native-message" || got.WeakestState != "unknown" || got.Error != "receipt_not_found" {
		t.Fatalf("missing tracking: %+v", got)
	}
	if err := svc.SaveReceipts([]DeliveryReceipt{
		{MsgID: "refused-message", Error: "transport refused"},
		{MsgID: "accepted-message", Queued: true},
	}); err != nil {
		t.Fatal(err)
	}
	entries, err = svc.readVerificationLedger()
	if err != nil {
		t.Fatal(err)
	}
	if got := lookupReceipt(entries, "refused-message"); got.WeakestState != "failed" || got.Error != "transport refused" {
		t.Fatalf("recorded refusal: %+v", got)
	}
	if got := lookupReceipt(entries, "accepted-message"); got.WeakestState != "queued" {
		t.Fatalf("recorded queue acceptance: %+v", got)
	}
	if err := os.WriteFile(svc.receiptFilePath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.readVerificationLedger(); err == nil {
		t.Fatal("malformed receipt ledger accepted")
	}
}
