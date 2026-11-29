package egresstunnel

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
)

const testPassword = "0123456789abcdef01234567"

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port
}

func newDevice(t *testing.T, id string) (Device, ed25519.PrivateKey) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	return Device{ID: id, PublicKey: pub, Port: freePort(t), Username: Username, Password: testPassword}, key
}

func startHub(t *testing.T, s Settings, devs ...Device) (*Hub, *httptest.Server) {
	t.Helper()
	h := NewHub(s, quiet)
	for _, d := range devs {
		require.NoError(t, h.Add(d))
	}
	srv := httptest.NewServer(h.Wrap(http.NotFoundHandler()))
	t.Cleanup(func() { h.Close(); srv.CloseClientConnections(); srv.Close() })
	return h, srv
}

// echo answers CONNECT and then returns every byte it receives.
func echo(c net.Conn) {
	br := bufio.NewReader(c)
	if _, err := http.ReadRequest(br); err != nil {
		return
	}
	_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\n\r\n")
	_, _ = io.Copy(c, br)
}

func startAgent(t *testing.T, url string, dev Device, key ed25519.PrivateKey, serve func(net.Conn)) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	a := &Agent{HubURL: url, Device: dev.ID, Key: key, Log: quiet, Serve: serve, Welcome: func(string, string) {}}
	done := make(chan struct{})
	go func() { defer close(done); _ = a.Run(ctx) }()
	stop := func() { cancel(); <-done }
	t.Cleanup(stop)
	return stop
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	require.Eventually(t, ok, 10*time.Second, 5*time.Millisecond, what)
}

func connect(dev Device) (net.Conn, *bufio.Reader, error) {
	c, err := net.Dial("tcp", dev.Addr())
	if err != nil {
		return nil, nil, err
	}
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	_, _ = io.WriteString(c, "CONNECT x:443 HTTP/1.1\r\nHost: x:443\r\n\r\n")
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		_ = c.Close()
		return nil, nil, err
	}
	if resp.StatusCode != 200 {
		_ = c.Close()
		return nil, nil, errors.New(resp.Status)
	}
	return c, br, nil
}

func roundTrip(c net.Conn, br *bufio.Reader, size int) error {
	msg := strings.Repeat("a", size)
	go func() { _, _ = io.WriteString(c, msg) }()
	got := make([]byte, size)
	if _, err := io.ReadFull(br, got); err != nil {
		return err
	}
	if string(got) != msg {
		return errors.New("corrupted")
	}
	return nil
}

func TestParseDevices(t *testing.T) {
	d, _ := newDevice(t, "mini1")
	ok := fmt.Sprintf("mini1:20001:%s:%s", EncodeKey(d.PublicKey), testPassword)
	got, err := ParseDevices([]string{" " + ok, ""})
	require.NoError(t, err)
	require.Equal(t, "mini1", got[0].ID)
	require.Equal(t, 20001, got[0].Port)
	require.Equal(t, d.PublicKey, got[0].PublicKey)
	for _, bad := range []string{"x", "Mini:20001:k:p", strings.Replace(ok, "20001", "80", 1), "mini1:20001:AAAA:" + testPassword, strings.TrimSuffix(ok, "4567")} {
		_, err := ParseDevices([]string{bad})
		require.Error(t, err, bad)
	}
	_, err = ParseDevices([]string{ok, strings.Replace(ok, "mini1", "mini2", 1)})
	require.ErrorContains(t, err, "duplicate")
}

func TestRoundTripAndPool(t *testing.T) {
	dev, key := newDevice(t, "mini1")
	h, srv := startHub(t, Settings{MinIdle: 4}, dev)
	startAgent(t, srv.URL, dev, key, echo)
	waitFor(t, "idle pool", func() bool { return h.Status("mini1").Idle == 4 })

	c, br, err := connect(dev)
	require.NoError(t, err)
	require.NoError(t, roundTrip(c, br, 3<<20)) // many messages, both ways
	waitFor(t, "pool refilled", func() bool { s := h.Status("mini1"); return s.Idle == 4 && s.Active == 1 })
	require.NoError(t, c.Close())
	waitFor(t, "released", func() bool { return h.Status("mini1").Active == 0 })
	waitFor(t, "counts", func() bool {
		s := h.Status("mini1")
		h.mu.Lock()
		defer h.mu.Unlock()
		return s.Idle == 4 && s.Pending == 0 && h.total == 4
	})
}

