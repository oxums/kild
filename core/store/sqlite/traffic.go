package sqlite

import (
	"context"
	"time"

	"github.com/lu2000luk/kild/core/domain"
)

// ---- observed wire traffic (D42) ----

func (c *conn) RecordWireTraffic(ctx context.Context, rows []domain.WireTraffic) error {
	if len(rows) == 0 {
		return nil
	}
	for _, r := range rows {
		if r.EnvironmentID == "" || r.A == "" || r.A >= r.B {
			return invalid("wire traffic needs an environment and a < b")
		}
	}
	return c.write(ctx, func(c *conn) error {
		const q = `INSERT INTO wire_traffic (environment_id, a, b, last_seen, bytes_a_to_b, bytes_b_to_a)
			SELECT ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM environments WHERE id = ?)
			ON CONFLICT (environment_id, a, b) DO UPDATE SET
				last_seen = MAX(last_seen, excluded.last_seen),
				bytes_a_to_b = bytes_a_to_b + excluded.bytes_a_to_b,
				bytes_b_to_a = bytes_b_to_a + excluded.bytes_b_to_a`
		for _, r := range rows {
			// An environment deleted since the observation is skipped, not an error.
			if _, err := c.db.ExecContext(ctx, q, r.EnvironmentID, r.A, r.B, ms(r.LastSeen), int64(r.BytesAToB), int64(r.BytesBToA), r.EnvironmentID); err != nil {
				return mapErr(err)
			}
		}
		return nil
	})
}

func (c *conn) WireTraffic(ctx context.Context, envID string, since time.Time) ([]domain.WireTraffic, error) {
	return queryAll(ctx, c.db, func(r scanner) (domain.WireTraffic, error) {
		w := domain.WireTraffic{EnvironmentID: envID}
		var seen, ab, ba int64
		err := r.Scan(&w.A, &w.B, &seen, &ab, &ba)
		w.LastSeen, w.BytesAToB, w.BytesBToA = fromMS(seen), uint64(ab), uint64(ba)
		return w, err
	}, `SELECT a, b, last_seen, bytes_a_to_b, bytes_b_to_a FROM wire_traffic WHERE environment_id = ? AND last_seen >= ? ORDER BY a, b`, envID, ms(since))
}

func (c *conn) PruneWireTraffic(ctx context.Context, before time.Time) (int, error) {
	var n int64
	err := c.write(ctx, func(c *conn) error {
		res, err := c.db.ExecContext(ctx, `DELETE FROM wire_traffic WHERE last_seen < ?`, ms(before))
		if err == nil {
			n, _ = res.RowsAffected()
		}
		return mapErr(err)
	})
	return int(n), err
}
