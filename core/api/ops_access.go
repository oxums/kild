package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/access"
	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/challenge"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/previews"
	"github.com/lu2000luk/kild/core/router/edge"
	"github.com/lu2000luk/kild/core/router/gate"
	"github.com/lu2000luk/kild/core/share"
	"github.com/lu2000luk/kild/core/sso"
	"github.com/lu2000luk/kild/core/store"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Access policies and share links (D199): the API around core/access and
// core/share. A policy is a service's config.access (staged, checked here
// by checkAccessConfig); passwords, machine tokens, "sign everyone out" and
// the project default are records changed here, each audited. The sign-in
// pages are served under the reserved path (core/access, through
// core/challenge); Kild's own host hands Kild and single sign-on sign-ins
// over at /v1/access/handoff. Live: access.updated and share.updated on
// env.<id>.

// accessState is the server's access and share-link state.
type accessState struct {
	svc    *access.Service
	shares *share.Service
}

func (s *Server) initSvcAccess() {
	var mail access.Mailer
	if s.p2.notify != nil {
		mail = s.p2.notify
	}
	shares := share.New(s.st, s.cfg, s.log)
	svc := access.New(s.st, s.cfg, s.log, mail, s.gate.ch.Keys, shares)
	shares.Changed = svc.Invalidate
	svc.PublicURL = s.publicURL
	svc.Resync = s.deploy.ResyncRoutes
	svc.Challenged = func(ctx context.Context, ws, pid string) bool {
		p, err := s.gate.ch.Effective(ctx, s.st, ws, pid)
		return err == nil && p != nil
	}
	s.svcAcc = &accessState{svc: svc, shares: shares}
	edge.RegisterGateCheck(gate.AccessCheck, svc.RouteCheck)
	edge.ShareRoutes = shares.Routes
	challenge.AccessPages = svc.ServeVisit(func(ctx context.Context, rid string) (string, error) { return s.index.env(ctx, rid) })
}

func (s *Server) startSvcAccess(ctx context.Context) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.svcAcc.shares.Run(ctx, s.deploy.ResyncRoutes, time.Minute)
	}()
}