// The last bytes before the gateway closes must arrive.
func TestTailIsNotLost(t *testing.T) {
	dev, key := newDevice(t, "mini1")
	h, srv := startHub(t, Settings{MinIdle: 4}, dev)
	startAgent(t, srv.URL, dev, key, func(c net.Conn) {
		if _, err := http.ReadRequest(bufio.NewReader(c)); err == nil {
			_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\n\r\n"+strings.Repeat("z", 1<<20))
		}
	})
	waitFor(t, "connected", func() bool { return h.Status("mini1").Idle > 0 })
	for range 20 {
		c, br, err := connect(dev)
		require.NoError(t, err)
		n, err := io.Copy(io.Discard, br)
		require.NoError(t, err)
		require.EqualValues(t, 1<<20, n)
		_ = c.Close()
	}
}

func TestHundredsOfStreamsAreIndependent(t *testing.T) {
	dev, key := newDevice(t, "mini1")
	_, srv := startHub(t, Settings{}, dev)
	startAgent(t, srv.URL, dev, key, echo)
	const n = 300
	conns := make([]net.Conn, n)
	readers := make([]*bufio.Reader, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			if conns[i], readers[i], errs[i] = connect(dev); errs[i] == nil {
				errs[i] = roundTrip(conns[i], readers[i], 100<<10)
			}
		})
	}
	wg.Wait()
	require.NoError(t, errors.Join(errs...))
	_ = conns[0].Close() // only this stream ends
	for i := 1; i < n; i++ {
		require.NoError(t, roundTrip(conns[i], readers[i], 10))
		_ = conns[i].Close()
	}
}

func TestAuthentication(t *testing.T) {
	dev, key := newDevice(t, "mini1")
	_, wrong := newDevice(t, "other")
	h, srv := startHub(t, Settings{}, dev)
	host := strings.TrimPrefix(srv.URL, "http://")

	hello := func(id, signHost string, k ed25519.PrivateKey) error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ws, resp, err := websocket.Dial(ctx, srv.URL+ControlPath, nil)
		require.NoError(t, err)
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
		defer func() { _ = ws.CloseNow() }()
		m, err := readMessage(ctx, ws)
		require.NoError(t, err)
		sig := ed25519.Sign(k, signedPayload(signHost, id, m.Nonce))
		require.NoError(t, writeMessage(ctx, ws, message{Type: typeHello, Device: id, Signature: base64.RawURLEncoding.EncodeToString(sig)}))
		_, err = readMessage(ctx, ws)
		return err
	}
	require.Error(t, hello("mini1", host, wrong))
	require.Error(t, hello("mini1", "evil.example.com", key)) // relayed by another server
	require.Error(t, hello("unknown", host, key))
	require.False(t, h.Status("mini1").Connected)
	require.NoError(t, hello("mini1", host, key))

	for _, auth := range []string{"", "Egress ", "Egress nope", "Bearer x"} {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+DataPath, nil)
		req.Header.Set("Authorization", auth)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode, auth)
	}
}

// rawGateway speaks the protocol by hand so that tests can misbehave.
func rawGateway(t *testing.T, url string, dev Device, key ed25519.PrivateKey) (*websocket.Conn, func() (*websocket.Conn, error)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	ws, _, err := websocket.Dial(ctx, url+ControlPath, nil) //nolint:bodyclose // hijacked
	require.NoError(t, err)
	t.Cleanup(func() { _ = ws.CloseNow() })
	m, err := readMessage(ctx, ws)
	require.NoError(t, err)
	sig := ed25519.Sign(key, signedPayload(strings.TrimPrefix(url, "http://"), dev.ID, m.Nonce))
	require.NoError(t, writeMessage(ctx, ws, message{Type: typeHello, Device: dev.ID, Signature: base64.RawURLEncoding.EncodeToString(sig)}))
	m, err = readMessage(ctx, ws)
	require.NoError(t, err)
	require.Equal(t, typeWelcome, m.Type)
	go func() { // answers pings
		for {
			if _, err := readMessage(ctx, ws); err != nil {
				return
			}
		}
	}()
	return ws, func() (*websocket.Conn, error) {
		d, _, err := websocket.Dial(ctx, url+DataPath, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {ticketScheme + m.Ticket}}}) //nolint:bodyclose // hijacked
		return d, err
	}
}

