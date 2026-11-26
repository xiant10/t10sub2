-- Gateways run by console users. Ownership lives here, not on proxies or accounts.
CREATE TABLE IF NOT EXISTS egress_gateways (
    id BIGSERIAL PRIMARY KEY,
    owner_user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name VARCHAR(64) NOT NULL,
    device_id VARCHAR(63) NOT NULL UNIQUE,
    public_key VARCHAR(64) NOT NULL UNIQUE,
    -- Never reused, so that a proxy kept by accounts of a revoked gateway cannot
    -- start to point at someone else's.
    port INTEGER NOT NULL UNIQUE,
    proxy_id BIGINT NOT NULL UNIQUE REFERENCES proxies(id) ON DELETE CASCADE,
    capacity INTEGER NOT NULL CHECK (capacity > 0),
    capacity_limit INTEGER CHECK (capacity_limit > 0),
    measured_mbps DOUBLE PRECISION,
    measured_at TIMESTAMPTZ,
    exit_ip VARCHAR(64) NOT NULL DEFAULT '',
    version VARCHAR(32) NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_seen_at TIMESTAMPTZ,
    revoked_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_egress_gateways_owner ON egress_gateways(owner_user_id) WHERE revoked_at IS NULL;

CREATE TABLE IF NOT EXISTS egress_enrollments (
    token_hash VARCHAR(64) PRIMARY KEY,
    owner_user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name VARCHAR(64) NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ NOT NULL,
    used_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_egress_enrollments_owner ON egress_enrollments(owner_user_id, expires_at);

-- Accounts and proxies are changed from many places (admin, import, CRS sync, bulk
-- update), so these rules are enforced here. EG001/EG002 are mapped to API errors
-- in internal/repository/error_translate.go.

-- The route of a gateway's proxy is fixed; only its name may be edited.
CREATE OR REPLACE FUNCTION public.protect_egress_gateway_proxy()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF current_setting('sub2api.egress_gateway_write', true) = 'on' THEN
        RETURN NEW;
    END IF;
    IF (NEW.protocol, NEW.host, NEW.port, NEW.username, NEW.password, NEW.status,
        NEW.expires_at, NEW.fallback_mode, NEW.backup_proxy_id, NEW.deleted_at)
       IS NOT DISTINCT FROM
       (OLD.protocol, OLD.host, OLD.port, OLD.username, OLD.password, OLD.status,
        OLD.expires_at, OLD.fallback_mode, OLD.backup_proxy_id, OLD.deleted_at) THEN
        RETURN NEW;
    END IF;
    IF EXISTS (SELECT 1 FROM public.egress_gateways WHERE proxy_id = NEW.id) THEN
        RAISE EXCEPTION 'proxy % belongs to an egress gateway', NEW.id USING ERRCODE = 'EG001';
    END IF;
    RETURN NEW;
END;
$$;
DROP TRIGGER IF EXISTS trg_protect_egress_gateway_proxy ON proxies;
CREATE TRIGGER trg_protect_egress_gateway_proxy
    BEFORE UPDATE ON proxies
    FOR EACH ROW EXECUTE FUNCTION public.protect_egress_gateway_proxy();

-- The concurrency of a gateway's accounts must fit its capacity. Only changes that
-- add load are checked, so that lowering a capacity never blocks other edits.
CREATE OR REPLACE FUNCTION public.enforce_egress_gateway_capacity()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    room INTEGER;
    used BIGINT;
BEGIN
    IF NEW.proxy_id IS NULL OR NEW.deleted_at IS NOT NULL THEN
        RETURN NEW;
    END IF;
    IF TG_OP = 'UPDATE'
       AND NEW.proxy_id IS NOT DISTINCT FROM OLD.proxy_id
       AND OLD.deleted_at IS NULL
       AND NEW.concurrency <= OLD.concurrency THEN
        RETURN NEW;
    END IF;
    -- Locks the gateway, so that concurrent changes are counted one after another.
    SELECT LEAST(capacity, COALESCE(capacity_limit, capacity)) INTO room
      FROM public.egress_gateways WHERE proxy_id = NEW.proxy_id FOR UPDATE;
    IF NOT FOUND THEN
        RETURN NEW;
    END IF;
    SELECT COALESCE(SUM(concurrency), 0) INTO used
      FROM public.accounts
     WHERE proxy_id = NEW.proxy_id AND deleted_at IS NULL AND id IS DISTINCT FROM NEW.id;
    IF used + NEW.concurrency > room THEN
        RAISE EXCEPTION 'egress gateway capacity exceeded: % of % in use', used, room
            USING ERRCODE = 'EG002', DETAIL = GREATEST(room - used, 0)::TEXT;
    END IF;
    RETURN NEW;
END;
$$;
DROP TRIGGER IF EXISTS trg_enforce_egress_gateway_capacity ON accounts;
CREATE TRIGGER trg_enforce_egress_gateway_capacity
    BEFORE INSERT OR UPDATE OF proxy_id, concurrency, deleted_at ON accounts
    FOR EACH ROW EXECUTE FUNCTION public.enforce_egress_gateway_capacity();
