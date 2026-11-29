package main

import (
	"bufio"
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const testPassword = "0123456789abcdef01234567"

func testEnv(over map[string]string) func(string) string {
	env := map[string]string{
		"EGRESS_USERNAME": "t10sub2", "EGRESS_PASSWORD": testPassword,
		"EGRESS_ALLOWED_HOSTS": "api.openai.com,*.googleapis.com", "EGRESS_ALLOW_PLAINTEXT": "true",
	}
	for k, v := range over {
		env[k] = v
	}
	return func(k string) string { return env[k] }
}

func TestLoadConfig(t *testing.T) {
	_, err := loadConfig(testEnv(nil))
	require.NoError(t, err)
	for _, bad := range []map[string]string{
		{"EGRESS_USERNAME": ""}, {"EGRESS_PASSWORD": ""}, {"EGRESS_PASSWORD": "short"},
		{"EGRESS_ALLOWED_HOSTS": ""}, {"EGRESS_ALLOWED_HOSTS": "*"}, {"EGRESS_ALLOW_PLAINTEXT": ""},
		{"EGRESS_TLS_CERT": "/x"}, {"EGRESS_IDLE_TIMEOUT": "0s"}, {"EGRESS_IDLE_TIMEOUT": "nope"},
	} {
		_, err := loadConfig(testEnv(bad))
		require.Error(t, err, bad)
	}
}

func TestIsPublic(t *testing.T) {
	for ip, want := range map[string]bool{
		"8.8.8.8": true, "2606:4700::1111": true,
		"127.0.0.1": false, "10.1.2.3": false, "169.254.169.254": false, "100.100.1.1": false,
		"::1": false, "fd00::1": false, "::ffff:10.0.0.1": false, "0.0.0.0": false, "224.0.0.1": false,
	} {
		require.Equal(t, want, isPublic(netip.MustParseAddr(ip)), ip)
	}
}

// startGateway runs the gateway over TLS in front of a TLS "provider" on
// 127.0.0.1, and returns a client that reaches the provider through it.
func startGateway(t *testing.T, provider http.Handler, mutate func(*config)) (*http.Client, string) {
	t.Helper()
	up := httptest.NewTLSServer(provider)
	t.Cleanup(up.Close)
	_, port, err := net.SplitHostPort(up.Listener.Addr().String())
	require.NoError(t, err)

	cfg, err := loadConfig(testEnv(map[string]string{"EGRESS_ALLOWED_HOSTS": "127.0.0.1"}))
	require.NoError(t, err)
	cfg.allowedPorts[port] = true
	cfg.allowPrivate = true
	if mutate != nil {
		mutate(&cfg)
	}
	gwSrv := httptest.NewUnstartedServer(nil)
	gwSrv.Config = newServer("", newGateway(cfg, slog.New(slog.NewTextHandler(io.Discard, nil))))
	gwSrv.StartTLS()
	t.Cleanup(gwSrv.Close)

	proxy, err := url.Parse(gwSrv.URL)
	require.NoError(t, err)
	proxy.User = url.UserPassword("t10sub2", testPassword)
	tr := &http.Transport{Proxy: http.ProxyURL(proxy), TLSClientConfig: &tls.Config{RootCAs: up.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs}}
	tr.TLSClientConfig.RootCAs.AddCert(gwSrv.Certificate())
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 10 * time.Second}, up.URL
}

func TestTunnelStreamsWithoutBuffering(t *testing.T) {
	release := make(chan struct{})
	client, target := startGateway(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The provider must not learn anything about the gateway.
		for _, h := range []string{"Proxy-Authorization", "Via", "X-Forwarded-For", "Forwarded"} {
			if r.Header.Get(h) != "" {
				http.Error(w, "leaked "+h, http.StatusTeapot)
				return
			}
		}
		_, _ = fmt.Fprint(w, "data: one\n")
		w.(http.Flusher).Flush()
		<-release
		_, _ = fmt.Fprint(w, "data: two\n")
	}), nil)
	resp, err := client.Get(target)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	br := bufio.NewReader(resp.Body)
	line, err := br.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "data: one\n", line) // arrived before the provider finished
	close(release)
	line, err = br.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "data: two\n", line)
}

func TestLargeUpload(t *testing.T) {
	client, target := startGateway(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		_, _ = fmt.Fprint(w, n)
	}), nil)
	resp, err := client.Post(target, "application/json", strings.NewReader(strings.Repeat("x", 8<<20)))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	require.Equal(t, fmt.Sprint(8<<20), string(body))
}

func TestIdleTunnelIsClosed(t *testing.T) {
	client, target := startGateway(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}), func(c *config) { c.idleTimeout = 200 * time.Millisecond })
	start := time.Now()
	_, err := client.Get(target)
	require.Error(t, err)
	require.Less(t, time.Since(start), 3*time.Second)
}

func TestRejections(t *testing.T) {
	ok := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})

	client, target := startGateway(t, ok, func(c *config) { c.allowedHosts = []string{"api.openai.com"} })
	_, err := client.Get(target)
	require.ErrorContains(t, err, "Forbidden")

	client, target = startGateway(t, ok, func(c *config) { c.allowedPorts = map[string]bool{"443": true} })
	_, err = client.Get(target)
	require.ErrorContains(t, err, "Forbidden")

	client, target = startGateway(t, ok, func(c *config) { c.password = "some-other-password-entirely" })
	_, err = client.Get(target)
	require.ErrorContains(t, err, "Proxy Authentication Required")

	// An allowed name that resolves to a private address is still refused.
	client, target = startGateway(t, ok, func(c *config) { c.allowPrivate = false })
	_, err = client.Get(target)
	require.ErrorContains(t, err, "Bad Gateway")
}

func TestNonConnectIsRefused(t *testing.T) {
	cfg, err := loadConfig(testEnv(nil))
	require.NoError(t, err)
	gw := newGateway(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	for target, want := range map[string]int{"/healthz": 200, "/": 405, "http://api.openai.com/healthz": 405} {
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		require.Equal(t, want, rec.Code, target)
	}
}
