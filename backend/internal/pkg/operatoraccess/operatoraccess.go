// Package operatoraccess decides which admin API calls a user with the operator
// role may make. Operators add and manage their own accounts and proxies; every
// other admin route is refused. Ownership of the resources a call names is
// checked separately, using the references Inspect collects.
package operatoraccess

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
)

const prefix = "/api/v1/admin"

// routes lists the admin routes operators may call, by method and Gin full path
// without the /api/v1/admin prefix. A route missing from here is refused, so new
// admin routes stay admin-only until someone decides otherwise.
var routes = map[string]bool{
	// Accounts.
	"GET /accounts":                                   true,
	"GET /accounts/:id":                               true,
	"POST /accounts":                                  true,
	"PUT /accounts/:id":                               true,
	"DELETE /accounts/:id":                            true,
	"POST /accounts/:id/test":                         true,
	"POST /accounts/:id/recover-state":                true,
	"POST /accounts/:id/refresh":                      true,
	"GET /accounts/:id/stats":                         true,
	"POST /accounts/:id/clear-error":                  true,
	"GET /accounts/:id/usage":                         true,
	"GET /accounts/:id/today-stats":                   true,
	"POST /accounts/usage/batch":                      true,
	"POST /accounts/today-stats/batch":                true,
	"POST /accounts/:id/clear-rate-limit":             true,
	"POST /accounts/:id/reset-quota":                  true,
	"GET /accounts/:id/temp-unschedulable":            true,
	"DELETE /accounts/:id/temp-unschedulable":         true,
	"POST /accounts/:id/schedulable":                  true,
	"GET /accounts/:id/models":                        true,
	"POST /accounts/batch":                            true,
	"POST /accounts/batch-delete":                     true,
	"POST /accounts/batch-clear-error":                true,
	"POST /accounts/batch-refresh":                    true,
	"POST /accounts/bulk-update":                      true,
	"POST /accounts/check-mixed-channel":              true,
	"GET /accounts/antigravity/default-model-mapping": true,
	// Read by the accounts page; the rates come from the operator's own accounts
	// and the probe settings are one site-wide switch.
	"GET /accounts/upstream-billing-rates":          true,
	"GET /accounts/upstream-billing-probe/settings": true,

	// Signing in to providers to create accounts.
	"POST /accounts/generate-auth-url":         true,
	"POST /accounts/generate-setup-token-url":  true,
	"POST /accounts/exchange-code":             true,
	"POST /accounts/exchange-setup-token-code": true,
	"POST /accounts/cookie-auth":               true,
	"POST /accounts/setup-token-cookie-auth":   true,
	"POST /openai/generate-auth-url":           true,
	"POST /openai/exchange-code":               true,
	"POST /openai/refresh-token":               true,
	"POST /openai/create-from-oauth":           true,
	"POST /openai/accounts/:id/refresh":        true,
	"GET /openai/accounts/:id/quota":           true,
	"POST /gemini/oauth/auth-url":              true,
	"POST /gemini/oauth/exchange-code":         true,
	"GET /gemini/oauth/capabilities":           true,
	"POST /antigravity/oauth/auth-url":         true,
	"POST /antigravity/oauth/exchange-code":    true,
	"POST /antigravity/oauth/refresh-token":    true,

	// Groups, to choose where an account serves.
	"GET /groups/all": true,

	// Proxies.
	"GET /proxies":                    true,
	"GET /proxies/all":                true,
	"GET /proxies/:id":                true,
	"POST /proxies":                   true,
	"PUT /proxies/:id":                true,
	"DELETE /proxies/:id":             true,
	"POST /proxies/:id/test":          true,
	"POST /proxies/:id/quality-check": true,
	"GET /proxies/:id/stats":          true,
	"GET /proxies/:id/accounts":       true,
	"POST /proxies/batch-delete":      true,
	"POST /proxies/batch":             true,
}

// RouteAllowed reports whether an operator may call method on the Gin full path.
func RouteAllowed(method, fullPath string) bool {
	rest, ok := strings.CutPrefix(fullPath, prefix)
	if !ok {
		return false
	}
	return routes[method+" "+rest]
}

// Refs are the accounts and proxies a call names. The caller must own them all.
type Refs struct {
	Accounts []int64
	Proxies  []int64
}

// ErrRefused is returned for requests operators may not make whatever they own.
var ErrRefused = errors.New("operator request refused")