func TestGatewayMayNotSpeakFirstOrOpenMoreThanAsked(t *testing.T) {
	dev, key := newDevice(t, "mini1")
	h, srv := startHub(t, Settings{MinIdle: 2}, dev)
	_, open := rawGateway(t, srv.URL, dev, key)
	waitFor(t, "asked", func() bool { return h.Status("mini1").Pending == 2 })
	var conns []*websocket.Conn
	for range 2 {
		d, err := open()
		require.NoError(t, err)
		conns = append(conns, d)
	}
	_, err := open()
	require.ErrorContains(t, err, "429")

	waitFor(t, "idle", func() bool { return h.Status("mini1").Idle == 2 })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, conns[0].Write(ctx, websocket.MessageBinary, []byte("HTTP/1.1 200 OK\r\n\r\n")))
	waitFor(t, "closed", func() bool { s := h.Status("mini1"); return s.Idle == 1 && s.Pending == 1 })
}

// A data connection that dies after CONNECT was sent is retried on another.
func TestRetryBeforeFirstAnswer(t *testing.T) {
	dev, key := newDevice(t, "mini1")
	h, srv := startHub(t, Settings{MinIdle: 2}, dev)
	var calls atomic.Int64
	startAgent(t, srv.URL, dev, key, func(c net.Conn) {
		if calls.Add(1) == 1 {
			_ = c.(*wsConn).ws.CloseNow()
			return
		}
		echo(c)
	})
	waitFor(t, "idle", func() bool { return h.Status("mini1").Idle == 2 })
	c, br, err := connect(dev)
	require.NoError(t, err)
	require.NoError(t, roundTrip(c, br, 10))
	require.EqualValues(t, 2, calls.Load())
	_ = c.Close()
}

func TestBusyGatewayFailsOnlyTheNewCall(t *testing.T) {
	dev, key := newDevice(t, "mini1")
	dev.MaxConns = 2
	h, srv := startHub(t, Settings{AcquireTimeout: 200 * time.Millisecond}, dev)
	startAgent(t, srv.URL, dev, key, echo)
	waitFor(t, "idle", func() bool { return h.Status("mini1").Idle == 2 })
	c1, br1, err := connect(dev)
	require.NoError(t, err)
	c2, _, err := connect(dev)
	require.NoError(t, err)
	_, _, err = connect(dev)
	require.Error(t, err)
	_, up := h.Lookup(dev.Addr())
	require.True(t, up)
	require.NoError(t, roundTrip(c1, br1, 10))
	_ = c2.Close() // room again
	waitFor(t, "room", func() bool { return h.Status("mini1").Idle == 1 })
	c3, _, err := connect(dev)
	require.NoError(t, err)
	_ = c1.Close()
	_ = c3.Close()
}

func TestOfflineAndBack(t *testing.T) {
	dev, key := newDevice(t, "mini1")
	other, otherKey := newDevice(t, "mini2")
	h, srv := startHub(t, Settings{Grace: 100 * time.Millisecond}, dev, other)
	stop := startAgent(t, srv.URL, dev, key, echo)
	startAgent(t, srv.URL, other, otherKey, echo)
	waitFor(t, "idle", func() bool { return h.Status("mini1").Idle > 0 && h.Status("mini2").Idle > 0 })

	c, br, err := connect(dev)
	require.NoError(t, err)
	stop()
	waitFor(t, "down", func() bool { _, up := h.Lookup(dev.Addr()); return !up })
	_, err = net.Dial("tcp", dev.Addr())
	require.Error(t, err)                      // refused at once
	require.NoError(t, roundTrip(c, br, 1000)) // a control loss does not cut a running stream
	_ = c.Close()

	c, br, err = connect(other)
	require.NoError(t, err)
	require.NoError(t, roundTrip(c, br, 1000))
	_ = c.Close()

	startAgent(t, srv.URL, dev, key, echo)
	waitFor(t, "up", func() bool { _, up := h.Lookup(dev.Addr()); return up && h.Status("mini1").Idle > 0 })
	c, br, err = connect(dev)
	require.NoError(t, err)
	require.NoError(t, roundTrip(c, br, 1000))
	_ = c.Close()
}

