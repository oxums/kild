package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Invites (core/teams), single sign-on (core/sso) and the audit log
// (core/audit): those packages' Store interfaces, kept out of store.Ops so
// engines can add them on their own schedule. teams and sso import core/auth,
// so their interface checks live in their tests (an import here would cycle).

var _ audit.Store = (*conn)(nil)

// ---- invites ----

const inviteCols = `id, email, instance_role, workspace_id, workspace_role, project_id, project_role, note, token_hash, hint,
	created_by, created_at, expires_at, accepted_at, accepted_by, revoked_at`

func scanInvite(r scanner) (*domain.Invite, error) {
	var i domain.Invite
	var created, expires int64
	var accepted, revoked sql.NullInt64
	err := r.Scan(&i.ID, &i.Email, &i.InstanceRole, &i.WorkspaceID, &i.WorkspaceRole, &i.ProjectID, &i.ProjectRole, &i.Note, &i.TokenHash, &i.Hint,
		&i.CreatedBy, &created, &expires, &accepted, &i.AcceptedBy, &revoked)
	i.CreatedAt, i.ExpiresAt, i.AcceptedAt, i.RevokedAt = fromMS(created), fromMS(expires), ptrMS(accepted), ptrMS(revoked)
	return &i, err
}

func (c *conn) CreateInvite(ctx context.Context, i *domain.Invite) error {
	if i.TokenHash == "" || i.ExpiresAt.IsZero() {
		return invalid("an invite needs a token hash and an expiry")
	}
	if i.ID == "" {
		i.ID = domain.NewID(domain.PrefixInvite)
	}
	i.CreatedAt = now()
	return c.write(ctx, func(c *conn) error {
		_, err := c.db.ExecContext(ctx, `INSERT INTO invites (`+inviteCols+`) VALUES (`+placeholders(16)+`)`,
			i.ID, i.Email, i.InstanceRole, i.WorkspaceID, i.WorkspaceRole, i.ProjectID, i.ProjectRole, i.Note, i.TokenHash, i.Hint,
			i.CreatedBy, ms(i.CreatedAt), ms(i.ExpiresAt), nullMS(i.AcceptedAt), i.AcceptedBy, nullMS(i.RevokedAt))
		return mapErr(err)
	})
}

func (c *conn) GetInvite(ctx context.Context, id string) (*domain.Invite, error) {
	return queryOne(ctx, c.db, scanInvite, `SELECT `+inviteCols+` FROM invites WHERE id = ?`, id)
}

func (c *conn) GetInviteByHash(ctx context.Context, hash string) (*domain.Invite, error) {
	return queryOne(ctx, c.db, scanInvite, `SELECT `+inviteCols+` FROM invites WHERE token_hash = ?`, hash)
}

func (c *conn) ListInvites(ctx context.Context, f domain.InviteFilter) ([]*domain.Invite, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 500
	}
	if f.All {
		return queryAll(ctx, c.db, scanInvite, `SELECT `+inviteCols+` FROM invites ORDER BY id DESC LIMIT ?`, limit)
	}
	return queryAll(ctx, c.db, scanInvite, `SELECT `+inviteCols+` FROM invites WHERE workspace_id = ? ORDER BY id DESC LIMIT ?`, f.WorkspaceID, limit)
}

func (c *conn) AcceptInvite(ctx context.Context, id, userID string, at time.Time) error {
	return c.write(ctx, func(c *conn) error {
		res, err := c.db.ExecContext(ctx, `UPDATE invites SET accepted_at = ?, accepted_by = ?
			WHERE id = ? AND accepted_at IS NULL AND revoked_at IS NULL AND expires_at > ?`, ms(at), userID, id, ms(at))
		if err := mustAffect(res, err); errors.Is(err, store.ErrNotFound) {
			return store.ErrConflict
		} else {
			return err
		}
	})
}

func (c *conn) RevokeInvite(ctx context.Context, id string, at time.Time) error {
	return c.write(ctx, func(c *conn) error {
		res, err := c.db.ExecContext(ctx, `UPDATE invites SET revoked_at = ? WHERE id = ? AND accepted_at IS NULL AND revoked_at IS NULL`, ms(at), id)
		if err := mustAffect(res, err); errors.Is(err, store.ErrNotFound) {
			return store.ErrConflict
		} else {
			return err
		}
	})
}

