package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// ---- instance ----

func (c *conn) GetInstance(ctx context.Context) (*domain.Instance, error) {
	return queryOne(ctx, c.db, func(r scanner) (*domain.Instance, error) {
		var i domain.Instance
		var done, saved sql.NullInt64
		var created, updated int64
		err := r.Scan(&i.ID, &i.Name, &i.SetupTokenHash, &done, &saved, &i.RegistrationOpen, &created, &updated)
		i.SetupCompletedAt, i.RecoveryKeySavedAt, i.CreatedAt, i.UpdatedAt = ptrMS(done), ptrMS(saved), fromMS(created), fromMS(updated)
		return &i, err
	}, `SELECT id, name, setup_token_hash, setup_completed_at, recovery_saved_at, registration_open, created_at, updated_at FROM instance LIMIT 1`)
}

func (c *conn) UpdateInstance(ctx context.Context, i *domain.Instance) error {
	return c.write(ctx, func(c *conn) error {
		i.UpdatedAt = now()
		if err := mustAffect(c.db.ExecContext(ctx,
			`UPDATE instance SET name = ?, setup_token_hash = ?, setup_completed_at = ?, recovery_saved_at = ?, registration_open = ?, updated_at = ? WHERE id = ?`,
			i.Name, i.SetupTokenHash, nullMS(i.SetupCompletedAt), nullMS(i.RecoveryKeySavedAt), boolInt(i.RegistrationOpen), ms(i.UpdatedAt), i.ID)); err != nil {
			return err
		}
		return c.emit(ctx, domain.TopicInstance, "instance.updated", i.ID, i)
	})
}

// ---- users ----

const userCols = `id, email, name, avatar_url, password_hash, role, personal_workspace_id, disabled_at, last_seen_at, created_at, updated_at`

func scanUser(r scanner) (*domain.User, error) {
	var u domain.User
	var disabled, seen sql.NullInt64
	var created, updated int64
	err := r.Scan(&u.ID, &u.Email, &u.Name, &u.AvatarURL, &u.PasswordHash, &u.Role, &u.PersonalWorkspaceID, &disabled, &seen, &created, &updated)
	u.DisabledAt, u.LastSeenAt, u.CreatedAt, u.UpdatedAt = ptrMS(disabled), ptrMS(seen), fromMS(created), fromMS(updated)
	return &u, err
}

func normEmail(e string) string { return strings.ToLower(strings.TrimSpace(e)) }

func (c *conn) CreateUser(ctx context.Context, u *domain.User) error {
	if u.Email = normEmail(u.Email); u.Email == "" {
		return invalid("email is required")
	}
	if u.Role == "" {
		u.Role = domain.InstanceUser
	}
	if !u.Role.Valid() {
		return invalid("unknown instance role %q", u.Role)
	}
	if u.ID == "" {
		u.ID = domain.NewID(domain.PrefixUser)
	}
	u.CreatedAt, u.UpdatedAt = now(), now()
	return c.write(ctx, func(c *conn) error {
		if _, err := c.db.ExecContext(ctx, `INSERT INTO users (`+userCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			u.ID, u.Email, u.Name, u.AvatarURL, u.PasswordHash, u.Role, u.PersonalWorkspaceID,
			nullMS(u.DisabledAt), nullMS(u.LastSeenAt), ms(u.CreatedAt), ms(u.UpdatedAt)); err != nil {
			return mapErr(err)
		}
		return c.emit(ctx, domain.TopicInstance, "user.created", u.ID, u)
	})
}

func (c *conn) GetUser(ctx context.Context, id string) (*domain.User, error) {
	return queryOne(ctx, c.db, scanUser, `SELECT `+userCols+` FROM users WHERE id = ?`, id)
}

func (c *conn) GetUserByEmail(ctx context.Context, email string) (*domain.User, error) {
	return queryOne(ctx, c.db, scanUser, `SELECT `+userCols+` FROM users WHERE email = ?`, normEmail(email))
}

