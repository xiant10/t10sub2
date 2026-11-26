package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type config struct {
	hubURL       string // dial out to this hub instead of listening
	device       string
	stateDir     string
	joinToken    string // registers this gateway on its first start
	listen       string
	username     string
	password     string
	tlsCert      string
	tlsKey       string
	allowedHosts []string
	allowedPorts map[string]bool
	dialTimeout  time.Duration
	idleTimeout  time.Duration
	drainTimeout time.Duration
	maxTunnels   int64
	allowPrivate bool // tests only
}

// defaultAllowedHosts are the official endpoints of the providers sub2api knows,
// and the service that shows the exit IP.
const defaultAllowedHosts = "api.anthropic.com,platform.claude.com,claude.ai," +
	"api.openai.com,auth.openai.com,chatgpt.com," +
	"*.googleapis.com," +
	"api.x.ai,*.api.x.ai,auth.x.ai,accounts.x.ai,cli-chat-proxy.grok.com," +
	"api64.ipify.org"

func loadConfig(getenv func(string) string) (config, error) {
	env := func(key, def string) string {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v
		}
		return def
	}
	cfg := config{
		hubURL:       env("EGRESS_HUB_URL", ""),
		device:       env("EGRESS_DEVICE", ""),
		stateDir:     env("EGRESS_STATE_DIR", defaultStateDir),
		joinToken:    env("EGRESS_JOIN_TOKEN", ""),
		listen:       env("EGRESS_LISTEN", ":8443"),
		username:     env("EGRESS_USERNAME", ""),
		password:     env("EGRESS_PASSWORD", ""),
		tlsCert:      env("EGRESS_TLS_CERT", ""),
		tlsKey:       env("EGRESS_TLS_KEY", ""),
		allowedPorts: map[string]bool{"443": true},
		dialTimeout:  10 * time.Second,
		maxTunnels:   4096,
	}
	allowed := ""
	if cfg.hubURL != "" {
		// Built in, so that the hub's operator has no say in it.
		allowed = defaultAllowedHosts
	}
	for _, h := range strings.Split(env("EGRESS_ALLOWED_HOSTS", allowed), ",") {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			if strings.Contains(strings.TrimPrefix(h, "*."), "*") {
				return config{}, fmt.Errorf("invalid EGRESS_ALLOWED_HOSTS entry %q (use a hostname or *.suffix)", h)
			}
			cfg.allowedHosts = append(cfg.allowedHosts, h)
		}
	}
	var err error
	// Must exceed sub2api's response_header_timeout: a model can be silent that long.
	if cfg.idleTimeout, err = time.ParseDuration(env("EGRESS_IDLE_TIMEOUT", "15m")); err != nil {
		return config{}, fmt.Errorf("EGRESS_IDLE_TIMEOUT: %w", err)
	}
	if cfg.drainTimeout, err = time.ParseDuration(env("EGRESS_DRAIN_TIMEOUT", "60s")); err != nil {
		return config{}, fmt.Errorf("EGRESS_DRAIN_TIMEOUT: %w", err)
	}
	switch {
	case cfg.idleTimeout <= 0:
		return config{}, errors.New("EGRESS_IDLE_TIMEOUT must be positive")
	case len(cfg.allowedHosts) == 0:
		return config{}, errors.New("EGRESS_ALLOWED_HOSTS is required")
	case cfg.hubURL != "":
		// The device may also come from an earlier enrolment or EGRESS_JOIN_TOKEN.
	case cfg.username == "" || cfg.password == "":
		return config{}, errors.New("EGRESS_USERNAME and EGRESS_PASSWORD are required")
	case len(cfg.password) < 24:
		return config{}, errors.New("EGRESS_PASSWORD must be at least 24 characters")
	case (cfg.tlsCert == "") != (cfg.tlsKey == ""):
		return config{}, errors.New("set both EGRESS_TLS_CERT and EGRESS_TLS_KEY, or neither")
	case cfg.tlsCert == "" && env("EGRESS_ALLOW_PLAINTEXT", "") != "true":
		return config{}, errors.New("no TLS certificate: the gateway password would be sent in the clear; set EGRESS_ALLOW_PLAINTEXT=true only on a private network (WireGuard, Tailscale, SSH tunnel)")
	}
	return cfg, nil
}