func (c *conn) CountPendingInvites(ctx context.Context, workspaceID string, at time.Time) (int, error) {
	var n int
	err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM invites WHERE workspace_id = ? AND accepted_at IS NULL AND revoked_at IS NULL AND expires_at > ?`,
		workspaceID, ms(at)).Scan(&n)
	return n, mapErr(err)
}

// ---- SSO ----

const ssoCols = `id, kind, name, issuer, client_id, client_secret, source_instance, scopes, groups_claim, mappings, sync_remove, allowed_domains, auto_create, enabled, created_at, updated_at`

func scanSSO(r scanner) (*domain.SSOProvider, error) {
	var p domain.SSOProvider
	var scopes, mappings, domains string
	var syncRemove, autoCreate, enabled int
	var created, updated int64
	err := r.Scan(&p.ID, &p.Kind, &p.Name, &p.Issuer, &p.ClientID, &p.ClientSecret, &p.SourceInstanceID, &scopes, &p.GroupsClaim, &mappings, &syncRemove, &domains,
		&autoCreate, &enabled, &created, &updated)
	if err == nil {
		err = errors.Join(fromJSON(scopes, &p.Scopes), fromJSON(mappings, &p.Mappings), fromJSON(domains, &p.AllowedDomains))
	}
	if p.Mappings == nil {
		p.Mappings = []domain.GroupMapping{}
	}
	p.SyncRemove, p.AutoCreate, p.Enabled = syncRemove == 1, autoCreate == 1, enabled == 1
	p.CreatedAt, p.UpdatedAt = fromMS(created), fromMS(updated)
	return &p, err
}

func (c *conn) CreateSSOProvider(ctx context.Context, p *domain.SSOProvider) error {
	if p.ID == "" {
		p.ID = domain.NewID(domain.PrefixSSOProvider)
	}
	p.CreatedAt = now()
	p.UpdatedAt = p.CreatedAt
	return c.write(ctx, func(c *conn) error {
		_, err := c.db.ExecContext(ctx, `INSERT INTO sso_providers (`+ssoCols+`) VALUES (`+placeholders(16)+`)`,
			p.ID, p.Kind, p.Name, p.Issuer, p.ClientID, p.ClientSecret, p.SourceInstanceID, toJSON(nonNil(p.Scopes)), p.GroupsClaim, toJSON(nonNil(p.Mappings)),
			boolInt(p.SyncRemove), toJSON(nonNil(p.AllowedDomains)), boolInt(p.AutoCreate), boolInt(p.Enabled), ms(p.CreatedAt), ms(p.UpdatedAt))
		return mapErr(err)
	})
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func (c *conn) GetSSOProvider(ctx context.Context, id string) (*domain.SSOProvider, error) {
	return queryOne(ctx, c.db, scanSSO, `SELECT `+ssoCols+` FROM sso_providers WHERE id = ?`, id)
}

func (c *conn) ListSSOProviders(ctx context.Context) ([]*domain.SSOProvider, error) {
	return queryAll(ctx, c.db, scanSSO, `SELECT `+ssoCols+` FROM sso_providers ORDER BY id`)
}

func (c *conn) UpdateSSOProvider(ctx context.Context, p *domain.SSOProvider) error {
	p.UpdatedAt = now()
	return c.write(ctx, func(c *conn) error {
		res, err := c.db.ExecContext(ctx, `UPDATE sso_providers SET kind = ?, name = ?, issuer = ?, client_id = ?, client_secret = ?, source_instance = ?, scopes = ?,
			groups_claim = ?, mappings = ?, sync_remove = ?, allowed_domains = ?, auto_create = ?, enabled = ?, updated_at = ? WHERE id = ?`,
			p.Kind, p.Name, p.Issuer, p.ClientID, p.ClientSecret, p.SourceInstanceID, toJSON(nonNil(p.Scopes)), p.GroupsClaim, toJSON(nonNil(p.Mappings)),
			boolInt(p.SyncRemove), toJSON(nonNil(p.AllowedDomains)), boolInt(p.AutoCreate), boolInt(p.Enabled), ms(p.UpdatedAt), p.ID)
		return mustAffect(res, err)
	})
}

func (c *conn) DeleteSSOProvider(ctx context.Context, id string) error {
	return c.write(ctx, func(c *conn) error {
		res, err := c.db.ExecContext(ctx, `DELETE FROM sso_providers WHERE id = ?`, id)
		return mustAffect(res, err)
	})
}

const identityCols = `provider_id, subject, user_id, email, login, access_token, refresh_token, token_expires, created_at, last_login_at`

func scanIdentity(r scanner) (*domain.SSOIdentity, error) {
	var i domain.SSOIdentity
	var created, last int64
	var exp sql.NullInt64
	err := r.Scan(&i.ProviderID, &i.Subject, &i.UserID, &i.Email, &i.Login, &i.AccessToken, &i.RefreshToken, &exp, &created, &last)
	i.CreatedAt, i.LastLoginAt, i.TokenExpiresAt, i.HasToken = fromMS(created), fromMS(last), ptrMS(exp), i.AccessToken != ""
	return &i, err
}

func (c *conn) GetSSOIdentity(ctx context.Context, providerID, subject string) (*domain.SSOIdentity, error) {
	return queryOne(ctx, c.db, scanIdentity, `SELECT `+identityCols+` FROM sso_identities WHERE provider_id = ? AND subject = ?`, providerID, subject)
}

func (c *conn) ListSSOIdentities(ctx context.Context, userID string) ([]*domain.SSOIdentity, error) {
	return queryAll(ctx, c.db, scanIdentity, `SELECT `+identityCols+` FROM sso_identities WHERE user_id = ? ORDER BY provider_id`, userID)
}

// FindSSOIdentityByLogin finds who linked a provider login (GitHub push attribution).
func (c *conn) FindSSOIdentityByLogin(ctx context.Context, login string) (*domain.SSOIdentity, error) {
	return queryOne(ctx, c.db, scanIdentity, `SELECT `+identityCols+` FROM sso_identities WHERE login = ? COLLATE NOCASE ORDER BY last_login_at DESC LIMIT 1`, login)
}

// PutSSOIdentity upserts; empty tokens keep the stored ones.
func (c *conn) PutSSOIdentity(ctx context.Context, i *domain.SSOIdentity) error {
	t := now()
	if i.CreatedAt.IsZero() {
		i.CreatedAt = t
	}
	if i.LastLoginAt.IsZero() {
		i.LastLoginAt = t
	}
	return c.write(ctx, func(c *conn) error {
		_, err := c.db.ExecContext(ctx, `INSERT INTO sso_identities (`+identityCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (provider_id, subject) DO UPDATE SET user_id = excluded.user_id, email = excluded.email, login = excluded.login,
				access_token = CASE WHEN excluded.access_token = '' THEN access_token ELSE excluded.access_token END,
				refresh_token = CASE WHEN excluded.access_token = '' THEN refresh_token ELSE excluded.refresh_token END,
				token_expires = CASE WHEN excluded.access_token = '' THEN token_expires ELSE excluded.token_expires END,
				last_login_at = excluded.last_login_at`,
			i.ProviderID, i.Subject, i.UserID, i.Email, i.Login, i.AccessToken, i.RefreshToken, nullMS(i.TokenExpiresAt), ms(i.CreatedAt), ms(i.LastLoginAt))
		return mapErr(err)
	})
}

