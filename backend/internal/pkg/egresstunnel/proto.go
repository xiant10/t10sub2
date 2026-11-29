// Package egresstunnel carries provider connections from t10sub2 to egress
// gateways that dial out to it, so a gateway needs no inbound port.
//
// A gateway holds one control WebSocket and a pool of idle data WebSockets. The
// hub (in t10sub2) exposes each gateway as an HTTP proxy on a loopback port and
// uses one data WebSocket per proxied connection. See
// openspec/changes/add-user-egress-gateways/design.md.
package egresstunnel

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const (
	ControlPath = "/api/v1/egress/control"
	DataPath    = "/api/v1/egress/data"
	MeasurePath = "/api/v1/egress/measure"
	EnrollPath  = "/api/v1/egress/enroll"

	ticketScheme = "Egress "

	// Data messages are written in chunks of at most this size.
	chunkSize     = 32 << 10
	dataReadLimit = 64 << 10
	controlLimit  = 16 << 10
	writeTimeout  = 2 * time.Minute
)

const (
	typeChallenge = "challenge" // hub -> gateway: Nonce
	typeHello     = "hello"     // gateway -> hub: Device, Signature, Version
	typeWelcome   = "welcome"   // hub -> gateway: Ticket, Username, Password
	typeNeed      = "need"      // hub -> gateway: N data connections wanted
	typeFailed    = "failed"    // gateway -> hub: N wanted connections could not be opened
	typeMeasure   = "measure"   // hub -> gateway: Ticket, N upload connections
)

type message struct {
	Type      string `json:"type"`
	Nonce     string `json:"nonce,omitempty"`
	Device    string `json:"device,omitempty"`
	Signature string `json:"signature,omitempty"`
	Version   string `json:"version,omitempty"`
	Ticket    string `json:"ticket,omitempty"`
	Username  string `json:"username,omitempty"`
	Password  string `json:"password,omitempty"`
	N         int    `json:"n,omitempty"`
}

func readMessage(ctx context.Context, ws *websocket.Conn) (message, error) {
	var m message
	_, raw, err := ws.Read(ctx)
	if err != nil {
		return m, err
	}
	return m, json.Unmarshal(raw, &m)
}

func writeMessage(ctx context.Context, ws *websocket.Conn, m message) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return ws.Write(ctx, websocket.MessageText, raw)
}

// signedPayload is what a device signs. The host stops another server from
// relaying this hub's challenge.
func signedPayload(host, device, nonce string) []byte {
	return []byte("t10sub2-egress-control-v1\n" + strings.ToLower(host) + "\n" + device + "\n" + nonce)
}

// legacySignedPayload is accepted by the hub for gateways built before the
// sub2api -> t10sub2 rebrand.
func legacySignedPayload(host, device, nonce string) []byte {
	return []byte("sub2api-egress-control-v1\n" + strings.ToLower(host) + "\n" + device + "\n" + nonce)
}

func randomToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails
	return base64.RawURLEncoding.EncodeToString(b)
}

// EncodeKey returns the text form of a public key.
func EncodeKey(k ed25519.PublicKey) string { return base64.RawURLEncoding.EncodeToString(k) }

// Device is one gateway as the hub knows it.
type Device struct {
	ID        string
	PublicKey ed25519.PublicKey
	Port      int // loopback port of its HTTP proxy
	Username  string
	Password  string
	MaxConns  int // 0 = default
}

// ValidKey reports whether s is an encoded public key.
func ValidKey(s string) bool {
	_, err := DecodeKey(s)
	return err == nil
}

// DecodeKey reads the text form of a public key.
func DecodeKey(s string) (ed25519.PublicKey, error) {
	key, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, errors.New("invalid public key")
	}
	return key, nil
}

var deviceID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// Username is the proxy user name of every gateway.
const Username = "t10sub2"

