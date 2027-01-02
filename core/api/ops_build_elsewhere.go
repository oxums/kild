package api

// Build elsewhere (D495): one build of a service on a machine that somebody
// picked, whatever its build list says. redeploy-resource does it. This file
// lists the machines, and says who may pick which.

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/placement"
)

// BuildElsewhereMachine is a machine that one build of a service could be sent to.
type BuildElsewhereMachine struct {
	BuildMachineOption
	Emulated    bool    `json:"emulated" doc:"It has another processor than the image is for, so it builds several times slower."`
	Waits       bool    `json:"waits" doc:"The build would wait there first: reason says for what."`
	Asks        bool    `json:"asks" doc:"It is for services only. An admin can have it build this once, with confirm=true."`
	MemoryFree  int64   `json:"memoryFree" doc:"Bytes. Negative: not known."`
	MemoryTotal int64   `json:"memoryTotal"`
	CPUFree     float64 `json:"cpuFree" doc:"Processors that are idle."`
	CPUCores    float64 `json:"cpuCores"`
	LastMs      int64   `json:"lastMs,omitempty" doc:"How long the last build of this service took there, without its waits."`
}

// BuildElsewhere is where the next build of a service could be sent.
type BuildElsewhere struct {
	Offered      bool                    `json:"offered" doc:"False: there is one machine, and nothing to choose."`
	NoBuild      string                  `json:"noBuild,omitempty" doc:"Why Kild builds nothing here. The rest is then empty."`
	Architecture string                  `json:"architecture" doc:"The processor the image is for."`
	ListName     string                  `json:"listName" doc:"The build list that picks the machine otherwise."`
	Node         string                  `json:"node,omitempty" doc:"The machine it would pick now."`
	Machines     []BuildElsewhereMachine `json:"machines" nullable:"false" doc:"Every machine, the server's own first. usable: this build can go there. reason: why not, or what it waits for."`
}

const onlyServices = "It is for services only"

func (s *Server) buildElsewhere(ctx context.Context, p *auth.Principal, id string) (*BuildElsewhere, error) {
	e, pr, rev, _, err := s.resource(ctx, p, authz.Deploy, id)
	if err != nil {
		return nil, err
	}
	n, err := s.deploy.Next(ctx, deploy.BuildFor{Workspace: pr.WorkspaceID, Env: e, Doc: rev.Document, Service: id, Each: true})
	if err != nil {
		return nil, err
	}
	admin, err := s.Authz.Can(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindInstance})
	if err != nil {
		return nil, err
	}
	out := &BuildElsewhere{Offered: s.builders.Offers(), NoBuild: n.NoBuild, Architecture: n.Architecture, ListName: n.List.Name, Machines: []BuildElsewhereMachine{}}
	if n.NoBuild != "" {
		return out, nil
	}
	if out.Node = n.Node; n.Busy {
		out.Node = n.Next
	}
	places, _ := s.nodes.BuildPlaces()
	times := deploy.BuildTimes(pr.ID, id, n.Architecture)
	for _, o := range s.buildMachines() {
		m := BuildElsewhereMachine{BuildMachineOption: o, Emulated: o.Architecture != n.Architecture, MemoryFree: -1, MemoryTotal: -1}
		if o.ID == placement.Server {
			if u := s.serverNode().Usage; u != nil {
				m.MemoryFree, m.MemoryTotal = int64(u.MemoryAvailable), int64(u.MemoryTotal) //nolint:gosec // UsageOf keeps them below
				m.CPUFree, m.CPUCores = max(0, u.CPUCores-u.Load), u.CPUCores
			}
		} else if i := slices.IndexFunc(places, func(x nodes.BuildPlace) bool { return x.ID == o.ID }); i >= 0 {
			x := places[i]
			m.MemoryFree, m.MemoryTotal, m.CPUFree, m.CPUCores = x.MemoryFree, x.MemoryTotal, x.CPUFree, x.CPUCores
		}
		for _, t := range times {
			if t.Node == o.ID {
				m.LastMs = t.Took.Milliseconds()
			}
		}
		c := n.On[o.ID]
		m.Usable, m.Waits, m.Reason = c.Node != "" || c.Busy || c.Soon, c.Node == "" && (c.Busy || c.Soon), ""
		if c.Node == "" {
			for _, l := range c.Why.Looked {
				if l.Node == o.ID {
					m.Reason = l.Reason
				}
			}
		}
		if !o.Builds && m.Usable {
			if m.Asks = admin; !admin {
				m.Usable, m.Waits, m.Reason = false, false, onlyServices+". An admin can have it build this once"
			}
		}
		out.Machines = append(out.Machines, m)
	}
	return out, nil
}