func (c *conn) DeleteSSOIdentity(ctx context.Context, providerID, subject string) error {
	return c.write(ctx, func(c *conn) error {
		res, err := c.db.ExecContext(ctx, `DELETE FROM sso_identities WHERE provider_id = ? AND subject = ?`, providerID, subject)
		return mustAffect(res, err)
	})
}

func (c *conn) MarkSSOSession(ctx context.Context, sessionID, providerID string) error {
	return c.write(ctx, func(c *conn) error {
		_, err := c.db.ExecContext(ctx, `INSERT OR REPLACE INTO sso_sessions (session_id, provider_id) VALUES (?, ?)`, sessionID, providerID)
		return mapErr(err)
	})
}

// ListSSOProviderIdentities returns everybody connected through one provider, the latest sign-in first.
func (c *conn) ListSSOProviderIdentities(ctx context.Context, providerID string) ([]*domain.SSOIdentity, error) {
	return queryAll(ctx, c.db, scanIdentity, `SELECT `+identityCols+` FROM sso_identities WHERE provider_id = ? ORDER BY last_login_at DESC, subject`, providerID)
}

const ssoSessions = `id IN (SELECT session_id FROM sso_sessions WHERE provider_id = ?)`

// ListSSOSessions returns the live sessions that came through one provider, of everybody.
func (c *conn) ListSSOSessions(ctx context.Context, providerID string) ([]*domain.Session, error) {
	return queryAll(ctx, c.db, scanSession, `SELECT `+sessionSel+` FROM sessions WHERE `+ssoSessions+` AND expires_at > ? ORDER BY last_seen_at DESC`, providerID, ms(now()))
}

