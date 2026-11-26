package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	appconfig "github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/egress"
	"github.com/Wei-Shaw/sub2api/internal/pkg/egresstunnel"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

var discard = slog.New(slog.NewTextHandler(io.Discard, nil))

type dialOut struct {
	hub    *egresstunnel.Hub
	dev    egresstunnel.Device
	srv    *httptest.Server
	proxy  *url.URL
	conns  *connLog
	stop   func() // stops the gateway
	listen func() // restarts the hub process after srv and hub were closed
}

// connLog remembers the hub's TCP connections, so that tests can cut them.
type connLog struct {
	mu    sync.Mutex
	conns []net.Conn
}

// cutOne breaks the n-th connection without a goodbye.
func (l *connLog) cutOne(n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	_ = l.conns[n].Close()
}

func (l *connLog) cutAll() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, c := range l.conns {
		_ = c.Close()
	}
	l.conns = nil
}

// startDialOut runs a hub and a gateway that dials out to it, using the real key
// handling and gateway code.
func startDialOut(t *testing.T, cfg config, settings *egresstunnel.Settings) *dialOut {
	t.Helper()
	key, err := loadOrCreateKey(t.TempDir())
	require.NoError(t, err)
	port, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := port.Addr().(*net.TCPAddr).Port
	require.NoError(t, port.Close())
	dev, err := egresstunnel.ParseDevice(fmt.Sprintf("gw-test:%d:%s:%s", p, publicKeyText(key), testPassword))
	require.NoError(t, err)
	if settings == nil {
		settings = &egresstunnel.Settings{}
	}

	d := &dialOut{dev: dev, conns: &connLog{}}
	addr := "127.0.0.1:0"
	d.listen = func() {
		d.hub = egresstunnel.NewHub(*settings, discard)
		require.NoError(t, d.hub.Add(dev))
		ln, err := net.Listen("tcp", addr)
		require.NoError(t, err)
		addr = ln.Addr().String()
		d.srv = httptest.NewUnstartedServer(d.hub.Wrap(http.NotFoundHandler()))
		_ = d.srv.Listener.Close()
		d.srv.Listener = ln
		d.srv.Config.ConnState = func(c net.Conn, s http.ConnState) {
			if s == http.StateNew {
				d.conns.mu.Lock()
				d.conns.conns = append(d.conns.conns, c)
				d.conns.mu.Unlock()
			}
		}
		d.srv.Start()
		egress.SetManaged(d.hub.Lookup)
	}
	d.listen()

	cfg.hubURL, cfg.device, cfg.username, cfg.password = d.srv.URL, dev.ID, "", ""
	gw := newGateway(cfg, discard)
	agent := &egresstunnel.Agent{HubURL: cfg.hubURL, Device: dev.ID, Key: key, Log: discard, Welcome: gw.setCredentials, Serve: gw.serveConn}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = agent.Run(ctx) }()
	d.stop = func() { cancel(); <-done }
	d.proxy = &url.URL{Scheme: "http", Host: dev.Addr(), User: url.UserPassword(dev.Username, dev.Password)}
	t.Cleanup(func() {
		d.stop()
		egress.SetManaged(nil)
		d.hub.Close()
		d.conns.cutAll()
		d.srv.Close()
	})
	require.Eventually(t, func() bool { return d.hub.Status(dev.ID).Idle > 0 }, 10*time.Second, 5*time.Millisecond)
	return d
}

func hubGatewayConfig(t *testing.T, target string) config {
	t.Helper()
	u, err := url.Parse(target)
	require.NoError(t, err)
	cfg, err := loadConfig(testEnv(map[string]string{"EGRESS_ALLOWED_HOSTS": "127.0.0.1,localhost", "EGRESS_HUB_URL": "https://x", "EGRESS_DEVICE": "gw-test"}))
	require.NoError(t, err)
	cfg.allowedPorts[u.Port()] = true
	cfg.allowPrivate = true
	return cfg
}

// mockProvider streams events like a model: a pause, then small events.
func mockProvider(t *testing.T, events int, gap time.Duration) *httptest.Server {
	t.Helper()
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		fmt.Fprintf(w, "data: got %d\n\n", n)
		rc := http.NewResponseController(w)
		for i := range events {
			_ = rc.Flush()
			select {
			case <-time.After(gap):
			case <-r.Context().Done():
				return
			}
			fmt.Fprintf(w, "data: {\"i\":%d,\"pad\":%q}\n\n", i, strings.Repeat("x", 150))
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	up.Config.ErrorLog = slog.NewLogLogger(discard.Handler(), slog.LevelError)
	t.Cleanup(up.Close)
	return up
}

// stream runs one call with sub2api's own CONNECT handling and reads it to the end.
func stream(client *http.Client, target string, prompt int) (firstByte time.Duration, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(strings.Repeat("p", prompt)))
	if err != nil {
		return 0, err
	}
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	br := bufio.NewReader(resp.Body)
	last := ""
	for {
		line, err := br.ReadString('\n')
		if strings.TrimSpace(line) != "" {
			if firstByte == 0 {
				firstByte = time.Since(start)
			}
			last = line
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return firstByte, err
		}
	}
	if !strings.Contains(last, "[DONE]") {
		return firstByte, errors.New("cut: " + last)
	}
	return firstByte, nil
}

