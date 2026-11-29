package egresstunnel

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Settings tune the hub. Zero values take the defaults.
type Settings struct {
	MinIdle        int           // idle data connections kept per gateway
	MaxIdle        int           // the same, under load
	MaxConns       int           // data connections per gateway
	MaxTotalConns  int           // data connections over all gateways
	AcquireTimeout time.Duration // wait for a data connection
	AnswerTimeout  time.Duration // CONNECT answer; below egress.ConnectTimeout
	Grace          time.Duration // control loss tolerated before a gateway is down
	StartupGrace   time.Duration // time to connect after the hub starts
	PingInterval   time.Duration
	PingTimeout    time.Duration
	MeasureTime    time.Duration // length of an upload test
}

func (s *Settings) defaults() {
	def := func(v *int, d int) {
		if *v <= 0 {
			*v = d
		}
	}
	dur := func(v *time.Duration, d time.Duration) {
		if *v <= 0 {
			*v = d
		}
	}
	def(&s.MinIdle, 8)
	def(&s.MaxIdle, max(128, s.MinIdle))
	def(&s.MaxConns, 512)
	def(&s.MaxTotalConns, 8192)
	dur(&s.AcquireTimeout, 8*time.Second)
	dur(&s.AnswerTimeout, 14*time.Second)
	dur(&s.Grace, 5*time.Second)
	dur(&s.StartupGrace, 15*time.Second)
	dur(&s.PingInterval, 10*time.Second)
	dur(&s.PingTimeout, 10*time.Second)
	dur(&s.MeasureTime, 6*time.Second)
}

var (
	errOffline = errors.New("gateway is offline")
	errBusy    = errors.New("no data connection available in time")
)

// Hub accepts gateways and exposes each one as an HTTP proxy on a loopback port.
type Hub struct {
	cfg        Settings
	log        *slog.Logger
	handshakes chan struct{} // limits unauthenticated control connections

	mu      sync.Mutex
	closed  bool
	byID    map[string]*gateway
	byAddr  map[string]*gateway
	tickets map[string]*session
	tests   map[string]*uploadTest
	notify  func(Event)
	total   int // data connections, open or asked for
}

// NewHub returns a hub without devices.
func NewHub(cfg Settings, log *slog.Logger) *Hub {
	cfg.defaults()
	if log == nil {
		log = slog.Default()
	}
	return &Hub{
		cfg: cfg, log: log, handshakes: make(chan struct{}, 64),
		byID: map[string]*gateway{}, byAddr: map[string]*gateway{}, tickets: map[string]*session{}, tests: map[string]*uploadTest{},
	}
}

// Event reports that a gateway connected or lost its control connection.
type Event struct {
	Device    string
	Connected bool
	Version   string
}

// Notify sets the function told about gateways. It is called on its own goroutine.
func (h *Hub) Notify(f func(Event)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.notify = f
}

func (h *Hub) emitLocked(e Event) {
	if h.notify != nil {
		go h.notify(e)
	}
}

// Has reports whether a device is registered.
func (h *Hub) Has(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.byID[id] != nil
}

// SetMaxConns changes a device's connection limit.
func (h *Hub) SetMaxConns(id string, n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if g := h.byID[id]; g != nil {
		g.dev.MaxConns = h.clampConns(n)
		g.replenishLocked()
	}
}

func (h *Hub) clampConns(n int) int {
	if n <= 0 || n > h.cfg.MaxConns {
		return h.cfg.MaxConns
	}
	return n
}

// gateway is one device. All fields below dev are guarded by Hub.mu.
type gateway struct {
	hub *Hub
	dev Device

	sess    *session
	ln      net.Listener // open while the gateway counts as up
	timer   *time.Timer  // pending transition to down
	removed bool
	idle    []*dataConn
	active  map[*dataConn]struct{}
	pending int // asked for, not yet arrived
	opening int // arrived, still in the WebSocket handshake
	waiters []chan *dataConn

	failures int
	lastLog  time.Time
}

