package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// An address order is one attempt to buy a name through a BTCPay invoice
// (migration 015). Credit the buyer applies is taken when the order opens,
// before the invoice exists, so the order row is what says whether that
// credit is still taken and how the order ended. Every change below locks the
// row first: BTCPay redelivers and may deliver events out of order or at the
// same time, and each order must end exactly once.

// Order outcomes.
const (
	OrderOpen       = "open"
	OrderRegistered = "registered" // the buyer has the name
	OrderCredited   = "credited"   // the buyer has their sats back as credit
)

// Credit reasons written for orders. The paid sats of an order that cannot
// give the name keep the webhook's existing race_loss / registration_error.
const (
	CreditReasonOrderOpened   = "purchase_partial"      // credit taken when the order opens
	CreditReasonOrderReturned = "order_credit_returned" // the invoice went unpaid, or the order was credited
	CreditReasonOrderRetaken  = "order_credit_retaken"  // a late payment arrived after the credit went back
	CreditReasonOrderShort    = "order_credit_short"    // a late payment, with the credit spent meanwhile
	CreditReasonOrderPartPaid = "order_part_paid"       // an expired invoice was partly paid
)

// ErrOrderNotFound is returned for an order id with no row.
var ErrOrderNotFound = errors.New("address order not found")

// OrderSettlement is what settling an order did.
type OrderSettlement struct {
	Outcome      string   // OrderRegistered or OrderCredited
	Address      *Address // the new address, when this call registered it
	CreditedSats int64    // what this call credited the buyer
	Reason       string   // why it credited
	Already      bool     // the order had ended before this call; nothing changed
}