func TestShortControlLossIsInvisible(t *testing.T) {
	dev, key := newDevice(t, "mini1")
	h, srv := startHub(t, Settings{Grace: 10 * time.Second}, dev)
	startAgent(t, srv.URL, dev, key, echo)
	waitFor(t, "idle", func() bool { return h.Status("mini1").Idle > 0 })
	c, br, err := connect(dev)
	require.NoError(t, err)
	h.mu.Lock()
	s := h.byID["mini1"].sess
	h.mu.Unlock()
	_ = s.ws.CloseNow()
	waitFor(t, "lost", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.byID["mini1"].sess != s })
	_, up := h.Lookup(dev.Addr())
	require.True(t, up)
	c2, br2, err := connect(dev) // waits for, or uses, a connection
	require.NoError(t, err)
	require.NoError(t, roundTrip(c2, br2, 10))
	require.NoError(t, roundTrip(c, br, 10))
	_ = c.Close()
	_ = c2.Close()
}

func TestStartupGraceWaitsForTheGateway(t *testing.T) {
	dev, key := newDevice(t, "mini1")
	_, srv := startHub(t, Settings{}, dev)
	time.AfterFunc(300*time.Millisecond, func() { startAgent(t, srv.URL, dev, key, echo) })
	c, br, err := connect(dev) // made before the gateway connected
	require.NoError(t, err)
	require.NoError(t, roundTrip(c, br, 10))
	_ = c.Close()
}

func TestRevokeClosesEverything(t *testing.T) {
	dev, key := newDevice(t, "mini1")
	h, srv := startHub(t, Settings{}, dev)
	startAgent(t, srv.URL, dev, key, echo)
	waitFor(t, "idle", func() bool { return h.Status("mini1").Idle > 0 })
	c, br, err := connect(dev)
	require.NoError(t, err)
	h.Revoke("mini1")
	_, err = br.ReadByte()
	require.Error(t, err)
	_ = c.Close()
	_, _, err = connect(dev)
	require.Error(t, err)
	time.Sleep(1500 * time.Millisecond) // the agent retries
	managed, _ := h.Lookup(dev.Addr())
	require.False(t, managed)
	require.False(t, h.Status("mini1").Connected)
	waitFor(t, "counts", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.total == 0 })
}

func TestNewControlReplacesTheOld(t *testing.T) {
	dev, key := newDevice(t, "mini1")
	h, srv := startHub(t, Settings{MinIdle: 1}, dev)
	_, openOld := rawGateway(t, srv.URL, dev, key)
	_, openNew := rawGateway(t, srv.URL, dev, key)
	_, err := openOld()
	require.ErrorContains(t, err, "401")
	_, err = openNew()
	require.NoError(t, err)
	waitFor(t, "idle", func() bool { return h.Status("mini1").Idle == 1 })
}

func TestOnlyConnectIsProxied(t *testing.T) {
	dev, _ := newDevice(t, "mini1")
	startHub(t, Settings{}, dev)
	resp, err := http.Get("http://" + dev.Addr() + "/")
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
}

func TestAgentRefusesUnsafeHubs(t *testing.T) {
	dev, key := newDevice(t, "mini1")
	for _, u := range []string{"http://t10sub2.example.com", "ftp://x", "t10sub2.example.com", ""} {
		require.Error(t, (&Agent{HubURL: u, Device: dev.ID, Key: key}).Run(context.Background()), u)
	}
	require.Error(t, (&Agent{HubURL: "https://x", Device: "Bad ID", Key: key}).Run(context.Background()))
}

func TestPoolFollowsTheLoad(t *testing.T) {
	dev, key := newDevice(t, "mini1")
	h, srv := startHub(t, Settings{MinIdle: 2, MaxIdle: 8, PingInterval: 100 * time.Millisecond}, dev)
	startAgent(t, srv.URL, dev, key, echo)
	waitFor(t, "small pool", func() bool { return h.Status("mini1").Idle == 2 })
	var conns []net.Conn
	for range 40 {
		c, _, err := connect(dev)
		require.NoError(t, err)
		conns = append(conns, c)
	}
	waitFor(t, "grown", func() bool { return h.Status("mini1").Idle == 8 })
	for _, c := range conns {
		_ = c.Close()
	}
	waitFor(t, "shrunk", func() bool {
		s := h.Status("mini1")
		h.mu.Lock()
		defer h.mu.Unlock()
		return s.Idle == 2 && s.Active == 0 && s.Pending == 0 && h.total == 2
	})
}