// checkAccessConfig refuses a policy the instance cannot run (checkConfig).
func (s *Server) checkAccessConfig(k domain.ResourceKind, cfg map[string]any) error {
	raw, ok := cfg["access"]
	if !ok || raw == nil {
		return nil
	}
	if k != domain.KindService {
		return fmt.Errorf("%w: config.access: only services take an access policy", store.ErrInvalid)
	}
	var p access.Policy
	if err := remarshal(raw, &p); err != nil {
		return fmt.Errorf("%w: config.access: %v. Write it as in the docs (Access policies)", store.ErrInvalid, err)
	}
	errs, need := p.Validate()
	if p.Protected {
		if !access.Flag.On(s.cfg, config.Instance) {
			errs = append(errs, "config.access: access policies are switched off (flags.access); turn them on in Settings › Flags, or set protected to false")
		}
		if need.SMTP && (s.p2.notify == nil || !s.p2.notify.EmailConfigured()) {
			errs = append(errs, "config.access.methods.email: emailed codes need SMTP, and notify.smtp.host is not set; set it up in Settings › Notifications (or kild config set notify.smtp.host smtp.example.com), or pick another way in")
		}
		if need.PublicURL && s.publicURL() == "" {
			errs = append(errs, "config.access.methods: Kild accounts and single sign-on hand the sign-in over from Kild's own address, and server.public_url is not set; set it (kild config set server.public_url https://kild.example.com)")
		}
		if p.Methods.Tailscale != nil && !deploy.SetExposureOnly.Get(s.cfg, config.Instance) {
			errs = append(errs, "config.access.methods.tailscale: tailnet identities are trusted only while net.publish.exposure_only is on (otherwise a request could skip the Tailscale front); turn it on")
		}
		if missing := s.routersWithout(context.Background()); len(missing) > 0 {
			errs = append(errs, "config.access: the router "+strings.Join(missing, ", ")+" cannot run access checks; update it (Settings › Components), or serve this service through one that can")
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s. Fix them in the service's Access settings and stage again", store.ErrInvalid, strings.Join(errs, "; "))
}

// routersWithout names enabled routers that lack the access capability.
func (s *Server) routersWithout(ctx context.Context) []string {
	insts, err := s.deploy.Components().Instances(ctx, deploy.KindIngress)
	if err != nil {
		return nil
	}
	var out []string
	for _, in := range insts {
		if !in.Enabled {
			continue
		}
		c, err := s.deploy.Components().Ingress(in.ID)
		if err != nil {
			continue
		}
		res, err := c.GetCapabilities(ctx, connect.NewRequest(&ingressv1.GetCapabilitiesRequest{}))
		if err != nil || res.Msg.Capabilities.GetRole() != ingressv1.Role_ROLE_ROUTER {
			continue
		}
		if !res.Msg.Capabilities.GetAccess() {
			out = append(out, in.ID)
		}
	}
	return out
}

// AccessView is a service's access settings.
type AccessView struct {
	Policy      access.Policy       `json:"policy" doc:"The policy that applies: the service's own, else the project default, else public."`
	Own         bool                `json:"own" doc:"The service sets config.access itself."`
	FromDefault bool                `json:"fromDefault" doc:"The project default applies (the service sets none)."`
	Status      *access.Status      `json:"status"`
	Default     *access.ProjectDflt `json:"default" doc:"The project's default policy, if any."`
	Ready       AccessReady         `json:"ready" doc:"What each way in needs, and whether this instance has it."`
	SignIn      string              `json:"signIn,omitempty" doc:"The sign-in page on the service's first domain."`
	CanEdit     bool                `json:"canEdit"`
	Suggest     []string            `json:"suggest" doc:"Bypass paths worth considering (health checks, webhooks)."`
}

// AccessReady says which ways in this instance can offer.
type AccessReady struct {
	Email        bool                 `json:"email" doc:"SMTP is set up (notify.smtp.host)."`
	PublicURL    bool                 `json:"publicUrl" doc:"server.public_url is set (Kild accounts, single sign-on)."`
	SSO          []sso.PublicProvider `json:"sso" doc:"Enabled single sign-on providers."`
	Tailscale    bool                 `json:"tailscale" doc:"net.publish.exposure_only is on (tailnet identities are trusted)."`
	Routers      bool                 `json:"routers" doc:"Every enabled router runs access checks."`
	ReservedPath string               `json:"reservedPath" doc:"router.reserved_path: sign-in pages live under it."`
}

func (s *Server) accessView(ctx context.Context, e *domain.Environment, pr *domain.Project, rid string, r *domain.Resource, canEdit bool) (*AccessView, error) {
	st, err := s.svcAcc.svc.StatusOf(ctx, rid)
	if err != nil {
		return nil, err
	}
	dflt, err := s.svcAcc.svc.Default(ctx, pr.ID)
	if err != nil {
		return nil, err
	}
	v := &AccessView{Status: st, Default: dflt, CanEdit: canEdit, Suggest: []string{"/healthz", "/health", "/webhooks/*", "/.well-known/*", "/favicon.ico"}}
	own, set := access.Of(r)
	_, previewErr := previews.Get(ctx, s.st, e.ID)
	v.Policy, _ = access.Effective(r, dflt, previewErr == nil)
	v.Own = set
	v.FromDefault = !set && v.Policy.Protected
	if set {
		v.Policy = own
	}
	providers, _ := s.team.sso.Public(ctx)
	v.Ready = AccessReady{Email: s.p2.notify != nil && s.p2.notify.EmailConfigured(), PublicURL: s.publicURL() != "", SSO: providers,
		Tailscale: deploy.SetExposureOnly.Get(s.cfg, config.Instance), Routers: len(s.routersWithout(ctx)) == 0,
		ReservedPath: "/" + strings.Trim(edge.SetReservedPath.Get(s.cfg, config.Instance), "/")}
	if u := serviceURL(r); u != "" {
		v.SignIn = u + v.Ready.ReservedPath + "/access/login"
	}
	return v, nil
}

// TokenCreated is a new machine token: its value is shown this once.
type TokenCreated struct {
	Token access.TokenEntry `json:"token"`
	Value string            `json:"value" doc:"Send it as Authorization: Bearer <value>. Kild keeps only its hash, so copy it now."`
}

func (s *Server) accessChanged(ctx context.Context, envID, rid string) {
	s.bus.PublishEphemeral(store.NewEvent(ctx, domain.TopicEnv(envID), "access.updated", rid, nil))
}

func (s *Server) registerSvcAccess() {
	s.initSvcAccess()
	tags := []string{"Access"}

	huma.Register(s.api, huma.Operation{OperationID: "get-service-access", Method: http.MethodGet, Path: "/v1/resources/{id}/access", Tags: tags,
		Summary: "A service's access settings",
		Description: "The policy that applies (its own config.access, else the project default), its password and machine tokens (names only), " +
			"and what each way in needs from this instance. The policy itself is changed by staging config.access."},
		func(ctx context.Context, in *resourceIn) (*struct{ Body AccessView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, _, r, err := s.resource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			can, _ := s.Authz.Can(ctx, p, authz.Edit, authz.Resource{Kind: authz.KindEnvironment, ID: e.ID, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, Env: e})
			v, err := s.accessView(ctx, e, pr, in.ID, r, can)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body AccessView }{*v}, nil
		})

	type pwIn struct {
		ID   string `path:"id"`
		Body struct {
			Password string `json:"password" minLength:"8" maxLength:"200" doc:"The shared password (stored sealed; never returned)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "set-service-access-password", Method: http.MethodPut, Path: "/v1/resources/{id}/access/password", Tags: tags,
		Summary:     "Set a service's shared password",
		Description: "Used when its policy has methods.password. Changing it signs out everyone who signed in with the old one. Needs edit rights; audited (without the value)."},
		func(ctx context.Context, in *pwIn) (*struct{ Body AccessView }, error) {
			return s.accessWrite(ctx, in.ID, "access.password.set", func(tx store.Tx, e *domain.Environment, rid string) error {
				return s.svcAcc.svc.SetPassword(ctx, tx, e.ProjectID, rid, in.Body.Password)
			})
		})
	type confirmIn struct {
		ID      string `path:"id"`
		Confirm bool   `query:"confirm"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-service-access-password", Method: http.MethodDelete, Path: "/v1/resources/{id}/access/password", Tags: tags,
		Summary: "Remove a service's shared password", Description: "Visitors can no longer sign in with a password; those signed in with it are signed out. Needs confirm=true; audited."},
		func(ctx context.Context, in *confirmIn) (*struct{ Body AccessView }, error) {
			if !in.Confirm {
				return nil, s.fail(confirmRequired("Removing the password", "?confirm=true"))
			}
			return s.accessWrite(ctx, in.ID, "access.password.remove", func(tx store.Tx, e *domain.Environment, rid string) error {
				return s.svcAcc.svc.SetPassword(ctx, tx, e.ProjectID, rid, "")
			})
		})
	huma.Register(s.api, huma.Operation{OperationID: "sign-out-all", Method: http.MethodPost, Path: "/v1/services/{id}/access/sign-out-all", Tags: tags,
		Summary: "Sign everyone out of a service",
		Description: "Every session ends at its next request (routers refuse sessions issued before now). People signed in with a Kild account or single sign-on " +
			"are signed in again without a prompt if they still qualify; others sign in again. Needs edit rights and confirm=true; audited."},
		func(ctx context.Context, in *confirmIn) (*struct{ Body AccessView }, error) {
			if !in.Confirm {
				return nil, s.fail(confirmRequired("Signing everyone out", "?confirm=true"))
			}
			return s.accessWrite(ctx, in.ID, "access.sign_out_all", func(tx store.Tx, e *domain.Environment, rid string) error {
				return s.svcAcc.svc.SignOutAll(ctx, tx, e.ProjectID, rid)
			})
		})

	type tokIn struct {
		ID   string `path:"id"`
		Body struct {
			Name string `json:"name" minLength:"1" maxLength:"80" doc:"What uses it, e.g. ci-smoke-tests."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-access-token", Method: http.MethodPost, Path: "/v1/resources/{id}/access/tokens", Tags: tags,
		Summary:     "Make a machine token",
		Description: "Programs send it as Authorization: Bearer <value> to reach a protected service (when its policy has methods.tokens). The value is returned once; Kild keeps its SHA-256. Needs edit rights; audited."},
		func(ctx context.Context, in *tokIn) (*struct{ Body TokenCreated }, error) {
			var out TokenCreated
			_, err := s.accessWrite(ctx, in.ID, "access.token.create", func(tx store.Tx, e *domain.Environment, rid string) error {
				t, v, err := s.svcAcc.svc.CreateToken(ctx, tx, e.ProjectID, rid, in.Body.Name, principalFrom(ctx).User.ID, s.envChain(ctx, e))
				if err == nil {
					out = TokenCreated{Token: *t, Value: v}
				}
				return err
			})
			if err != nil {
				return nil, err
			}
			return &struct{ Body TokenCreated }{out}, nil
		})
	type tokDel struct {
		ID      string `path:"id"`
		TokenID string `path:"tokenId"`
		Confirm bool   `query:"confirm"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-access-token", Method: http.MethodDelete, Path: "/v1/resources/{id}/access/tokens/{tokenId}", Tags: tags,
		Summary: "Delete a machine token", Description: "Programs using it are refused from the next route sync. Needs confirm=true; audited."},
		func(ctx context.Context, in *tokDel) (*struct{ Body AccessView }, error) {
			if !in.Confirm {
				return nil, s.fail(confirmRequired("Deleting the token", "?confirm=true"))
			}
			return s.accessWrite(ctx, in.ID, "access.token.delete", func(tx store.Tx, e *domain.Environment, rid string) error {
				_, err := s.svcAcc.svc.DeleteToken(ctx, tx, e.ProjectID, rid, in.TokenID)
				return err
			})
		})

	// ---- the project default ----

	huma.Register(s.api, huma.Operation{OperationID: "get-project-access-default", Method: http.MethodGet, Path: "/v1/projects/{id}/access-default", Tags: tags,
		Summary: "A project's default access policy", Description: "Applies to services that set no config.access (only in PR preview environments when previewsOnly). null: none."},
		func(ctx context.Context, in *idPath) (*struct{ Body *access.ProjectDflt }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			pr, err := s.Authz.Project(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			d, err := s.svcAcc.svc.Default(ctx, pr.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *access.ProjectDflt }{d}, nil
		})
	type dfltIn struct {
		ID   string `path:"id"`
		Body access.ProjectDflt
	}
	huma.Register(s.api, huma.Operation{OperationID: "set-project-access-default", Method: http.MethodPut, Path: "/v1/projects/{id}/access-default", Tags: tags,
		Summary: "Set a project's default access policy", Description: "E.g. every PR preview needs a Kild login. Checked like config.access. Needs manage rights on the project; audited."},
		func(ctx context.Context, in *dfltIn) (*struct{ Body *access.ProjectDflt }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			pr, err := s.Authz.Project(ctx, p, authz.Manage, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.checkAccessConfig(domain.KindService, map[string]any{"access": in.Body.Policy}); err != nil {
				return nil, s.fail(err)
			}
			d := in.Body
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				before, err := s.svcAcc.svc.SetDefault(ctx, tx, pr.ID, &d)
				if err != nil {
					return err
				}
				return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "access.default.set", TargetKind: "project", TargetID: pr.ID, TargetName: pr.Name,
					WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, Before: before, After: d})
			})
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *access.ProjectDflt }{&d}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "delete-project-access-default", Method: http.MethodDelete, Path: "/v1/projects/{id}/access-default", Tags: tags,
		Summary: "Remove a project's default access policy", Description: "Services without their own policy become public. Needs confirm=true; audited."},
		func(ctx context.Context, in *struct {
			ID      string `path:"id"`
			Confirm bool   `query:"confirm"`
		}) (*struct{ Body *access.ProjectDflt }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			pr, err := s.Authz.Project(ctx, p, authz.Manage, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if !in.Confirm {
				return nil, s.fail(confirmRequired("Removing the default policy makes unprotected services public; it", "?confirm=true"))
			}
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				before, err := s.svcAcc.svc.SetDefault(ctx, tx, pr.ID, nil)
				if err != nil || before == nil {
					return err
				}
				return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "access.default.remove", TargetKind: "project", TargetID: pr.ID, TargetName: pr.Name,
					WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, Before: before})
			})
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *access.ProjectDflt }{nil}, nil
		})

	// ---- browser flows and keys (plain handlers, documented below) ----

	s.mux.HandleFunc("GET "+access.HandoffPath, s.serveAccessHandoff)
	s.mux.HandleFunc("GET /.well-known/kild/jwks.json", s.serveAccessJWKS)
	oapi := s.api.OpenAPI()
	oapi.AddOperation(&huma.Operation{OperationID: "access-handoff", Method: http.MethodGet, Path: access.HandoffPath, Tags: tags,
		Summary: "Hand a Kild sign-in over to a protected service (browser)",
		Description: "The sign-in page of a service sends visitors here (method kild or sso). Without a Kild session it goes to /signin first; with one that qualifies " +
			"it redirects to <proto>://<host><reserved>/access/callback with a one-time code (single use, access.handoff.lifetime, bound to the host and service).",
		Parameters: []*huma.Param{{Name: "resource", In: "query", Required: true, Schema: &huma.Schema{Type: "string"}},
			{Name: "host", In: "query", Required: true, Schema: &huma.Schema{Type: "string"}},
			{Name: "proto", In: "query", Schema: &huma.Schema{Type: "string", Enum: []any{"http", "https"}}},
			{Name: "method", In: "query", Schema: &huma.Schema{Type: "string", Enum: []any{"kild", "sso"}}},
			{Name: "rd", In: "query", Description: "A path on the service to return to.", Schema: &huma.Schema{Type: "string"}}},
		Responses: map[string]*huma.Response{"302": {Description: "To the service, to /signin or to single sign-on"}, "403": {Description: "A page saying why not, and what to do"}}})
	oapi.AddOperation(&huma.Operation{OperationID: "access-jwks", Method: http.MethodGet, Path: "/.well-known/kild/jwks.json", Tags: tags,
		Summary: "Keys for X-Kild-Identity",
		Description: "The public keys (ES256, JWK Set) that sign the X-Kild-Identity token protected services receive. A service can also fetch its own project's keys at " +
			"<its host><reserved>/access/jwks.json. Pick the key by kid; check iss, aud (the service id) and exp.",
		Responses: map[string]*huma.Response{"200": {Description: "A JWK Set"}}})

	s.registerShares()
}

