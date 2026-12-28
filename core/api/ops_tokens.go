package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/tokens"
)

// registerTokens: token types, rotation and OIDC federation (core/tokens).
// Token list, create and revoke live with the other auth operations in ops_auth.go.
func (s *Server) registerTokens() {
	type rotateIn struct {
		ID   string `path:"id" doc:"Token id."`
		Body struct {
			GraceSeconds *int `json:"graceSeconds,omitempty" minimum:"0" doc:"How long the old secret keeps working. Omitted: tokens.rotate.grace; 0: revoked at once."`
		}
	}
	type rotateOut struct {
		Body struct {
			Token    *domain.Token `json:"token" doc:"The new token: same name, type, binding and scopes."`
			Secret   string        `json:"secret" doc:"The new secret. Shown once: store it now."`
			Previous *domain.Token `json:"previous" doc:"The old token with its shortened expiry (or revokedAt when the grace was 0)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "rotate-token", Method: http.MethodPost, Path: "/v1/me/tokens/{id}/rotate", Tags: []string{"Tokens"},
		Summary: "Rotate an API token",
		Description: "Issues a new secret with the same name, type, binding and scopes, and the same lifetime length counted from now. " +
			"The old secret keeps working for the grace period (tokens.rotate.grace by default, at most tokens.rotate.max_grace), so CI can switch without downtime. " +
			"A signed-in session may rotate any of its tokens; an API token may rotate only itself (automated rotation). Revoked and federated tokens can't be rotated."},
		func(ctx context.Context, in *rotateIn) (*rotateOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			var grace *time.Duration
			if in.Body.GraceSeconds != nil {
				g := time.Duration(*in.Body.GraceSeconds) * time.Second
				grace = &g
			}
			r, err := s.p2.tokens.Rotate(ctx, p, in.ID, grace)
			if errors.Is(err, tokens.ErrRevoked) {
				return nil, problem(http.StatusConflict, "token_revoked", "Token revoked", err.Error())
			}
			if err != nil {
				return nil, s.fail(err)
			}
			out := &rotateOut{}
			out.Body.Token, out.Body.Secret, out.Body.Previous = r.Token, r.Secret, r.Previous
			return out, nil
		})

	type optionsOut struct {
		Body struct {
			Limits tokens.Limits  `json:"limits"`
			Scopes []tokens.Scope `json:"scopes"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "token-options", Method: http.MethodGet, Path: "/v1/token-options", Tags: []string{"Tokens"},
		Summary: "Token limits and scopes", Description: "Effective lifetimes per type, rotation grace, expiry warning and the scope catalog, for token forms."},
		func(ctx context.Context, _ *empty) (*optionsOut, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			out := &optionsOut{}
			out.Body.Limits, out.Body.Scopes = s.p2.tokens.Limits(), tokens.Scopes()
			return out, nil
		})

	// ---- trust rules ----

	type trustsOut struct{ Body []*tokens.Trust }
	type trustOut struct{ Body *tokens.Trust }
	type projectIn struct {
		ID string `path:"id" doc:"Project id."`
	}
	type trustPath struct {
		ID      string `path:"id" doc:"Project id."`
		TrustID string `path:"trustId" doc:"Trust rule id."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-token-trusts", Method: http.MethodGet, Path: "/v1/projects/{id}/token-trusts", Tags: []string{"Token federation"},
		Summary:     "A project's federation trust rules",
		Description: "Trust rules let CI (GitHub Actions or any OIDC issuer) exchange its OIDC token for a short-lived Kild token at POST /v1/tokens/exchange, with no stored secret. Needs read access to the project."},
		func(ctx context.Context, in *projectIn) (*trustsOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			list, err := s.p2.tokens.ListTrusts(ctx, p, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &trustsOut{list}, nil
		})

	type trustCreateIn struct {
		ID   string `path:"id" doc:"Project id."`
		Body tokens.TrustInput
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-token-trust", Method: http.MethodPost, Path: "/v1/projects/{id}/token-trusts", Tags: []string{"Token federation"},
		Summary: "Add a federation trust rule", DefaultStatus: http.StatusCreated,
		Description: "Needs manage access to the project (the rule lets an outside system act as you there) and a signed-in session. " +
			"Issued tokens act as you, bound to the rule's environment (or the whole project) and scopes, and never manage. " +
			"Rules that would accept every token the issuer signs (for GitHub: every repository) are refused."},
		func(ctx context.Context, in *trustCreateIn) (*trustOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			t, err := s.p2.tokens.CreateTrust(ctx, p, in.ID, in.Body)
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditTrust(ctx, "token.trust_created", t)
			return &trustOut{t}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-token-trust", Method: http.MethodGet, Path: "/v1/projects/{id}/token-trusts/{trustId}", Tags: []string{"Token federation"},
		Summary: "One federation trust rule"},
		func(ctx context.Context, in *trustPath) (*trustOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			t, err := s.p2.tokens.GetTrust(ctx, p, in.ID, in.TrustID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &trustOut{t}, nil
		})

	type trustUpdateIn struct {
		ID      string `path:"id" doc:"Project id."`
		TrustID string `path:"trustId" doc:"Trust rule id."`
		Body    tokens.TrustInput
	}
	huma.Register(s.api, huma.Operation{OperationID: "update-token-trust", Method: http.MethodPut, Path: "/v1/projects/{id}/token-trusts/{trustId}", Tags: []string{"Token federation"},
		Summary: "Change a federation trust rule", Description: "Replaces every setting. Whoever saves the rule becomes its owner: tokens it issues from now on act as them."},
		func(ctx context.Context, in *trustUpdateIn) (*trustOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			t, err := s.p2.tokens.UpdateTrust(ctx, p, in.ID, in.TrustID, in.Body)
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditTrust(ctx, "token.trust_updated", t)
			return &trustOut{t}, nil
		})

	type trustDeleteIn struct {
		ID      string `path:"id" doc:"Project id."`
		TrustID string `path:"trustId" doc:"Trust rule id."`
		Confirm string `query:"confirm" doc:"The rule's name, to confirm."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-token-trust", Method: http.MethodDelete, Path: "/v1/projects/{id}/token-trusts/{trustId}", Tags: []string{"Token federation"},
		Summary: "Delete a federation trust rule", DefaultStatus: http.StatusNoContent,
		Description: "CI using the rule can no longer exchange tokens; tokens it already issued expire on their own (minutes). Confirm with ?confirm=<rule name>."},
		func(ctx context.Context, in *trustDeleteIn) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			t, err := s.p2.tokens.GetTrust(ctx, p, in.ID, in.TrustID)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Confirm != t.Name {
				return nil, confirmRequired(fmt.Sprintf("Deleting trust rule “%s” (CI using it stops deploying)", t.Name), fmt.Sprintf("?confirm=%s (the rule's name)", t.Name))
			}
			if _, err := s.p2.tokens.DeleteTrust(ctx, p, in.ID, in.TrustID); err != nil {
				return nil, s.fail(err)
			}
			s.auditTrust(ctx, "token.trust_deleted", t)
			return nil, nil
		})

	type testIn struct {
		ID   string `path:"id" doc:"Project id."`
		Body tokens.TestInput
	}
	huma.Register(s.api, huma.Operation{OperationID: "test-token-trust", Method: http.MethodPost, Path: "/v1/projects/{id}/token-trusts/test", Tags: []string{"Token federation"},
		Summary: "Test a trust rule against a token or claims",
		Description: "A dry run: shows each condition (issuer, audience, subject, every claim condition, and with verify the signature and expiry) with the expected and actual values. " +
			"Nothing is issued. Pass a saved rule (trustId) or the unsaved form (rule), and a JWT (token) or its claims (claims)."},
		func(ctx context.Context, in *testIn) (*struct{ Body *tokens.TestResult }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			r, err := s.p2.tokens.TestTrust(ctx, p, in.ID, in.Body)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *tokens.TestResult }{r}, nil
		})

	s.registerTokenExchange()
}

