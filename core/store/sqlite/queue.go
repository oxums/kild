package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// ---- table-backed queue (P3, functions agent; core/queue) ----
//
// Writers are serialised, so a receive is one UPDATE … WHERE id IN (SELECT …
// LIMIT n) RETURNING: no SKIP LOCKED needed, and the MariaDB rewriter emulates it.

const queueCols = `id, queue, state, body, attempts, max_attempts, receipt, last_error, visible_at, created_at, updated_at`

func scanQueueMessage(r scanner) (*store.QueueMessage, error) {
	var m store.QueueMessage
	var visible, created, updated int64
	err := r.Scan(&m.ID, &m.Queue, &m.State, &m.Body, &m.Attempts, &m.MaxAttempts, &m.Receipt, &m.LastError, &visible, &created, &updated)
	m.VisibleAt, m.CreatedAt, m.UpdatedAt = fromMS(visible), fromMS(created), fromMS(updated)
	return &m, err
}

func (c *conn) SendQueueMessages(ctx context.Context, msgs []*store.QueueMessage) error {
	if len(msgs) == 0 {
		return nil
	}
	t := now()
	for _, m := range msgs {
		if m.Queue == "" {
			return invalid("a queue message needs a queue")
		}
		if m.ID == "" {
			m.ID = domain.NewID("qm")
		}
		if m.MaxAttempts <= 0 {
			m.MaxAttempts = 1
		}
		if m.VisibleAt.IsZero() {
			m.VisibleAt = t
		}
		m.VisibleAt = m.VisibleAt.UTC().Truncate(time.Millisecond)
		m.State, m.Attempts, m.Receipt, m.CreatedAt, m.UpdatedAt = store.QueueReady, 0, "", t, t
	}
	return c.write(ctx, func(c *conn) error {
		for _, m := range msgs {
			if _, err := c.db.ExecContext(ctx, `INSERT INTO queue_messages (`+queueCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				m.ID, m.Queue, m.State, m.Body, m.Attempts, m.MaxAttempts, "", m.LastError, ms(m.VisibleAt), ms(t), ms(t)); err != nil {
				return mapErr(err)
			}
		}
		return nil
	})
}

func (c *conn) ReceiveQueueMessages(ctx context.Context, queue, receipt string, n int, at time.Time, visibility time.Duration) ([]*store.QueueMessage, error) {
	if n <= 0 {
		return nil, nil
	}
	if receipt == "" {
		return nil, invalid("a receive needs a receipt")
	}
	var out []*store.QueueMessage
	err := c.write(ctx, func(c *conn) error {
		t := ms(at)
		// A lease that expired on the last attempt ends in the dead-letter state instead of running again.
		if _, err := c.db.ExecContext(ctx, `UPDATE queue_messages SET state = 'dead', receipt = '', updated_at = ?,
			last_error = CASE WHEN last_error = '' THEN 'the visibility timeout ran out on the last attempt' ELSE last_error END
			WHERE queue = ? AND state = 'inflight' AND visible_at <= ? AND attempts >= max_attempts`, t, queue, t); err != nil {
			return mapErr(err)
		}
		var err error
		out, err = queryAll(ctx, c.db, scanQueueMessage, `UPDATE queue_messages SET state = 'inflight', receipt = ?, visible_at = ?, attempts = attempts + 1, updated_at = ?
			WHERE id IN (SELECT id FROM queue_messages WHERE queue = ? AND state IN ('ready', 'inflight') AND visible_at <= ?
				ORDER BY visible_at, id LIMIT ?)
			RETURNING `+queueCols, receipt, ms(at.Add(visibility)), t, queue, t, n)
		return err
	})
	sortQueue(out)
	return out, err
}

func sortQueue(ms []*store.QueueMessage) {
	for i := 1; i < len(ms); i++ { // RETURNING order is unspecified; few rows, insertion sort by id
		for j := i; j > 0 && ms[j].ID < ms[j-1].ID; j-- {
			ms[j], ms[j-1] = ms[j-1], ms[j]
		}
	}
}

