// Package accountowner is the last check that a private account is used by its
// owner only. The database and the scheduler enforce the same rule; this catches a
// path that misses them.
package accountowner

import (
	"context"
	"errors"
	"maps"
	"sync"
	"sync/atomic"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
)

// ErrNotOwner is returned for a call on behalf of another user.
var ErrNotOwner = errors.New("account is private to another user")

var (
	mu     sync.Mutex
	owners atomic.Pointer[map[int64]int64] // account id -> user id
)

// Replace sets all owners.
func Replace(m map[int64]int64) {
	mu.Lock()
	defer mu.Unlock()
	m = maps.Clone(m)
	owners.Store(&m)
}

// Set adds one owner. Call it before the account becomes visible.
func Set(accountID, userID int64) {
	mu.Lock()
	defer mu.Unlock()
	m := map[int64]int64{}
	if old := owners.Load(); old != nil {
		m = maps.Clone(*old)
	}
	m[accountID] = userID
	owners.Store(&m)
}

// Check refuses a call made for a user other than the account's owner. Calls that
// are not made for a user, such as token refresh, are allowed.
func Check(ctx context.Context, accountID int64) error {
	m := owners.Load()
	if m == nil || ctx == nil {
		return nil
	}
	owner, private := (*m)[accountID]
	if !private {
		return nil
	}
	if user, ok := ctx.Value(ctxkey.UserID).(int64); ok && user != owner {
		return ErrNotOwner
	}
	return nil
}
