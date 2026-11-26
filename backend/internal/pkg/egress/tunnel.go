package egress

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/util/urlvalidator"
)

// ConnectTimeout bounds the wait for a proxy's CONNECT response. A reverse tunnel
// such as rathole accepts connections while its far end is dead, so a dial
// timeout alone never fires. It must exceed the egress gateway's own 10s dial
// timeout. It is a variable for tests only.
var ConnectTimeout = 15 * time.Second

// tunnelCooldown is how long a failed tunnel is skipped before one call retries it.
const tunnelCooldown = 5 * time.Second

// TunnelError marks a tunnel that could not be reached or did not answer CONNECT.
// Nothing was sent to the provider.
type TunnelError struct {
	Proxy string // host:port
	Err   error
}

func (e *TunnelError) Error() string {
	return fmt.Sprintf("egress tunnel %s unavailable: %v", e.Proxy, e.Err)
}
func (e *TunnelError) Unwrap() error { return e.Err }

// IsTunnelError reports whether err means a tunnel is down.
func IsTunnelError(err error) bool {
	var target *TunnelError
	return errors.As(err, &target)
}

var (
	errCoolingDown = errors.New("failed moments ago, not retried yet")
	errOffline     = errors.New("gateway is offline")
)

// managedLookup reports whether host:port is a gateway of the tunnel hub, and
// whether that gateway is up.
var managedLookup atomic.Pointer[func(hostport string) (managed, up bool)]

// SetManaged installs the lookup of the tunnel hub; nil removes it. The hub knows
// whether a gateway is up, so one failed connection says nothing about it.
func SetManaged(lookup func(hostport string) (managed, up bool)) {
	if lookup == nil {
		managedLookup.Store(nil)
		return
	}
	managedLookup.Store(&lookup)
}

func managed(proxyURL *url.URL) (isManaged, up bool) {
	lookup := managedLookup.Load()
	if lookup == nil || proxyURL == nil || !strings.EqualFold(proxyURL.Scheme, "http") {
		return false, false
	}
	return (*lookup)(proxyURL.Host)
}

// IsManaged reports whether proxyURL is a gateway of the tunnel hub.
func IsManaged(proxyURL *url.URL) bool {
	is, _ := managed(proxyURL)
	return is
}

// managedResult classifies a failure on a hub gateway: only a gateway that is
// down makes it a TunnelError.
func managedResult(ctx context.Context, proxyURL *url.URL, err error) error {
	if err == nil || ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, net.ErrClosed) {
		return err
	}
	// Refused means the hub closed the port between the check and the dial.
	if is, up := managed(proxyURL); (is && !up) || errors.Is(err, syscall.ECONNREFUSED) {
		return &TunnelError{Proxy: proxyURL.Host, Err: err}
	}
	return fmt.Errorf("egress gateway %s: connection failed: %w", proxyURL.Host, err)
}

// IsTunnel reports whether proxyURL is one of our own tunnels: a hub gateway, the
// default gateway, or a proxy on this host or its private network (the local end of a
// reverse tunnel). Other proxies keep their existing failure handling.
func IsTunnel(proxyURL *url.URL) bool {
	if IsManaged(proxyURL) {
		return true
	}
	s := current.Load()
	if s == nil || proxyURL == nil {
		return false
	}
	switch strings.ToLower(proxyURL.Scheme) {
	case "http", "https":
	default:
		return false
	}
	host := strings.ToLower(proxyURL.Hostname())
	return proxyURL.Host == s.gatewayHost ||
		urlvalidator.IsBlockedHost(host) ||
		strings.HasSuffix(host, ".internal") || // host.docker.internal
		!strings.ContainsAny(host, ".:") // container or LAN name
}

type dialFunc = func(ctx context.Context, network, addr string) (net.Conn, error)

// DialContext wraps dial, which must connect to proxyURL, so that CONNECT is
// bounded by ConnectTimeout. If the proxy is one of our tunnels, failures become
// TunnelError and the tunnel is skipped for tunnelCooldown.
func DialContext(proxyURL *url.URL, dial dialFunc) dialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if is, up := managed(proxyURL); is {
			if !up {
				return nil, &TunnelError{Proxy: proxyURL.Host, Err: errOffline}
			}
			conn, err := dial(ctx, network, addr)
			if err != nil {
				return nil, managedResult(ctx, proxyURL, err)
			}
			return &connectConn{Conn: conn, result: func(err error) error {
				return managedResult(ctx, proxyURL, err)
			}}, nil
		}
		var b *breaker
		if IsTunnel(proxyURL) {
			b = breakerFor(proxyURL.Host)
			if !b.allow(time.Now()) {
				return nil, &TunnelError{Proxy: proxyURL.Host, Err: errCoolingDown}
			}
		}
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, b.result(ctx, proxyURL.Host, err)
		}
		return &connectConn{Conn: conn, result: func(err error) error {
			return b.result(ctx, proxyURL.Host, err)
		}}, nil
	}
}

const (
	connIdle int32 = iota
	connWaiting
	connDone
)

// connectConn times out the first read after a CONNECT request, then gets out of
// the way. A connection that starts with anything else is passed through.
type connectConn struct {
	net.Conn
	state  atomic.Int32
	result func(error) error
}

func (c *connectConn) Write(p []byte) (int, error) {
	if c.state.Load() == connIdle {
		if bytes.HasPrefix(p, []byte("CONNECT ")) {
			if err := c.SetReadDeadline(time.Now().Add(ConnectTimeout)); err != nil {
				return 0, err
			}
			c.state.Store(connWaiting)
		} else {
			c.state.Store(connDone)
			_ = c.result(nil)
		}
	}
	return c.Conn.Write(p)
}

func (c *connectConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if c.state.Load() != connWaiting || (n == 0 && err == nil) {
		return n, err
	}
	c.state.Store(connDone)
	if n > 0 {
		_ = c.result(nil)
		if derr := c.SetReadDeadline(time.Time{}); derr != nil && err == nil {
			err = derr
		}
		return n, err
	}
	return 0, c.result(err)
}

// breaker skips a tunnel after a failure, then lets one call at a time probe it.
type breaker struct {
	mu    sync.Mutex
	until time.Time // zero = healthy
}

var breakers sync.Map // host:port -> *breaker

func breakerFor(host string) *breaker {
	v, _ := breakers.LoadOrStore(host, &breaker{})
	b, _ := v.(*breaker)
	return b
}

func (b *breaker) allow(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.until.IsZero() {
		return true
	}
	if now.Before(b.until) {
		return false
	}
	b.until = now.Add(ConnectTimeout + tunnelCooldown) // this call is the probe
	return true
}

// result records an attempt. A nil breaker (ordinary proxy) returns err as is.
func (b *breaker) result(ctx context.Context, host string, err error) error {
	if b == nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case err == nil:
		b.until = time.Time{}
		return nil
	case ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, net.ErrClosed):
		// The caller gave up: says nothing about the tunnel. Free a probe slot.
		if !b.until.IsZero() {
			b.until = time.Now()
		}
		return err
	default:
		b.until = time.Now().Add(tunnelCooldown)
		return &TunnelError{Proxy: host, Err: err}
	}
}
