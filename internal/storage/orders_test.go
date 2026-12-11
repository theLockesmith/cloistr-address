package storage

import (
	"context"
	"strings"
	"testing"
	"time"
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

// An order whose process stopped after taking the credit and before the
// invoice was recorded gets its credit back once the invoice would have
// expired; orders with an invoice, or younger than that, keep theirs.
func TestReturnAbandonedOrderCredits(t *testing.T) {
	s, done := testStore(t)
	defer done()
	ctx := context.Background()
	pk := randPubkey(t)
	defer cleanupOrders(t, s, pk)

	if err := s.AddCredits(ctx, pk, 600, "test", "seed"); err != nil {
		t.Fatal(err)
	}
	open := func(id string, age time.Duration) string {
		t.Helper()
		order := id + "-" + pk[:12]
		if err := s.OpenAddressOrder(ctx, order, pk, id+pk[:8], 100); err != nil {
			t.Fatalf("OpenAddressOrder %s: %v", id, err)
		}
		if _, err := s.db.Exec(`UPDATE address_orders SET created_at = NOW() - make_interval(secs => $2) WHERE order_id = $1`,
			order, age.Seconds()); err != nil {
			t.Fatal(err)
		}
		return order
	}
	abandoned := open("abandoned", 2*time.Hour)
	_ = open("recent", 10*time.Minute)
	invoiced := open("invoiced", 2*time.Hour)
	if err := s.SetOrderInvoice(ctx, invoiced, "inv-"+pk[:12]); err != nil {
		t.Fatalf("SetOrderInvoice: %v", err)
	}
	if got := creditBalance(t, s, pk); got != 300 {
		t.Fatalf("balance after opening = %d, want 300", got)
	}

	n, sats, err := s.ReturnAbandonedOrderCredits(ctx, time.Hour)
	if err != nil || n < 1 || sats < 100 {
		t.Fatalf("sweep = (%d, %d, %v), want at least this test's order", n, sats, err)
	}
	if got := creditBalance(t, s, pk); got != 400 {
		t.Fatalf("balance after sweep = %d, want 400 (only the abandoned order's 100)", got)
	}
	var held bool
	var outcome string
	if err := s.db.QueryRow(`SELECT credit_held, outcome FROM address_orders WHERE order_id = $1`, abandoned).Scan(&held, &outcome); err != nil {
		t.Fatal(err)
	}
	if held || outcome != OrderOpen {
		t.Fatalf("abandoned order: held=%v outcome=%s, want false, open (a late payment can still settle it)", held, outcome)
	}

	// A second sweep finds nothing more of this test's.
	if _, _, err := s.ReturnAbandonedOrderCredits(ctx, time.Hour); err != nil {
		t.Fatal(err)
	}
	if got := creditBalance(t, s, pk); got != 400 {
		t.Fatalf("balance after second sweep = %d, want 400", got)
	}
}

// One order whose credit cannot be returned does not stop the others: the
// sweep returns every other abandoned order's credit and reports the failure.
func TestReturnAbandonedOrderCredits_OneFailingOrderDoesNotBlockTheRest(t *testing.T) {
	s, done := testStore(t)
	defer done()
	ctx := context.Background()

	open := func(pk string, age string) string {
		t.Helper()
		order := "sweep-" + pk[:12]
		if err := s.AddCredits(ctx, pk, 100, "test", "seed"); err != nil {
			t.Fatal(err)
		}
		if err := s.OpenAddressOrder(ctx, order, pk, "sweep"+pk[:8], 100); err != nil {
			t.Fatalf("OpenAddressOrder: %v", err)
		}
		if _, err := s.db.Exec(`UPDATE address_orders SET created_at = NOW() - $2::interval WHERE order_id = $1`, order, age); err != nil {
			t.Fatal(err)
		}
		return order
	}
	// The failing order is the oldest, so a sweep that stops at it returns nothing.
	bad := randPubkey(t)
	defer cleanupOrders(t, s, bad)
	badOrder := open(bad, "3 hours")
	// Returning 100 more to this balance overflows BIGINT: a real database error.
	if _, err := s.db.Exec(`UPDATE pubkey_credits SET balance_sats = 9223372036854775807 - 50 WHERE pubkey = $1`, bad); err != nil {
		t.Fatal(err)
	}
	good := []string{randPubkey(t), randPubkey(t)}
	for _, pk := range good {
		defer cleanupOrders(t, s, pk)
		open(pk, "2 hours")
	}

	_, _, err := s.ReturnAbandonedOrderCredits(ctx, time.Hour)
	if err == nil || !strings.Contains(err.Error(), badOrder) {
		t.Errorf("err = %v, want an error naming %s", err, badOrder)
	}
	for _, pk := range good {
		if got := creditBalance(t, s, pk); got != 100 {
			t.Errorf("balance of a good order's buyer = %d, want 100 (credit returned)", got)
		}
	}
	var held bool
	if err := s.db.QueryRow(`SELECT credit_held FROM address_orders WHERE order_id = $1`, badOrder).Scan(&held); err != nil || !held {
		t.Errorf("failing order credit_held = (%v, %v), want (true, nil): still held for the next sweep", held, err)
	}
}
