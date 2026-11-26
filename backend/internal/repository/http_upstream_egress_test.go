package repository

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/egress"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// connectRecorder is a proxy that tunnels every CONNECT to target and records
// the requested authority.
func connectRecorder(t *testing.T, target string) (string, *atomic.Value, *atomic.Int64) {
	t.Helper()
	var host atomic.Value
	var count atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		host.Store(r.Host)
		count.Add(1)
		up, err := net.Dial("tcp", target)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			_ = up.Close()
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\n\r\n")
		go func() { _, _ = io.Copy(up, conn); _ = up.Close() }()
		_, _ = io.Copy(conn, up)
		_ = conn.Close()
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &host, &count
}

func useGateway(t *testing.T, gatewayURL string, bypass ...string) {
	t.Helper()
	require.NoError(t, egress.Configure(egress.Options{ProxyURL: gatewayURL, BypassHosts: bypass}))
	t.Cleanup(func() { _ = egress.Configure(egress.Options{}) })
}

func TestHTTPUpstreamUsesEgressGateway(t *testing.T) {
	provider := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(provider.Close)
	target := provider.Listener.Addr().String()
	gw, gwHost, gwCount := connectRecorder(t, target)
	own, ownHost, _ := connectRecorder(t, target)
	useGateway(t, gw)
	svc := NewHTTPUpstream(&config.Config{})
	newReq := func(u string) *http.Request {
		req, err := http.NewRequest(http.MethodGet, u, nil)
		require.NoError(t, err)
		return req
	}

	// The provider certificate is not publicly trusted, so a certificate error
	// proves the TLS handshake ran end to end through the tunnel.
	_, err := svc.Do(newReq("https://provider.invalid/v1"), "", 1, 1)
	require.ErrorContains(t, err, "certificate")
	require.Equal(t, "provider.invalid:443", gwHost.Load())

	_, err = svc.DoWithTLS(newReq("https://fp.invalid/v1"), "", 2, 1, &tlsfingerprint.Profile{Name: "test"})
	require.Error(t, err)
	require.Equal(t, "fp.invalid:443", gwHost.Load())

	// The account's own proxy wins.
	before := gwCount.Load()
	_, err = svc.Do(newReq("https://own.invalid/v1"), own, 3, 1)
	require.Error(t, err)
	require.Equal(t, "own.invalid:443", ownHost.Load())
	require.False(t, egress.IsGatewayError(err))
	require.Equal(t, before, gwCount.Load())

	// Plain HTTP is refused instead of being sent to the gateway in the clear.
	_, err = svc.Do(newReq("http://plain.invalid/v1"), "", 4, 1)
	require.ErrorIs(t, err, egress.ErrPlaintextTarget)
	require.Equal(t, before, gwCount.Load())
}

func TestHTTPUpstreamNeverFallsBackToDirect(t *testing.T) {
	var hits atomic.Int64
	provider := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(provider.Close)
	dead, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := dead.Addr().String()
	require.NoError(t, dead.Close())
	useGateway(t, "http://"+addr)
	svc := NewHTTPUpstream(&config.Config{})

	req, _ := http.NewRequest(http.MethodGet, "https://provider.invalid/", nil)
	_, err = svc.Do(req, "", 1, 1)
	require.Error(t, err)
	require.Contains(t, err.Error(), addr)
	require.True(t, egress.IsGatewayError(err))

	// Loopback upstreams keep working with the gateway down.
	req, _ = http.NewRequest(http.MethodGet, provider.URL, nil)
	resp, err := svc.Do(req, "", 1, 1)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.EqualValues(t, 1, hits.Load())
}

func TestOAuthClientsUseEgressGateway(t *testing.T) {
	gw, _, _ := connectRecorder(t, "127.0.0.1:1")
	useGateway(t, gw)
	for name, build := range map[string]func() (proxied bool, err error){
		"shared": func() (bool, error) {
			c, err := getSharedReqClient(reqClientOptions{})
			return err == nil && c.GetTransport().Proxy != nil, err
		},
		"claude": func() (bool, error) {
			c, err := createReqClient("")
			return err == nil && c.GetTransport().Proxy != nil, err
		},
		"grok": func() (bool, error) {
			c, err := createGrokHTTPClient("", false)
			return err == nil && c.Transport.(*http.Transport).Proxy != nil, err
		},
	} {
		proxied, err := build()
		require.NoError(t, err, name)
		require.True(t, proxied, name)
	}
}

