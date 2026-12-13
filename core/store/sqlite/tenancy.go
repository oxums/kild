package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
)

// ---- workspaces ----

const workspaceCols = `id, name, slug, personal, created_at, updated_at`

func scanWorkspace(r scanner) (*domain.Workspace, error) {
	var w domain.Workspace
	var created, updated int64
	err := r.Scan(&w.ID, &w.Name, &w.Slug, &w.Personal, &created, &updated)
	w.CreatedAt, w.UpdatedAt = fromMS(created), fromMS(updated)
	return &w, err
}

func (c *conn) CreateWorkspace(ctx context.Context, w *domain.Workspace, owner string) error {
	if w.Name == "" {
		return invalid("workspace name is required")
	}
	if w.Slug == "" {
		w.Slug = domain.Slugify(w.Name)
	}
	if w.Slug == "" {
		return invalid("workspace slug is empty")
	}
	if w.ID == "" {
		w.ID = domain.NewID(domain.PrefixWorkspace)
	}
	w.CreatedAt, w.UpdatedAt = now(), now()
	return c.write(ctx, func(c *conn) error {
		if _, err := c.db.ExecContext(ctx, `INSERT INTO workspaces (`+workspaceCols+`) VALUES (?, ?, ?, ?, ?, ?)`,
			w.ID, w.Name, w.Slug, boolInt(w.Personal), ms(w.CreatedAt), ms(w.UpdatedAt)); err != nil {
			return mapErr(err)
		}
		if err := c.emit(ctx, domain.TopicWorkspace(w.ID), "workspace.created", w.ID, w); err != nil {
			return err
		}
		if owner == "" {
			return nil
		}
		return c.PutMembership(ctx, &domain.Membership{Scope: domain.MemberOfWorkspace, ScopeID: w.ID, UserID: owner, Role: string(domain.WorkspaceAdmin)})
	})
}

func (c *conn) GetWorkspace(ctx context.Context, id string) (*domain.Workspace, error) {
	return queryOne(ctx, c.db, scanWorkspace, `SELECT `+workspaceCols+` FROM workspaces WHERE id = ?`, id)
}

func (c *conn) ListWorkspaces(ctx context.Context, f store.WorkspaceFilter, p store.Page) (store.List[*domain.Workspace], error) {
	n := c.limit(p)
	ws, err := queryAll(ctx, c.db, scanWorkspace, `SELECT `+workspaceCols+` FROM workspaces w
		WHERE w.id > ? AND (? = '' OR EXISTS (
			SELECT 1 FROM memberships m WHERE m.user_id = ? AND (
				(m.scope = 'workspace' AND m.scope_id = w.id) OR
				(m.scope = 'project' AND m.scope_id IN (SELECT id FROM projects WHERE workspace_id = w.id)))))
		ORDER BY w.id LIMIT ?`, p.After, f.UserID, f.UserID, n+1)
	return page(ws, n, func(w *domain.Workspace) string { return w.ID }), err
}

func (c *conn) UpdateWorkspace(ctx context.Context, w *domain.Workspace) error {
	if w.Name == "" || w.Slug == "" {
		return invalid("workspace name and slug are required")
	}
	return c.write(ctx, func(c *conn) error {
		w.UpdatedAt = now()
		if err := mustAffect(c.db.ExecContext(ctx, `UPDATE workspaces SET name = ?, slug = ?, updated_at = ? WHERE id = ?`,
			w.Name, w.Slug, ms(w.UpdatedAt), w.ID)); err != nil {
			return err
		}
		return c.emit(ctx, domain.TopicWorkspace(w.ID), "workspace.updated", w.ID, w)
	})
}

func (c *conn) DeleteWorkspace(ctx context.Context, id string) error {
	return c.write(ctx, func(c *conn) error {
		if _, err := c.db.ExecContext(ctx, `DELETE FROM memberships WHERE (scope = 'workspace' AND scope_id = ?)
			OR (scope = 'project' AND scope_id IN (SELECT id FROM projects WHERE workspace_id = ?))`, id, id); err != nil {
			return mapErr(err)
		}
		projects, err := queryAll(ctx, c.db, func(r scanner) (string, error) {
			var p string
			return p, r.Scan(&p)
		}, `SELECT id FROM projects WHERE workspace_id = ?`, id)
		if err != nil {
			return err
		}
		for _, p := range projects {
			if err := c.shredProject(ctx, p); err != nil {
				return err
			}
		}
		if err := mustAffect(c.db.ExecContext(ctx, `DELETE FROM workspaces WHERE id = ?`, id)); err != nil {
			return err
		}
		return c.emit(ctx, domain.TopicWorkspace(id), "workspace.deleted", id, nil)
	})
}

// ---- memberships ----

const membershipCols = `scope, scope_id, user_id, role, created_at`

func scanMembership(r scanner) (*domain.Membership, error) {
	var m domain.Membership
	var created int64
	err := r.Scan(&m.Scope, &m.ScopeID, &m.UserID, &m.Role, &created)
	m.CreatedAt = fromMS(created)
	return &m, err
}

