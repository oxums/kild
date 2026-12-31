package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/egress"
	"github.com/lu2000luk/kild/core/egress/allow"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/store"
	egressv1 "github.com/lu2000luk/kild/gen/kild/egress/v1"
)

// Egress (D89, core/egress): a project's outbound policy (open or an
// allow-list), the path its traffic takes (e/direct, e/gateway, e/ts), an
// address check run from inside its network, and the bytes each service
// sent out. Policy is ordinary settings (egress.mode, egress.allow,
// egress.instance) written here at project scope, audited; services add
// their own in Settings → Egress (egressMode, egressAllow).

func (s *Server) initEgress() {
	s.egress = egress.New(s.cfg, s.st, s.deploy.Components(), s.log.With("area", "egress"))
	egress.SetDefault(s.egress)
	deploy.EgressPolicy = s.egress.Policy
	s.deploy.SetNodeRules(s.nodeRules)
	s.cfg.OnChange(func(_ config.Ref, key string) { // from the project's page, the settings, the CLI or the API alike
		if key == egress.SetMode.Key || key == egress.SetAllow.Key || key == egress.SetInstance.Key {
			s.egress.Forget()
			s.deploy.EgressChanged()
			if s.sandboxes != nil {
				s.sandboxes.EgressChanged()
			}
		}
	})
}

func (s *Server) startEgress(ctx context.Context) {
	if s.egress == nil {
		return
	}
	s.wg.Add(1)
	go func() { defer s.wg.Done(); s.egress.Run(ctx) }()
}

// checkEgressConfig validates a staged service's egressAllow (checkConfig, schemas.go).
func checkEgressConfig(set map[string]any) error {
	raw, ok := set["egressAllow"].([]any)
	if !ok {
		return nil
	}
	list := make([]string, 0, len(raw))
	for _, v := range raw {
		str, _ := v.(string)
		list = append(list, str)
	}
	if _, _, err := allow.Split(list); err != nil {
		return fmt.Errorf("%w: config.egressAllow: %v. Fix it in the service's Settings → Egress and stage again", store.ErrInvalid, err)
	}
	return nil
}

// EgressInstanceView is one egress component instance a project may use.
type EgressInstanceView struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Component string `json:"component" doc:"e/gateway, e/ts, …"`
	Enabled   bool   `json:"enabled"`
	// From the component, when it runs.
	Kinds       []string `json:"kinds,omitempty" doc:"l3 (a next hop) and/or l7 (a proxy)."`
	StableIP    bool     `json:"stableIp"`
	ExitNode    bool     `json:"exitNode"`
	PrivateDest bool     `json:"privateDest"`
	Ready       *bool    `json:"ready,omitempty" doc:"This project's path is up; absent when the project does not use it or it cannot say."`
	PublicAddr  string   `json:"publicAddress,omitempty"`
	Message     string   `json:"message,omitempty" doc:"What is wrong with this project's path and how to fix it."`
	Unreachable string   `json:"unreachable,omitempty" doc:"Why the instance could not be asked (it is stopped or crashed)."`
}

// EgressView is a project's egress settings.
type EgressView struct {
	ProjectID string               `json:"projectId"`
	Mode      string               `json:"mode" enum:"open,allowlist"`
	Allow     []string             `json:"allow"`
	Instance  string               `json:"instance" doc:"Egress component instance; empty: straight out through this host (e/direct)."`
	Sources   map[string]string    `json:"sources" doc:"Per setting key: default, file, env or override, and the scope it came from."`
	Instances []EgressInstanceView `json:"instances"`
	CheckURL  string               `json:"checkUrl"`
	// Running services get a change by themselves (core/deploy/egress_apply.go).
	Applying bool                   `json:"applying" doc:"A change is on its way to the running services: seconds."`
	Pending  []deploy.EgressPending `json:"pending" nullable:"false" doc:"Nodes with services of this project that still run under an older policy, and why."`
}

