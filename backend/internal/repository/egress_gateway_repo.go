package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

type egressGatewayRepository struct{ db *sql.DB }

// NewEgressGatewayRepository stores gateways run by console users.
func NewEgressGatewayRepository(db *sql.DB) service.EgressGatewayRepository {
	return &egressGatewayRepository{db: db}
}

const egressGatewaySelect = `
	SELECT g.id, g.owner_user_id, g.name, g.device_id, g.public_key, g.port, g.proxy_id, COALESCE(p.password, ''),
	       g.capacity, g.capacity_limit, g.measured_mbps, g.measured_at, g.exit_ip, g.version, g.created_at, g.last_seen_at,
	       (SELECT COUNT(*) FROM accounts a WHERE a.proxy_id = g.proxy_id AND a.deleted_at IS NULL),
	       (SELECT COALESCE(SUM(a.concurrency), 0) FROM accounts a WHERE a.proxy_id = g.proxy_id AND a.deleted_at IS NULL)
	  FROM egress_gateways g
	  JOIN proxies p ON p.id = g.proxy_id
	  JOIN users u ON u.id = g.owner_user_id
	 WHERE g.revoked_at IS NULL`

func (r *egressGatewayRepository) query(ctx context.Context, where string, args ...any) ([]service.EgressGateway, error) {
	rows, err := r.db.QueryContext(ctx, egressGatewaySelect+where+` ORDER BY g.id`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]service.EgressGateway, 0)
	for rows.Next() {
		var g service.EgressGateway
		var limit sql.NullInt64
		var mbps sql.NullFloat64
		var measuredAt, lastSeen sql.NullTime
		if err := rows.Scan(&g.ID, &g.OwnerUserID, &g.Name, &g.DeviceID, &g.PublicKey, &g.Port, &g.ProxyID, &g.ProxyPassword,
			&g.Capacity, &limit, &mbps, &measuredAt, &g.ExitIP, &g.Version, &g.CreatedAt, &lastSeen, &g.Accounts, &g.UsedConcurrency); err != nil {
			return nil, err
		}
		if limit.Valid {
			v := int(limit.Int64)
			g.CapacityLimit = &v
		}
		if mbps.Valid {
			g.MeasuredMbps = &mbps.Float64
		}
		if measuredAt.Valid {
			g.MeasuredAt = &measuredAt.Time
		}
		if lastSeen.Valid {
			g.LastSeenAt = &lastSeen.Time
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (r *egressGatewayRepository) ListServable(ctx context.Context) ([]service.EgressGateway, error) {
	return r.query(ctx, ` AND u.deleted_at IS NULL AND u.status = $1`, service.StatusActive)
}

func (r *egressGatewayRepository) ListByOwner(ctx context.Context, ownerID int64) ([]service.EgressGateway, error) {
	return r.query(ctx, ` AND g.owner_user_id = $1`, ownerID)
}

func (r *egressGatewayRepository) GetByOwner(ctx context.Context, ownerID, id int64) (*service.EgressGateway, error) {
	rows, err := r.query(ctx, ` AND g.owner_user_id = $1 AND g.id = $2`, ownerID, id)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, service.ErrEgressGatewayNotFound
	}
	return &rows[0], nil
}

func (r *egressGatewayRepository) inTx(ctx context.Context, f func(tx *sql.Tx) error) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// lockActiveOwner serializes the changes of one user and refuses inactive ones.
func lockActiveOwner(ctx context.Context, tx *sql.Tx, ownerID int64) error {
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM users WHERE id = $1 AND deleted_at IS NULL AND status = $2 FOR UPDATE`, ownerID, service.StatusActive).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return service.ErrUserNotFound
	}
	return err
}

func (r *egressGatewayRepository) CreateEnrollment(ctx context.Context, tokenHash string, ownerID int64, name string, expiresAt time.Time, maxPerUser int) error {
	return r.inTx(ctx, func(tx *sql.Tx) error {
		if err := lockActiveOwner(ctx, tx, ownerID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM egress_enrollments WHERE owner_user_id = $1 AND (expires_at < NOW() OR used_at IS NOT NULL)`, ownerID); err != nil {
			return err
		}
		var gateways, open int
		if err := tx.QueryRowContext(ctx, `
			SELECT (SELECT COUNT(*) FROM egress_gateways WHERE owner_user_id = $1 AND revoked_at IS NULL),
			       (SELECT COUNT(*) FROM egress_enrollments WHERE owner_user_id = $1)`, ownerID).Scan(&gateways, &open); err != nil {
			return err
		}
		if gateways >= maxPerUser {
			return service.ErrEgressTooMany
		}
		if open >= 5 { // a lost command can be replaced; the oldest one stops working
			if _, err := tx.ExecContext(ctx, `
				DELETE FROM egress_enrollments WHERE token_hash IN (
					SELECT token_hash FROM egress_enrollments WHERE owner_user_id = $1 ORDER BY created_at LIMIT $2)`, ownerID, open-4); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO egress_enrollments (token_hash, owner_user_id, name, expires_at) VALUES ($1, $2, $3, $4)`, tokenHash, ownerID, name, expiresAt)
		return err
	})
}

func (r *egressGatewayRepository) Enroll(ctx context.Context, in service.EgressEnrollInput) (*service.EgressGateway, error) {
	g := &service.EgressGateway{
		DeviceID: in.DeviceID, PublicKey: in.PublicKey, ProxyPassword: in.Password, Capacity: in.Capacity, Version: in.Version,
	}
	err := r.inTx(ctx, func(tx *sql.Tx) error {
		// Using the token and creating the gateway are one step: either both or none.
		err := tx.QueryRowContext(ctx, `
			UPDATE egress_enrollments SET used_at = NOW()
			 WHERE token_hash = $1 AND used_at IS NULL AND expires_at > NOW()
			RETURNING owner_user_id, name`, in.TokenHash).Scan(&g.OwnerUserID, &g.Name)
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrEgressTokenInvalid
		}
		if err != nil {
			return err
		}
		if err := lockActiveOwner(ctx, tx, g.OwnerUserID); err != nil {
			if errors.Is(err, service.ErrUserNotFound) {
				return service.ErrEgressTokenInvalid
			}
			return err
		}
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM egress_gateways WHERE owner_user_id = $1 AND revoked_at IS NULL`, g.OwnerUserID).Scan(&count); err != nil {
			return err
		}
		if count >= in.MaxPerUser {
			return service.ErrEgressTooMany
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM egress_gateways WHERE public_key = $1)`, in.PublicKey).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return service.ErrEgressKeyInvalid
		}

		// Ports only go up: one that was ever used stays with its old proxy record.
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('sub2api.egress_gateway_port'))`); err != nil {
			return err
		}
		last := in.PortBase + in.PortCount - 1
		var port int
		if err := tx.QueryRowContext(ctx, `
			SELECT GREATEST($1::INT - 1,
			       COALESCE((SELECT MAX(port) FROM egress_gateways WHERE port BETWEEN $1 AND $2), 0),
			       COALESCE((SELECT MAX(port) FROM proxies WHERE host IN ('127.0.0.1', 'localhost') AND port BETWEEN $1 AND $2), 0)) + 1`, in.PortBase, last).Scan(&port); err != nil {
			return err
		}
		var reserveErr error
		for attempt := 0; ; attempt++ {
			if port > last || attempt == 50 {
				return errors.Join(service.ErrEgressNoPort, reserveErr)
			}
			g.Port = port
			if reserveErr = in.Reserve(g); reserveErr == nil {
				break
			}
			port++
		}

		if err := tx.QueryRowContext(ctx, `
			INSERT INTO proxies (name, protocol, host, port, username, password, status, fallback_mode, created_at, updated_at)
			VALUES ($1, 'http', '127.0.0.1', $2, $3, $4, $5, $6, NOW(), NOW()) RETURNING id`,
			truncateRunes(fmt.Sprintf("%s (user %d)", g.Name, g.OwnerUserID), 100), g.Port, service.EgressProxyUsername, in.Password, service.StatusActive, service.FallbackModeNone).Scan(&g.ProxyID); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `
			INSERT INTO egress_gateways (owner_user_id, name, device_id, public_key, port, proxy_id, capacity, version)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING id, created_at`,
			g.OwnerUserID, g.Name, g.DeviceID, g.PublicKey, g.Port, g.ProxyID, g.Capacity, g.Version).Scan(&g.ID, &g.CreatedAt)
	})
	if isUniqueConstraintViolation(err) { // two enrolments of one key at once
		return nil, service.ErrEgressKeyInvalid.WithCause(err)
	}
	if err != nil {
		return nil, err
	}
	return g, nil
}

func truncateRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

func (r *egressGatewayRepository) UpdateSettings(ctx context.Context, ownerID, id int64, name string, limit *int) error {
	res, err := r.db.ExecContext(ctx, `UPDATE egress_gateways SET name = $3, capacity_limit = $4 WHERE owner_user_id = $1 AND id = $2 AND revoked_at IS NULL`, ownerID, id, name, limit)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(err, notFoundIfNone(n))
	}
	return nil
}

func notFoundIfNone(n int64) error {
	if n == 0 {
		return service.ErrEgressGatewayNotFound
	}
	return nil
}

func (r *egressGatewayRepository) SaveMeasurement(ctx context.Context, id int64, mbps float64, capacity int) error {
	_, err := r.db.ExecContext(ctx, `UPDATE egress_gateways SET measured_mbps = $2, measured_at = NOW(), capacity = $3 WHERE id = $1`, id, mbps, capacity)
	return err
}

func (r *egressGatewayRepository) Touch(ctx context.Context, deviceIDs []string) error {
	_, err := r.db.ExecContext(ctx, `UPDATE egress_gateways SET last_seen_at = NOW() WHERE device_id = ANY($1)`, pq.Array(deviceIDs))
	return err
}

func (r *egressGatewayRepository) SaveVersion(ctx context.Context, deviceID, version string) error {
	_, err := r.db.ExecContext(ctx, `UPDATE egress_gateways SET version = $2 WHERE device_id = $1`, deviceID, version)
	return err
}