func membershipTopic(m *domain.Membership) string {
	if m.Scope == domain.MemberOfProject {
		return domain.TopicProject(m.ScopeID)
	}
	return domain.TopicWorkspace(m.ScopeID)
}

func (c *conn) PutMembership(ctx context.Context, m *domain.Membership) error {
	if !m.ValidRole() {
		return invalid("role %q is not valid for a %s", m.Role, m.Scope)
	}
	if m.CreatedAt.IsZero() {
		m.CreatedAt = now()
	}
	return c.write(ctx, func(c *conn) error {
		table := "workspaces"
		if m.Scope == domain.MemberOfProject {
			table = "projects"
		}
		var one int
		if err := c.db.QueryRowContext(ctx, `SELECT 1 FROM `+table+` WHERE id = ?`, m.ScopeID).Scan(&one); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return invalid("%s %s does not exist", m.Scope, m.ScopeID)
			}
			return mapErr(err)
		}
		if _, err := c.db.ExecContext(ctx, `INSERT INTO memberships (`+membershipCols+`) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (scope, scope_id, user_id) DO UPDATE SET role = excluded.role`,
			m.Scope, m.ScopeID, m.UserID, m.Role, ms(m.CreatedAt)); err != nil {
			return mapErr(err)
		}
		return c.Emit(
			store.NewEvent(ctx, membershipTopic(m), "membership.updated", m.UserID, m),
			store.NewEvent(ctx, domain.TopicUser(m.UserID), "membership.updated", m.ScopeID, m),
		)
	})
}

func (c *conn) DeleteMembership(ctx context.Context, scope domain.MemberScope, scopeID, userID string) error {
	m := &domain.Membership{Scope: scope, ScopeID: scopeID, UserID: userID}
	return c.write(ctx, func(c *conn) error {
		if err := mustAffect(c.db.ExecContext(ctx, `DELETE FROM memberships WHERE scope = ? AND scope_id = ? AND user_id = ?`, scope, scopeID, userID)); err != nil {
			return err
		}
		return c.Emit(
			store.NewEvent(ctx, membershipTopic(m), "membership.deleted", userID, m),
			store.NewEvent(ctx, domain.TopicUser(userID), "membership.deleted", scopeID, m),
		)
	})
}

func (c *conn) ListMemberships(ctx context.Context, f store.MembershipFilter) ([]*domain.Membership, error) {
	if f.ScopeID == "" && f.UserID == "" {
		return nil, invalid("filter by scope or by user")
	}
	return queryAll(ctx, c.db, scanMembership, `SELECT `+membershipCols+` FROM memberships
		WHERE (? = '' OR (scope = ? AND scope_id = ?)) AND (? = '' OR user_id = ?) ORDER BY created_at, user_id`,
		f.ScopeID, f.Scope, f.ScopeID, f.UserID, f.UserID)
}

func (c *conn) Roles(ctx context.Context, userID, workspaceID, projectID string) (domain.Roles, error) {
	var r domain.Roles
	err := c.db.QueryRowContext(ctx, `SELECT u.role,
		COALESCE((SELECT role FROM memberships WHERE scope = 'workspace' AND scope_id = ? AND user_id = u.id), ''),
		COALESCE((SELECT role FROM memberships WHERE scope = 'project' AND scope_id = ? AND user_id = u.id), '')
		FROM users u WHERE u.id = ? AND u.disabled_at IS NULL`, workspaceID, projectID, userID).Scan(&r.Instance, &r.Workspace, &r.Project)
	return r, mapErr(err)
}

// ---- projects ----

const projectCols = `id, workspace_id, name, description, icon, created_at, updated_at`

func scanProject(r scanner) (*domain.Project, error) {
	var p domain.Project
	var icon string
	var created, updated int64
	err := r.Scan(&p.ID, &p.WorkspaceID, &p.Name, &p.Description, &icon, &created, &updated)
	if err == nil {
		err = fromJSON(icon, &p.Icon)
	}
	p.CreatedAt, p.UpdatedAt = fromMS(created), fromMS(updated)
	return &p, err
}

