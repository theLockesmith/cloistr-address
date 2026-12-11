-- Test schema matching production (subset needed for integration tests)

CREATE TABLE users (
    pubkey CHAR(64) PRIMARY KEY CONSTRAINT pubkey_hex CHECK (pubkey ~ '^[0-9a-f]{64}$'),
    display_name VARCHAR(255),
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    is_platform_admin BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_seen_at TIMESTAMPTZ,
    invited_by CHAR(64),
    notes TEXT
);

CREATE TABLE addresses (
    id SERIAL PRIMARY KEY,
    username VARCHAR(50) NOT NULL,
    domain VARCHAR(255) NOT NULL DEFAULT 'cloistr.xyz',
    pubkey CHAR(64) NOT NULL,
    active BOOLEAN NOT NULL DEFAULT TRUE,
    verified BOOLEAN NOT NULL DEFAULT TRUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ,
    grace_period_ends TIMESTAMPTZ,
    ban_reason TEXT,
    display_name VARCHAR(255),
    last_transfer_at TIMESTAMPTZ,
    is_primary BOOLEAN NOT NULL DEFAULT FALSE,
    nip05_active BOOLEAN NOT NULL DEFAULT FALSE,
    auto_assigned BOOLEAN NOT NULL DEFAULT FALSE
);

-- Production's unique indexes (migration 005 and the original schema; read
-- from production 2026-10-20). Without them the test database accepts what
-- production refuses: concurrent first ensures created up to 11 primaries here.
CREATE UNIQUE INDEX addresses_unique_username ON addresses(username, domain);
CREATE UNIQUE INDEX idx_addresses_one_primary ON addresses(pubkey) WHERE is_primary;
CREATE UNIQUE INDEX idx_addresses_one_nip05 ON addresses(pubkey) WHERE nip05_active;

CREATE TABLE address_lightning (
    address_id INTEGER NOT NULL PRIMARY KEY,
    mode VARCHAR(20) NOT NULL DEFAULT 'disabled',
    proxy_address TEXT,
    nwc_connection TEXT,
    min_sendable_msats BIGINT NOT NULL DEFAULT 1000,
    max_sendable_msats BIGINT NOT NULL DEFAULT 100000000,
    comment_allowed INTEGER NOT NULL DEFAULT 255,
    allows_nostr BOOLEAN NOT NULL DEFAULT TRUE,
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    nwc_relay_url TEXT,
    nwc_wallet_pubkey TEXT,
    nwc_secret_encrypted TEXT,
    nwc_last_success_at TIMESTAMPTZ,
    nwc_last_error TEXT,
    nwc_error_count INTEGER DEFAULT 0
);

-- From unified-platform-schema.sql.
CREATE TABLE address_relays (
    id SERIAL PRIMARY KEY,
    address_id INTEGER NOT NULL REFERENCES addresses(id) ON DELETE CASCADE,
    relay_url TEXT NOT NULL CONSTRAINT relay_url_format CHECK (relay_url ~ '^wss?://'),
    priority INTEGER NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT unique_address_relay UNIQUE (address_id, relay_url)
);

