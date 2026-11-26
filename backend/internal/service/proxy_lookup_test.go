package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/egress"
	"github.com/Wei-Shaw/sub2api/internal/pkg/oauth"
	"github.com/stretchr/testify/require"
)

type lookupProxyRepo struct {
	ProxyRepository
	proxy *Proxy
	err   error
}

func (r lookupProxyRepo) GetByID(context.Context, int64) (*Proxy, error) { return r.proxy, r.err }

func TestProxyURLByID(t *testing.T) {
	ctx, id := context.Background(), int64(1)
	url, err := proxyURLByID(ctx, nil, nil)
	require.NoError(t, err)
	require.Empty(t, url)
	url, err = proxyURLByID(ctx, lookupProxyRepo{proxy: &Proxy{Protocol: "http", Host: "h", Port: 1}}, &id)
	require.NoError(t, err)
	require.Equal(t, "http://h:1", url)

	boom := errors.New("db down")
	for name, repo := range map[string]ProxyRepository{
		"no repository": nil, "deleted": lookupProxyRepo{err: ErrProxyNotFound}, "failed": lookupProxyRepo{err: boom}, "nil": lookupProxyRepo{},
	} {
		_, err := proxyURLByID(ctx, repo, &id)
		require.ErrorIs(t, err, ErrProxyUnavailable, name)
		require.Equal(t, egress.BlockedProxyURL, proxyURLOrBlocked(ctx, repo, &id), name)
	}
	require.Empty(t, proxyURLOrBlocked(ctx, nil, nil))
	require.Equal(t, egress.BlockedProxyURL, MissingProxy(7).URL())
}

// countingClaudeOAuth fails the test's expectation if the provider is contacted.
type countingClaudeOAuth struct{ calls int }

func (c *countingClaudeOAuth) GetOrganizationUUID(context.Context, string, string) (string, error) {
	c.calls++
	return "", errors.New("contacted")
}
func (c *countingClaudeOAuth) GetAuthorizationCode(context.Context, string, string, string, string, string, string) (string, error) {
	c.calls++
	return "", errors.New("contacted")
}
func (c *countingClaudeOAuth) ExchangeCodeForToken(context.Context, string, string, string, string, bool) (*oauth.TokenResponse, error) {
	c.calls++
	return nil, errors.New("contacted")
}
func (c *countingClaudeOAuth) RefreshToken(context.Context, string, string) (*oauth.TokenResponse, error) {
	c.calls++
	return nil, errors.New("contacted")
}

// Without its proxy, no step of signing in or refreshing may reach the provider.
func TestClaudeOAuthNeverBypassesTheProxy(t *testing.T) {
	ctx, id := context.Background(), int64(1)
	client := &countingClaudeOAuth{}
	svc := NewOAuthService(lookupProxyRepo{err: ErrProxyNotFound}, client)
	t.Cleanup(svc.Stop)

	_, err := svc.GenerateAuthURL(ctx, &id)
	require.ErrorIs(t, err, ErrProxyUnavailable)
	svc.sessionStore.Set("s", &oauth.OAuthSession{CreatedAt: time.Now(), ProxyURL: "http://earlier:1"})
	_, err = svc.ExchangeCode(ctx, &ExchangeCodeInput{SessionID: "s", Code: "c", ProxyID: &id})
	require.ErrorIs(t, err, ErrProxyUnavailable)
	_, err = svc.CookieAuth(ctx, &CookieAuthInput{SessionKey: "k", ProxyID: &id})
	require.ErrorIs(t, err, ErrProxyUnavailable)
	_, err = svc.RefreshAccountToken(ctx, &Account{ProxyID: &id, Credentials: map[string]any{"refresh_token": "r"}})
	require.ErrorIs(t, err, ErrProxyUnavailable)
	require.Zero(t, client.calls)
}
