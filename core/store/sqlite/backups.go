package sqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
)

// Backup catalog (core/backup). Each row keeps its whole object as JSON in
// `data` (never queried inside, docs/08) next to the columns lists filter
// and sort on, so the three dialects stay close.

// ---- destinations ----

func scanDest(r scanner) (*store.BackupDestination, error) {
	var d store.BackupDestination
	var cfg string
	var isDefault int
	var created, updated int64
	err := r.Scan(&d.ID, &d.Name, &d.Kind, &cfg, &isDefault, &created, &updated)
	d.Config, d.IsDefault, d.CreatedAt, d.UpdatedAt = json.RawMessage(cfg), isDefault == 1, fromMS(created), fromMS(updated)
	return &d, err
}

const destCols = `id, name, kind, config, is_default, created_at, updated_at`

// destEvent emits a destination change with sealed values replaced by "set".
func (c *conn) destEvent(ctx context.Context, kind string, d *store.BackupDestination) error {
	light := *d
	var m map[string]any
	if json.Unmarshal(d.Config, &m) == nil {
		for k, v := range m {
			if s, ok := v.(string); ok && secrets.IsSealed(s) {
				m[k] = "set"
			}
		}
		light.Config, _ = json.Marshal(m)
	}
	return c.emit(ctx, domain.TopicInstance, kind, d.ID, &light)
}

func (c *conn) CreateBackupDestination(ctx context.Context, d *store.BackupDestination) error {
	if strings.TrimSpace(d.Name) == "" || d.Kind == "" {
		return invalid("a backup destination needs a name and a kind")
	}
	if len(d.Config) == 0 {
		d.Config = json.RawMessage(`{}`)
	}
	if d.ID == "" {
		d.ID = domain.NewID("bdst")
	}
	d.CreatedAt, d.UpdatedAt = now(), now()
	return c.write(ctx, func(c *conn) error {
		if d.IsDefault {
			if _, err := c.db.ExecContext(ctx, `UPDATE backup_destinations SET is_default = 0 WHERE is_default = 1`); err != nil {
				return mapErr(err)
			}
		}
		if _, err := c.db.ExecContext(ctx, `INSERT INTO backup_destinations (`+destCols+`) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			d.ID, d.Name, d.Kind, string(d.Config), boolInt(d.IsDefault), ms(d.CreatedAt), ms(d.UpdatedAt)); err != nil {
			return mapErr(err)
		}
		return c.destEvent(ctx, "backup_destination.created", d)
	})
}

func (c *conn) GetBackupDestination(ctx context.Context, id string) (*store.BackupDestination, error) {
	return queryOne(ctx, c.db, scanDest, `SELECT `+destCols+` FROM backup_destinations WHERE id = ?`, id)
}

func (c *conn) ListBackupDestinations(ctx context.Context) ([]*store.BackupDestination, error) {
	ds, err := queryAll(ctx, c.db, scanDest, `SELECT `+destCols+` FROM backup_destinations ORDER BY name, id`)
	if ds == nil {
		ds = []*store.BackupDestination{}
	}
	return ds, err
}

func (c *conn) UpdateBackupDestination(ctx context.Context, d *store.BackupDestination) error {
	if strings.TrimSpace(d.Name) == "" {
		return invalid("a backup destination needs a name")
	}
	d.UpdatedAt = now()
	return c.write(ctx, func(c *conn) error {
		if d.IsDefault {
			if _, err := c.db.ExecContext(ctx, `UPDATE backup_destinations SET is_default = 0 WHERE is_default = 1 AND id <> ?`, d.ID); err != nil {
				return mapErr(err)
			}
		}
		if err := mustAffect(c.db.ExecContext(ctx, `UPDATE backup_destinations SET name = ?, config = ?, is_default = ?, updated_at = ? WHERE id = ?`,
			d.Name, string(d.Config), boolInt(d.IsDefault), ms(d.UpdatedAt), d.ID)); err != nil {
			return err
		}
		cur, err := c.GetBackupDestination(ctx, d.ID)
		if err != nil {
			return err
		}
		*d = *cur
		return c.destEvent(ctx, "backup_destination.updated", d)
	})
}

func (c *conn) DeleteBackupDestination(ctx context.Context, id string) error {
	return c.write(ctx, func(c *conn) error {
		var n int
		if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM backups WHERE destination_id = ?`, id).Scan(&n); err != nil {
			return mapErr(err)
		}
		if n > 0 {
			return fmt.Errorf("%w: %d backups are stored at this destination; delete them first (or keep the destination so they stay restorable)", store.ErrConflict, n)
		}
		if err := mustAffect(c.db.ExecContext(ctx, `DELETE FROM backup_destinations WHERE id = ?`, id)); err != nil {
			return err
		}
		return c.emit(ctx, domain.TopicInstance, "backup_destination.deleted", id, map[string]string{"id": id})
	})
}

