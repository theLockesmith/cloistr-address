package storage

import (
	"context"
	"testing"
)

// Real-Postgres tests for address orders (migrations 015 and 016).

func cleanupOrders(t *testing.T, s *Storage, pubkey string) {
	t.Helper()
	_, _ = s.db.Exec(`DELETE FROM address_orders WHERE pubkey = $1`, pubkey)
	cleanupCredits(t, s, pubkey)
}

// 100 sats of credit are held by the order, a 50 sat part payment is credited
// and then spent, and the 200 sat invoice is then paid in full. The part
// payment cannot be taken again, so the name is not given: the buyer gets the
// 150 sats not already credited plus the 100 sats the order still holds.
func TestSettleAddressOrder_SpentPartPaymentReturnsTheHeldCredit(t *testing.T) {
	s, done := testStore(t)
	defer done()
	ctx := context.Background()
	pk := randPubkey(t)
	order := "order-" + pk[:12]
	invoice := "inv-" + pk[:12]
	defer cleanupOrders(t, s, pk)

	if err := s.AddCredits(ctx, pk, 100, "test", "seed"); err != nil {
		t.Fatal(err)
	}
	if err := s.OpenAddressOrder(ctx, order, pk, "held"+pk[:8], 100); err != nil {
		t.Fatalf("OpenAddressOrder: %v", err)
	}
	if got, err := s.CreditOrderPartPayment(ctx, order, invoice, 50); err != nil || got != 50 {
		t.Fatalf("CreditOrderPartPayment = (%d, %v), want (50, nil)", got, err)
	}
	if err := s.DeductCredits(ctx, pk, 50, "test", "spent"); err != nil {
		t.Fatal(err)
	}

	res, err := s.SettleAddressOrder(ctx, order, invoice, "cloistr.xyz", 200)
	if err != nil {
		t.Fatalf("SettleAddressOrder: %v", err)
	}
	if res.Outcome != OrderCredited || res.Reason != CreditReasonOrderShort {
		t.Fatalf("settlement = %+v, want credited, %s", res, CreditReasonOrderShort)
	}
	if res.CreditedSats != 250 {
		t.Errorf("credited %d, want 250 (150 unpaid-back + 100 held)", res.CreditedSats)
	}
	if got := creditBalance(t, s, pk); got != 250 {
		t.Errorf("balance = %d, want 250", got)
	}
	var held bool
	if err := s.db.QueryRow(`SELECT credit_held FROM address_orders WHERE order_id = $1`, order).Scan(&held); err != nil || held {
		t.Errorf("credit_held = (%v, %v), want (false, nil)", held, err)
	}
}
