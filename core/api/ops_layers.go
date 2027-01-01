package api

// The layers BuildKit keeps for later builds (D395): what they are, whose they
// are, and why they stay or go. The builders read and delete them
// (plugins/builder/internal/bk/layers.go), core/layers decides, and this file
// shows each person what they may see. ops_layers_clean.go deletes and has the
// rules, ops_layers_services.go shows the steps of one service.

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/build"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/layers"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/previews"
	"github.com/lu2000luk/kild/core/store"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
)

var (
	setLayerRules = config.Register(config.Def{Key: "cache.rules", Kind: config.JSON, Default: []any{}, Scopes: []config.Scope{config.ScopeProject}, Group: "cache",
		Title: "Rules for layers", Check: layers.CheckRules,
		Description: `How long the layers of builds are kept, in order: the first rule that fits a layer counts, a project's before the server's. Settings, Build cache, Rules writes them. ` +
			`[{"id":"deps","kind":"deps","hours":1440,"maxBytes":21474836480,"perProject":true},{"id":"next","never":true,"kind":"folder","project":"prj_1"}]. ` +
			`A rule may name a kind (base, system, deps, folder, app, source), a project, a service, a step, a machine, and previews.`})
	setLayerLimits = config.Register(config.Def{Key: "cache.limits", Kind: config.JSON, Default: map[string]any{}, Scopes: []config.Scope{config.ScopeProject}, Group: "cache",
		Title: "Space for each kind of layer", Check: func(s string) error { _, err := layers.ParseLimits(s); return err },
		Description: `How many bytes one kind of layer may take on a machine: {"deps": 21474836480}. The layers unused for longest go first. A rule that never deletes wins.`})
	setLayerKinds = config.Register(config.Def{Key: "cache.kinds", Kind: config.JSON, Default: map[string]any{}, Group: "cache", Advanced: true,
		Title: "Commands by kind", Check: layers.CheckTable,
		Description: `Commands Kild does not know yet, by what they make: {"system": ["nix-env -i"], "deps": ["just install"], "app": ["npm install --prefix tools"]}. They win over the built-in list.`})
	setLayersMax = config.NewInt("cache.layers.max_bytes", 0,
		config.Desc("Layers on this machine", "How much the layers of builds may take on a machine. The ones unused for longest go first. 0: the builder's own limit (daemonKeepStorageMB in Settings, Components)."),
		config.UnitOf("bytes"), config.Range(0, 1<<50))
	setLayersMinFree = config.NewInt("cache.layers.min_free_bytes", 1<<30,
		config.Desc("Disk space layers leave free", "When less than this is free on the disk, BuildKit deletes layers, also against the rules: a full disk stops every build."),
		config.UnitOf("bytes"), config.Range(1, 1<<50), config.IsAdvanced())
	setLayersRefresh = config.NewDuration("cache.layers.refresh", 10*time.Second,
		config.Desc("Read layers again after", "How old the list of layers may be before the cache screen has BuildKit make a new one."),
		config.UnitOf("ms"), config.Range(0, 3_600_000), config.IsAdvanced())
	setLayersTimeout = config.NewDuration("cache.layers.timeout", 2*time.Minute,
		config.Desc("Layer list timeout", "How long BuildKit may take to list its layers. A disk with many of them is slow the first time."),
		config.UnitOf("ms"), config.Range(1000, 1_800_000), config.IsAdvanced())
	setLayersPart = config.NewInt("cache.layers.clean_part", 200,
		config.Desc("Layers deleted at once", "A clean-up deletes this many layers, tells how far it is, and goes on. Fewer: finer progress, and slower."),
		config.Range(1, 5000), config.IsAdvanced())
	setLayersSweepDelay = config.NewDuration("cache.layers.sweep_delay", time.Minute,
		config.Desc("Apply rules after a build", "How long after a build ends the rules for layers are applied, once no build runs. They also run every cache.prune.interval."),
		config.UnitOf("ms"), config.Range(0, 24*3_600_000), config.IsAdvanced())
)

const eventLayers = "cache.changed"

// layerState is what the server knows of the layers.
type layerState struct {
	ctx    context.Context // the server's, set when it starts
	load   sync.Mutex      // one read at a time
	mu     sync.Mutex      // the rest
	last   *layerRead
	stale  bool
	parsed map[string]layers.Step // names of steps, which the same builds have again and again
	plans  map[string]*layerPlan
	run    *LayerCleanup // the clean-up that runs, or the last one
	armed  bool          // a sweep is due
	next   time.Time
	clean  sync.Mutex // one clean-up at a time
	edit   sync.Mutex // one change of rules at a time
	// Set by tests; otherwise the builders that run.
	builders []builderv1connect.BuilderServiceClient
}

type layerRead struct {
	at      time.Time
	caches  []*layerSet
	kinds   layers.Table
	problem string
}

func (r *layerRead) sets() []*layers.Set {
	out := make([]*layers.Set, len(r.caches))
	for i, c := range r.caches {
		out[i] = c.Set
	}
	return out
}

type layerSet struct {
	*layers.Set
	id, name string // id: "server:main"
	info     *builderv1.CacheInfo
	b        builderv1connect.BuilderServiceClient
}

func (c *layerSet) limit(cfg *config.Resolver) int64 {
	return cmp.Or(int64(setLayersMax.Get(cfg, config.Instance)), c.info.LimitBytes)
}

// freshLayers is readLayers for deleting: a list from before could have layers
// in it that builds use since then. why is what it could not read.
func (s *Server) freshLayers(ctx context.Context) (read *layerRead, why []string, err error) {
	start := time.Now()
	if read, err = s.readLayers(ctx, 0); err != nil {
		return nil, nil, err
	}
	if read.at.Before(start) {
		return nil, nil, problem(http.StatusServiceUnavailable, "layers_unread", "BuildKit did not list its layers in time",
			fmt.Sprintf("Nothing was deleted, because a build may use one of them by now. Try again, or allow more than %s with cache.layers.timeout.", setLayersTimeout.Get(s.cfg, config.Instance)))
	}
	if read.problem != "" {
		why = append(why, read.problem)
	}
	only := *read
	only.caches = slices.DeleteFunc(slices.Clone(read.caches), func(c *layerSet) bool {
		if c.info.Problem != "" {
			why = append(why, c.info.Problem)
		}
		return c.info.Problem != ""
	})
	return &only, why, nil
}

