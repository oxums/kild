package sqlite

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// ---- tokens (P2): rotation grace, federated-token cleanup ----

func (c *conn) ExpireToken(ctx context.Context, id string, at time.Time) error {
	return c.write(ctx, func(c *conn) error {
		var userID string
		err := c.db.QueryRowContext(ctx, `UPDATE tokens SET expires_at = MIN(expires_at, ?) WHERE id = ? AND revoked_at IS NULL RETURNING user_id`,
			ms(at.UTC()), id).Scan(&userID)
		if err != nil {
			return mapErr(err)
		}
		return c.emit(ctx, domain.TopicUser(userID), "token.expiry_changed", id, map[string]any{"expiresAt": at.UTC()})
	})
}

func (c *conn) PruneTokens(ctx context.Context, types []domain.TokenType, before time.Time) (int, error) {
	if len(types) == 0 {
		return 0, nil
	}
	var n int64
	err := c.write(ctx, func(c *conn) error {
		res, err := c.db.ExecContext(ctx, `DELETE FROM tokens WHERE type IN (`+placeholders(len(types))+`) AND (expires_at < ? OR revoked_at < ?)`,
			append(anys(types), ms(before), ms(before))...)
		if err != nil {
			return err
		}
		n, _ = res.RowsAffected()
		return nil
	})
	return int(n), err
}

// ---- records ----

const recordCols = `kind, id, scope, scope_id, data, created_at, updated_at`

func scanRecord(r scanner) (*store.Record, error) {
	var x store.Record
	var data string
	var created, updated int64
	err := r.Scan(&x.Kind, &x.ID, &x.Scope, &x.ScopeID, &data, &created, &updated)
	x.Data, x.CreatedAt, x.UpdatedAt = json.RawMessage(data), fromMS(created), fromMS(updated)
	return &x, err
}

func (c *conn) PutRecord(ctx context.Context, r *store.Record) error {
	if r.Kind == "" {
		return invalid("a record needs a kind")
	}
	if len(r.Data) == 0 {
		r.Data = json.RawMessage(`{}`)
	}
	if !json.Valid(r.Data) {
		return invalid("record %s data is not JSON", r.Kind)
	}
	if r.ID == "" {
		prefix := r.Kind[strings.LastIndexByte(r.Kind, '.')+1:]
		r.ID = domain.NewID(prefix)
	}
	t := now()
	if r.CreatedAt.IsZero() {
		r.CreatedAt = t
	}
	r.CreatedAt, r.UpdatedAt = r.CreatedAt.UTC().Truncate(time.Millisecond), t
	return c.write(ctx, func(c *conn) error {
		// created_at keeps the first value on replace.
		var created int64
		err := c.db.QueryRowContext(ctx, `INSERT INTO records (`+recordCols+`) VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (kind, id) DO UPDATE SET scope = excluded.scope, scope_id = excluded.scope_id, data = excluded.data, updated_at = excluded.updated_at
			RETURNING created_at`,
			r.Kind, r.ID, r.Scope, r.ScopeID, string(r.Data), ms(r.CreatedAt), ms(r.UpdatedAt)).Scan(&created)
		if err != nil {
			return mapErr(err)
		}
		r.CreatedAt = fromMS(created)
		return nil
	})
}

func (c *conn) GetRecord(ctx context.Context, kind, id string) (*store.Record, error) {
	return queryOne(ctx, c.db, scanRecord, `SELECT `+recordCols+` FROM records WHERE kind = ? AND id = ?`, kind, id)
}

func (c *conn) ListRecords(ctx context.Context, f store.RecordFilter, p store.Page) (store.List[*store.Record], error) {
	if f.Kind == "" {
		return store.List[*store.Record]{}, invalid("list records needs a kind")
	}
	n := c.limit(p)
	q := `SELECT ` + recordCols + ` FROM records WHERE kind = ? AND (? = '' OR scope = ?)`
	args := []any{f.Kind, f.Scope, f.Scope}
	if len(f.ScopeIDs) > 0 {
		q += ` AND scope_id IN (` + placeholders(len(f.ScopeIDs)) + `)`
		args = append(args, anys(f.ScopeIDs)...)
	}
	order := `ASC`
	if p.After != "" {
		if f.Newest {
			q += ` AND id < ?`
		} else {
			q += ` AND id > ?`
		}
		args = append(args, p.After)
	}
	if f.Newest {
		order = `DESC`
	}
	rs, err := queryAll(ctx, c.db, scanRecord, q+` ORDER BY id `+order+` LIMIT ?`, append(args, n+1)...)
	return page(rs, n, func(r *store.Record) string { return r.ID }), err
}

func (c *conn) DeleteRecord(ctx context.Context, kind, id string) error {
	return c.write(ctx, func(c *conn) error {
		return mustAffect(c.db.ExecContext(ctx, `DELETE FROM records WHERE kind = ? AND id = ?`, kind, id))
	})
}

func (c *conn) PruneRecords(ctx context.Context, kind string, before time.Time) (int, error) {
	var n int64
	err := c.write(ctx, func(c *conn) error {
		res, err := c.db.ExecContext(ctx, `DELETE FROM records WHERE kind = ? AND created_at < ?`, kind, ms(before))
		if err != nil {
			return err
		}
		n, _ = res.RowsAffected()
		return nil
	})
	return int(n), err
}