// OpenAddressOrder records an order for username and takes creditSats from
// the buyer's credit for it, in one transaction. ErrInsufficientCredits when
// the balance no longer covers it; nothing is recorded then.
func (s *Storage) OpenAddressOrder(ctx context.Context, orderID, pubkey, username string, creditSats int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // ErrTxDone after Commit is expected

	if creditSats > 0 {
		if err := deductCreditsTx(ctx, tx, pubkey, creditSats, CreditReasonOrderOpened, orderID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO address_orders (order_id, pubkey, username, credit_sats, credit_held)
		VALUES ($1, $2, $3, $4, $5)
	`, orderID, pubkey, username, creditSats, creditSats > 0); err != nil {
		return fmt.Errorf("failed to record order: %w", err)
	}
	return tx.Commit()
}

type lockedOrder struct {
	pubkey, username, outcome string
	creditSats, paidCredited  int64
	creditHeld                bool
}

func lockOrder(ctx context.Context, tx *sql.Tx, orderID string) (*lockedOrder, error) {
	o := &lockedOrder{}
	err := tx.QueryRowContext(ctx, `
		SELECT pubkey, username, outcome, credit_sats, credit_held, paid_credited_sats
		FROM address_orders WHERE order_id = $1
		FOR UPDATE
	`, orderID).Scan(&o.pubkey, &o.username, &o.outcome, &o.creditSats, &o.creditHeld, &o.paidCredited)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrOrderNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to lock order: %w", err)
	}
	return o, nil
}

// ReturnOrderCredit gives an open order's credit back, for an invoice that
// expired, was invalid or could not be created. It returns what it gave back:
// 0 when the credit was already back, or the order had ended. The order stays
// open, since BTCPay can still settle the invoice late.
func (s *Storage) ReturnOrderCredit(ctx context.Context, orderID string) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // ErrTxDone after Commit is expected

	o, err := lockOrder(ctx, tx, orderID)
	if err != nil {
		return 0, err
	}
	if o.outcome != OrderOpen || !o.creditHeld {
		return 0, nil
	}
	if err := addCreditsTx(ctx, tx, o.pubkey, o.creditSats, CreditReasonOrderReturned, orderID); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE address_orders SET credit_held = FALSE, updated_at = NOW() WHERE order_id = $1
	`, orderID); err != nil {
		return 0, fmt.Errorf("failed to update order: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("failed to commit: %w", err)
	}
	return o.creditSats, nil
}

// SetOrderInvoice records the BTCPay invoice made for an open order. An
// order with an invoice is left to that invoice's webhooks; one without is
// returned by ReturnAbandonedOrderCredits.
func (s *Storage) SetOrderInvoice(ctx context.Context, orderID, invoiceID string) error {
	if _, err := s.db.ExecContext(ctx, `
		UPDATE address_orders SET invoice_id = $2, updated_at = NOW()
		WHERE order_id = $1 AND invoice_id IS NULL
	`, orderID, invoiceID); err != nil {
		return fmt.Errorf("failed to record order invoice: %w", err)
	}
	return nil
}

// ReturnAbandonedOrderCredits gives back the credit of every open order that
// still has no invoice recorded olderThan after it opened: the process
// stopped between taking the credit and recording the invoice, so no webhook
// will return it. Each order stays open, as with ReturnOrderCredit, so if
// BTCPay did make an invoice and it is paid, settling takes the credit again.
// It returns how many orders and sats it returned, and an error naming each
// order it could not return; those stay held, and the next sweep tries again.
func (s *Storage) ReturnAbandonedOrderCredits(ctx context.Context, olderThan time.Duration) (int, int64, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT order_id FROM address_orders
		WHERE outcome = 'open' AND credit_held AND invoice_id IS NULL
		  AND created_at < NOW() - make_interval(secs => $1)
		ORDER BY created_at, order_id
	`, olderThan.Seconds())
	if err != nil {
		return 0, 0, fmt.Errorf("failed to find abandoned orders: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, 0, fmt.Errorf("failed to read abandoned order: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return 0, 0, fmt.Errorf("failed to read abandoned orders: %w", err)
	}
	if err := rows.Err(); err != nil {
		return 0, 0, fmt.Errorf("failed to read abandoned orders: %w", err)
	}

	// An order that fails is logged and left held for the next sweep; the
	// others still go back.
	n, total := 0, int64(0)
	var errs []error
	for _, id := range ids {
		// ReturnOrderCredit locks the row and checks it again.
		returned, err := s.ReturnOrderCredit(ctx, id)
		if err != nil {
			slog.Error("failed to return credit of order with no invoice", "order_id", id, "error", err)
			errs = append(errs, fmt.Errorf("order %s: %w", id, err))
			continue
		}
		if returned > 0 {
			n++
			total += returned
		}
	}
	return n, total, errors.Join(errs...)
}

// CreditOrderPartPayment credits the buyer of an open order for what has
// been paid towards its expired invoice, paidSats in all so far, less what
// was credited for it before. It returns what it credited.
func (s *Storage) CreditOrderPartPayment(ctx context.Context, orderID, invoiceID string, paidSats int64) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // ErrTxDone after Commit is expected

	o, err := lockOrder(ctx, tx, orderID)
	if err != nil {
		return 0, err
	}
	more := paidSats - o.paidCredited
	if o.outcome != OrderOpen || more <= 0 {
		return 0, nil
	}
	if err := addCreditsTx(ctx, tx, o.pubkey, more, CreditReasonOrderPartPaid, invoiceID); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE address_orders SET paid_credited_sats = $2, invoice_id = $3, updated_at = NOW() WHERE order_id = $1
	`, orderID, paidSats, invoiceID); err != nil {
		return 0, fmt.Errorf("failed to update order: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("failed to commit: %w", err)
	}
	return more, nil
}

// SettleAddressOrder ends an order whose invoice was paid paidSats. The buyer
// gets the name, with the order's credit staying taken; or, when the name is
// taken or cannot be registered, the paid sats and the order's credit back as
// credit. Whatever went back to the buyer when the invoice expired (the
// order's credit, and any part payment) is taken again; if it has been spent
// since, the name is not given and the rest of the payment is credited. An
// order that has already ended changes nothing.
func (s *Storage) SettleAddressOrder(ctx context.Context, orderID, invoiceID, domain string, paidSats int64) (*OrderSettlement, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // ErrTxDone after Commit is expected

	o, err := lockOrder(ctx, tx, orderID)
	if err != nil {
		return nil, err
	}
	if o.outcome != OrderOpen {
		return &OrderSettlement{Outcome: o.outcome, Already: true}, nil
	}

	held := o.creditHeld
	retake := o.paidCredited
	if !held {
		retake += o.creditSats
	}
	if retake > 0 {
		// Savepoint: a failed deduction must not abort the transaction.
		if _, err := tx.ExecContext(ctx, `SAVEPOINT retake`); err != nil {
			return nil, fmt.Errorf("savepoint: %w", err)
		}
		err := deductCreditsTx(ctx, tx, o.pubkey, retake, CreditReasonOrderRetaken, orderID)
		switch {
		case err == nil:
			held = o.creditSats > 0
		case errors.Is(err, ErrInsufficientCredits):
			if _, err := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT retake`); err != nil {
				return nil, fmt.Errorf("rollback to savepoint: %w", err)
			}
			// The part payment is already credited: credit the rest, and the
			// order's credit if it is still taken.
			return s.creditOrder(ctx, tx, orderID, invoiceID, o, paidSats-o.paidCredited, o.creditHeld, CreditReasonOrderShort)
		default:
			return nil, err
		}
	}

	if _, err := tx.ExecContext(ctx, `SAVEPOINT register`); err != nil {
		return nil, fmt.Errorf("savepoint: %w", err)
	}
	addr, regErr := registerAddressTx(ctx, tx, o.username, domain, o.pubkey, false)
	if regErr != nil || addr == nil {
		reason := CreditReasonRaceLoss
		if regErr != nil {
			reason = CreditReasonRegistrationError
			if _, err := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT register`); err != nil {
				return nil, fmt.Errorf("registration failed (%v); rollback to savepoint: %w", regErr, err)
			}
		}
		return s.creditOrder(ctx, tx, orderID, invoiceID, o, paidSats, held, reason)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE address_orders
		SET outcome = 'registered', credit_held = $2, invoice_id = $3, paid_credited_sats = 0, updated_at = NOW()
		WHERE order_id = $1
	`, orderID, held, invoiceID); err != nil {
		return nil, fmt.Errorf("failed to update order: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to commit: %w", err)
	}
	return &OrderSettlement{Outcome: OrderRegistered, Address: addr}, nil
}

// creditOrder ends the order with the paid sats, and its credit if still
// taken, back as credit; then commits tx.
func (s *Storage) creditOrder(ctx context.Context, tx *sql.Tx, orderID, invoiceID string, o *lockedOrder, paidSats int64, held bool, reason string) (*OrderSettlement, error) {
	credited := int64(0)
	if paidSats > 0 {
		if err := addCreditsTx(ctx, tx, o.pubkey, paidSats, reason, invoiceID); err != nil {
			return nil, err
		}
		credited += paidSats
	}
	if held && o.creditSats > 0 {
		if err := addCreditsTx(ctx, tx, o.pubkey, o.creditSats, CreditReasonOrderReturned, orderID); err != nil {
			return nil, err
		}
		credited += o.creditSats
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE address_orders
		SET outcome = 'credited', credit_held = FALSE, invoice_id = $2, paid_credited_sats = 0, updated_at = NOW()
		WHERE order_id = $1
	`, orderID, invoiceID); err != nil {
		return nil, fmt.Errorf("failed to update order: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to commit: %w", err)
	}
	return &OrderSettlement{Outcome: OrderCredited, CreditedSats: credited, Reason: reason}, nil
}

func addCreditsTx(ctx context.Context, tx *sql.Tx, pubkey string, amountSats int64, reason, referenceID string) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO pubkey_credits (pubkey, balance_sats)
		VALUES ($1, $2)
		ON CONFLICT (pubkey) DO UPDATE SET
			balance_sats = pubkey_credits.balance_sats + $2,
			updated_at = NOW()
	`, pubkey, amountSats); err != nil {
		return fmt.Errorf("failed to update credits: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO credit_history (pubkey, amount_sats, reason, reference_id)
		VALUES ($1, $2, $3, $4)
	`, pubkey, amountSats, reason, referenceID); err != nil {
		return fmt.Errorf("failed to record credit history: %w", err)
	}
	return nil
}

func deductCreditsTx(ctx context.Context, tx *sql.Tx, pubkey string, amountSats int64, reason, referenceID string) error {
	var balance int64
	err := tx.QueryRowContext(ctx, `
		UPDATE pubkey_credits
		SET balance_sats = balance_sats - $2, updated_at = NOW()
		WHERE pubkey = $1 AND balance_sats >= $2
		RETURNING balance_sats
	`, pubkey, amountSats).Scan(&balance)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrInsufficientCredits
	}
	if err != nil {
		return fmt.Errorf("failed to deduct credits: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO credit_history (pubkey, amount_sats, reason, reference_id)
		VALUES ($1, $2, $3, $4)
	`, pubkey, -amountSats, reason, referenceID); err != nil {
		return fmt.Errorf("failed to record credit history: %w", err)
	}
	return nil
}
