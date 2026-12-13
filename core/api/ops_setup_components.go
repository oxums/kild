package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/doctor"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// The setup wizard proposes one component per kind for this host (docs/12
// "First run": "Setup wizard that inspects the host and proposes components",
// step 6 "the chosen components as cards").

// ComponentProposal is the recommended component for one kind.
type ComponentProposal struct {
	Kind      string `json:"kind" doc:"Contract kind: c, b, bc, net, n, o, g, v."`
	KindTitle string `json:"kindTitle" doc:"What the kind does, e.g. Containers."`
	Component string `json:"component" doc:"The recommended component, e.g. c/container."`
	Name      string `json:"name" doc:"Name the instance gets when created."`
	Why       string `json:"why" doc:"One line: why this one."`
	Available bool   `json:"available" doc:"False when this host can't run it; reason says why and what to do instead."`
	Reason    string `json:"reason,omitempty"`
	Existing  string `json:"existing,omitempty" doc:"The id of the kind's current default instance; creating is skipped when set."`
}

type proposalSpec struct {
	kind, title, component, name, why string
	linux                             bool // needs Linux with cgroup v2
}

// proposals, in the order a deployment needs them.
var proposals = []proposalSpec{
	{"g", "Source", "g/github", "GitHub", "Clones public repositories, and private ones once a GitHub App is connected.", false},
	{"b", "Builder", "b/railpack", "Railpack", "Detects how to build most apps without a Dockerfile; Dockerfiles work too.", true},
	{"bc", "Build cache", "bc/local", "Local build cache", "Keeps build layers on this disk, so rebuilds take seconds.", false},
	{"c", "Containers", "c/container", "Containers", "Runs your services as containers on this host (crun or runc), no Docker needed.", true},
	{"net", "Network", "net/bridge", "Bridge network", "Private network between services, with outbound internet.", true},
	{"n", "Ingress", "n/caddy", "Caddy", "Public URLs with automatic HTTPS (Let's Encrypt, or a local CA for *.localhost).", true},
	{"o", "Telemetry", "o/victoria", "Logs and metrics", "Stores logs and metrics on this host (VictoriaLogs, VictoriaMetrics).", false},
	{"v", "Volumes", "v/dir", "Local volumes", "Persistent storage as directories on this disk.", false},
}

func (s *Server) componentProposals(ctx context.Context) ([]ComponentProposal, error) {
	h := doctorProbe().Host(s.dataDir)
	insts, err := s.st.ListComponentInstances(ctx, "")
	if err != nil {
		return nil, err
	}
	var defs []string
	if s.host != nil {
		for _, d := range s.host.Definitions() {
			defs = append(defs, d.ID)
		}
	}
	out := make([]ComponentProposal, 0, len(proposals))
	for _, p := range proposals {
		cp := ComponentProposal{Kind: p.kind, KindTitle: p.title, Component: p.component, Name: p.name, Why: p.why, Available: true}
		for _, in := range insts {
			if in.Kind == p.kind && in.IsDefault {
				cp.Existing = in.ID
			}
		}
		// The root agent runs this kind (containers, volumes, network): a copy in the server could not.
		if id, ok := deploy.AgentInstance(p.kind); ok && s.agent != nil && cp.Existing == "" {
			cp.Existing, cp.Why = id, "Run by the kild agent (root) on this host. "+p.why
		}
		switch {
		case !slices.Contains(defs, p.component):
			cp.Available, cp.Reason = false, "This build of Kild doesn't include "+p.component+"."
		case p.linux && h.OS != "linux":
			cp.Available, cp.Reason = false, "Needs Linux (this host runs "+h.OS+"). For development, kild dev starts fake components instead."
		case p.linux && !h.CgroupV2:
			cp.Available, cp.Reason = false, "Needs cgroup v2, which this host lacks. The doctor page shows how to enable it."
		}
		out = append(out, cp)
	}
	return out, nil
}

