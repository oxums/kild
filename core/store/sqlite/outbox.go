package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// ---- events ----

func scanEvent(r scanner) (domain.Event, error) {
	var e domain.Event
	var t int64
	var payload sql.NullString
	err := r.Scan(&e.Seq, &e.Topic, &e.Kind, &e.SubjectID, &e.ActorID, &t, &payload)
	e.Time, e.Payload = fromMS(t), rawFrom(payload)
	return e, err
}

func (c *conn) EventsAfter(ctx context.Context, after uint64, topics []string, limit int) ([]domain.Event, error) {
	if limit <= 0 {
		limit = c.limit(store.Page{Limit: 1 << 30})
	}
	q := `SELECT seq, topic, kind, subject_id, actor_id, time, payload FROM events WHERE seq > ?`
	args := []any{after}
	if len(topics) > 0 {
		q += ` AND topic IN (` + placeholders(len(topics)) + `)`
		args = append(args, anys(topics)...)
	}
	evs, err := queryAll(ctx, c.db, scanEvent, q+` ORDER BY seq LIMIT ?`, append(args, limit)...)
	if evs == nil {
		evs = []domain.Event{}
	}
	return evs, err
}

func (c *conn) EventsBefore(ctx context.Context, before uint64, topics []string, kind string, limit int) ([]domain.Event, error) {
	limit = c.limit(store.Page{Limit: limit})
	q := `SELECT seq, topic, kind, subject_id, actor_id, time, payload FROM events WHERE (? = 0 OR seq < ?) AND kind = ?`
	args := []any{before, before, kind}
	if len(topics) > 0 {
		q += ` AND topic IN (` + placeholders(len(topics)) + `)`
		args = append(args, anys(topics)...)
	}
	evs, err := queryAll(ctx, c.db, scanEvent, q+` ORDER BY seq DESC LIMIT ?`, append(args, limit)...)
	if evs == nil {
		evs = []domain.Event{}
	}
	return evs, err
}

