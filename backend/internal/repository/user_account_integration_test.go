//go:build integration

package repository

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/accountowner"
	"github.com/Wei-Shaw/sub2api/internal/pkg/credcrypt"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/egresstunnel"
	"github.com/Wei-Shaw/sub2api/internal/pkg/oauth"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// fakeClaude records the proxy each provider call would use.
type fakeClaude struct {
	calls atomic.Int64
	proxy atomic.Value
	fail  atomic.Bool
}

func (f *fakeClaude) GetOrganizationUUID(context.Context, string, string) (string, error) {
	return "", errors.New("unused")
}
func (f *fakeClaude) GetAuthorizationCode(context.Context, string, string, string, string, string, string) (string, error) {
	return "", errors.New("unused")
}
func (f *fakeClaude) ExchangeCodeForToken(_ context.Context, _, _, _, proxyURL string, _ bool) (*oauth.TokenResponse, error) {
	f.calls.Add(1)
	f.proxy.Store(proxyURL)
	if f.fail.Load() {
		return nil, errors.New("invalid_grant")
	}
	return &oauth.TokenResponse{AccessToken: "at-user-secret", RefreshToken: "rt-user-secret", TokenType: "Bearer", ExpiresIn: 3600}, nil
}
func (f *fakeClaude) RefreshToken(context.Context, string, string) (*oauth.TokenResponse, error) {
	return nil, errors.New("unused")
}

type userAccountEnv struct {
	svc      *service.UserAccountService
	gateways *service.EgressGatewayService
	claude   *fakeClaude
	admin    service.AdminService
	stopGW   func()
}

