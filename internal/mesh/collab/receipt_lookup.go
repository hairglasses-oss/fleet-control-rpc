package collab

import (
	"errors"
	"io/fs"
)

func (s *Service) readVerificationLedger() (map[string]DeliveryReceipt, error) {
	entries, err := s.loadReceiptsMap()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, errors.New("cannot read collaboration receipt ledger")
	}
	return entries, nil
}

func lookupReceipt(entries map[string]DeliveryReceipt, id string) DeliveryReceipt {
	if receipt, found := entries[id]; found {
		receipt.WeakestState = WeakestReceiptState(receipt)
		return receipt
	}
	return DeliveryReceipt{MsgID: id, WeakestState: "unknown", Error: "receipt_not_found"}
}
