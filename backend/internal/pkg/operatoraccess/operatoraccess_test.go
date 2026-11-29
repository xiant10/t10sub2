package operatoraccess

import (
	"errors"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRouteAllowed(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		want         bool
	}{
		{"GET", "/api/v1/admin/accounts", true},
		{"PUT", "/api/v1/admin/accounts/:id", true},
		{"DELETE", "/api/v1/admin/proxies/:id", true},
		{"POST", "/api/v1/admin/accounts/exchange-setup-token-code", true},
		{"GET", "/api/v1/admin/groups/all", true},
		{"POST", "/api/v1/admin/groups", false},
		{"GET", "/api/v1/admin/users", false},
		{"POST", "/api/v1/admin/users/:id/balance", false},
		{"GET", "/api/v1/admin/accounts/data", false},
		{"GET", "/api/v1/admin/proxies/data", false},
		{"POST", "/api/v1/admin/accounts/sync/crs", false},
		{"PUT", "/api/v1/admin/settings", false},
		{"GET", "/accounts", false},
		{"GET", "", false},
	} {
		require.Equal(t, tc.want, RouteAllowed(tc.method, tc.path), "%s %s", tc.method, tc.path)
	}
}

func noResolve(string) ([]net.IP, error) { return nil, errors.New("no lookups in tests") }

func TestInspectCollectsReferences(t *testing.T) {
	refs, err := Inspect("/api/v1/admin/accounts/:id", "7", []byte(`{"proxy_id":3,"name":"a"}`), noResolve)
	require.NoError(t, err)
	require.Equal(t, []int64{7}, refs.Accounts)
	require.Equal(t, []int64{3}, refs.Proxies)

	refs, err = Inspect("/api/v1/admin/accounts/bulk-update", "", []byte(`{"account_ids":[1,2],"proxy_id":null}`), noResolve)
	require.NoError(t, err)
	require.ElementsMatch(t, []int64{1, 2}, refs.Accounts)
	require.Empty(t, refs.Proxies)

	refs, err = Inspect("/api/v1/admin/proxies/batch-delete", "", []byte(`{"ids":[4,5]}`), noResolve)
	require.NoError(t, err)
	require.ElementsMatch(t, []int64{4, 5}, refs.Proxies)
	require.Empty(t, refs.Accounts)

	refs, err = Inspect("/api/v1/admin/proxies/:id", "9", nil, noResolve)
	require.NoError(t, err)
	require.Equal(t, []int64{9}, refs.Proxies)

	// Nested batches and keys in any case are found.
	refs, err = Inspect("/api/v1/admin/accounts/batch", "", []byte(`{"accounts":[{"Proxy_ID":11},{"proxy_id":12}]}`), noResolve)
	require.NoError(t, err)
	require.ElementsMatch(t, []int64{11, 12}, refs.Proxies)

	// Provider fields inside credentials are not ours.
	refs, err = Inspect("/api/v1/admin/accounts", "", []byte(`{"credentials":{"account_id":"workspace-a","proxy_id":"x"},"extra":{"account_id":"y"}}`), noResolve)
	require.NoError(t, err)
	require.Empty(t, refs.Accounts)
	require.Empty(t, refs.Proxies)
}

func TestInspectRefuses(t *testing.T) {
	for name, tc := range map[string]struct{ path, id, body string }{
		"filter selection":       {"/api/v1/admin/accounts/bulk-update", "", `{"filters":{"platform":"anthropic"},"status":"inactive"}`},
		"bad path id":            {"/api/v1/admin/accounts/:id", "1x", ""},
		"negative id":            {"/api/v1/admin/accounts/:id", "-1", ""},
		"fractional id":          {"/api/v1/admin/accounts", "", `{"proxy_id":1.5}`},
		"not json":               {"/api/v1/admin/accounts", "", `proxy_id=1`},
		"loopback base url":      {"/api/v1/admin/accounts", "", `{"credentials":{"base_url":"http://127.0.0.1:8080"}}`},
		"metadata base url":      {"/api/v1/admin/accounts/:id", "1", `{"credentials":{"base_url":"http://169.254.169.254/latest"}}`},
		"localhost base url":     {"/api/v1/admin/accounts", "", `{"credentials":{"api_base_url":"https://localhost"}}`},
		"private proxy host":     {"/api/v1/admin/proxies", "", `{"name":"p","protocol":"http","host":"10.0.0.5","port":3128}`},
		"tailscale proxy host":   {"/api/v1/admin/proxies/:id", "2", `{"host":"100.106.63.5"}`},
		"ipv6 loopback in batch": {"/api/v1/admin/proxies/batch", "", `{"proxies":[{"host":"[::1]","port":1}]}`},
		"allow direct egress":    {"/api/v1/admin/accounts", "", `{"extra":{"allow_direct_egress":true}}`},
	} {
		_, err := Inspect(tc.path, tc.id, []byte(tc.body), noResolve)
		require.ErrorIs(t, err, ErrRefused, name)
	}
}

func TestInspectResolvesProxyHosts(t *testing.T) {
	resolve := func(host string) ([]net.IP, error) {
		if host == "inside.example.com" {
			return []net.IP{net.ParseIP("192.168.1.10")}, nil
		}
		return []net.IP{net.ParseIP("203.0.113.7")}, nil
	}
	_, err := Inspect("/api/v1/admin/proxies", "", []byte(`{"host":"inside.example.com"}`), resolve)
	require.ErrorIs(t, err, ErrRefused)
	_, err = Inspect("/api/v1/admin/proxies", "", []byte(`{"host":"proxy.example.com"}`), resolve)
	require.NoError(t, err)
	_, err = Inspect("/api/v1/admin/accounts", "", []byte(`{"credentials":{"base_url":"https://inside.example.com/v1"}}`), resolve)
	require.ErrorIs(t, err, ErrRefused)
	_, err = Inspect("/api/v1/admin/accounts", "", []byte(`{"credentials":{"base_url":"https://api.example.com/v1"}}`), resolve)
	require.NoError(t, err)
}