// silentProxy accepts connections and never answers, like a reverse tunnel whose
// far end is gone.
func silentProxy(t *testing.T) (string, *atomic.Int64) {
	t.Helper()
	var accepted atomic.Int64
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			t.Cleanup(func() { _ = c.Close() })
		}
	}()
	return "http://u:p@" + ln.Addr().String(), &accepted
}

func TestHTTPUpstreamSilentTunnel(t *testing.T) {
	old := egress.ConnectTimeout
	egress.ConnectTimeout = 200 * time.Millisecond
	t.Cleanup(func() { egress.ConnectTimeout = old })
	require.NoError(t, egress.Configure(egress.Options{RequireProxy: true}))
	t.Cleanup(func() { _ = egress.Configure(egress.Options{}) })

	for name, profile := range map[string]*tlsfingerprint.Profile{"normal": nil, "fingerprint": {Name: "test"}} {
		t.Run(name, func(t *testing.T) {
			svc := NewHTTPUpstream(&config.Config{})
			dead, accepted := silentProxy(t)
			call := func(proxy string, accountID int64) error {
				req, err := http.NewRequest(http.MethodGet, "https://provider.invalid/", nil)
				require.NoError(t, err)
				_, err = svc.DoWithTLS(req, proxy, accountID, 1, profile)
				return err
			}
			start := time.Now()
			err := call(dead, 1)
			require.True(t, egress.IsTunnelError(err), "%v", err)
			require.False(t, egress.IsGatewayError(err), "an account's own tunnel is its own failure")
			require.NotContains(t, err.Error(), "u:p")
			// A second account pinned to the same tunnel fails without dialing.
			require.True(t, egress.IsTunnelError(call(dead, 2)))
			require.Less(t, time.Since(start), 3*time.Second)
			require.EqualValues(t, 1, accepted.Load())

			// An account pinned to another tunnel is unaffected.
			provider := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
			t.Cleanup(provider.Close)
			live, _, count := connectRecorder(t, provider.Listener.Addr().String())
			require.False(t, egress.IsTunnelError(call(live, 3)))
			require.EqualValues(t, 1, count.Load())

			// No proxy at all is refused, not sent direct.
			require.ErrorIs(t, call("", 4), egress.ErrProxyRequired)
		})
	}
}

func TestFingerprintProxyDialHonoursContext(t *testing.T) {
	dead, _ := silentProxy(t)
	u, err := url.Parse(dead)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = tlsfingerprint.NewHTTPProxyDialer(&tlsfingerprint.Profile{Name: "test"}, u).DialTLSContext(ctx, "tcp", "provider.invalid:443")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), 3*time.Second)
}

// A tunnel only copies bytes, so HTTP/2 errors must not change the protocol.
func TestTunnelKeepsHTTP2(t *testing.T) {
	require.NoError(t, egress.Configure(egress.Options{RequireProxy: true}))
	t.Cleanup(func() { _ = egress.Configure(egress.Options{}) })
	cfg := &config.Config{}
	cfg.Gateway.OpenAIHTTP2 = config.GatewayOpenAIHTTP2Config{Enabled: true, AllowProxyFallbackToHTTP1: true, FallbackErrorThreshold: 1, FallbackWindowSeconds: 60, FallbackTTLSeconds: 60}
	for proxy, want := range map[string]string{
		"http://u:p@127.0.0.1:18081":    upstreamProtocolModeOpenAIH2,
		"http://proxy.example.com:8080": upstreamProtocolModeOpenAIH1Fallback,
	} {
		svc := &httpUpstreamService{cfg: cfg}
		key, parsed, err := normalizeProxyURL(proxy)
		require.NoError(t, err)
		svc.recordOpenAIHTTP2Failure(service.HTTPUpstreamProfileOpenAI, upstreamProtocolModeOpenAIH2, key, errors.New("http2: stream error"))
		require.Equal(t, want, svc.resolveProtocolMode(service.HTTPUpstreamProfileOpenAI, key, parsed), proxy)
	}
}
