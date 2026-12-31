package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// ---- deployments ----

const deployCols = `id, environment_id, resource_id, revision, state, step, attempt, lease_owner, lease_until, snapshot, image_digest, message, triggered_by, rollback_of, created_at, updated_at, finished_at`

// readCols adds the build window and the start, read from the transitions in the same query
// (indexed by deployment, so no N+1). Queries using it alias deployments as d.
const readCols = deployCols + `, (SELECT MIN(t.at) FROM deployment_transitions t WHERE t.deployment_id = d.id AND t.to_state = 'building'),
	(SELECT MIN(t.at) FROM deployment_transitions t WHERE t.deployment_id = d.id AND t.from_state = 'building'),
	(SELECT MIN(t.at) FROM deployment_transitions t WHERE t.deployment_id = d.id AND t.to_state IN ('deploying', 'active'))`

func scanDeployRead(r scanner) (*domain.Deployment, error) {
	var began, built, started sql.NullInt64
	d, err := scanDeployInto(r, &began, &built, &started)
	d.BuildStartedAt, d.BuildFinishedAt, d.DeployStartedAt = ptrMS(began), ptrMS(built), ptrMS(started)
	return d, err
}

func scanDeploy(r scanner) (*domain.Deployment, error) { return scanDeployInto(r) }

func scanDeployInto(r scanner, extra ...any) (*domain.Deployment, error) {
	var d domain.Deployment
	var lease, finished sql.NullInt64
	var snap sql.NullString
	var created, updated int64
	err := r.Scan(append([]any{&d.ID, &d.EnvironmentID, &d.ResourceID, &d.Revision, &d.State, &d.Step, &d.Attempt, &d.LeaseOwner, &lease, &snap,
		&d.ImageDigest, &d.Message, &d.TriggeredBy, &d.RollbackOf, &created, &updated, &finished}, extra...)...)
	d.LeaseUntil, d.FinishedAt, d.Snapshot = ptrMS(lease), ptrMS(finished), rawFrom(snap)
	d.CreatedAt, d.UpdatedAt = fromMS(created), fromMS(updated)
	return &d, err
}

// deployEvent leaves the snapshot out: it can be large and the page fetches it.
func (c *conn) deployEvent(ctx context.Context, kind string, d *domain.Deployment, from domain.DeploymentState) error {
	light := domain.DeploymentChange{Deployment: *d, From: from}
	light.Snapshot = nil
	if from != "" {
		light.ActorID = store.Actor(ctx)
	}
	return c.emit(ctx, domain.TopicEnv(d.EnvironmentID), kind, d.ID, &light)
}

func (c *conn) CreateDeployment(ctx context.Context, d *domain.Deployment) error {
	if d.EnvironmentID == "" || d.ResourceID == "" {
		return invalid("deployment needs an environment and a resource")
	}
	if d.State == "" {
		d.State = domain.DeployQueued
	}
	if d.ID == "" {
		d.ID = domain.NewID(domain.PrefixDeployment)
	}
	d.CreatedAt, d.UpdatedAt = now(), now()
	if d.TriggeredBy == "" {
		d.TriggeredBy = store.Actor(ctx)
	}
	return c.write(ctx, func(c *conn) error {
		if _, err := c.db.ExecContext(ctx, `INSERT INTO deployments (`+deployCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			d.ID, d.EnvironmentID, d.ResourceID, d.Revision, d.State, d.Step, d.Attempt, d.LeaseOwner, nullMS(d.LeaseUntil), rawOrNil(d.Snapshot),
			d.ImageDigest, d.Message, d.TriggeredBy, d.RollbackOf, ms(d.CreatedAt), ms(d.UpdatedAt), nullMS(d.FinishedAt)); err != nil {
			return mapErr(err)
		}
		if err := c.addTransition(ctx, &domain.DeploymentTransition{DeploymentID: d.ID, To: d.State, Step: d.Step, Message: d.Message, At: d.CreatedAt}); err != nil {
			return err
		}
		return c.deployEvent(ctx, "deployment.created", d, "")
	})
}

