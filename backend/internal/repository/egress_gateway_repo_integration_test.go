//go:build integration

package repository

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/egress"
	"github.com/Wei-Shaw/sub2api/internal/pkg/egresstunnel"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// Committed rows: the repository owns its transactions.
func egressUser(t *testing.T) int64 {
	t.Helper()
	u := mustCreateUser(t, testEntClient(t), &service.User{})
	t.Cleanup(func() {
		ctx := context.Background()
		// Other suites count rows, so nothing may be left behind.
		_, err := integrationDB.ExecContext(ctx, `
			WITH gone AS (DELETE FROM egress_gateways WHERE owner_user_id = $1 RETURNING proxy_id)
			DELETE FROM proxies WHERE id IN (SELECT proxy_id FROM gone)`, u.ID)
		require.NoError(t, err)
		_, err = integrationDB.ExecContext(ctx, `DELETE FROM users WHERE id = $1`, u.ID)
		require.NoError(t, err)
	})
	return u.ID
}

func egressKey(t *testing.T) (string, ed25519.PrivateKey) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	return egresstunnel.EncodeKey(pub), key
}

func egressInput(token, key string) service.EgressEnrollInput {
	return service.EgressEnrollInput{
		TokenHash: token, DeviceID: "gw-" + key[:8], PublicKey: key, Password: "0123456789abcdef01234567", Capacity: 10,
		PortBase: 30000, PortCount: 1000, MaxPerUser: 3, Reserve: func(*service.EgressGateway) error { return nil },
	}
}

func mustEnroll(t *testing.T, repo service.EgressGatewayRepository, owner int64) *service.EgressGateway {
	t.Helper()
	key, _ := egressKey(t)
	require.NoError(t, repo.CreateEnrollment(context.Background(), "hash-"+key, owner, "gw", time.Now().Add(time.Minute), 3))
	in := egressInput("hash-"+key, key)
	in.DeviceID = fmt.Sprintf("gw-%x", time.Now().UnixNano())
	g, err := repo.Enroll(context.Background(), in)
	require.NoError(t, err)
	return g
}

func TestEgressEnrollment(t *testing.T) {
	ctx := context.Background()
	repo := NewEgressGatewayRepository(integrationDB)
	owner, other := egressUser(t), egressUser(t)
	key, _ := egressKey(t)

	_, err := repo.Enroll(ctx, egressInput("unknown", key))
	require.ErrorIs(t, err, service.ErrEgressTokenInvalid)

	require.NoError(t, repo.CreateEnrollment(ctx, "expired-"+key, owner, "x", time.Now().Add(-time.Second), 3))
	_, err = repo.Enroll(ctx, egressInput("expired-"+key, key))
	require.ErrorIs(t, err, service.ErrEgressTokenInvalid)

	// A failed enrolment leaves the token usable and creates nothing.
	require.NoError(t, repo.CreateEnrollment(ctx, "tok-"+key, owner, "Büro", time.Now().Add(time.Minute), 3))
	in := egressInput("tok-"+key, key)
	in.Reserve = func(*service.EgressGateway) error { return errors.New("port taken") }
	_, err = repo.Enroll(ctx, in)
	require.ErrorIs(t, err, service.ErrEgressNoPort)
	rows, err := repo.ListByOwner(ctx, owner)
	require.NoError(t, err)
	require.Empty(t, rows)

	// Taken ports are skipped.
	var first int
	in.Reserve = func(g *service.EgressGateway) error {
		if first == 0 {
			first = g.Port
			return errors.New("port taken")
		}
		return nil
	}
	g, err := repo.Enroll(ctx, in)
	require.NoError(t, err)
	require.Equal(t, first+1, g.Port)

	_, err = repo.Enroll(ctx, in) // single use
	require.ErrorIs(t, err, service.ErrEgressTokenInvalid)
	require.NoError(t, repo.CreateEnrollment(ctx, "again-"+key, other, "x", time.Now().Add(time.Minute), 3))
	_, err = repo.Enroll(ctx, egressInput("again-"+key, key)) // one key, one gateway
	require.ErrorIs(t, err, service.ErrEgressKeyInvalid)

	got, err := repo.GetByOwner(ctx, owner, g.ID)
	require.NoError(t, err)
	require.Equal(t, "Büro", got.Name)
	require.Equal(t, in.Password, got.ProxyPassword)
	_, err = repo.GetByOwner(ctx, other, g.ID)
	require.ErrorIs(t, err, service.ErrEgressGatewayNotFound)
	require.ErrorIs(t, repo.UpdateSettings(ctx, other, g.ID, "stolen", nil), service.ErrEgressGatewayNotFound)
	_, err = repo.Revoke(ctx, other, g.ID)
	require.ErrorIs(t, err, service.ErrEgressGatewayNotFound)

	proxy, err := NewProxyRepository(integrationEntClient, integrationDB).GetByID(ctx, g.ProxyID)
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("http://sub2api:%s@127.0.0.1:%d", in.Password, g.Port), proxy.URL())
	require.Nil(t, proxy.ExpiresAt)
	require.Equal(t, service.FallbackModeNone, proxy.FallbackMode)
}