func (c *conn) GetUsers(ctx context.Context, ids []string) (map[string]*domain.User, error) {
	out := make(map[string]*domain.User, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	users, err := queryAll(ctx, c.db, scanUser, `SELECT `+userCols+` FROM users WHERE id IN (`+placeholders(len(ids))+`)`, anys(ids)...)
	for _, u := range users {
		out[u.ID] = u
	}
	return out, err
}

func (c *conn) ListUsers(ctx context.Context, p store.Page) (store.List[*domain.User], error) {
	n := c.limit(p)
	users, err := queryAll(ctx, c.db, scanUser, `SELECT `+userCols+` FROM users WHERE id > ? ORDER BY id LIMIT ?`, p.After, n+1)
	return page(users, n, func(u *domain.User) string { return u.ID }), err
}

// UpdateUser leaves the password alone: whoever read u before it changed would bring the old one back.
func (c *conn) UpdateUser(ctx context.Context, u *domain.User) error {
	if u.Email = normEmail(u.Email); u.Email == "" {
		return invalid("email is required")
	}
	if !u.Role.Valid() {
		return invalid("unknown instance role %q", u.Role)
	}
	return c.write(ctx, func(c *conn) error {
		u.UpdatedAt = now()
		if err := mustAffect(c.db.ExecContext(ctx,
			`UPDATE users SET email = ?, name = ?, avatar_url = ?, role = ?, personal_workspace_id = ?, disabled_at = ?, last_seen_at = ?, updated_at = ? WHERE id = ?`,
			u.Email, u.Name, u.AvatarURL, u.Role, u.PersonalWorkspaceID, nullMS(u.DisabledAt), nullMS(u.LastSeenAt), ms(u.UpdatedAt), u.ID)); err != nil {
			return err
		}
		return c.emit(ctx, domain.TopicInstance, "user.updated", u.ID, u)
	})
}

func (c *conn) SetPasswordHash(ctx context.Context, userID, was, hash string) error {
	return c.write(ctx, func(c *conn) error {
		err := mustAffect(c.db.ExecContext(ctx, `UPDATE users SET password_hash = ?, updated_at = ? WHERE id = ? AND password_hash = ?`, hash, ms(now()), userID, was))
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("%w: this password was changed a moment ago", store.ErrConflict)
		}
		if err != nil {
			return err
		}
		return c.emit(ctx, domain.TopicInstance, "user.updated", userID, nil)
	})
}

func (c *conn) DeleteUser(ctx context.Context, id string) error {
	return c.write(ctx, func(c *conn) error {
		if err := mustAffect(c.db.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, id)); err != nil {
			return err
		}
		return c.emit(ctx, domain.TopicInstance, "user.deleted", id, nil)
	})
}

func (c *conn) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return n, mapErr(err)
}

// ---- sessions ----

const sessionCols = `id, user_id, token_hash, ip, user_agent, created_at, last_seen_at, expires_at`

// sessionSel reads a session with the sign-in provider it came through, in the one query every request makes.
const sessionSel = sessionCols + `, COALESCE((SELECT provider_id FROM sso_sessions WHERE session_id = sessions.id), '')`

func scanSession(r scanner) (*domain.Session, error) {
	var s domain.Session
	var created, seen, expires int64
	err := r.Scan(&s.ID, &s.UserID, &s.TokenHash, &s.IP, &s.UserAgent, &created, &seen, &expires, &s.Provider)
	s.CreatedAt, s.LastSeenAt, s.ExpiresAt = fromMS(created), fromMS(seen), fromMS(expires)
	return &s, err
}

func (c *conn) CreateSession(ctx context.Context, s *domain.Session) error {
	if s.TokenHash == "" || s.ExpiresAt.IsZero() {
		return invalid("session needs a token hash and an expiry")
	}
	if s.ID == "" {
		s.ID = domain.NewID(domain.PrefixSession)
	}
	s.CreatedAt, s.LastSeenAt = now(), now()
	s.ExpiresAt = s.ExpiresAt.UTC().Truncate(time.Millisecond)
	return c.write(ctx, func(c *conn) error {
		if _, err := c.db.ExecContext(ctx, `INSERT INTO sessions (`+sessionCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			s.ID, s.UserID, s.TokenHash, s.IP, s.UserAgent, ms(s.CreatedAt), ms(s.LastSeenAt), ms(s.ExpiresAt)); err != nil {
			return mapErr(err)
		}
		if s.Provider != "" { // in the same transaction: no session through a provider without its mark
			if err := c.MarkSSOSession(ctx, s.ID, s.Provider); err != nil {
				return err
			}
		}
		return c.emit(ctx, domain.TopicUser(s.UserID), "session.created", s.ID, s)
	})
}