func (c *conn) AckQueueMessage(ctx context.Context, id, receipt string) error {
	return c.write(ctx, func(c *conn) error {
		res, err := c.db.ExecContext(ctx, `DELETE FROM queue_messages WHERE id = ? AND receipt = ? AND state = 'inflight'`, id, receipt)
		if err != nil {
			return mapErr(err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: message %s: its lease ended (the visibility timeout ran out and it was received again, or it was purged)", store.ErrConflict, id)
		}
		return nil
	})
}

func (c *conn) NackQueueMessage(ctx context.Context, id, receipt string, retryAt time.Time, errMsg string) error {
	return c.write(ctx, func(c *conn) error {
		res, err := c.db.ExecContext(ctx, `UPDATE queue_messages SET
			state = CASE WHEN attempts >= max_attempts THEN 'dead' ELSE 'ready' END,
			receipt = '', visible_at = ?, last_error = ?, updated_at = ?
			WHERE id = ? AND receipt = ? AND state = 'inflight'`, ms(retryAt), errMsg, ms(now()), id, receipt)
		if err != nil {
			return mapErr(err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: message %s: its lease ended (the visibility timeout ran out and it was received again, or it was purged)", store.ErrConflict, id)
		}
		return nil
	})
}

func (c *conn) ExtendQueueMessages(ctx context.Context, ids []string, receipt string, until time.Time) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	n := 0
	err := c.write(ctx, func(c *conn) error {
		args := []any{ms(until), ms(now()), receipt}
		for _, id := range ids {
			args = append(args, id)
		}
		res, err := c.db.ExecContext(ctx, `UPDATE queue_messages SET visible_at = ?, updated_at = ?
			WHERE receipt = ? AND state = 'inflight' AND id IN (?`+strings.Repeat(",?", len(ids)-1)+`)`, args...)
		if err != nil {
			return mapErr(err)
		}
		m, err := res.RowsAffected()
		n = int(m)
		return err
	})
	return n, err
}

func (c *conn) ListQueueMessages(ctx context.Context, queue, state string, p store.Page) (store.List[*store.QueueMessage], error) {
	n := c.limit(p)
	rs, err := queryAll(ctx, c.db, scanQueueMessage, `SELECT `+queueCols+` FROM queue_messages
		WHERE queue = ? AND (? = '' OR state = ?) AND id > ? ORDER BY id LIMIT ?`, queue, state, state, p.After, n+1)
	return page(rs, n, func(m *store.QueueMessage) string { return m.ID }), err
}

func (c *conn) QueueStats(ctx context.Context, prefix string, at time.Time) ([]store.QueueStats, error) {
	t := ms(at)
	// Queue names are "<scope>/<name>" with [a-z0-9._-] names, so "~" sorts after every one: a range scan, no LIKE escaping.
	return queryAll(ctx, c.db, func(r scanner) (store.QueueStats, error) {
		var s store.QueueStats
		var oldest sql.NullInt64
		err := r.Scan(&s.Queue, &s.Ready, &s.Delayed, &s.Inflight, &s.Dead, &oldest)
		if oldest.Valid {
			o := fromMS(oldest.Int64)
			s.OldestReadyAt = &o
		}
		return s, err
	}, `SELECT queue,
			COUNT(CASE WHEN state = 'ready' AND visible_at <= ? THEN 1 END),
			COUNT(CASE WHEN state = 'ready' AND visible_at > ? THEN 1 END),
			COUNT(CASE WHEN state = 'inflight' THEN 1 END),
			COUNT(CASE WHEN state = 'dead' THEN 1 END),
			MIN(CASE WHEN state = 'ready' THEN created_at END)
		FROM queue_messages WHERE queue >= ? AND queue < ? GROUP BY queue ORDER BY queue`, t, t, prefix, prefix+"~")
}

func (c *conn) RedriveQueueMessages(ctx context.Context, queue string, ids []string) (int, error) {
	var n int64
	err := c.write(ctx, func(c *conn) error {
		t := ms(now())
		q := `UPDATE queue_messages SET state = 'ready', attempts = 0, receipt = '', visible_at = ?, updated_at = ? WHERE queue = ? AND state = 'dead'`
		args := []any{t, t, queue}
		if len(ids) > 0 {
			q += ` AND id IN (` + placeholders(len(ids)) + `)`
			args = append(args, anys(ids)...)
		}
		res, err := c.db.ExecContext(ctx, q, args...)
		if err != nil {
			return mapErr(err)
		}
		n, _ = res.RowsAffected()
		return nil
	})
	return int(n), err
}

func (c *conn) PurgeQueueMessages(ctx context.Context, queue, state string) (int, error) {
	var n int64
	err := c.write(ctx, func(c *conn) error {
		res, err := c.db.ExecContext(ctx, `DELETE FROM queue_messages WHERE queue = ? AND (? = '' OR state = ?)`, queue, state, state)
		if err != nil {
			return mapErr(err)
		}
		n, _ = res.RowsAffected()
		return nil
	})
	return int(n), err
}