CREATE TABLE reserved_usernames (
    username VARCHAR(50) NOT NULL PRIMARY KEY,
    reserved_for_pubkey CHAR(64),
    reason TEXT,
    reserved_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE address_ownership (
    id SERIAL PRIMARY KEY,
    username VARCHAR(50) NOT NULL,
    domain VARCHAR(255) NOT NULL DEFAULT 'cloistr.xyz',
    pubkey CHAR(64) NOT NULL,
    valid_from TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    valid_to TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE OR REPLACE FUNCTION is_username_available(check_username VARCHAR)
RETURNS BOOLEAN AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM addresses WHERE username = LOWER(check_username) AND active = TRUE) THEN
        RETURN FALSE;
    END IF;
    IF EXISTS (SELECT 1 FROM reserved_usernames WHERE username = LOWER(check_username) AND reserved_for_pubkey IS NULL) THEN
        RETURN FALSE;
    END IF;
    RETURN TRUE;
END;
$$ LANGUAGE plpgsql;

CREATE TABLE quota_types (
    id VARCHAR(50) PRIMARY KEY,
    display_name VARCHAR(100) NOT NULL,
    description TEXT,
    unit VARCHAR(20) NOT NULL,
    shared_across_services TEXT[],
    default_limit BIGINT NOT NULL DEFAULT 0,
    default_limit_free BIGINT NOT NULL DEFAULT 0
);

INSERT INTO quota_types (id, display_name, unit, default_limit, default_limit_free)
VALUES ('storage_bytes', 'Storage', 'bytes', 1073741824, 104857600);

CREATE TABLE quota_grants (
    id SERIAL PRIMARY KEY,
    pubkey CHAR(64) NOT NULL,
    quota_type_id VARCHAR(50) NOT NULL,
    bytes BIGINT NOT NULL,
    source VARCHAR(20) NOT NULL,
    reference_id TEXT,
    granted_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ,
    -- As in migration 006, and in production (checked 2026-12-10).
    CONSTRAINT quota_grants_source_check CHECK (source IN ('subscription', 'topup', 'admin'))
);

CREATE TABLE user_quota_usage (
    pubkey CHAR(64) NOT NULL,
    quota_type_id VARCHAR(50) NOT NULL,
    service VARCHAR(50) NOT NULL,
    bytes BIGINT NOT NULL DEFAULT 0,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (pubkey, quota_type_id, service)
);

CREATE TABLE user_quotas (
    pubkey CHAR(64) NOT NULL,
    quota_type_id VARCHAR(50) NOT NULL,
    quota_limit BIGINT NOT NULL,
    current_usage BIGINT NOT NULL DEFAULT 0,
    last_updated TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (pubkey, quota_type_id)
);

-- Tenant tables matching PRODUCTION schema
CREATE TABLE tenants (
    id VARCHAR(50) PRIMARY KEY,
    display_name VARCHAR(255) NOT NULL,
    owner_pubkey CHAR(64) NOT NULL REFERENCES users(pubkey),
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    billing_pubkey CHAR(64) REFERENCES users(pubkey),
    billing_email VARCHAR(255),
    notes TEXT,
    CONSTRAINT id_format CHECK (id ~ '^[a-z0-9_-]{2,50}$'),
    CONSTRAINT pubkey_hex CHECK (owner_pubkey ~ '^[0-9a-f]{64}$')
);

CREATE TABLE tenant_members (
    tenant_id VARCHAR(50) NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    pubkey CHAR(64) NOT NULL REFERENCES users(pubkey) ON DELETE CASCADE,
    role VARCHAR(20) NOT NULL DEFAULT 'member',
    joined_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    invited_by CHAR(64),
    PRIMARY KEY (tenant_id, pubkey),
    CONSTRAINT pubkey_hex CHECK (pubkey ~ '^[0-9a-f]{64}$'),
    CONSTRAINT role_check CHECK (role IN ('owner', 'admin', 'member'))
);

CREATE TABLE tenant_quotas (
    tenant_id VARCHAR(50) NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    quota_type_id VARCHAR(50) NOT NULL REFERENCES quota_types(id),
    quota_limit BIGINT NOT NULL,
    current_usage BIGINT NOT NULL DEFAULT 0 CONSTRAINT usage_not_negative CHECK (current_usage >= 0),
    last_updated TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, quota_type_id)
);

CREATE INDEX IF NOT EXISTS idx_tenant_members_pubkey ON tenant_members(pubkey);

-- effective_quota function from migration 010
CREATE OR REPLACE FUNCTION effective_quota(check_pubkey CHAR(64), check_quota_type VARCHAR(50))
RETURNS TABLE (quota_limit BIGINT, current_usage BIGINT, remaining BIGINT) AS $$
DECLARE
    is_named BOOLEAN; override BIGINT; base_limit BIGINT;
    grant_total BIGINT; used_total BIGINT; eff_limit BIGINT;
    t_id TEXT; t_limit BIGINT;