func (c *conn) BackupUsage(ctx context.Context) (map[string]store.BackupUsage, error) {
	type row struct {
		id string
		u  store.BackupUsage
	}
	rs, err := queryAll(ctx, c.db, func(r scanner) (row, error) {
		var x row
		return x, r.Scan(&x.id, &x.u.Bytes, &x.u.Count)
	}, `SELECT destination_id, COALESCE(SUM(stored_bytes), 0), COUNT(*) FROM backups WHERE state = ? GROUP BY destination_id`, store.BackupSucceeded)
	out := make(map[string]store.BackupUsage, len(rs))
	for _, x := range rs {
		out[x.id] = x.u
	}
	return out, err
}

// ---- policies ----

func scanPolicy(r scanner) (*store.BackupPolicy, error) {
	var p store.BackupPolicy
	var env, res, data string
	var updated int64
	if err := r.Scan(&env, &res, &data, &updated); err != nil {
		return nil, err
	}
	if err := fromJSON(data, &p); err != nil {
		return nil, err
	}
	p.EnvironmentID, p.ResourceID, p.UpdatedAt = env, res, fromMS(updated)
	return &p, nil
}

func (c *conn) PutBackupPolicy(ctx context.Context, p *store.BackupPolicy) error {
	if p.EnvironmentID == "" || p.ResourceID == "" {
		return invalid("a backup policy needs an environment and a resource")
	}
	p.UpdatedAt = now()
	return c.write(ctx, func(c *conn) error {
		if _, err := c.db.ExecContext(ctx, `INSERT INTO backup_policies (environment_id, resource_id, data, updated_at) VALUES (?, ?, ?, ?)
			ON CONFLICT (environment_id, resource_id) DO UPDATE SET data = excluded.data, updated_at = excluded.updated_at`,
			p.EnvironmentID, p.ResourceID, toJSON(p), ms(p.UpdatedAt)); err != nil {
			return mapErr(err)
		}
		return c.emit(ctx, domain.TopicEnv(p.EnvironmentID), "backup_policy.updated", p.ResourceID, p)
	})
}

func (c *conn) GetBackupPolicy(ctx context.Context, envID, resourceID string) (*store.BackupPolicy, error) {
	return queryOne(ctx, c.db, scanPolicy, `SELECT environment_id, resource_id, data, updated_at FROM backup_policies WHERE environment_id = ? AND resource_id = ?`, envID, resourceID)
}

func (c *conn) ListBackupPolicies(ctx context.Context, envIDs ...string) ([]*store.BackupPolicy, error) {
	q, args := `SELECT environment_id, resource_id, data, updated_at FROM backup_policies`, []any{}
	if len(envIDs) > 0 {
		q += ` WHERE environment_id IN (` + placeholders(len(envIDs)) + `)`
		args = anys(envIDs)
	}
	ps, err := queryAll(ctx, c.db, scanPolicy, q+` ORDER BY environment_id, resource_id`, args...)
	if ps == nil {
		ps = []*store.BackupPolicy{}
	}
	return ps, err
}

func (c *conn) DeleteBackupPolicy(ctx context.Context, envID, resourceID string) error {
	return c.write(ctx, func(c *conn) error {
		if err := mustAffect(c.db.ExecContext(ctx, `DELETE FROM backup_policies WHERE environment_id = ? AND resource_id = ?`, envID, resourceID)); err != nil {
			return err
		}
		return c.emit(ctx, domain.TopicEnv(envID), "backup_policy.updated", resourceID, map[string]any{"environmentId": envID, "resourceId": resourceID, "inherited": true})
	})
}

// ---- backups ----

const backupCols = `id, environment_id, resource_id, destination_id, state, cause, pinned, stored_bytes, data, created_at, updated_at`

func scanBackup(r scanner) (*store.Backup, error) {
	var b store.Backup
	var id, env, res, dest, state, cause, data string
	var pinned int
	var stored, created, updated int64
	if err := r.Scan(&id, &env, &res, &dest, &state, &cause, &pinned, &stored, &data, &created, &updated); err != nil {
		return nil, err
	}
	if err := fromJSON(data, &b); err != nil {
		return nil, err
	}
	b.ID, b.EnvironmentID, b.ResourceID, b.DestinationID, b.State, b.Trigger = id, env, res, dest, store.BackupState(state), cause
	b.Pinned, b.StoredBytes, b.CreatedAt, b.UpdatedAt = pinned == 1, stored, fromMS(created), fromMS(updated)
	if b.Tiers == nil {
		b.Tiers = []string{}
	}
	return &b, nil
}

