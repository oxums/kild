package sqlite

import (
	"context"
	"time"

	"github.com/lu2000luk/kild/core/domain"
)

// ---- egress accounting (D89) ----

func (c *conn) RecordEgressUsage(ctx context.Context, rows []domain.EgressUsage) error {
	if len(rows) == 0 {
		return nil
	}
	for _, r := range rows {
		if r.ProjectID == "" || r.ResourceID == "" {
			return invalid("egress usage needs a project and a resource")
		}
	}
	return c.write(ctx, func(c *conn) error {
		// Plain VALUES and qualified columns: Postgres finds a bare column ambiguous
		// next to excluded, and the MySQL rewrite turns this into ON DUPLICATE KEY UPDATE.
		const q = `INSERT INTO egress_usage (project_id, environment_id, resource_id, hour, tx_bytes, rx_bytes)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (project_id, environment_id, resource_id, hour) DO UPDATE SET
				tx_bytes = egress_usage.tx_bytes + excluded.tx_bytes,
				rx_bytes = egress_usage.rx_bytes + excluded.rx_bytes`
		exists := map[string]bool{}
		for _, r := range rows {
			ok, seen := exists[r.ProjectID]
			if !seen { // a project deleted since the counters were read: drop its rows
				var n int
				if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM projects WHERE id = ?`, r.ProjectID).Scan(&n); err != nil {
					return mapErr(err)
				}
				ok = n > 0
				exists[r.ProjectID] = ok
			}
			if !ok {
				continue
			}
			if _, err := c.db.ExecContext(ctx, q, r.ProjectID, r.EnvironmentID, r.ResourceID, ms(r.Hour.UTC().Truncate(time.Hour)), int64(r.TxBytes), int64(r.RxBytes)); err != nil {
				return mapErr(err)
			}
		}
		return nil
	})
}

func (c *conn) EgressUsage(ctx context.Context, projectID string, since time.Time) ([]domain.EgressUsage, error) {
	return queryAll(ctx, c.db, func(r scanner) (domain.EgressUsage, error) {
		u := domain.EgressUsage{ProjectID: projectID}
		var hour, tx, rx int64
		err := r.Scan(&u.EnvironmentID, &u.ResourceID, &hour, &tx, &rx)
		u.Hour, u.TxBytes, u.RxBytes = fromMS(hour).UTC(), uint64(tx), uint64(rx)
		return u, err
	}, `SELECT environment_id, resource_id, hour, tx_bytes, rx_bytes FROM egress_usage WHERE project_id = ? AND hour >= ? ORDER BY hour, environment_id, resource_id`, projectID, ms(since))
}

func (c *conn) PruneEgressUsage(ctx context.Context, before time.Time) (int, error) {
	var n int64
	err := c.write(ctx, func(c *conn) error {
		res, err := c.db.ExecContext(ctx, `DELETE FROM egress_usage WHERE hour < ?`, ms(before))
		if err == nil {
			n, _ = res.RowsAffected()
		}
		return mapErr(err)
	})
	return int(n), err
}
