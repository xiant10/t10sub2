package egress

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func shortConnectTimeout(t *testing.T) {
	t.Helper()
	old := ConnectTimeout
	ConnectTimeout = 150 * time.Millisecond
	t.Cleanup(func() { ConnectTimeout = old })
}

// listen accepts connections and hands them to serve.
func listen(t *testing.T, serve func(net.Conn)) (*url.URL, *atomic.Int64) {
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
			go serve(c)
		}
	}()
	return &url.URL{Scheme: "http", Host: ln.Addr().String()}, &accepted
}

func clientVia(u *url.URL) *http.Client {
	return &http.Client{Transport: &http.Transport{
		Proxy:       http.ProxyURL(u),
		DialContext: DialContext(u, (&net.Dialer{}).DialContext),
	}}
}

func get(t *testing.T, c *http.Client, ctx context.Context, target string) error {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	require.NoError(t, err)
	resp, err := c.Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
	return err
}

func TestSilentTunnelFailsFast(t *testing.T) {
	reset(t)
	shortConnectTimeout(t)
	require.NoError(t, Configure(Options{RequireProxy: true}))
	u, accepted := listen(t, func(net.Conn) {}) // connected but silent

	start := time.Now()
	err := get(t, clientVia(u), context.Background(), "https://provider.invalid/")
	require.True(t, IsTunnelError(err), "%v", err)
	require.Less(t, time.Since(start), 3*time.Second)

	// The next calls are refused without touching the tunnel.
	for range 5 {
		require.ErrorIs(t, get(t, clientVia(u), context.Background(), "https://provider.invalid/"), errCoolingDown)
	}
	require.EqualValues(t, 1, accepted.Load())
}

func TestOrdinaryProxyTimesOutWithoutBreaker(t *testing.T) {
	reset(t) // egress routing off
	shortConnectTimeout(t)
	u, accepted := listen(t, func(net.Conn) {})
	for range 2 {
		err := get(t, clientVia(u), context.Background(), "https://provider.invalid/")
		require.Error(t, err)
		require.False(t, IsTunnelError(err))
	}
	require.EqualValues(t, 2, accepted.Load())
}

func TestTunnelEOFAndRefused(t *testing.T) {
	reset(t)
	require.NoError(t, Configure(Options{RequireProxy: true}))
	u, _ := listen(t, func(c net.Conn) {
		_, _ = http.ReadRequest(bufio.NewReader(c))
		_ = c.Close()
	})
	require.True(t, IsTunnelError(get(t, clientVia(u), context.Background(), "https://provider.invalid/")))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	dead := &url.URL{Scheme: "http", Host: ln.Addr().String()}
	require.NoError(t, ln.Close())
	err = get(t, clientVia(dead), context.Background(), "https://provider.invalid/")
	require.True(t, IsTunnelError(err))
	require.ErrorIs(t, err, syscall.ECONNREFUSED)
}

// The CONNECT deadline must not outlive CONNECT, and must not touch plain requests.
func TestDeadlineOnlyCoversConnect(t *testing.T) {
	reset(t)
	shortConnectTimeout(t)
	require.NoError(t, Configure(Options{RequireProxy: true}))
	u, _ := listen(t, func(c net.Conn) {
		br := bufio.NewReader(c)
		r, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		if r.Method == http.MethodConnect {
			_, _ = c.Write([]byte("HTTP/1.1 200 OK\r\n\r\n"))
		}
		time.Sleep(3 * ConnectTimeout)
		_, _ = c.Write([]byte("HTTP/1.1 204 No Content\r\n\r\n"))
	})
	require.NoError(t, get(t, clientVia(u), context.Background(), "http://slow.example/"))

	conn, err := DialContext(u, (&net.Dialer{}).DialContext)(context.Background(), "tcp", u.Host)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_, err = conn.Write([]byte("CONNECT a:443 HTTP/1.1\r\nHost: a:443\r\n\r\n"))
	require.NoError(t, err)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	require.NoError(t, err)
	require.Equal(t, 200, resp.StatusCode)
	line, err := br.ReadString('\n') // arrives after ConnectTimeout
	require.NoError(t, err)
	require.Contains(t, line, "204")
}

func TestCallerCancelDoesNotTripBreaker(t *testing.T) {
	reset(t)
	require.NoError(t, Configure(Options{RequireProxy: true}))
	u, _ := listen(t, func(net.Conn) {})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, get(t, clientVia(u), ctx, "https://provider.invalid/"), context.DeadlineExceeded)
	require.True(t, breakerFor(u.Host).allow(time.Now()))
}

func TestBreakerProbesOneAtATime(t *testing.T) {
	b := &breaker{}
	now := time.Now()
	require.True(t, b.allow(now))
	require.True(t, IsTunnelError(b.result(context.Background(), "h:1", errors.New("boom"))))
	require.False(t, b.allow(now.Add(tunnelCooldown/2)))
	later := now.Add(2 * tunnelCooldown)
	require.True(t, b.allow(later))
	require.False(t, b.allow(later), "only one probe")
	require.NoError(t, b.result(context.Background(), "h:1", nil))
	require.True(t, b.allow(later))
	require.True(t, b.allow(later))
}

func TestRequireProxy(t *testing.T) {
	reset(t)
	require.NoError(t, Configure(Options{RequireProxy: true, BypassHosts: []string{"ok.test"}}))
	require.True(t, Enabled())
	require.Equal(t, "", Display())
	u, _ := url.Parse("https://api.openai.com")
	_, err := ProxyForURL("", u)
	require.ErrorIs(t, err, ErrProxyRequired)
	got, err := ProxyForURL("http://127.0.0.1:18081", u)
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:18081", got)
	u, _ = url.Parse("https://ok.test")
	got, err = ProxyForURL("", u)
	require.NoError(t, err)
	require.Equal(t, "", got)
	require.Equal(t, BlockedProxyURL, Resolve(""))
	require.Equal(t, "http://x:1", Resolve("http://x:1"))
}

func TestIsTunnel(t *testing.T) {
	reset(t)
	local, _ := url.Parse("http://127.0.0.1:18081")
	require.False(t, IsTunnel(local), "off unless egress routing is configured")
	require.NoError(t, Configure(Options{ProxyURL: "https://gw.example.com:8443"}))
	for raw, want := range map[string]bool{
		"http://127.0.0.1:18081":           true,
		"http://172.17.0.1:18081":          true,
		"http://host.docker.internal:1808": true,
		"http://mini1:8443":                true,
		"https://gw.example.com:8443":      true,
		"http://proxy.example.com:8080":    false,
		"http://8.8.8.8:8080":              false,
		"socks5h://127.0.0.1:1080":         false,
	} {
		u, err := url.Parse(raw)
		require.NoError(t, err)
		require.Equal(t, want, IsTunnel(u), raw)
	}
}
