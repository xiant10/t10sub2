package egress

import (
	"context"
	"errors"
	"net"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// One failed connection of a hub gateway must not block or bench the others.
func TestManagedGatewayHasNoBreaker(t *testing.T) {
	reset(t)
	var up atomic.Bool
	up.Store(true)
	u, accepted := listen(t, func(c net.Conn) { _ = c.Close() })
	SetManaged(func(hostport string) (bool, bool) { return hostport == u.Host, up.Load() })
	t.Cleanup(func() { SetManaged(nil) })
	require.True(t, IsTunnel(u)) // even with egress routing off
	require.True(t, IsManaged(u))
	require.False(t, IsManaged(&url.URL{Scheme: "http", Host: "127.0.0.1:1"}))
	require.False(t, IsManaged(&url.URL{Scheme: "socks5", Host: u.Host}))
	require.False(t, IsManaged(nil))

	for range 3 {
		err := get(t, clientVia(u), context.Background(), "https://provider.invalid/")
		require.Error(t, err)
		require.False(t, IsTunnelError(err), "%v", err)
	}
	require.EqualValues(t, 3, accepted.Load()) // every call reached it

	up.Store(false)
	err := get(t, clientVia(u), context.Background(), "https://provider.invalid/")
	require.True(t, IsTunnelError(err))
	require.ErrorIs(t, err, errOffline)
	require.EqualValues(t, 3, accepted.Load())
}

func TestManagedResult(t *testing.T) {
	reset(t)
	u := &url.URL{Scheme: "http", Host: "127.0.0.1:20001"}
	up := true
	SetManaged(func(string) (bool, bool) { return true, up })
	t.Cleanup(func() { SetManaged(nil) })
	boom := errors.New("boom")
	require.NoError(t, managedResult(context.Background(), u, nil))
	require.False(t, IsTunnelError(managedResult(context.Background(), u, boom)))
	require.Equal(t, context.Canceled, managedResult(context.Background(), u, context.Canceled))
	up = false
	require.True(t, IsTunnelError(managedResult(context.Background(), u, boom)))
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	require.Equal(t, boom, managedResult(cancelled, u, boom)) // the caller gave up
}