// readLayers has every cache of this server, at most maxAge old. The list is
// everybody's, so it goes on when the page that asked for it is closed.
func (s *Server) readLayers(ctx context.Context, maxAge time.Duration) (*layerRead, error) {
	c := &s.layers
	c.load.Lock()
	defer c.load.Unlock()
	c.mu.Lock()
	last, stale := c.last, c.stale
	c.stale = false
	c.mu.Unlock()
	if last != nil && !stale && time.Since(last.at) < maxAge {
		return last, nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), setLayersTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	var policy *builderv1.CachePolicy // only the first look may have to start a BuildKit
	if last == nil {
		policy = s.buildkitPolicy(ctx)
	}
	raw, _ := json.Marshal(s.cfg.Resolve(setLayerKinds.Key, config.Instance).Value)
	var more map[string][]string
	_ = json.Unmarshal(raw, &more)
	kinds, err := layers.NewTable(more)
	if err != nil { // from a file or the environment, where nothing checked it
		s.log.Warn("cache.kinds is not used", "err", err)
		kinds, _ = layers.NewTable(nil)
	}
	out := &layerRead{at: time.Now(), kinds: kinds}
	seen := map[string]bool{}
	var problems []string
	slow := false // the builder can notice the deadline a moment before we do
	failed := func(err error) {
		slow = slow || connect.CodeOf(err) == connect.CodeDeadlineExceeded
		problems = append(problems, cacheErr(err))
	}
	builders := c.builders
	if builders == nil && s.host != nil {
		for _, i := range build.Instances(s.host, "builder") {
			if b, err := build.BuilderClient(s.host, i.ID); err != nil {
				problems = append(problems, cacheErr(err))
			} else {
				builders = append(builders, b)
			}
		}
	}
	for _, b := range builders {
		caps, err := b.GetCapabilities(ctx, connect.NewRequest(&builderv1.GetCapabilitiesRequest{}))
		if err != nil {
			failed(err)
			continue
		}
		where := caps.Msg.GetCapabilities().GetCacheStore()
		if where == "" || seen[where] {
			continue
		}
		seen[where] = true
		sets, err := readCaches(ctx, b, kinds, policy, out.at)
		if err != nil {
			failed(err)
			continue
		}
		out.caches = append(out.caches, sets...)
	}
	switch {
	case len(seen) > 0 || len(problems) > 0:
		out.problem = strings.Join(problems, ". ")
	case len(builders) == 0:
		out.problem = "No builder runs on this server, so there are no layers. Turn on Dockerfile or Railpack in Settings, Components."
	default:
		out.problem = "The builders of this server keep no layers Kild can see. Dockerfile, Railpack and Nixpacks do, on Linux."
	}
	if (slow || ctx.Err() != nil) && last != nil { // BuildKit is too slow: the last list is better than none
		return last, nil
	}
	c.mu.Lock()
	c.last = out
	c.mu.Unlock()
	return out, nil
}

func readCaches(ctx context.Context, b builderv1connect.BuilderServiceClient, kinds layers.Table, policy *builderv1.CachePolicy, now time.Time) ([]*layerSet, error) {
	st, err := b.ReadCaches(ctx, connect.NewRequest(&builderv1.ReadCachesRequest{Fresh: true, Policy: policy}))
	if err != nil {
		return nil, err
	}
	defer func() { _ = st.Close() }()
	var out []*layerSet
	var records []layers.Record
	done := func() {
		if len(out) > 0 {
			c := out[len(out)-1]
			c.Set = layers.NewSet(nodes.ServerID, records, kinds, now)
			c.Limit = c.info.LimitBytes
		}
		records = nil
	}
	for st.Receive() {
		if i := st.Msg().GetInfo(); i != nil {
			done()
			name := ""
			if n, ok := strings.CutPrefix(i.Id, "l"); ok {
				name = "Builds with limits"
				if n != "0" {
					name += " " + n
				}
			}
			out = append(out, &layerSet{id: nodes.ServerID + ":" + i.Id, name: name, info: i, b: b})
		}
		for _, l := range st.Msg().GetLayers().GetLayers() {
			r := layers.Record{ID: l.Id, Parents: l.Parents, Size: l.SizeBytes, Created: layerTime(l.CreatedMs), LastUsed: layerTime(l.LastUsedMs), Uses: int(l.Uses), InUse: l.InUse, Type: l.Type, Description: l.Description, Mixed: l.MaybeShared}
			for _, u := range l.UsedBy {
				r.Owners = append(r.Owners, layers.Use{Owner: layers.Owner(u.Owner), Build: u.BuildId, At: layerTime(u.AtMs), Key: u.OwnKey})
			}
			records = append(records, r)
		}
	}
	done()
	return out, st.Err()
}