type gateway struct {
	cfg      config
	log      *slog.Logger
	authHash atomic.Pointer[[32]byte]
	dialer   *net.Dialer
	active   atomic.Int64
	tunnels  sync.WaitGroup
}

func newGateway(cfg config, log *slog.Logger) *gateway {
	g := &gateway{cfg: cfg, log: log}
	if cfg.hubURL == "" {
		g.setCredentials(cfg.username, cfg.password)
	}
	g.dialer = &net.Dialer{Timeout: cfg.dialTimeout, KeepAlive: 30 * time.Second}
	if !cfg.allowPrivate {
		// Runs on the resolved address, so DNS rebinding cannot reach this network.
		g.dialer.Control = func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil {
				return err
			}
			if !isPublic(ap.Addr()) {
				return errors.New("destination resolves to a non-public address")
			}
			return nil
		}
	}
	return g
}

func (g *gateway) setCredentials(username, password string) {
	h := sha256.Sum256([]byte(username + ":" + password))
	g.authHash.Store(&h)
}

func newServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}},
		// CONNECT needs a hijackable HTTP/1.1 connection.
		TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){},
	}
}

var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // CGNAT, Tailscale
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"), // NAT64
}

func isPublic(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsGlobalUnicast() || a.IsPrivate() {
		return false
	}
	for _, p := range nonPublic {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

func (g *gateway) hostAllowed(host string) bool {
	for _, entry := range g.cfg.allowedHosts {
		if suffix, ok := strings.CutPrefix(entry, "*."); ok {
			if strings.HasSuffix(host, "."+suffix) {
				return true
			}
		} else if host == entry {
			return true
		}
	}
	return false
}

func (g *gateway) authorized(r *http.Request) bool {
	scheme, value, ok := strings.Cut(r.Header.Get("Proxy-Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Basic") {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(value))
	if err != nil {
		return false
	}
	want := g.authHash.Load()
	if want == nil {
		return false
	}
	got := sha256.Sum256(raw)
	return subtle.ConstantTimeCompare(got[:], want[:]) == 1
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Host == "" && r.URL.Path == "/healthz" {
		_, _ = io.WriteString(w, "ok\n")
		return
	}
	if r.Method != http.MethodConnect {
		http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
		return
	}
	upstream, done, status, msg := g.open(r.Context(), r)
	if status != http.StatusOK {
		if status == http.StatusProxyAuthRequired {
			w.Header().Set("Proxy-Authenticate", proxyAuthenticate)
		}
		http.Error(w, msg, status)
		return
	}
	defer done()

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
		return
	}
	client, rw, err := hijacker.Hijack()
	if err != nil {
		g.log.Warn("hijack failed", "error", err)
		return
	}
	defer func() { _ = client.Close() }()
	_ = client.SetDeadline(time.Time{})
	g.tunnel(client, rw.Reader, upstream, r.Host)
}

const proxyAuthenticate = `Basic realm="egress"`

// open checks a CONNECT request and dials its target. On success the caller must
// call done, which closes the connection.
func (g *gateway) open(ctx context.Context, r *http.Request) (upstream net.Conn, done func(), status int, msg string) {
	if !g.authorized(r) {
		g.log.Warn("unauthorized", "remote", r.RemoteAddr)
		return nil, nil, http.StatusProxyAuthRequired, "proxy authentication required"
	}
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		return nil, nil, http.StatusBadRequest, "bad target"
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if !g.cfg.allowedPorts[port] || !g.hostAllowed(host) {
		g.log.Warn("destination denied", "host", host, "port", port)
		return nil, nil, http.StatusForbidden, "destination not allowed"
	}
	if g.active.Add(1) > g.cfg.maxTunnels {
		g.active.Add(-1)
		return nil, nil, http.StatusServiceUnavailable, "too many tunnels"
	}
	g.tunnels.Add(1)
	release := func() {
		g.active.Add(-1)
		g.tunnels.Done()
	}
	dialCtx, cancel := context.WithTimeout(ctx, g.cfg.dialTimeout)
	defer cancel()
	upstream, err = g.dialer.DialContext(dialCtx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		release()
		g.log.Warn("dial failed", "host", host, "error", err)
		return nil, nil, http.StatusBadGateway, "upstream dial failed"
	}
	return upstream, func() {
		_ = upstream.Close()
		release()
	}, http.StatusOK, ""
}

// tunnel answers the CONNECT request and copies until both sides finish.
func (g *gateway) tunnel(client net.Conn, clientReader *bufio.Reader, upstream net.Conn, target string) {
	start := time.Now()
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	up, down := g.pipe(client, clientReader, upstream)
	g.log.Info("tunnel closed", "host", target, "ms", time.Since(start).Milliseconds(), "bytes_up", up, "bytes_down", down)
}

// serveConn handles one CONNECT request on a connection from the hub. net/http
// cannot: hijacking needs read deadlines, which a WebSocket does not have.
func (g *gateway) serveConn(client net.Conn) {
	defer func() { _ = client.Close() }()
	slow := time.AfterFunc(10*time.Second, func() { _ = client.Close() })
	br := bufio.NewReader(client)
	r, err := http.ReadRequest(br)
	slow.Stop()
	if err != nil {
		return
	}
	status, msg := http.StatusMethodNotAllowed, "CONNECT only"
	var upstream net.Conn
	var done func()
	if r.Method == http.MethodConnect {
		upstream, done, status, msg = g.open(context.Background(), r)
	}
	if status != http.StatusOK {
		header := ""
		if status == http.StatusProxyAuthRequired {
			header = "Proxy-Authenticate: " + proxyAuthenticate + "\r\n"
		}
		_, _ = fmt.Fprintf(client, "HTTP/1.1 %d %s\r\n%sConnection: close\r\nContent-Length: %d\r\n\r\n%s", status, http.StatusText(status), header, len(msg), msg)
		return
	}
	defer done()
	g.tunnel(client, br, upstream, r.Host)
}

// pipe copies both ways until both sides finish. The idle timer is shared: a
// long response keeps the silent request direction alive, and vice versa.
func (g *gateway) pipe(client net.Conn, clientReader *bufio.Reader, upstream net.Conn) (up, down int64) {
	var idle *time.Timer
	idle = time.AfterFunc(g.cfg.idleTimeout, func() {
		_ = client.Close()
		_ = upstream.Close()
	})
	defer idle.Stop()
	touch := func() { idle.Reset(g.cfg.idleTimeout) }

	var wg sync.WaitGroup
	wg.Go(func() { up = copyHalf(upstream, clientReader, touch) })
	wg.Go(func() { down = copyHalf(client, upstream, touch) })
	wg.Wait()
	return up, down
}

// copyHalf copies until EOF and then half-closes dst. On an error it closes dst
// fully so the opposite direction stops too.
func copyHalf(dst net.Conn, src io.Reader, touch func()) int64 {
	var total int64
	buf := make([]byte, 32<<10)
	for {
		n, readErr := src.Read(buf)
		if n > 0 {
			touch()
			w, writeErr := dst.Write(buf[:n])
			total += int64(w)
			if writeErr != nil {
				_ = dst.Close()
				if c, ok := src.(io.Closer); ok {
					_ = c.Close()
				}
				return total
			}
		}
		if readErr != nil {
			if cw, ok := dst.(interface{ CloseWrite() error }); ok && errors.Is(readErr, io.EOF) {
				_ = cw.CloseWrite()
			} else {
				_ = dst.Close()
			}
			return total
		}
	}
}

func (g *gateway) drain(timeout time.Duration) {
	done := make(chan struct{})
	go func() { g.tunnels.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(timeout):
		g.log.Warn("drain timeout; closing remaining tunnels", "active", g.active.Load())
	}
}