func (s *Server) egressView(ctx context.Context, projectID string) (*EgressView, error) {
	chain := s.egressChain(ctx, projectID)
	v := &EgressView{ProjectID: projectID, Mode: egress.SetMode.Get(s.cfg, chain), Instance: egress.SetInstance.Get(s.cfg, chain),
		CheckURL: egress.SetCheckURL.Get(s.cfg, chain), Sources: map[string]string{}, Instances: []EgressInstanceView{}}
	list, err := egress.ProjectAllow(s.cfg, chain)
	if err != nil {
		return nil, err
	}
	v.Allow = list
	if v.Pending, v.Applying = s.deploy.EgressPending(projectID); v.Pending == nil {
		v.Pending = []deploy.EgressPending{}
	}
	for i, p := range v.Pending {
		v.Pending[i].Name = "This server"
		if p.Node != placement.Server {
			v.Pending[i].Name = s.nodes.Name(p.Node)
		}
	}
	for _, k := range []string{egress.SetMode.Key, egress.SetAllow.Key, egress.SetInstance.Key} {
		r := s.cfg.Resolve(k, chain)
		src := string(r.Source)
		if r.Ref != nil {
			src += ":" + string(r.Ref.Scope)
		}
		v.Sources[k] = src
	}
	insts, err := s.egress.Instances(ctx)
	if err != nil {
		return nil, err
	}
	for _, ci := range insts {
		iv := EgressInstanceView{ID: ci.ID, Name: ci.Name, Component: ci.Component, Enabled: ci.Enabled}
		if ci.Enabled {
			s.fillEgressInstance(ctx, &iv, projectID)
		}
		v.Instances = append(v.Instances, iv)
	}
	return v, nil
}