// accessWrite runs a change to a service's access records with edit
// rights, audits it and tells open pages.
func (s *Server) accessWrite(ctx context.Context, id, action string, f func(tx store.Tx, e *domain.Environment, rid string) error) (*struct{ Body AccessView }, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, s.fail(err)
	}
	e, pr, _, r, err := s.resource(ctx, p, authz.Edit, id)
	if err != nil {
		return nil, s.fail(err)
	}
	if r.Kind != domain.KindService {
		return nil, s.fail(fmt.Errorf("%w: only services have access settings", store.ErrInvalid))
	}
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		if err := f(tx, e, id); err != nil {
			return err
		}
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: action, TargetKind: "service", TargetID: id, TargetName: r.Name, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID})
	})
	if err != nil {
		return nil, s.fail(err)
	}
	s.accessChanged(ctx, e.ID, id)
	v, err := s.accessView(ctx, e, pr, id, r, true)
	if err != nil {
		return nil, s.fail(err)
	}
	return &struct{ Body AccessView }{*v}, nil
}

// serveAccessHandoff is the Kild-host half of a Kild or SSO sign-in.
func (s *Server) serveAccessHandoff(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rid, host, method := q.Get("resource"), strings.ToLower(q.Get("host")), q.Get("method")
	rd := challenge.SafeRedirect(q.Get("rd"), "")
	proto := "https"
	if q.Get("proto") == "http" {
		proto = "http"
	}
	if method != access.MethodSSO {
		method = access.MethodKild
	}
	envID, err := s.index.env(r.Context(), rid)
	if err != nil || host == "" || strings.ContainsAny(host, "/@?#\\") {
		accessPage(w, http.StatusBadRequest, "This sign-in link is broken", "It names no service Kild knows. Go back to the site and start again.")
		return
	}
	p := principalFrom(r.Context())
	if p == nil || p.Session == nil {
		if method == access.MethodSSO {
			prov := ""
			if res := s.resourceAt(r.Context(), envID, 0, rid); res != nil {
				if pol, ok := access.Of(res); ok && pol.Methods.SSO != nil {
					prov = pol.Methods.SSO.Provider
				}
			}
			if prov == "" {
				if list, _ := s.team.sso.Public(r.Context()); len(list) == 1 {
					prov = list[0].ID
				}
			}
			if prov != "" {
				http.Redirect(w, r, "/v1/sso/"+url.PathEscape(prov)+"/start?redirect="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
				return
			}
		}
		http.Redirect(w, r, "/signin?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
		return
	}
	who := access.Person{UserID: p.User.ID, Email: p.User.Email}
	if _, _, err := s.Authz.Env(r.Context(), p, authz.Read, envID); err == nil {
		who.Member = true
	}
	if ss, ok := s.st.(sso.Store); ok {
		if prov, err := ss.SSOSessionProvider(r.Context(), p.Session.ID); err == nil {
			who.SSOProvider = prov
		}
	}
	code, err := s.svcAcc.svc.Handoff(r.Context(), envID, rid, host, method, who)
	if err != nil {
		var he *access.HandoffError
		if errors.As(err, &he) {
			accessPage(w, http.StatusForbidden, he.Title, he.Detail)
			return
		}
		s.log.Warn("access handoff", "err", err)
		accessPage(w, http.StatusServiceUnavailable, "Sign-in is unavailable", "Kild could not finish the sign-in. Try again in a moment.")
		return
	}
	reserved := "/" + strings.Trim(edge.SetReservedPath.Get(s.cfg, config.Instance), "/")
	http.Redirect(w, r, proto+"://"+host+reserved+"/access/callback?"+url.Values{"code": {code}, "rd": {rd}}.Encode(), http.StatusFound)
}

func accessPage(w http.ResponseWriter, status int, title, detail string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<!doctype html><meta name="viewport" content="width=device-width"><title>%s</title><body style="font:16px system-ui;max-width:32rem;margin:15vh auto;padding:0 1rem;color:#e4e4e7;background:#0b0b0c"><h1 style="font-size:1.3rem">%s</h1><p style="color:#a1a1aa">%s</p></body>`,
		html.EscapeString(title), html.EscapeString(title), html.EscapeString(detail))
}

// serveAccessJWKS lists every project's identity key (public halves only).
func (s *Server) serveAccessJWKS(w http.ResponseWriter, r *http.Request) {
	keys, err := s.svcAcc.svc.JWKS(r.Context())
	if err != nil {
		http.Error(w, "the keys could not be read; try again", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
}

// accessMembersChanged renews Kild-account sessions in the projects a
// membership change touches (a workspace change: all its projects).
func (s *Server) accessMembersChanged(ctx context.Context, scope domain.MemberScope, id string) {
	pids := []string{id}
	if scope == domain.MemberOfWorkspace {
		pids = nil
		list, err := s.st.ListProjects(ctx, store.ProjectFilter{WorkspaceID: id}, store.Page{Limit: 1000})
		if err != nil {
			s.log.Warn("access: membership change: list projects", "err", err)
			return
		}
		for _, p := range list.Items {
			pids = append(pids, p.ID)
		}
	}
	if len(pids) == 0 || s.svcAcc == nil {
		return
	}
	if err := s.svcAcc.svc.MembersChanged(ctx, slices.Compact(pids)...); err != nil {
		s.log.Warn("access: membership change", "err", err)
	}
}