func normalizeBackup(b *store.Backup) {
	if b.Tiers == nil {
		b.Tiers = []string{}
	}
	b.DurationMs = 0
	if b.StartedAt != nil && b.FinishedAt != nil {
		b.DurationMs = b.FinishedAt.Sub(*b.StartedAt).Milliseconds()
	}
}

func (c *conn) CreateBackup(ctx context.Context, b *store.Backup) error {
	if b.EnvironmentID == "" || b.ResourceID == "" {
		return invalid("a backup needs an environment and a resource")
	}
	if b.ID == "" {
		b.ID = domain.NewID("bkp")
	}
	if b.State == "" {
		b.State = store.BackupQueued
	}
	if b.CreatedBy == "" {
		b.CreatedBy = store.Actor(ctx)
	}
	b.CreatedAt, b.UpdatedAt = now(), now()
	normalizeBackup(b)
	return c.write(ctx, func(c *conn) error {
		if _, err := c.db.ExecContext(ctx, `INSERT INTO backups (`+backupCols+`) VALUES (`+placeholders(11)+`)`,
			b.ID, b.EnvironmentID, b.ResourceID, b.DestinationID, string(b.State), b.Trigger, boolInt(b.Pinned), b.StoredBytes, toJSON(b), ms(b.CreatedAt), ms(b.UpdatedAt)); err != nil {
			return mapErr(err)
		}
		return c.emit(ctx, domain.TopicEnv(b.EnvironmentID), "backup.created", b.ID, b)
	})
}

func (c *conn) GetBackup(ctx context.Context, id string) (*store.Backup, error) {
	return queryOne(ctx, c.db, scanBackup, `SELECT `+backupCols+` FROM backups WHERE id = ?`, id)
}

func (c *conn) GetBackups(ctx context.Context, ids []string) (map[string]*store.Backup, error) {
	out := map[string]*store.Backup{}
	if len(ids) == 0 {
		return out, nil
	}
	bs, err := queryAll(ctx, c.db, scanBackup, `SELECT `+backupCols+` FROM backups WHERE id IN (`+placeholders(len(ids))+`)`, anys(ids)...)
	for _, b := range bs {
		out[b.ID] = b
	}
	return out, err
}

func (c *conn) ListBackups(ctx context.Context, f store.BackupFilter, p store.Page) (store.List[*store.Backup], error) {
	n := c.limit(p)
	q := `SELECT ` + backupCols + ` FROM backups WHERE (? = '' OR id < ?) AND (? = '' OR environment_id = ?) AND (? = '' OR resource_id = ?) AND (? = '' OR destination_id = ?)`
	args := []any{p.After, p.After, f.EnvironmentID, f.EnvironmentID, f.ResourceID, f.ResourceID, f.DestinationID, f.DestinationID}
	if len(f.States) > 0 {
		q += ` AND state IN (` + placeholders(len(f.States)) + `)`
		args = append(args, anys(f.States)...)
	}
	bs, err := queryAll(ctx, c.db, scanBackup, q+` ORDER BY id DESC LIMIT ?`, append(args, n+1)...)
	return page(bs, n, func(b *store.Backup) string { return b.ID }), err
}

func (c *conn) UpdateBackup(ctx context.Context, b *store.Backup) error {
	b.UpdatedAt = now()
	normalizeBackup(b)
	return c.write(ctx, func(c *conn) error {
		if err := mustAffect(c.db.ExecContext(ctx, `UPDATE backups SET destination_id = ?, state = ?, cause = ?, pinned = ?, stored_bytes = ?, data = ?, updated_at = ? WHERE id = ?`,
			b.DestinationID, string(b.State), b.Trigger, boolInt(b.Pinned), b.StoredBytes, toJSON(b), ms(b.UpdatedAt), b.ID)); err != nil {
			return err
		}
		return c.emit(ctx, domain.TopicEnv(b.EnvironmentID), "backup.updated", b.ID, b)
	})
}

func (c *conn) DeleteBackup(ctx context.Context, id string) error {
	return c.write(ctx, func(c *conn) error {
		b, err := c.GetBackup(ctx, id)
		if err != nil {
			return err
		}
		if err := mustAffect(c.db.ExecContext(ctx, `DELETE FROM backups WHERE id = ?`, id)); err != nil {
			return err
		}
		return c.emit(ctx, domain.TopicEnv(b.EnvironmentID), "backup.deleted", id, map[string]string{"id": id, "environmentId": b.EnvironmentID, "resourceId": b.ResourceID})
	})
}