func (s *Server) fillEgressInstance(ctx context.Context, iv *EgressInstanceView, projectID string) {
	c, err := s.egress.Client(iv.ID)
	if err != nil {
		iv.Unreachable = err.Error()
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	caps, err := c.GetCapabilities(cctx, connect.NewRequest(&egressv1.GetCapabilitiesRequest{}))
	if err != nil {
		iv.Unreachable = "the instance did not answer (" + err.Error() + "); open it in Settings → Components for its state and logs"
		return
	}
	cp := caps.Msg.GetCapabilities()
	for _, k := range cp.GetKinds() {
		iv.Kinds = append(iv.Kinds, map[egressv1.PathKind]string{egressv1.PathKind_PATH_KIND_L3: "l3", egressv1.PathKind_PATH_KIND_L7: "l7"}[k])
	}
	iv.StableIP, iv.ExitNode, iv.PrivateDest = cp.GetStableIp(), cp.GetExitNode(), cp.GetPrivateDest()
	st, err := c.GetStatus(cctx, connect.NewRequest(&egressv1.GetStatusRequest{}))
	if err != nil {
		return
	}
	for _, p := range st.Msg.Paths {
		if p.ProjectId == projectID && (iv.Ready == nil || *iv.Ready) { // one per node it runs on: what is wrong with one of them shows
			ready := p.Ready
			iv.Ready, iv.PublicAddr, iv.Message = &ready, p.PublicAddress, p.Message
		}
	}
}

func (s *Server) egressChain(ctx context.Context, projectID string) config.Chain {
	c := config.Chain{{Scope: config.ScopeInstance}}
	if p, err := s.st.GetProject(ctx, projectID); err == nil && p.WorkspaceID != "" {
		c = append(c, config.Ref{Scope: config.ScopeWorkspace, ID: p.WorkspaceID})
	}
	return append(c, config.Ref{Scope: config.ScopeProject, ID: projectID})
}

// EgressUpdate changes a project's egress settings; absent fields stay.
// EgressSetupView is what an egress instance needs set up, and its paths.
type EgressSetupView struct {
	Script string           `json:"script" doc:"Run once at the far end (e/gateway: as root on the VPS). Empty: nothing to set up."`
	Help   string           `json:"help" doc:"What to do with the script and its output."`
	Paths  []EgressPathView `json:"paths"`
}

// EgressPathView is one project's path on an egress instance.
type EgressPathView struct {
	ProjectID     string `json:"projectId"`
	PathID        string `json:"pathId"`
	Ready         bool   `json:"ready"`
	PublicAddress string `json:"publicAddress,omitempty"`
	Message       string `json:"message,omitempty" doc:"What is wrong and how to fix it."`
}

type EgressUpdate struct {
	Mode     *string   `json:"mode,omitempty" enum:"open,allowlist"`
	Allow    *[]string `json:"allow,omitempty" maxItems:"512" doc:"Names and address ranges; replaces the project's list."`
	Instance *string   `json:"instance,omitempty" doc:"Egress component instance id; empty string: straight out through this host."`
	Reset    []string  `json:"reset,omitempty" doc:"Setting keys to clear at project scope (inherit again): mode, allow, instance."`
}

func (s *Server) registerEgress() {
	s.initEgress()
	tags := []string{"Egress"}
	type projIn struct {
		ID string `path:"id" doc:"Project id."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-project-egress", Method: http.MethodGet, Path: "/v1/projects/{id}/egress", Tags: tags,
		Summary:     "A project's egress policy and paths",
		Description: "Its outbound mode (open or allow-list), allow-list, the egress component its traffic leaves through, where each value comes from, and every egress instance it could use with its state for this project."},
		func(ctx context.Context, in *projIn) (*struct{ Body *EgressView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := s.Authz.Project(ctx, p, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			v, err := s.egressView(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *EgressView }{v}, nil
		})

	type putIn struct {
		ID   string `path:"id" doc:"Project id."`
		Body EgressUpdate
	}
	huma.Register(s.api, huma.Operation{OperationID: "update-project-egress", Method: http.MethodPut, Path: "/v1/projects/{id}/egress", Tags: tags,
		Summary: "Change a project's egress policy",
		Description: "Sets egress.mode, egress.allow and egress.instance at project scope (audited). Running services get the change within seconds, without a restart: connections that an allow-list does not cover are closed. A node that is not connected gets it as soon as it is back; `pending` names those. Open connections to a listed name break once at the switch, and work again when the program looks the name up; one that keeps an address needs a restart. " +
			"Sandboxes and dev boxes get the change with their next start; a coding sandbox for which a person allowed another host gets it at once. A node whose agent is older than this release does not close open connections until it is updated. " +
			"Switching to an allow-list cuts every destination not listed: list what the services need first."},
		func(ctx context.Context, in *putIn) (*struct{ Body *EgressView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := s.Authz.Project(ctx, p, authz.Manage, in.ID); err != nil {
				return nil, s.fail(err)
			}
			b := in.Body
			if b.Allow != nil {
				if _, _, err := allow.Split(*b.Allow); err != nil {
					return nil, problem(http.StatusUnprocessableEntity, "invalid_allow", "Invalid allow-list entry", err.Error()+". Fix the entry and save again.")
				}
			}
			if b.Instance != nil && *b.Instance != "" {
				insts, err := s.egress.Instances(ctx)
				if err != nil {
					return nil, s.fail(err)
				}
				if !slices.ContainsFunc(insts, func(ci *domain.ComponentInstance) bool { return ci.ID == *b.Instance }) {
					return nil, problem(http.StatusUnprocessableEntity, "unknown_instance", "Unknown egress instance",
						"No egress component instance has id "+*b.Instance+". Create one (e/gateway or e/ts) in Settings → Components, then pick it here.")
				}
			}
			ref := config.Ref{Scope: config.ScopeProject, ID: in.ID}
			set := func(key string, v any) error { return s.cfg.Set(ref, key, v, p.User.ID) }
			changed := map[string]any{}
			if b.Mode != nil {
				if err := set(egress.SetMode.Key, *b.Mode); err != nil {
					return nil, s.fail(err)
				}
				changed["mode"] = *b.Mode
			}
			if b.Allow != nil {
				list := make([]any, 0, len(*b.Allow))
				for _, e := range *b.Allow {
					if e = strings.TrimSpace(e); e != "" {
						list = append(list, e)
					}
				}
				if err := set(egress.SetAllow.Key, list); err != nil {
					return nil, s.fail(err)
				}
				changed["allow"] = len(list)
			}
			if b.Instance != nil {
				if err := set(egress.SetInstance.Key, *b.Instance); err != nil {
					return nil, s.fail(err)
				}
				changed["instance"] = *b.Instance
			}
			keys := map[string]string{"mode": egress.SetMode.Key, "allow": egress.SetAllow.Key, "instance": egress.SetInstance.Key}
			for _, r := range b.Reset {
				k, ok := keys[r]
				if !ok {
					return nil, problem(http.StatusUnprocessableEntity, "unknown_key", "Unknown setting", r+" is not an egress setting; reset takes mode, allow or instance")
				}
				if err := s.cfg.Reset(ref, k); err != nil && !errors.Is(err, store.ErrNotFound) {
					return nil, s.fail(err)
				}
				changed["reset."+r] = true
			}
			s.egress.Forget()
			if s.fn != nil {
				s.fn.Kick() // runners on this host apply it to what they serve
			}
			s.auditObs(ctx, "egress.updated", "project", in.ID, "", in.ID, changed)
			v, err := s.egressView(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *EgressView }{v}, nil
		})

	type checkIn struct {
		ID   string `path:"id" doc:"Project id."`
		Body struct {
			EnvironmentID string `json:"environmentId" doc:"The environment whose network the check runs in."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "check-project-egress", Method: http.MethodPost, Path: "/v1/projects/{id}/egress/check", Tags: tags,
		Summary: "Check which address the outside sees",
		Description: "Fetches egress.check.url from inside the environment's network with the project's egress policy, and compares the address it answers with the one the egress path should leave from. " +
			"Use it after setting up e/gateway to verify, from outside, that traffic leaves from the gateway."},
		func(ctx context.Context, in *checkIn) (*struct{ Body egress.CheckResult }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := s.Authz.Project(ctx, p, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			env, err := s.st.GetEnvironment(ctx, in.Body.EnvironmentID)
			if err != nil || env.ProjectID != in.ID {
				return nil, problem(http.StatusNotFound, "not_found", "Unknown environment", "environment "+in.Body.EnvironmentID+" is not in this project")
			}
			res, err := s.egress.Check(ctx, in.ID, env.ID)
			if err != nil {
				return nil, problem(http.StatusUnprocessableEntity, "check_failed", "The address check could not run", err.Error())
			}
			return &struct{ Body egress.CheckResult }{res}, nil
		})

	type usageIn struct {
		ID            string `path:"id" doc:"Project id."`
		Window        string `query:"window" default:"24h" enum:"1h,24h,7d,30d,90d" doc:"How far back."`
		EnvironmentID string `query:"environmentId" doc:"Only this environment."`
		Raw           bool   `query:"raw" doc:"Include the hourly rows per service."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-project-egress-usage", Method: http.MethodGet, Path: "/v1/projects/{id}/egress/usage", Tags: tags,
		Summary:     "Bytes the project's services sent out",
		Description: "Egress accounting: traffic that left each service's environment network (to the internet or a tailnet), per service and per hour, read every egress.accounting.interval."},
		func(ctx context.Context, in *usageIn) (*struct{ Body egress.Usage }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := s.Authz.Project(ctx, p, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			win := map[string]time.Duration{"1h": time.Hour, "24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "30d": 30 * 24 * time.Hour, "90d": 90 * 24 * time.Hour}[in.Window]
			since := time.Now().UTC().Add(-win).Truncate(time.Hour)
			rows, err := s.st.EgressUsage(ctx, in.ID, since)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body egress.Usage }{egress.Summarise(rows, since, in.EnvironmentID, in.Raw)}, nil
		})

	type instIn struct {
		ID string `path:"id" doc:"Egress component instance id."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-egress-instance-setup", Method: http.MethodGet, Path: "/v1/egress/instances/{id}/setup", Tags: tags,
		Summary: "An egress instance's setup script and paths (admins)",
		Description: "What the instance needs set up at the far end (e/gateway: the script to run once on the VPS, which prints the key to paste back), " +
			"and every project's path with its state. Admins only: the script holds the tunnel's preshared key."},
		func(ctx context.Context, in *instIn) (*struct{ Body *EgressSetupView }, error) {
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			c, err := s.egress.Client(in.ID)
			if err != nil {
				return nil, problem(http.StatusNotFound, "egress_instance_unknown", "No such egress instance",
					fmt.Sprintf("%s is not a running egress component instance (%v): add or start it in Settings → Components.", in.ID, err))
			}
			cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			st, err := c.GetStatus(cctx, connect.NewRequest(&egressv1.GetStatusRequest{}))
			if err != nil {
				return nil, problem(http.StatusBadGateway, "egress_unreachable", "The egress instance did not answer",
					fmt.Sprintf("%s did not answer (%v): open it in Settings → Components for its state and logs.", in.ID, err))
			}
			out := &EgressSetupView{Script: st.Msg.SetupScript, Help: st.Msg.SetupHelp, Paths: []EgressPathView{}}
			for _, p := range st.Msg.Paths {
				out.Paths = append(out.Paths, EgressPathView{ProjectID: p.ProjectId, PathID: p.PathId, Ready: p.Ready, PublicAddress: p.PublicAddress, Message: p.Message})
			}
			return &struct{ Body *EgressSetupView }{out}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-resource-egress", Method: http.MethodGet, Path: "/v1/resources/{id}/egress", Tags: tags,
		Summary:     "A service's effective egress policy",
		Description: "The mode, allow-list and path its workloads get once the project's settings and its own (egressMode, egressAllow, the egress binding) are combined."},
		func(ctx context.Context, in *resourceIn) (*struct{ Body egress.Effective }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			env, pr, _, r, err := s.resource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			eff, err := s.egress.Resolve(pr.ID, env.ID, r)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body egress.Effective }{eff}, nil
		})
}