// ---- POST /v1/tokens/exchange (RFC 8693) ----

// exchangeOut is the RFC 8693 §2.2.1 success response.
type exchangeOut struct {
	AccessToken     string `json:"access_token" doc:"The Kild token (kild_fed_…). Send it as Authorization: Bearer."`
	IssuedTokenType string `json:"issued_token_type" doc:"Always urn:ietf:params:oauth:token-type:access_token."`
	TokenType       string `json:"token_type" doc:"Always Bearer."`
	ExpiresIn       int    `json:"expires_in" doc:"Seconds until the token expires."`
	Scope           string `json:"scope,omitempty" doc:"Space-separated scopes, when narrower than the owner's rights."`
	TokenID         string `json:"kild_token_id" doc:"The token's id (revoke it early with DELETE /v1/me/tokens/{id} as the owner)."`
	TrustID         string `json:"kild_trust_id,omitempty" doc:"Token exchange: the trust rule that issued it."`
	ProjectID       string `json:"kild_project_id,omitempty" doc:"Token exchange: the rule's project."`
	EnvironmentID   string `json:"kild_environment_id,omitempty"`
	// device_code grant (CLI browser sign-in)
	TokenName string           `json:"kild_token_name,omitempty" doc:"device_code grant: the token's name, e.g. kild CLI on LAPTOP-7."`
	ExpiresAt *time.Time       `json:"kild_expires_at,omitempty" doc:"device_code grant: when the token expires (renew it with POST /v1/me/tokens/{id}/rotate)."`
	User      *exchangeOutUser `json:"kild_user,omitempty" doc:"device_code grant: who approved the sign-in; the token acts as them."`
}

