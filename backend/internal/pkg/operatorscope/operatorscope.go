// Package operatorscope carries the operator a request acts for. Repositories
// read it to limit account and proxy lists to what that operator owns and to
// record ownership of what it creates.
package operatorscope

import "context"

type key struct{}

// With marks ctx as acting for operator userID.
func With(ctx context.Context, userID int64) context.Context {
	return context.WithValue(ctx, key{}, userID)
}

// From returns the operator ctx acts for, if any.
func From(ctx context.Context) (int64, bool) {
	if ctx == nil {
		return 0, false
	}
	id, ok := ctx.Value(key{}).(int64)
	return id, ok && id > 0
}