// clientFor opens a connection per call, as HTTP/1.1 streams need.
func clientFor(t *testing.T, d *dialOut, up *httptest.Server) *http.Client {
	t.Helper()
	tr := &http.Transport{
		Proxy:           http.ProxyURL(d.proxy),
		DialContext:     egress.DialContext(d.proxy, (&net.Dialer{Timeout: 10 * time.Second}).DialContext),
		TLSClientConfig: &tls.Config{RootCAs: up.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs},
	}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr}
}

type result struct{ ok, failed, tunnelErrs atomic.Int64 }

func runStreams(client *http.Client, target string, n, prompt int, during func(i int)) (*result, time.Duration) {
	var r result
	var worst atomic.Int64
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			first, err := stream(client, target, prompt)
			if err != nil {
				r.failed.Add(1)
				if egress.IsTunnelError(err) {
					r.tunnelErrs.Add(1)
				}
				return
			}
			r.ok.Add(1)
			for v := worst.Load(); int64(first) > v && !worst.CompareAndSwap(v, int64(first)); v = worst.Load() {
			}
		})
	}
	if during != nil {
		during(n)
	}
	wg.Wait()
	return &r, time.Duration(worst.Load())
}

func TestHubLoad(t *testing.T) {
	for _, n := range []int{50, 150, 300} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			up := mockProvider(t, 20, 50*time.Millisecond)
			d := startDialOut(t, hubGatewayConfig(t, up.URL), nil)
			r, worst := runStreams(clientFor(t, d, up), up.URL, n, 200<<10, nil)
			require.EqualValues(t, n, r.ok.Load())
			t.Logf("%d streams, slowest first byte %v, status %+v", n, worst, d.hub.Status(d.dev.ID))
		})
	}
}

// Cutting one TCP connection costs at most the stream on it, and no account is benched.
func TestHubCutConnection(t *testing.T) {
	up := mockProvider(t, 40, 50*time.Millisecond)
	d := startDialOut(t, hubGatewayConfig(t, up.URL), nil)
	r, _ := runStreams(clientFor(t, d, up), up.URL, 150, 1000, func(int) {
		time.Sleep(time.Second)
		d.conns.cutOne(5) // 0 is the control connection
	})
	require.LessOrEqual(t, r.failed.Load(), int64(1))
	require.Zero(t, r.tunnelErrs.Load())
	require.EqualValues(t, 150, r.ok.Load()+r.failed.Load())
}

// The whole network drops and returns: running streams die, the gateway is back by
// itself, and later calls work.
func TestHubNetworkDrop(t *testing.T) {
	up := mockProvider(t, 40, 50*time.Millisecond)
	d := startDialOut(t, hubGatewayConfig(t, up.URL), nil)
	client := clientFor(t, d, up)
	r, _ := runStreams(client, up.URL, 100, 1000, func(int) {
		time.Sleep(500 * time.Millisecond)
		d.conns.cutAll()
	})
	require.EqualValues(t, 100, r.failed.Load())
	require.Zero(t, r.tunnelErrs.Load())
	r, _ = runStreams(client, up.URL, 100, 1000, nil) // within the grace period
	require.EqualValues(t, 100, r.ok.Load())
}

func TestHubRestart(t *testing.T) {
	up := mockProvider(t, 2, 10*time.Millisecond)
	d := startDialOut(t, hubGatewayConfig(t, up.URL), nil)
	client := clientFor(t, d, up)
	d.hub.Close()
	d.conns.cutAll()
	d.srv.Close()
	client.CloseIdleConnections()
	time.Sleep(500 * time.Millisecond)
	d.listen()
	r, _ := runStreams(client, up.URL, 50, 1000, nil) // wait for the gateway to return
	require.EqualValues(t, 50, r.ok.Load())
}