func newUserAccountEnv(t *testing.T, owner int64) (*userAccountEnv, service.EgressGateway) {
	t.Helper()
	restoreSealer(t)
	s, err := credcrypt.New(testCredentialKey)
	require.NoError(t, err)
	SetCredentialSealer(s)
	ctx := context.Background()
	cfg := &config.Config{}
	cfg.Gateway.Egress.Hub = config.GatewayEgressHubConfig{Enabled: true, AccountsEnabled: true, PrivateRateMultiplier: 1, MaxPerUser: 3, PortBase: 31000 + int(time.Now().UnixNano()%9000)}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	hub := egresstunnel.NewHub(egresstunnel.Settings{MeasureTime: 300 * time.Millisecond, Grace: 50 * time.Millisecond}, quiet)
	gateways := service.NewEgressGatewayService(NewEgressGatewayRepository(integrationDB), fakeProber{"203.0.113.9"}, cfg)
	require.NoError(t, gateways.Start(ctx, hub))
	srv := httptest.NewServer(hub.Wrap(http.NotFoundHandler()))
	token, _, err := gateways.CreateEnrollment(ctx, owner, "gw")
	require.NoError(t, err)
	pub, key := egressKey(t)
	device, err := gateways.Enroll(ctx, token, pub, "1")
	require.NoError(t, err)
	agentCtx, stop := context.WithCancel(ctx)
	agent := &egresstunnel.Agent{HubURL: srv.URL, Device: device, Key: key, Log: quiet, Serve: func(net.Conn) {}, Welcome: func(string, string) {}}
	go func() { _ = agent.Run(agentCtx) }()
	var gw service.EgressGateway
	require.Eventually(t, func() bool {
		rows, err := gateways.List(ctx, owner)
		if err != nil || len(rows) != 1 {
			return false
		}
		gw = rows[0]
		return gw.Connected && gw.MeasuredMbps != nil
	}, 15*time.Second, 20*time.Millisecond)

	users := NewUserRepository(integrationEntClient, integrationDB)
	proxies := NewProxyRepository(integrationEntClient, integrationDB)
	accounts := newAccountRepositoryWithSQL(integrationEntClient, integrationDB, nil)
	groups := newGroupRepositoryWithSQL(integrationEntClient, integrationDB)
	admin := service.NewAdminService(cfg, users, groups, accounts, proxies, NewAPIKeyRepository(integrationEntClient, integrationDB), nil, nil, nil, nil, nil, nil, nil,
		integrationEntClient, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	claude := &fakeClaude{}
	oauthSvc := service.NewOAuthService(proxies, claude)
	svc := service.NewUserAccountService(NewUserAccountRepository(integrationEntClient, integrationDB), admin, accounts, users, oauthSvc, gateways, nil, integrationEntClient, cfg)
	require.NoError(t, svc.Start(ctx))
	t.Cleanup(func() {
		svc.Stop()
		gateways.Stop()
		stop()
		hub.Close()
		srv.CloseClientConnections()
		srv.Close()
		oauthSvc.Stop()
		accountowner.Replace(nil)
	})
	return &userAccountEnv{svc: svc, gateways: gateways, claude: claude, admin: admin, stopGW: stop}, gw
}

// cleanOwned removes what a test left, before egressUser's own cleanup.
func cleanOwned(t *testing.T, users ...int64) {
	t.Helper()
	t.Cleanup(func() {
		for _, u := range users {
			for _, q := range []string{
				`DELETE FROM api_keys WHERE user_id = $1`,
				`DELETE FROM accounts WHERE id IN (SELECT account_id FROM account_owners WHERE user_id = $1)`,
				`DELETE FROM user_allowed_groups WHERE user_id = $1`,
				`WITH gone AS (DELETE FROM private_groups WHERE user_id = $1 RETURNING group_id) DELETE FROM groups WHERE id IN (SELECT group_id FROM gone)`,
			} {
				_, err := integrationDB.Exec(q, u)
				require.NoError(t, err)
			}
		}
	})
}

func (e *userAccountEnv) add(t *testing.T, user, gateway int64, concurrency int) (*service.UserAccount, error) {
	t.Helper()
	start, err := e.svc.StartClaude(context.Background(), user, gateway, false)
	if err != nil {
		return nil, err
	}
	return e.svc.FinishClaude(context.Background(), user, service.FinishClaudeInput{SessionID: start.SessionID, Code: "code", Name: "Mine", Concurrency: concurrency, Disclosure: service.UserAccountDisclosureVersion})
}

func TestUserAccountLifecycle(t *testing.T) {
	ctx := context.Background()
	owner, other := egressUser(t), egressUser(t)
	cleanOwned(t, owner, other)
	env, gw := newUserAccountEnv(t, owner)
	var privateID int64

	// Sign-in is tied to the user, the notice and the gateway.
	_, err := env.svc.StartClaude(ctx, other, gw.ID, false)
	require.ErrorIs(t, err, service.ErrEgressGatewayNotFound)
	start, err := env.svc.StartClaude(ctx, owner, gw.ID, false)
	require.NoError(t, err)
	fin := service.FinishClaudeInput{SessionID: start.SessionID, Code: "c", Name: "Mine", Concurrency: 2, Disclosure: service.UserAccountDisclosureVersion}
	_, err = env.svc.FinishClaude(ctx, other, fin)
	require.ErrorIs(t, err, service.ErrUserAccountSession)
	bad := fin
	bad.Disclosure = "old"
	_, err = env.svc.FinishClaude(ctx, owner, bad)
	require.ErrorIs(t, err, service.ErrUserAccountDisclosure)
	for _, f := range []func(*service.FinishClaudeInput){
		func(i *service.FinishClaudeInput) { i.Code = " " }, func(i *service.FinishClaudeInput) { i.Name = "a\nb" },
		func(i *service.FinishClaudeInput) { i.Concurrency = 0 }, func(i *service.FinishClaudeInput) { i.Concurrency = 1000 },
	} {
		bad = fin
		f(&bad)
		_, err = env.svc.FinishClaude(ctx, owner, bad)
		require.ErrorIs(t, err, service.ErrUserAccountInput)
	}
	require.Zero(t, env.claude.calls.Load(), "the provider was not contacted")
	env.claude.fail.Store(true)
	_, err = env.svc.FinishClaude(ctx, owner, fin)
	require.ErrorIs(t, err, service.ErrUserAccountSignIn)
	env.claude.fail.Store(false)

	a, err := env.svc.FinishClaude(ctx, owner, fin)
	require.NoError(t, err)
	require.Contains(t, env.claude.proxy.Load(), "@127.0.0.1:", "through the gateway")
	_, err = env.svc.FinishClaude(ctx, owner, fin)
	require.ErrorIs(t, err, service.ErrUserAccountSession, "single use")
	require.NotContains(t, rawCredentials(t, a.ID), "user-secret")
	require.NoError(t, integrationDB.QueryRow(`SELECT group_id FROM account_groups WHERE account_id = $1`, a.ID).Scan(&privateID))

	// Only its owner sees or changes it.
	rows, err := env.svc.List(ctx, other)
	require.NoError(t, err)
	require.Empty(t, rows)
	_, err = env.svc.Update(ctx, other, a.ID, service.UpdateUserAccountInput{Name: "stolen"})
	require.ErrorIs(t, err, service.ErrUserAccountNotFound)
	require.ErrorIs(t, env.svc.Delete(ctx, other, a.ID), service.ErrUserAccountNotFound)
	paused, slots := true, 4
	upd, err := env.svc.Update(ctx, owner, a.ID, service.UpdateUserAccountInput{Name: "Renamed", Paused: &paused, Concurrency: &slots})
	require.NoError(t, err)
	require.Equal(t, "Renamed", upd.Name)
	require.False(t, upd.Schedulable)
	require.Equal(t, 4, upd.Concurrency)
	tooMany := 100
	limit := 5
	_, err = env.gateways.Update(ctx, owner, gw.ID, "gw", &limit)
	require.NoError(t, err)
	_, err = env.svc.Update(ctx, owner, a.ID, service.UpdateUserAccountInput{Concurrency: &tooMany})
	require.ErrorIs(t, err, service.ErrEgressCapacityExceeded)
	foreign := int64(999999)
	_, err = env.svc.Update(ctx, owner, a.ID, service.UpdateUserAccountInput{GatewayID: &foreign})
	require.ErrorIs(t, err, service.ErrEgressGatewayNotFound)

	// Over capacity: nothing is left behind.
	_, err = env.add(t, owner, gw.ID, 10)
	require.ErrorIs(t, err, service.ErrEgressCapacityExceeded)
	rows, err = env.svc.List(ctx, owner)
	require.NoError(t, err)
	require.Len(t, rows, 1)

	// Deleting removes the credentials, not the row that usage refers to.
	require.NoError(t, env.svc.Delete(ctx, owner, a.ID))
	require.Equal(t, "{}", rawCredentials(t, a.ID))
	rows, err = env.svc.List(ctx, owner)
	require.NoError(t, err)
	require.Empty(t, rows)
	require.ErrorIs(t, accountowner.Check(context.WithValue(ctx, ctxkey.UserID, other), a.ID), accountowner.ErrNotOwner)

	// The same private group is used again.
	b, err := env.add(t, owner, gw.ID, 1)
	require.NoError(t, err)
	var again int64
	require.NoError(t, integrationDB.QueryRow(`SELECT group_id FROM account_groups WHERE account_id = $1`, b.ID).Scan(&again))
	require.Equal(t, privateID, again)
}

func TestUserAccountNeedsItsGateway(t *testing.T) {
	ctx := context.Background()
	owner := egressUser(t)
	cleanOwned(t, owner)
	env, gw := newUserAccountEnv(t, owner)
	start, err := env.svc.StartClaude(ctx, owner, gw.ID, true)
	require.NoError(t, err)
	env.stopGW()
	require.Eventually(t, func() bool {
		_, err := env.svc.FinishClaude(ctx, owner, service.FinishClaudeInput{SessionID: start.SessionID, Code: "c", Name: "x", Concurrency: 1, Disclosure: service.UserAccountDisclosureVersion})
		return errors.Is(err, service.ErrEgressOffline)
	}, 5*time.Second, 20*time.Millisecond)
	_, err = env.svc.StartClaude(ctx, owner, gw.ID, false)
	require.ErrorIs(t, err, service.ErrEgressOffline)
	require.Zero(t, env.claude.calls.Load(), "the provider was never contacted without the gateway")
}

// Every way an administrator, or a bug, could let someone else use a private account.
func TestPrivateAccountsStayPrivate(t *testing.T) {
	ctx := context.Background()
	owner, other := egressUser(t), egressUser(t)
	cleanOwned(t, owner, other)
	env, gw := newUserAccountEnv(t, owner)
	a, err := env.add(t, owner, gw.ID, 1)
	require.NoError(t, err)
	var private int64
	require.NoError(t, integrationDB.QueryRow(`SELECT group_id FROM account_groups WHERE account_id = $1`, a.ID).Scan(&private))
	accounts := newAccountRepositoryWithSQL(integrationEntClient, integrationDB, nil)
	users := NewUserRepository(integrationEntClient, integrationDB)
	public := mustCreateGroup(t, integrationEntClient, &service.Group{Name: "public-" + egressSuffix(), Platform: service.PlatformAnthropic})
	ordinary, err := egressAccount(t, nil, 1)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = integrationDB.Exec(`DELETE FROM groups WHERE id = $1`, public.ID) })

	require.ErrorIs(t, accounts.BindGroups(ctx, a.ID, []int64{public.ID}), service.ErrPrivateAccount)
	require.ErrorIs(t, accounts.BindGroups(ctx, a.ID, []int64{private, public.ID}), service.ErrPrivateAccount)
	require.ErrorIs(t, accounts.BindGroups(ctx, ordinary.ID, []int64{private}), service.ErrPrivateAccount)
	groupIDs := []int64{public.ID}
	_, err = env.admin.UpdateAccount(ctx, a.ID, &service.UpdateAccountInput{GroupIDs: &groupIDs})
	require.Error(t, err)
	var bound []int64
	bound, err = accounts.loadAccountGroupIDs(ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, []int64{private}, bound, "still bound as before")

	require.ErrorIs(t, users.AddGroupToAllowedGroups(ctx, other, private), service.ErrPrivateAccount)
	_, err = integrationDB.Exec(`INSERT INTO api_keys (user_id, key, name, group_id) VALUES ($1, $2, 'k', $3)`, other, "sk-"+egressSuffix(), private)
	require.ErrorContains(t, err, "private")
	_, err = integrationDB.Exec(`INSERT INTO api_keys (user_id, key, name, group_id) VALUES ($1, $2, 'k', $3)`, owner, "sk-"+egressSuffix(), private)
	require.NoError(t, err)
	_, err = integrationDB.Exec(`UPDATE api_keys SET user_id = $1 WHERE group_id = $2`, other, private)
	require.ErrorContains(t, err, "private")
	_, err = integrationDB.Exec(`UPDATE groups SET is_exclusive = FALSE WHERE id = $1`, private)
	require.ErrorContains(t, err, "exclusive")
	for _, col := range []string{"fallback_group_id", "fallback_group_id_on_invalid_request"} {
		_, err = integrationDB.Exec(`UPDATE groups SET `+col+` = $1 WHERE id = $2`, private, public.ID)
		require.ErrorContains(t, err, "fallback", col)
	}

	// The scheduler's lists without a group leave it out, even when it has no group.
	lists := func() map[string][]service.Account {
		out := map[string][]service.Account{}
		for name, f := range map[string]func() ([]service.Account, error){
			"platform": func() ([]service.Account, error) {
				return accounts.ListSchedulableByPlatform(ctx, service.PlatformAnthropic)
			},
			"platforms": func() ([]service.Account, error) {
				return accounts.ListSchedulableByPlatforms(ctx, []string{service.PlatformAnthropic})
			},
			"ungrouped": func() ([]service.Account, error) {
				return accounts.ListSchedulableUngroupedByPlatform(ctx, service.PlatformAnthropic)
			},
			"ungrouped platforms": func() ([]service.Account, error) {
				return accounts.ListSchedulableUngroupedByPlatforms(ctx, []string{service.PlatformAnthropic})
			},
		} {
			rows, err := f()
			require.NoError(t, err, name)
			out[name] = rows
		}
		return out
	}
	_, err = integrationDB.Exec(`DELETE FROM account_groups WHERE account_id = $1`, a.ID)
	require.NoError(t, err)
	for name, rows := range lists() {
		found := false
		for _, r := range rows {
			require.NotEqual(t, a.ID, r.ID, name)
			found = found || r.ID == ordinary.ID
		}
		require.True(t, found, "%s still lists ordinary accounts", name)
	}

	// And the last check, right before a provider call.
	upstream := NewHTTPUpstream(&config.Config{})
	call := func(user int64) error {
		req, err := http.NewRequestWithContext(context.WithValue(ctx, ctxkey.UserID, user), http.MethodPost, "https://provider.invalid/", strings.NewReader("{}"))
		require.NoError(t, err)
		resp, err := upstream.DoWithTLS(req, "http://127.0.0.1:1", a.ID, 1, nil)
		if resp != nil {
			_ = resp.Body.Close()
		}
		return err
	}
	require.ErrorIs(t, call(other), accountowner.ErrNotOwner)
	require.NotErrorIs(t, call(owner), accountowner.ErrNotOwner)
}

func TestDeletedUserLosesAccounts(t *testing.T) {
	ctx := context.Background()
	owner := egressUser(t)
	cleanOwned(t, owner)
	env, gw := newUserAccountEnv(t, owner)
	a, err := env.add(t, owner, gw.ID, 1)
	require.NoError(t, err)
	_, err = integrationDB.Exec(`UPDATE users SET deleted_at = NOW() WHERE id = $1`, owner)
	require.NoError(t, err)
	require.NoError(t, env.svc.Maintain(ctx))
	require.Equal(t, "{}", rawCredentials(t, a.ID))
	_, err = newAccountRepositoryWithSQL(integrationEntClient, integrationDB, nil).GetByID(ctx, a.ID)
	require.Error(t, err)
}

func egressSuffix() string { return strings.ReplaceAll(time.Now().Format("150405.000000000"), ".", "") }