type exchangeOutUser struct {
	ID    string `json:"id"`
	Email string `json:"email"`
	Name  string `json:"name"`
	Role  string `json:"role"`
}

// exchangeErr is the RFC 6749 §5.2 error response.
type exchangeErr struct {
	Error       string              `json:"error" doc:"invalid_request, invalid_grant, invalid_scope, invalid_target, unsupported_grant_type, unauthorized_client, slow_down or temporarily_unavailable; for the device_code grant also authorization_pending, access_denied and expired_token (RFC 8628 3.5)."`
	Description string              `json:"error_description" doc:"What happened, why, and how to fix it."`
	What        string              `json:"kild_what,omitempty"`
	Why         string              `json:"kild_why,omitempty"`
	Fix         string              `json:"kild_fix,omitempty"`
	Matches     []tokens.TrustRef   `json:"kild_matches,omitempty" doc:"409: the rules that all match; pass one as trust_id."`
	Checks      []tokens.TrustCheck `json:"kild_failed_conditions,omitempty" doc:"With trust_id: the conditions that failed (expected values are not revealed)."`
}

func (s *Server) registerTokenExchange() {
	s.registerDevice()
	s.mux.HandleFunc("POST /v1/tokens/exchange", s.serveExchange)
	reg := s.api.OpenAPI().Components.Schemas
	reqSchema := reg.Schema(reflect.TypeFor[tokens.ExchangeRequest](), true, "TokenExchangeRequest")
	okSchema := reg.Schema(reflect.TypeFor[exchangeOut](), true, "TokenExchangeResponse")
	errSchema := reg.Schema(reflect.TypeFor[exchangeErr](), true, "TokenExchangeError")
	errResp := func(d string) *huma.Response {
		return &huma.Response{Description: d, Content: map[string]*huma.MediaType{"application/json": {Schema: errSchema}}}
	}
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "exchange-token", Method: http.MethodPost, Path: "/v1/tokens/exchange", Tags: []string{"Token federation"},
		Summary: "Exchange an OIDC token for a Kild token (RFC 8693)", Security: public,
		Description: "Public. CI sends its OIDC ID token (GitHub Actions: request it for audience tokens.federation.default_audience, job permission `id-token: write`) and gets a short-lived " +
			"federated Kild token from the project trust rule that matches its issuer, audience, subject and claims. The signature is checked against the issuer's published keys (discovery + JWKS, cached), " +
			"as are exp, nbf and iat (with tokens.federation.clock_skew). Body: `application/x-www-form-urlencoded` (RFC 8693) or JSON with the same field names: " +
			"grant_type=" + tokens.GrantTokenExchange + ", subject_token=<JWT>, subject_token_type=" + tokens.TokenTypeJWT + " (or id_token; optional), and optionally scope (narrower scopes), " +
			"audience (only rules with that audience) and trust_id (required when several rules match: the 409 lists them). Errors follow RFC 6749 §5.2 with what/why/fix in error_description. " +
			"Rate limited per address (tokens.federation.rate_limit). `kild auth exchange` does all of this in GitHub Actions. " +
			"The same endpoint collects CLI browser sign-ins (RFC 8628 3.4): grant_type=" + tokens.GrantDeviceCode + " and device_code from POST /v1/auth/device; it answers " +
			"authorization_pending until someone approves, slow_down when polled faster than the interval (add 5 seconds), access_denied, expired_token, or the personal token with kild_user and kild_expires_at.",
		RequestBody: &huma.RequestBody{Required: true, Content: map[string]*huma.MediaType{
			"application/x-www-form-urlencoded": {Schema: reqSchema}, "application/json": {Schema: reqSchema}}},
		Responses: map[string]*huma.Response{
			"200": {Description: "A federated token", Content: map[string]*huma.MediaType{"application/json": {Schema: okSchema}}},
			"400": errResp("The request or the OIDC token was refused (error says which)"),
			"409": errResp("Several trust rules match: pass trust_id"),
			"429": errResp("Too many exchanges from this address (Retry-After)"),
			"503": errResp("The issuer's discovery document or keys could not be loaded"),
		}})
}

