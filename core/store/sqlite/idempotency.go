package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/lu2000luk/kild/core/store"
)

// ---- Idempotency-Key answers ----

func (c *conn) ClaimIdempotencyKey(ctx context.Context, k *store.IdempotencyKey) (*store.IdempotencyKey, bool, error) {
	var existing *store.IdempotencyKey
	claimed := false
	err := c.write(ctx, func(c *conn) error {
		// One statement in the common case: insert, or take over an expired row.
		var one int
		err := c.db.QueryRowContext(ctx, `INSERT INTO idempotency_keys (owner, key, fingerprint, state, status, header, body, created_at, expires_at)
			VALUES (?, ?, ?, 'running', 0, NULL, NULL, ?, ?)
			ON CONFLICT (owner, key) DO UPDATE SET fingerprint = excluded.fingerprint, state = 'running', status = 0,
				header = NULL, body = NULL, created_at = excluded.created_at, expires_at = excluded.expires_at
			WHERE idempotency_keys.expires_at <= excluded.created_at
			RETURNING 1`, k.Owner, k.Key, k.Fingerprint, ms(k.CreatedAt), ms(k.ExpiresAt)).Scan(&one)
		if err == nil {
			claimed = true
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return mapErr(err)
		}
		e := &store.IdempotencyKey{Owner: k.Owner, Key: k.Key}
		var state string
		var header sql.NullString
		var created, expires int64
		if err := c.db.QueryRowContext(ctx, `SELECT fingerprint, state, status, header, body, created_at, expires_at
			FROM idempotency_keys WHERE owner = ? AND key = ?`, k.Owner, k.Key).
			Scan(&e.Fingerprint, &state, &e.Status, &header, &e.Body, &created, &expires); err != nil {
			return mapErr(err)
		}
		e.Done, e.CreatedAt, e.ExpiresAt = state == "done", fromMS(created), fromMS(expires)
		if header.Valid && header.String != "" {
			if err := json.Unmarshal([]byte(header.String), &e.Header); err != nil {
				return fmt.Errorf("sqlite: idempotency header: %w", err)
			}
		}
		existing = e
		return nil
	})
	return existing, claimed, err
}

func (c *conn) FinishIdempotencyKey(ctx context.Context, k *store.IdempotencyKey) error {
	header, err := json.Marshal(k.Header)
	if err != nil {
		return err
	}
	return c.write(ctx, func(c *conn) error {
		res, err := c.db.ExecContext(ctx, `UPDATE idempotency_keys SET state = 'done', status = ?, header = ?, body = ?, expires_at = ?
			WHERE owner = ? AND key = ? AND state = 'running' AND created_at = ?`,
			k.Status, string(header), k.Body, ms(k.ExpiresAt), k.Owner, k.Key, ms(k.CreatedAt))
		if err != nil {
			return mapErr(err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: idempotency key %q was taken over", store.ErrConflict, k.Key)
		}
		return nil
	})
}

func (c *conn) ReleaseIdempotencyKey(ctx context.Context, k *store.IdempotencyKey) error {
	return c.write(ctx, func(c *conn) error {
		_, err := c.db.ExecContext(ctx, `DELETE FROM idempotency_keys WHERE owner = ? AND key = ? AND state = 'running' AND created_at = ?`,
			k.Owner, k.Key, ms(k.CreatedAt))
		return mapErr(err)
	})
}

func (c *conn) PruneIdempotencyKeys(ctx context.Context, now time.Time) (int, error) {
	var n int64
	err := c.write(ctx, func(c *conn) error {
		res, err := c.db.ExecContext(ctx, `DELETE FROM idempotency_keys WHERE expires_at <= ?`, ms(now))
		if err == nil {
			n, _ = res.RowsAffected()
		}
		return mapErr(err)
	})
	return int(n), err
}