BEGIN
    SELECT tm.tenant_id INTO t_id FROM tenant_members tm WHERE tm.pubkey = check_pubkey LIMIT 1;
    IF t_id IS NOT NULL THEN
        SELECT tq.quota_limit INTO t_limit FROM tenant_quotas tq
        WHERE tq.tenant_id = t_id AND tq.quota_type_id = check_quota_type;
        IF t_limit IS NOT NULL THEN
            SELECT COALESCE(SUM(u.bytes), 0) INTO used_total
            FROM user_quota_usage u
            JOIN tenant_members tm ON tm.pubkey = u.pubkey AND tm.tenant_id = t_id
            WHERE u.quota_type_id = check_quota_type;
            SELECT COALESCE(SUM(qg.bytes), 0) INTO grant_total
            FROM quota_grants qg
            JOIN tenant_members tm ON tm.pubkey = qg.pubkey AND tm.tenant_id = t_id
            WHERE qg.quota_type_id = check_quota_type
              AND (qg.expires_at IS NULL OR qg.expires_at > NOW());
            IF t_limit = 0 THEN eff_limit := 0;
            ELSE eff_limit := t_limit + grant_total; END IF;
            RETURN QUERY SELECT eff_limit, used_total,
                CASE WHEN eff_limit = 0 THEN 0::BIGINT ELSE GREATEST(0, eff_limit - used_total) END;
            RETURN;
        END IF;
    END IF;
    is_named := EXISTS (
        SELECT 1 FROM addresses WHERE pubkey = check_pubkey AND active = TRUE
        AND COALESCE(auto_assigned, FALSE) = FALSE
    );
    SELECT uq.quota_limit INTO override FROM user_quotas uq
    WHERE uq.pubkey = check_pubkey AND uq.quota_type_id = check_quota_type;
    IF override IS NOT NULL THEN base_limit := override;
    ELSE
        SELECT CASE WHEN is_named THEN qt.default_limit ELSE qt.default_limit_free END
        INTO base_limit FROM quota_types qt WHERE qt.id = check_quota_type;
        IF base_limit IS NULL THEN base_limit := 0; END IF;
    END IF;
    SELECT COALESCE(SUM(qg.bytes), 0) INTO grant_total FROM quota_grants qg
    WHERE qg.pubkey = check_pubkey AND qg.quota_type_id = check_quota_type
      AND (qg.expires_at IS NULL OR qg.expires_at > NOW());
    SELECT COALESCE(SUM(u.bytes), 0) INTO used_total FROM user_quota_usage u
    WHERE u.pubkey = check_pubkey AND u.quota_type_id = check_quota_type;
    IF base_limit = 0 THEN eff_limit := 0;
    ELSE eff_limit := base_limit + grant_total; END IF;
    RETURN QUERY SELECT eff_limit, used_total,
        CASE WHEN eff_limit = 0 THEN 0::BIGINT ELSE GREATEST(0, eff_limit - used_total) END;
END;
$$ LANGUAGE plpgsql;