func layerTime(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

// step parses the name of a build's step once.
func (c *layerState) step(name string) layers.Step {
	c.mu.Lock()
	defer c.mu.Unlock()
	st, ok := c.parsed[name]
	if !ok {
		if len(c.parsed) > 20_000 {
			clear(c.parsed)
		}
		if c.parsed == nil {
			c.parsed = map[string]layers.Step{}
		}
		st = layers.Parse(name)
		c.parsed[name] = st
	}
	return st
}

// ---- the policy ----

// layerPolicy is every rule of the server, as cfg has them.
func (s *Server) layerPolicy(ctx context.Context, cfg *config.Resolver) (layers.Policy, error) {
	p := layers.Policy{MaxAge: setCachePruneMaxAge.Get(cfg, config.Instance), MaxBytes: cmp.Or(int64(setLayersMax.Get(cfg, config.Instance)), -1), MinFree: int64(setLayersMinFree.Get(cfg, config.Instance))}
	list, err := s.st.ListProjects(ctx, store.ProjectFilter{}, store.Page{Limit: 100_000})
	if err != nil {
		return p, err
	}
	refs := []config.Ref{{Scope: config.ScopeInstance}}
	for _, pr := range list.Items {
		refs = append(refs, config.Ref{Scope: config.ScopeProject, ID: pr.ID}, config.Ref{Scope: config.ScopeWorkspace, ID: pr.WorkspaceID})
	}
	cfg.Warm(refs) // one query
	var ages []layers.Rule
	for _, pr := range list.Items {
		rules, limits := s.rulesAt(cfg, config.Ref{Scope: config.ScopeProject, ID: pr.ID})
		for _, r := range rules {
			r.ID, r.Project = pr.ID+"/"+r.ID, pr.ID // a project's rules reach no other's layers
			p.Rules = append(p.Rules, r)
		}
		for k, n := range limits {
			p.Limits = append(p.Limits, layers.Limit{Project: pr.ID, Kind: k, Bytes: n})
		}
		if age := setCachePruneMaxAge.Get(cfg, s.chainProject(pr)); age != p.MaxAge {
			ages = append(ages, layers.Rule{ID: pr.ID + "/age", Project: pr.ID, Hours: int64((age + time.Hour - 1) / time.Hour), Rest: true})
		}
	}
	rules, limits := s.rulesAt(cfg, config.Ref{Scope: config.ScopeInstance})
	p.Rules = append(append(p.Rules, rules...), ages...)
	for k, n := range limits {
		p.Limits = append(p.Limits, layers.Limit{Kind: k, Bytes: n})
	}
	slices.SortFunc(p.Limits, func(a, b layers.Limit) int {
		return cmp.Or(cmp.Compare(a.Project, b.Project), cmp.Compare(a.Kind, b.Kind))
	})
	return p, nil
}

// rulesAt are the rules and limits set at ref itself, not what it inherits.
func (s *Server) rulesAt(cfg *config.Resolver, ref config.Ref) ([]layers.Rule, map[layers.Kind]int64) {
	own := func(key string, v any) {
		chain := config.Instance
		if ref.Scope != config.ScopeInstance {
			chain = config.Chain{{Scope: config.ScopeInstance}, ref}
		}
		r := cfg.Resolve(key, chain)
		if ref.Scope != config.ScopeInstance && (r.Source != config.FromOverride || r.Ref == nil || *r.Ref != ref) {
			return
		}
		raw, _ := json.Marshal(r.Value)
		if err := json.Unmarshal(raw, v); err != nil {
			s.log.Warn("rules for the build cache are not used", "key", key, "err", err)
		}
	}
	var rules []layers.Rule
	limits := map[layers.Kind]int64{}
	own(setLayerRules.Key, &rules)
	own(setLayerLimits.Key, &limits)
	if err := layers.ValidRules(rules); err != nil { // from a file or the environment
		s.log.Warn("cache.rules is not used", "err", err)
		rules = nil
	}
	return rules, limits
}

// cacheOwner is deploy.CacheOwner.
func (s *Server) cacheOwner(ctx context.Context, project, environment, service string) string {
	if project == "" {
		return ""
	}
	preview := false
	if environment != "" {
		_, err := previews.Get(ctx, s.st, environment)
		preview = err == nil
	}
	return string(layers.NewOwner(project, environment, service, preview))
}

// layerBuild is deploy.LayerCache.
func (s *Server) layerBuild(ctx context.Context, project, environment, service string, req *builderv1.BuildRequest) (ended func()) {
	req.CacheOwner = s.cacheOwner(ctx, project, environment, service)
	req.CachePolicy = s.buildkitPolicy(ctx)
	s.layersChanged(ctx, true)
	return func() {
		s.layersChanged(ctx, false)
		s.armSweep()
	}
}

// buildkitPolicy is the part of the rules BuildKit gets, nil when they cannot be read.
func (s *Server) buildkitPolicy(ctx context.Context) *builderv1.CachePolicy {
	p, err := s.layerPolicy(ctx, s.cfg)
	if err != nil {
		s.log.Warn("BuildKit gets no rules for layers", "err", err)
		return nil
	}
	out := &builderv1.CachePolicy{}
	for _, g := range p.GC() {
		out.Rules = append(out.Rules, &builderv1.CacheRule{Filters: g.Filters, KeepSeconds: int64(g.KeepFor / time.Second), All: g.All, MaxUsedBytes: g.MaxUsed, MinFreeBytes: g.MinFree})
	}
	return out
}

// layersChanged tells open pages to look again. Everybody who may read the
// server gets it, so there are no names in it.
func (s *Server) layersChanged(ctx context.Context, building bool) {
	s.layers.mu.Lock()
	s.layers.stale = true
	run := s.layers.run
	s.layers.mu.Unlock()
	body := map[string]any{"building": building}
	if run != nil {
		body["cleanup"] = run
	}
	ctx = context.WithoutCancel(ctx)
	if err := s.bus.Publish(ctx, store.NewEvent(ctx, domain.TopicInstance, eventLayers, "", body)); err != nil {
		s.log.Warn("publish "+eventLayers, "err", err)
	}
}

// ---- who sees what ----

// layerEyes is what one person may see.
type layerEyes struct {
	p        *auth.Principal
	admin    bool
	projects map[string]*domain.Project
	services map[string]string                     // project/resource → name
	only     string                                // one project
	roles    map[string]domain.Roles               // of those who are no admins, by workspace and project
	own      map[string]map[string]deploy.OwnCache // services with a cache of their own, by environment (D481)
}

// ignores reports whether the next builds of the service make a layer again
// that it used: what FROM and COPY made is found by its content, by everybody.
func (e *layerEyes) ignores(l *layers.Layer, u layers.Use) bool {
	return l.IsRun() && u.Key != e.own[u.Owner.Environment()][u.Owner.Service()].Key
}

// may is authz.Can for a project, without a query for each.
func (e *layerEyes) may(a authz.Action, project string) bool {
	if e.admin {
		return true
	}
	pr := e.projects[project]
	return pr != nil && authz.Decide(domain.Roles{Instance: e.p.User.Role, Workspace: e.roles[pr.WorkspaceID].Workspace, Project: e.roles[pr.ID].Project}, e.p, a, authz.ProjectResource(pr))
}

func (s *Server) layerEyes(ctx context.Context, only string) (*layerEyes, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, err
	}
	e := &layerEyes{p: p, admin: authz.Admin(p, authz.Manage), projects: map[string]*domain.Project{}, services: map[string]string{}, only: only, roles: map[string]domain.Roles{}}
	if only != "" {
		pr, err := s.Authz.Project(ctx, p, authz.Read, only)
		if err != nil {
			return nil, err
		}
		e.projects[only] = pr
	}
	if e.own, err = deploy.AllOwnCaches(ctx, s.st); err != nil {
		return nil, err
	}
	f := store.ProjectFilter{UserID: p.User.ID}
	if e.admin {
		f.UserID = ""
	} else {
		ms, err := s.st.ListMemberships(ctx, store.MembershipFilter{UserID: p.User.ID})
		if err != nil {
			return nil, err
		}
		for _, m := range ms {
			r := e.roles[m.ScopeID]
			if m.Scope == domain.MemberOfProject {
				r.Project = domain.ProjectRole(m.Role)
			} else {
				r.Workspace = domain.WorkspaceRole(m.Role)
			}
			e.roles[m.ScopeID] = r
		}
	}
	list, err := s.st.ListProjects(ctx, f, store.Page{Limit: 100_000})
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, pr := range list.Items {
		// What the token may reach; the roles are in the query.
		if authz.Decide(domain.Roles{Instance: domain.InstanceOwner}, p, authz.Read, authz.ProjectResource(pr)) {
			e.projects[pr.ID] = pr
			ids = append(ids, pr.ID)
		}
	}
	if len(ids) == 0 {
		return e, nil
	}
	envs, err := s.st.ListEnvironments(ctx, ids...)
	if err != nil {
		return nil, err
	}
	envIDs := make([]string, len(envs))
	for i, env := range envs {
		envIDs[i] = env.ID
	}
	heads, err := s.st.HeadDocuments(ctx, envIDs)
	if err != nil {
		return nil, err
	}
	for _, env := range envs {
		if h := heads[env.ID]; h != nil && h.Document != nil {
			for id, r := range h.Document.Resources {
				e.services[env.ProjectID+"/"+id] = r.Name
			}
		}
	}
	return e, nil
}

