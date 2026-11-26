-- Accounts added by console users. Private accounts may be used by their owner only.
CREATE TABLE IF NOT EXISTS account_owners (
    account_id BIGINT PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    gateway_id BIGINT REFERENCES egress_gateways(id) ON DELETE SET NULL,
    disclosure_version VARCHAR(32) NOT NULL,
    disclosed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_account_owners_user ON account_owners(user_id);

-- One group per user and platform; only its owner may use it.
CREATE TABLE IF NOT EXISTS private_groups (
    group_id BIGINT PRIMARY KEY REFERENCES groups(id) ON DELETE CASCADE,
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    platform VARCHAR(50) NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (user_id, platform)
);

-- EG003 is mapped to an API error in internal/repository/error_translate.go.

-- An owned account belongs in its owner's private groups and nowhere else, and a
-- private group holds nothing else.
CREATE OR REPLACE FUNCTION public.enforce_private_account_group()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    account_owner BIGINT;
    group_owner BIGINT;
BEGIN
    SELECT user_id INTO account_owner FROM public.account_owners WHERE account_id = NEW.account_id;
    SELECT user_id INTO group_owner FROM public.private_groups WHERE group_id = NEW.group_id;
    IF account_owner IS DISTINCT FROM group_owner THEN
        RAISE EXCEPTION 'account % and group % do not have the same owner', NEW.account_id, NEW.group_id USING ERRCODE = 'EG003';
    END IF;
    RETURN NEW;
END;
$$;
DROP TRIGGER IF EXISTS trg_enforce_private_account_group ON account_groups;
CREATE TRIGGER trg_enforce_private_account_group
    BEFORE INSERT OR UPDATE OF account_id, group_id ON account_groups
    FOR EACH ROW EXECUTE FUNCTION public.enforce_private_account_group();

-- Nobody else may be allowed into, or hold a key for, a private group.
CREATE OR REPLACE FUNCTION public.enforce_private_group_user()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.group_id IS NOT NULL AND EXISTS (
        SELECT 1 FROM public.private_groups WHERE group_id = NEW.group_id AND user_id <> NEW.user_id
    ) THEN
        RAISE EXCEPTION 'group % is private to another user', NEW.group_id USING ERRCODE = 'EG003';
    END IF;
    RETURN NEW;
END;
$$;
DROP TRIGGER IF EXISTS trg_enforce_private_group_allowed ON user_allowed_groups;
CREATE TRIGGER trg_enforce_private_group_allowed
    BEFORE INSERT OR UPDATE ON user_allowed_groups
    FOR EACH ROW EXECUTE FUNCTION public.enforce_private_group_user();
DROP TRIGGER IF EXISTS trg_enforce_private_group_key ON api_keys;
CREATE TRIGGER trg_enforce_private_group_key
    BEFORE INSERT OR UPDATE OF group_id, user_id ON api_keys
    FOR EACH ROW EXECUTE FUNCTION public.enforce_private_group_user();

-- A private group stays exclusive, and is no other group's fallback.
CREATE OR REPLACE FUNCTION public.enforce_private_group_settings()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF NOT NEW.is_exclusive AND EXISTS (SELECT 1 FROM public.private_groups WHERE group_id = NEW.id) THEN
        RAISE EXCEPTION 'group % is private and must stay exclusive', NEW.id USING ERRCODE = 'EG003';
    END IF;
    IF EXISTS (
        SELECT 1 FROM public.private_groups
         WHERE group_id IN (NEW.fallback_group_id, NEW.fallback_group_id_on_invalid_request) AND group_id <> NEW.id
    ) THEN
        RAISE EXCEPTION 'a private group cannot be a fallback' USING ERRCODE = 'EG003';
    END IF;
    RETURN NEW;
END;
$$;
DROP TRIGGER IF EXISTS trg_enforce_private_group_settings ON groups;
CREATE TRIGGER trg_enforce_private_group_settings
    BEFORE INSERT OR UPDATE ON groups
    FOR EACH ROW EXECUTE FUNCTION public.enforce_private_group_settings();