func (s *Server) serveExchange(w http.ResponseWriter, r *http.Request) {
	var req tokens.ExchangeRequest
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch ct {
	case "application/json":
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeExchangeErr(w, &tokens.ExchangeError{Status: 400, Code: "invalid_request", What: "The body is not valid JSON", Why: err.Error(),
				Fix: "send a JSON object with grant_type, subject_token and subject_token_type, or use application/x-www-form-urlencoded."})
			return
		}
	case "application/x-www-form-urlencoded", "":
		if err := r.ParseForm(); err != nil {
			writeExchangeErr(w, &tokens.ExchangeError{Status: 400, Code: "invalid_request", What: "The form body can't be read", Why: err.Error(), Fix: "send application/x-www-form-urlencoded fields."})
			return
		}
		f := r.PostForm
		req = tokens.ExchangeRequest{GrantType: f.Get("grant_type"), SubjectToken: f.Get("subject_token"), SubjectTokenType: f.Get("subject_token_type"),
			RequestedTokenType: f.Get("requested_token_type"), Audience: f.Get("audience"), Scope: f.Get("scope"), TrustID: f.Get("trust_id"),
			DeviceCode: f.Get("device_code"), ClientID: f.Get("client_id")}
	default:
		writeExchangeErr(w, &tokens.ExchangeError{Status: 400, Code: "invalid_request", What: "Unsupported Content-Type " + ct,
			Why: "The exchange takes a form (RFC 8693) or JSON.", Fix: "send Content-Type: application/x-www-form-urlencoded or application/json."})
		return
	}
	req.IP = s.clientIP(r)
	res, err := s.p2.tokens.Exchange(r.Context(), req)
	if err != nil {
		var xe *tokens.ExchangeError
		if !errors.As(err, &xe) {
			s.log.Error("token exchange", "err", err)
			xe = &tokens.ExchangeError{Status: 500, Code: "server_error", What: "The exchange failed on the server", Why: "It has been logged.", Fix: "retry; if it keeps failing, an admin checks the server logs (journalctl -u kild)."}
		}
		writeExchangeErr(w, xe)
		return
	}
	out := exchangeOut{AccessToken: res.Secret, IssuedTokenType: tokens.TokenTypeAccess, TokenType: "Bearer",
		ExpiresIn: max(1, int(time.Until(res.Token.ExpiresAt).Seconds())), Scope: strings.Join(res.Token.Scopes, " "),
		TokenID: res.Token.ID, ProjectID: res.Token.ProjectID, EnvironmentID: res.Token.EnvironmentID}
	if res.Trust != nil {
		out.TrustID = res.Trust.ID
	}
	if res.Token.Source == domain.SourcePeer {
		s.peerPages.forget() // the page it is for asks right away
	}
	if u := res.User; u != nil {
		exp := res.Token.ExpiresAt
		out.TokenName, out.ExpiresAt = res.Token.Name, &exp
		out.User = &exchangeOutUser{ID: u.ID, Email: u.Email, Name: u.Name, Role: string(u.Role)}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store") // RFC 6749 §5.1
	w.Header().Set("Pragma", "no-cache")
	_ = json.NewEncoder(w).Encode(out)
}

func writeExchangeErr(w http.ResponseWriter, e *tokens.ExchangeError) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if e.RetryAfter > 0 {
		w.Header().Set("Retry-After", fmt.Sprint(int(e.RetryAfter.Seconds())+1))
	}
	w.WriteHeader(e.Status)
	_ = json.NewEncoder(w).Encode(exchangeErr{Error: e.Code, Description: e.Description(), What: e.What, Why: e.Why, Fix: e.Fix, Matches: e.Matches, Checks: e.Checks})
}

func (s *Server) auditTrust(ctx context.Context, action string, t *tokens.Trust) {
	s.auditQuiet(ctx, audit.Entry{Action: action, TargetKind: "token_trust", TargetID: t.ID, TargetName: t.Name, ProjectID: t.ProjectID,
		Meta: map[string]any{"issuer": t.Issuer, "subject": t.Subject, "environmentId": t.EnvironmentID}})
}