const (
	groupShared = "shared"
	groupOther  = "other"
)

// group is where a layer is shown: its project (its service, when only one
// project is shown), "shared", "other" for what is not this person's to see,
// "" for a layer of another project than the one shown.
func (e *layerEyes) group(l *layers.Layer) string {
	if e.only != "" {
		svc := ""
		for _, u := range l.Owners {
			if u.Owner.Project() != e.only {
				continue
			}
			if svc != "" && svc != u.Owner.Service() {
				return groupShared
			}
			svc = cmp.Or(u.Owner.Service(), groupShared)
		}
		return svc
	}
	first, seen := "", false
	many := false
	for _, u := range l.Owners {
		pr := u.Owner.Project()
		many = many || first != "" && pr != first
		first = pr
		seen = seen || e.projects[pr] != nil
	}
	switch {
	case !seen && !e.admin:
		return groupOther
	case first == "" || many:
		return groupShared
	}
	return first
}

func (e *layerEyes) sees(project string) bool { return e.admin || e.projects[project] != nil }

// ofProject: a project's own rule (layerPolicy), and none of the server that is about one.
func ofProject(r *layers.Rule) bool { return strings.Contains(r.ID, "/") }

func (e *layerEyes) project(id string) string {
	if pr := e.projects[id]; pr != nil {
		return pr.Name
	}
	return "Deleted project"
}

func (e *layerEyes) service(o layers.Owner) string {
	if n := e.services[o.Project()+"/"+o.Service()]; n != "" {
		return n
	}
	if o.Service() == "" {
		return "Dev boxes and functions"
	}
	return "Deleted service"
}

// mayDelete reports whether the person may delete l: everybody whose builds
// get slower by it has to be in their projects. What nobody is known to own is
// the server's.
func (e *layerEyes) mayDelete(l *layers.Layer) bool {
	return e.admin || len(l.Owners) > 0 && !slices.ContainsFunc(l.Owners, func(u layers.Use) bool { return !e.may(authz.Deploy, u.Owner.Project()) })
}

// ---- views ----

// LayerCacheView is one cache: what one BuildKit keeps.
type LayerCacheView struct {
	ID         string `json:"id" doc:"machine:cache"`
	Machine    string `json:"machine" doc:"server, or the id of a node."`
	Name       string `json:"name" doc:"Empty: the machine's shared cache."`
	Running    bool   `json:"running" doc:"False: the layers are as they were at readAt."`
	Outside    bool   `json:"outside" doc:"Somebody else's BuildKit (buildkitAddress): nothing here can be deleted."`
	Busy       bool   `json:"busy" doc:"A build runs on it."`
	ReadAt     string `json:"readAt,omitempty" format:"date-time"`
	Bytes      int64  `json:"bytes"`
	Layers     int    `json:"layers"`
	LimitBytes int64  `json:"limitBytes" doc:"0: none."`
	Problem    string `json:"problem,omitempty"`
}

