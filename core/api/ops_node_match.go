package api

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/oxums/kild/core/agent"
	"github.com/oxums/kild/core/audit"
	"github.com/oxums/kild/core/authz"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/iac"
	"github.com/oxums/kild/core/nodematch"
	"github.com/oxums/kild/core/nodes"
	"github.com/oxums/kild/core/nodes/link"
	"github.com/oxums/kild/core/placement"
	"github.com/oxums/kild/core/store"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
)

// What a machine needs to have (core/nodematch, D514): what the rest of the server asks with,
// and the API that says which nodes fit now.

// serverLabels are the labels of the server's own machine.
func (s *Server) serverLabels() []string {
	l, _ := nodematch.ParseLabels(nodematch.SetServerLabels.Get(s.cfg, config.Instance)) // checked when it was set
	return l
}

// setServerLabels changes them: all of them, those to add, those to take away; nil: none said.
func (s *Server) setServerLabels(ctx context.Context, all, add, remove *[]string) error {
	s.labelling.Lock()
	defer s.labelling.Unlock()
	l := s.serverLabels()
	if all != nil {
		var err error
		if l, err = nodes.CheckLabels(*all, s.cfg); err != nil {
			return err
		}
	}
	list := func(p *[]string) []string {
		if p == nil {
			return nil
		}
		return *p
	}
	l, err := nodes.ChangeLabels(l, list(add), list(remove), s.cfg)
	if err != nil {
		return err
	}
	at := config.Ref{Scope: config.ScopeInstance}
	if err := s.cfg.Set(at, nodematch.SetServerLabels.Key, strings.Join(l, ","), store.Actor(ctx)); err != nil {
		return err
	}
	s.auditQuiet(ctx, audit.Entry{Action: "node.serving", TargetKind: "node", TargetID: nodes.ServerID, TargetName: nodes.ServerID, Meta: map[string]string{"Labels": strings.Join(l, ",")}})
	s.publishSetting(ctx, at, nodematch.SetServerLabels.Key)
	s.machineChanged(nodes.ServerID)
	return nil
}

// measureServer reads the server's own machine as often as the nodes are asked for theirs.
func (s *Server) measureServer(ctx context.Context) {
	dir := cmp.Or(s.dataDir, ".")
	for {
		s.own.Add(nodes.SampleOf(agent.ThisUsage(dir), time.Now()), s.nodes.Window())
		select {
		case <-ctx.Done():
			return
		case <-time.After(link.SetHeartbeat.Get(s.cfg, config.Instance)):
		}
	}
}

