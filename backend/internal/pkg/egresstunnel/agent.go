package egresstunnel

import (
	"context"
	"crypto/ed25519"
	crand "crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// Agent keeps a gateway connected to a hub.
type Agent struct {
	HubURL  string // https://t10sub2.example.com
	Device  string
	Key     ed25519.PrivateKey
	Version string
	// Welcome receives the proxy credentials the hub will use.
	Welcome func(username, password string)
	// Serve handles one proxied connection and closes it. It starts with a
	// complete CONNECT request.
	Serve      func(conn net.Conn)
	Log        *slog.Logger
	HTTPClient *http.Client // optional

	base  *url.URL
	dials chan struct{}
}

const (
	maxDials       = 32
	agentDial      = 10 * time.Second
	agentPing      = 15 * time.Second
	maxBackoff     = 30 * time.Second
	fastBackoff    = 5 * time.Second // below the hub's startup grace
	fastPeriod     = 2 * time.Minute // after losing a session: a restart, usually
	maxNeed        = 4096
	initialBackoff = time.Second
)

func (a *Agent) parseHub() error {
	u, err := url.Parse(strings.TrimSpace(a.HubURL))
	if err != nil {
		return fmt.Errorf("hub URL: %w", err)
	}
	switch {
	case u.Host == "":
		return errors.New("hub URL must look like https://t10sub2.example.com")
	case u.Scheme == "https":
	case u.Scheme == "http" && isLoopback(u.Hostname()):
	default:
		return errors.New("hub URL must be https")
	}
	a.base = u
	return nil
}

func (a *Agent) init() error {
	if err := a.parseHub(); err != nil {
		return err
	}
	if !deviceID.MatchString(a.Device) {
		return fmt.Errorf("invalid device id %q", a.Device)
	}
	if len(a.Key) != ed25519.PrivateKeySize {
		return errors.New("invalid device key")
	}
	if a.Log == nil {
		a.Log = slog.Default()
	}
	a.dials = make(chan struct{}, maxDials)
	return nil
}

// Run stays connected until ctx ends. Connections being served outlive it.
func (a *Agent) Run(ctx context.Context) error {
	if err := a.init(); err != nil {
		return err
	}
	backoff := initialBackoff
	var lastUp time.Time
	for {
		up, err := a.session(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if up {
			backoff, lastUp = initialBackoff, time.Now()
		}
		wait := time.Duration(rand.Int64N(int64(backoff))) + 50*time.Millisecond // full jitter
		a.Log.Warn("hub connection lost", "error", err, "retry_ms", wait.Milliseconds())
		limit := maxBackoff
		if !lastUp.IsZero() && time.Since(lastUp) < fastPeriod {
			limit = fastBackoff
		}
		backoff = min(backoff*2, limit)
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return nil
		}
	}
}

func (a *Agent) dial(ctx context.Context, path string, header http.Header, limit int64) (*websocket.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, agentDial)
	defer cancel()
	ws, resp, err := websocket.Dial(ctx, a.base.JoinPath(path).String(), &websocket.DialOptions{
		HTTPClient: a.HTTPClient, HTTPHeader: header, CompressionMode: websocket.CompressionDisabled,
	})
	if resp != nil && resp.Body != nil && err != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return nil, err
	}
	ws.SetReadLimit(limit)
	return ws, nil
}

// session reports whether the hub accepted the gateway, and why it ended.
func (a *Agent) session(parent context.Context) (up bool, err error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	ws, err := a.dial(ctx, ControlPath, nil, controlLimit)
	if err != nil {
		return false, err
	}
	defer func() { _ = ws.CloseNow() }()

	hctx, hcancel := context.WithTimeout(ctx, agentDial)
	m, err := readMessage(hctx, ws)
	if err == nil && (m.Type != typeChallenge || m.Nonce == "") {
		err = errors.New("unexpected answer from hub")
	}
	if err == nil {
		sig := ed25519.Sign(a.Key, signedPayload(a.base.Host, a.Device, m.Nonce))
		err = writeMessage(hctx, ws, message{Type: typeHello, Device: a.Device, Version: a.Version, Signature: base64.RawURLEncoding.EncodeToString(sig)})
	}
	if err == nil {
		m, err = readMessage(hctx, ws)
	}
	hcancel()
	if err != nil {
		return false, fmt.Errorf("handshake: %w", err)
	}
	if m.Type != typeWelcome || m.Ticket == "" || m.Username == "" || m.Password == "" {
		return false, errors.New("handshake: unexpected answer from hub")
	}
	a.Welcome(m.Username, m.Password)
	a.Log.Info("connected to hub", "hub", a.base.Host)
	header := http.Header{"Authorization": {ticketScheme + m.Ticket}}

	go func() {
		t := time.NewTicker(agentPing)
		defer t.Stop()
		for {
			select {
			case <-t.C:
			case <-ctx.Done():
				return
			}
			pctx, pcancel := context.WithTimeout(ctx, agentDial)
			err := ws.Ping(pctx)
			pcancel()
			if err != nil {
				cancel()
				return
			}
		}
	}()
	for {
		m, err := readMessage(ctx, ws)
		if err != nil {
			return true, err
		}
		if m.Type == typeMeasure {
			for range min(max(m.N, 0), measureConns) {
				go a.upload(ctx, http.Header{"Authorization": {ticketScheme + m.Ticket}})
			}
			continue
		}
		if m.Type != typeNeed {
			continue
		}
		for range min(max(m.N, 0), maxNeed) {
			go a.data(ctx, ws, header)
		}
	}
}

// data opens one data connection, waits for its first bytes and serves it.
func (a *Agent) data(ctx context.Context, control *websocket.Conn, header http.Header) {
	select {
	case a.dials <- struct{}{}:
	case <-ctx.Done():
		return
	}
	ws, err := a.dial(ctx, DataPath, header, dataReadLimit)
	<-a.dials
	if err != nil {
		a.Log.Warn("data connection failed", "error", err)
		select { // do not let the hub ask again at once
		case <-time.After(500*time.Millisecond + rand.N(500*time.Millisecond)):
		case <-ctx.Done():
			return
		}
		_ = writeMessage(ctx, control, message{Type: typeFailed, N: 1})
		return
	}
	// Not ctx: streams outlive a control connection. Idle ones are closed by the hub.
	conn := newWSConn(ws)
	stop := context.AfterFunc(ctx, func() {
		// Without a control connection nobody will use an idle one for long.
		time.AfterFunc(idleAfterLoss, conn.closeIfIdle)
	})
	defer stop()
	buf := make([]byte, chunkSize)
	n, err := conn.Read(buf)
	if err != nil || !conn.use() {
		_ = conn.Close()
		return
	}
	conn.unread(buf[:n])
	a.Serve(conn)
	_ = conn.Close()
}

// upload sends random bytes until the hub has seen enough.
func (a *Agent) upload(ctx context.Context, header http.Header) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	ws, err := a.dial(ctx, MeasurePath, header, controlLimit)
	if err != nil {
		a.Log.Warn("upload test failed", "error", err)
		return
	}
	defer func() { _ = ws.CloseNow() }()
	closed := ws.CloseRead(ctx)
	chunk := make([]byte, chunkSize)
	_, _ = crand.Read(chunk) // never fails; random so that nothing compresses it
	for sent := 0; sent < measureMax && closed.Err() == nil; sent += len(chunk) {
		if err := ws.Write(closed, websocket.MessageBinary, chunk); err != nil {
			return
		}
	}
}
