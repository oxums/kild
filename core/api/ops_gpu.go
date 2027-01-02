package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/oxums/kild/core/agent"
	"github.com/oxums/kild/core/authz"
	"github.com/oxums/kild/core/coding"
	"github.com/oxums/kild/core/component"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/doctor"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/gpu"
	"github.com/oxums/kild/core/iac"
	"github.com/oxums/kild/core/nodes/link"
	"github.com/oxums/kild/core/notify"
	"github.com/oxums/kild/core/placement"
	"github.com/oxums/kild/core/quota"
	"github.com/oxums/kild/core/sandbox"
	"github.com/oxums/kild/core/store"
	"github.com/oxums/kild/core/telemetry"
	"github.com/oxums/kild/core/templates"
	agentv1 "github.com/oxums/kild/gen/kild/agent/v1"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	telemetryv1 "github.com/oxums/kild/gen/kild/telemetry/v1"
)

// GPUs for services (core/gpu, core/deploy/gpu.go, D381): the setting, who may
// use it, what there is, and what goes wrong with it. Who may not use GPUs hears
// nothing about the machines or the services of others, from no answer here.

var (
	setGPUWatch = config.NewDuration("gpu.watch.interval", time.Minute, config.GroupOf("GPUs"), config.UnitOf("ms"), config.Range(5_000, 3_600_000), config.IsAdvanced(),
		config.Desc("Look after GPUs every", "How often Kild looks whether the GPUs that services have still work. Nothing is asked while no service has one."))
	setGPUIdleAfter = config.NewDuration("gpu.idle.after", 24*time.Hour, config.GroupOf("GPUs"), config.UnitOf("ms"), config.Range(0, 2_592_000_000), config.ZeroMeans("Never"),
		config.Desc("Say when a GPU is not used for", "A service that has a GPU and does not use it keeps it from everybody else. After this time without work its people are told."))
	setGPUIdlePercent = config.NewFloat("gpu.idle.percent", 1, config.GroupOf("GPUs"), config.UnitOf("%"), config.Range(0, 100), config.IsAdvanced(),
		config.Desc("Not used means below", "A GPU that was never busier than this counts as not used."))
)

// gpuProp is the GPU of a service (Settings, Resources). The web widget "gpu" draws it.
var gpuProp = x{"x-kild-impact": "restart", "type": "object", "title": "GPU",
	"description": "GPUs that each replica gets for itself alone. An admin has to allow the project to use them (gpu.allowed). Set it as {\"count\": 1} for any, or with a model: {\"count\": 1, \"model\": \"RTX 4090\"}.",
	"properties": x{
		"count":  x{"type": "integer", "minimum": 0, "maximum": 16, "description": "How many for each replica. 0: none."},
		"vendor": x{"type": "string", "enum": []string{"", "nvidia", "amd", "intel"}, "description": "Whose. A program is made for the GPUs of one maker. Empty: gpu.vendor.default, or any."},
		"model":  x{"type": "string", "maxLength": 120, "description": "Which, in the maker's words: RTX 4090, or RTX 4090 24 GB where models differ in memory. Empty: any, but no part of a card (MIG) and no graphics built into a processor. Those have to be named."},
	},
	"additionalProperties": false,
	"x-ui":                 x{"widget": "gpu", "group": "Resources", "order": 2.5, "docs": "../site/src/content/docs/guides/gpus.mdx"}}

func init() {
	serviceSchema = withProps(serviceSchema, map[string]any{"gpu": gpuProp})
	notify.RegisterEvent(notify.EventType{Name: "gpu.unhealthy", Group: "Nodes", Title: "GPU stopped working", Description: "A GPU that a service has does not work any more. Nothing new is put on it.", Severity: notify.Critical})
	notify.RegisterEvent(notify.EventType{Name: "gpu.idle", Group: "Nodes", Title: "GPU not used", Description: "A service has a GPU for itself and did nothing with it for a day (gpu.idle.after).", Severity: notify.Warning})
}

// ---- who may ----

// gpuOfConfig is config.gpu, checked against gpuProp elsewhere.
func gpuOfConfig(cfg map[string]any) (q gpu.Request) {
	if cfg["gpu"] != nil {
		_ = remarshal(cfg["gpu"], &q)
	}
	return q
}

