package service

import (
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/egress"
	"github.com/stretchr/testify/require"
)

func TestOpenAIProxyStreamCircuitSkipsHubGateways(t *testing.T) {
	id := int64(7)
	account := &Account{Platform: PlatformOpenAI, ProxyID: &id, Proxy: &Proxy{ID: id, Protocol: "http", Host: "127.0.0.1", Port: 20001, Username: "sub2api", Password: "p"}}
	_, ok := openAIProxyStreamCircuitProxyID(account)
	require.True(t, ok)
	egress.SetManaged(func(hostport string) (bool, bool) { return hostport == "127.0.0.1:20001", true })
	t.Cleanup(func() { egress.SetManaged(nil) })
	_, ok = openAIProxyStreamCircuitProxyID(account)
	require.False(t, ok)
	account.Proxy.Port = 20002
	_, ok = openAIProxyStreamCircuitProxyID(account)
	require.True(t, ok)
}
