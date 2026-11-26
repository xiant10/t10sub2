package service

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/egress"
	"github.com/stretchr/testify/require"
)

func TestGatewayFailureDoesNotBenchAccount(t *testing.T) {
	refused := &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}
	require.True(t, classifyUpstreamTransportError(refused).Persistent)
	require.False(t, classifyUpstreamTransportError(&egress.GatewayError{Err: refused}).Persistent)
}

func TestOpenAIWSDialUsesEgressGateway(t *testing.T) {
	var host atomic.Value
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host.Store(r.Method + " " + r.Host)
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(gw.Close)
	require.NoError(t, egress.Configure(egress.Options{ProxyURL: gw.URL}))
	t.Cleanup(func() { _ = egress.Configure(egress.Options{}) })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, _, err := newDefaultOpenAIWSClientDialer().Dial(ctx, "wss://provider.invalid/v1/responses", nil, "")
	require.Error(t, err)
	require.Equal(t, "CONNECT provider.invalid:443", host.Load())

	_, _, _, err = newDefaultOpenAIWSClientDialer().Dial(ctx, "ws://provider.invalid/v1", nil, "")
	require.ErrorIs(t, err, egress.ErrPlaintextTarget)
}

func TestTunnelFailureUsesShortCooldown(t *testing.T) {
	refused := &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}
	require.Equal(t, openAITransportErrorTempUnschedDuration, classifyUpstreamTransportError(refused).Cooldown)
	tunnel := &egress.TunnelError{Proxy: "127.0.0.1:18081", Err: refused}
	class := classifyUpstreamTransportError(tunnel)
	require.True(t, class.Persistent)
	require.Equal(t, egressTunnelTempUnschedDuration, class.Cooldown)
	// The shared default gateway still never benches an account.
	require.False(t, classifyUpstreamTransportError(&egress.GatewayError{Err: tunnel}).Persistent)
}

func TestOpenAIWSSilentTunnel(t *testing.T) {
	old := egress.ConnectTimeout
	egress.ConnectTimeout = 200 * time.Millisecond
	t.Cleanup(func() { egress.ConnectTimeout = old })
	require.NoError(t, egress.Configure(egress.Options{RequireProxy: true}))
	t.Cleanup(func() { _ = egress.Configure(egress.Options{}) })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dialer := newDefaultOpenAIWSClientDialer()
	_, _, _, err = dialer.Dial(ctx, "wss://provider.invalid/v1/responses", nil, "http://"+ln.Addr().String())
	require.True(t, egress.IsTunnelError(err), "%v", err)
	_, _, _, err = dialer.Dial(ctx, "wss://provider.invalid/v1/responses", nil, "")
	require.ErrorIs(t, err, egress.ErrProxyRequired)
}

func TestBatchImageUsesAccountProxy(t *testing.T) {
	var host atomic.Value
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host.Store(r.Method + " " + r.Host)
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(proxy.Close)
	u, err := url.Parse(proxy.URL)
	require.NoError(t, err)
	port, err := strconv.Atoi(u.Port())
	require.NoError(t, err)
	id := int64(7)
	account := &Account{
		Platform: PlatformGemini, Type: AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "k"},
		ProxyID:     &id,
		Proxy:       &Proxy{ID: id, Protocol: "http", Host: u.Hostname(), Port: port},
	}
	jobName := "batches/x"
	p := NewGeminiAPIBatchImageProvider(NewGeminiBatchHTTPClient("https://provider.invalid", nil))
	_, err = p.Get(context.Background(), &BatchImageJob{ProviderJobName: &jobName}, account)
	require.Error(t, err)
	require.Equal(t, "CONNECT provider.invalid:443", host.Load())
}

func TestCustomRelayURLHidesOwnTunnel(t *testing.T) {
	require.NoError(t, egress.Configure(egress.Options{RequireProxy: true}))
	t.Cleanup(func() { _ = egress.Configure(egress.Options{}) })
	id := int64(1)
	build := func(host string) string {
		return (&GatewayService{}).buildCustomRelayURL("https://relay.example.com", "/v1/messages", &Account{
			ProxyID: &id, Proxy: &Proxy{Protocol: "http", Host: host, Port: 18081, Username: "u", Password: "secret"},
		})
	}
	require.Equal(t, "https://relay.example.com/v1/messages?beta=true", build("127.0.0.1"))
	require.Contains(t, build("proxy.example.com"), "&proxy=")
}

// TestOpenAIWSSameThroughProxy compares the TLS offer and the upgrade request a
// provider receives directly and through a CONNECT proxy.
func TestOpenAIWSSameThroughProxy(t *testing.T) {
	type seen struct {
		hello tls.ClientHelloInfo
		req   string
	}
	calls := make(chan seen, 4)
	var hello atomic.Value
	provider := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("Sec-Websocket-Key", "random")
		dump, _ := httputil.DumpRequest(r, false)
		h, _ := hello.Load().(tls.ClientHelloInfo)
		calls <- seen{h, string(dump)}
		w.WriteHeader(http.StatusForbidden)
	}))
	provider.TLS = &tls.Config{GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
		cp := *h
		cp.Conn = nil
		hello.Store(tls.ClientHelloInfo{
			CipherSuites: cp.CipherSuites, ServerName: cp.ServerName, SupportedCurves: cp.SupportedCurves,
			SupportedPoints: cp.SupportedPoints, SignatureSchemes: cp.SignatureSchemes,
			SupportedProtos: cp.SupportedProtos, SupportedVersions: cp.SupportedVersions, Extensions: cp.Extensions,
		})
		return nil, nil
	}}
	provider.EnableHTTP2 = true
	provider.StartTLS()
	t.Cleanup(provider.Close)
	var tunnels atomic.Int64
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tunnels.Add(1)
		up, err := net.Dial("tcp", r.Host)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\n\r\n")
		go func() { _, _ = io.Copy(up, conn); _ = up.Close() }()
		_, _ = io.Copy(conn, up)
		_ = conn.Close()
	}))
	t.Cleanup(proxy.Close)

	roots := provider.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	// Direct calls use http.DefaultClient; give a copy of its transport the test CA.
	oldTransport := http.DefaultClient.Transport
	direct := http.DefaultTransport.(*http.Transport).Clone()
	direct.TLSClientConfig = &tls.Config{RootCAs: roots}
	http.DefaultClient.Transport = direct
	t.Cleanup(func() { http.DefaultClient.Transport = oldTransport })
	dialer, ok := newDefaultOpenAIWSClientDialer().(*coderOpenAIWSClientDialer)
	require.True(t, ok)
	proxied, err := dialer.proxyHTTPClient(proxy.URL)
	require.NoError(t, err)
	proxied.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: roots}

	dial := func(proxyURL string) seen {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, status, _, err := dialer.Dial(ctx, "wss"+strings.TrimPrefix(provider.URL, "https")+"/v1/responses", http.Header{"Authorization": {"Bearer x"}, "User-Agent": {"client/1.0"}}, proxyURL)
		require.Error(t, err)
		require.Equal(t, http.StatusForbidden, status, "%v", err)
		return <-calls
	}
	want := dial("")
	require.Zero(t, tunnels.Load())
	got := dial(proxy.URL)
	require.EqualValues(t, 1, tunnels.Load())
	require.NotEmpty(t, want.hello.CipherSuites)
	require.Equal(t, want, got)
}