// checkGPUStage refuses a change that asks for more GPUs than before where the project may use none.
// What has one already can still be changed, and is refused when it starts anew.
func (s *Server) checkGPUStage(projectID string, old *domain.Resource, cfg map[string]any) error {
	if gpuOfConfig(cfg).Count <= deploy.GPUOf(old).Count {
		return nil
	}
	if why := deploy.GPUsOff(s.cfg, projectID); why != "" {
		return gpusOff(why)
	}
	return nil
}

func gpusOff(why string) error {
	return problem(http.StatusForbidden, "gpu_not_allowed", "GPUs are not allowed here", why)
}

// planGPUs is checkGPUStage for a template. A Compose file was made for another
// machine, so without the right it comes without its GPUs and says so.
func (s *Server) planGPUs(p *templates.Plan, chain config.Chain) error {
	why := ""
	for _, c := range chain {
		if c.Scope == config.ScopeProject {
			why = deploy.GPUsOff(s.cfg, c.ID)
		}
	}
	for i := range p.Resources {
		r := &p.Resources[i]
		switch {
		case gpuOfConfig(r.Config).Count == 0:
		case r.GPUNote == "" && why != "":
			return gpusOff(why)
		case why != "":
			delete(r.Config, "gpu")
			p.Notes = append(p.Notes, r.Name+" asks for a GPU and gets none. "+why)
		case r.GPUNote != "":
			p.Notes = append(p.Notes, r.GPUNote)
		}
	}
	return nil
}

// gpuProblems refuses a project file that asks for GPUs the project may not use.
func (s *Server) gpuProblems(projectID string, b *iac.Body) (out []iac.Problem) {
	why := deploy.GPUsOff(s.cfg, projectID)
	if why == "" {
		return nil
	}
	for key, r := range b.Resources {
		if r == nil {
			continue
		}
		if cfg, _ := r.Spec["config"].(map[string]any); gpuOfConfig(cfg).Count > 0 {
			out = append(out, iac.Problem{Path: "/resources/" + strings.NewReplacer("~", "~0", "/", "~1").Replace(key) + "/spec/config/gpu", Message: why})
		}
	}
	slices.SortFunc(out, func(a, b iac.Problem) int { return strings.Compare(a.Path, b.Path) })
	return out
}

// quotaGPUs leaves GPUs out of a workspace's quotas while nobody there has or may have one.
func (s *Server) quotaGPUs(rep *quota.Report) {
	for id, use := range rep.Projects {
		if use.Usage[quota.GPUs] > 0 || use.Limits[quota.GPUs] > 0 || deploy.GPUsOff(s.cfg, id) == "" {
			return
		}
	}
	if rep.Limits[quota.GPUs] == 0 && !deploy.SetGPUAllowed.Get(s.cfg, config.Instance) {
		rep.Dims = slices.DeleteFunc(rep.Dims, func(d quota.DimInfo) bool { return d.Dim == quota.GPUs })
	}
}

// devboxGPU is the GPU that a dev box can have now, or why it cannot. box: its sandbox, whose GPU counts as free; had: its quota counts one for it already.
func (s *Server) devboxGPU(ctx context.Context, env coding.DevEnv, node, box string, had bool) (none gpu.Request, err error) {
	if why := deploy.GPUsOff(s.cfg, env.ProjectID); why != "" {
		return none, errors.New(why)
	}
	in := quota.Scope{WorkspaceID: env.WorkspaceID, ProjectID: env.ProjectID}
	if ws, prj := s.team.quota.Limit(in, quota.GPUs); !had && (ws > 0 || prj > 0) {
		rep, err := s.team.quota.Measure(ctx, s.st, env.WorkspaceID)
		if err != nil {
			return none, err
		}
		if err := s.team.quota.Allow(ctx, in, quota.GPUs, quota.Use{Workspace: rep.Usage[quota.GPUs], Project: rep.Projects[env.ProjectID].Usage[quota.GPUs]}, 1); err != nil {
			return none, err
		}
	}
	backend, err := s.sbx().BackendOn(ctx, sandbox.Env{ID: env.ID, ProjectID: env.ProjectID, WorkspaceID: env.WorkspaceID}, node)
	if err != nil {
		return none, err
	}
	q := gpu.Request{Count: 1, Vendor: deploy.SetGPUVendor.Get(s.cfg, config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: env.ProjectID}})}
	return s.deploy.SpareGPU(ctx, firstNonEmpty(node, placement.Server), backend, q, box)
}

