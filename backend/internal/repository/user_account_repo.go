package repository

import (
	"context"
	"database/sql"
	"errors"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

type userAccountRepository struct {
	client *dbent.Client
	db     *sql.DB
}

// NewUserAccountRepository stores who owns which account.
func NewUserAccountRepository(client *dbent.Client, db *sql.DB) service.UserAccountRepository {
	return &userAccountRepository{client: client, db: db}
}

// exec joins the transaction in ctx, if there is one.
func (r *userAccountRepository) exec(ctx context.Context) sqlExecutor {
	if tx := dbent.TxFromContext(ctx); tx != nil {
		return tx.Client()
	}
	return r.db
}

func (r *userAccountRepository) PrivateGroup(ctx context.Context, userID int64, platform string) (int64, error) {
	var id int64
	err := r.db.QueryRowContext(ctx, `
		SELECT p.group_id FROM private_groups p JOIN groups g ON g.id = p.group_id
		 WHERE p.user_id = $1 AND p.platform = $2 AND g.deleted_at IS NULL`, userID, platform).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

func (r *userAccountRepository) SetPrivateGroup(ctx context.Context, userID int64, platform string, groupID int64) error {
	_, err := r.exec(ctx).ExecContext(ctx, `
		INSERT INTO private_groups (group_id, user_id, platform) VALUES ($1, $2, $3)
		ON CONFLICT (user_id, platform) DO UPDATE SET group_id = EXCLUDED.group_id, created_at = NOW()`, groupID, userID, platform)
	return err
}

func (r *userAccountRepository) AddOwner(ctx context.Context, accountID, userID, gatewayID int64, disclosure string) error {
	_, err := r.exec(ctx).ExecContext(ctx, `INSERT INTO account_owners (account_id, user_id, gateway_id, disclosure_version) VALUES ($1, $2, $3, $4)`, accountID, userID, gatewayID, disclosure)
	return err
}

func (r *userAccountRepository) SetGateway(ctx context.Context, accountID, gatewayID int64) error {
	_, err := r.exec(ctx).ExecContext(ctx, `UPDATE account_owners SET gateway_id = $2 WHERE account_id = $1`, accountID, gatewayID)
	return err
}

const userAccountSelect = `
	SELECT a.id, o.user_id, COALESCE(o.gateway_id, 0), COALESCE(g.name, ''), a.name, a.platform, a.type, a.status, a.schedulable,
	       COALESCE(a.error_message, ''), a.concurrency, a.created_at, a.last_used_at,
	       (SELECT COUNT(*) FROM usage_logs l WHERE l.account_id = a.id AND l.created_at > NOW() - INTERVAL '24 hours')
	  FROM account_owners o
	  JOIN accounts a ON a.id = o.account_id AND a.deleted_at IS NULL
	  LEFT JOIN egress_gateways g ON g.id = o.gateway_id AND g.revoked_at IS NULL
	 WHERE o.user_id = $1`

func (r *userAccountRepository) query(ctx context.Context, where string, args ...any) ([]service.UserAccount, error) {
	rows, err := r.db.QueryContext(ctx, userAccountSelect+where+` ORDER BY a.id`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]service.UserAccount, 0)
	for rows.Next() {
		var a service.UserAccount
		var lastUsed sql.NullTime
		if err := rows.Scan(&a.ID, &a.UserID, &a.GatewayID, &a.GatewayName, &a.Name, &a.Platform, &a.Type, &a.Status, &a.Schedulable,
			&a.ErrorMessage, &a.Concurrency, &a.CreatedAt, &lastUsed, &a.Requests24h); err != nil {
			return nil, err
		}
		if lastUsed.Valid {
			a.LastUsedAt = &lastUsed.Time
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (r *userAccountRepository) ListByOwner(ctx context.Context, userID int64) ([]service.UserAccount, error) {
	return r.query(ctx, "", userID)
}

func (r *userAccountRepository) GetByOwner(ctx context.Context, userID, accountID int64) (*service.UserAccount, error) {
	rows, err := r.query(ctx, ` AND a.id = $2`, userID, accountID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, service.ErrUserAccountNotFound
	}
	return &rows[0], nil
}

func (r *userAccountRepository) int64Map(ctx context.Context, query string) (map[int64]int64, error) {
	rows, err := r.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[int64]int64{}
	for rows.Next() {
		var k, v int64
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

func (r *userAccountRepository) Owners(ctx context.Context) (map[int64]int64, error) {
	return r.int64Map(ctx, `SELECT account_id, user_id FROM account_owners`)
}

func (r *userAccountRepository) OfDeletedUsers(ctx context.Context) (map[int64]int64, error) {
	return r.int64Map(ctx, `
		SELECT o.account_id, o.user_id FROM account_owners o
		  JOIN accounts a ON a.id = o.account_id JOIN users u ON u.id = o.user_id
		 WHERE u.deleted_at IS NOT NULL AND a.deleted_at IS NULL`)
}

// WipeDeleted removes what is stored about accounts that their owner deleted, or
// that an administrator deleted. Usage history refers to the id only.
func (r *userAccountRepository) WipeDeleted(ctx context.Context) (int64, error) {
	res, err := r.db.ExecContext(ctx, `
		UPDATE accounts a SET credentials = '{}'::jsonb, extra = '{}'::jsonb, notes = NULL, error_message = NULL
		  FROM account_owners o
		 WHERE o.account_id = a.id AND a.deleted_at IS NOT NULL AND (a.credentials <> '{}'::jsonb OR a.extra <> '{}'::jsonb)`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
