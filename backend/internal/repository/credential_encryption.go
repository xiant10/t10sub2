package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"

	"github.com/Wei-Shaw/sub2api/internal/pkg/credcrypt"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

// credentialSealer encrypts the secret fields of accounts.credentials. Outside this
// package credentials are always plain. nil = stored plain.
var credentialSealer atomic.Pointer[credcrypt.Sealer]

// SetCredentialSealer turns encryption on, or off with nil. Call it before any
// account is read.
func SetCredentialSealer(s *credcrypt.Sealer) { credentialSealer.Store(s) }

// Secrets that are not strings are sealed as JSON under another field name.
const sealedJSONField = "json:"

func sealCredentialValue(s *credcrypt.Sealer, key string, value any) any {
	switch v := value.(type) {
	case nil:
		return nil
	case string:
		if strings.TrimSpace(v) == "" { // SQL tests for blank values
			return v
		}
		return s.Seal(key, v)
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			return v // the caller's own marshal reports it
		}
		return s.Seal(sealedJSONField+key, string(raw))
	}
}

// sealCredentials returns credentials as they are stored.
func sealCredentials(in map[string]any) map[string]any {
	in = normalizeJSONMap(in)
	s := credentialSealer.Load()
	if s == nil {
		return in
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		if service.IsSensitiveCredentialKey(k) {
			v = sealCredentialValue(s, k, v)
		}
		out[k] = v
	}
	return out
}

// sealCredential is the stored form of one secret, for comparisons in SQL.
func sealCredential(field, value string) string {
	s := credentialSealer.Load()
	if s == nil || strings.TrimSpace(value) == "" {
		return value
	}
	return s.Seal(field, value)
}

func sealAPIKey(key string) string { return sealCredential("api_key", key) }

func sealAPIKeys(keys []string) []string {
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = sealAPIKey(k)
	}
	return out
}

func openCredentialValue(s *credcrypt.Sealer, key, sealed string) (any, error) {
	if plain, err := s.Open(key, sealed); err == nil {
		return plain, nil
	}
	raw, err := s.Open(sealedJSONField+key, sealed)
	if err != nil {
		return nil, err
	}
	var v any
	return v, json.Unmarshal([]byte(raw), &v)
}

// openCredentials returns a plain copy of stored credentials. A secret that cannot
// be opened is left out, so that it is never sent to a provider.
func openCredentials(in map[string]any) map[string]any {
	out := copyJSONMap(in)
	for k, v := range out {
		text, ok := v.(string)
		if !ok || !strings.HasPrefix(text, credcrypt.Prefix) || !service.IsSensitiveCredentialKey(k) {
			continue
		}
		s := credentialSealer.Load()
		if s != nil {
			if plain, err := openCredentialValue(s, k, text); err == nil {
				out[k] = plain
				continue
			}
		}
		slog.Error("credentials: a stored secret cannot be decrypted", "field", k)
		delete(out, k)
	}
	return out
}

// CredentialEncryptionStatus counts the secrets stored in accounts.
type CredentialEncryptionStatus struct {
	PlainAccounts     int
	EncryptedAccounts int
	KeyIDs            []string
}

// GetCredentialEncryptionStatus reads the state of the stored secrets.
func GetCredentialEncryptionStatus(ctx context.Context, db *sql.DB) (CredentialEncryptionStatus, error) {
	var st CredentialEncryptionStatus
	keys := pq.Array(service.SensitiveCredentialKeys)
	err := db.QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT id) FILTER (WHERE NOT sealed), COUNT(DISTINCT id) FILTER (WHERE sealed)
		  FROM (SELECT a.id, jsonb_typeof(e.value) = 'string' AND e.value #>> '{}' LIKE 'enc:v1:%' AS sealed
		          FROM accounts a, jsonb_each(a.credentials) e
		         WHERE jsonb_typeof(a.credentials) = 'object' AND e.key = ANY($1)
		           AND jsonb_typeof(e.value) <> 'null' AND btrim(e.value #>> '{}') <> '') s`, keys).Scan(&st.PlainAccounts, &st.EncryptedAccounts)
	if err != nil {
		return st, err
	}
	rows, err := db.QueryContext(ctx, `
		SELECT DISTINCT split_part(e.value #>> '{}', ':', 3)
		  FROM accounts a, jsonb_each(a.credentials) e
		 WHERE jsonb_typeof(a.credentials) = 'object' AND e.key = ANY($1)
		   AND jsonb_typeof(e.value) = 'string' AND e.value #>> '{}' LIKE 'enc:v1:%'`, keys)
	if err != nil {
		return st, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return st, err
		}
		st.KeyIDs = append(st.KeyIDs, id)
	}
	return st, rows.Err()
}

