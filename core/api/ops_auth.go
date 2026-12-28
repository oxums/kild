package api

import (
	"context"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/sso"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/tokens"
)

// ---- shared I/O shapes ----

type empty struct{}

type idPath struct {
	ID string `path:"id" doc:"Object id."`
}

// PageQuery is cursor paging. Exported: Huma ignores parameters in unexported embedded structs.
type PageQuery struct {
	After string `query:"after" doc:"Cursor: the next value of the previous page."`
	Limit int    `query:"limit" minimum:"0" maximum:"100000" doc:"Page size (0 = server default)."`
}

func (q PageQuery) page() store.Page { return store.Page{After: q.After, Limit: q.Limit} }

type sessionOut struct {
	SetCookie []http.Cookie `header:"Set-Cookie"`
	Body      SessionView
}

var public = []map[string][]string{{}} // no auth needed

func (s *Server) registerAuth() {
	huma.Register(s.api, huma.Operation{OperationID: "health", Method: http.MethodGet, Path: "/v1/health", Tags: []string{"Meta"},
		Summary: "Health check", Security: public, Description: "Also says which instance this is: another Kild compares it before it sends a token here (D377)."},
		func(ctx context.Context, _ *empty) (*healthOut, error) {
			out := &healthOut{}
			out.Body.Status, out.Body.Version, out.Body.Instance = "ok", s.version, s.instanceID(ctx)
			return out, nil
		})

	type setupStatus struct {
		Body struct {
			SetupComplete bool `json:"setupComplete"`
			CodeLength    int  `json:"codeLength" doc:"Letters in a kild link code (auth.cli.user_code_length), for the page where it is typed."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-setup", Method: http.MethodGet, Path: "/v1/setup", Tags: []string{"Auth"},
		Summary: "Is first-run setup complete?", Security: public},
		func(ctx context.Context, _ *empty) (*setupStatus, error) {
			pending, err := s.Auth.SetupPending(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &setupStatus{}
			out.Body.SetupComplete, out.Body.CodeLength = !pending, s.p2.tokens.CodeLength()
			return out, nil
		})

	type setupIn struct {
		Body struct {
			Token    string `json:"token" minLength:"1" doc:"The one-time setup token printed by the server on start."`
			Name     string `json:"name" maxLength:"200"`
			Email    string `json:"email" format:"email" maxLength:"320"`
			Password string `json:"password" minLength:"1"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "setup", Method: http.MethodPost, Path: "/v1/setup", Tags: []string{"Auth"},
		Summary: "Create the owner account", Security: public,
		Description: "Redeems the setup token printed by `kild server` on first start. The first caller with a valid token becomes the instance owner and registration closes. Signs the caller in."},
		func(ctx context.Context, in *setupIn) (*sessionOut, error) {
			r := requestFrom(ctx)
			p, token, err := s.Auth.Setup(ctx, auth.SetupInput{Token: in.Body.Token, Name: in.Body.Name, Email: in.Body.Email, Password: in.Body.Password}, s.Auth.MetaOf(r))
			if err != nil {
				return nil, s.fail(err)
			}
			return &sessionOut{SetCookie: []http.Cookie{s.Auth.SessionCookie(r, token, p.Session.ExpiresAt)}, Body: s.sessionView(ctx, p)}, nil
		})

	type checkIn struct {
		Body struct {
			Token string `json:"token" maxLength:"512"`
		}
	}
	type checkOut struct {
		Body struct {
			Valid bool `json:"valid" doc:"True when the token is the newest setup token and setup is not complete yet."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "check-setup-token", Method: http.MethodPost, Path: "/v1/setup/check", Tags: []string{"Auth"},
		Summary: "Check a setup token without redeeming it", Security: public,
		Description: "Lets the setup screen validate the token as it is typed. Never signs anyone in. Tokens carry a checksum and about 190 random bits, so guessing is not practical; wrong tokens are still rate limited per address (auth.setup.check_*), answering 429 with Retry-After."},
		func(ctx context.Context, in *checkIn) (*checkOut, error) {
			ok, err := s.Auth.CheckSetupToken(ctx, in.Body.Token, s.Auth.MetaOf(requestFrom(ctx)).IP)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &checkOut{}
			out.Body.Valid = ok
			return out, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-session", Method: http.MethodGet, Path: "/v1/session", Tags: []string{"Auth"},
		Summary: "The signed-in user", Description: "401 when signed out."},
		func(ctx context.Context, _ *empty) (*struct{ Body SessionView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body SessionView }{s.sessionView(ctx, p)}, nil
		})

	type loginIn struct {
		Body struct {
			Email    string `json:"email" maxLength:"320"`
			Password string `json:"password"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "sign-in", Method: http.MethodPost, Path: "/v1/session", Tags: []string{"Auth"},
		Summary: "Sign in", Security: public, Description: "Opens a server-side session and sets the session cookie. Failed attempts are rate limited per email and address."},
		func(ctx context.Context, in *loginIn) (*sessionOut, error) {
			r := requestFrom(ctx)
			p, token, err := s.Auth.Login(ctx, in.Body.Email, in.Body.Password, s.Auth.MetaOf(r))
			s.auditSignIn(ctx, in.Body.Email, p, err) // core/audit (teams)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &sessionOut{SetCookie: []http.Cookie{s.Auth.SessionCookie(r, token, p.Session.ExpiresAt)}, Body: s.sessionView(ctx, p)}
			if _, main, err := sso.Follows(ctx, s.st); err == nil && main { // the password was just entered, so this browser is not asked again
				if c, _, err := s.Auth.ConfirmCookie(r, p.User); err == nil {
					out.SetCookie = append(out.SetCookie, c)
				}
			}
			return out, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "sign-out", Method: http.MethodDelete, Path: "/v1/session", Tags: []string{"Auth"},
		Summary: "Sign out", DefaultStatus: http.StatusNoContent, Security: public},
		func(ctx context.Context, _ *empty) (*struct {
			SetCookie []http.Cookie `header:"Set-Cookie"`
		}, error) {
			if p := principalFrom(ctx); p != nil {
				if err := s.Auth.Logout(ctx, p); err != nil {
					return nil, s.fail(err)
				}
				s.auditQuiet(ctx, audit.Entry{Action: "auth.signed_out", TargetKind: "user", TargetID: p.User.ID, TargetName: p.User.Email}) // core/audit (teams)
			}
			return &struct {
				SetCookie []http.Cookie `header:"Set-Cookie"`
			}{SetCookie: s.Auth.ClearCookies(requestFrom(ctx))}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-me", Method: http.MethodGet, Path: "/v1/me", Tags: []string{"Auth"},
		Summary: "The signed-in user's profile"},
		func(ctx context.Context, _ *empty) (*struct{ Body UserView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body UserView }{userView(p.User)}, nil
		})

	// ---- sessions ----

	type sessionItem struct {
		domain.Session
		Current bool `json:"current"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-sessions", Method: http.MethodGet, Path: "/v1/me/sessions", Tags: []string{"Auth"},
		Summary: "Your signed-in browsers"},
		func(ctx context.Context, _ *empty) (*struct{ Body []sessionItem }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			list, err := s.st.ListSessions(ctx, p.User.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			out := make([]sessionItem, len(list))
			for i, x := range list {
				out[i] = sessionItem{Session: *x, Current: p.Session != nil && x.ID == p.Session.ID}
			}
			return &struct{ Body []sessionItem }{out}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "revoke-session", Method: http.MethodDelete, Path: "/v1/me/sessions/{id}", Tags: []string{"Auth"},
		Summary: "Sign out one browser", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *idPath) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			list, err := s.st.ListSessions(ctx, p.User.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			for _, x := range list {
				if x.ID == in.ID {
					return nil, s.fail(s.st.DeleteSession(ctx, x.ID))
				}
			}
			return nil, s.fail(store.ErrNotFound)
		})

	type revokeOthersIn struct {
		Confirm bool `query:"confirm" doc:"Must be true: every other browser is signed out."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "revoke-other-sessions", Method: http.MethodPost, Path: "/v1/me/sessions/revoke-others", Tags: []string{"Auth"},
		Summary: "Sign out every other browser", Description: "On this instance, and on every other one you signed in on with your account here (PATCH /v1/peers/issuer)."},
		func(ctx context.Context, in *revokeOthersIn) (*struct {
			Body struct {
				Revoked int `json:"revoked"`
			}
		}, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if !in.Confirm {
				return nil, confirmRequired("Signing out every other browser", "?confirm=true")
			}
			except := ""
			if p.Session != nil {
				except = p.Session.ID
			}
			n := 0
			if err := s.st.Tx(ctx, func(tx store.Tx) (err error) {
				if n, err = tx.DeleteUserSessions(ctx, p.User.ID, except); err != nil {
					return err
				}
				return s.issuer.Gone(ctx, tx, p.User.ID)
			}); err != nil {
				return nil, s.fail(err)
			}
			out := &struct {
				Body struct {
					Revoked int `json:"revoked"`
				}
			}{}
			out.Body.Revoked = n
			return out, nil
		})

	// ---- tokens ----

	huma.Register(s.api, huma.Operation{OperationID: "list-tokens", Method: http.MethodGet, Path: "/v1/me/tokens", Tags: []string{"Tokens"},
		Summary: "Your API tokens", Description: "Secrets are never returned after creation; `hint` shows the last characters."},
		func(ctx context.Context, _ *empty) (*struct{ Body []*domain.Token }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			list, err := s.st.ListTokens(ctx, p.User.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if list == nil {
				list = []*domain.Token{}
			}
			return &struct{ Body []*domain.Token }{list}, nil
		})

	type tokenIn struct {
		Repeat string `header:"Idempotency-Key" maxLength:"255" doc:"For a repeat of a request whose answer got lost. The answer is never kept, so the repeat makes another token, and revokes the one of the first request if nobody has used it."`
		Body   struct {
			Type          domain.TokenType `json:"type" enum:"pat,prj,dep" doc:"pat: personal access token. prj: project token bound to one environment or a whole project (CI). dep: deploy token bound to one environment that may only read and deploy. Federated tokens come from POST /v1/tokens/exchange."`
			Name          string           `json:"name" minLength:"1" maxLength:"200"`
			EnvironmentID string           `json:"environmentId,omitempty" doc:"Project tokens: this or projectId. Deploy tokens: required. You need deploy rights there."`
			ProjectID     string           `json:"projectId,omitempty" doc:"Project tokens without environmentId: the token reaches every environment of the project and may read the project."`
			Scopes        []string         `json:"scopes,omitempty" doc:"Empty: everything you may do. Otherwise entries like read, deploy, environment:edit."`
			ExpiresAt     time.Time        `json:"expiresAt" doc:"Required: every token expires (at most auth.token.max_lifetime ahead)."`
		}
	}
	type tokenOut struct {
		Body struct {
			Token  *domain.Token `json:"token"`
			Secret string        `json:"secret" doc:"The token itself. Shown once: store it now."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-token", Method: http.MethodPost, Path: "/v1/me/tokens", Tags: []string{"Tokens"},
		Summary: "Create an API token", DefaultStatus: http.StatusCreated,
		Description: "Needs a signed-in session, or a personal token with every scope (the new one cannot outlive it). Lifetimes are capped per type (tokens.project.max_lifetime, tokens.deploy.max_lifetime, auth.token.max_lifetime); limits and the scope catalog: GET /v1/token-options."},
		func(ctx context.Context, in *tokenIn) (*tokenOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			t, secret, err := s.createTokenOnce(ctx, p, in.Repeat, tokens.CreateInput{Type: in.Body.Type, Name: in.Body.Name, ProjectID: in.Body.ProjectID,
				EnvironmentID: in.Body.EnvironmentID, Scopes: in.Body.Scopes, ExpiresAt: in.Body.ExpiresAt})
			if err != nil {
				return nil, s.fail(err)
			}
			out := &tokenOut{}
			out.Body.Token, out.Body.Secret = t, secret
			return out, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "revoke-token", Method: http.MethodDelete, Path: "/v1/me/tokens/{id}", Tags: []string{"Tokens"},
		Summary: "Revoke an API token", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *idPath) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			return nil, s.fail(s.p2.tokens.Revoke(ctx, p.User.ID, in.ID))
		})

	// ---- users (instance admins) ----

	huma.Register(s.api, huma.Operation{OperationID: "list-users", Method: http.MethodGet, Path: "/v1/users", Tags: []string{"Users"},
		Summary: "Everyone on this instance (admins)"},
		func(ctx context.Context, in *PageQuery) (*struct {
			Body store.List[UserView]
		}, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.Authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindInstance}); err != nil {
				return nil, s.fail(err)
			}
			list, err := s.st.ListUsers(ctx, in.page())
			if err != nil {
				return nil, s.fail(err)
			}
			out := store.List[UserView]{Items: make([]UserView, len(list.Items)), Next: list.Next}
			for i, u := range list.Items {
				out.Items[i] = userView(u)
			}
			return &struct{ Body store.List[UserView] }{out}, nil
		})

	type userIn struct {
		Body struct {
			Email    string              `json:"email" format:"email"`
			Name     string              `json:"name,omitempty"`
			Password string              `json:"password" minLength:"1"`
			Role     domain.InstanceRole `json:"role,omitempty" enum:"admin,user"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-user", Method: http.MethodPost, Path: "/v1/users", Tags: []string{"Users"},
		Summary: "Add a local account (admins)", Description: "Creates the user and their personal workspace.", DefaultStatus: http.StatusCreated},
		func(ctx context.Context, in *userIn) (*struct{ Body UserView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.Authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindInstance}); err != nil {
				return nil, s.fail(err)
			}
			role := in.Body.Role
			if role == "" {
				role = domain.InstanceUser
			}
			u := &domain.User{Email: in.Body.Email, Name: in.Body.Name, Role: role}
			if err := s.Auth.CreateUser(ctx, u, in.Body.Password); err != nil {
				return nil, s.fail(err)
			}
			s.auditQuiet(ctx, audit.Entry{Action: "user.created", TargetKind: "user", TargetID: u.ID, TargetName: u.Email, After: map[string]any{"role": u.Role}})
			return &struct{ Body UserView }{userView(u)}, nil
		})
}

func (s *Server) sessionView(ctx context.Context, p *auth.Principal) SessionView {
	v := sessionView(p)
	v.RecoveryKeyPending = s.recoveryPending(ctx, p)
	v.ThroughMain, v.MustConfirm = p.ThroughMain(), s.Auth.Lasting(p) != nil
	return v
}
