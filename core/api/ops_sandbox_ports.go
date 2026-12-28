package api

// Sandbox exposed ports (D119, core/sandbox/ports.go): a sandbox port on
// https://<port>-<sandbox>.<ui.forms.domains.base> (and optionally a custom
// domain) in real time, like E2B's getHost(port). Exposing syncs the routers
// before it answers; pause, resume and delete move the routes by themselves.
// Live: sandbox.updated on env.<id> carries the ports and their states.

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/coding"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/sandbox"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// SandboxPortExposed is an exposed port with what reaching it takes.
type SandboxPortExposed struct {
	sandbox.SandboxPort
	AccessToken string `json:"accessToken,omitempty" doc:"Private ports: send it in the X-Kild-Access-Token header."`
	OpenURL     string `json:"openUrl" doc:"The URL to open in a browser: for a private port it carries ?kild_token=, which sets a cookie and lets that browser in."`
}

// SandboxListening is what listens inside a sandbox.
type SandboxListening struct {
	Items []sandbox.ListeningPort `json:"items"`
}

func (s *Server) registerSandboxPorts(m *sandbox.Manager) {
	m.UseRouting(sandbox.Routing{
		Router: func(ctx context.Context, env sandbox.Env) (string, error) {
			var doc *domain.Document // the environment's own router binding, if it has one
			if rev, err := s.st.GetRevision(ctx, env.ID, 0); err == nil {
				doc = rev.Document
			}
			return s.deploy.RouterFor(ctx, env.ProjectID, env.ID, doc, nil)
		},
		Sync: func(ctx context.Context, id string) (map[int]string, error) {
			err := s.deploy.SyncRoutes(ctx)
			out := map[int]string{}
			for _, e := range s.deploy.RouteErrors(id) {
				if e.Kind == "http" {
					out[e.Port] = e.Message
				}
			}
			return out, err
		},
		Resync: s.deploy.ResyncRoutes,
		Taken: func(ctx context.Context, host string) (bool, error) {
			tables, err := s.deploy.RouteTables(ctx)
			if err != nil {
				return false, err
			}
			for _, t := range tables {
				for _, r := range t.HttpRoutes {
					for _, h := range r.Hosts {
						if h == host {
							return true, nil
						}
					}
				}
			}
			return false, nil
		},
		Publish: func(ctx context.Context, env sandbox.Env, via string) (string, string, error) {
			chain := s.edge.Chain(ctx, env.ProjectID, env.ID)
			if via == "" {
				via = deploy.DefaultVia(s.cfg, chain, "sandbox_ports")
			}
			p, err := s.deploy.PublishTarget(ctx, chain, via)
			var pe *deploy.PublishError
			if errors.As(err, &pe) {
				return "", "", &sandbox.Problem{Status: http.StatusConflict, Code: pe.Code, Title: "Can't publish the port there", Detail: pe.Msg}
			}
			return p.Via, p.Base, err
		},
		Offline: func(ctx context.Context, env sandbox.Env, name string, cut bool) *ingressv1.RoutePages {
			return s.edge.OfflinePages(ctx, env.ProjectID, env.ID, name, cut)
		},
	})
	deploy.SandboxRoutes = m.AddRoutes
	tags := []string{"Sandboxes"}

	huma.Register(s.api, huma.Operation{OperationID: "list-sandbox-ports", Method: http.MethodGet, Path: "/v1/sandboxes/{id}/ports", Tags: tags,
		Summary:     "List a sandbox's exposed ports",
		Description: "Each with its URL and state, and the sandbox's access token for private ones. Live: sandbox.updated on env.<id> carries the ports (not the token)."},
		func(ctx context.Context, in *idPath) (*struct{ Body *sandbox.SandboxPortList }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			sb, _, _, err := s.sandboxAccess(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			l, err := m.Ports(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, dev := sb.Metadata[coding.MetaDevbox]; dev {
				if _, _, err := s.Authz.Env(ctx, p, authz.Edit, sb.EnvironmentID); err != nil || s.Auth.Lasting(p) != nil {
					l.AccessToken = "" // the token opens the editor, and this caller may only look
				}
			}
			return &struct{ Body *sandbox.SandboxPortList }{l}, nil
		})

	type exposeIn struct {
		ID   string `path:"id"`
		Body sandbox.PortExpose
	}
	huma.Register(s.api, huma.Operation{OperationID: "expose-sandbox-port", Method: http.MethodPost, Path: "/v1/sandboxes/{id}/ports", Tags: tags,
		Summary: "Expose a sandbox port",
		Description: "Puts the port on https://<sandbox.ports.host_pattern>.<ui.forms.domains.base> (E2B's getHost) and answers once the router serves it: no deploy. " +
			"Exposing an exposed port again changes its domain and access. Private (the default, sandbox.ports.visibility) needs the access token: header X-Kild-Access-Token, " +
			"or open openUrl in a browser once. The route goes while the sandbox is paused and comes back on resume. At most sandbox.ports.max_per_sandbox. Needs the editor role."},
		func(ctx context.Context, in *exposeIn) (*struct{ Body SandboxPortExposed }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			sb, _, pr, err := s.sandboxAccess(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			port, l, err := m.Expose(ctx, in.ID, p.UserID(), in.Body)
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditAccess(ctx, "sandbox.port.expose", sb.ID, sb.Name, pr.ID, map[string]any{"environmentId": sb.EnvironmentID, "port": port.Port, "host": port.Host,
				"domain": port.Domain, "public": port.Public, "kind": "sandbox"})
			out := SandboxPortExposed{SandboxPort: *port, OpenURL: port.URL}
			if !port.Public {
				out.AccessToken, out.OpenURL = l.AccessToken, port.URL+"/?"+sandbox.TokenQuery+"="+l.AccessToken
			}
			return &struct{ Body SandboxPortExposed }{out}, nil
		})

	type portIn struct {
		ID   string `path:"id"`
		Port int    `path:"port" minimum:"1" maximum:"65535"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "unexpose-sandbox-port", Method: http.MethodDelete, Path: "/v1/sandboxes/{id}/ports/{port}", Tags: tags, DefaultStatus: http.StatusNoContent,
		Summary: "Stop exposing a sandbox port", Description: "Takes it off its host (and custom domain) now. The app inside keeps running. Needs the editor role."},
		func(ctx context.Context, in *portIn) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			sb, _, pr, err := s.sandboxAccess(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := m.Unexpose(ctx, in.ID, in.Port); err != nil {
				return nil, s.fail(err)
			}
			s.auditAccess(ctx, "sandbox.port.unexpose", sb.ID, sb.Name, pr.ID, map[string]any{"environmentId": sb.EnvironmentID, "port": strconv.Itoa(in.Port), "kind": "sandbox"})
			return nil, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "list-sandbox-listening-ports", Method: http.MethodGet, Path: "/v1/sandboxes/{id}/ports/listening", Tags: tags,
		Summary: "List the ports listening inside a sandbox",
		Description: "TCP ports something listens on (read from /proc/net/tcp and tcp6 with a command), whether only on loopback (the router cannot reach those) " +
			"and whether they are exposed. The Ports tab suggests exposing them. Needs the editor role (it runs a command)."},
		func(ctx context.Context, in *idPath) (*struct{ Body SandboxListening }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, _, err := s.sandboxAccess(ctx, p, authz.Edit, in.ID); err != nil {
				return nil, s.fail(err)
			}
			items, err := m.Listening(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body SandboxListening }{SandboxListening{Items: items}}, nil
		})
}