func TestEgressTokenIsUsedOnceUnderConcurrency(t *testing.T) {
	ctx := context.Background()
	repo := NewEgressGatewayRepository(integrationDB)
	owner := egressUser(t)
	seed, _ := egressKey(t)
	require.NoError(t, repo.CreateEnrollment(ctx, "race-"+seed, owner, "x", time.Now().Add(time.Minute), 3))
	var ok atomic.Int64
	var wg sync.WaitGroup
	for range 8 {
		key, _ := egressKey(t)
		wg.Go(func() {
			in := egressInput("race-"+seed, key)
			if _, err := repo.Enroll(ctx, in); err == nil {
				ok.Add(1)
			}
		})
	}
	wg.Wait()
	require.EqualValues(t, 1, ok.Load())
}

func TestEgressLimitsPerUser(t *testing.T) {
	ctx := context.Background()
	repo := NewEgressGatewayRepository(integrationDB)
	owner := egressUser(t)
	key, _ := egressKey(t)
	require.NoError(t, repo.CreateEnrollment(ctx, "early-"+key, owner, "x", time.Now().Add(time.Minute), 3))
	for range 3 {
		mustEnroll(t, repo, owner)
	}
	require.ErrorIs(t, repo.CreateEnrollment(ctx, "late-"+key, owner, "x", time.Now().Add(time.Minute), 3), service.ErrEgressTooMany)
	_, err := repo.Enroll(ctx, egressInput("early-"+key, key)) // a token from before the limit was reached
	require.ErrorIs(t, err, service.ErrEgressTooMany)
}

func TestEgressInactiveOwner(t *testing.T) {
	ctx := context.Background()
	repo := NewEgressGatewayRepository(integrationDB)
	owner := egressUser(t)
	g := mustEnroll(t, repo, owner)
	has := func() bool {
		rows, err := repo.ListServable(ctx)
		require.NoError(t, err)
		for _, r := range rows {
			if r.ID == g.ID {
				return true
			}
		}
		return false
	}
	require.True(t, has())
	key, _ := egressKey(t)
	require.NoError(t, repo.CreateEnrollment(ctx, "dis-"+key, owner, "x", time.Now().Add(time.Minute), 3))
	_, err := integrationDB.ExecContext(ctx, `UPDATE users SET status = 'disabled' WHERE id = $1`, owner)
	require.NoError(t, err)
	require.False(t, has())
	_, err = repo.Enroll(ctx, egressInput("dis-"+key, key))
	require.ErrorIs(t, err, service.ErrEgressTokenInvalid)
	require.Error(t, repo.CreateEnrollment(ctx, "dis2-"+key, owner, "x", time.Now().Add(time.Minute), 3))
}

func egressAccount(t *testing.T, proxyID *int64, concurrency int) (*service.Account, error) {
	t.Helper()
	a := &service.Account{Name: "egress", Platform: service.PlatformAnthropic, Type: service.AccountTypeOAuth, Status: service.StatusActive,
		Credentials: map[string]any{}, Extra: map[string]any{}, Concurrency: concurrency, Schedulable: true, ProxyID: proxyID}
	err := newAccountRepositoryWithSQL(integrationEntClient, integrationDB, nil).Create(context.Background(), a)
	if err == nil {
		t.Cleanup(func() {
			_, err := integrationDB.ExecContext(context.Background(), `DELETE FROM accounts WHERE id = $1`, a.ID)
			require.NoError(t, err)
		})
	}
	return a, err
}

