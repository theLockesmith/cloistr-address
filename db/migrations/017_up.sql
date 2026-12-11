-- Migration 017: NIP-98 events are accepted once
--
-- A signed NIP-98 header is valid for a minute either side of its
-- created_at. Recording each accepted event id makes a header that has been
-- seen once useless to anyone who copies it. expires_at is created_at plus
-- five times that window; a row past it can be deleted, since its event would
-- fail the time check anyway.
--
-- Idempotent (the init container reapplies every migration).

CREATE TABLE IF NOT EXISTS nip98_used_events (
    event_id   CHAR(64) PRIMARY KEY,
    expires_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS nip98_used_events_expires_at ON nip98_used_events (expires_at);

-- One insert per signed-in request and a delete every 10 minutes: vacuum
-- this small, churning table early. ALTER, not CREATE ... WITH, so a rerun
-- also applies it; it takes only a SHARE UPDATE EXCLUSIVE lock.
ALTER TABLE nip98_used_events SET (
    autovacuum_vacuum_scale_factor = 0.01,
    autovacuum_vacuum_cost_delay = 2
);