type session struct {
	gw     *gateway
	ws     *websocket.Conn
	ticket string
	need   chan int
	tests  chan message
	// version is what the gateway says it runs; untrusted text.
	version string
	ctx     context.Context
	cancel  context.CancelFunc
}

type dataConn struct {
	ws    *websocket.Conn
	conn  *wsConn
	first chan firstRead // the first read, made while idle
}

type firstRead struct {
	data []byte
	err  error
}

// Addr is the loopback address of a device's proxy.
func (d Device) Addr() string { return net.JoinHostPort("127.0.0.1", strconv.Itoa(d.Port)) }

// Add registers a device. Its proxy port opens at once, so that calls made while
// the gateway reconnects after a restart wait instead of failing.
func (h *Hub) Add(dev Device) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return net.ErrClosed
	}
	if h.byID[dev.ID] != nil || h.byAddr[dev.Addr()] != nil {
		return fmt.Errorf("egress hub: device %s or port %d already registered", dev.ID, dev.Port)
	}
	dev.MaxConns = h.clampConns(dev.MaxConns)
	g := &gateway{hub: h, dev: dev, active: map[*dataConn]struct{}{}}
	if err := g.openLocked(); err != nil {
		return err
	}
	g.scheduleDownLocked(h.cfg.StartupGrace)
	h.byID[dev.ID], h.byAddr[dev.Addr()] = g, g
	return nil
}

// Revoke removes a device and closes its connections at once.
func (h *Hub) Revoke(id string) {
	h.mu.Lock()
	g := h.byID[id]
	if g == nil {
		h.mu.Unlock()
		return
	}
	delete(h.byID, id)
	delete(h.byAddr, g.dev.Addr())
	closing := g.removeLocked()
	h.mu.Unlock()
	closing()
}

// Close revokes every device.
func (h *Hub) Close() {
	h.mu.Lock()
	h.closed = true
	var closing []func()
	for _, g := range h.byID {
		closing = append(closing, g.removeLocked())
	}
	clear(h.byID)
	clear(h.byAddr)
	h.mu.Unlock()
	for _, f := range closing {
		f()
	}
}

// Lookup reports whether addr is the proxy of a device, and whether it is up.
func (h *Hub) Lookup(addr string) (managed, up bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	g := h.byAddr[addr]
	if g == nil {
		return false, false
	}
	return true, g.ln != nil
}

// Status is a snapshot of one device.
type Status struct {
	Connected             bool
	Idle, Active, Pending int
}

// Status returns a device's state.
func (h *Hub) Status(id string) Status {
	h.mu.Lock()
	defer h.mu.Unlock()
	g := h.byID[id]
	if g == nil {
		return Status{}
	}
	return Status{Connected: g.sess != nil, Idle: len(g.idle), Active: len(g.active), Pending: g.pending + g.opening}
}

// Wrap serves the tunnel paths and passes everything else to next.
func (h *Hub) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case ControlPath:
			h.serveControl(w, r)
		case DataPath:
			h.serveData(w, r)
		case MeasurePath:
			h.serveMeasure(w, r)
		default:
			next.ServeHTTP(w, r)
		}
	})
}

func accept(w http.ResponseWriter, r *http.Request, limit int64) (*websocket.Conn, error) {
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return nil, err
	}
	ws.SetReadLimit(limit)
	return ws, nil
}

func cleanVersion(v string) string {
	if len(v) > 32 {
		v = v[:32]
	}
	return strings.Map(func(r rune) rune {
		if r > ' ' && r < 0x7f {
			return r
		}
		return -1
	}, v)
}

// ---- control connections

