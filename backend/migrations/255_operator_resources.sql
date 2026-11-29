-- Accounts and proxies created by users with the operator role. Operators see and
-- change only these; admins see everything. Operator accounts join the shared pool
-- (unlike account_owners, which keeps an account private to its owner).
-- Deleting the operator removes only these rows: the accounts and proxies stay,
-- managed by admins.
CREATE TABLE IF NOT EXISTS operator_accounts (
    account_id BIGINT PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_operator_accounts_user ON operator_accounts(user_id);

CREATE TABLE IF NOT EXISTS operator_proxies (
    proxy_id BIGINT PRIMARY KEY REFERENCES proxies(id) ON DELETE CASCADE,
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_operator_proxies_user ON operator_proxies(user_id);