// LayerUser is a service whose builds use a layer.
type LayerUser struct {
	ProjectID     string `json:"projectId"`
	Project       string `json:"project"`
	EnvironmentID string `json:"environmentId"`
	ServiceID     string `json:"serviceId"`
	Service       string `json:"service"`
	Preview       bool   `json:"preview,omitempty"`
	UsedAt        string `json:"usedAt" format:"date-time"`
	DeploymentID  string `json:"deploymentId,omitempty" doc:"Its last build that used the layer."`
	Ignored       bool   `json:"ignored,omitempty" doc:"Its next builds do not use the layer: its cache was cleared, or it was deployed without."`
}

// Layer is one record of BuildKit's cache.
type Layer struct {
	ID        string      `json:"id"`
	Cache     string      `json:"cache"`
	Kind      layers.Kind `json:"kind" enum:"base,system,deps,folder,app,source,own"`
	Label     string      `json:"label"`
	Command   string      `json:"command"`
	Step      string      `json:"step" doc:"What a rule calls it."`
	Bytes     int64       `json:"bytes"`
	UsedAt    string      `json:"usedAt" format:"date-time" doc:"The last use of it, or of anything on top of it."`
	CreatedAt string      `json:"createdAt" format:"date-time"`
	Busy      bool        `json:"busy,omitempty" doc:"A build uses it now."`
	Never     bool        `json:"never,omitempty" doc:"A rule or a pin keeps it for good."`
	Pinned    bool        `json:"pinned,omitempty" doc:"That is a rule for its own step."`
	Pin       *LayerPin   `json:"pin,omitempty" doc:"Whose pin it is, for keep-cache-step. Absent when the server's rules have it, or a project you cannot see."`
	GoesAt    string      `json:"goesAt,omitempty" format:"date-time" doc:"When its age deletes it, or that of the layer it stands on, if nothing uses it before. Limits of space may delete it earlier."`
	Users     []LayerUser `json:"users" nullable:"false" doc:"The newest use first. Empty: not known."`
	Others    bool        `json:"others,omitempty" doc:"Projects you cannot see use it too."`
	MayDelete bool        `json:"mayDelete" doc:"You may deploy every project that uses it."`
	MayKeep   bool        `json:"mayKeep" doc:"You may pin it for the first of users, or take its pin away."`
}

// LayerPin is the service a pin was made for.
type LayerPin struct {
	ProjectID string `json:"projectId"`
	ServiceID string `json:"serviceId"`
}

