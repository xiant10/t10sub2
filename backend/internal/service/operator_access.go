package service

import "context"

// OperatorResourceRepository answers whether an operator owns accounts and
// proxies: the ones it created.
type OperatorResourceRepository interface {
	OwnsAccounts(ctx context.Context, userID int64, ids []int64) (bool, error)
	OwnsProxies(ctx context.Context, userID int64, ids []int64) (bool, error)
}