func (h *Hub) serveControl(w http.ResponseWriter, r *http.Request) {
	select {
	case h.handshakes <- struct{}{}:
	default:
		http.Error(w, "too many handshakes", http.StatusServiceUnavailable)
		return
	}
	released := false
	release := func() {
		if !released {
			released = true
			<-h.handshakes
		}
	}
	defer release()

	ws, err := accept(w, r, controlLimit)
	if err != nil {
		return
	}
	defer func() { _ = ws.CloseNow() }()
	s, err := h.authenticate(r, ws)
	if err != nil {
		h.log.Warn("egress hub: gateway refused", "error", err)
		_ = ws.Close(websocket.StatusPolicyViolation, "refused")
		return
	}
	release()
	defer s.cancel()
	if err := h.start(s); err != nil {
		h.log.Error("egress hub: gateway cannot be served", "device", s.gw.dev.ID, "error", err)
		_ = ws.Close(websocket.StatusTryAgainLater, "unavailable")
		return
	}
	h.log.Info("egress hub: gateway connected", "device", s.gw.dev.ID)
	err = s.run()
	h.lost(s)
	h.log.Warn("egress hub: gateway control connection lost", "device", s.gw.dev.ID, "error", err)
}

func (h *Hub) authenticate(r *http.Request, ws *websocket.Conn) (*session, error) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	nonce := randomToken()
	if err := writeMessage(ctx, ws, message{Type: typeChallenge, Nonce: nonce}); err != nil {
		return nil, err
	}
	m, err := readMessage(ctx, ws)
	if err != nil {
		return nil, err
	}
	if m.Type != typeHello || !deviceID.MatchString(m.Device) {
		return nil, errors.New("malformed hello")
	}
	sig, err := base64.RawURLEncoding.DecodeString(m.Signature)
	if err != nil {
		return nil, errors.New("malformed signature")
	}
	h.mu.Lock()
	g := h.byID[m.Device]
	h.mu.Unlock()
	if g == nil {
		return nil, fmt.Errorf("unknown device %s", m.Device)
	}
	if !ed25519.Verify(g.dev.PublicKey, signedPayload(r.Host, m.Device, nonce), sig) &&
		!ed25519.Verify(g.dev.PublicKey, legacySignedPayload(r.Host, m.Device, nonce), sig) {
		return nil, fmt.Errorf("device %s: bad signature for host %s", m.Device, r.Host)
	}
	s := &session{gw: g, ws: ws, ticket: randomToken(), need: make(chan int, 1), tests: make(chan message), version: cleanVersion(m.Version)}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	if err := writeMessage(ctx, ws, message{Type: typeWelcome, Ticket: s.ticket, Username: g.dev.Username, Password: g.dev.Password}); err != nil {
		s.cancel()
		return nil, err
	}
	return s, nil
}

// start makes s the gateway's session, replacing an earlier one.
func (h *Hub) start(s *session) error {
	h.mu.Lock()
	g := s.gw
	if g.removed {
		h.mu.Unlock()
		return errOffline
	}
	if err := g.openLocked(); err != nil {
		h.mu.Unlock()
		return err
	}
	if g.timer != nil {
		g.timer.Stop()
		g.timer = nil
	}
	old := g.sess
	if old != nil {
		delete(h.tickets, old.ticket)
	}
	stale := g.dropIdleLocked()
	g.sess = s
	h.tickets[s.ticket] = s
	h.releasePendingLocked(g, g.pending)
	g.replenishLocked()
	h.emitLocked(Event{Device: g.dev.ID, Connected: true, Version: s.version})
	h.mu.Unlock()

	if old != nil {
		old.cancel()
	}
	closeAll(stale)
	return nil
}

// lost handles the end of a control connection. Running streams continue.
func (h *Hub) lost(s *session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.tickets, s.ticket)
	g := s.gw
	if g.sess != s {
		return // replaced or revoked
	}
	g.sess = nil
	h.releasePendingLocked(g, g.pending)
	g.scheduleDownLocked(h.cfg.Grace)
	h.emitLocked(Event{Device: g.dev.ID, Version: s.version})
}