// DeleteSSOSessions ends the sessions that came through one provider: of everybody (userID ""), or of one
// person. exceptID is kept.
func (c *conn) DeleteSSOSessions(ctx context.Context, providerID, userID, exceptID string) (int, error) {
	n := 0
	err := c.write(ctx, func(c *conn) error {
		gone, err := queryAll(ctx, c.db, func(r scanner) (*domain.Session, error) {
			var s domain.Session
			return &s, r.Scan(&s.ID, &s.UserID)
		}, `DELETE FROM sessions WHERE `+ssoSessions+` AND (? = '' OR user_id = ?) AND id <> ? RETURNING id, user_id`, providerID, userID, userID, exceptID)
		if err != nil {
			return err
		}
		n = len(gone)
		for _, s := range gone {
			if err := c.emit(ctx, domain.TopicUser(s.UserID), "session.deleted", s.ID, nil); err != nil {
				return err
			}
		}
		return nil
	})
	return n, err
}

func (c *conn) SSOSessionProvider(ctx context.Context, sessionID string) (string, error) {
	var p string
	err := c.db.QueryRowContext(ctx, `SELECT provider_id FROM sso_sessions WHERE session_id = ?`, sessionID).Scan(&p)
	return p, mapErr(err)
}

func (c *conn) GetSSOPolicy(ctx context.Context) (*domain.SSOPolicy, error) {
	var p domain.SSOPolicy
	var only int
	var at int64
	err := c.db.QueryRowContext(ctx, `SELECT sso_only, updated_by, updated_at FROM sso_policy WHERE id = 1`).Scan(&only, &p.UpdatedBy, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return &p, nil
	}
	p.SSOOnly, p.UpdatedAt = only == 1, fromMS(at)
	return &p, mapErr(err)
}

func (c *conn) PutSSOPolicy(ctx context.Context, p *domain.SSOPolicy) error {
	p.UpdatedAt = now()
	return c.write(ctx, func(c *conn) error {
		_, err := c.db.ExecContext(ctx, `INSERT INTO sso_policy (id, sso_only, updated_by, updated_at) VALUES (1, ?, ?, ?)
			ON CONFLICT (id) DO UPDATE SET sso_only = excluded.sso_only, updated_by = excluded.updated_by, updated_at = excluded.updated_at`,
			boolInt(p.SSOOnly), p.UpdatedBy, ms(p.UpdatedAt))
		return mapErr(err)
	})
}

// ---- audit log ----

const auditCols = `seq, id, time, actor_id, actor_kind, actor_name, token_id, ip, user_agent, action, target_kind, target_id, target_name,
	workspace_id, project_id, before_value, after_value, meta, prev_hash, hash`

func scanAudit(r scanner) (*domain.AuditEntry, error) {
	var e domain.AuditEntry
	var t int64
	var before, after, meta sql.NullString
	err := r.Scan(&e.Seq, &e.ID, &t, &e.ActorID, &e.ActorKind, &e.ActorName, &e.TokenID, &e.IP, &e.UserAgent, &e.Action, &e.TargetKind, &e.TargetID,
		&e.TargetName, &e.WorkspaceID, &e.ProjectID, &before, &after, &meta, &e.PrevHash, &e.Hash)
	e.Time, e.Before, e.After, e.Meta = fromMS(t), rawFrom(before), rawFrom(after), rawFrom(meta)
	return &e, err
}

