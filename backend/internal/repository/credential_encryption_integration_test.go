//go:build integration

package repository

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/credcrypt"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

var testCredentialKey = strings.Repeat("ab", 32)

func rawCredentials(t *testing.T, id int64) string {
	t.Helper()
	var raw string
	require.NoError(t, integrationDB.QueryRow(`SELECT credentials::text FROM accounts WHERE id = $1`, id).Scan(&raw))
	return raw
}

func credentialAccount(t *testing.T, raw string) int64 {
	t.Helper()
	var id int64
	require.NoError(t, integrationDB.QueryRow(`INSERT INTO accounts (name, platform, type, status, credentials) VALUES ('enc', 'anthropic', 'oauth', 'active', $1::jsonb) RETURNING id`, raw).Scan(&id))
	t.Cleanup(func() {
		_, err := integrationDB.Exec(`DELETE FROM accounts WHERE id = $1`, id)
		require.NoError(t, err)
	})
	return id
}

// restoreSealer restores the global sealer afterwards.
func restoreSealer(t *testing.T) {
	t.Helper()
	old := credentialSealer.Load()
	t.Cleanup(func() { credentialSealer.Store(old) })
}

func TestCredentialEncryptionMigration(t *testing.T) {
	ctx := context.Background()
	restoreSealer(t)
	SetCredentialSealer(nil)
	plain := `{"access_token":"at-secret","refresh_token":"rt-secret","expires_at":1764000000,"big":12345678901234567890,"service_account":{"k":"nested-secret","n":1},"email":"a@b.c","id_token":"","session_key":null,"api_key":"enc:v1:not-really"}`
	a := credentialAccount(t, plain)
	b := credentialAccount(t, `{"email":"only@plain"}`)
	deleted := credentialAccount(t, `{"api_key":"deleted-secret"}`)
	_, err := integrationDB.Exec(`UPDATE accounts SET deleted_at = NOW() WHERE id = $1`, deleted)
	require.NoError(t, err)
	before := rawCredentials(t, a)

	// A value that only looks sealed is refused as an unknown key: nothing is touched.
	err = PrepareCredentialEncryption(ctx, integrationDB, testCredentialKey)
	require.ErrorContains(t, err, "encrypted with key")
	_, err = integrationDB.Exec(`UPDATE accounts SET credentials = credentials || '{"api_key":"ak-secret"}' WHERE id = $1`, a)
	require.NoError(t, err)
	before = rawCredentials(t, a)

	require.NoError(t, PrepareCredentialEncryption(ctx, integrationDB, testCredentialKey))
	raw := rawCredentials(t, a)
	for _, secret := range []string{"at-secret", "rt-secret", "nested-secret", "ak-secret"} {
		require.NotContains(t, raw, secret)
	}
	require.NotContains(t, rawCredentials(t, deleted), "deleted-secret")
	require.Contains(t, raw, "12345678901234567890")
	require.Contains(t, raw, "a@b.c")
	require.Contains(t, rawCredentials(t, b), "only@plain")

	repo := newAccountRepositoryWithSQL(integrationEntClient, integrationDB, nil)
	got, err := repo.GetByID(ctx, a)
	require.NoError(t, err)
	require.Equal(t, "at-secret", got.GetCredential("access_token"))
	require.Equal(t, map[string]any{"k": "nested-secret", "n": float64(1)}, got.Credentials["service_account"])
	require.Equal(t, "", got.Credentials["id_token"])

	// Running it again changes nothing.
	require.NoError(t, PrepareCredentialEncryption(ctx, integrationDB, testCredentialKey))
	require.Equal(t, raw, rawCredentials(t, a))
	st, err := GetCredentialEncryptionStatus(ctx, integrationDB)
	require.NoError(t, err)
	require.Zero(t, st.PlainAccounts)

	// It refuses to start without the key, or with another one.
	require.ErrorContains(t, PrepareCredentialEncryption(ctx, integrationDB, ""), "CREDENTIALS_ENCRYPTION_KEY is not set")
	require.ErrorContains(t, PrepareCredentialEncryption(ctx, integrationDB, strings.Repeat("cd", 32)), "encrypted with key")
	require.Error(t, PrepareCredentialEncryption(ctx, integrationDB, "short"))
	_, err = DecryptStoredCredentials(ctx, integrationDB, strings.Repeat("cd", 32))
	require.ErrorIs(t, err, credcrypt.ErrWrongKey)
	require.Equal(t, raw, rawCredentials(t, a), "a failed rollback changes nothing")

	// Rollback restores the same data.
	_, err = DecryptStoredCredentials(ctx, integrationDB, testCredentialKey)
	require.NoError(t, err)
	require.JSONEq(t, before, rawCredentials(t, a))
	require.Contains(t, rawCredentials(t, a), "12345678901234567890")
	require.NoError(t, PrepareCredentialEncryption(ctx, integrationDB, ""))
	require.Nil(t, credentialSealer.Load())
}

