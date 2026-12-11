-- Migration 015: address orders paid partly with credit
--
-- A purchase paid partly with credit takes the credit before the BTCPay
-- invoice exists. Nothing returned it when the invoice expired, was invalid
-- or could not be created, and a race loss credited only the sats paid.
-- One row per order records the credit the order holds and how the order
-- ended. Every webhook for the order locks this row first, so repeated and
-- concurrent deliveries settle it once.
--
-- credit_held: the order's credit is currently deducted from the buyer.
-- outcome: open until the buyer has the name ('registered') or their sats
-- back as credit ('credited'); after that no delivery changes anything.
--
-- Idempotent (the init container reapplies every migration).

CREATE TABLE IF NOT EXISTS address_orders (
    order_id    TEXT PRIMARY KEY,
    pubkey      VARCHAR(64) NOT NULL CHECK (pubkey ~ '^[a-f0-9]{64}$'),
    username    TEXT NOT NULL,
    credit_sats BIGINT NOT NULL CHECK (credit_sats >= 0),
    credit_held BOOLEAN NOT NULL,
    invoice_id  TEXT,
    outcome     TEXT NOT NULL DEFAULT 'open' CHECK (outcome IN ('open', 'registered', 'credited')),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
