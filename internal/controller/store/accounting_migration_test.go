package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func TestAccountingReopenClearsUnknownLegacyCost(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "store.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.InsertLedger(ctx, model.LedgerRow{PlacementID: "legacy", Kind: "job", CostUSD: fp(2.5)}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rows, err := s.Ledger(ctx, 10)
	if err != nil || len(rows) != 1 || rows[0].CostUSD != nil {
		t.Fatalf("legacy cost %+v %v", rows, err)
	}
}