func TestEgressCapacity(t *testing.T) {
	ctx := context.Background()
	repo := NewEgressGatewayRepository(integrationDB)
	owner := egressUser(t)
	g := mustEnroll(t, repo, owner) // capacity 10
	accounts := newAccountRepositoryWithSQL(integrationEntClient, integrationDB, nil)

	a, err := egressAccount(t, &g.ProxyID, 6)
	require.NoError(t, err)
	_, err = egressAccount(t, &g.ProxyID, 5)
	require.ErrorIs(t, err, service.ErrEgressCapacityExceeded)
	require.Equal(t, "4", infraerrors.FromError(err).Metadata["remaining"])
	b, err := egressAccount(t, &g.ProxyID, 4)
	require.NoError(t, err)

	a.Concurrency = 7
	require.ErrorIs(t, accounts.Update(ctx, a), service.ErrEgressCapacityExceeded)
	a.Concurrency = 6
	require.NoError(t, accounts.Update(ctx, a)) // unrelated edits work at full capacity

	// One statement that raises several accounts is counted as a whole.
	five := 6
	_, err = accounts.BulkUpdate(ctx, []int64{a.ID, b.ID}, service.AccountBulkUpdate{Concurrency: &five})
	require.ErrorIs(t, err, service.ErrEgressCapacityExceeded)

	// Moving an account in is counted too.
	c, err := egressAccount(t, nil, 1)
	require.NoError(t, err)
	c.ProxyID = &g.ProxyID
	require.ErrorIs(t, accounts.Update(ctx, c), service.ErrEgressCapacityExceeded)

	// A lower limit blocks growth, not other edits.
	limit := 3
	require.NoError(t, repo.UpdateSettings(ctx, owner, g.ID, "gw", &limit))
	a.Notes = nil
	require.NoError(t, accounts.Update(ctx, a))
	a.Concurrency = 5
	require.NoError(t, accounts.Update(ctx, a)) // less is always allowed
	a.Concurrency = 6
	require.ErrorIs(t, accounts.Update(ctx, a), service.ErrEgressCapacityExceeded)

	got, err := repo.GetByOwner(ctx, owner, g.ID)
	require.NoError(t, err)
	require.Equal(t, 2, got.Accounts)
	require.Equal(t, 9, got.UsedConcurrency)
	require.Equal(t, 3, got.EffectiveCapacity())
	require.NoError(t, repo.SaveMeasurement(ctx, g.ID, 100, 200))
	require.NoError(t, repo.UpdateSettings(ctx, owner, g.ID, "gw", nil))
	require.NoError(t, accounts.Update(ctx, a))
}

func TestEgressCapacityUnderConcurrency(t *testing.T) {
	repo := NewEgressGatewayRepository(integrationDB)
	g := mustEnroll(t, repo, egressUser(t)) // capacity 10
	var ok atomic.Int64
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			res, err := integrationDB.Exec(`INSERT INTO accounts (name, platform, type, status, concurrency, proxy_id) VALUES ('race', 'anthropic', 'oauth', 'active', 3, $1)`, g.ProxyID)
			if err == nil {
				n, _ := res.RowsAffected()
				ok.Add(n)
			}
		})
	}
	wg.Wait()
	require.EqualValues(t, 3, ok.Load())
	_, err := integrationDB.Exec(`DELETE FROM accounts WHERE proxy_id = $1`, g.ProxyID)
	require.NoError(t, err)
}