// ParseDevice reads "id:port:public-key:password".
func ParseDevice(raw string) (Device, error) {
	parts := strings.SplitN(strings.TrimSpace(raw), ":", 4)
	if len(parts) != 4 {
		return Device{}, errors.New("egress hub device must be id:port:public-key:password")
	}
	d := Device{ID: parts[0], Username: Username, Password: parts[3]}
	if !deviceID.MatchString(d.ID) {
		return Device{}, fmt.Errorf("egress hub device id %q is invalid (lower-case letters, digits, dashes)", d.ID)
	}
	port, err := strconv.Atoi(parts[1])
	if err != nil || port < 1024 || port > 65535 {
		return Device{}, fmt.Errorf("egress hub device %s: port must be 1024-65535", d.ID)
	}
	d.Port = port
	if d.PublicKey, err = DecodeKey(parts[2]); err != nil {
		return Device{}, fmt.Errorf("egress hub device %s: %w", d.ID, err)
	}
	if len(d.Password) < 24 {
		return Device{}, fmt.Errorf("egress hub device %s: password must be at least 24 characters", d.ID)
	}
	return d, nil
}

// ParseDevices reads a list and refuses duplicates.
func ParseDevices(raw []string) ([]Device, error) {
	var out []Device
	ids, ports := map[string]bool{}, map[int]bool{}
	for _, r := range raw {
		if strings.TrimSpace(r) == "" {
			continue
		}
		d, err := ParseDevice(r)
		if err != nil {
			return nil, err
		}
		if ids[d.ID] || ports[d.Port] {
			return nil, fmt.Errorf("egress hub device %s: duplicate id or port", d.ID)
		}
		ids[d.ID], ports[d.Port] = true, true
		out = append(out, d)
	}
	return out, nil
}

// wsConn is a data WebSocket as a byte stream. Deadlines are not supported;
// Close ends blocked reads and writes.
type wsConn struct {
	ws     *websocket.Conn
	r      io.Reader
	ctx    context.Context
	cancel context.CancelFunc
	once   sync.Once
	state  atomic.Int32
}

const (
	stateIdle int32 = iota
	stateUsed
	stateClosed
)

// idleAfterLoss is how long a gateway keeps idle connections after losing control.
const idleAfterLoss = 10 * time.Second

func newWSConn(ws *websocket.Conn) *wsConn {
	ctx, cancel := context.WithCancel(context.Background())
	return &wsConn{ws: ws, ctx: ctx, cancel: cancel}
}

// use marks the connection as used, unless it was already closed as idle.
func (c *wsConn) use() bool { return c.state.CompareAndSwap(stateIdle, stateUsed) }

func (c *wsConn) closeIfIdle() {
	if c.state.CompareAndSwap(stateIdle, stateClosed) {
		_ = c.ws.CloseNow()
		c.cancel()
	}
}

// unread puts p back in front of the stream. Call it only between messages or
// before reading on.
func (c *wsConn) unread(p []byte) {
	if c.r == nil {
		c.r = bytes.NewReader(p)
	} else {
		c.r = io.MultiReader(bytes.NewReader(p), c.r)
	}
}

func (c *wsConn) Read(p []byte) (int, error) {
	for {
		if c.r == nil {
			_, r, err := c.ws.Reader(c.ctx)
			if err != nil {
				if websocket.CloseStatus(err) == websocket.StatusNormalClosure {
					return 0, io.EOF
				}
				return 0, err
			}
			c.r = r
		}
		n, err := c.r.Read(p)
		if errors.Is(err, io.EOF) {
			c.r, err = nil, nil
		}
		if n > 0 || err != nil {
			return n, err
		}
	}
}

func (c *wsConn) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		n := min(len(p), chunkSize)
		ctx, cancel := context.WithTimeout(c.ctx, writeTimeout)
		err := c.ws.Write(ctx, websocket.MessageBinary, p[:n])
		cancel()
		if err != nil {
			return total, err
		}
		total += n
		p = p[n:]
	}
	return total, nil
}

// Close says goodbye first, so data already written is not lost to a TCP reset.
func (c *wsConn) Close() error {
	c.once.Do(func() {
		_ = c.ws.Close(websocket.StatusNormalClosure, "")
		c.cancel()
	})
	return nil
}

type wsAddr struct{}

func (wsAddr) Network() string { return "websocket" }
func (wsAddr) String() string  { return "egress-hub" }

func (c *wsConn) LocalAddr() net.Addr              { return wsAddr{} }
func (c *wsConn) RemoteAddr() net.Addr             { return wsAddr{} }
func (c *wsConn) SetDeadline(time.Time) error      { return nil }
func (c *wsConn) SetReadDeadline(time.Time) error  { return nil }
func (c *wsConn) SetWriteDeadline(time.Time) error { return nil }

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	a, err := netip.ParseAddr(host)
	return err == nil && a.Unmap().IsLoopback()
}