// gpuChange says in a review what becomes of a service's GPU setting.
func gpuChange(after any) string {
	var q gpu.Request
	if raw, err := json.Marshal(after); err != nil || json.Unmarshal(raw, &q) != nil || q.Count <= 0 {
		return "Take its GPUs away"
	}
	if q.Model != "" {
		q.Vendor = ""
	}
	return "Give each replica " + q.String()
}

// ---- what there is ----

// gpuBackend is a container backend that could give GPUs, and what it said.
type gpuBackend struct {
	id, name string
	inv      *deploy.Inventory
}

// gpuMachine is a machine with its container backends. Two of them see the same cards.
type gpuMachine struct {
	node, name string
	away       string // it cannot be asked, and why
	backends   []gpuBackend
}

// gpuMachines asks machines for their GPUs: all, or only these. old: an answer that is a moment old will do.
// Like for every page, none is waited for longer than cluster.call.timeout.
func (s *Server) gpuMachines(ctx context.Context, old bool, only map[string]bool) []gpuMachine {
	nodes := slices.DeleteFunc(s.fleet.List(), func(n placement.Node) bool { return only != nil && !only[n.ID] })
	out := make([]gpuMachine, len(nodes))
	var wg sync.WaitGroup
	for i, n := range nodes {
		m := &out[i]
		if m.node, m.name = n.ID, firstNonEmpty(n.Name, n.ID); n.Gone {
			m.away = firstNonEmpty(n.Out, "It does not answer")
			continue
		}
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, link.SetCallTimeout.Get(s.cfg, config.Instance))
			defer cancel()
			list, err := s.containersOn(ctx, n.ID)
			if err != nil {
				m.away = "It did not say what it runs: " + err.Error()
			}
			m.backends = make([]gpuBackend, len(list))
			var each sync.WaitGroup
			for j, b := range list {
				each.Go(func() { m.backends[j] = gpuBackend{b[0], b[1], s.deploy.Inventory(ctx, b[0], old)} })
			}
			each.Wait()
		})
	}
	wg.Wait()
	return out
}

// containersOn are the container backends of a machine, by id and name.
func (s *Server) containersOn(ctx context.Context, node string) (out [][2]string, err error) {
	if node != placement.Server {
		a := askNodes(ctx, s, &s.nodeComps, []string{node}, func(ctx context.Context, id string) ([]*agentv1.ComponentInstance, error) {
			return s.nodeInstances(ctx, agent.Over(s.nodes.Client(id)))
		})[node]
		if a.Err != nil { // then its backends would not answer either
			return nil, a.Err
		}
		for _, ci := range a.Value {
			if strings.HasPrefix(ci.Component, kindPrefix[deploy.KindContainer]) {
				out = append(out, [2]string{deploy.AgentID(node, ci.Name), ci.Name})
			}
		}
		return out, nil
	}
	if s.host != nil {
		for _, x := range s.host.List() {
			if strings.HasPrefix(x.Component, kindPrefix[deploy.KindContainer]) && (x.State == component.StateHealthy || x.State == component.StateServing) {
				out = append(out, [2]string{x.ID, x.Name})
			}
		}
	}
	if ac, ok := s.agent.(agentComponents); ok {
		list, err := ac.Components(ctx)
		for _, ci := range list {
			if strings.HasPrefix(ci.Component, kindPrefix[deploy.KindContainer]) {
				out = append(out, [2]string{deploy.AgentID("", ci.Name), ci.Name})
			}
		}
		if err != nil && len(out) == 0 {
			return nil, err
		}
	}
	return out, nil
}

// cards are the GPUs of the machine, each once.
func (m *gpuMachine) cards() (out []*containerv1.Gpu) {
	for _, b := range m.backends {
		if b.inv == nil {
			continue
		}
		for _, g := range b.inv.GPUs {
			i := slices.IndexFunc(out, func(x *containerv1.Gpu) bool {
				return cmp.Or(x.GetUuid(), x.GetId()) == cmp.Or(g.GetUuid(), g.GetId())
			})
			switch {
			case i < 0:
				out = append(out, g)
			case g.GetHealthy() && !out[i].GetHealthy(): // a card one of them cannot give may be fine for the other
				out[i] = g
			}
		}
	}
	return out
}

