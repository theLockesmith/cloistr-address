-- Migration 016: credit the paid part of an expired address order
--
-- An invoice can expire partly paid (on chain). Those sats go back to the
-- buyer as credit; paid_credited_sats is how much of the invoice's payment
-- has been credited so far, so each sat is credited once, and taken back if
-- the buyer later pays the rest and gets the name.
--
-- Idempotent (the init container reapplies every migration).

ALTER TABLE address_orders
    ADD COLUMN IF NOT EXISTS paid_credited_sats BIGINT NOT NULL DEFAULT 0
        CHECK (paid_credited_sats >= 0);