func (c *conn) CreateProject(ctx context.Context, p *domain.Project) error {
	if p.Name == "" || p.WorkspaceID == "" {
		return invalid("project needs a name and a workspace")
	}
	if p.ID == "" {
		p.ID = domain.NewID(domain.PrefixProject)
	}
	p.CreatedAt, p.UpdatedAt = now(), now()
	return c.write(ctx, func(c *conn) error {
		if _, err := c.db.ExecContext(ctx, `INSERT INTO projects (`+projectCols+`) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			p.ID, p.WorkspaceID, p.Name, p.Description, toJSON(p.Icon), ms(p.CreatedAt), ms(p.UpdatedAt)); err != nil {
			return mapErr(err)
		}
		return c.emit(ctx, domain.TopicWorkspace(p.WorkspaceID), "project.created", p.ID, p)
	})
}

func (c *conn) GetProject(ctx context.Context, id string) (*domain.Project, error) {
	return queryOne(ctx, c.db, scanProject, `SELECT `+projectCols+` FROM projects WHERE id = ?`, id)
}

func (c *conn) ListProjects(ctx context.Context, f store.ProjectFilter, p store.Page) (store.List[*domain.Project], error) {
	n := c.limit(p)
	ps, err := queryAll(ctx, c.db, scanProject, `SELECT `+projectCols+` FROM projects p
		WHERE p.id > ? AND (? = '' OR p.workspace_id = ?) AND (? = '' OR EXISTS (
			SELECT 1 FROM memberships m WHERE m.user_id = ? AND (
				(m.scope = 'workspace' AND m.scope_id = p.workspace_id) OR (m.scope = 'project' AND m.scope_id = p.id))))
		ORDER BY p.id LIMIT ?`, p.After, f.WorkspaceID, f.WorkspaceID, f.UserID, f.UserID, n+1)
	return page(ps, n, func(p *domain.Project) string { return p.ID }), err
}

func (c *conn) UpdateProject(ctx context.Context, p *domain.Project) error {
	if p.Name == "" {
		return invalid("project name is required")
	}
	return c.write(ctx, func(c *conn) error {
		p.UpdatedAt = now()
		// workspace_id is read back so the event goes to the right topic whatever the caller passed.
		if err := c.db.QueryRowContext(ctx, `UPDATE projects SET name = ?, description = ?, icon = ?, updated_at = ? WHERE id = ? RETURNING workspace_id, created_at`,
			p.Name, p.Description, toJSON(p.Icon), ms(p.UpdatedAt), p.ID).Scan(&p.WorkspaceID, new(int64)); err != nil {
			return mapErr(err)
		}
		return c.Emit(
			store.NewEvent(ctx, domain.TopicWorkspace(p.WorkspaceID), "project.updated", p.ID, p),
			store.NewEvent(ctx, domain.TopicProject(p.ID), "project.updated", p.ID, p),
		)
	})
}

func (c *conn) DeleteProject(ctx context.Context, id string) error {
	return c.write(ctx, func(c *conn) error {
		var ws string
		if err := c.db.QueryRowContext(ctx, `DELETE FROM projects WHERE id = ? RETURNING workspace_id`, id).Scan(&ws); err != nil {
			return mapErr(err)
		}
		if _, err := c.db.ExecContext(ctx, `DELETE FROM memberships WHERE scope = 'project' AND scope_id = ?`, id); err != nil {
			return mapErr(err)
		}
		if err := c.shredProject(ctx, id); err != nil {
			return err
		}
		return c.Emit(
			store.NewEvent(ctx, domain.TopicWorkspace(ws), "project.deleted", id, nil),
			store.NewEvent(ctx, domain.TopicProject(id), "project.deleted", id, nil),
		)
	})
}

// shredProject deletes a project's data key (crypto-shredding: whatever was
// sealed with it, including copies in backups, can no longer be decrypted) and
// drops its unwrapped copy from memory.
func (c *conn) shredProject(ctx context.Context, id string) error {
	if _, err := c.db.ExecContext(ctx, `DELETE FROM data_keys WHERE scope = 'project' AND scope_id = ?`, id); err != nil {
		return mapErr(err)
	}
	if f, ok := c.s.sec.(interface{ Forget(secrets.Scope) }); ok {
		f.Forget(secrets.Project(id)) // harmless if the transaction rolls back: the key is unwrapped again on use
	}
	return nil
}

func (c *conn) Layout(ctx context.Context, projectID string) (map[string]domain.Position, error) {
	type row struct {
		id  string
		pos domain.Position
	}
	rows, err := queryAll(ctx, c.db, func(r scanner) (row, error) {
		var x row
		return x, r.Scan(&x.id, &x.pos.X, &x.pos.Y)
	}, `SELECT resource_id, x, y FROM canvas_positions WHERE project_id = ?`, projectID)
	out := make(map[string]domain.Position, len(rows))
	for _, r := range rows {
		out[r.id] = r.pos
	}
	return out, err
}

func (c *conn) SetPositions(ctx context.Context, projectID string, pos map[string]domain.Position) error {
	if len(pos) == 0 {
		return nil
	}
	return c.write(ctx, func(c *conn) error {
		t := ms(now())
		for id, p := range pos {
			if _, err := c.db.ExecContext(ctx, `INSERT INTO canvas_positions (project_id, resource_id, x, y, updated_at) VALUES (?, ?, ?, ?, ?)
				ON CONFLICT (project_id, resource_id) DO UPDATE SET x = excluded.x, y = excluded.y, updated_at = excluded.updated_at`,
				projectID, id, p.X, p.Y, t); err != nil {
				return mapErr(err)
			}
		}
		return c.emit(ctx, domain.TopicProject(projectID), "layout.updated", projectID, pos)
	})
}