func (r *egressGatewayRepository) SaveExitIP(ctx context.Context, deviceID, ip string) error {
	_, err := r.db.ExecContext(ctx, `UPDATE egress_gateways SET exit_ip = $2 WHERE device_id = $1`, deviceID, ip)
	return err
}

func (r *egressGatewayRepository) Revoke(ctx context.Context, ownerID, id int64) (device string, err error) {
	err = r.inTx(ctx, func(tx *sql.Tx) error {
		var proxyID int64
		err := tx.QueryRowContext(ctx, `
			UPDATE egress_gateways SET revoked_at = NOW()
			 WHERE owner_user_id = $1 AND id = $2 AND revoked_at IS NULL
			RETURNING device_id, proxy_id`, ownerID, id).Scan(&device, &proxyID)
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrEgressGatewayNotFound
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT set_config('sub2api.egress_gateway_write', 'on', true)`); err != nil {
			return err
		}
		// Accounts keep the dead proxy, so that they fail instead of going direct.
		_, err = tx.ExecContext(ctx, `
			UPDATE proxies SET status = $2, updated_at = NOW(),
			       deleted_at = CASE WHEN EXISTS (SELECT 1 FROM accounts WHERE proxy_id = $1 AND deleted_at IS NULL) THEN NULL ELSE NOW() END
			 WHERE id = $1`, proxyID, "inactive")
		return err
	})
	return device, err
}