// ComponentApplyResult is what happened to one requested component.
type ComponentApplyResult struct {
	Component string `json:"component"`
	ID        string `json:"id,omitempty" doc:"The instance, created or existing."`
	Status    string `json:"status" enum:"created,existing,failed"`
	Error     string `json:"error,omitempty" doc:"What went wrong, with the fix."`
}

func (s *Server) registerSetupComponents() {
	tags := []string{"Setup"}
	huma.Register(s.api, huma.Operation{OperationID: "setup-component-proposals", Method: http.MethodGet, Path: "/v1/setup/components", Tags: tags,
		Summary: "Recommended components for this host (admins)",
		Description: "One proposal per kind, checked against this host (Linux, cgroup v2) and the components this build includes. " +
			"`existing` names the kind's current default instance."},
		func(ctx context.Context, _ *empty) (*struct{ Body []ComponentProposal }, error) {
			if _, err := s.instanceAdmin(ctx); err != nil {
				return nil, s.fail(err)
			}
			out, err := s.componentProposals(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body []ComponentProposal }{out}, nil
		})

	type applyIn struct {
		Body struct {
			Components []string `json:"components" doc:"Components to create with their default configuration, e.g. [\"c/container\", \"n/caddy\"]. Each becomes the default of its kind unless the kind already has a default." minItems:"1" maxItems:"32"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "setup-apply-components", Method: http.MethodPost, Path: "/v1/setup/components", Tags: tags,
		Summary: "Create the chosen components (admins)",
		Description: "Creates one instance per component with its default configuration and makes it the default of its kind. " +
			"Kinds that already have a default are left alone (status existing). One failure doesn't stop the others; each failed item says why and how to fix it."},
		func(ctx context.Context, in *applyIn) (*struct{ Body []ComponentApplyResult }, error) {
			p, err := s.instanceAdmin(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if s.host == nil {
				return nil, problem(http.StatusServiceUnavailable, "unavailable", "Components not running", "This server runs without a component host.")
			}
			props, err := s.componentProposals(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			ctx = store.WithActor(ctx, p.User.ID)
			out := make([]ComponentApplyResult, 0, len(in.Body.Components))
			for _, c := range in.Body.Components {
				out = append(out, s.applyComponent(ctx, props, c))
			}
			return &struct{ Body []ComponentApplyResult }{out}, nil
		})
}

// applyComponent creates c unless its kind has a default; it records a new default in props so later items see it.
func (s *Server) applyComponent(ctx context.Context, props []ComponentProposal, c string) ComponentApplyResult {
	r := ComponentApplyResult{Component: c, Status: "failed"}
	kind, _, _ := strings.Cut(c, "/")
	name := c
	for _, p := range props {
		if p.Component == c {
			name = p.Name
			if !p.Available {
				r.Error = p.Reason
				return r
			}
		}
		if p.Kind == kind && p.Existing != "" {
			r.ID, r.Status = p.Existing, "existing"
			return r
		}
	}
	snap, err := s.host.Create(ctx, component.CreateRequest{ID: domain.NewID(domain.PrefixComponent), Component: c, Name: name, Config: json.RawMessage(`{}`)})
	if err != nil {
		r.Error = err.Error() + ". Create it by hand in Components › Add, where its settings form shows what it needs."
		return r
	}
	r.ID = snap.ID
	if err := s.st.SetDefaultComponentInstance(ctx, kind, snap.ID); err != nil {
		r.Error = "created, but couldn't make it the default: " + err.Error() + ". Use Components › " + name + " › Make default."
		return r
	}
	r.Status = "created"
	for i := range props {
		if props[i].Kind == kind {
			props[i].Existing = snap.ID
		}
	}
	if snap.State == component.StateDegraded {
		r.Error = "created, but it isn't healthy yet: " + doctor.Redact(snap.Reason) + ". The doctor page and its logs say why."
	}
	return r
}