func TestCredentialEncryptionWritePaths(t *testing.T) {
	ctx := context.Background()
	restoreSealer(t)
	s, err := credcrypt.New(testCredentialKey)
	require.NoError(t, err)
	SetCredentialSealer(s)
	repo := newAccountRepositoryWithSQL(integrationEntClient, integrationDB, nil)
	a := &service.Account{Name: "enc", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive, Schedulable: true,
		Credentials: map[string]any{"access_token": "at-1", "refresh_token": "rt-1", "expires_at": 5}, Extra: map[string]any{}, Concurrency: 1}
	require.NoError(t, repo.Create(ctx, a))
	t.Cleanup(func() { _, _ = integrationDB.Exec(`DELETE FROM accounts WHERE id = $1`, a.ID) })
	require.Equal(t, "at-1", a.GetCredential("access_token"), "the caller's account stays plain")
	plain := func() map[string]any {
		got, err := repo.GetByID(ctx, a.ID)
		require.NoError(t, err)
		return got.Credentials
	}
	noSecrets := func(step string) {
		raw := rawCredentials(t, a.ID)
		for _, secret := range []string{"at-", "rt-", "ak-"} {
			require.NotContains(t, raw, secret, step)
		}
	}
	noSecrets("create")

	got, err := repo.GetByID(ctx, a.ID)
	require.NoError(t, err)
	got.Credentials["access_token"] = "at-2"
	require.NoError(t, repo.Update(ctx, got))
	noSecrets("update")
	require.Equal(t, "at-2", plain()["access_token"])

	require.NoError(t, repo.UpdateCredentials(ctx, a.ID, map[string]any{"access_token": "at-3", "refresh_token": "rt-3"}))
	noSecrets("update credentials")

	// Compare and swap works on what the caller read.
	ok, err := repo.UpdateOpenAIOAuthCredentialsIfUnchanged(ctx, a.ID, map[string]any{"access_token": "at-old"}, nil, map[string]any{"access_token": "at-x"})
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = repo.UpdateOpenAIOAuthCredentialsIfUnchanged(ctx, a.ID, plain(), nil, map[string]any{"access_token": "at-4", "refresh_token": "rt-4"})
	require.NoError(t, err)
	require.True(t, ok)
	noSecrets("compare and swap")
	require.Equal(t, "at-4", plain()["access_token"])

	_, err = repo.BulkUpdate(ctx, []int64{a.ID}, service.AccountBulkUpdate{Credentials: map[string]any{"api_key": "ak-5"}})
	require.NoError(t, err)
	noSecrets("bulk")
	require.Equal(t, "ak-5", plain()["api_key"])
	require.Equal(t, "at-4", plain()["access_token"])

	// A secret that cannot be opened is dropped, never returned as ciphertext.
	other, err := credcrypt.New(strings.Repeat("cd", 32))
	require.NoError(t, err)
	SetCredentialSealer(other)
	require.NotContains(t, plain(), "access_token")
	SetCredentialSealer(nil)
	require.NotContains(t, plain(), "access_token")
}

func TestSchedulerCacheIsEncrypted(t *testing.T) {
	restoreSealer(t)
	s, err := credcrypt.New(testCredentialKey)
	require.NoError(t, err)
	SetCredentialSealer(s)
	account := service.Account{ID: 1, Credentials: map[string]any{"api_key": "ak-secret", "access_token": "at-secret", "base_url": "https://x"}}
	full, meta, err := marshalSchedulerCacheAccount(account)
	require.NoError(t, err)
	for _, payload := range [][]byte{full, meta} {
		require.NotContains(t, string(payload), "secret")
		got, err := decodeCachedAccountPayload(string(payload))
		require.NoError(t, err)
		require.Equal(t, "ak-secret", got.GetCredential("api_key"))
		require.Equal(t, "https://x", got.GetCredential("base_url"))
	}
	require.Equal(t, "ak-secret", account.Credentials["api_key"], "the caller's account stays plain")
	// Entries cached before encryption still work.
	old, err := json.Marshal(account)
	require.NoError(t, err)
	got, err := decodeCachedAccountPayload(string(old))
	require.NoError(t, err)
	require.Equal(t, "at-secret", got.GetCredential("access_token"))
}