func (s *session) run() error {
	errs := make(chan error, 3)
	go func() { // messages from the gateway
		for {
			m, err := readMessage(s.ctx, s.ws)
			if err != nil {
				errs <- err
				return
			}
			if m.Type == typeFailed && m.N > 0 {
				h := s.gw.hub
				h.mu.Lock()
				if s.gw.sess == s {
					h.releasePendingLocked(s.gw, m.N)
					s.gw.replenishLocked()
				}
				h.mu.Unlock()
			}
		}
	}()
	go func() { // requests to the gateway
		for {
			select {
			case n := <-s.need:
				if err := writeMessage(s.ctx, s.ws, message{Type: typeNeed, N: n}); err != nil {
					errs <- err
					return
				}
			case m := <-s.tests:
				if err := writeMessage(s.ctx, s.ws, m); err != nil {
					errs <- err
					return
				}
			case <-s.ctx.Done():
				errs <- s.ctx.Err()
				return
			}
		}
	}()
	go func() {
		t := time.NewTicker(s.gw.hub.cfg.PingInterval)
		defer t.Stop()
		for n := 1; ; n++ {
			select {
			case <-t.C:
			case <-s.ctx.Done():
				return
			}
			if err := s.ping(s.ws); err != nil {
				errs <- fmt.Errorf("ping: %w", err)
				return
			}
			if n%3 == 0 {
				s.gw.pingIdle(s)
			}
			// Room may have come free at another gateway.
			h := s.gw.hub
			h.mu.Lock()
			var old []*dataConn
			if s.gw.sess == s {
				s.gw.replenishLocked()
				old = s.gw.trimLocked()
			}
			h.mu.Unlock()
			closeAll(old)
		}
	}()
	err := <-errs
	s.cancel()
	return err
}

func (s *session) ping(ws *websocket.Conn) error {
	ctx, cancel := context.WithTimeout(s.ctx, s.gw.hub.cfg.PingTimeout)
	defer cancel()
	return ws.Ping(ctx)
}

// pingIdle keeps idle connections open through NAT and drops dead ones.
func (g *gateway) pingIdle(s *session) {
	g.hub.mu.Lock()
	idle := slices.Clone(g.idle)
	g.hub.mu.Unlock()
	for _, d := range idle {
		go func() {
			if err := s.ping(d.ws); err != nil {
				_ = d.ws.CloseNow() // its reader removes it
			}
		}()
	}
}

// ---- data connections

func (h *Hub) serveData(w http.ResponseWriter, r *http.Request) {
	ticket, ok := strings.CutPrefix(r.Header.Get("Authorization"), ticketScheme)
	h.mu.Lock()
	s := h.tickets[ticket]
	if !ok || s == nil || s.gw.sess != s {
		h.mu.Unlock()
		http.Error(w, "invalid ticket", http.StatusUnauthorized)
		return
	}
	g := s.gw
	if g.pending == 0 { // only what the hub asked for, which bounds the count
		h.mu.Unlock()
		http.Error(w, "not asked for", http.StatusTooManyRequests)
		return
	}
	g.pending-- // keeps its place in h.total
	g.opening++
	h.mu.Unlock()

	ws, err := accept(w, r, dataReadLimit)
	if err != nil {
		h.mu.Lock()
		g.opening--
		h.total--
		g.replenishLocked()
		h.mu.Unlock()
		return
	}
	d := &dataConn{ws: ws, conn: newWSConn(ws), first: make(chan firstRead, 1)}
	h.mu.Lock()
	g.opening--
	if g.sess != s {
		h.total--
		h.mu.Unlock()
		_ = ws.CloseNow()
		return
	}
	g.handOutLocked(d)
	h.mu.Unlock()

	// The first read is made while idle, so that pings are answered and a dead
	// connection is noticed.
	buf := make([]byte, chunkSize)
	n, err := d.conn.Read(buf)
	h.mu.Lock()
	if i := slices.Index(g.idle, d); i >= 0 {
		// Broken while idle, or the gateway spoke first.
		g.idle = slices.Delete(g.idle, i, i+1)
		h.total--
		g.replenishLocked()
		h.mu.Unlock()
		_ = ws.CloseNow()
		return
	}
	h.mu.Unlock()
	d.first <- firstRead{buf[:n], err}
}

// handOutLocked gives d to a waiting call, or makes it idle.
func (g *gateway) handOutLocked(d *dataConn) {
	if len(g.waiters) > 0 {
		w := g.waiters[0]
		g.waiters = g.waiters[1:]
		g.active[d] = struct{}{}
		w <- d // buffered
	} else {
		g.idle = append(g.idle, d)
	}
	g.replenishLocked()
}

