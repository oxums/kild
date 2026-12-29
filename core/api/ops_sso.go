package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/sso"
)

// Single sign-on: provider management, the browser flow, SSO-only mode and
// linked identities (core/sso, docs/25-teams.md).

// SSOPolicyView is the policy plus whether the caller could turn SSO-only on now.
type SSOPolicyView struct {
	*domain.SSOPolicy
	CurrentSessionSSO bool `json:"currentSessionSso" doc:"This browser session signed in through an enabled provider: required to turn SSO-only on."`
}

// SSOProviderView is a provider as admins see it (never the secret).
type SSOProviderView struct {
	*domain.SSOProvider
	HasSecret   bool   `json:"hasSecret"`
	RedirectURI string `json:"redirectUri" doc:"Register this exact address at the provider (GitHub: in the App's callback URLs)."`
}

type ssoProviderBody struct {
	Kind             domain.SSOKind        `json:"kind" enum:"oidc,github"`
	Name             string                `json:"name" minLength:"1" maxLength:"100" doc:"Shown on the sign-in button: Sign in with <name>."`
	Issuer           string                `json:"issuer,omitempty" doc:"OIDC: the issuer URL (discovery at <issuer>/.well-known/openid-configuration)."`
	ClientID         string                `json:"clientId,omitempty" doc:"OIDC: the app registration's client id."`
	ClientSecret     string                `json:"clientSecret,omitempty" doc:"OIDC: write-only; empty on update keeps the stored one."`
	SourceInstanceID string                `json:"sourceInstanceId,omitempty" doc:"GitHub: the g/github instance whose GitHub App signs people in."`
	Scopes           []string              `json:"scopes,omitempty" doc:"OIDC: scopes on top of openid, email, profile (e.g. groups)."`
	GroupsClaim      string                `json:"groupsClaim,omitempty" doc:"OIDC: the claim with group names (default groups)."`
	Mappings         []domain.GroupMapping `json:"mappings,omitempty"`
	SyncRemove       bool                  `json:"syncRemove,omitempty"`
	AllowedDomains   []string              `json:"allowedDomains,omitempty"`
	AutoCreate       bool                  `json:"autoCreate,omitempty"`
	Enabled          bool                  `json:"enabled"`
}

func (b ssoProviderBody) input() sso.ProviderInput {
	return sso.ProviderInput{Kind: b.Kind, Name: b.Name, Issuer: b.Issuer, ClientID: b.ClientID, ClientSecret: b.ClientSecret, SourceInstanceID: b.SourceInstanceID,
		Scopes: b.Scopes, GroupsClaim: b.GroupsClaim, Mappings: b.Mappings, SyncRemove: b.SyncRemove, AllowedDomains: b.AllowedDomains, AutoCreate: b.AutoCreate, Enabled: b.Enabled}
}

func (s *Server) providerView(r *http.Request, p *domain.SSOProvider) SSOProviderView {
	key := p.ID
	if p.Kind == domain.SSOGitHub {
		key = sso.GitHubKey
	}
	return SSOProviderView{SSOProvider: p, HasSecret: p.ClientSecret != "", RedirectURI: s.team.sso.RedirectURI(r, key)}
}

