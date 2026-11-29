//go:build integration

package repository

import (
	"context"
	"testing"

	"github.com/xiant10/t10sub2/internal/config"
	"github.com/xiant10/t10sub2/internal/pkg/operatorscope"
	"github.com/xiant10/t10sub2/internal/service"
	"github.com/stretchr/testify/require"
)

func TestOperatorOwnsWhatItCreates(t *testing.T) {
	ctx := context.Background()
	alice, bob := egressUser(t), egressUser(t)
	cfg := &config.Config{}
	users := NewUserRepository(integrationEntClient, integrationDB)
	proxies := NewProxyRepository(integrationEntClient, integrationDB)
	accounts := newAccountRepositoryWithSQL(integrationEntClient, integrationDB, nil)
	groups := newGroupRepositoryWithSQL(integrationEntClient, integrationDB)
	admin := service.NewAdminService(cfg, users, groups, accounts, proxies, NewAPIKeyRepository(integrationEntClient, integrationDB), nil, nil, nil, nil, nil, nil, nil,
		integrationEntClient, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	owners := NewOperatorResourceRepository(integrationDB)

	var made []int64
	var madeProxies []int64
	var madeGateways []int64
	t.Cleanup(func() {
		for _, id := range made {
			_, _ = integrationDB.Exec(`DELETE FROM accounts WHERE id = $1`, id)
		}
		for _, id := range madeGateways {
			_, _ = integrationDB.Exec(`DELETE FROM egress_gateways WHERE id = $1`, id)
		}
		for _, id := range madeProxies {
			_, _ = integrationDB.Exec(`DELETE FROM proxies WHERE id = $1`, id)
		}
	})
	create := func(ctx context.Context, name string, proxyID *int64) *service.Account {
		a, err := admin.CreateAccount(ctx, &service.CreateAccountInput{
			Name: name, Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey,
			Credentials: map[string]any{"api_key": "sk-test-" + name}, Concurrency: 1, ProxyID: proxyID,
			SkipDefaultGroupBind: true,
		})
		require.NoError(t, err)
		made = append(made, a.ID)
		return a
	}
	newGatewayProxy := func(ownerID int64, name string, port int) *service.Proxy {
		p, err := admin.CreateProxy(ctx, &service.CreateProxyInput{Name: name, Protocol: "http", Host: "127.0.0.1", Port: port, Username: "t10sub2"})
		require.NoError(t, err)
		madeProxies = append(madeProxies, p.ID)
		var gwID int64
		err = integrationDB.QueryRow(`
			INSERT INTO egress_gateways (name, token_hash, token_prefix, tunnel_password, local_port, proxy_id, owner_user_id)
			VALUES ($1, $2, 't10gw_test', 'pw', $3, $4, $5)
			RETURNING id`,
			name, "hash-"+name, port, p.ID, ownerID,
		).Scan(&gwID)
		require.NoError(t, err)
		madeGateways = append(madeGateways, gwID)
		return p
	}
	newProxy := func(ctx context.Context, name string) *service.Proxy {
		p, err := admin.CreateProxy(ctx, &service.CreateProxyInput{Name: name, Protocol: "http", Host: "203.0.113.20", Port: 3128})
		require.NoError(t, err)
		madeProxies = append(madeProxies, p.ID)
		return p
	}

	actx, bctx := operatorscope.With(ctx, alice), operatorscope.With(ctx, bob)
	ap := newGatewayProxy(alice, "alice-gw", 29101)
	bp := newGatewayProxy(bob, "bob-gw", 29102)
	adminProxy := newProxy(ctx, "admin-proxy")
	a1 := create(actx, "alice-1", &ap.ID)
	a2 := create(actx, "alice-2", nil)
	b1 := create(bctx, "bob-1", &bp.ID)
	adminAccount := create(ctx, "admin-1", &ap.ID)

	owned, err := owners.OwnsAccounts(ctx, alice, []int64{a1.ID, a2.ID})
	require.NoError(t, err)
	require.True(t, owned)
	for _, ids := range [][]int64{{b1.ID}, {a1.ID, b1.ID}, {adminAccount.ID}} {
		owned, err = owners.OwnsAccounts(ctx, alice, ids)
		require.NoError(t, err)
		require.False(t, owned, ids)
	}
	owned, err = owners.OwnsProxies(ctx, alice, []int64{ap.ID, ap.ID})
	require.NoError(t, err)
	require.True(t, owned)
	for _, ids := range [][]int64{{bp.ID}, {adminProxy.ID}} {
		owned, err = owners.OwnsProxies(ctx, alice, ids)
		require.NoError(t, err)
		require.False(t, owned)
	}

	ids := func(list []service.Account) []int64 {
		out := []int64{}
		for _, a := range list {
			out = append(out, a.ID)
		}
		return out
	}
	list, total, err := admin.ListAccounts(actx, 1, 100, "", "", "", "", 0, "", "", "")
	require.NoError(t, err)
	require.ElementsMatch(t, []int64{a1.ID, a2.ID}, ids(list))
	require.EqualValues(t, 2, total)

	all, _, err := admin.ListAccounts(ctx, 1, 1000, "", "", "", "", 0, "", "", "")
	require.NoError(t, err)
	require.Subset(t, ids(all), []int64{a1.ID, a2.ID, b1.ID, adminAccount.ID})

	plist, ptotal, err := admin.ListProxiesWithAccountCount(actx, 1, 100, "", "", "", "", "")
	require.NoError(t, err)
	require.EqualValues(t, 1, ptotal)
	require.Equal(t, ap.ID, plist[0].ID)
	active, err := admin.GetAllProxies(actx)
	require.NoError(t, err)
	require.Len(t, active, 1)
	withCount, err := admin.GetAllProxiesWithAccountCount(actx)
	require.NoError(t, err)
	require.Len(t, withCount, 1)

	// An admin's account on alice's proxy is not shown to her.
	summaries, err := admin.GetProxyAccounts(actx, ap.ID)
	require.NoError(t, err)
	require.Len(t, summaries, 1)
	require.Equal(t, a1.ID, summaries[0].ID)
	summaries, err = admin.GetProxyAccounts(ctx, ap.ID)
	require.NoError(t, err)
	require.Len(t, summaries, 2)
}
