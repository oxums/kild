package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/share"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/tcphttp"
)

// Share links (D199): a private service or port opened to anyone with the
// URL, for a while. Making, extending and revoking one needs deploy rights
// on the environment; each is audited. Live: share.updated on env.<id>.

// ShareView is a share link as the API shows it.
type ShareView struct {
	*share.Link
	Serving bool   `json:"serving" doc:"Its service has a deployment on the router, so the link answers."`
	Live    bool   `json:"live" doc:"Not expired and not used up."`
	Service string `json:"service,omitempty" doc:"The service's name."`
}

// ShareCreate makes a share link.
type ShareCreate struct {
	Port            int    `json:"port,omitempty" minimum:"0" maximum:"65535" doc:"The service port to open; 0: its PORT."`
	LifetimeSeconds int    `json:"lifetimeSeconds,omitempty" minimum:"0" doc:"How long it works; 0: share.default_lifetime (at most share.max_lifetime)."`
	Password        string `json:"password,omitempty" maxLength:"200" doc:"Visitors type it once (stored sealed)."`
	MaxUses         int    `json:"maxUses,omitempty" minimum:"0" doc:"Visitors it lets in (one per browser); 0: no limit."`
	Note            string `json:"note,omitempty" maxLength:"200" doc:"Who or what it is for."`
}

func (s *Server) shareView(l *share.Link, names map[string]string) ShareView {
	return ShareView{Link: share.View(l), Live: l.Live(s.svcAcc.shares.Now()), Serving: s.shareServing(l), Service: names[l.ResourceID]}
}

// shareServing reports whether the link's service has a route on its router.
func (s *Server) shareServing(l *share.Link) bool {
	for _, e := range s.deploy.RouteErrors(l.ResourceID) {
		if e.Kind == "http" {
			return false
		}
	}
	return true
}

func (s *Server) shareChanged(ctx context.Context, envID, id string) {
	s.bus.PublishEphemeral(store.NewEvent(ctx, domain.TopicEnv(envID), "share.updated", id, nil))
}

// shareFail turns share problems into API problems.
func (s *Server) shareFail(err error) error {
	var p *share.Problem
	if errors.As(err, &p) {
		return problem(p.Status, p.Code, p.Title, p.Detail)
	}
	return s.fail(err)
}

