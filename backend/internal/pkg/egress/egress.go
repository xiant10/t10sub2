// Package egress holds the process-wide default egress gateway.
//
// When a gateway is configured, provider calls that have no explicit (account)
// proxy are tunnelled through it with HTTP CONNECT. TLS stays end to end between
// t10sub2 and the provider, so the gateway never sees credentials or prompts.
//
// Precedence: explicit proxy > bypass host > gateway > direct (no gateway set).
// There is no direct fallback: if the gateway is down, the call fails. With
// RequireProxy, a call that would go direct is refused instead.
package egress

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync/atomic"

	"github.com/xiant10/t10sub2/internal/pkg/proxyurl"
	"github.com/xiant10/t10sub2/internal/util/urlvalidator"
)

// ErrPlaintextTarget is returned for http:// and ws:// targets. A forward proxy
// would receive such a request in the clear, credentials included.
var ErrPlaintextTarget = errors.New("egress gateway only carries https/wss targets; add the host to gateway.egress.bypass_hosts or set an account proxy")

// ErrProxyRequired is returned when RequireProxy is set and a call has neither an
// account proxy nor a default gateway.
var ErrProxyRequired = errors.New("egress: account has no proxy and gateway.egress.require_proxy is set")

// BlockedProxyURL is a proxy that never works. Resolve returns it when a proxy is
// required. The .invalid TLD never resolves (RFC 2606), so the call fails.
const (
	BlockedProxyURL  = "http://" + BlockedProxyHost + ":1"
	BlockedProxyHost = "egress-proxy-required.invalid"
	BlockedProxyPort = 1
)

// Options are the egress settings.
type Options struct {
	ProxyURL     string   // default gateway; empty = none
	BypassHosts  []string // called directly
	RequireProxy bool     // refuse calls that would otherwise go direct
}

type settings struct {
	gatewayURL   string
	gatewayHost  string
	bypass       []string
	requireProxy bool
}

var current atomic.Pointer[settings]

func parse(opts Options) (*settings, error) {
	trimmed, parsed, err := proxyurl.Parse(opts.ProxyURL)
	if err != nil {
		return nil, err
	}
	if parsed == nil && !opts.RequireProxy {
		return nil, nil
	}
	s := &settings{requireProxy: opts.RequireProxy}
	if parsed != nil {
		switch strings.ToLower(parsed.Scheme) {
		case "http", "https":
		default:
			return nil, fmt.Errorf("unsupported egress gateway scheme %q (allowed: http, https)", parsed.Scheme)
		}
		if parsed.Port() == "" {
			return nil, errors.New("egress gateway URL must include a port")
		}
		s.gatewayURL, s.gatewayHost = trimmed, parsed.Host
	}
	for _, raw := range opts.BypassHosts {
		entry := strings.ToLower(strings.TrimSpace(raw))
		if entry == "" {
			continue
		}
		if strings.ContainsAny(entry, "/:") || strings.Contains(strings.TrimPrefix(entry, "*."), "*") {
			return nil, fmt.Errorf("invalid egress bypass host %q (use a hostname or *.suffix)", raw)
		}
		s.bypass = append(s.bypass, entry)
	}
	return s, nil
}

// Validate checks settings without applying them.
func Validate(opts Options) error {
	_, err := parse(opts)
	return err
}

// Configure applies the settings; the zero Options disables egress routing. Call
// it once at startup, before any provider client is built.
func Configure(opts Options) error {
	s, err := parse(opts)
	if err != nil {
		return err
	}
	current.Store(s)
	return nil
}

// Enabled reports whether any egress routing is configured.
func Enabled() bool { return current.Load() != nil }

// RequireProxyEnabled reports whether global require_proxy is active with no
// default gateway URL configured.
func RequireProxyEnabled() bool {
	s := current.Load()
	return s != nil && s.requireProxy && s.gatewayURL == ""
}

// DefaultGatewayConfigured reports whether a process-wide default egress gateway
// URL is configured.
func DefaultGatewayConfigured() bool {
	s := current.Load()
	return s != nil && s.gatewayURL != ""
}

// Display returns the default gateway's address without credentials, or "".
func Display() string {
	s := current.Load()
	if s == nil || s.gatewayURL == "" {
		return ""
	}
	u, err := url.Parse(s.gatewayURL)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// Resolve returns the proxy for a client that only talks to fixed, public https
// provider endpoints (OAuth, usage and quota APIs).
func Resolve(explicitProxy string) string {
	if strings.TrimSpace(explicitProxy) != "" {
		return explicitProxy
	}
	s := current.Load()
	switch {
	case s == nil:
		return ""
	case s.gatewayURL == "":
		return BlockedProxyURL
	default:
		return s.gatewayURL
	}
}

// ProxyForURL returns the proxy for one request, honouring the bypass list.
// Loopback and private literal addresses always bypass the gateway.
func ProxyForURL(explicitProxy string, target *url.URL) (string, error) {
	if strings.TrimSpace(explicitProxy) != "" {
		return explicitProxy, nil
	}
	s := current.Load()
	if s == nil {
		return "", nil
	}
	if target == nil {
		return "", errors.New("egress: target url is nil")
	}
	host := strings.ToLower(strings.TrimSuffix(target.Hostname(), "."))
	if urlvalidator.IsBlockedHost(host) || s.bypasses(host) {
		return "", nil
	}
	if s.gatewayURL == "" {
		return "", ErrProxyRequired
	}
	switch strings.ToLower(target.Scheme) {
	case "https", "wss":
		return s.gatewayURL, nil
	default:
		return "", ErrPlaintextTarget
	}
}

func (s *settings) bypasses(host string) bool {
	for _, entry := range s.bypass {
		if suffix, ok := strings.CutPrefix(entry, "*."); ok {
			if host == suffix || strings.HasSuffix(host, "."+suffix) {
				return true
			}
		} else if host == entry {
			return true
		}
	}
	return false
}

// GatewayError marks a transport failure on a call routed by the default
// gateway. The gateway is shared, so such a failure must not be blamed on the
// account that happened to be using it.
type GatewayError struct{ Err error }

func (e *GatewayError) Error() string { return e.Err.Error() }
func (e *GatewayError) Unwrap() error { return e.Err }

// IsGatewayError reports whether err came from a call routed by the gateway.
func IsGatewayError(err error) bool {
	var target *GatewayError
	return errors.As(err, &target)
}