func (c *conn) GetSessionByHash(ctx context.Context, hash string) (*domain.Session, error) {
	return queryOne(ctx, c.db, scanSession, `SELECT `+sessionSel+` FROM sessions WHERE token_hash = ? AND expires_at > ?`, hash, ms(now()))
}

func (c *conn) TouchSession(ctx context.Context, id string, seen, expires time.Time) error {
	return c.write(ctx, func(c *conn) error {
		return mustAffect(c.db.ExecContext(ctx, `UPDATE sessions SET last_seen_at = ?, expires_at = ? WHERE id = ?`, ms(seen), ms(expires), id))
	})
}

func (c *conn) ListSessions(ctx context.Context, userID string) ([]*domain.Session, error) {
	return queryAll(ctx, c.db, scanSession, `SELECT `+sessionSel+` FROM sessions WHERE user_id = ? AND expires_at > ? ORDER BY last_seen_at DESC`, userID, ms(now()))
}

func (c *conn) DeleteSession(ctx context.Context, id string) error {
	return c.write(ctx, func(c *conn) error {
		var userID string
		if err := c.db.QueryRowContext(ctx, `DELETE FROM sessions WHERE id = ? RETURNING user_id`, id).Scan(&userID); err != nil {
			return mapErr(err)
		}
		return c.emit(ctx, domain.TopicUser(userID), "session.deleted", id, nil)
	})
}