func rfc(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

const maxCommand = 4000

func (e *layerEyes) view(c *layerSet, p *layers.Policy, l *layers.Layer, v layers.Verdict) Layer {
	out := Layer{ID: l.ID, Cache: c.id, Kind: l.Kind, Label: clip(layers.Label(l.Kind, l.Description), 200), Command: clip(cmp.Or(l.Command, l.Description), maxCommand), Step: l.Step(),
		Bytes: l.Size, UsedAt: rfc(l.Used), CreatedAt: rfc(l.Created), Busy: l.Busy, Never: v.Never, Pinned: v.Pinned, GoesAt: rfc(v.Goes), Users: []LayerUser{}, MayDelete: e.mayDelete(l)}
	if v.Pinned {
		if r := p.Rules[v.Rule]; ofProject(&r) && e.sees(r.Project) {
			out.Pin = &LayerPin{r.Project, r.Service}
		}
	}
	if c.info.Outside { // none of our rules reaches it
		out.Never, out.Pinned, out.Pin, out.GoesAt = false, false, nil, ""
	}
	for _, u := range l.Owners {
		o := u.Owner
		if !e.sees(o.Project()) {
			out.Others = true
			continue
		}
		dep, _, _ := strings.Cut(u.Build, ".") // a build with limits has a name for each try behind it
		if !strings.HasPrefix(dep, "dep_") {
			dep = ""
		}
		out.Users = append(out.Users, LayerUser{ProjectID: o.Project(), Project: e.project(o.Project()), EnvironmentID: o.Environment(), ServiceID: o.Service(), Service: e.service(o), Preview: o.Preview(), UsedAt: rfc(u.At), DeploymentID: dep, Ignored: e.ignores(l, u)})
	}
	switch {
	case out.Pinned:
		out.MayKeep = out.Pin != nil && out.Pin.ServiceID != "" && e.may(authz.Manage, out.Pin.ProjectID)
	case len(out.Users) > 0:
		out.MayKeep = out.Users[0].ServiceID != "" && e.may(authz.Manage, out.Users[0].ProjectID)
	}
	return out
}

// LayerKindView is what one kind takes.
type LayerKindView struct {
	Kind   layers.Kind `json:"kind" enum:"base,system,deps,folder,app,source,own"`
	Bytes  int64       `json:"bytes"`
	Layers int         `json:"layers"`
}

// LayerAge is the small layers of a group that were last used about then.
type LayerAge struct {
	UsedAt string `json:"usedAt" format:"date-time"`
	Bytes  int64  `json:"bytes"`
	Layers int    `json:"layers"`
}

// LayerGroup is one project's layers, or one service's.
type LayerGroup struct {
	MayDelete bool       `json:"mayDelete" doc:"You may delete the layers that are only its own."`
	ID        string     `json:"id" doc:"The project's id (the service's with projectId), shared, or other: layers of projects you cannot see."`
	Name      string     `json:"name"`
	Bytes     int64      `json:"bytes"`
	Layers    int        `json:"layers"`
	Top       []Layer    `json:"top" nullable:"false" doc:"Its largest layers."`
	Rest      []LayerAge `json:"rest" nullable:"false" doc:"The others, added up by when they were last used."`
}

// LayerMap is everything the cache screen's first page shows.
type LayerMap struct {
	Caches     []LayerCacheView `json:"caches" nullable:"false"`
	Bytes      int64            `json:"bytes" doc:"Every layer once, also those of projects you cannot see."`
	LimitBytes int64            `json:"limitBytes" doc:"What all caches together may take. 0: no limit."`
	Layers     int              `json:"layers"`
	Kinds      []LayerKindView  `json:"kinds" nullable:"false"`
	Groups     []LayerGroup     `json:"groups" nullable:"false" doc:"The largest first, then shared and other."`
	Problem    string           `json:"problem,omitempty" doc:"Why there is nothing, or not everything."`
	Admin      bool             `json:"admin" doc:"You may change the server's rules and delete every layer."`
	NextSweep  string           `json:"nextSweep,omitempty" format:"date-time" doc:"When the rules are applied next."`
	Cleanup    *LayerCleanup    `json:"cleanup,omitempty" doc:"The clean-up that runs, or the last one."`
}

var setLayersTop = config.NewInt("cache.layers.map_layers", 240,
	config.Desc("Layers on the map", "How many layers the cache screen gets one by one, the largest first. The rest is added up."),
	config.Range(20, 5000), config.IsAdvanced())

func (c *layerSet) view(cfg *config.Resolver) LayerCacheView {
	return LayerCacheView{ID: c.id, Machine: c.Machine, Name: c.name, Running: c.info.Running, Outside: c.info.Outside, Busy: c.info.Busy, ReadAt: rfc(layerTime(c.info.ReadMs)),
		Bytes: c.Bytes(), Layers: len(c.Layers), LimitBytes: c.limit(cfg), Problem: c.info.Problem}
}

func (s *Server) layerMap(ctx context.Context, only string) (*LayerMap, error) {
	e, err := s.layerEyes(ctx, only)
	if err != nil {
		return nil, err
	}
	read, err := s.readLayers(ctx, setLayersRefresh.Get(s.cfg, config.Instance))
	if err != nil {
		return nil, err
	}
	out := &LayerMap{Caches: []LayerCacheView{}, Kinds: []LayerKindView{}, Groups: []LayerGroup{}, Problem: read.problem, Admin: e.admin}
	type entry struct {
		c *layerSet
		l *layers.Layer
		v layers.Verdict
		g string
	}
	p, err := s.layerPolicy(ctx, s.cfg)
	if err != nil {
		return nil, err
	}
	whole := int64(setLayersMax.Get(s.cfg, config.Instance)) // of a machine, however many caches it has
	var all []entry
	kinds, groups := map[layers.Kind]*LayerKindView{}, map[string]*LayerGroup{}
	for _, c := range read.caches {
		v := c.view(s.cfg)
		out.Caches = append(out.Caches, v)
		if out.LimitBytes += v.LimitBytes; whole > 0 {
			out.LimitBytes = whole
		}
		verdicts := p.Judge(c.Set)
		for i, l := range c.Layers {
			g := e.group(l)
			if g == "" {
				continue
			}
			out.Bytes, out.Layers = out.Bytes+l.Size, out.Layers+1
			k := kinds[l.Kind]
			if k == nil {
				k = &LayerKindView{Kind: l.Kind}
				kinds[l.Kind] = k
			}
			k.Bytes, k.Layers = k.Bytes+l.Size, k.Layers+1
			if groups[g] == nil {
				groups[g] = &LayerGroup{ID: g, Name: e.groupName(g), MayDelete: g != groupShared && g != groupOther && e.may(authz.Deploy, cmp.Or(e.only, g)), Top: []Layer{}, Rest: []LayerAge{}}
			}
			groups[g].Bytes, groups[g].Layers = groups[g].Bytes+l.Size, groups[g].Layers+1
			all = append(all, entry{c, l, verdicts[i], g})
		}
	}
	for _, k := range layers.Kinds {
		if kinds[k] != nil {
			out.Kinds = append(out.Kinds, *kinds[k])
		}
	}
	slices.SortStableFunc(all, func(a, b entry) int { return cmp.Compare(b.l.Size, a.l.Size) })
	top := setLayersTop.Get(s.cfg, config.Instance)
	rest := map[string]map[int]*LayerAge{}
	for i, x := range all {
		g := groups[x.g]
		// The largest of all, and of every group at least a few: a small project is there too.
		if x.g != groupOther && x.l.Size > 0 && (i < top || len(g.Top) < 3) {
			g.Top = append(g.Top, e.view(x.c, &p, x.l, x.v))
			continue
		}
		age := ageBucket(read.at.Sub(x.l.Used))
		if rest[x.g] == nil {
			rest[x.g] = map[int]*LayerAge{}
		}
		a := rest[x.g][age]
		if a == nil {
			a = &LayerAge{}
			rest[x.g][age] = a
		}
		a.Bytes, a.Layers, a.UsedAt = a.Bytes+x.l.Size, a.Layers+1, max(a.UsedAt, rfc(x.l.Used))
	}
	for id, g := range groups {
		for b := range len(ageBuckets) + 1 {
			if a := rest[id][b]; a != nil {
				g.Rest = append(g.Rest, *a)
			}
		}
		out.Groups = append(out.Groups, *g)
	}
	last := func(g LayerGroup) int { return slices.Index([]string{groupShared, groupOther}, g.ID) }
	slices.SortFunc(out.Groups, func(a, b LayerGroup) int {
		return cmp.Or(cmp.Compare(last(a), last(b)), cmp.Compare(b.Bytes, a.Bytes), cmp.Compare(a.ID, b.ID))
	})
	s.layers.mu.Lock()
	out.NextSweep, out.Cleanup = rfc(s.layers.next), s.layers.run
	s.layers.mu.Unlock()
	return out, nil
}

func (e *layerEyes) groupName(g string) string {
	switch {
	case g == groupShared:
		return "Shared between services"
	case g == groupOther:
		return "Other projects"
	case e.only != "":
		return e.service(layers.NewOwner(e.only, "", g, false))
	}
	return e.project(g)
}

var ageBuckets = []time.Duration{24 * time.Hour, 3 * 24 * time.Hour, 7 * 24 * time.Hour, 14 * 24 * time.Hour, 21 * 24 * time.Hour, 30 * 24 * time.Hour, 45 * 24 * time.Hour, 60 * 24 * time.Hour}

func ageBucket(d time.Duration) int {
	i, _ := slices.BinarySearch(ageBuckets, d)
	return i
}

// ---- operations ----

// LayerPage is one page of layers.
type LayerPage struct {
	Items  []Layer `json:"items" nullable:"false"`
	Total  int     `json:"total"`
	Bytes  int64   `json:"bytes" doc:"All pages together."`
	Next   int     `json:"next,omitempty" doc:"Pass as offset for the next page."`
	Hidden int     `json:"hidden,omitempty" doc:"Layers of projects you cannot see, which are not in the list. Only counted without a filter."`
}

// LayerDetail is one layer with what it stands on and what it is worth.
type LayerDetail struct {
	Layer      Layer   `json:"layer"`
	Share      float64 `json:"share" doc:"Of all layers' bytes, 0..1."`
	Below      []Layer `json:"below" nullable:"false" doc:"What it stands on, the nearest first."`
	Above      int     `json:"above" doc:"Layers that stand on it: they go with it."`
	AboveBytes int64   `json:"aboveBytes"`
	Reused     int     `json:"reused" doc:"How many of builds reused it."`
	Builds     int     `json:"builds" doc:"Recent builds of its services that had this step."`
	SavesMs    int64   `json:"savesMs" doc:"How long the step took when it last ran. 0: not known."`
	Rule       string  `json:"rule,omitempty" doc:"The rule that decides about it."`
	RuleAt     string  `json:"ruleAt,omitempty" doc:"The project whose rule it is; empty: the server's."`
	MayDelete  bool    `json:"mayDelete"`
	WhyNot     string  `json:"whyNot,omitempty" doc:"Why it cannot be deleted, and what to do."`
}

func (s *Server) registerLayers() {
	tags := []string{"Build cache"}
	type mapIn struct {
		ProjectID string `query:"projectId" doc:"Only this project, grouped by service. Empty: all, grouped by project."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-cache-map", Method: http.MethodGet, Path: "/v1/cache/map", Tags: tags,
		Summary: "The layers builds keep, by project",
		Description: "What BuildKit keeps on this server so that builds can reuse it, grouped by project. A layer several projects use, or that nobody is known to have made, is in the group shared. " +
			"Layers of projects you cannot see are only added up, in the group other. Live: cache.changed on the instance topic."},
		func(ctx context.Context, in *mapIn) (*struct{ Body LayerMap }, error) {
			m, err := s.layerMap(ctx, in.ProjectID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body LayerMap }{*m}, nil
		})

	type listLayersIn struct {
		ProjectID string `query:"projectId"`
		ServiceID string `query:"serviceId"`
		Cache     string `query:"cache"`
		Kind      string `query:"kind" enum:"base,system,deps,folder,app,source,own"`
		Search    string `query:"q" doc:"Text in the command."`
		Unused    int64  `query:"unusedHours" minimum:"0" doc:"Only layers nothing used for this long."`
		Sort      string `query:"sort" enum:"bytes,used" default:"bytes" doc:"bytes: the largest first. used: the longest unused first."`
		Offset    int    `query:"offset" minimum:"0"`
		Limit     int    `query:"limit" minimum:"1" maximum:"500" default:"100"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-cache-layers", Method: http.MethodGet, Path: "/v1/cache/layers", Tags: tags,
		Summary: "List layers", Description: "The layers you can see, filtered and in pages."},
		func(ctx context.Context, in *listLayersIn) (*struct{ Body LayerPage }, error) {
			e, err := s.layerEyes(ctx, in.ProjectID)
			if err != nil {
				return nil, s.fail(err)
			}
			read, err := s.readLayers(ctx, setLayersRefresh.Get(s.cfg, config.Instance))
			if err != nil {
				return nil, s.fail(err)
			}
			out := LayerPage{Items: []Layer{}}
			type hit struct {
				c *layerSet
				i int
			}
			var hits []hit
			p, err := s.layerPolicy(ctx, s.cfg)
			if err != nil {
				return nil, s.fail(err)
			}
			// With a filter the number would answer questions about layers nobody may ask about.
			all := in.Cache == "" && in.Kind == "" && in.ServiceID == "" && in.Search == "" && in.Unused == 0
			verdicts := map[*layerSet][]layers.Verdict{}
			q := strings.ToLower(in.Search)
			for _, c := range read.caches {
				if in.Cache != "" && in.Cache != c.id {
					continue
				}
				verdicts[c] = p.Judge(c.Set)
				for i, l := range c.Layers {
					if in.Kind != "" && string(l.Kind) != in.Kind || read.at.Sub(l.Used) < time.Duration(in.Unused)*time.Hour ||
						in.ServiceID != "" && !usedBy(l, in.ServiceID) || q != "" && !strings.Contains(strings.ToLower(l.Description), q) {
						continue
					}
					switch e.group(l) {
					case "":
						continue
					case groupOther:
						if all {
							out.Hidden++
						}
						continue
					}
					out.Bytes += l.Size
					hits = append(hits, hit{c, i})
				}
			}
			slices.SortStableFunc(hits, func(a, b hit) int {
				x, y := a.c.Layers[a.i], b.c.Layers[b.i]
				if in.Sort == "used" {
					return x.Used.Compare(y.Used)
				}
				return cmp.Compare(y.Size, x.Size)
			})
			out.Total = len(hits)
			from := min(in.Offset, len(hits))
			to := min(from+in.Limit, len(hits))
			for _, h := range hits[from:to] {
				out.Items = append(out.Items, e.view(h.c, &p, h.c.Layers[h.i], verdicts[h.c][h.i]))
			}
			if to < len(hits) {
				out.Next = to
			}
			return &struct{ Body LayerPage }{out}, nil
		})

	type layerIn struct {
		Cache string `path:"cache"`
		ID    string `path:"id"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-cache-layer", Method: http.MethodGet, Path: "/v1/cache/layers/{cache}/{id}", Tags: tags,
		Summary: "One layer: who uses it, what it saves, what it stands on"},
		func(ctx context.Context, in *layerIn) (*struct{ Body LayerDetail }, error) {
			d, err := s.layerDetail(ctx, in.Cache, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body LayerDetail }{*d}, nil
		})
	s.registerLayerServices()
	s.registerServiceCache()
	s.registerLayerCleaning()
}

func usedBy(l *layers.Layer, service string) bool {
	return slices.ContainsFunc(l.Owners, func(u layers.Use) bool { return u.Owner.Service() == service })
}

var errLayerGone = problem(http.StatusNotFound, "layer_gone", "This layer is gone", "It was deleted, or a newer build replaced it. Reload the page.")

func (s *Server) layerDetail(ctx context.Context, cache, id string) (*LayerDetail, error) {
	e, err := s.layerEyes(ctx, "")
	if err != nil {
		return nil, err
	}
	read, err := s.readLayers(ctx, setLayersRefresh.Get(s.cfg, config.Instance))
	if err != nil {
		return nil, err
	}
	var c *layerSet
	var total int64
	for _, x := range read.caches {
		total += x.Bytes()
		if x.id == cache {
			c = x
		}
	}
	if c == nil {
		return nil, errLayerGone
	}
	i := slices.IndexFunc(c.Layers, func(l *layers.Layer) bool { return l.ID == id })
	if i < 0 || e.group(c.Layers[i]) == groupOther {
		return nil, errLayerGone
	}
	l := c.Layers[i]
	p, err := s.layerPolicy(ctx, s.cfg)
	if err != nil {
		return nil, err
	}
	verdicts := p.Judge(c.Set)
	out := &LayerDetail{Layer: e.view(c, &p, l, verdicts[i]), Below: []Layer{}, MayDelete: true}
	if total > 0 {
		out.Share = float64(l.Size) / float64(total)
	}
	for _, b := range c.Below(l) {
		if len(out.Below) < 50 {
			out.Below = append(out.Below, e.view(c, &p, b, verdicts[slices.Index(c.Layers, b)]))
		}
	}
	above := c.Above(l)
	for _, a := range above {
		out.Above, out.AboveBytes = out.Above+1, out.AboveBytes+a.Size
	}
	out.Rule, out.RuleAt = e.rule(&p, verdicts[i])
	seen := slices.DeleteFunc(slices.Clone(l.Owners), func(u layers.Use) bool { return !e.sees(u.Owner.Project()) })
	for _, u := range seen {
		for _, st := range s.stepsOf(u.Owner.Project(), u.Owner.Service(), "") {
			cached, ms, had := s.layers.stepIn(st, l.Step())
			if !had {
				continue
			}
			out.Builds++
			if cached {
				out.Reused++
			} else if ms > 0 {
				out.SavesMs = max(out.SavesMs, ms)
			}
		}
		if out.Builds > 0 && seen[0].Owner == u.Owner { // the service that used it last says most
			break
		}
	}
	switch stays := slices.ContainsFunc(append(above, l), func(x *layers.Layer) bool { return !e.mayDelete(x) }); {
	case c.info.Outside:
		out.MayDelete, out.WhyNot = false, "This BuildKit is not Kild's (buildkitAddress). Delete it where that runs: buildctl prune."
		out.Rule, out.RuleAt = "Its BuildKit's own rules decide", ""
	case stays:
		out.MayDelete, out.WhyNot = false, "Builds of projects you may not deploy use it too. Ask an admin of this server."
	case l.Busy:
		out.MayDelete, out.WhyNot = false, "A build uses it right now. Try again when it has ended."
	case verdicts[i].Never:
		out.MayDelete, out.WhyNot = false, "A rule keeps it for good. Unpin it, or change the rule, first."
	}
	return out, nil
}

// rule is a sentence for the rule that decides about a layer.
func (e *layerEyes) rule(p *layers.Policy, v layers.Verdict) (text, project string) {
	if v.Rule < 0 {
		if p.MaxAge == 0 {
			return "Kept until the space is needed", ""
		}
		return "Everything else: " + forHours(int64(p.MaxAge/time.Hour)), ""
	}
	r := p.Rules[v.Rule]
	if ofProject(&r) {
		if project = r.Project; !e.sees(project) {
			return "A rule of another project", ""
		}
	}
	switch {
	case r.Rest && r.Hours > 0:
		return "Everything else: " + forHours(r.Hours), project
	case r.Never && r.Step != "":
		return "Pinned", project
	case r.Never:
		return "Never deleted", project
	case r.Hours == 0:
		return "Kept until the space is needed", project
	}
	return "Kept " + forHours(r.Hours), project
}

func forHours(h int64) string {
	switch {
	case h == 1:
		return "for 1 hour after the last use"
	case h < 48:
		return fmt.Sprintf("for %d hours after the last use", h)
	}
	return fmt.Sprintf("for %d days after the last use", h/24)
}

// stepsOf are the builds of a service, the newest first. arch "" is any.
func (s *Server) stepsOf(project, service, arch string) []deploy.BuildStats {
	s.cache.statsMu.Lock()
	defer s.cache.statsMu.Unlock()
	var out []deploy.BuildStats
	for _, b := range slices.Backward(s.cache.stats) {
		if b.ProjectID == project && b.ResourceID == service && len(b.StepList) > 0 && (arch == "" || b.Architecture == arch) {
			out = append(out, b)
		}
	}
	return out
}

// stepIn finds what became of a layer's step in a build.
func (c *layerState) stepIn(b deploy.BuildStats, step string) (cached bool, ms int64, had bool) {
	for _, x := range b.StepList {
		if st := c.step(x.Name); st.Command == step || slices.Contains(st.Folders, step) {
			return x.Cached, x.Ms, true
		}
	}
	return false, 0, false
}
