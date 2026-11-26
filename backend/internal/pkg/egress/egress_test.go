package egress

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

func reset(t *testing.T) {
	t.Helper()
	require.NoError(t, Configure(Options{}))
	t.Cleanup(func() { _ = Configure(Options{}) })
}

func TestDisabledKeepsExistingBehaviour(t *testing.T) {
	reset(t)
	require.False(t, Enabled())
	require.Equal(t, "", Resolve(""))
	for _, raw := range []string{"https://api.openai.com", "http://plain.example.com"} {
		u, _ := url.Parse(raw)
		got, err := ProxyForURL("", u)
		require.NoError(t, err)
		require.Equal(t, "", got)
	}
}

func TestRouting(t *testing.T) {
	reset(t)
	const gw = "https://u:p@gw.example.com:8443"
	require.NoError(t, Configure(Options{ProxyURL: gw, BypassHosts: []string{"ollama.lan", "*.corp.test"}}))
	require.Equal(t, "https://gw.example.com:8443", Display())
	require.Equal(t, gw, Resolve(" "))
	require.Equal(t, "socks5h://a:1", Resolve("socks5h://a:1"))

	for target, want := range map[string]string{
		"https://api.anthropic.com/v1/messages": gw,
		"wss://api.openai.com/v1/responses":     gw,
		"https://localhost:8443":                "",
		"http://127.0.0.1:11434":                "",
		"http://192.168.1.4:8080":               "",
		"http://ollama.lan:11434":               "",
		"https://a.corp.test":                   "",
		"https://corp.test":                     "",
		"https://notcorp.test":                  gw,
	} {
		u, err := url.Parse(target)
		require.NoError(t, err)
		got, err := ProxyForURL("", u)
		require.NoError(t, err, target)
		require.Equal(t, want, got, target)
	}

	plain, _ := url.Parse("http://api.example.com")
	_, err := ProxyForURL("", plain)
	require.ErrorIs(t, err, ErrPlaintextTarget)
	got, err := ProxyForURL("http://own-proxy:1", plain)
	require.NoError(t, err)
	require.Equal(t, "http://own-proxy:1", got)
}

func TestValidate(t *testing.T) {
	require.NoError(t, Validate(Options{}))
	require.NoError(t, Validate(Options{ProxyURL: "http://10.0.0.2:8443", BypassHosts: []string{"*.x.test"}}))
	for _, bad := range []string{"socks5://h:1", "ftp://h:1", "gw.example.com:8443", "https://gw.example.com"} {
		require.Error(t, Validate(Options{ProxyURL: bad}), bad)
	}
	for _, bad := range []string{"https://x", "a:80", "*", "a.*.b"} {
		require.Error(t, Validate(Options{ProxyURL: "https://h:1", BypassHosts: []string{bad}}), bad)
	}
}