func (c *conn) DeleteUserSessions(ctx context.Context, userID, exceptID string) (int, error) {
	var n int64
	err := c.write(ctx, func(c *conn) error {
		res, err := c.db.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ? AND id <> ?`, userID, exceptID)
		if err != nil {
			return mapErr(err)
		}
		if n, _ = res.RowsAffected(); n == 0 {
			return nil
		}
		return c.emit(ctx, domain.TopicUser(userID), "session.deleted_all", userID, map[string]any{"except": exceptID})
	})
	return int(n), err
}

func (c *conn) PruneSessions(ctx context.Context, at time.Time) (int, error) {
	var n int64
	err := c.write(ctx, func(c *conn) error {
		res, err := c.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, ms(at))
		if err == nil {
			n, _ = res.RowsAffected()
		}
		return mapErr(err)
	})
	return int(n), err
}

// ---- tokens ----

const tokenCols = `id, type, name, user_id, environment_id, scopes, hash, hint, created_at, expires_at, last_used_at, last_used_ip, revoked_at, project_id, trust_id, subject, source, device`

func scanToken(r scanner) (*domain.Token, error) {
	var t domain.Token
	var scopes string
	var created, expires int64
	var used, revoked sql.NullInt64
	var device string
	err := r.Scan(&t.ID, &t.Type, &t.Name, &t.UserID, &t.EnvironmentID, &scopes, &t.Hash, &t.Hint, &created, &expires, &used, &t.LastUsedIP, &revoked, &t.ProjectID, &t.TrustID, &t.Subject, &t.Source, &device)
	if err == nil {
		err = fromJSON(scopes, &t.Scopes)
	}
	if err == nil && device != "" {
		err = fromJSON(device, &t.Device)
	}
	t.CreatedAt, t.ExpiresAt, t.LastUsedAt, t.RevokedAt = fromMS(created), fromMS(expires), ptrMS(used), ptrMS(revoked)
	return &t, err
}

func (c *conn) CreateToken(ctx context.Context, t *domain.Token) error {
	if t.Hash == "" || t.ExpiresAt.IsZero() || t.UserID == "" {
		return invalid("token needs a hash, an owner and an expiry")
	}
	if t.Type == domain.TokenProject && t.EnvironmentID == "" && t.ProjectID == "" {
		return invalid("project tokens are bound to a project or an environment")
	}
	if (t.Type == domain.TokenDeploy || t.Type == domain.TokenFederated) && t.EnvironmentID == "" && t.ProjectID == "" {
		return invalid("%s tokens are bound to a project or an environment", t.Type)
	}
	if t.ID == "" {
		t.ID = domain.NewID(domain.PrefixToken)
	}
	if t.Scopes == nil {
		t.Scopes = []string{}
	}
	t.CreatedAt = now()
	t.ExpiresAt = t.ExpiresAt.UTC().Truncate(time.Millisecond)
	return c.write(ctx, func(c *conn) error {
		if _, err := c.db.ExecContext(ctx, `INSERT INTO tokens (`+tokenCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			t.ID, t.Type, t.Name, t.UserID, t.EnvironmentID, toJSON(t.Scopes), t.Hash, t.Hint, ms(t.CreatedAt), ms(t.ExpiresAt),
			nullMS(t.LastUsedAt), t.LastUsedIP, nullMS(t.RevokedAt), t.ProjectID, t.TrustID, t.Subject, t.Source, deviceJSON(t.Device)); err != nil {
			return mapErr(err)
		}
		return c.emit(ctx, domain.TopicUser(t.UserID), "token.created", t.ID, t)
	})
}

func (c *conn) GetTokenByHash(ctx context.Context, hash string) (*domain.Token, error) {
	return queryOne(ctx, c.db, scanToken, `SELECT `+tokenCols+` FROM tokens WHERE hash = ? AND revoked_at IS NULL AND expires_at > ?`, hash, ms(now()))
}

func (c *conn) ListTokens(ctx context.Context, userID string) ([]*domain.Token, error) {
	return queryAll(ctx, c.db, scanToken, `SELECT `+tokenCols+` FROM tokens WHERE user_id = ? ORDER BY id DESC`, userID)
}

// ListMainTokens returns the valid tokens that were made in sessions that came through the main instance,
// of everybody. The pattern only narrows the scan: the mark itself is read from the parsed value.
func (c *conn) ListMainTokens(ctx context.Context) ([]*domain.Token, error) {
	ts, err := queryAll(ctx, c.db, scanToken, `SELECT `+tokenCols+` FROM tokens WHERE revoked_at IS NULL AND expires_at > ? AND device LIKE ? ORDER BY id DESC`,
		ms(now()), `%"via":"`+domain.SSOMain+`"%`)
	return slices.DeleteFunc(ts, func(t *domain.Token) bool { return !t.ThroughMain() }), err
}

func (c *conn) TouchToken(ctx context.Context, id string, at time.Time, ip string) error {
	return c.write(ctx, func(c *conn) error {
		var userID string
		err := c.db.QueryRowContext(ctx, `UPDATE tokens SET last_used_at = ?, last_used_ip = ? WHERE id = ? AND last_used_at IS NULL RETURNING user_id`, ms(at), ip, id).Scan(&userID)
		if err == nil { // the first use: whoever is setting the token up is waiting to see it work
			return c.emit(ctx, domain.TopicUser(userID), "token.used", id, map[string]any{"lastUsedAt": at.UTC(), "lastUsedIp": ip})
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return mapErr(err)
		}
		return mustAffect(c.db.ExecContext(ctx, `UPDATE tokens SET last_used_at = ?, last_used_ip = ? WHERE id = ?`, ms(at), ip, id))
	})
}

func deviceJSON(d *domain.TokenDevice) string {
	if d == nil {
		return ""
	}
	return toJSON(d)
}

func (c *conn) RenameToken(ctx context.Context, id, name string) error {
	return c.write(ctx, func(c *conn) error {
		var userID string
		if err := c.db.QueryRowContext(ctx, `UPDATE tokens SET name = ? WHERE id = ? RETURNING user_id`, name, id).Scan(&userID); err != nil {
			return mapErr(err)
		}
		return c.emit(ctx, domain.TopicUser(userID), "token.renamed", id, map[string]any{"name": name})
	})
}

func (c *conn) RevokeToken(ctx context.Context, id string) error {
	return c.write(ctx, func(c *conn) error {
		var userID string
		if err := c.db.QueryRowContext(ctx, `UPDATE tokens SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL RETURNING user_id`, ms(now()), id).Scan(&userID); err != nil {
			return mapErr(err)
		}
		return c.emit(ctx, domain.TopicUser(userID), "token.revoked", id, nil)
	})
}
