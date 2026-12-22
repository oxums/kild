package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/lu2000luk/kild/core/store"
)

// ---- placement and volume leases (D356) ----
// Every change names the generation it was decided on. Someone else's decision
// in between makes it an ErrConflict and changes nothing.

const placementCols = `workload, deployment_id, environment_id, resource_id, replica, node, backend, bound, generation, state, detail, updated_at`

func scanPlacement(r scanner) (store.Placement, error) {
	var x store.Placement
	var gen, updated int64
	var detail string
	err := r.Scan(&x.Workload, &x.DeploymentID, &x.EnvironmentID, &x.ResourceID, &x.Replica, &x.Node, &x.Backend, &x.Bound, &gen, &x.State, &detail, &updated)
	x.Generation, x.Detail, x.UpdatedAt = uint64(gen), json.RawMessage(detail), fromMS(updated) //nolint:gosec // counted up from 1
	return x, err
}

func (c *conn) Placements(ctx context.Context) ([]store.Placement, error) {
	return queryAll(ctx, c.db, scanPlacement, `SELECT `+placementCols+` FROM placements ORDER BY workload`)
}

func (c *conn) PutPlacement(ctx context.Context, p *store.Placement, was uint64) error {
	if p.Workload == "" || p.DeploymentID == "" || p.Generation == 0 || p.Generation < was {
		return invalid("placement of %q needs a workload, a deployment and a generation that does not go back", p.Workload)
	}
	p.UpdatedAt = now()
	return c.write(ctx, func(c *conn) error {
		return swap(c.db.ExecContext(ctx, caseWas(was,
			`INSERT INTO placements (deployment_id, environment_id, resource_id, replica, node, backend, bound, generation, state, detail, updated_at, workload) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			`UPDATE placements SET deployment_id = ?, environment_id = ?, resource_id = ?, replica = ?, node = ?, backend = ?, bound = ?, generation = ?, state = ?, detail = ?, updated_at = ? WHERE workload = ? AND generation = ?`),
			withWas(was, p.DeploymentID, p.EnvironmentID, p.ResourceID, p.Replica, p.Node, p.Backend, boolInt(p.Bound), int64(p.Generation), p.State, orObject(p.Detail), ms(p.UpdatedAt), p.Workload)...)) //nolint:gosec // counted up from 1
	})
}

func (c *conn) DeletePlacements(ctx context.Context, workloads ...string) error {
	if len(workloads) == 0 {
		return nil
	}
	return c.write(ctx, func(c *conn) error {
		_, err := c.db.ExecContext(ctx, `DELETE FROM placements WHERE workload IN (`+placeholders(len(workloads))+`)`, anys(workloads)...)
		return err
	})
}

const leaseCols = `volume, environment_id, resource_id, node, generation, state, detail, updated_at`

func scanLease(r scanner) (store.VolumeLease, error) {
	var x store.VolumeLease
	var gen, updated int64
	var detail string
	err := r.Scan(&x.Volume, &x.EnvironmentID, &x.ResourceID, &x.Node, &gen, &x.State, &detail, &updated)
	x.Generation, x.Detail, x.UpdatedAt = uint64(gen), json.RawMessage(detail), fromMS(updated) //nolint:gosec // counted up from 1
	return x, err
}

func (c *conn) VolumeLeases(ctx context.Context) ([]store.VolumeLease, error) {
	return queryAll(ctx, c.db, scanLease, `SELECT `+leaseCols+` FROM volume_leases ORDER BY volume`)
}

func (c *conn) PutVolumeLease(ctx context.Context, l *store.VolumeLease, was uint64) error {
	if l.Volume == "" || l.Node == "" && l.State != store.LeaseGone || l.Generation == 0 || l.Generation < was {
		return invalid("lease of volume %q needs a machine and a generation that does not go back", l.Volume)
	}
	l.UpdatedAt = now()
	return c.write(ctx, func(c *conn) error {
		return swap(c.db.ExecContext(ctx, caseWas(was,
			`INSERT INTO volume_leases (environment_id, resource_id, node, generation, state, detail, updated_at, volume) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			`UPDATE volume_leases SET environment_id = ?, resource_id = ?, node = ?, generation = ?, state = ?, detail = ?, updated_at = ? WHERE volume = ? AND generation = ?`),
			withWas(was, l.EnvironmentID, l.ResourceID, l.Node, int64(l.Generation), l.State, orObject(l.Detail), ms(l.UpdatedAt), l.Volume)...)) //nolint:gosec // counted up from 1
	})
}

func (c *conn) DeleteVolumeLease(ctx context.Context, volume string, was uint64) error {
	return c.write(ctx, func(c *conn) error {
		return swap(c.db.ExecContext(ctx, `DELETE FROM volume_leases WHERE volume = ? AND generation = ?`, volume, int64(was))) //nolint:gosec // counted up from 1
	})
}

func caseWas(was uint64, insert, update string) string {
	if was == 0 {
		return insert
	}
	return update
}

func withWas(was uint64, args ...any) []any {
	if was == 0 {
		return args
	}
	return append(args, int64(was)) //nolint:gosec // counted up from 1
}

func orObject(j json.RawMessage) string {
	if len(j) == 0 {
		return "{}"
	}
	return string(j)
}

// swap turns "no such row" of a compare-and-swap into the conflict it is.
func swap(res sql.Result, err error) error {
	if err = mustAffect(res, err); errors.Is(err, store.ErrNotFound) {
		return store.ErrConflict
	}
	return err
}