// PrepareCredentialEncryption makes the database match the configured key, before
// any account is read: it encrypts plain secrets, and refuses to go on when stored
// secrets need a key that is not configured.
func PrepareCredentialEncryption(ctx context.Context, db *sql.DB, hexKey string) error {
	var sealer *credcrypt.Sealer
	if strings.TrimSpace(hexKey) != "" {
		var err error
		if sealer, err = credcrypt.New(hexKey); err != nil {
			return err
		}
	}
	st, err := GetCredentialEncryptionStatus(ctx, db)
	if err != nil {
		return err
	}
	for _, id := range st.KeyIDs {
		if sealer == nil {
			return fmt.Errorf("%d accounts have encrypted credentials but CREDENTIALS_ENCRYPTION_KEY is not set", st.EncryptedAccounts)
		}
		if id != sealer.KeyID() {
			return fmt.Errorf("stored credentials were encrypted with key %s, but the configured key is %s", id, sealer.KeyID())
		}
	}
	SetCredentialSealer(sealer)
	if sealer == nil || st.PlainAccounts == 0 {
		return nil
	}
	n, err := rewriteCredentials(ctx, db, sealCredentialsIfPlain(sealer))
	if err != nil {
		return fmt.Errorf("encrypt stored credentials: %w", err)
	}
	slog.Info("credentials: encrypted stored secrets", "accounts", n, "key_id", sealer.KeyID())
	return nil
}

// DecryptStoredCredentials undoes the encryption, so that the key can be removed or
// an older version can run.
func DecryptStoredCredentials(ctx context.Context, db *sql.DB, hexKey string) (int, error) {
	sealer, err := credcrypt.New(hexKey)
	if err != nil {
		return 0, err
	}
	return rewriteCredentials(ctx, db, func(in map[string]any) (map[string]any, bool, error) {
		out, changed := copyJSONMap(in), false
		for k, v := range in {
			text, ok := v.(string)
			if !ok || !strings.HasPrefix(text, credcrypt.Prefix) || !service.IsSensitiveCredentialKey(k) {
				continue
			}
			plain, err := openCredentialValue(sealer, k, text)
			if err != nil {
				return nil, false, fmt.Errorf("field %s: %w", k, err)
			}
			out[k], changed = plain, true
		}
		return out, changed, nil
	})
}

func sealCredentialsIfPlain(s *credcrypt.Sealer) func(map[string]any) (map[string]any, bool, error) {
	return func(in map[string]any) (map[string]any, bool, error) {
		out, changed := copyJSONMap(in), false
		for k, v := range in {
			if !service.IsSensitiveCredentialKey(k) {
				continue
			}
			if text, ok := v.(string); ok && strings.HasPrefix(text, credcrypt.Prefix) {
				// Sealed already. A plain secret that only looks sealed does not open.
				if _, err := openCredentialValue(s, k, text); err == nil {
					continue
				}
			}
			sealed := sealCredentialValue(s, k, v)
			if text, ok := sealed.(string); ok && text != v {
				// Never store what cannot be read back.
				if _, err := openCredentialValue(s, k, text); err != nil {
					return nil, false, fmt.Errorf("field %s: %w", k, err)
				}
				out[k], changed = sealed, true
			}
		}
		return out, changed, nil
	}
}

// rewriteCredentials changes all accounts, deleted ones included, or none.
func rewriteCredentials(ctx context.Context, db *sql.DB, change func(map[string]any) (map[string]any, bool, error)) (int, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('sub2api.credential_encryption'))`); err != nil {
		return 0, err
	}
	type row struct {
		id  int64
		raw []byte
	}
	changed := 0
	for last := int64(0); ; {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, credentials FROM accounts
			 WHERE id > $1 AND jsonb_typeof(credentials) = 'object' ORDER BY id LIMIT 500 FOR UPDATE`, last)
		if err != nil {
			return 0, err
		}
		var batch []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.id, &r.raw); err != nil {
				_ = rows.Close()
				return 0, err
			}
			batch = append(batch, r)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return 0, err
		}
		_ = rows.Close()
		if len(batch) == 0 {
			return changed, tx.Commit()
		}
		for _, r := range batch {
			last = r.id
			var in map[string]any
			dec := json.NewDecoder(strings.NewReader(string(r.raw)))
			dec.UseNumber() // numbers must come back exactly
			if err := dec.Decode(&in); err != nil {
				return 0, fmt.Errorf("account %d: %w", r.id, err)
			}
			out, ok, err := change(in)
			if err != nil {
				return 0, fmt.Errorf("account %d: %w", r.id, err)
			}
			if !ok {
				continue
			}
			raw, err := json.Marshal(out)
			if err != nil {
				return 0, fmt.Errorf("account %d: %w", r.id, err)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE accounts SET credentials = $2::jsonb WHERE id = $1`, r.id, string(raw)); err != nil {
				return 0, fmt.Errorf("account %d: %w", r.id, err)
			}
			changed++
		}
	}
}
