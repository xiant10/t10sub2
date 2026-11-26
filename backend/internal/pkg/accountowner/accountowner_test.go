package accountowner

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/stretchr/testify/require"
)

func TestCheck(t *testing.T) {
	t.Cleanup(func() { Replace(nil) })
	as := func(user int64) context.Context {
		return context.WithValue(context.Background(), ctxkey.UserID, user)
	}
	require.NoError(t, Check(as(2), 10))
	Replace(map[int64]int64{10: 1})
	require.NoError(t, Check(as(1), 10))
	require.ErrorIs(t, Check(as(2), 10), ErrNotOwner)
	require.NoError(t, Check(as(2), 11))
	require.NoError(t, Check(context.Background(), 10)) // token refresh
	// Streams detach their context; the user must survive that.
	require.ErrorIs(t, Check(pkghttputil.DetachUpstreamContext(as(2)), 10), ErrNotOwner)
	Set(11, 2)
	require.ErrorIs(t, Check(as(1), 11), ErrNotOwner)
	require.ErrorIs(t, Check(as(2), 10), ErrNotOwner)
}
