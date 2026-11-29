package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	dbent "github.com/xiant10/t10sub2/ent"
	dbaccount "github.com/xiant10/t10sub2/ent/account"
	dbproxy "github.com/xiant10/t10sub2/ent/proxy"
	"github.com/xiant10/t10sub2/internal/pkg/operatorscope"
	"github.com/xiant10/t10sub2/internal/service"
	"github.com/lib/pq"

	entsql "entgo.io/ent/dialect/sql"
)

// Requests made by an operator see only the accounts and proxies it owns. The
// guard in front of the admin routes checks single-resource access; these
// predicates keep list queries from returning anything else.

func operatorAccountPredicate(userID int64) func(*entsql.Selector) {
	return func(s *entsql.Selector) {
		s.Where(entsql.P(func(b *entsql.Builder) {
			b.WriteString(s.C(dbaccount.FieldID)).WriteString(" IN (SELECT account_id FROM operator_accounts WHERE user_id = ").Arg(userID).WriteString(")")
		}))
	}
}

// An operator's proxies are the ones it created. Its egress gateways are left
// out: their local port and password are kept from users.
func operatorProxyPredicate(userID int64) func(*entsql.Selector) {
	return func(s *entsql.Selector) {
		s.Where(entsql.P(func(b *entsql.Builder) {
			b.WriteString(s.C(dbproxy.FieldID)).WriteString(" IN (SELECT proxy_id FROM operator_proxies WHERE user_id = ").Arg(userID).WriteString(")")
		}))
	}
}

func scopeAccountQuery(ctx context.Context, q *dbent.AccountQuery) *dbent.AccountQuery {
	if id, ok := operatorscope.From(ctx); ok {
		return q.Where(operatorAccountPredicate(id))
	}
	return q
}

func scopeProxyQuery(ctx context.Context, q *dbent.ProxyQuery) *dbent.ProxyQuery {
	if id, ok := operatorscope.From(ctx); ok {
		return q.Where(operatorProxyPredicate(id))
	}
	return q
}

// recordOperatorAccount records that the operator in ctx created accountID. It
// must run in the transaction that created the account.
func recordOperatorAccount(ctx context.Context, exec sqlExecutor, accountID int64) error {
	userID, ok := operatorscope.From(ctx)
	if !ok {
		return nil
	}
	if _, err := exec.ExecContext(ctx, `INSERT INTO operator_accounts (account_id, user_id) VALUES ($1, $2)`, accountID, userID); err != nil {
		return fmt.Errorf("record account owner: %w", err)
	}
	return nil
}

func recordOperatorProxy(ctx context.Context, exec sqlExecutor, proxyID int64) error {
	userID, ok := operatorscope.From(ctx)
	if !ok {
		return nil
	}
	if _, err := exec.ExecContext(ctx, `INSERT INTO operator_proxies (proxy_id, user_id) VALUES ($1, $2)`, proxyID, userID); err != nil {
		return fmt.Errorf("record proxy owner: %w", err)
	}
	return nil
}

// operatorResourceRepository answers ownership questions for the operator guard.
type operatorResourceRepository struct {
	db *sql.DB
}

func NewOperatorResourceRepository(db *sql.DB) service.OperatorResourceRepository {
	return &operatorResourceRepository{db: db}
}

func (r *operatorResourceRepository) OwnsAccounts(ctx context.Context, userID int64, ids []int64) (bool, error) {
	return r.ownsAll(ctx, `SELECT COUNT(DISTINCT account_id) FROM operator_accounts WHERE user_id = $1 AND account_id = ANY($2)`, userID, ids)
}

func (r *operatorResourceRepository) OwnsProxies(ctx context.Context, userID int64, ids []int64) (bool, error) {
	return r.ownsAll(ctx, `SELECT COUNT(DISTINCT proxy_id) FROM operator_proxies WHERE user_id = $1 AND proxy_id = ANY($2)`, userID, ids)
}

func (r *operatorResourceRepository) ownsAll(ctx context.Context, query string, userID int64, ids []int64) (bool, error) {
	unique := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		if id <= 0 {
			return false, nil
		}
		unique[id] = struct{}{}
	}
	if len(unique) == 0 {
		return true, nil
	}
	list := make([]int64, 0, len(unique))
	for id := range unique {
		list = append(list, id)
	}
	var n int
	if err := r.db.QueryRowContext(ctx, query, userID, pq.Array(list)).Scan(&n); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return n == len(list), nil
}