func TestMeasure(t *testing.T) {
	dev, key := newDevice(t, "mini1")
	h, srv := startHub(t, Settings{MeasureTime: 600 * time.Millisecond}, dev)
	_, err := h.Measure(context.Background(), "mini1")
	require.ErrorIs(t, err, ErrNotConnected)
	_, err = h.Measure(context.Background(), "unknown")
	require.ErrorIs(t, err, ErrNotConnected)

	startAgent(t, srv.URL, dev, key, echo)
	waitFor(t, "connected", func() bool { return h.Status("mini1").Connected })
	mbps, err := h.Measure(context.Background(), "mini1")
	require.NoError(t, err)
	require.Greater(t, mbps, 10.0)
	h.mu.Lock()
	require.Empty(t, h.tests)
	h.mu.Unlock()

	req, _ := http.NewRequest(http.MethodGet, srv.URL+MeasurePath, nil)
	req.Header.Set("Authorization", "Egress nope")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}

func TestNotify(t *testing.T) {
	dev, key := newDevice(t, "mini1")
	h, srv := startHub(t, Settings{}, dev)
	events := make(chan Event, 8)
	h.Notify(func(e Event) { events <- e })
	stop := startAgent(t, srv.URL, dev, key, echo)
	require.Equal(t, Event{Device: "mini1", Connected: true}, <-events)
	stop()
	require.Equal(t, Event{Device: "mini1"}, <-events)
}

func TestSetMaxConns(t *testing.T) {
	dev, key := newDevice(t, "mini1")
	dev.MaxConns = 1
	h, srv := startHub(t, Settings{AcquireTimeout: 100 * time.Millisecond}, dev)
	startAgent(t, srv.URL, dev, key, echo)
	waitFor(t, "idle", func() bool { return h.Status("mini1").Idle == 1 })
	c1, _, err := connect(dev)
	require.NoError(t, err)
	_, _, err = connect(dev)
	require.Error(t, err)
	h.SetMaxConns("mini1", 2)
	waitFor(t, "idle", func() bool { return h.Status("mini1").Idle == 1 })
	c2, _, err := connect(dev)
	require.NoError(t, err)
	_ = c1.Close()
	_ = c2.Close()
}

func TestEnrollClient(t *testing.T) {
	answer := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req EnrollRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if r.URL.Path != EnrollPath || req.Token != "tok" || req.PublicKey != "pk" {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		switch answer {
		case http.StatusOK:
			_, _ = io.WriteString(w, `{"code":0,"data":{"device":"gw-abc"}}`)
		case http.StatusFound:
			http.Redirect(w, r, "https://evil.example.com", http.StatusFound)
		default:
			w.WriteHeader(answer)
			_, _ = io.WriteString(w, `{"message":"token expired"}`)
		}
	}))
	t.Cleanup(srv.Close)
	_, key := newDevice(t, "x")
	a := &Agent{HubURL: srv.URL, Key: key, Version: "1"}
	id, err := a.Enroll(context.Background(), "tok", "pk")
	require.NoError(t, err)
	require.Equal(t, "gw-abc", id)
	answer = http.StatusBadRequest
	_, err = a.Enroll(context.Background(), "tok", "pk")
	require.ErrorContains(t, err, "token expired")
	answer = http.StatusFound
	_, err = a.Enroll(context.Background(), "tok", "pk")
	require.Error(t, err)
	_, err = (&Agent{HubURL: "http://sub2.example.com", Key: key}).Enroll(context.Background(), "tok", "pk")
	require.ErrorContains(t, err, "https")
}

// A fast link sends everything it may during the warm-up.
func TestMeasureFastLink(t *testing.T) {
	old := measureMax
	measureMax = 1 << 20
	t.Cleanup(func() { measureMax = old })
	dev, key := newDevice(t, "mini1")
	h, srv := startHub(t, Settings{MeasureTime: 5 * time.Second}, dev)
	stop := startAgent(t, srv.URL, dev, key, echo)
	waitFor(t, "connected", func() bool { return h.Status("mini1").Connected })
	start := time.Now()
	mbps, err := h.Measure(context.Background(), "mini1")
	require.NoError(t, err)
	require.Greater(t, mbps, 10.0)
	require.Less(t, time.Since(start), 4*time.Second)
	stop()
}

func TestDefaultIdlePool(t *testing.T) {
	dev, key := newDevice(t, "mini1")
	h, srv := startHub(t, Settings{}, dev)
	startAgent(t, srv.URL, dev, key, echo)
	waitFor(t, "default pool", func() bool { return h.Status("mini1").Idle == 8 })
	time.Sleep(200 * time.Millisecond)
	require.Equal(t, 8, h.Status("mini1").Idle, "no more than the default")
}
