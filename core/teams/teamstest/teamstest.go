// Package teamstest builds a real SQLite store with an owner, a second user
// and a workspace, for the tests of core/teams, core/sso, core/quota and core/audit.
package teamstest

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

// Env is one test instance.
type Env struct {
	St    *sqlite.Store
	Cfg   *config.Resolver
	Mem   *config.MemStore
	Auth  *auth.Service
	Authz *authz.Authorizer
	Owner *domain.User
	User  *domain.User // an instance user, admin of nothing
	WS    *domain.Workspace
}

// Password is every fixture user's password.
const Password = "correct horse battery"

// New opens a fresh store. Argon2 runs at its cheapest settings.
func New(t testing.TB) *Env {
	t.Helper()
	ctx := context.Background()
	mem := config.NewMemStore()
	cfg := config.NewResolver(mem, map[string]any{"auth.argon2.memory": 1024, "auth.argon2.time": 1})
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "kild.db"), Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	e := &Env{St: st, Cfg: cfg, Mem: mem, Auth: auth.New(auth.Options{Store: st, Config: cfg}), Authz: authz.New(st)}
	e.Owner = e.NewUser(t, "owner@example.com", domain.InstanceOwner)
	e.User = e.NewUser(t, "user@example.com", domain.InstanceUser)
	e.WS = &domain.Workspace{Name: "Team", Slug: "team"}
	if err := st.CreateWorkspace(ctx, e.WS, e.Owner.ID); err != nil {
		t.Fatal(err)
	}
	return e
}

// NewUser adds a password account.
func (e *Env) NewUser(t testing.TB, email string, role domain.InstanceRole) *domain.User {
	t.Helper()
	u := &domain.User{Email: email, Role: role}
	if err := e.Auth.CreateUser(context.Background(), u, Password); err != nil {
		t.Fatal(err)
	}
	return u
}

// P is a browser-session principal for u (re-read, so roles are current).
func (e *Env) P(t testing.TB, u *domain.User) *auth.Principal {
	t.Helper()
	fresh, err := e.St.GetUser(context.Background(), u.ID)
	if err != nil {
		t.Fatal(err)
	}
	return &auth.Principal{User: fresh, Session: &domain.Session{ID: "ses_test_" + u.ID, UserID: u.ID}}
}

// Ctx is a context acting as u.
func (e *Env) Ctx(u *domain.User) context.Context {
	return store.WithActor(context.Background(), u.ID)
}

// Project adds a project with one environment holding doc.
func (e *Env) Project(t testing.TB, name string, doc *domain.Document) (*domain.Project, *domain.Environment) {
	t.Helper()
	ctx := context.Background()
	p := &domain.Project{WorkspaceID: e.WS.ID, Name: name}
	env := &domain.Environment{Name: "production"}
	err := e.St.Tx(ctx, func(tx store.Tx) error {
		if err := tx.CreateProject(ctx, p); err != nil {
			return err
		}
		env.ProjectID = p.ID
		return tx.CreateEnvironment(ctx, env, doc)
	})
	if err != nil {
		t.Fatal(err)
	}
	return p, env
}

// Set stores a setting override.
func (e *Env) Set(t testing.TB, ref config.Ref, key string, v any) {
	t.Helper()
	if err := e.Cfg.Set(ref, key, v, ""); err != nil {
		t.Fatal(err)
	}
}