// why is why services get no GPU there, "" when they do.
func (m *gpuMachine) why() string {
	if len(m.backends) == 0 {
		return firstNonEmpty(m.away, "No container backend runs there")
	}
	why, never := "", ""
	for _, b := range m.backends {
		switch {
		case b.inv.Why == "":
			return ""
		case b.inv.Never:
			never = firstNonEmpty(never, b.inv.Why)
		default:
			why = firstNonEmpty(why, b.inv.Why)
		}
	}
	return firstNonEmpty(why, never)
}

// on reports whether an admin turned GPUs on there.
func (m *gpuMachine) on() bool {
	return slices.ContainsFunc(m.backends, func(b gpuBackend) bool { return !b.inv.Never && !b.inv.Mute && b.inv.Why != gpu.Off })
}

// GPUMachine is a machine with its GPUs.
type GPUMachine struct {
	Node   string    `json:"node" doc:"server: the server's own machine."`
	Name   string    `json:"name"`
	On     bool      `json:"on" doc:"An admin turned GPUs on for a container backend there."`
	Ready  bool      `json:"ready" doc:"Services can get GPUs there."`
	Reason string    `json:"reason,omitempty" doc:"Why they cannot, and what helps. Admins only."`
	GPUs   []GPUView `json:"gpus" nullable:"false"`
}

// GPUView is a GPU, and who has it.
type GPUView struct {
	ID          string  `json:"id" doc:"As its backend knows it, and as gpuExclude in the backend's settings takes it."`
	Vendor      string  `json:"vendor" enum:"nvidia,amd,intel"`
	Model       string  `json:"model"`
	MemoryBytes uint64  `json:"memoryBytes,omitempty" doc:"Of its own. Missing: its driver does not say it, or it uses the machine's."`
	Driver      string  `json:"driver,omitempty" doc:"Admins only."`
	ByName      bool    `json:"byName" doc:"Only a service that names it gets it: a part of a card (MIG), or graphics built into a processor."`
	State       string  `json:"state" enum:"free,used,reserved,broken" doc:"reserved: promised to a service that is starting, or that keeps it while it sleeps (gpu.sleep.keep)."`
	TakenOut    bool    `json:"takenOut" doc:"An admin took it out of use (gpuExclude in the backend's settings): broken, or still used by who had it."`
	Reason      string  `json:"reason,omitempty" doc:"Why nobody can have it, or what is wrong with it. Admins only, and who has it."`
	Use         *GPUUse `json:"use,omitempty" doc:"Who has it. Missing: nobody, or a service you may not see."`
}

// GPUUse is who has a GPU, and how busy it is.
type GPUUse struct {
	ProjectID       string    `json:"projectId,omitempty"`
	EnvironmentID   string    `json:"environmentId,omitempty"`
	ResourceID      string    `json:"resourceId,omitempty"`
	DeploymentID    string    `json:"deploymentId,omitempty"`
	Name            string    `json:"name" doc:"The service's name. For the test container of a backend's settings, and for what Kild does not know, what it is."`
	Percent         *float64  `json:"percent,omitempty" doc:"How much of the last moment it was busy."`
	MemoryUsedBytes *uint64   `json:"memoryUsedBytes,omitempty"`
	Temperature     *float64  `json:"temperature,omitempty" doc:"Degrees Celsius."`
	History         []float64 `json:"history,omitempty" doc:"With history in the query: how busy it was in each minute of the last hour, as the service with it. Absent: not known."`
	Idle            bool      `json:"idle" doc:"It was not used for gpu.idle.after."`
}

// GPUOptions is what a service of a project can ask for.
type GPUOptions struct {
	Allowed bool   `json:"allowed" doc:"The project may use GPUs (gpu.allowed)."`
	Why     string `json:"why,omitempty" doc:"Why it may not, and who can change that."`
	deploy.GPUChoices
}