func (c *conn) HeadSeq(ctx context.Context) (uint64, error) {
	// sqlite_sequence keeps the last seq even after every row is pruned.
	var seq uint64
	err := c.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'events'), 0)`).Scan(&seq)
	return seq, mapErr(err)
}

func (c *conn) OldestSeq(ctx context.Context) (uint64, error) {
	var seq uint64
	err := c.db.QueryRowContext(ctx, `SELECT COALESCE(MIN(seq), 0) FROM events`).Scan(&seq)
	return seq, mapErr(err)
}

func (c *conn) PruneEvents(ctx context.Context, before time.Time, keep int) (int, error) {
	var n int64
	err := c.write(ctx, func(c *conn) error {
		res, err := c.db.ExecContext(ctx, `DELETE FROM events WHERE time < ?
			AND seq <= COALESCE((SELECT seq FROM events ORDER BY seq DESC LIMIT 1 OFFSET ?), 0)`, ms(before), max(keep, 0))
		if err == nil {
			n, _ = res.RowsAffected()
		}
		return mapErr(err)
	})
	return int(n), err
}

// ---- jobs ----

const jobCols = `id, kind, args, state, priority, run_at, attempt, max_attempts, unique_key, lease_owner, lease_until, cancel_requested, last_error, created_at, updated_at, finished_at`

func scanJob(r scanner) (*domain.Job, error) {
	var j domain.Job
	var args sql.NullString
	var runAt, created, updated int64
	var lease, finished sql.NullInt64
	err := r.Scan(&j.ID, &j.Kind, &args, &j.State, &j.Priority, &runAt, &j.Attempt, &j.MaxAttempts, &j.UniqueKey, &j.LeaseOwner, &lease,
		&j.CancelRequested, &j.LastError, &created, &updated, &finished)
	j.Args, j.RunAt, j.LeaseUntil, j.FinishedAt = rawFrom(args), fromMS(runAt), ptrMS(lease), ptrMS(finished)
	j.CreatedAt, j.UpdatedAt = fromMS(created), fromMS(updated)
	return &j, err
}

func kindFilter(kinds []string) (string, []any) {
	if len(kinds) == 0 {
		return "", nil
	}
	return ` AND kind IN (` + placeholders(len(kinds)) + `)`, anys(kinds)
}

func (c *conn) EnqueueJob(ctx context.Context, j *domain.Job) (*domain.Job, bool, error) {
	if j.Kind == "" || j.MaxAttempts < 1 {
		return nil, false, invalid("job needs a kind and at least one attempt")
	}
	var out *domain.Job
	inserted := false
	err := c.write(ctx, func(c *conn) error {
		if j.UniqueKey != "" {
			existing, err := queryOne(ctx, c.db, scanJob, `SELECT `+jobCols+` FROM jobs WHERE unique_key = ? AND state IN ('pending', 'running')`, j.UniqueKey)
			if err == nil {
				out = existing
				return nil
			}
			if !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
		if j.ID == "" {
			j.ID = domain.NewID(domain.PrefixJob)
		}
		t := now()
		if j.RunAt.IsZero() {
			j.RunAt = t
		}
		j.RunAt = j.RunAt.UTC().Truncate(time.Millisecond)
		j.State, j.Attempt, j.LeaseOwner, j.LeaseUntil, j.CreatedAt, j.UpdatedAt = domain.JobPending, 0, "", nil, t, t
		if _, err := c.db.ExecContext(ctx, `INSERT INTO jobs (`+jobCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			j.ID, j.Kind, rawOrNil(j.Args), j.State, j.Priority, ms(j.RunAt), 0, j.MaxAttempts, j.UniqueKey, "", nil, 0, "", ms(t), ms(t), nil); err != nil {
			return mapErr(err)
		}
		c.tx.jobs = true
		out, inserted = j, true
		return nil
	})
	return out, inserted, err
}

func (c *conn) GetJob(ctx context.Context, id string) (*domain.Job, error) {
	return queryOne(ctx, c.db, scanJob, `SELECT `+jobCols+` FROM jobs WHERE id = ?`, id)
}

func (c *conn) ListJobs(ctx context.Context, f store.JobFilter, p store.Page) (store.List[*domain.Job], error) {
	n := c.limit(p)
	kf, args := kindFilter(f.Kinds)
	q := `SELECT ` + jobCols + ` FROM jobs WHERE (? = '' OR id < ?)` + kf
	args = append([]any{p.After, p.After}, args...)
	if len(f.States) > 0 {
		q += ` AND state IN (` + placeholders(len(f.States)) + `)`
		args = append(args, anys(f.States)...)
	}
	js, err := queryAll(ctx, c.db, scanJob, q+` ORDER BY id DESC LIMIT ?`, append(args, n+1)...)
	return page(js, n, func(j *domain.Job) string { return j.ID }), err
}

func (c *conn) ClaimJobs(ctx context.Context, owner string, kinds []string, n int, at time.Time, lease time.Duration) ([]*domain.Job, error) {
	if n <= 0 {
		return nil, nil
	}
	var out []*domain.Job
	err := c.write(ctx, func(c *conn) error {
		t := ms(at)
		kf, kargs := kindFilter(kinds)
		// Expired leases whose job asked to stop, or ran out of attempts, end here instead of running again.
		if _, err := c.db.ExecContext(ctx, `UPDATE jobs SET
			state = CASE WHEN cancel_requested = 1 THEN 'cancelled' ELSE 'failed' END,
			last_error = CASE WHEN cancel_requested = 1 THEN last_error ELSE 'lease expired after attempt ' || attempt || ' of ' || max_attempts END,
			lease_owner = '', lease_until = NULL, finished_at = ?, updated_at = ?
			WHERE state = 'running' AND lease_until < ? AND (cancel_requested = 1 OR attempt >= max_attempts)`+kf,
			append([]any{t, t, t}, kargs...)...); err != nil {
			return mapErr(err)
		}
		var err error
		out, err = queryAll(ctx, c.db, scanJob, `UPDATE jobs SET state = 'running', lease_owner = ?, lease_until = ?, attempt = attempt + 1, updated_at = ?
			WHERE id IN (SELECT id FROM jobs WHERE ((state = 'pending' AND run_at <= ?) OR (state = 'running' AND lease_until < ?))`+kf+`
				ORDER BY priority, run_at, id LIMIT ?)
			RETURNING `+jobCols, append(append([]any{owner, ms(at.Add(lease)), t, t, t}, kargs...), n)...)
		return err
	})
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Priority != b.Priority {
			return a.Priority < b.Priority
		}
		if !a.RunAt.Equal(b.RunAt) {
			return a.RunAt.Before(b.RunAt)
		}
		return a.ID < b.ID
	})
	return out, err
}

func (c *conn) ExtendJobLease(ctx context.Context, id, owner string, until time.Time) (bool, error) {
	var cancel bool
	err := c.write(ctx, func(c *conn) error {
		err := c.db.QueryRowContext(ctx, `UPDATE jobs SET lease_until = ?, updated_at = ? WHERE id = ? AND lease_owner = ? AND state = 'running' RETURNING cancel_requested`,
			ms(until), ms(now()), id, owner).Scan(&cancel)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: lease on job %s lost", store.ErrConflict, id)
		}
		return mapErr(err)
	})
	return cancel, err
}

func (c *conn) FinishJob(ctx context.Context, id, owner string, state domain.JobState, retryAt time.Time, errMsg string) error {
	if state == domain.JobRunning {
		return invalid("cannot finish a job as running")
	}
	return c.write(ctx, func(c *conn) error {
		t := ms(now())
		var finished any
		if state.Finished() {
			finished = t
		}
		res, err := c.db.ExecContext(ctx, `UPDATE jobs SET state = ?, lease_owner = '', lease_until = NULL,
			run_at = CASE WHEN ? = 'pending' THEN ? ELSE run_at END,
			last_error = ?, finished_at = ?, updated_at = ?
			WHERE id = ? AND lease_owner = ? AND state = 'running'`,
			state, state, ms(retryAt), errMsg, finished, t, id, owner)
		if err != nil {
			return mapErr(err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: lease on job %s lost", store.ErrConflict, id)
		}
		c.tx.jobs = c.tx.jobs || state == domain.JobPending
		return nil
	})
}

func (c *conn) CancelJob(ctx context.Context, id string) (*domain.Job, error) {
	var j *domain.Job
	err := c.write(ctx, func(c *conn) error {
		t := ms(now())
		var err error
		j, err = queryOne(ctx, c.db, scanJob, `UPDATE jobs SET
			state = CASE WHEN state = 'pending' THEN 'cancelled' ELSE state END,
			cancel_requested = CASE WHEN state = 'running' THEN 1 ELSE cancel_requested END,
			finished_at = CASE WHEN state = 'pending' THEN ? ELSE finished_at END,
			updated_at = ?
			WHERE id = ? RETURNING `+jobCols, t, t, id)
		return err
	})
	return j, err
}

func (c *conn) RetryJob(ctx context.Context, id string) (*domain.Job, error) {
	var j *domain.Job
	err := c.write(ctx, func(c *conn) error {
		t := ms(now())
		var err error
		j, err = queryOne(ctx, c.db, scanJob, `UPDATE jobs SET state = 'pending', run_at = ?, attempt = 0, cancel_requested = 0, finished_at = NULL, updated_at = ?
			WHERE id = ? AND state <> 'running' RETURNING `+jobCols, t, t, id)
		if errors.Is(err, store.ErrNotFound) {
			if _, gerr := c.GetJob(ctx, id); gerr != nil {
				return gerr
			}
			return fmt.Errorf("%w: job %s is running", store.ErrConflict, id)
		}
		if err == nil {
			c.tx.jobs = true
		}
		return mapErr(err) // a unique key now held by another unfinished job → ErrConflict
	})
	return j, err
}

func (c *conn) NextJobRunAt(ctx context.Context, kinds []string) (*time.Time, error) {
	kf, args := kindFilter(kinds)
	var v sql.NullInt64
	err := c.db.QueryRowContext(ctx, `SELECT MIN(t) FROM (
		SELECT MIN(run_at) AS t FROM jobs WHERE state = 'pending'`+kf+`
		UNION ALL SELECT MIN(lease_until) FROM jobs WHERE state = 'running'`+kf+`)`, append(args, args...)...).Scan(&v)
	return ptrMS(v), mapErr(err)
}

func (c *conn) PruneJobs(ctx context.Context, before time.Time) (int, error) {
	var n int64
	err := c.write(ctx, func(c *conn) error {
		res, err := c.db.ExecContext(ctx, `DELETE FROM jobs WHERE finished_at IS NOT NULL AND finished_at < ?`, ms(before))
		if err == nil {
			n, _ = res.RowsAffected()
		}
		return mapErr(err)
	})
	return int(n), err
}

// ---- config overrides ----

func (c *conn) ListOverrides(ctx context.Context, refs []config.Ref) ([]config.Override, error) {
	if len(refs) == 0 {
		return []config.Override{}, nil
	}
	conds := make([]string, len(refs))
	args := make([]any, 0, 2*len(refs))
	for i, r := range refs {
		conds[i] = `(scope = ? AND scope_id = ?)`
		args = append(args, r.Scope, r.ID)
	}
	rows, err := queryAll(ctx, c.db, func(r scanner) (config.Override, error) {
		var o config.Override
		var v string
		var at int64
		err := r.Scan(&o.Scope, &o.ID, &o.Key, &v, &o.UpdatedBy, &at)
		o.Value, o.UpdatedAt = json.RawMessage(v), fromMS(at)
		return o, err
	}, `SELECT scope, scope_id, key, value, updated_by, updated_at FROM config_overrides WHERE `+strings.Join(conds, " OR "), args...)
	if err != nil {
		return nil, err
	}
	return c.openOverrides(ctx, rows), nil
}

func configEvent(ctx context.Context, ref config.Ref, key string, value json.RawMessage) domain.Event {
	payload := map[string]any{"scope": ref.Scope, "id": ref.ID, "key": key}
	if d, ok := config.Lookup(key); ok && d.Secret {
		value = nil // secrets never travel in events
	}
	if value != nil {
		payload["value"] = value
	}
	return store.NewEvent(ctx, domain.TopicConfig(string(ref.Scope), ref.ID), "config.changed", key, payload)
}

func (c *conn) SetOverride(ctx context.Context, o config.Override) error {
	if o.UpdatedAt.IsZero() {
		o.UpdatedAt = now()
	}
	if o.UpdatedBy == "" {
		o.UpdatedBy = store.Actor(ctx)
	}
	return c.write(ctx, func(c *conn) error {
		stored, err := c.sealOverride(ctx, o.Ref, o.Key, o.Value) // secret settings are encrypted at rest
		if err != nil {
			return err
		}
		if _, err := c.db.ExecContext(ctx, `INSERT INTO config_overrides (scope, scope_id, key, value, updated_by, updated_at) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (scope, scope_id, key) DO UPDATE SET value = excluded.value, updated_by = excluded.updated_by, updated_at = excluded.updated_at`,
			o.Scope, o.ID, o.Key, string(stored), o.UpdatedBy, ms(o.UpdatedAt)); err != nil {
			return mapErr(err)
		}
		return c.Emit(configEvent(ctx, o.Ref, o.Key, o.Value))
	})
}

func (c *conn) DeleteOverride(ctx context.Context, ref config.Ref, key string) error {
	return c.write(ctx, func(c *conn) error {
		res, err := c.db.ExecContext(ctx, `DELETE FROM config_overrides WHERE scope = ? AND scope_id = ? AND key = ?`, ref.Scope, ref.ID, key)
		if err != nil {
			return mapErr(err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil // resetting an unset value is not an error
		}
		return c.Emit(configEvent(ctx, ref, key, nil))
	})
}