// Inspect collects the accounts and proxies a call names, from its path id and
// its JSON body. It refuses bodies that select accounts by filter rather than by
// id, and upstream or proxy addresses on the server's own network.
// resolve looks up a host name; nil skips the lookup.
func Inspect(fullPath, pathID string, body []byte, resolve func(string) ([]net.IP, error)) (Refs, error) {
	var refs Refs
	rest := strings.TrimPrefix(fullPath, prefix)
	onProxies := strings.HasPrefix(rest, "/proxies")
	if pathID != "" {
		id, err := parseID(pathID)
		if err != nil {
			return refs, err
		}
		if onProxies {
			refs.Proxies = append(refs.Proxies, id)
		} else {
			refs.Accounts = append(refs.Accounts, id)
		}
	}
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return refs, nil
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		// What cannot be checked is not passed on.
		return refs, fmt.Errorf("%w: body is not JSON", ErrRefused)
	}
	w := walker{refs: &refs, onProxies: onProxies, resolve: resolve}
	if err := w.walk("", doc); err != nil {
		return refs, err
	}
	return refs, nil
}

type walker struct {
	refs      *Refs
	onProxies bool
	resolve   func(string) ([]net.IP, error)
	// opaque is set inside provider data (credentials, extra), whose keys are the
	// provider's own: an "account_id" there is not one of ours. Only addresses
	// are checked there.
	opaque bool
}

func (w walker) walk(key string, v any) error {
	// encoding/json binds keys to fields case-insensitively, so match them that way.
	key = strings.ToLower(key)
	if key == "credentials" || key == "extra" {
		w.opaque = true
	}
	switch k := key; {
	case k == "allow_direct_egress":
		return fmt.Errorf("%w: only admins may change allow_direct_egress", ErrRefused)
	case w.opaque:
	case k == "proxy_id" || k == "backup_proxy_id":
		return w.ids(v, &w.refs.Proxies)
	case k == "account_id" || k == "account_ids" || k == "parent_account_id":
		return w.ids(v, &w.refs.Accounts)
	case k == "ids":
		if w.onProxies {
			return w.ids(v, &w.refs.Proxies)
		}
		return w.ids(v, &w.refs.Accounts)
	case k == "filters":
		if v != nil {
			return fmt.Errorf("%w: select accounts by id", ErrRefused)
		}
	case k == "host" && w.onProxies:
		if s, ok := v.(string); ok {
			return w.host(s)
		}
	}
	if s, ok := v.(string); ok && strings.HasSuffix(key, "base_url") && strings.TrimSpace(s) != "" {
		u, err := url.Parse(strings.TrimSpace(s))
		if err != nil || u.Hostname() == "" {
			return fmt.Errorf("%w: invalid %s", ErrRefused, key)
		}
		return w.host(u.Hostname())
	}
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			if err := w.walk(k, child); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range t {
			if err := w.walk(key+"[]", child); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w walker) ids(v any, into *[]int64) error {
	switch t := v.(type) {
	case nil:
		return nil
	case json.Number:
		id, err := t.Int64()
		if err != nil {
			return fmt.Errorf("%w: invalid id", ErrRefused)
		}
		if id != 0 {
			*into = append(*into, id)
		}
		return nil
	case string:
		if t == "" {
			return nil
		}
		id, err := parseID(t)
		if err != nil {
			return err
		}
		*into = append(*into, id)
		return nil
	case []any:
		for _, item := range t {
			if err := w.ids(item, into); err != nil {
				return err
			}
		}
		return nil
	}
	return fmt.Errorf("%w: invalid id", ErrRefused)
}

// host refuses loopback, private and link-local addresses, as literals or as
// what a name resolves to, so an operator cannot reach the server's own network.
func (w walker) host(h string) error {
	h = strings.ToLower(strings.Trim(strings.TrimSpace(h), "[]"))
	if h == "" {
		return nil
	}
	if blocked(h) {
		return fmt.Errorf("%w: %s is on a private network", ErrRefused, h)
	}
	if net.ParseIP(h) != nil || w.resolve == nil {
		return nil
	}
	ips, err := w.resolve(h)
	if err != nil {
		// An unresolvable name reaches nothing; the handler reports it if it matters.
		return nil
	}
	for _, ip := range ips {
		if blockedIP(ip) {
			return fmt.Errorf("%w: %s resolves to a private network", ErrRefused, h)
		}
	}
	return nil
}

func blocked(h string) bool {
	if h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".internal") || strings.HasSuffix(h, ".local") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return blockedIP(ip)
	}
	return false
}

func blockedIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast() || isCGNAT(ip)
}

// 100.64.0.0/10 is used by Tailscale and carrier-grade NAT.
func isCGNAT(ip net.IP) bool {
	v4 := ip.To4()
	return v4 != nil && v4[0] == 100 && v4[1]&0xc0 == 64
}

func parseID(s string) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("%w: invalid id", ErrRefused)
	}
	return id, nil
}

// AllowedRoutes lists the routes operators may call, as "METHOD /full/path".
func AllowedRoutes() []string {
	out := make([]string, 0, len(routes))
	for route := range routes {
		method, path, _ := strings.Cut(route, " ")
		out = append(out, method+" "+prefix+path)
	}
	return out
}