func (s *Server) registerGPUs() {
	tags := []string{"GPUs"}
	huma.Register(s.api, huma.Operation{OperationID: "list-gpus", Method: http.MethodGet, Path: "/v1/gpus", Tags: tags,
		Summary: "GPUs of all machines, and who has them",
		Description: "Admins see every machine, also why one gives no GPUs. Everybody else sees the machines that have some, once one of their projects may use GPUs, and only their own services by name. " +
			"Each GPU belongs to one service at a time."},
		func(ctx context.Context, in *struct {
			History bool `query:"history" doc:"Also how busy each GPU was over the last hour."`
		}) (*struct {
			Body struct {
				Machines []GPUMachine `json:"machines" nullable:"false"`
			}
		}, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &struct {
				Body struct {
					Machines []GPUMachine `json:"machines" nullable:"false"`
				}
			}{}
			out.Body.Machines = []GPUMachine{}
			admin := authz.Admin(p, authz.Read)
			sees := map[string]bool{} // environments
			if !admin {
				projects, envs, _, err := s.visibleProjects(ctx, p, "", store.Page{Limit: 1 << 20})
				if err != nil {
					return nil, s.fail(err)
				}
				if !slices.ContainsFunc(projects, func(pr *domain.Project) bool { return deploy.GPUsOff(s.cfg, pr.ID) == "" }) {
					return out, nil
				}
				for _, e := range envs {
					sees[e.ID] = true
				}
			}
			machines := s.gpuMachines(ctx, true, nil)
			of := map[string][]*containerv1.Gpu{}
			for i := range machines {
				of[machines[i].node] = machines[i].cards()
			}
			cards, err := s.deploy.Cards(ctx, of, "")
			if err != nil {
				return nil, s.fail(err)
			}
			var busy map[string][]float64
			if in.History {
				busy = s.gpuHour(ctx, time.Now())
			}
			for _, m := range machines {
				why := m.why()
				v := GPUMachine{Node: m.node, Name: m.name, On: m.on(), Ready: why == "", GPUs: []GPUView{}}
				if admin {
					v.Reason = why
				}
				for _, c := range cards[m.node] {
					g := s.gpuView(c, admin, sees)
					if g.Use != nil && g.Use.ResourceID != "" {
						g.Use.History = busy[g.ID+" "+g.Use.ResourceID]
					}
					v.GPUs = append(v.GPUs, g)
				}
				if admin || v.Ready && len(v.GPUs) > 0 {
					out.Body.Machines = append(out.Body.Machines, v)
				}
			}
			return out, nil
		})

	type gpuOptionsIn struct {
		ID          string `path:"id" doc:"The project's id."`
		Environment string `query:"environment" doc:"The environment of the service, by id."`
		Service     string `query:"service" doc:"The service, by id. Left out, or one that was not deployed yet: a new one."`
		Count       int    `query:"count" minimum:"0" maximum:"16" doc:"As config.gpu.count would be."`
		Vendor      string `query:"vendor" enum:"nvidia,amd,intel" doc:"As config.gpu.vendor would be."`
		Model       string `query:"model" maxLength:"120" doc:"As config.gpu.model would be."`
		Replicas    int    `query:"replicas" minimum:"0" maximum:"10000" doc:"In all. 0: as the service has now."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-gpu-options", Method: http.MethodGet, Path: "/v1/projects/{id}/gpus/options", Tags: tags,
		Summary: "GPUs a service can choose",
		Description: "The models on the machines it could run on and how many are free, and what would happen with the count, model and replicas in the query: which replicas would wait, and whether each deployment has a gap. " +
			"A project that may not use GPUs only hears who can allow it."},
		func(ctx context.Context, in *gpuOptionsIn) (*struct{ Body GPUOptions }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			pr, err := s.Authz.Project(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			env, r := &domain.Environment{ProjectID: pr.ID}, &domain.Resource{Kind: domain.KindService}
			var doc *domain.Document
			if in.Environment != "" {
				if env, _, err = s.Authz.Env(ctx, p, authz.Read, in.Environment); err == nil && env.ProjectID != pr.ID {
					err = fmt.Errorf("environment %s in project %s: %w", in.Environment, pr.ID, store.ErrNotFound)
				}
				if err != nil {
					return nil, s.fail(err)
				}
				if doc, _, err = s.index.state(ctx, env.ID); err != nil {
					return nil, s.fail(err)
				}
				if x := doc.Resources[in.Service]; x != nil {
					r = x
				}
			}
			out := GPUOptions{Allowed: true, GPUChoices: deploy.GPUChoices{Models: []deploy.GPUModel{}}}
			if out.Why = deploy.GPUsOff(s.cfg, pr.ID); out.Why != "" {
				if out.Allowed = false; deploy.GPUOf(r).Count > 0 {
					out.Why += ". What has a GPU now goes on until it starts again: with its next deployment, or when it wakes up"
				}
				return &struct{ Body GPUOptions }{out}, nil
			}
			out.GPUChoices, err = s.deploy.GPUChoices(ctx, env, doc, in.Service, r, gpu.Request{Count: in.Count, Vendor: in.Vendor, Model: strings.TrimSpace(in.Model)}, in.Replicas)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body GPUOptions }{out}, nil
		})
}

// gpuView is a card as somebody may see it. sees are the environments of who is no admin.
func (s *Server) gpuView(c deploy.Card, admin bool, sees map[string]bool) GPUView {
	v := GPUView{ID: c.ID, Vendor: c.Vendor, Model: c.Model, MemoryBytes: c.Memory, ByName: c.ByName(), State: "used", TakenOut: c.Reason == gpu.TakenOut}
	switch {
	case c.Workload == "" && c.Reason != "":
		v.State = "broken"
	case c.Workload == "":
		v.State = "free"
	case c.Promised:
		v.State = "reserved"
	}
	own := c.By != nil && sees[c.By.EnvironmentID]
	if admin {
		v.Driver = c.Driver
	}
	if admin || own {
		v.Reason = c.Reason
	}
	if c.Workload == "" || !admin && !own {
		return v
	}
	if c.By == nil {
		v.Use = &GPUUse{Name: "A container that Kild does not know any more (" + c.Workload + ")"}
		switch {
		case strings.HasPrefix(c.Workload, gpu.TrialPrefix):
			v.Use.Name = "Test connection, in the settings of a backend"
		case strings.HasPrefix(c.Workload, "sandbox_"): // only those of dev boxes get one
			v.Use.Name = "A dev box"
		}
		return v
	}
	snap := deploy.ReadSnapshot(c.By)
	v.Use = &GPUUse{ProjectID: snap.ProjectID, EnvironmentID: c.By.EnvironmentID, ResourceID: c.By.ResourceID, DeploymentID: c.By.ID, Name: resourceLabel(&snap), Idle: s.gpus.isIdle(c.By.ID)}
	if st, ok, _ := s.obs.live.Resource(c.By.ResourceID, setLiveMaxAge.Get(s.cfg, config.Instance), time.Now()); ok {
		if i := slices.IndexFunc(st.GPUs, func(g telemetry.GPU) bool { return g.ID == c.ID }); i >= 0 {
			g := st.GPUs[i]
			v.Use.MemoryUsedBytes = &g.MemoryBytes
			if g.Percent >= 0 {
				v.Use.Percent = &g.Percent
			}
			if g.Temperature > 0 {
				v.Use.Temperature = &g.Temperature
			}
			v.MemoryBytes = cmp.Or(v.MemoryBytes, g.MemoryTotalBytes)
		}
	}
	return v
}

// gpuHour is how busy each GPU was in every minute of the last hour, by its id
// and the service that had it: one question for all of them.
func (s *Server) gpuHour(ctx context.Context, now time.Time) map[string][]float64 {
	m, ok := s.insightMetrics()
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, setHistoryTimeout.Get(s.cfg, config.Instance)) // the list of GPUs does not wait for a store that hangs
	defer cancel()
	const minutes = 60
	start := now.Add(-(minutes - 1) * time.Minute)
	res, err := m.QueryMetrics(ctx, &telemetryv1.QueryMetricsRequest{Query: "gpu_percent", StartMs: start.UnixMilli(), EndMs: now.UnixMilli(), StepMs: time.Minute.Milliseconds(),
		OverTime: "avg", WindowMs: time.Minute.Milliseconds(), Aggregate: "max", By: []string{"gpu", telemetry.KeyService}})
	if err != nil {
		s.log.Warn("how busy the GPUs were was not read", "err", err)
		return nil
	}
	out := map[string][]float64{}
	for _, sr := range res.GetSeries() {
		v := make([]float64, minutes) // 0 where it had none
		for _, p := range sr.GetPoints() {
			if i := int((p.GetTimeMs() - start.UnixMilli() + 30_000) / 60_000); i >= 0 && i < minutes {
				v[i] = p.GetValue()
			}
		}
		out[sr.GetLabels()["gpu"]+" "+sr.GetLabels()[telemetry.KeyService]] = v
	}
	return out
}

// gpuHistory is how busy the GPUs of a service were and the memory used of them, for its charts.
// Nothing is asked for a service that has none.
func (s *Server) gpuHistory(ctx context.Context, id string, r *domain.Resource, span time.Duration, points int) (percent []float64, used, total []uint64) {
	if m, _, _ := s.liveSample(id, time.Now()); deploy.GPUOf(r).Count == 0 && len(m.GPUs) == 0 {
		return nil, nil, nil
	}
	_, v, ok := s.querySeries(ctx, id, span, points, "gpu_percent", "gpu_memory", "gpu_memory_total")
	if !ok || slices.Max(v["gpu_percent"]) == 0 && slices.Max(v["gpu_memory"]) == 0 {
		return nil, nil, nil
	}
	whole := func(in []float64) []uint64 {
		out := make([]uint64, len(in))
		for i, x := range in {
			out[i] = uint64(x)
		}
		return out
	}
	return v["gpu_percent"], whole(v["gpu_memory"]), whole(v["gpu_memory_total"])
}

// ---- what goes wrong ----

// gpuWatch is what was said already about the GPUs that services have.
// shortcut: it is gone when Kild starts again, and then people are told once more. Keep it in a record when that bothers them.
type gpuWatch struct {
	mu     sync.Mutex
	broken map[string]bool // card and deployment
	idle   map[string]bool // deployments
	looked time.Time       // when idle was found out
}

func (w *gpuWatch) isIdle(deployment string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.idle[deployment]
}

// watchGPUs looks after the GPUs that services have until ctx ends. Without any it only looks into memory.
func (s *Server) watchGPUs(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(setGPUWatch.Get(s.cfg, config.Instance)):
		}
		if err := s.lookAfterGPUs(ctx, time.Now()); err != nil && ctx.Err() == nil {
			s.log.Warn("the GPUs of services were not looked at; tried again soon", "err", err)
		}
	}
}

func (s *Server) lookAfterGPUs(ctx context.Context, now time.Time) error {
	on := map[string]bool{}
	for _, r := range s.fleet.Book.All() {
		if r.Node != "" && placement.ReadDetail(r).GPU.Count > 0 {
			on[r.Node] = true
		}
	}
	if len(on) == 0 {
		return nil
	}
	of, names, silent := map[string][]*containerv1.Gpu{}, map[string]string{}, false
	for _, m := range s.gpuMachines(ctx, true, on) {
		of[m.node], names[m.node] = m.cards(), m.name
		silent = silent || m.away != "" || slices.ContainsFunc(m.backends, func(b gpuBackend) bool { return b.inv.Mute })
	}
	cards, err := s.deploy.Cards(ctx, of, "")
	if err != nil {
		return err
	}
	type at struct {
		deploy.Card
		node string
	}
	var used []at
	for node, list := range cards {
		for _, c := range list {
			if c.By != nil && !c.Promised {
				used = append(used, at{c, names[node]})
			}
		}
	}
	var errs []error
	s.gpus.mu.Lock()
	was := s.gpus.broken
	if s.gpus.broken = map[string]bool{}; silent { // what was broken there may still be, and was said
		maps.Copy(s.gpus.broken, was)
	}
	s.gpus.mu.Unlock()
	for _, c := range used {
		if c.Reason == "" {
			continue
		}
		key := c.UUID + " " + c.By.ID
		if !was[key] {
			snap := deploy.ReadSnapshot(c.By)
			if err := (lazyNotify{s}).Send(ctx, notify.Notification{Event: "gpu.unhealthy", Severity: notify.Critical, ProjectID: snap.ProjectID, EnvironmentID: c.By.EnvironmentID, ResourceID: c.By.ResourceID,
				Title: fmt.Sprintf("The GPU of %s does not work any more", resourceLabel(&snap)),
				Body: fmt.Sprintf("%s has %s on %s. %s. Nothing else is put on this GPU. When the service ends, it waits until there is another GPU for it, or until this one works again.",
					resourceLabel(&snap), c.Device, c.node, strings.TrimSuffix(c.Reason, "."))}); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		s.gpus.mu.Lock()
		s.gpus.broken[key] = true
		s.gpus.mu.Unlock()
	}
	after := setGPUIdleAfter.Get(s.cfg, config.Instance)
	step := max(after/24, time.Minute)
	if after == 0 || now.Sub(s.gpus.looked) < step { // only this loop sets it
		return errors.Join(errs...)
	}
	s.gpus.looked = now
	idle, err := s.idleGPUs(ctx, now, after, step)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	s.gpus.mu.Lock()
	told := s.gpus.idle
	s.gpus.idle = idle
	s.gpus.mu.Unlock()
	for _, c := range used {
		if !idle[c.By.ID] || told[c.By.ID] || c.By.State != domain.DeployActive {
			continue
		}
		snap := deploy.ReadSnapshot(c.By)
		name := resourceLabel(&snap)
		if err := (lazyNotify{s}).Send(ctx, notify.Notification{Event: "gpu.idle", Severity: notify.Warning, ProjectID: snap.ProjectID, EnvironmentID: c.By.EnvironmentID, ResourceID: c.By.ResourceID, DedupKey: "gpu.idle/" + c.By.ID,
			Title: fmt.Sprintf("%s did not use its GPU", name),
			Body: fmt.Sprintf("%s has %s on %s for itself alone, and in the last %s it was never busier than %g %%. Nobody else can use it meanwhile. "+
				"If the service does not need it, take it off: kild service set %s --gpu 0. If it only needs it now and then, let it sleep when nothing is asked of it: a sleeping service gives its GPU back.",
				name, c.Device, c.node, strings.TrimSuffix(strings.TrimSuffix(after.String(), "0s"), "0m"), setGPUIdlePercent.Get(s.cfg, config.Instance), name)}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// idleGPUs are the deployments whose GPUs did nothing for that long. One that
// has not run that long, or whose GPU does not say how busy it is, is none.
func (s *Server) idleGPUs(ctx context.Context, now time.Time, after, step time.Duration) (map[string]bool, error) {
	out := map[string]bool{}
	m, ok := s.insightMetrics()
	if !ok {
		return out, nil
	}
	start := now.Add(-after)
	res, err := m.QueryMetrics(ctx, &telemetryv1.QueryMetricsRequest{Query: "gpu_percent", StartMs: start.UnixMilli(), EndMs: now.UnixMilli(), StepMs: step.Milliseconds(),
		OverTime: "max", WindowMs: step.Milliseconds(), Aggregate: "max", By: []string{telemetry.KeyDeployment}})
	if err != nil {
		return nil, fmt.Errorf("how busy GPUs were: %w", err)
	}
	least := setGPUIdlePercent.Get(s.cfg, config.Instance)
	for _, sr := range res.GetSeries() {
		pts := sr.GetPoints()
		if len(pts) == 0 || pts[0].GetTimeMs() > start.Add(2*step).UnixMilli() {
			continue
		}
		out[sr.GetLabels()[telemetry.KeyDeployment]] = !slices.ContainsFunc(pts, func(p *telemetryv1.Point) bool { return p.GetValue() > least })
	}
	return out, nil
}

// gpuDoctor is one row for each backend that gives GPUs, if an admin turned that on.
func (s *Server) gpuDoctor(ctx context.Context) (out []doctor.Check) {
	for _, m := range s.gpuMachines(ctx, false, nil) {
		for _, b := range m.backends {
			if b.inv.Never || b.inv.Mute && !gpu.Pending(b.inv.Why) || b.inv.Why == gpu.Off { // one whose driver hangs is not silent for an admin
				continue
			}
			c := doctor.Check{ID: "gpu." + b.id, Group: doctor.GroupComponents, Title: "GPUs of " + b.name + " on " + m.name, Status: doctor.OK}
			var bad []string
			works := 0
			for _, g := range b.inv.GPUs {
				if g.GetHealthy() {
					works++
				} else {
					bad = append(bad, strings.TrimSpace(g.GetModel()+" ["+g.GetUuid()+"]: "+g.GetReason()))
				}
			}
			c.Value = fmt.Sprintf("%d of %d can be given to services", works, len(b.inv.GPUs))
			if b.inv.Why != "" {
				c.Status, c.Value, c.Detail = doctor.Warn, "none can be given to services", b.inv.Why
			} else if len(bad) > 0 {
				c.Status, c.Detail = doctor.Warn, strings.Join(bad, ". ")
			}
			if c.Status == doctor.Warn {
				c.Fix = "Settings, Components, " + b.name + ", Test connection goes through it step by step and has the command for each"
			}
			out = append(out, c)
		}
	}
	return out
}