func (c *conn) addTransition(ctx context.Context, t *domain.DeploymentTransition) error {
	if t.ActorID == "" {
		t.ActorID = store.Actor(ctx)
	}
	_, err := c.db.ExecContext(ctx, `INSERT INTO deployment_transitions (deployment_id, from_state, to_state, step, message, actor_id, at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		t.DeploymentID, t.From, t.To, t.Step, t.Message, t.ActorID, ms(t.At))
	return mapErr(err)
}

func (c *conn) GetDeployment(ctx context.Context, id string) (*domain.Deployment, error) {
	return queryOne(ctx, c.db, scanDeployRead, `SELECT `+readCols+` FROM deployments d WHERE id = ?`, id)
}

func (c *conn) ListDeployments(ctx context.Context, f store.DeploymentFilter, p store.Page) (store.List[*domain.Deployment], error) {
	n := c.limit(p)
	q := `SELECT ` + readCols + ` FROM deployments d WHERE (? = '' OR id < ?) AND (? = '' OR environment_id = ?) AND (? = '' OR resource_id = ?)`
	args := []any{p.After, p.After, f.EnvironmentID, f.EnvironmentID, f.ResourceID, f.ResourceID}
	if len(f.States) > 0 {
		q += ` AND state IN (` + placeholders(len(f.States)) + `)`
		args = append(args, anys(f.States)...)
	}
	if len(f.IDs) > 0 {
		q += ` AND id IN (` + placeholders(len(f.IDs)) + `)`
		args = append(args, anys(f.IDs)...)
	}
	if f.Unfinished {
		q += ` AND finished_at IS NULL`
	}
	if f.Rollbacks {
		q += ` AND rollback_of <> ''`
	}
	if f.Latest { // deployments_resource (environment_id, resource_id, id) answers the subquery
		q += ` AND id = (SELECT MAX(x.id) FROM deployments x WHERE x.environment_id = d.environment_id AND x.resource_id = d.resource_id)`
	}
	ds, err := queryAll(ctx, c.db, scanDeployRead, q+` ORDER BY id DESC LIMIT ?`, append(args, n+1)...)
	return page(ds, n, func(d *domain.Deployment) string { return d.ID }), err
}

func (c *conn) TransitionDeployment(ctx context.Context, id string, from, to domain.DeploymentState, step, message string) (*domain.Deployment, error) {
	if !domain.CanTransition(from, to) {
		return nil, invalid("deployment cannot go from %s to %s", from, to)
	}
	var d *domain.Deployment
	err := c.write(ctx, func(c *conn) error {
		t := now()
		var finished any
		if to.Terminal() {
			finished = ms(t)
		}
		var err error
		d, err = queryOne(ctx, c.db, scanDeploy, `UPDATE deployments SET state = ?, step = ?, message = ?, updated_at = ?,
			finished_at = COALESCE(?, finished_at),
			lease_owner = CASE WHEN ? IS NULL THEN lease_owner ELSE '' END,
			lease_until = CASE WHEN ? IS NULL THEN lease_until ELSE NULL END
			WHERE id = ? AND state = ? RETURNING `+deployCols, to, step, message, ms(t), finished, finished, finished, id, from)
		if errors.Is(err, store.ErrNotFound) {
			cur, gerr := c.GetDeployment(ctx, id)
			if gerr != nil {
				return gerr
			}
			return fmt.Errorf("%w: deployment %s is %s, not %s", store.ErrConflict, id, cur.State, from)
		}
		if err != nil {
			return err
		}
		if err := c.addTransition(ctx, &domain.DeploymentTransition{DeploymentID: id, From: from, To: to, Step: step, Message: message, At: t}); err != nil {
			return err
		}
		return c.deployEvent(ctx, "deployment.state", d, from)
	})
	return d, err
}

func (c *conn) UpdateDeploymentProgress(ctx context.Context, d *domain.Deployment) error {
	return c.write(ctx, func(c *conn) error {
		d.UpdatedAt = now()
		if err := mustAffect(c.db.ExecContext(ctx, `UPDATE deployments SET step = ?, attempt = ?, lease_owner = ?, lease_until = ?, image_digest = ?, message = ?, updated_at = ?
			WHERE id = ? AND finished_at IS NULL`, d.Step, d.Attempt, d.LeaseOwner, nullMS(d.LeaseUntil), d.ImageDigest, d.Message, ms(d.UpdatedAt), d.ID)); err != nil {
			return err
		}
		cur, err := c.GetDeployment(ctx, d.ID)
		if err != nil {
			return err
		}
		*d = *cur
		return c.deployEvent(ctx, "deployment.progress", d, "")
	})
}

func (c *conn) SetDeploymentSnapshot(ctx context.Context, id string, snapshot json.RawMessage) error {
	return c.write(ctx, func(c *conn) error {
		return mustAffect(c.db.ExecContext(ctx, `UPDATE deployments SET snapshot = ?, updated_at = ? WHERE id = ? AND finished_at IS NULL`, rawOrNil(snapshot), ms(now()), id))
	})
}

func (c *conn) ListDeploymentTransitions(ctx context.Context, id string) ([]*domain.DeploymentTransition, error) {
	return queryAll(ctx, c.db, func(r scanner) (*domain.DeploymentTransition, error) {
		var t domain.DeploymentTransition
		var at int64
		err := r.Scan(&t.DeploymentID, &t.From, &t.To, &t.Step, &t.Message, &t.ActorID, &at)
		t.At = fromMS(at)
		return &t, err
	}, `SELECT deployment_id, from_state, to_state, step, message, actor_id, at FROM deployment_transitions WHERE deployment_id = ? ORDER BY id`, id)
}

func (c *conn) LatestDeployments(ctx context.Context, envID string) (map[string]*domain.Deployment, error) {
	ds, err := queryAll(ctx, c.db, scanDeployRead, `SELECT `+readCols+` FROM deployments d WHERE environment_id = ?
		AND id = (SELECT MAX(id) FROM deployments x WHERE x.environment_id = d.environment_id AND x.resource_id = d.resource_id)`, envID)
	out := make(map[string]*domain.Deployment, len(ds))
	for _, d := range ds {
		out[d.ResourceID] = d
	}
	return out, err
}

func (c *conn) LatestDeploymentsIn(ctx context.Context, envIDs []string) (map[string]map[string]*domain.Deployment, error) {
	out := map[string]map[string]*domain.Deployment{}
	if len(envIDs) == 0 {
		return out, nil
	}
	ds, err := queryAll(ctx, c.db, scanDeployRead, `SELECT `+readCols+` FROM deployments d WHERE environment_id IN (`+placeholders(len(envIDs))+`)
		AND id = (SELECT MAX(id) FROM deployments x WHERE x.environment_id = d.environment_id AND x.resource_id = d.resource_id)`, anys(envIDs)...)
	for _, d := range ds {
		if out[d.EnvironmentID] == nil {
			out[d.EnvironmentID] = map[string]*domain.Deployment{}
		}
		out[d.EnvironmentID][d.ResourceID] = d
	}
	return out, err
}

func (c *conn) ServingDeployments(ctx context.Context, envID string) (map[string]*domain.Deployment, error) {
	ds, err := queryAll(ctx, c.db, scanDeploy, `SELECT `+deployCols+` FROM deployments d WHERE environment_id = ?
		AND id = (SELECT MAX(id) FROM deployments x WHERE x.environment_id = d.environment_id AND x.resource_id = d.resource_id AND x.state IN ('active', 'sleeping'))`, envID)
	out := make(map[string]*domain.Deployment, len(ds))
	for _, d := range ds {
		out[d.ResourceID] = d
	}
	return out, err
}

func (c *conn) DeploymentsAt(ctx context.Context, envID string, at time.Time) (map[string]*domain.Deployment, error) {
	// One pass over the environment's transitions: a service that sleeps has thousands.
	// One that crashed before it ever ran is only a deployment that failed. What still
	// served counts before what had ended, and then the order they were written in: the
	// times go back when somebody sets the clock back.
	// The last column: it was ended, and no newer one was on its way to take its place.
	ds, err := queryAll(ctx, c.db, func(r scanner) (*domain.Deployment, error) {
		var then domain.DeploymentState
		var newer, ended int
		d, err := scanDeployInto(r, &then, &newer, &ended)
		if d.State, d.Behind = then, newer > 0; ended > 0 {
			d.State = domain.DeployRemoved
		}
		return d, err
	}, `SELECT `+deployCols+`, state_then,
		(SELECT COUNT(*) FROM deployments x WHERE x.environment_id = deployments.environment_id AND x.resource_id = deployments.resource_id
			AND x.id > deployments.id AND x.created_at <= ?),
		(SELECT COUNT(*) FROM deployment_transitions e WHERE e.deployment_id = deployments.id AND e.at <= ?
			AND e.from_state IN ('active', 'sleeping', 'paused') AND e.to_state IN ('draining', 'removed')
			AND NOT EXISTS (SELECT 1 FROM deployments x WHERE x.environment_id = deployments.environment_id AND x.resource_id = deployments.resource_id
				AND x.id > deployments.id AND x.created_at <= e.at
				AND NOT EXISTS (SELECT 1 FROM deployment_transitions o WHERE o.deployment_id = x.id AND o.at <= e.at
					AND o.to_state IN ('failed', 'crashed', 'skipped', 'cancelled', 'removed'))))
		FROM deployments JOIN (
		SELECT dep, state_then, ROW_NUMBER() OVER (PARTITION BY res ORDER BY served DESC, tid DESC) AS n FROM (
			SELECT d.id AS dep, d.resource_id AS res, t.id AS tid, t.to_state AS state_then,
				CASE WHEN t.to_state = 'crashed' OR EXISTS (SELECT 1 FROM deployment_transitions l WHERE l.deployment_id = d.id AND l.id > t.id AND l.at <= ?)
					THEN 0 ELSE 1 END AS served
			FROM deployments d JOIN deployment_transitions t ON t.deployment_id = d.id
			WHERE d.environment_id = ? AND t.at <= ? AND (t.to_state IN ('active', 'sleeping', 'paused')
				OR t.to_state = 'crashed' AND t.from_state IN ('active', 'sleeping', 'paused'))) s) r ON r.dep = id
		WHERE r.n = 1`, ms(at), ms(at), ms(at), envID, ms(at))
	out := make(map[string]*domain.Deployment, len(ds))
	for _, d := range ds {
		out[d.ResourceID] = d
	}
	return out, err
}

// ---- component instances ----

const componentCols = `id, kind, component, version, name, icon, config, config_version, node_id, is_default, enabled, created_at, updated_at`

func scanComponent(r scanner) (*domain.ComponentInstance, error) {
	var ci domain.ComponentInstance
	var cfg sql.NullString
	var icon string
	var created, updated int64
	err := r.Scan(&ci.ID, &ci.Kind, &ci.Component, &ci.Version, &ci.Name, &icon, &cfg, &ci.ConfigVersion, &ci.NodeID, &ci.IsDefault, &ci.Enabled, &created, &updated)
	if err == nil {
		err = fromJSON(icon, &ci.Icon)
	}
	ci.Config, ci.CreatedAt, ci.UpdatedAt = rawFrom(cfg), fromMS(created), fromMS(updated)
	return &ci, err
}

func (c *conn) CreateComponentInstance(ctx context.Context, ci *domain.ComponentInstance) error {
	if ci.Kind == "" || ci.Component == "" || ci.Name == "" {
		return invalid("component instance needs a kind, a component and a name")
	}
	if ci.ID == "" {
		ci.ID = domain.NewID(domain.PrefixComponent)
	}
	ci.CreatedAt, ci.UpdatedAt = now(), now()
	return c.write(ctx, func(c *conn) error {
		if _, err := c.db.ExecContext(ctx, `INSERT INTO component_instances (`+componentCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			ci.ID, ci.Kind, ci.Component, ci.Version, ci.Name, toJSON(ci.Icon), rawOrNil(ci.Config), ci.ConfigVersion, ci.NodeID, boolInt(ci.IsDefault), boolInt(ci.Enabled), ms(ci.CreatedAt), ms(ci.UpdatedAt)); err != nil {
			return mapErr(err)
		}
		return c.componentEvent(ctx, "component.created", ci.ID, ci)
	})
}

func (c *conn) componentEvent(ctx context.Context, kind, id string, v any) error {
	if ci, ok := v.(*domain.ComponentInstance); ok {
		cp := *ci
		cp.Config = nil // holds secrets (sealed or not): never in events; clients fetch the redacted config
		v = &cp
	}
	return c.Emit(store.NewEvent(ctx, domain.TopicInstance, kind, id, v), store.NewEvent(ctx, domain.TopicComponent(id), kind, id, v))
}

func (c *conn) GetComponentInstance(ctx context.Context, id string) (*domain.ComponentInstance, error) {
	return queryOne(ctx, c.db, scanComponent, `SELECT `+componentCols+` FROM component_instances WHERE id = ?`, id)
}

func (c *conn) ListComponentInstances(ctx context.Context, kind string) ([]*domain.ComponentInstance, error) {
	return queryAll(ctx, c.db, scanComponent, `SELECT `+componentCols+` FROM component_instances WHERE (? = '' OR kind = ?) ORDER BY kind, id`, kind, kind)
}

func (c *conn) UpdateComponentInstance(ctx context.Context, ci *domain.ComponentInstance) error {
	if ci.Name == "" {
		return invalid("component instance name is required")
	}
	return c.write(ctx, func(c *conn) error {
		ci.UpdatedAt = now()
		if err := mustAffect(c.db.ExecContext(ctx, `UPDATE component_instances SET component = ?, version = ?, name = ?, config = ?, config_version = ?, node_id = ?, enabled = ?, updated_at = ? WHERE id = ?`,
			ci.Component, ci.Version, ci.Name, rawOrNil(ci.Config), ci.ConfigVersion, ci.NodeID, boolInt(ci.Enabled), ms(ci.UpdatedAt), ci.ID)); err != nil {
			return err
		}
		return c.componentEvent(ctx, "component.updated", ci.ID, ci)
	})
}

func (c *conn) SetComponentInstanceIcon(ctx context.Context, id string, icon domain.Icon) error {
	if !icon.Valid() {
		return invalid("component icon needs a kind (emoji, lucide, svgl or upload) and a value, or neither for the catalog's icon")
	}
	return c.write(ctx, func(c *conn) error {
		if err := mustAffect(c.db.ExecContext(ctx, `UPDATE component_instances SET icon = ?, updated_at = ? WHERE id = ?`, toJSON(icon), ms(now()), id)); err != nil {
			return err
		}
		ci, err := c.GetComponentInstance(ctx, id)
		if err != nil {
			return err
		}
		return c.componentEvent(ctx, "component.updated", id, ci)
	})
}

func (c *conn) DeleteComponentInstance(ctx context.Context, id string) error {
	return c.write(ctx, func(c *conn) error {
		if err := mustAffect(c.db.ExecContext(ctx, `DELETE FROM component_instances WHERE id = ?`, id)); err != nil {
			return err
		}
		return c.componentEvent(ctx, "component.deleted", id, nil)
	})
}

func (c *conn) SetDefaultComponentInstance(ctx context.Context, kind, id string) error {
	return c.write(ctx, func(c *conn) error {
		if _, err := c.db.ExecContext(ctx, `UPDATE component_instances SET is_default = 0 WHERE kind = ? AND is_default = 1`, kind); err != nil {
			return mapErr(err)
		}
		if err := mustAffect(c.db.ExecContext(ctx, `UPDATE component_instances SET is_default = 1, updated_at = ? WHERE id = ? AND kind = ?`, ms(now()), id, kind)); err != nil {
			return err
		}
		return c.componentEvent(ctx, "component.default", id, map[string]string{"kind": kind, "id": id})
	})
}

func (c *conn) PutComponentGrant(ctx context.Context, g *domain.ComponentGrant) error {
	switch g.SubjectKind {
	case domain.GrantWorkspace, domain.GrantProject, domain.GrantUser:
	default:
		return invalid("unknown grant subject %q", g.SubjectKind)
	}
	if g.CreatedAt.IsZero() {
		g.CreatedAt = now()
	}
	return c.write(ctx, func(c *conn) error {
		if _, err := c.db.ExecContext(ctx, `INSERT INTO component_grants (instance_id, subject_kind, subject_id, created_at) VALUES (?, ?, ?, ?)
			ON CONFLICT DO NOTHING`, g.InstanceID, g.SubjectKind, g.SubjectID, ms(g.CreatedAt)); err != nil {
			return mapErr(err)
		}
		return c.componentEvent(ctx, "component.grant_added", g.InstanceID, g)
	})
}

func (c *conn) DeleteComponentGrant(ctx context.Context, g *domain.ComponentGrant) error {
	return c.write(ctx, func(c *conn) error {
		if err := mustAffect(c.db.ExecContext(ctx, `DELETE FROM component_grants WHERE instance_id = ? AND subject_kind = ? AND subject_id = ?`,
			g.InstanceID, g.SubjectKind, g.SubjectID)); err != nil {
			return err
		}
		return c.componentEvent(ctx, "component.grant_removed", g.InstanceID, g)
	})
}

func (c *conn) ListComponentGrants(ctx context.Context, instanceIDs ...string) ([]*domain.ComponentGrant, error) {
	q := `SELECT instance_id, subject_kind, subject_id, created_at FROM component_grants`
	if len(instanceIDs) > 0 {
		q += ` WHERE instance_id IN (` + placeholders(len(instanceIDs)) + `)`
	}
	return queryAll(ctx, c.db, func(r scanner) (*domain.ComponentGrant, error) {
		var g domain.ComponentGrant
		var at int64
		err := r.Scan(&g.InstanceID, &g.SubjectKind, &g.SubjectID, &at)
		g.CreatedAt = fromMS(at)
		return &g, err
	}, q+` ORDER BY instance_id, subject_kind, subject_id`, anys(instanceIDs)...)
}