// idleTarget grows the pool with the load: on a busy uplink a new connection takes
// seconds to open, so it must be opened before it is needed.
func (g *gateway) idleTarget() int {
	return max(g.hub.cfg.MinIdle, min(len(g.active)/2, g.hub.cfg.MaxIdle))
}

// trimLocked removes the oldest idle connections above the target.
func (g *gateway) trimLocked() []*dataConn {
	n := len(g.idle) - g.idleTarget()
	if n <= 0 {
		return nil
	}
	old := slices.Clone(g.idle[:n])
	g.idle = slices.Delete(g.idle, 0, n)
	g.hub.total -= n
	return old
}

// replenishLocked asks for connections: one per waiting call plus the idle pool.
func (g *gateway) replenishLocked() {
	if g.sess == nil || g.removed {
		return
	}
	n := g.idleTarget() + len(g.waiters) - len(g.idle) - g.pending - g.opening
	n = min(n, g.dev.MaxConns-len(g.idle)-len(g.active)-g.pending-g.opening, g.hub.cfg.MaxTotalConns-g.hub.total)
	if n <= 0 {
		return
	}
	g.pending += n
	g.hub.total += n
	select { // merge with a request not yet sent; only this function sends
	case m := <-g.sess.need:
		n += m
	default:
	}
	g.sess.need <- n
}

func (h *Hub) releasePendingLocked(g *gateway, n int) {
	n = min(n, g.pending)
	g.pending -= n
	h.total -= n
}

func (g *gateway) acquire(ctx context.Context) (*dataConn, error) {
	h := g.hub
	ctx, cancel := context.WithTimeout(ctx, h.cfg.AcquireTimeout)
	defer cancel()
	h.mu.Lock()
	if g.removed || g.ln == nil {
		h.mu.Unlock()
		return nil, errOffline
	}
	if n := len(g.idle); n > 0 {
		d := g.idle[n-1] // the newest is the least likely to be stale
		g.idle = g.idle[:n-1]
		g.active[d] = struct{}{}
		g.replenishLocked()
		h.mu.Unlock()
		return d, nil
	}
	w := make(chan *dataConn, 1)
	g.waiters = append(g.waiters, w)
	g.replenishLocked()
	h.mu.Unlock()

	select {
	case d := <-w:
		if d == nil {
			return nil, errOffline
		}
		return d, nil
	case <-ctx.Done():
	}
	h.mu.Lock()
	if i := slices.Index(g.waiters, w); i >= 0 {
		g.waiters = slices.Delete(g.waiters, i, i+1)
	}
	h.mu.Unlock()
	select { // handed over at the last moment
	case d := <-w:
		if d != nil {
			g.release(d)
		}
	default:
	}
	return nil, errBusy
}

// release ends the use of d.
func (g *gateway) release(d *dataConn) {
	_ = d.ws.CloseNow()
	d.conn.cancel()
	h := g.hub
	h.mu.Lock()
	if _, ok := g.active[d]; ok {
		delete(g.active, d)
		h.total--
		g.replenishLocked()
	}
	h.mu.Unlock()
}

// ---- up and down

func (g *gateway) openLocked() error {
	if g.ln != nil {
		return nil
	}
	ln, err := net.Listen("tcp", g.dev.Addr())
	if err != nil {
		return err
	}
	g.ln = ln
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go g.serveProxy(c)
		}
	}()
	return nil
}

func (g *gateway) scheduleDownLocked(after time.Duration) {
	var t *time.Timer
	t = time.AfterFunc(after, func() {
		g.hub.mu.Lock()
		if g.timer != t || g.sess != nil || g.removed {
			g.hub.mu.Unlock()
			return
		}
		stale := g.downLocked()
		g.hub.mu.Unlock()
		closeAll(stale)
		g.hub.log.Warn("egress hub: gateway is down", "device", g.dev.ID)
	})
	g.timer = t
}

// downLocked closes the proxy port. Running streams continue.
func (g *gateway) downLocked() []*dataConn {
	if g.ln != nil {
		_ = g.ln.Close()
		g.ln = nil
	}
	for _, w := range g.waiters {
		w <- nil
	}
	g.waiters = nil
	return g.dropIdleLocked()
}