func (c *conn) InsertAudit(ctx context.Context, e *domain.AuditEntry) error {
	if c.tx == nil {
		return errors.New("sqlite: InsertAudit outside a transaction")
	}
	var prev string
	var seq int64
	err := c.db.QueryRowContext(ctx, `SELECT hash FROM audit_log ORDER BY seq DESC LIMIT 1`).Scan(&prev)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return mapErr(err)
	}
	// AUTOINCREMENT never reuses a seq, so the next one is the sequence's value + 1 (also after pruning the newest rows).
	if err := c.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'audit_log'), 0)`).Scan(&seq); err != nil {
		return mapErr(err)
	}
	e.Seq, e.PrevHash = seq+1, prev
	e.Time = e.Time.UTC().Truncate(time.Millisecond)
	e.Hash = audit.HashEntry(e)
	_, err = c.db.ExecContext(ctx, `INSERT INTO audit_log (`+auditCols+`) VALUES (`+placeholders(20)+`)`,
		e.Seq, e.ID, ms(e.Time), e.ActorID, e.ActorKind, e.ActorName, e.TokenID, e.IP, e.UserAgent, e.Action, e.TargetKind, e.TargetID, e.TargetName,
		e.WorkspaceID, e.ProjectID, rawOrNil(e.Before), rawOrNil(e.After), rawOrNil(e.Meta), e.PrevHash, e.Hash)
	return mapErr(err)
}

func (c *conn) ListAudit(ctx context.Context, f audit.Filter, p store.Page) (store.List[*domain.AuditEntry], error) {
	limit := c.limit(p)
	var where []string
	var args []any
	add := func(cond string, v ...any) { where, args = append(where, cond), append(args, v...) }
	if p.After != "" {
		n, err := strconv.ParseInt(p.After, 10, 64)
		if err != nil {
			return store.List[*domain.AuditEntry]{}, invalid("after must be an audit seq")
		}
		add("seq < ?", n)
	}
	if f.ActorID != "" {
		add("actor_id = ?", f.ActorID)
	}
	if f.ActorKind != "" {
		add("actor_kind = ?", f.ActorKind)
	}
	if f.ID != "" {
		add("id = ?", f.ID)
	}
	switch a := strings.TrimSuffix(f.Action, "*"); {
	case a == "":
	case strings.HasSuffix(a, "."):
		add("action >= ? AND action < ?", a, a+"￿")
	default:
		add("action = ?", a)
	}
	if f.TargetKind != "" {
		add("target_kind = ?", f.TargetKind)
	}
	if f.TargetID != "" {
		add("target_id = ?", f.TargetID)
	}
	if f.WorkspaceID != "" {
		add("workspace_id = ?", f.WorkspaceID)
	}
	if f.ProjectID != "" {
		add("project_id = ?", f.ProjectID)
	}
	if !f.Since.IsZero() {
		add("time >= ?", ms(f.Since))
	}
	if !f.Until.IsZero() {
		add("time < ?", ms(f.Until))
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		like := "%" + strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(strings.ToLower(q)) + "%"
		add(`(lower(action) LIKE ? ESCAPE '\' OR lower(target_name) LIKE ? ESCAPE '\' OR lower(actor_name) LIKE ? ESCAPE '\' OR ip LIKE ? ESCAPE '\' OR target_id = ? OR actor_id = ?)`,
			like, like, like, like, q, q)
	}
	q := `SELECT ` + auditCols + ` FROM audit_log`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	items, err := queryAll(ctx, c.db, scanAudit, q+` ORDER BY seq DESC LIMIT ?`, append(args, limit+1)...)
	if err != nil {
		return store.List[*domain.AuditEntry]{}, err
	}
	return page(items, limit, func(e *domain.AuditEntry) string { return strconv.FormatInt(e.Seq, 10) }), nil
}

func (c *conn) AuditChain(ctx context.Context, from, to int64, limit int) ([]*domain.AuditEntry, error) {
	return queryAll(ctx, c.db, scanAudit, `SELECT `+auditCols+` FROM audit_log WHERE seq >= ? AND seq <= ? ORDER BY seq LIMIT ?`, from, to, limit)
}

func (c *conn) PruneAudit(ctx context.Context, before time.Time) (int, error) {
	var n int64
	err := c.write(ctx, func(c *conn) error {
		res, err := c.db.ExecContext(ctx, `DELETE FROM audit_log WHERE time < ?`, ms(before))
		if err == nil {
			n, _ = res.RowsAffected()
		}
		return mapErr(err)
	})
	return int(n), err
}