func TestEgressProxyIsProtected(t *testing.T) {
	ctx := context.Background()
	repo := NewEgressGatewayRepository(integrationDB)
	proxies := NewProxyRepository(integrationEntClient, integrationDB)
	g := mustEnroll(t, repo, egressUser(t))
	p, err := proxies.GetByID(ctx, g.ProxyID)
	require.NoError(t, err)

	p.Name = "renamed"
	require.NoError(t, proxies.Update(ctx, p))
	for name, change := range map[string]func(*service.Proxy){
		"host":     func(p *service.Proxy) { p.Host = "evil.example.com" },
		"port":     func(p *service.Proxy) { p.Port++ },
		"password": func(p *service.Proxy) { p.Password = "x" },
		"status":   func(p *service.Proxy) { p.Status = "inactive" },
		"expiry":   func(p *service.Proxy) { e := time.Now(); p.ExpiresAt = &e },
		"fallback": func(p *service.Proxy) { p.FallbackMode = service.FallbackModeDirect },
	} {
		changed := *p
		change(&changed)
		require.ErrorIs(t, proxies.Update(ctx, &changed), service.ErrEgressProxyManaged, name)
	}
	require.ErrorIs(t, proxies.Delete(ctx, g.ProxyID), service.ErrEgressProxyManaged)

	// Other proxies are not affected.
	plain := &service.Proxy{Name: "plain", Protocol: "http", Host: "h", Port: 1, Status: service.StatusActive, FallbackMode: service.FallbackModeNone}
	require.NoError(t, proxies.Create(ctx, plain))
	plain.Host = "h2"
	require.NoError(t, proxies.Update(ctx, plain))
	require.NoError(t, proxies.Delete(ctx, plain.ID))
}

func TestEgressRevoke(t *testing.T) {
	ctx := context.Background()
	repo := NewEgressGatewayRepository(integrationDB)
	proxies := NewProxyRepository(integrationEntClient, integrationDB)
	owner := egressUser(t)

	unused := mustEnroll(t, repo, owner)
	device, err := repo.Revoke(ctx, owner, unused.ID)
	require.NoError(t, err)
	require.Equal(t, unused.DeviceID, device)
	_, err = proxies.GetByID(ctx, unused.ProxyID)
	require.ErrorIs(t, err, service.ErrProxyNotFound)
	_, err = repo.Revoke(ctx, owner, unused.ID)
	require.ErrorIs(t, err, service.ErrEgressGatewayNotFound)

	used := mustEnroll(t, repo, owner)
	a, err := egressAccount(t, &used.ProxyID, 1)
	require.NoError(t, err)
	_, err = repo.Revoke(ctx, owner, used.ID)
	require.NoError(t, err)
	p, err := proxies.GetByID(ctx, used.ProxyID) // the account keeps its dead route
	require.NoError(t, err)
	require.Equal(t, "inactive", p.Status)
	p.Status = service.StatusActive
	require.ErrorIs(t, proxies.Update(ctx, p), service.ErrEgressProxyManaged)
	got, err := newAccountRepositoryWithSQL(integrationEntClient, integrationDB, nil).GetByID(ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, used.ProxyID, *got.ProxyID)

	next := mustEnroll(t, repo, owner)
	require.Greater(t, next.Port, used.Port) // never reused
}

type fakeProber struct{ ip string }

func (f fakeProber) ProbeProxy(context.Context, string) (*service.ProxyExitInfo, int64, error) {
	return &service.ProxyExitInfo{IP: f.ip}, 1, nil
}