func (g *gateway) dropIdleLocked() []*dataConn {
	idle := g.idle
	g.idle = nil
	g.hub.total -= len(idle)
	return idle
}

func (g *gateway) removeLocked() func() {
	g.removed = true
	if g.timer != nil {
		g.timer.Stop()
	}
	closing := g.downLocked()
	for d := range g.active {
		closing = append(closing, d) // release() keeps the count
	}
	g.hub.releasePendingLocked(g, g.pending)
	s := g.sess
	g.sess = nil
	if s != nil {
		delete(g.hub.tickets, s.ticket)
	}
	return func() {
		if s != nil {
			s.cancel()
		}
		closeAll(closing)
	}
}

func closeAll(conns []*dataConn) {
	for _, d := range conns {
		_ = d.ws.CloseNow()
	}
}

// ---- the loopback proxy

const maxHead = 16 << 10

// readHead reads one request head. Nothing may follow it: a CONNECT client waits
// for the answer.
func readHead(c net.Conn) ([]byte, error) {
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	buf := make([]byte, 0, 2048)
	for !bytes.HasSuffix(buf, []byte("\r\n\r\n")) {
		if len(buf) >= maxHead {
			return nil, errors.New("request head too large")
		}
		chunk := make([]byte, min(2048, maxHead-len(buf)))
		n, err := c.Read(chunk)
		buf = append(buf, chunk[:n]...)
		if err != nil {
			return nil, err
		}
	}
	return buf, c.SetReadDeadline(time.Time{})
}

func (g *gateway) serveProxy(client net.Conn) {
	defer func() { _ = client.Close() }()
	head, err := readHead(client)
	if err != nil {
		return
	}
	if !bytes.HasPrefix(head, []byte("CONNECT ")) {
		_, _ = io.WriteString(client, "HTTP/1.1 405 Method Not Allowed\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	d, answer, err := g.connect(head)
	if err != nil {
		g.logFailure(err)
		return // the caller sees EOF, which is not a lasting failure
	}
	defer g.release(d)
	if _, err := client.Write(answer); err != nil {
		return
	}
	done := make(chan struct{})
	go func() { // caller -> gateway
		defer close(done)
		_, _ = io.CopyBuffer(onlyWriter{d.conn}, client, make([]byte, chunkSize))
		_ = d.ws.CloseNow()
	}()
	_, _ = io.CopyBuffer(onlyWriter{client}, d.conn, make([]byte, chunkSize))
	_ = client.Close()
	<-done
}

// logFailure writes at most one line per second and gateway.
func (g *gateway) logFailure(err error) {
	g.hub.mu.Lock()
	g.failures++
	n := g.failures
	if time.Since(g.lastLog) < time.Second {
		g.hub.mu.Unlock()
		return
	}
	g.lastLog, g.failures = time.Now(), 0
	g.hub.mu.Unlock()
	g.hub.log.Warn("egress hub: calls failed before reaching the gateway", "device", g.dev.ID, "count", n, "error", err)
}

// onlyWriter hides ReadFrom, so that CopyBuffer uses its buffer.
type onlyWriter struct{ io.Writer }

// connect sends the CONNECT request and returns the first bytes of the answer. It
// tries twice: a pooled connection may have died, and until the gateway answers
// nothing has been sent to the provider.
func (g *gateway) connect(head []byte) (*dataConn, []byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), g.hub.cfg.AnswerTimeout)
	defer cancel()
	var last error
	for range 2 {
		d, err := g.acquire(ctx)
		if err != nil {
			return nil, nil, errors.Join(err, last)
		}
		if _, err = d.conn.Write(head); err == nil {
			select {
			case f := <-d.first:
				if len(f.data) > 0 {
					return d, f.data, nil
				}
				err = f.err
			case <-ctx.Done():
				g.release(d)
				return nil, nil, ctx.Err()
			}
		}
		g.release(d)
		last = err
	}
	return nil, nil, last
}