// sweepHolds releases what work held that ended without saying so, right after a start first.
func (s *Server) sweepHolds(ctx context.Context) {
	said := ""
	for {
		every := nodematch.SetRecheck.Get(s.cfg, config.Instance)
		if err := s.match.Sweep(ctx, nodematch.SetBegin.Get(s.cfg, config.Instance)); err == nil {
			said = ""
		} else if ctx.Err() == nil && err.Error() != said {
			said = err.Error()
			s.log.Warn("checking what running work holds on the nodes", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

// asker is who looks for a machine.
type asker struct {
	env *domain.Environment // what near and volumes are in; nil: none
	// service: only where it has a replica, and with the GPUs of that replica, as for its
	// workflow steps and crons. "": any machine, with the GPUs nobody has.
	service string
}

// matchable is a question, and how to get the machines for it at the moment of the decision.
type matchable struct {
	q        nodematch.Question
	machines func() []nodematch.Machine
}

// matcher prepares a decision. All that takes time is asked before: GPUs, volumes, where services run.
// Needs are as they are saved, with ids. The answer names things.
func (s *Server) matcher(ctx context.Context, n nodematch.Needs, a asker) (*matchable, error) {
	if err := s.nodes.Loaded(); err != nil {
		return nil, err // that there is no node to be seen means nothing then
	}
	var doc *domain.Document
	var latest map[string]*domain.Deployment
	var replicas map[string][]deploy.Replica
	if a.env != nil {
		var err error
		if doc, latest, err = s.index.state(ctx, a.env.ID); err != nil {
			return nil, err
		}
		if a.service != "" || slices.ContainsFunc(n.Entries(), func(x nodematch.Need) bool { return x.Service != "" }) {
			if replicas, err = s.deploy.ReplicasIn(ctx, a.env.ID); err != nil {
				return nil, err
			}
		}
	}
	where := func(id string) []string { return s.whereRuns(a.env, findRes(doc, id), replicas, latest) }
	names := map[string]string{}
	for _, x := range s.fleet.List() {
		names[x.ID] = x.Name
	}
	q := nodematch.Question{Near: map[string][]string{}, Done: map[string][]string{}, Seed: rand.Uint64()} //nolint:gosec // only spreads work
	volumes := map[string]nodematch.Measure{}                                                              // by name
	in := map[string][]string{}                                                                            // the volume's name: where it is
	q.Needs = n.Rename(func(id string) string { return firstNonEmpty(names[id], id) }, func(id string) string { return findRes(doc, id).name(id) })
	for i, x := range n.Entries() {
		shown := q.Entries()[i]
		if x.Service != "" {
			q.Near[shown.Service] = where(x.Service)
		}
		if x.Volume != "" {
			volumes[shown.Volume] = s.volumeRoom(a.env, doc, x.Volume)
			in[shown.Volume] = where(x.Volume)
		}
	}
	var at []string
	if a.service != "" {
		at = where(a.service)
	}
	var cards map[string]nodeCards
	gpus := q.Uses(nodematch.TypeGPU, "gpuFree", "gpuMemoryFree")
	if off := gpusOffIn(s, a.env); gpus && off != "" { // which there are, and which are free, is not theirs to know
		cards = map[string]nodeCards{}
		for id := range names {
			cards[id] = nodeCards{why: off, never: true}
		}
	} else if gpus {
		var err error
		if cards, err = s.matchCards(ctx, a.service); err != nil {
			return nil, err
		}
	}
	return &matchable{q: q, machines: func() []nodematch.Machine {
		list := s.measured()
		for i := range list {
			m := &list[i]
			if c, ok := cards[m.ID]; ok {
				m.Cards, m.NoGPU, m.GPUless = c.cards, c.why, c.never
			}
			m.Volumes = map[string]nodematch.Measure{}
			for v, on := range in {
				if slices.Contains(on, m.ID) {
					m.Volumes[v] = volumes[v]
				}
			}
			if a.service != "" && !slices.Contains(at, m.ID) {
				m.Out, m.OutStays = findRes(doc, a.service).name(a.service)+" does not run there", true
			}
		}
		return list
	}}, nil
}

// gpusOffIn is why an environment may not use GPUs, "" when it may or there is none.
func gpusOffIn(s *Server, env *domain.Environment) string {
	if env == nil {
		return ""
	}
	return strings.TrimSuffix(deploy.GPUsOff(s.cfg, env.ProjectID), ".")
}

// readings are what every machine has, averaged over window: by node, with the server's own.
func (s *Server) readings(window time.Duration) map[string]nodematch.Reading {
	out := s.nodes.Readings(window)
	out[placement.Server] = s.own.Read(time.Now(), window, nodematch.SetStale.Get(s.cfg, config.Instance), nodematch.Speed(s.cfg))
	return out
}

// measured are all machines with what they have now.
func (s *Server) measured() []nodematch.Machine {
	has := s.readings(nodematch.SetWindow.Get(s.cfg, config.Instance))
	var out []nodematch.Machine
	for _, n := range s.fleet.List() {
		m := nodematch.Machine{ID: n.ID, Name: n.Name, Region: n.Region, Arch: n.Arch, Labels: n.Labels, Out: n.Out, OutStays: n.OnlyBuilds}
		if n.ID == placement.Server && !placement.SetUseServer.Get(s.cfg, config.Instance) {
			m.Out, m.OutStays = "Services are kept off the server's own machine (placement.use_server)", true
		}
		r := has[n.ID]
		m.RAM, m.Swap, m.CPU, m.Disk, m.DiskIO, m.Network, m.DiskKind, m.Since = r.RAM, r.Swap, r.CPU, r.Disk, r.DiskIO, r.Network, r.DiskKind, r.Since
		out = append(out, m)
	}
	return out
}

// res is a resource for a message.
type res struct {
	*domain.Resource
	id string
}

func (r res) name(id string) string {
	if r.Resource == nil || r.Name == "" {
		return id
	}
	return r.Name
}

// findRes finds a service or volume by id or name.
func findRes(doc *domain.Document, ref string) res {
	if doc == nil {
		return res{}
	}
	if r := doc.Resources[ref]; r != nil {
		return res{r, ref}
	}
	for id, r := range doc.Resources {
		if r.Name == ref {
			return res{r, id}
		}
	}
	return res{}
}

// whereRuns is the machines a service or a volume of an environment is on. Of a service those of every replica that
// runs or sleeps there, also while it is unhealthy: what has to be beside it goes where it will be again.
func (s *Server) whereRuns(env *domain.Environment, r res, replicas map[string][]deploy.Replica, latest map[string]*domain.Deployment) []string {
	if env == nil || r.Resource == nil {
		return nil
	}
	if r.Kind == domain.KindVolume {
		if l, ok := s.fleet.Book.Lease(deploy.VolumeKey(env.ID, r.id)); ok {
			return []string{l.Node}
		}
		if s.volumeUsages(env.ID)[r.id].state == usageNotDeployed {
			return nil
		}
		return []string{placement.Server} // what has no lease is there
	}
	var out []string
	for _, x := range replicas[r.id] {
		if x.Node != "" && x.Counts() && x.State != deploy.ReplicaWaiting && !slices.Contains(out, x.Node) {
			out = append(out, x.Node)
		}
	}
	// What has no replicas to look at: a virtual machine is always on the server, and with one machine everything is.
	if d := latest[r.id]; len(replicas[r.id]) == 0 && (r.Kind == domain.KindVM || !s.fleet.Several()) && d != nil && !d.State.Terminal() {
		return []string{placement.Server}
	}
	return out
}

// volumeRoom is what is free in a volume.
func (s *Server) volumeRoom(env *domain.Environment, doc *domain.Document, id string) nodematch.Measure {
	r := findRes(doc, id)
	if env == nil || r.Resource == nil {
		return nodematch.Measure{}
	}
	size := float64(volumeCapacity(doc, r.Resource))
	if size <= 0 {
		return nodematch.Measure{Stays: true, Why: "The volume " + r.Name + " has no size, so what is free is what the disk has. Ask for that, without a volume"}
	}
	u := s.volumeUsages(env.ID)[r.id]
	if u.state != usageMeasured {
		return nodematch.Measure{Total: size, Why: "How full the volume " + r.Name + " is was not measured yet"}
	}
	return nodematch.Measure{Free: max(0, size-float64(u.used)), Total: size, Known: true}
}

// nodeCards are the GPUs of a machine for who asks.
type nodeCards struct {
	cards []nodematch.Card
	why   string
	never bool
}

// matchCards asks the machines for their GPUs.
func (s *Server) matchCards(ctx context.Context, service string) (map[string]nodeCards, error) {
	machines := s.gpuMachines(ctx, true, nil)
	of := map[string][]*containerv1.Gpu{}
	for i := range machines {
		of[machines[i].node] = machines[i].cards()
	}
	all, err := s.deploy.Cards(ctx, of, "")
	if err != nil {
		return nil, err
	}
	out := map[string]nodeCards{}
	for i := range machines {
		m := &machines[i]
		v := nodeCards{why: m.why()}
		v.never = v.why != "" && m.away == "" && !slices.ContainsFunc(m.backends, func(b gpuBackend) bool { return !b.inv.Never })
		for _, c := range all[m.node] {
			free := c.Workload == ""
			if service != "" {
				free = c.By != nil && c.By.ResourceID == service && !c.Promised
				if !free {
					continue // no replica of it has that one
				}
			}
			x := nodematch.Card{Device: c.Device, Yours: free}
			if use := s.gpuView(c, true, nil).Use; use != nil && use.MemoryUsedBytes != nil && c.Memory > 0 {
				x.MemoryFree = nodematch.Measure{Free: float64(c.Memory - min(*use.MemoryUsedBytes, c.Memory)), Total: float64(c.Memory), Known: true}
			} else if c.Workload == "" && c.Memory > 0 {
				x.MemoryFree = nodematch.Measure{Free: float64(c.Memory), Total: float64(c.Memory), Known: true}
			}
			v.cards = append(v.cards, x)
		}
		if service != "" {
			if v.never = false; len(v.cards) > 0 {
				v.why = "" // it has one already
			} else if v.why == "" {
				v.why, v.never = "The service has no GPU there", true
			}
		}
		out[m.node] = v
	}
	return out, nil
}

// needsProblem is what is wrong with needs that somebody wrote, nil when nothing is. at is where they are.
// had are needs that were saved before: what they name may be gone by now.
func (s *Server) needsProblem(n nodematch.Needs, env *domain.Environment, doc *domain.Document, at string, had ...nodematch.Need) *Problem {
	k := nodematch.Known{Nodes: []string{}, Regions: []string{}, Most: nodematch.SetMost.Get(s.cfg, config.Instance)}
	known := map[string]string{}
	for _, x := range s.fleet.List() {
		known[x.ID] = firstNonEmpty(x.Name, x.ID)
		if k.Nodes = append(k.Nodes, x.Name); x.Region != "" && !slices.Contains(k.Regions, x.Region) {
			k.Regions = append(k.Regions, x.Region)
		}
	}
	if doc != nil {
		k.Services, k.Volumes = []string{}, []string{}
		for _, r := range doc.Resources {
			if k.Services = append(k.Services, r.Name); r.Kind == domain.KindVolume {
				k.Volumes = append(k.Volumes, r.Name)
			}
		}
		slices.Sort(k.Services)
		slices.Sort(k.Volumes)
	}
	for i := range had {
		x := &had[i]
		switch x.Type {
		case nodematch.TypeNode:
			k.Nodes = append(append(k.Nodes, x.Is...), x.Not...)
		case nodematch.TypeRegion:
			k.Regions = append(append(k.Regions, x.Is...), x.Not...)
		}
		if k.Services != nil && x.Service != "" {
			k.Services = append(k.Services, x.Service)
		}
		if k.Volumes != nil && x.Volume != "" {
			k.Volumes = append(k.Volumes, x.Volume)
		}
	}
	// Ids are fine too, and messages name names.
	if max(len(n.Required), len(n.Prefers)) <= k.Most { // else Check says only that
		n = n.Rename(func(id string) string { return firstNonEmpty(known[id], id) }, func(id string) string { return findRes(doc, id).name(id) })
	}
	list := n.Check(k)
	if env == nil {
		ask := func(path string, x *nodematch.Need) {
			if x != nil && (x.Service != "" || x.Volume != "") {
				list = append(list, nodematch.Problem{Path: path, Message: "It asks about a service or a volume, so say in which environment it is"})
			}
		}
		for i := range n.Required {
			ask(fmt.Sprintf("required/%d", i), &n.Required[i])
		}
		for i := range n.Prefers {
			ask(fmt.Sprintf("prefers/%d", i), n.Prefers[i].Need)
		}
	}
	if len(list) == 0 {
		return nil
	}
	p := problem(http.StatusUnprocessableEntity, "needs_invalid", "What a node needs to have is not valid", list[0].Path+": "+list[0].Message)
	for _, x := range list {
		p.Errors = append(p.Errors, &huma.ErrorDetail{Location: strings.Trim(at+"/"+x.Path, "/"), Message: x.Message})
	}
	return p
}

// ---- what a service requires of a node (config.placement.required) ----

// fitRequired is deploy.Fleet.Fit. Whether a machine takes anything new is not asked here: the engine knows when that counts.
func (s *Server) fitRequired(ctx context.Context, envID string, required []nodematch.Need, there map[string]bool) (map[string]nodematch.Place, error) {
	env, err := s.st.GetEnvironment(ctx, envID)
	if err != nil {
		return nil, err
	}
	m, err := s.matcher(ctx, nodematch.Needs{Required: required}, asker{env: env})
	if err != nil {
		return nil, err
	}
	list := m.machines()
	for i := range list {
		list[i].Out, list[i].OutStays, list[i].There = "", false, there[list[i].ID]
	}
	a, err := s.match.Look(ctx, m.q, list)
	if err != nil {
		return nil, err
	}
	out := map[string]nodematch.Place{}
	for _, p := range a.Order {
		out[p.ID] = p
	}
	return out, nil
}

// checkRequired says what is wrong with config.placement.required, and puts ids in place of names, so that it outlives a new name.
func (s *Server) checkRequired(p *placement.Spec, doc *domain.Document, was placement.Places) string {
	if len(p.Required) == 0 {
		return ""
	}
	for i, n := range p.Required {
		if n.Type == nodematch.TypeStep {
			return fmt.Sprintf("%d: Only the steps of a workflow run on the node of another step. Use near for the node of another service", i)
		}
	}
	n := nodematch.Needs{Required: p.Required}
	if bad := s.needsProblem(n, &domain.Environment{}, doc, "", was.Required...); bad != nil {
		return strings.TrimPrefix(bad.Detail, "required/")
	}
	ids := map[string]string{}
	for _, x := range s.fleet.List() {
		ids[x.Name] = x.ID
	}
	p.Required = n.Rename(func(name string) string { return firstNonEmpty(ids[name], name) }, func(name string) string { return firstNonEmpty(findRes(doc, name).id, name) }).Required
	return ""
}

// withFile is live with the services and volumes that are only in a project file yet. nil without live: nothing can be checked then.
func withFile(live *domain.Document, b *iac.Body) *domain.Document {
	if live == nil {
		return nil
	}
	out := *live
	out.Resources = maps.Clone(live.Resources)
	if out.Resources == nil {
		out.Resources = map[string]*domain.Resource{}
	}
	for key, r := range b.Resources {
		if r == nil {
			continue
		}
		if name := firstNonEmpty(r.Name, key); findRes(live, name).Resource == nil {
			out.Resources[name] = &domain.Resource{Kind: r.Kind, Name: name} // by name: it has no id yet
		}
	}
	return &out
}

// fileRequired writes names in place of the ids in config.placement.required, for a project file.
func (s *Server) fileRequired(b *iac.Body, doc *domain.Document) {
	for _, r := range b.Resources {
		cfg, _ := r.Spec["config"].(map[string]any)
		at, _ := cfg["placement"].(map[string]any)
		var n nodematch.Needs
		if at["required"] == nil || remarshal(at["required"], &n.Required) != nil {
			continue
		}
		n = n.Rename(s.nodes.Name, func(id string) string { return findRes(doc, id).name(id) })
		var list []any
		if remarshal(n.Required, &list) == nil {
			at["required"] = list
		}
	}
}

// NodeMatch is which nodes fit now.
type NodeMatch struct {
	nodematch.Answer
	Fit int `json:"fit" doc:"How many fit."`
	Of  int `json:"of" doc:"Of how many."`
}

func (s *Server) registerNodeMatch() {
	type nodeMatchIn struct {
		Body struct {
			Required      []nodematch.Need  `json:"required,omitempty" nullable:"false" doc:"What a node has to have: all of it."`
			Prefers       []nodematch.Wish  `json:"prefers,omitempty" nullable:"false" doc:"What sorts the nodes that do. The first entry that makes a real difference decides, then the next. An entry is a wish, written like a need, or the name of a measurement, of which more is better."`
			PreferOptions nodematch.Options `json:"preferOptions,omitempty"`
			Environment   string            `json:"environment,omitempty" maxLength:"100" doc:"By id: for needs about its services and volumes. Needed unless you are an instance admin."`
			Service       string            `json:"service,omitempty" maxLength:"100" doc:"By id or name: only nodes it runs on, with the GPUs it has there, as for its workflow steps and crons."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "match-nodes", Method: http.MethodPost, Path: "/v1/nodes/match", Tags: []string{"Nodes"},
		Summary: "Which nodes have what is needed, and which is the best",
		Description: "Every node with the reason it is first, behind, or does not fit, from what is free now. Nothing is changed or held. " +
			"With an environment, whoever may edit it can ask, as its settings use the same needs; without one, instance admins. " +
			"A mistake in the needs answers 422 needs_invalid with every problem and its place.", Errors: []int{403, 404, 422}},
		func(ctx context.Context, in *nodeMatchIn) (*struct{ Body NodeMatch }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			var env *domain.Environment
			var doc *domain.Document
			if in.Body.Environment != "" {
				if env, _, err = s.Authz.Env(ctx, p, authz.Edit, in.Body.Environment); err == nil {
					doc, _, err = s.index.state(ctx, env.ID)
				}
			} else if _, err = s.nodesAdmin(ctx, authz.Read); err == nil && in.Body.Service != "" {
				err = problem(http.StatusUnprocessableEntity, "environment_needed", "Say in which environment", "The service "+in.Body.Service+" can be in several. Send environment with it")
			}
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.nodes.Loaded(); err != nil {
				return nil, s.fail(err)
			}
			n := nodematch.Needs{Required: in.Body.Required, Prefers: in.Body.Prefers, Options: in.Body.PreferOptions}
			if p := s.needsProblem(n, env, doc, "body"); p != nil {
				return nil, s.fail(p)
			}
			a := asker{env: env}
			if in.Body.Service != "" {
				r := findRes(doc, in.Body.Service)
				if r.Resource == nil || r.Kind == domain.KindVolume {
					return nil, s.fail(fmt.Errorf("service %s: %w", in.Body.Service, store.ErrNotFound))
				}
				a.service = r.id
			}
			m, err := s.matcher(ctx, n, a)
			if err != nil {
				return nil, s.fail(err)
			}
			m.q.Seed = 0 // asked again, the answer stays the same while nothing changes
			out := NodeMatch{}
			if out.Answer, err = s.match.Look(ctx, m.q, m.machines()); err != nil {
				return nil, s.fail(problem(http.StatusServiceUnavailable, "database", "The database did not answer", upperFirst(err.Error())+". Try again"))
			}
			for _, x := range out.Order {
				if out.Of++; x.State == nodematch.Fits {
					out.Fit++
				}
			}
			return &struct{ Body NodeMatch }{out}, nil
		})
}