// buildOn is the machine ref for one build of a service, once it is clear that the
// caller may send it there and that it could build it. nil without a ref.
func (s *Server) buildOn(ctx context.Context, p *auth.Principal, pr *domain.Project, id, ref string, confirmed bool) (*deploy.BuildOn, error) {
	if ref == "" {
		return nil, nil
	}
	all, err := s.buildElsewhere(ctx, p, id)
	if err != nil {
		return nil, err
	}
	if all.NoBuild != "" {
		return nil, problem(http.StatusUnprocessableEntity, "no_build", all.NoBuild, "Deploy it again without buildOn.")
	}
	i := slices.IndexFunc(all.Machines, func(m BuildElsewhereMachine) bool { return m.ID == ref })
	if i < 0 {
		i = slices.IndexFunc(all.Machines, func(m BuildElsewhereMachine) bool { return strings.EqualFold(m.Name, ref) })
	}
	if i < 0 {
		names := make([]string, len(all.Machines))
		for i, m := range all.Machines {
			names[i] = m.Name
		}
		return nil, problem(http.StatusUnprocessableEntity, "unknown_machine", "There is no such machine", fmt.Sprintf("%q is no machine of this Kild. There are: %s.", nodes.Clean(ref, 64), strings.Join(names, ", ")))
	}
	m := all.Machines[i]
	if !m.Usable {
		if !m.Builds && strings.HasPrefix(m.Reason, onlyServices) {
			return nil, problem(http.StatusForbidden, "services_only", m.Name+" is for services only", "An admin can have it build this once, or let it build from now on: kild nodes role "+m.Name+" both.")
		}
		return nil, problem(http.StatusConflict, "cannot_build", m.Name+" cannot build this", strings.TrimRight(m.Reason, ". ")+". Pick another machine.")
	}
	on := &deploy.BuildOn{Node: m.ID, Anyway: m.Asks}
	if !m.Asks {
		return on, nil
	}
	if !confirmed {
		runs, name := "", "The server"
		if m.ID != placement.Server { // what the server runs is most of Kild, and who asks knows that
			name = m.Name
			n, err := s.nodes.Get(ctx, m.ID)
			if err != nil {
				return nil, err
			}
			runs = workNames(n.Work, func(w nodes.Work) bool { return w.Running })
		}
		say := name + " is for services only. This build takes processor and memory from what runs there"
		if runs != "" {
			say += ": " + runs
		}
		return nil, problem(http.StatusPreconditionRequired, "confirmation_required", "Confirmation required",
			say+". It also sees the source code and the build secrets of this service. It builds this once, and its build cache is deleted afterwards. Repeat the request with ?confirm=true.")
	}
	s.auditQuiet(ctx, audit.Entry{Action: "build.services_machine", TargetKind: "node", TargetID: m.ID, TargetName: m.Name, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, Meta: map[string]any{"serviceId": id}})
	return on, nil
}

func (s *Server) registerBuildElsewhere() {
	type elsewhereOut struct{ Body BuildElsewhere }
	huma.Register(s.api, huma.Operation{OperationID: "list-service-build-machines", Method: http.MethodGet, Path: "/v1/services/{id}/build-machines", Tags: []string{"Builds"},
		Summary: "Machines that could build a service", Description: "Every machine with what it has free now, and whether the next build of this service could be sent there, whatever its build list says: redeploy-resource with buildOn does that. Needs deploy rights."},
		func(ctx context.Context, in *idPath) (*elsewhereOut, error) {
			p, err := me(ctx)
			if err == nil && s.builders.Lists() == nil {
				err = problem(http.StatusConflict, "no_data_dir", "This Kild has no data directory", "Without one every build runs on the server.")
			}
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.buildElsewhere(ctx, p, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &elsewhereOut{*v}, nil
		})
}