-- Credits (production definitions, measured 2026-10-16; the updated_at
-- trigger is omitted, the code sets updated_at itself)
CREATE TABLE pubkey_credits (
    pubkey VARCHAR(64) PRIMARY KEY CONSTRAINT pubkey_format CHECK (pubkey ~ '^[a-f0-9]{64}$'),
    balance_sats BIGINT NOT NULL DEFAULT 0 CONSTRAINT balance_non_negative CHECK (balance_sats >= 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE credit_history (
    id SERIAL PRIMARY KEY,
    pubkey VARCHAR(64) NOT NULL,
    amount_sats INTEGER NOT NULL,
    reason TEXT NOT NULL,
    reference_id TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX idx_credit_history_pubkey ON credit_history(pubkey);
CREATE INDEX idx_credit_history_created ON credit_history(created_at);

-- From migration 002.
CREATE TABLE credit_withdrawals (
    id SERIAL PRIMARY KEY,
    pubkey VARCHAR(64) NOT NULL,
    amount_sats BIGINT NOT NULL CONSTRAINT amount_positive CHECK (amount_sats > 0),
    lightning_address TEXT NOT NULL,
    status VARCHAR(20) NOT NULL DEFAULT 'pending'
        CONSTRAINT status_check CHECK (status IN ('pending', 'processing', 'completed', 'failed')),
    payment_hash TEXT,
    error_message TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at TIMESTAMPTZ
);

-- Name pricing (unified-platform-schema.sql), with migration 006's free standard tier.
CREATE TABLE username_tiers (
    id SERIAL PRIMARY KEY,
    tier_name VARCHAR(50) UNIQUE NOT NULL,
    min_length INTEGER NOT NULL,
    max_length INTEGER,
    price_sats BIGINT NOT NULL,
    description TEXT,
    enabled BOOLEAN NOT NULL DEFAULT TRUE
);
INSERT INTO username_tiers (tier_name, min_length, max_length, price_sats) VALUES
    ('ultra', 2, 2, 50000), ('premium', 3, 3, 10000), ('short', 4, 5, 5000), ('standard', 6, NULL, 0);

CREATE OR REPLACE FUNCTION get_username_price(username_length INTEGER) RETURNS BIGINT AS $$
    SELECT price_sats FROM username_tiers
    WHERE enabled AND username_length >= min_length AND (max_length IS NULL OR username_length <= max_length)
    ORDER BY price_sats DESC LIMIT 1;
$$ LANGUAGE sql;

-- products: platform catalog (unified-platform-schema.sql).
CREATE TABLE products (
    id VARCHAR(50) PRIMARY KEY,
    display_name VARCHAR(100) NOT NULL,
    description TEXT,
    price_sats BIGINT NOT NULL,
    product_type VARCHAR(20) NOT NULL,
    billing_period VARCHAR(20),
    grants_service_access VARCHAR(50)[],
    grants_quota_increases JSONB,
    bundle_id VARCHAR(50),
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    CONSTRAINT product_type_check CHECK (product_type IN ('one_time', 'subscription')),
    CONSTRAINT billing_period_check CHECK (
        (product_type = 'subscription' AND billing_period IS NOT NULL) OR
        (product_type = 'one_time' AND billing_period IS NULL)
    )
);

-- audit_log, copied from arbiter/cloistr/schemas/unified-platform-schema.sql (base
-- table + the admin hash-chain section). Every admin mutation writes a row here,
-- so without it no admin write path can be tested against the database.
CREATE TABLE IF NOT EXISTS audit_log (
    id SERIAL PRIMARY KEY,

    -- What changed
    table_name VARCHAR(50) NOT NULL,
    record_id TEXT,  -- Primary key of affected record
    action VARCHAR(50) NOT NULL,

    -- Who/what
    actor_pubkey CHAR(64),
    actor_type VARCHAR(20) NOT NULL DEFAULT 'user',  -- 'user', 'system', 'webhook'

    -- When
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    -- Details
    old_values JSONB,
    new_values JSONB,
    metadata JSONB,

    -- Request context
    ip_address INET,
    user_agent TEXT
);

CREATE INDEX IF NOT EXISTS idx_audit_log_table ON audit_log(table_name);
CREATE INDEX IF NOT EXISTS idx_audit_log_actor ON audit_log(actor_pubkey);
CREATE INDEX IF NOT EXISTS idx_audit_log_action ON audit_log(action);
CREATE INDEX IF NOT EXISTS idx_audit_log_time ON audit_log(created_at);
CREATE INDEX IF NOT EXISTS idx_audit_log_record ON audit_log(table_name, record_id);
ALTER TABLE audit_log ADD COLUMN IF NOT EXISTS subject_pubkey CHAR(64);
-- pgcrypto for digest(); no-op if already present.
CREATE EXTENSION IF NOT EXISTS pgcrypto;

-- Non-repudiation + tamper-evident chaining on the existing audit_log.
ALTER TABLE audit_log ADD COLUMN IF NOT EXISTS signature TEXT;   -- NIP-98 schnorr sig (hex) of the admin action
ALTER TABLE audit_log ADD COLUMN IF NOT EXISTS prev_hash TEXT;   -- chain tip at insert time
ALTER TABLE audit_log ADD COLUMN IF NOT EXISTS entry_hash TEXT;  -- sha256(prev_hash || canonical(row))

-- Hash-chain trigger: entry_hash links each row to the previous, so any edit/delete
-- of historical rows is detectable by re-walking the chain. A txn-level advisory lock
-- serializes concurrent inserts so the chain can't fork.
CREATE OR REPLACE FUNCTION audit_log_chain() RETURNS TRIGGER AS $$
DECLARE
    tip TEXT;
    payload TEXT;
BEGIN
    PERFORM pg_advisory_xact_lock(hashtext('audit_log_chain'));

    SELECT entry_hash INTO tip
    FROM audit_log
    WHERE entry_hash IS NOT NULL
    ORDER BY id DESC
    LIMIT 1;

    NEW.prev_hash := tip;  -- NULL for the very first entry

    payload := coalesce(NEW.prev_hash, '')
        || '|' || coalesce(NEW.table_name, '')
        || '|' || coalesce(NEW.record_id, '')
        || '|' || coalesce(NEW.action, '')
        || '|' || coalesce(NEW.actor_pubkey, '')
        || '|' || coalesce(NEW.actor_type, '')
        || '|' || coalesce(NEW.old_values::text, '')
        || '|' || coalesce(NEW.new_values::text, '')
        || '|' || coalesce(NEW.signature, '')
        || '|' || coalesce(to_char(NEW.created_at, 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'), '');

    NEW.entry_hash := encode(digest(payload, 'sha256'), 'hex');
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_audit_log_chain ON audit_log;
CREATE TRIGGER trg_audit_log_chain
    BEFORE INSERT ON audit_log
    FOR EACH ROW EXECUTE FUNCTION audit_log_chain();