func (s *Server) registerShares() {
	tags := []string{"Share links"}

	type createIn struct {
		ID   string `path:"id" doc:"Service id."`
		Body ShareCreate
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-share", Method: http.MethodPost, Path: "/v1/resources/{id}/shares", Tags: tags,
		Summary: "Share a service for a while",
		Description: "Makes a link on a random host under the generated-domain base (share.host_pattern) that opens the service, or one of its ports, to anyone " +
			"holding it until it expires (share.default_lifetime, at most share.max_lifetime), is used up or is revoked. The service's own access policy does not apply " +
			"on the link; its password and use limit do. Needs deploy rights; audited."},
		func(ctx context.Context, in *createIn) (*struct{ Body ShareView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, head, r, err := s.resource(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if r.Kind != domain.KindService {
				return nil, s.fail(problem(http.StatusConflict, "not_a_service", "Only services can be shared", "Share links open a service's web port; "+r.Name+" is a "+string(r.Kind)+"."))
			}
			chain := s.envChain(ctx, e)
			if !share.SetEnabled.Get(s.cfg, chain) {
				return nil, s.fail(problem(http.StatusConflict, "share_disabled", "Share links are off", "share.enabled is off for this environment. Turn it on in Settings › Share links (or kild config set share.enabled true)."))
			}
			router, err := s.deploy.RouterFor(ctx, e.ProjectID, e.ID, head.Document, r)
			if err != nil {
				return nil, s.fail(err)
			}
			l, err := s.svcAcc.shares.Create(ctx, share.CreateInput{ProjectID: e.ProjectID, EnvironmentID: e.ID, ResourceID: in.ID, Router: router,
				Base: config.UIDomainsBase.Get(s.cfg, chain), Port: in.Body.Port, Lifetime: time.Duration(in.Body.LifetimeSeconds) * time.Second,
				Password: in.Body.Password, MaxUses: in.Body.MaxUses, Note: strings.TrimSpace(in.Body.Note), Actor: p.User.ID, Chain: chain, Taken: s.hostTaken})
			if err != nil {
				return nil, s.shareFail(err)
			}
			_ = audit.RecordWith(ctx, s.cfg, s.st, audit.Entry{Action: "share.create", TargetKind: "service", TargetID: in.ID, TargetName: r.Name, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID,
				After: map[string]any{"link": l.ID, "host": l.Host, "port": l.Port, "expiresAt": l.ExpiresAt, "maxUses": l.MaxUses, "password": l.HasPassword}})
			s.shareChanged(ctx, e.ID, l.ID)
			return &struct{ Body ShareView }{s.shareView(l, map[string]string{in.ID: r.Name})}, nil
		})

	type listIn struct {
		ID       string `path:"id" doc:"Environment id."`
		Resource string `query:"resource" doc:"Only this service's links."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-shares", Method: http.MethodGet, Path: "/v1/environments/{id}/shares", Tags: tags,
		Summary: "An environment's share links", Description: "Newest first, live and used up (expired links are cleaned up a day later). One query."},
		func(ctx context.Context, in *listIn) (*struct{ Body []ShareView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			list, err := s.svcAcc.shares.List(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			names := map[string]string{}
			if head, err := s.st.GetRevision(ctx, in.ID, 0); err == nil {
				for id, r := range head.Document.Resources {
					names[id] = r.Name
				}
			}
			out := []ShareView{}
			for _, l := range list {
				if in.Resource == "" || l.ResourceID == in.Resource {
					out = append(out, s.shareView(l, names))
				}
			}
			return &struct{ Body []ShareView }{out}, nil
		})

	// shareAt loads a link with deploy rights on its environment.
	shareAt := func(ctx context.Context, id string) (*share.Link, *domain.Environment, *domain.Project, error) {
		p, err := me(ctx)
		if err != nil {
			return nil, nil, nil, err
		}
		l, err := s.svcAcc.shares.Get(ctx, s.st, id)
		if err != nil {
			return nil, nil, nil, err
		}
		e, pr, err := s.Authz.Env(ctx, p, authz.Deploy, l.EnvironmentID)
		return l, e, pr, err
	}
	type extendIn struct {
		ID   string `path:"id"`
		Body struct {
			BySeconds int `json:"bySeconds" minimum:"60" doc:"Added to its expiry (from now if it already expired); the result may be at most share.max_lifetime from now."`
			IfVersion int `json:"ifVersion,omitempty" doc:"The version you saw; another change since answers 409."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "extend-share", Method: http.MethodPost, Path: "/v1/shares/{id}/extend", Tags: tags,
		Summary: "Extend a share link", Description: "Needs deploy rights; audited. With ifVersion, of an extension and a revocation made at the same moment one wins and the other answers 409."},
		func(ctx context.Context, in *extendIn) (*struct{ Body ShareView }, error) {
			l, e, pr, err := shareAt(ctx, in.ID)
			if err != nil {
				return nil, s.shareFail(err)
			}
			n, err := s.svcAcc.shares.Extend(ctx, l.ID, time.Duration(in.Body.BySeconds)*time.Second, in.Body.IfVersion, s.envChain(ctx, e))
			if err != nil {
				return nil, s.shareFail(err)
			}
			_ = audit.RecordWith(ctx, s.cfg, s.st, audit.Entry{Action: "share.extend", TargetKind: "service", TargetID: l.ResourceID, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID,
				Before: map[string]any{"link": l.ID, "expiresAt": l.ExpiresAt}, After: map[string]any{"link": l.ID, "expiresAt": n.ExpiresAt}})
			s.shareChanged(ctx, e.ID, l.ID)
			return &struct{ Body ShareView }{s.shareView(n, nil)}, nil
		})
	type revokeIn struct {
		ID        string `path:"id"`
		Confirm   bool   `query:"confirm" doc:"Required: the link stops working for everyone at once."`
		IfVersion int    `query:"ifVersion" doc:"The version you saw; another change since answers 409."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "revoke-share", Method: http.MethodDelete, Path: "/v1/shares/{id}", Tags: tags, DefaultStatus: http.StatusNoContent,
		Summary: "Revoke a share link", Description: "Its route goes at once; visitors who opened it are cut off. Needs deploy rights and confirm=true; audited."},
		func(ctx context.Context, in *revokeIn) (*empty, error) {
			if !in.Confirm {
				return nil, s.fail(confirmRequired("Revoking the link", "?confirm=true"))
			}
			l, e, pr, err := shareAt(ctx, in.ID)
			if err != nil {
				return nil, s.shareFail(err)
			}
			if _, err := s.svcAcc.shares.Revoke(ctx, l.ID, in.IfVersion); err != nil {
				return nil, s.shareFail(err)
			}
			_ = audit.RecordWith(ctx, s.cfg, s.st, audit.Entry{Action: "share.revoke", TargetKind: "service", TargetID: l.ResourceID, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID,
				Before: map[string]any{"link": l.ID, "host": l.Host, "uses": l.Uses}})
			s.shareChanged(ctx, e.ID, l.ID)
			return nil, nil
		})
}

// servedHosts are the names that lead to something on this server now, and those
// of TCP addresses, which no router may have a route for just now.
func (s *Server) servedHosts(ctx context.Context) (map[string]bool, error) {
	out := map[string]bool{}
	tcp, err := tcphttp.HostOwners(ctx, s.st)
	if err != nil {
		return nil, fmt.Errorf("check which names TCP addresses have: %w", err)
	}
	for h := range tcp {
		out[hostKey(h)] = true
	}
	tables, err := s.deploy.RouteTables(ctx)
	if err != nil {
		return nil, fmt.Errorf("check which names lead somewhere: %w", err)
	}
	for _, t := range tables {
		for _, r := range t.HttpRoutes {
			for _, h := range r.Hosts {
				out[hostKey(h)] = true
			}
		}
	}
	return out, nil
}

// hostTaken reports whether a host serves something already (D153), or is the
// dashboard's or a server's own (see otherHosts).
func (s *Server) hostTaken(ctx context.Context, host string) (bool, error) {
	key := hostKey(host)
	if key == s.dashboardHost() {
		return true, nil
	}
	names, err := s.routers.names(ctx)
	if err != nil || names[key] != "" {
		return true, err
	}
	served, err := s.servedHosts(ctx)
	return served[key], err
}