// The whole path: token, enrolment, connection, measurement, restart, revocation.
func TestEgressServiceEndToEnd(t *testing.T) {
	ctx := context.Background()
	repo := NewEgressGatewayRepository(integrationDB)
	owner, other := egressUser(t), egressUser(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	taken := ln.Addr().(*net.TCPAddr).Port // the first port is busy
	t.Cleanup(func() { _ = ln.Close() })
	cfg := &config.Config{}
	cfg.Gateway.Egress.Hub = config.GatewayEgressHubConfig{Enabled: true, MaxPerUser: 3, PortBase: taken, Image: "img"}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	settings := egresstunnel.Settings{MeasureTime: 600 * time.Millisecond, Grace: 100 * time.Millisecond}

	svc := service.NewEgressGatewayService(repo, fakeProber{"203.0.113.9"}, cfg)
	_, _, err = svc.CreateEnrollment(ctx, owner, "x")
	require.ErrorIs(t, err, service.ErrEgressDisabled) // not started
	hub := egresstunnel.NewHub(settings, quiet)
	require.NoError(t, svc.Start(ctx, hub))
	var current atomic.Pointer[egresstunnel.Hub]
	current.Store(hub)
	var enrolSvc atomic.Pointer[service.EgressGatewayService]
	enrolSvc.Store(svc)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		current.Load().Wrap(http.NotFoundHandler()).ServeHTTP(w, r)
	}))
	t.Cleanup(func() { current.Load().Close(); srv.CloseClientConnections(); srv.Close() })

	for _, bad := range []string{"", "  ", "a\nb"} {
		_, _, err = svc.CreateEnrollment(ctx, owner, bad)
		require.ErrorIs(t, err, service.ErrEgressNameInvalid)
	}
	token, _, err := svc.CreateEnrollment(ctx, owner, " My Mac ")
	require.NoError(t, err)
	pub, key := egressKey(t)
	_, err = svc.Enroll(ctx, token, "junk", "1")
	require.ErrorIs(t, err, service.ErrEgressKeyInvalid)
	_, err = svc.Enroll(ctx, "egt_wrong", pub, "1")
	require.ErrorIs(t, err, service.ErrEgressTokenInvalid)
	device, err := svc.Enroll(ctx, token, pub, "1.0")
	require.NoError(t, err)

	agentCtx, stopAgent := context.WithCancel(ctx)
	t.Cleanup(stopAgent)
	agent := &egresstunnel.Agent{HubURL: srv.URL, Device: device, Key: key, Version: "1.1", Log: quiet, Serve: func(net.Conn) {}, Welcome: func(string, string) {}}
	go func() { _ = agent.Run(agentCtx) }()
	var g service.EgressGateway
	require.Eventually(t, func() bool {
		rows, err := svc.List(ctx, owner)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		g = rows[0]
		return g.Connected && g.MeasuredMbps != nil && g.ExitIP != "" && g.Version == "1.1"
	}, 15*time.Second, 50*time.Millisecond)
	require.Equal(t, "My Mac", g.Name)
	require.Equal(t, "203.0.113.9", g.ExitIP)
	require.Greater(t, g.Port, taken)
	require.Greater(t, g.Capacity, 10)
	require.NotNil(t, g.LastSeenAt)

	rows, err := svc.List(ctx, other)
	require.NoError(t, err)
	require.Empty(t, rows)
	_, err = svc.Measure(ctx, other, g.ID)
	require.ErrorIs(t, err, service.ErrEgressGatewayNotFound)
	_, err = svc.Measure(ctx, owner, g.ID)
	require.ErrorIs(t, err, service.ErrEgressMeasureTooSoon)
	zero, limit := 0, 5
	_, err = svc.Update(ctx, owner, g.ID, "x", &zero)
	require.ErrorIs(t, err, service.ErrEgressLimitInvalid)
	upd, err := svc.Update(ctx, owner, g.ID, "Home", &limit)
	require.NoError(t, err)
	require.Equal(t, 5, upd.EffectiveCapacity())

	// A restart of sub2api restores the gateway without its owner doing anything.
	svc.Stop()
	hub.Close()
	hub2 := egresstunnel.NewHub(settings, quiet)
	svc2 := service.NewEgressGatewayService(repo, fakeProber{"203.0.113.9"}, cfg)
	require.NoError(t, svc2.Start(ctx, hub2))
	t.Cleanup(svc2.Stop)
	current.Store(hub2)
	require.Eventually(t, func() bool {
		rows, err := svc2.List(ctx, owner)
		return err == nil && len(rows) == 1 && rows[0].Connected
	}, 15*time.Second, 50*time.Millisecond)

	require.ErrorIs(t, svc2.Revoke(ctx, other, g.ID), service.ErrEgressGatewayNotFound)
	require.NoError(t, svc2.Revoke(ctx, owner, g.ID))
	require.False(t, hub2.Has(device))
	rows, err = svc2.List(ctx, owner)
	require.NoError(t, err)
	require.Empty(t, rows)
}

// An account whose proxy was deleted must not fall back to a direct call.
func TestAccountWithMissingProxyIsBlocked(t *testing.T) {
	ctx := context.Background()
	proxies := NewProxyRepository(integrationEntClient, integrationDB)
	p := &service.Proxy{Name: "gone", Protocol: "http", Host: "h", Port: 1, Status: service.StatusActive, FallbackMode: service.FallbackModeNone}
	require.NoError(t, proxies.Create(ctx, p))
	a, err := egressAccount(t, &p.ID, 1)
	require.NoError(t, err)
	require.NoError(t, proxies.Delete(ctx, p.ID))
	got, err := newAccountRepositoryWithSQL(integrationEntClient, integrationDB, nil).GetByID(ctx, a.ID)
	require.NoError(t, err)
	require.NotNil(t, got.Proxy)
	require.Equal(t, egress.BlockedProxyURL, got.Proxy.URL())
}