// A gateway that is down is a TunnelError at once; a busy one is not.
func TestHubFailureClasses(t *testing.T) {
	up := mockProvider(t, 1, time.Millisecond)
	d := startDialOut(t, hubGatewayConfig(t, up.URL), &egresstunnel.Settings{Grace: 50 * time.Millisecond, AcquireTimeout: 100 * time.Millisecond, MaxConns: 1})
	client := clientFor(t, d, up)

	require.True(t, egress.IsTunnel(d.proxy))
	hold, err := net.Dial("tcp", d.dev.Addr()) // occupy the only connection
	require.NoError(t, err)
	u, _ := url.Parse(up.URL)
	fmt.Fprintf(hold, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n", u.Host, u.Host, basic(d.proxy))
	_, err = http.ReadResponse(bufio.NewReader(hold), &http.Request{Method: http.MethodConnect}) //nolint:bodyclose // CONNECT
	require.NoError(t, err)
	_, err = stream(client, up.URL, 10)
	require.Error(t, err)
	require.False(t, egress.IsTunnelError(err), "%v", err)
	_ = hold.Close()
	require.Eventually(t, func() bool { _, err := stream(client, up.URL, 10); return err == nil }, 5*time.Second, 20*time.Millisecond)

	client.CloseIdleConnections()
	d.stop()
	require.Eventually(t, func() bool { _, up := d.hub.Lookup(d.dev.Addr()); return !up }, 5*time.Second, 5*time.Millisecond)
	start := time.Now()
	_, err = stream(client, up.URL, 10)
	require.True(t, egress.IsTunnelError(err), "%v", err)
	require.Less(t, time.Since(start), time.Second)
}

func basic(u *url.URL) string {
	r := &http.Request{Header: http.Header{}}
	pw, _ := u.User.Password()
	r.SetBasicAuth(u.User.Username(), pw)
	return r.Header.Get("Authorization")
}

// The gateway's own rules hold against the hub.
func TestHubCannotWidenTheGateway(t *testing.T) {
	up := mockProvider(t, 1, time.Millisecond)
	cfg := hubGatewayConfig(t, up.URL)
	cfg.allowedHosts = []string{"api.openai.com"}
	d := startDialOut(t, cfg, nil)
	_, err := stream(clientFor(t, d, up), up.URL, 10)
	require.ErrorContains(t, err, "Forbidden")

	d.proxy.User = url.UserPassword("sub2api", "wrong-password-wrong-password")
	_, err = stream(clientFor(t, d, up), up.URL, 10)
	require.ErrorContains(t, err, "Proxy Authentication Required")
}

// sub2api's own pooled client, with its account limits, through the hub.
func TestHubWithSub2apiClient(t *testing.T) {
	port, calls := startRecordingProvider(t, localhostCert(t))
	d := startDialOut(t, hubGatewayConfig(t, "https://localhost:"+port), nil)
	require.NoError(t, egress.Configure(egress.Options{RequireProxy: true}))
	t.Cleanup(func() { _ = egress.Configure(egress.Options{}) })
	upstream := repository.NewHTTPUpstream(&appconfig.Config{})
	ctx := service.WithHTTPUpstreamProfile(context.Background(), service.HTTPUpstreamProfileDefault)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://localhost:"+port+"/v1/messages", strings.NewReader("{}"))
	require.NoError(t, err)
	resp, err := upstream.DoWithTLS(req, d.proxy.String(), 1, 3, nil)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	<-calls
}

func TestDeviceKey(t *testing.T) {
	dir := t.TempDir() + "/state"
	a, err := loadOrCreateKey(dir)
	require.NoError(t, err)
	b, err := loadOrCreateKey(dir)
	require.NoError(t, err)
	require.Equal(t, a, b)
	info, err := os.Stat(dir + "/" + keyFile)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	require.NoError(t, os.WriteFile(dir+"/"+keyFile, []byte("short"), 0o600))
	_, err = loadOrCreateKey(dir)
	require.Error(t, err)
}

func TestLoadConfigDialOut(t *testing.T) {
	ok := map[string]string{"EGRESS_USERNAME": "", "EGRESS_PASSWORD": "", "EGRESS_ALLOW_PLAINTEXT": "", "EGRESS_HUB_URL": "https://x", "EGRESS_DEVICE": "mini1"}
	_, err := loadConfig(testEnv(ok)) // needs no password or certificate of its own
	require.NoError(t, err)
	ok["EGRESS_ALLOWED_HOSTS"] = ""
	cfg, err := loadConfig(testEnv(ok))
	require.NoError(t, err)
	require.Contains(t, cfg.allowedHosts, "api.anthropic.com")
	ok["EGRESS_ALLOWED_HOSTS"] = "only.example.com" // the owner's choice replaces it
	cfg, err = loadConfig(testEnv(ok))
	require.NoError(t, err)
	require.Equal(t, []string{"only.example.com"}, cfg.allowedHosts)
}

func TestJoin(t *testing.T) {
	uses := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		uses++
		if uses > 1 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `{"data":{"device":"gw-abc123"}}`)
	}))
	t.Cleanup(srv.Close)
	cfg := config{hubURL: srv.URL, stateDir: t.TempDir(), joinToken: "egt_x"}
	key, err := loadOrCreateKey(cfg.stateDir)
	require.NoError(t, err)
	for range 2 { // the second start uses the saved state
		id, err := enrolled(context.Background(), cfg, key, discard)
		require.NoError(t, err)
		require.Equal(t, "gw-abc123", id)
	}
	require.Equal(t, 1, uses)
	other := cfg
	other.hubURL = "https://other.example.com"
	_, err = enrolled(context.Background(), other, key, discard)
	require.ErrorContains(t, err, "enrolled with")
	_, err = enrolled(context.Background(), config{hubURL: srv.URL, stateDir: t.TempDir()}, key, discard)
	require.ErrorContains(t, err, "EGRESS_JOIN_TOKEN")
}