func (s *Server) registerSSO() {
	tags := []string{"Single sign-on"}

	type publicOut struct {
		Body struct {
			Providers []sso.PublicProvider `json:"providers"`
			SSOOnly   bool                 `json:"ssoOnly" doc:"Password sign-in is off (the owner keeps an emergency password sign-in)."`
			Mails     bool                 `json:"passwordMail" doc:"Whoever forgot their password can have a link mailed (POST /v1/password-links/request). false: an admin makes one."`
			Main      string               `json:"main,omitempty" doc:"The main instance: people sign in here with their account there too (GET /v1/peers/signin/start). Whether it answers right now: GET /v1/peers/signin."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "sso-options", Method: http.MethodGet, Path: "/v1/sso", Tags: tags, Security: public,
		Summary: "Sign-in options", Description: "Enabled providers for the sign-in page, and whether password sign-in is off."},
		func(ctx context.Context, _ *empty) (*publicOut, error) {
			list, err := s.team.sso.Public(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			door, err := s.team.sso.MainDoor(ctx, false)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &publicOut{}
			out.Body.Providers, out.Body.SSOOnly, out.Body.Mails, out.Body.Main = list, s.team.sso.SSOOnly(ctx), s.passwordMails(), door.Name
			return out, nil
		})

	// The browser flow: plain handlers (redirects and cookies), documented below.
	s.mux.HandleFunc("GET /v1/sso/{id}/start", s.ssoStart)
	s.mux.HandleFunc("GET /v1/sso/{key}/callback", s.ssoCallback)
	oapi := s.api.OpenAPI()
	oapi.AddOperation(&huma.Operation{OperationID: "sso-start", Method: http.MethodGet, Path: "/v1/sso/{id}/start", Tags: tags,
		Summary: "Start single sign-on (browser)",
		Description: "Redirects to the provider with a one-time state (also set as an HttpOnly cookie), an OIDC nonce and a PKCE S256 challenge. " +
			"With link=true (signed in) the identity is connected to your account instead of signing in. That starts only from the dashboard itself: a link from another site leads to the account page.",
		Parameters: []*huma.Param{{Name: "id", In: "path", Required: true, Schema: &huma.Schema{Type: "string"}},
			{Name: "redirect", In: "query", Description: "Same-origin path to return to (default /).", Schema: &huma.Schema{Type: "string"}},
			{Name: "link", In: "query", Description: "Connect the identity to the signed-in account.", Schema: &huma.Schema{Type: "boolean"}}},
		Responses: map[string]*huma.Response{"302": {Description: "To the provider"}, "404": {Description: "No such enabled provider"}}})
	oapi.AddOperation(&huma.Operation{OperationID: "sso-callback", Method: http.MethodGet, Path: "/v1/sso/{key}/callback", Tags: tags,
		Summary: "Single sign-on: the provider's redirect",
		Description: "key is the provider id, github for GitHub providers, or main for the main instance. Checks state against the cookie, the iss parameter (RFC 9207), exchanges the code with the PKCE verifier, " +
			"verifies the ID token and nonce, then signs in (or links) and redirects to the requested path. Errors redirect to /signin?sso_error=… with an explanation.",
		Parameters: []*huma.Param{{Name: "key", In: "path", Required: true, Schema: &huma.Schema{Type: "string"}},
			{Name: "code", In: "query", Schema: &huma.Schema{Type: "string"}}, {Name: "state", In: "query", Schema: &huma.Schema{Type: "string"}}},
		Responses: map[string]*huma.Response{"302": {Description: "To the dashboard"}}})

	// ---- admin ----

	huma.Register(s.api, huma.Operation{OperationID: "list-sso-providers", Method: http.MethodGet, Path: "/v1/admin/sso/providers", Tags: tags,
		Summary: "Identity providers (admins)"},
		func(ctx context.Context, _ *empty) (*struct{ Body []SSOProviderView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			list, err := s.team.sso.Providers(ctx, p)
			if err != nil {
				return nil, s.fail(err)
			}
			out := make([]SSOProviderView, len(list))
			for i, x := range list {
				out[i] = s.providerView(requestFrom(ctx), x)
			}
			return &struct{ Body []SSOProviderView }{out}, nil
		})

	type createIn struct{ Body ssoProviderBody }
	huma.Register(s.api, huma.Operation{OperationID: "create-sso-provider", Method: http.MethodPost, Path: "/v1/admin/sso/providers", Tags: tags,
		Summary: "Add an identity provider (admins)", DefaultStatus: http.StatusCreated,
		Description: "OIDC providers are checked with discovery before they are saved (502 sso_discovery_failed explains what failed). The client secret is sealed at rest. Audited."},
		func(ctx context.Context, in *createIn) (*struct{ Body SSOProviderView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			pv, err := s.team.sso.CreateProvider(ctx, p, in.Body.input())
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body SSOProviderView }{s.providerView(requestFrom(ctx), pv)}, nil
		})

	type updateIn struct {
		ID   string `path:"id"`
		Body ssoProviderBody
	}
	huma.Register(s.api, huma.Operation{OperationID: "update-sso-provider", Method: http.MethodPut, Path: "/v1/admin/sso/providers/{id}", Tags: tags,
		Summary:     "Change an identity provider (admins)",
		Description: "Replaces its settings; an empty clientSecret keeps the stored one. Disabling the last provider while SSO-only is on is refused. Audited."},
		func(ctx context.Context, in *updateIn) (*struct{ Body SSOProviderView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			pv, err := s.team.sso.UpdateProvider(ctx, p, in.ID, in.Body.input())
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body SSOProviderView }{s.providerView(requestFrom(ctx), pv)}, nil
		})

	type deleteIn struct {
		ID      string `path:"id"`
		Confirm bool   `query:"confirm" doc:"Must be true: people linked through it can no longer sign in with it."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-sso-provider", Method: http.MethodDelete, Path: "/v1/admin/sso/providers/{id}", Tags: tags,
		Summary: "Remove an identity provider (admins)", DefaultStatus: http.StatusNoContent, Description: "Also unlinks every identity from it. Audited."},
		func(ctx context.Context, in *deleteIn) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if !in.Confirm {
				return nil, confirmRequired("Removing an identity provider", "?confirm=true")
			}
			return nil, s.fail(s.team.sso.DeleteProvider(ctx, p, in.ID))
		})

	huma.Register(s.api, huma.Operation{OperationID: "test-sso-provider", Method: http.MethodPost, Path: "/v1/admin/sso/providers/{id}/test", Tags: tags,
		Summary: "Check an identity provider (admins)", Description: "OIDC: reads discovery fresh and lists the endpoints. GitHub: checks the App's credentials are present."},
		func(ctx context.Context, in *idPath) (*struct{ Body *sso.Discovery }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			list, err := s.team.sso.Providers(ctx, p)
			if err != nil {
				return nil, s.fail(err)
			}
			for _, pv := range list {
				if pv.ID == in.ID {
					d, err := s.team.sso.Test(ctx, pv, s.providerView(requestFrom(ctx), pv).RedirectURI)
					if err != nil {
						return nil, s.fail(err)
					}
					return &struct{ Body *sso.Discovery }{d}, nil
				}
			}
			return nil, s.fail(errNotFound("sso provider " + in.ID))
		})

	type discoverIn struct {
		Body struct {
			Issuer string `json:"issuer" minLength:"1"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "discover-sso-issuer", Method: http.MethodPost, Path: "/v1/admin/sso/discover", Tags: tags,
		Summary: "Read an issuer's discovery document before saving (admins)"},
		func(ctx context.Context, in *discoverIn) (*struct{ Body *sso.Discovery }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := s.team.sso.Providers(ctx, p); err != nil { // admin check
				return nil, s.fail(err)
			}
			d, err := s.team.sso.Test(ctx, &domain.SSOProvider{ID: "probe:" + in.Body.Issuer, Kind: domain.SSOOIDC, Issuer: in.Body.Issuer}, "")
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *sso.Discovery }{d}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-sso-policy", Method: http.MethodGet, Path: "/v1/admin/sso/policy", Tags: tags,
		Summary: "Sign-in policy (admins)"},
		func(ctx context.Context, _ *empty) (*struct{ Body SSOPolicyView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := s.team.sso.Providers(ctx, p); err != nil {
				return nil, s.fail(err)
			}
			pol, err := s.team.sso.Policy(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			view := SSOPolicyView{SSOPolicy: pol}
			if p.Session != nil {
				view.CurrentSessionSSO = s.team.sso.SessionSSO(ctx, p.Session.ID)
			}
			return &struct{ Body SSOPolicyView }{view}, nil
		})

	type policyIn struct {
		Body struct {
			SSOOnly bool `json:"ssoOnly"`
			Confirm bool `json:"confirm" doc:"Must be true to turn SSO-only on: everyone but the owner loses password sign-in."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "set-sso-policy", Method: http.MethodPut, Path: "/v1/admin/sso/policy", Tags: tags,
		Summary: "Turn SSO-only on or off (admins)",
		Description: "On needs confirm=true, an enabled provider, and your current browser session signed in through SSO (proves the provider works). " +
			"The owner keeps a password sign-in for emergencies (audited as auth.break_glass); `kild sso unlock` on the server turns the mode off. Audited."},
		func(ctx context.Context, in *policyIn) (*struct{ Body *domain.SSOPolicy }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Body.SSOOnly && !in.Body.Confirm {
				return nil, confirmRequired("Turning on SSO-only (everyone but the owner loses password sign-in)", `"confirm": true`)
			}
			pol, err := s.team.sso.SetSSOOnly(ctx, p, in.Body.SSOOnly)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *domain.SSOPolicy }{pol}, nil
		})

	// ---- your identities ----

	huma.Register(s.api, huma.Operation{OperationID: "list-my-identities", Method: http.MethodGet, Path: "/v1/me/identities", Tags: tags,
		Summary: "Providers linked to your account"},
		func(ctx context.Context, _ *empty) (*struct{ Body []*domain.SSOIdentity }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			list, err := s.team.sso.Identities(ctx, p.User.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body []*domain.SSOIdentity }{list}, nil
		})
	type unlinkIn struct {
		ProviderID string `path:"providerId"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "unlink-my-identity", Method: http.MethodDelete, Path: "/v1/me/identities/{providerId}", Tags: tags,
		Summary: "Unlink a provider from your account", DefaultStatus: http.StatusNoContent,
		Description: "Refused when it is your only way to sign in. Also forgets the GitHub token kept for the repository picker. Audited."},
		func(ctx context.Context, in *unlinkIn) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			return nil, s.fail(s.team.sso.Unlink(ctx, p, in.ProviderID))
		})
}

func errNotFound(what string) error {
	return problem(404, "not_found", "Not found", what+" does not exist.")
}

func (s *Server) ssoCookie(r *http.Request, value string, maxAge int) *http.Cookie {
	secure := r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
	// SameSite=Lax: the provider's redirect back is a top-level GET, which Lax cookies accompany.
	return &http.Cookie{Name: sso.StateCookie, Value: value, Path: "/v1/sso/", MaxAge: maxAge, HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode}
}

func (s *Server) ssoStart(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	link := ""
	if q.Get("link") == "true" {
		p := principalFrom(r.Context())
		if p == nil || p.Session == nil {
			http.Redirect(w, r, "/signin?sso_error="+url.QueryEscape("Sign in first, then connect the account."), http.StatusFound)
			return
		}
		if from := r.Header.Get("Sec-Fetch-Site"); from != "" && from != "same-origin" {
			http.Redirect(w, r, accountPage, http.StatusFound) // a link from elsewhere connects nothing: they press Connect there
			return
		}
		if err := s.Auth.Lasting(p); err != nil { // another way in, which stays when the main instance is cut off (lasting.go)
			var x *Problem
			errors.As(s.fail(err), &x)
			accessPage(w, x.Status, x.Title, "You came in through the main instance, and connecting another provider gives you a way in that stays. Go back to your account page: it asks for your password for this instance first.")
			return
		}
		link = p.User.ID
	}
	authURL, state, err := s.team.sso.Start(r.Context(), r, r.PathValue("id"), q.Get("redirect"), link)
	if err != nil {
		http.Redirect(w, r, "/signin?sso_error="+url.QueryEscape(explain(s.fail(err))), http.StatusFound)
		return
	}
	http.SetCookie(w, s.ssoCookie(r, state, 3600))
	http.Redirect(w, r, authURL, http.StatusFound)
}

func (s *Server) ssoCallback(w http.ResponseWriter, r *http.Request) {
	if r.PathValue("key") == domain.SSOMain { // ops_peerauth.go
		s.mainCallback(w, r)
		return
	}
	cookie := ""
	if c, err := r.Cookie(sso.StateCookie); err == nil {
		cookie = c.Value
	}
	http.SetCookie(w, s.ssoCookie(r, "", -1))
	res, err := s.team.sso.Callback(r.Context(), r.PathValue("key"), r.URL.Query(), cookie, s.Auth.MetaOf(r))
	if err != nil {
		http.Redirect(w, r, "/signin?sso_error="+url.QueryEscape(explain(s.fail(err))), http.StatusFound)
		return
	}
	if res.Cookie != "" {
		c := s.Auth.SessionCookie(r, res.Cookie, res.Principal.Session.ExpiresAt)
		http.SetCookie(w, &c)
	}
	http.Redirect(w, r, res.Redirect, http.StatusFound)
}

// explain is a problem's detail (what the sign-in page shows).
func explain(err error) string {
	var p *Problem
	if errors.As(err, &p) {
		return p.Detail
	}
	if errors.Is(err, auth.ErrDisabled) {
		return "Your account is disabled. Ask an admin to re-enable it."
	}
	return "Single sign-on failed. Try again."
}