// ---- restores ----

const restoreCols = `id, backup_id, purpose, target_environment_id, state, data, work, created_at, updated_at`

func scanRestore(r scanner) (*store.Restore, error) {
	var x store.Restore
	var id, backupID, purpose, env, state, data, work string
	var created, updated int64
	if err := r.Scan(&id, &backupID, &purpose, &env, &state, &data, &work, &created, &updated); err != nil {
		return nil, err
	}
	if err := fromJSON(data, &x); err != nil {
		return nil, err
	}
	x.ID, x.BackupID, x.Purpose, x.TargetEnvironmentID, x.State = id, backupID, purpose, env, state
	x.CreatedAt, x.UpdatedAt = fromMS(created), fromMS(updated)
	if work != "" {
		x.Work = json.RawMessage(work)
	}
	if x.Steps == nil {
		x.Steps = []store.RestoreStep{}
	}
	return &x, nil
}

func (c *conn) CreateRestore(ctx context.Context, r *store.Restore) error {
	if r.BackupID == "" && r.Purpose != "upgrade" || r.TargetEnvironmentID == "" || r.TargetResourceID == "" {
		return invalid("a restore needs a backup (an upgrade does not) and a target environment and resource")
	}
	if r.ID == "" {
		r.ID = domain.NewID("rst")
	}
	if r.Purpose == "" {
		r.Purpose = "restore"
	}
	if r.State == "" {
		r.State = store.RestorePreparing
	}
	if r.CreatedBy == "" {
		r.CreatedBy = store.Actor(ctx)
	}
	if r.Steps == nil {
		r.Steps = []store.RestoreStep{}
	}
	r.CreatedAt, r.UpdatedAt = now(), now()
	return c.write(ctx, func(c *conn) error {
		if _, err := c.db.ExecContext(ctx, `INSERT INTO restores (`+restoreCols+`) VALUES (`+placeholders(9)+`)`,
			r.ID, r.BackupID, r.Purpose, r.TargetEnvironmentID, r.State, toJSON(r), string(r.Work), ms(r.CreatedAt), ms(r.UpdatedAt)); err != nil {
			return mapErr(err)
		}
		return c.emit(ctx, domain.TopicEnv(r.TargetEnvironmentID), "restore.created", r.ID, r)
	})
}

func (c *conn) GetRestore(ctx context.Context, id string) (*store.Restore, error) {
	return queryOne(ctx, c.db, scanRestore, `SELECT `+restoreCols+` FROM restores WHERE id = ?`, id)
}

func (c *conn) ListRestores(ctx context.Context, f store.RestoreFilter, p store.Page) (store.List[*store.Restore], error) {
	n := c.limit(p)
	q := `SELECT ` + restoreCols + ` FROM restores WHERE (? = '' OR id < ?) AND (? = '' OR target_environment_id = ?) AND (? = '' OR purpose = ?)`
	args := []any{p.After, p.After, f.EnvironmentID, f.EnvironmentID, f.Purpose, f.Purpose}
	if len(f.BackupIDs) > 0 {
		q += ` AND backup_id IN (` + placeholders(len(f.BackupIDs)) + `)`
		args = append(args, anys(f.BackupIDs)...)
	}
	if len(f.States) > 0 {
		q += ` AND state IN (` + placeholders(len(f.States)) + `)`
		args = append(args, anys(f.States)...)
	}
	rs, err := queryAll(ctx, c.db, scanRestore, q+` ORDER BY id DESC LIMIT ?`, append(args, n+1)...)
	return page(rs, n, func(r *store.Restore) string { return r.ID }), err
}

func (c *conn) UpdateRestore(ctx context.Context, r *store.Restore) error {
	r.UpdatedAt = now()
	if r.Steps == nil {
		r.Steps = []store.RestoreStep{}
	}
	return c.write(ctx, func(c *conn) error {
		if err := mustAffect(c.db.ExecContext(ctx, `UPDATE restores SET state = ?, data = ?, work = ?, updated_at = ? WHERE id = ?`,
			r.State, toJSON(r), string(r.Work), ms(r.UpdatedAt), r.ID)); err != nil {
			return err
		}
		return c.emit(ctx, domain.TopicEnv(r.TargetEnvironmentID), "restore.updated", r.ID, r)
	})
}
