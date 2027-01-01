package api

// Deleting layers, once with a preview (D395) and by the rules.

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/layers"
	"github.com/lu2000luk/kild/core/store"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

var setLayerPlanTTL = config.NewDuration("cache.layers.preview_ttl", 15*time.Minute,
	config.Desc("Clean-up preview valid for", "How long after a preview the clean-up can still be started. It deletes at most what the preview showed."),
	config.UnitOf("ms"), config.Range(10_000, 24*3_600_000), config.IsAdvanced())

// confirmAll is what has to be typed before every layer goes.
const confirmAll = "delete everything"

// LayerCleanup is a clean-up that runs, or the last one.
type LayerCleanup struct {
	Running    bool   `json:"running"`
	Rules      bool   `json:"rules" doc:"The rules did it, and no person."`
	Layers     int    `json:"layers" doc:"To delete."`
	Done       int    `json:"done"`
	Deleted    int    `json:"deleted"`
	FreedBytes int64  `json:"freedBytes"`
	EndedAt    string `json:"endedAt,omitempty" format:"date-time"`
	Error      string `json:"error,omitempty"`
}

// layerPlan is a preview that can be carried out.
type layerPlan struct {
	by      string
	at      time.Time
	confirm bool
	picks   []layerPick
	only    *layers.Owner // to clear the cache of this service (ops_service_cache.go)
}

type layerPick struct {
	cache string
	id    string
	used  time.Time
}

// LayerSelection says which layers a clean-up is about.
type LayerSelection struct {
	Layers      []LayerRef       `json:"layers,omitempty" maxItems:"5000" doc:"These, with all that stands on them. The rest is then ignored."`
	UnusedHours *int64           `json:"unusedHours,omitempty" minimum:"0" doc:"Everything nothing used for this long. 0: everything."`
	Kinds       map[string]int64 `json:"kinds,omitempty" doc:"The same by kind, instead of unusedHours for it: {\"deps\": 1440}. -1: keep."`
	ProjectID   string           `json:"projectId,omitempty" doc:"Only layers of this project. Those other projects use too stay."`
	ServiceID   string           `json:"serviceId,omitempty" doc:"Only layers of this service. Those other services use too stay."`
	Cache       string           `json:"cache,omitempty"`

	only *layers.Owner // everything this service alone used, rules or not: it ignores the rest from then on
}

// LayerRef names a layer.
type LayerRef struct {
	Cache string `json:"cache"`
	ID    string `json:"id"`
}

// LayerSlower is a service whose next build does more.
type LayerSlower struct {
	ProjectID string `json:"projectId"`
	Project   string `json:"project"`
	ServiceID string `json:"serviceId"`
	Service   string `json:"service"`
	Ms        int64  `json:"ms" doc:"How long the steps that have to run again took last time."`
}

// LayerStays is why some layers stay.
type LayerStays struct {
	Why    string `json:"why" enum:"busy,rule,below,shared,rights,outside" doc:"shared: other services, or other projects, use them too."`
	Layers int    `json:"layers"`
	Bytes  int64  `json:"bytes"`
	Label  string `json:"label" doc:"One of them."`
}

// LayerPreview is what a clean-up would do.
type LayerPreview struct {
	Token   string        `json:"token,omitempty" doc:"Start it with this. Empty when there is nothing to delete."`
	Until   string        `json:"until,omitempty" format:"date-time"`
	Layers  int           `json:"layers"`
	Bytes   int64         `json:"bytes" doc:"What it frees."`
	Total   int           `json:"total" doc:"Layers there are."`
	Left    int64         `json:"leftBytes" doc:"What stays."`
	Items   []Layer       `json:"items" nullable:"false" doc:"The largest that go."`
	Stays   []LayerStays  `json:"stays" nullable:"false" doc:"Layers that were asked for and stay, by reason."`
	Slower  []LayerSlower `json:"slower" nullable:"false" doc:"The services this slows down most, once."`
	Confirm string        `json:"confirm,omitempty" doc:"No layer stays but those a rule or a build holds: send this text as confirm."`
}

func (sel *LayerSelection) check() error {
	for k, h := range sel.Kinds {
		if !layers.Kind(k).Valid() {
			return fmt.Errorf("%w: %q is not a kind of layer. Use base, system, deps, folder, app or source", store.ErrInvalid, k)
		}
		if h < -1 {
			return fmt.Errorf("%w: kinds.%s is hours, or -1 to keep them", store.ErrInvalid, k)
		}
	}
	if len(sel.Layers) == 0 && sel.UnusedHours == nil && len(sel.Kinds) == 0 {
		return fmt.Errorf("%w: say what to delete: layers, unusedHours or kinds", store.ErrInvalid)
	}
	return nil
}

func (s *Server) previewCleanup(ctx context.Context, sel LayerSelection) (*LayerPreview, error) {
	if err := sel.check(); err != nil {
		return nil, err
	}
	e, err := s.layerEyes(ctx, sel.ProjectID)
	if err != nil {
		return nil, err
	}
	read, err := s.readLayers(ctx, setLayersRefresh.Get(s.cfg, config.Instance))
	if err != nil {
		return nil, err
	}
	picked := map[LayerRef]bool{}
	for _, r := range sel.Layers {
		picked[r] = true
	}
	fits := func(c *layerSet, l *layers.Layer) bool {
		if len(picked) > 0 {
			return picked[LayerRef{c.id, l.ID}]
		}
		if sel.Cache != "" && sel.Cache != c.id || e.group(l) == "" || sel.ServiceID != "" && !usedBy(l, sel.ServiceID) {
			return false
		}
		h, ok := sel.Kinds[string(l.Kind)]
		if !ok {
			if sel.UnusedHours == nil {
				return false
			}
			h = *sel.UnusedHours
		}
		return h >= 0 && read.at.Sub(l.Used) >= time.Duration(h)*time.Hour
	}
	// Clearing one service must not slow down another.
	shared := func(l *layers.Layer) bool {
		if sel.only != nil {
			return !onlyOf(l, *sel.only)
		}
		return len(picked) == 0 && slices.ContainsFunc(l.Owners, func(u layers.Use) bool {
			return sel.ProjectID != "" && u.Owner.Project() != sel.ProjectID || sel.ServiceID != "" && u.Owner.Service() != sel.ServiceID
		})
	}
	want := func(c *layerSet, l *layers.Layer) bool { return fits(c, l) && !shared(l) }
	p, err := s.layerPolicy(ctx, s.cfg)
	if err != nil {
		return nil, err
	}
	rules := p
	if sel.only != nil { // a pin keeps a step. Its layer is of no use any more, and the next build makes a new one
		rules = layers.Policy{}
	}
	out := &LayerPreview{Items: []Layer{}, Stays: []LayerStays{}, Slower: []LayerSlower{}}
	plan := &layerPlan{by: e.p.User.ID, at: time.Now(), only: sel.only}
	stays := map[string]*LayerStays{}
	stay := func(why string, l *layers.Layer) {
		if e.group(l) == groupOther { // others' layers are not even counted
			return
		}
		if stays[why] == nil {
			stays[why] = &LayerStays{Why: why, Label: clip(layers.Label(l.Kind, l.Description), 200)}
		}
		stays[why].Layers, stays[why].Bytes = stays[why].Layers+1, stays[why].Bytes+l.Size
	}
	var goes []Layer
	slower := map[layers.Owner]int64{}
	everything := true
	for _, c := range read.caches {
		for _, l := range c.Layers {
			if e.group(l) != "" {
				out.Total, out.Left = out.Total+1, out.Left+l.Size
			}
		}
		if c.info.Outside {
			for _, l := range c.Layers {
				if fits(c, l) {
					stay("outside", l)
				}
			}
			continue
		}
		pl := c.Plan(&rules, len(picked) > 0, func(l *layers.Layer) bool { return want(c, l) })
		if barred := e.barred(c.Set, pl.Go); len(barred) > 0 {
			pl.Go = slices.DeleteFunc(pl.Go, func(l *layers.Layer) bool {
				if barred[l] {
					stay("rights", l)
				}
				return barred[l]
			})
		}
		for _, l := range c.Layers {
			if fits(c, l) && shared(l) {
				stay("shared", l)
			}
		}
		everything = everything && nothingLeft(c.Set, &p, pl.Go)
		for _, x := range pl.Stay {
			stay(x.Why, x.Layer)
		}
		latest := latestBuilds(c.Set)
		for _, l := range pl.Go {
			out.Layers, out.Bytes = out.Layers+1, out.Bytes+l.Size
			plan.picks = append(plan.picks, layerPick{c.id, l.ID, l.Used})
			goes = append(goes, e.view(c, &p, l, layers.Verdict{Rule: -1}))
			for _, u := range l.Owners {
				if latest[u.Owner] == u.Build { // an older one's layer is of no use to the next build
					slower[u.Owner] += s.stepTook(u.Owner, l.Step())
				}
			}
		}
	}
	out.Left -= out.Bytes
	slices.SortStableFunc(goes, func(a, b Layer) int { return cmp.Compare(b.Bytes, a.Bytes) })
	out.Items = append(out.Items, goes[:min(len(goes), 50)]...)
	for _, why := range []string{layers.StayBusy, layers.StayRule, layers.StayBelow, "shared", "rights", "outside"} {
		if stays[why] != nil {
			out.Stays = append(out.Stays, *stays[why])
		}
	}
	out.Slower = e.slower(slower)
	if out.Layers == 0 && sel.only == nil {
		return out, nil
	}
	if everything && sel.only == nil {
		plan.confirm, out.Confirm = true, confirmAll
	}
	out.Token, out.Until = domain.NewID("clean"), rfc(plan.at.Add(setLayerPlanTTL.Get(s.cfg, config.Instance)))
	c := &s.layers
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.plans == nil {
		c.plans = map[string]*layerPlan{}
	}
	// Dragging the line makes one after the other: a person's last few are enough.
	var mine []string
	for t, x := range c.plans {
		if time.Since(x.at) > setLayerPlanTTL.Get(s.cfg, config.Instance) {
			delete(c.plans, t)
		} else if x.by == plan.by {
			mine = append(mine, t)
		}
	}
	slices.Sort(mine) // ids sort by time
	for _, t := range mine[:max(0, len(mine)-9)] {
		delete(c.plans, t)
	}
	c.plans[out.Token] = plan
	return out, nil
}

// barred are layers the person may not delete, with all they stand on.
func (e *layerEyes) barred(set *layers.Set, ls []*layers.Layer) map[*layers.Layer]bool {
	out := map[*layers.Layer]bool{}
	for _, l := range ls {
		if !out[l] && !e.mayDelete(l) {
			out[l] = true
			for _, b := range set.Below(l) {
				out[b] = true
			}
		}
	}
	return out
}

// nothingLeft reports whether deleting gone leaves no layer but those that
// cannot go: a pin or a running build does not make it a small clean-up.
func nothingLeft(set *layers.Set, p *layers.Policy, gone []*layers.Layer) bool {
	goes := make(map[*layers.Layer]bool, len(gone))
	for _, l := range gone {
		goes[l] = true
	}
	held := set.Held(p.Judge(set))
	for i, l := range set.Layers {
		if !goes[l] && !held[i] && l.Kind != layers.Own { // BuildKit's own records are of no use to a build
			return false
		}
	}
	return true
}

// latestBuilds is the last build of each owner that left something here.
func latestBuilds(set *layers.Set) map[layers.Owner]string {
	at, out := map[layers.Owner]time.Time{}, map[layers.Owner]string{}
	for _, l := range set.Layers {
		for _, u := range l.Owners {
			if out[u.Owner] == "" || u.At.After(at[u.Owner]) {
				at[u.Owner], out[u.Owner] = u.At, u.Build
			}
		}
	}
	return out
}

// stepTook is how long a step of a service took when it last ran, 0 when that is not known.
func (s *Server) stepTook(o layers.Owner, step string) int64 {
	for _, b := range s.stepsOf(o.Project(), o.Service(), "") {
		if cached, ms, had := s.layers.stepIn(b, step); had && !cached {
			return ms
		}
	}
	return 0
}

func (e *layerEyes) slower(by map[layers.Owner]int64) []LayerSlower {
	sum := map[[2]string]*LayerSlower{}
	for o, ms := range by {
		if ms < 1000 || e.projects[o.Project()] == nil || o.Preview() {
			continue
		}
		k := [2]string{o.Project(), o.Service()}
		if sum[k] == nil {
			sum[k] = &LayerSlower{ProjectID: o.Project(), Project: e.project(o.Project()), ServiceID: o.Service(), Service: e.service(o)}
		}
		sum[k].Ms = max(sum[k].Ms, ms) // of its environments the slowest
	}
	out := []LayerSlower{}
	for _, x := range sum {
		out = append(out, *x)
	}
	slices.SortFunc(out, func(a, b LayerSlower) int {
		return cmp.Or(cmp.Compare(b.Ms, a.Ms), cmp.Compare(a.ServiceID, b.ServiceID))
	})
	return out[:min(len(out), 5)]
}

// LayerFreed is what a clean-up did.
type LayerFreed struct {
	Deleted    int      `json:"deleted"`
	FreedBytes int64    `json:"freedBytes"`
	Kept       int      `json:"kept" doc:"Layers of the preview that stayed after all: a build used them meanwhile, or something new stands on them."`
	Errors     []string `json:"errors,omitempty"`
}

var errCleaning = problem(http.StatusConflict, "cleanup_running", "A clean-up is already running", "Wait until it has ended, then look at the preview again.")

// onlyOf: nobody but this service used the layer, for itself or as a preview.
func onlyOf(l *layers.Layer, who layers.Owner) bool {
	return l.OnlyOf(func(o layers.Owner) bool {
		return o.Project() == who.Project() && o.Environment() == who.Environment() && o.Service() == who.Service()
	})
}

// planOf is the preview of a token. only: it has to be one for that service.
func (s *Server) planOf(token, user string, only *layers.Owner) (*layerPlan, error) {
	s.layers.mu.Lock()
	defer s.layers.mu.Unlock()
	plan := s.layers.plans[token]
	if plan == nil || plan.by != user || time.Since(plan.at) > setLayerPlanTTL.Get(s.cfg, config.Instance) {
		return nil, problem(http.StatusGone, "preview_gone", "This preview is too old", "Make a new one and start from that. How long one is good for is cache.layers.preview_ttl.")
	}
	if only == nil && plan.only != nil || only != nil && (plan.only == nil || *plan.only != *only) {
		return nil, fmt.Errorf("%w: this preview is for something else. Ask for one where you want to delete", store.ErrInvalid)
	}
	return plan, nil
}

// runCleanup deletes what a preview showed. only is set by clearService, which
// has the service ignore the rest first.
func (s *Server) runCleanup(ctx context.Context, token, confirm string, only *layers.Owner) (*LayerFreed, error) {
	e, err := s.layerEyes(ctx, "")
	if err != nil {
		return nil, err
	}
	c := &s.layers
	plan, err := s.planOf(token, e.p.User.ID, only)
	if err != nil {
		return nil, err
	}
	if plan.confirm && strings.TrimSpace(confirm) != confirmAll {
		return nil, problem(http.StatusUnprocessableEntity, "confirm_mismatch", "This deletes every layer", fmt.Sprintf("The next build of every service starts from nothing. Type %q to go on.", confirmAll))
	}
	if !c.clean.TryLock() {
		return nil, errCleaning
	}
	defer c.clean.Unlock()
	ctx = context.WithoutCancel(ctx) // a closed page does not stop half way
	read, unread, err := s.freshLayers(ctx)
	if err != nil {
		return nil, err
	}
	pol, err := s.layerPolicy(ctx, s.cfg)
	if err != nil {
		return nil, err
	}
	if plan.only != nil {
		pol = layers.Policy{}
	}
	c.mu.Lock()
	delete(c.plans, token)
	c.mu.Unlock()
	// A build may have used a layer since the preview, or a rule for it was made.
	seen := map[LayerRef]time.Time{}
	for _, x := range plan.picks {
		seen[LayerRef{x.cache, x.id}] = x.used
	}
	jobs := map[*layerSet][]*layers.Layer{}
	n := 0
	for _, set := range read.caches {
		pl := set.Plan(&pol, false, func(l *layers.Layer) bool {
			used, ok := seen[LayerRef{set.id, l.ID}]
			return ok && !l.Used.After(used) && (plan.only == nil || onlyOf(l, *plan.only))
		})
		// The person's rights, or whose the layers are, may have changed too.
		if barred := e.barred(set.Set, pl.Go); len(barred) > 0 {
			pl.Go = slices.DeleteFunc(pl.Go, func(l *layers.Layer) bool { return barred[l] })
		}
		if len(pl.Go) > 0 {
			jobs[set] = pl.Go
			n += len(pl.Go)
		}
	}
	run := s.deleteLayers(ctx, read.caches, jobs, false)
	out := &LayerFreed{Deleted: run.Deleted, FreedBytes: run.FreedBytes, Kept: len(plan.picks) - run.Deleted, Errors: unread}
	if run.Error != "" {
		out.Errors = append(out.Errors, run.Error)
	}
	s.auditQuiet(ctx, audit.Entry{Action: "cache.cleaned", TargetKind: "build_cache", TargetName: fmt.Sprintf("%d layers", run.Deleted), Meta: map[string]any{"freedBytes": run.FreedBytes, "asked": n}})
	return out, nil
}

// deleteLayers deletes and tells how far it is. The caller holds clean.
func (s *Server) deleteLayers(ctx context.Context, order []*layerSet, jobs map[*layerSet][]*layers.Layer, rules bool) LayerCleanup {
	run := LayerCleanup{Running: true, Rules: rules}
	for _, ls := range jobs {
		run.Layers += len(ls)
	}
	tell := func() {
		now := run
		s.layers.mu.Lock()
		s.layers.run = &now
		s.layers.mu.Unlock()
		s.layersChanged(ctx, false)
	}
	var failed []string
	policy, part := s.buildkitPolicy(ctx), setLayersPart.Get(s.cfg, config.Instance)
	tell()
	for _, set := range order {
		var err error
		for part := range slices.Chunk(jobs[set], part) {
			if err == nil {
				ids := make([]string, len(part))
				for i, l := range part {
					ids[i] = l.ID
				}
				var res *connect.Response[builderv1.PruneCacheResponse]
				_, cache, _ := strings.Cut(set.id, ":")
				limited, cancel := context.WithTimeout(ctx, setLayersTimeout.Get(s.cfg, config.Instance))
				res, err = set.b.PruneCache(limited, connect.NewRequest(&builderv1.PruneCacheRequest{Cache: cache, Ids: ids, Policy: policy}))
				if cancel(); err == nil {
					run.Deleted, run.FreedBytes = run.Deleted+len(res.Msg.Deleted), run.FreedBytes+res.Msg.FreedBytes
				}
			}
			if err != nil {
				failed = append(failed, cacheErr(err))
				break
			}
			run.Done += len(part)
			tell()
		}
	}
	run.Running, run.EndedAt, run.Error = false, rfc(time.Now()), strings.Join(failed, ". ")
	tell()
	return run
}

// ---- the rules at work ----

// armSweep applies the rules cache.layers.sweep_delay from now. One that is due
// already stays when it is: a server that always builds would never get there.
func (s *Server) armSweep() {
	c := &s.layers
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx == nil || c.armed { // nil: not started, or a test
		return
	}
	c.armed = true
	time.AfterFunc(setLayersSweepDelay.Get(s.cfg, config.Instance), func() {
		c.mu.Lock()
		c.armed = false
		c.mu.Unlock()
		if !s.sweepLayers(c.ctx, false) && c.ctx.Err() == nil {
			s.armSweep()
		}
		s.sweepImages(c.ctx, int64(setImagesMax.Get(s.cfg, config.Instance)), false)
	})
}

// sweepLayers deletes what the rules say, and reports whether every cache had
// its turn. One that a build uses waits; busy takes the shared one all the
// same, as BuildKit keeps what is in use, so that rules hold on a server that
// always builds.
func (s *Server) sweepLayers(ctx context.Context, busy bool) (all bool) {
	if !s.layers.clean.TryLock() {
		return false
	}
	defer s.layers.clean.Unlock()
	read, unread, err := s.freshLayers(ctx)
	var p layers.Policy
	if err == nil {
		p, err = s.layerPolicy(ctx, s.cfg)
	}
	if err != nil {
		s.log.Warn("the rules for layers were not applied", "err", err)
		return true // the next build, or the next run on the clock, tries again
	}
	for _, w := range unread {
		s.log.Warn("the rules for layers were not applied to a cache", "err", w)
	}
	all = true
	var caches []*layerSet
	var sets []*layers.Set
	for _, c := range read.caches {
		if c.info.Outside {
			continue
		}
		set := *c.Set
		if set.Locked = c.info.Busy && (!busy || c.name != ""); set.Locked {
			all = false
		}
		caches, sets = append(caches, c), append(sets, &set)
	}
	jobs := map[*layerSet][]*layers.Layer{}
	for i, gone := range layers.Sweep(&p, sets, time.Now()) {
		if len(gone) > 0 {
			jobs[caches[i]] = gone
		}
	}
	if len(jobs) == 0 {
		return all
	}
	run := s.deleteLayers(ctx, caches, jobs, true)
	s.log.Info("applied the rules for layers", "deleted", run.Deleted, "freed_bytes", run.FreedBytes, "err", run.Error)
	return all
}

// ---- the rules as people see them ----

// LayerRulesView is what the Rules page shows.
type LayerRulesView struct {
	Rules         []layers.Rule    `json:"rules" nullable:"false" doc:"In order: the first that fits a layer counts."`
	Limits        map[string]int64 `json:"limits" doc:"Bytes by kind, on each machine."`
	MaxAgeMs      int64            `json:"maxAgeMs" doc:"cache.prune.max_age: how long everything else is kept. 0: no matter how long."`
	MaxAgeOwn     bool             `json:"maxAgeOwn" doc:"It is set here. False: a project has the server's."`
	MaxBytes      int64            `json:"maxBytes" doc:"cache.layers.max_bytes: all layers of a machine. 0: the builder's own limit."`
	BuilderBytes  int64            `json:"builderBytes" doc:"The builder's own limit (daemonKeepStorageMB)."`
	ImagesMax     int64            `json:"imagesMaxBytes" doc:"cache.images.max_bytes: the pulled images of each machine. 0: no limit."`
	SavedMaxBytes int64            `json:"savedMaxBytes" doc:"cache.prune.max_bytes: saved build caches of a project."`
	Editable      bool             `json:"editable"`
	Locked        string           `json:"locked,omitempty" doc:"Where the rules are set when not here: a file or an environment variable."`
	NextSweep     string           `json:"nextSweep,omitempty" format:"date-time"`
}

func rulesRef(project string) config.Ref {
	if project == "" {
		return config.Ref{Scope: config.ScopeInstance}
	}
	return config.Ref{Scope: config.ScopeProject, ID: project}
}

func (s *Server) rulesView(ctx context.Context, project string) (*LayerRulesView, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, err
	}
	ref, chain := rulesRef(project), config.Instance
	target := authz.Resource{Kind: authz.KindInstance}
	if project != "" {
		pr, err := s.Authz.Project(ctx, p, authz.Read, project)
		if err != nil {
			return nil, err
		}
		target, chain = authz.ProjectResource(pr), s.chainProject(pr)
	}
	may, err := s.Authz.Can(ctx, p, authz.Manage, target)
	if err != nil {
		return nil, err
	}
	rules, limits := s.rulesAt(s.cfg, ref)
	if rules == nil {
		rules = []layers.Rule{}
	}
	out := &LayerRulesView{Rules: rules, Limits: map[string]int64{}, MaxAgeMs: setCachePruneMaxAge.Get(s.cfg, chain).Milliseconds(),
		MaxBytes: int64(setLayersMax.Get(s.cfg, config.Instance)), ImagesMax: int64(setImagesMax.Get(s.cfg, config.Instance)), SavedMaxBytes: int64(setCachePruneMaxBytes.Get(s.cfg, chain)), Editable: may}
	for k, n := range limits {
		out.Limits[string(k)] = n
	}
	at := s.cfg.Resolve(setCachePruneMaxAge.Key, chain)
	out.MaxAgeOwn = project == "" || at.Ref != nil && *at.Ref == ref
	if project == "" {
		out.Locked = cmp.Or(s.cfg.Resolve(setLayerRules.Key, config.Instance).Locked, s.cfg.Resolve(setLayerLimits.Key, config.Instance).Locked)
		if !authz.Admin(p, authz.Manage) { // a rule may name a project
			out.Rules = slices.DeleteFunc(slices.Clone(out.Rules), func(r layers.Rule) bool { return r.Project != "" || r.Service != "" })
		}
	}
	out.Editable = may && out.Locked == ""
	read, err := s.readLayers(ctx, time.Hour)
	if err != nil {
		return nil, err
	}
	for _, c := range read.caches {
		out.BuilderBytes = max(out.BuilderBytes, c.info.LimitBytes)
	}
	s.layers.mu.Lock()
	out.NextSweep = rfc(s.layers.next)
	s.layers.mu.Unlock()
	return out, nil
}

// LayerRulesEffect is what rules delete the next time they are applied.
type LayerRulesEffect struct {
	Layers  int     `json:"layers"`
	Bytes   int64   `json:"bytes"`
	Items   []Layer `json:"items" nullable:"false" doc:"The largest of them that you can see."`
	Images  int     `json:"images" doc:"Pulled images that go, on all machines."`
	Pulled  int64   `json:"imageBytes" doc:"Their sizes."`
	Confirm string  `json:"confirm,omitempty" doc:"They delete every layer but those a pin or a build holds: send this text as confirm to save them."`
}

// LayerRulesChange is a change of rules, to try or to save.
type LayerRulesChange struct {
	ProjectID string `json:"projectId,omitempty" doc:"The project's rules. Empty: the server's."`
	// Absent parts stay as they are.
	Rules    *[]layers.Rule    `json:"rules,omitempty"`
	Limits   *map[string]int64 `json:"limits,omitempty"`
	MaxAgeMs *int64            `json:"maxAgeMs,omitempty" minimum:"0" doc:"cache.prune.max_age"`
	MaxBytes *int64            `json:"maxBytes,omitempty" minimum:"0" doc:"cache.layers.max_bytes, only for the server."`
	Images   *int64            `json:"imagesMaxBytes,omitempty" minimum:"0" doc:"cache.images.max_bytes, only for the server."`
	Confirm  string            `json:"confirm,omitempty" doc:"Needed to save rules that delete every layer: the preview says what to send."`
}

// changes are the settings a change writes.
func (b *LayerRulesChange) changes() (map[string]any, error) {
	out := map[string]any{}
	if b.Rules != nil {
		rules := slices.Clone(*b.Rules)
		for i := range rules {
			if b.ProjectID != "" {
				if p := rules[i].Project; p != "" && p != b.ProjectID {
					return nil, fmt.Errorf("%w: rule %d is a project's rule and names another project", store.ErrInvalid, i+1)
				}
				rules[i].Project = ""
			}
		}
		if err := layers.ValidRules(rules); err != nil {
			return nil, fmt.Errorf("%w: %v", store.ErrInvalid, err)
		}
		out[setLayerRules.Key] = rules
	}
	if b.Limits != nil {
		raw, _ := json.Marshal(*b.Limits)
		if _, err := layers.ParseLimits(string(raw)); err != nil {
			return nil, fmt.Errorf("%w: %v", store.ErrInvalid, err)
		}
		out[setLayerLimits.Key] = *b.Limits
	}
	if b.MaxAgeMs != nil {
		out[setCachePruneMaxAge.Key] = *b.MaxAgeMs
	}
	if b.MaxBytes != nil {
		if b.ProjectID != "" {
			return nil, fmt.Errorf("%w: maxBytes is for the whole server. For a project set limits", store.ErrInvalid)
		}
		out[setLayersMax.Key] = *b.MaxBytes
	}
	if b.Images != nil {
		if b.ProjectID != "" {
			return nil, fmt.Errorf("%w: imagesMaxBytes is for the whole server: pulled images belong to no project", store.ErrInvalid)
		}
		out[setImagesMax.Key] = *b.Images
	}
	for k, v := range out {
		def, _ := config.Lookup(k)
		if _, err := def.Normalize(toJSONValue(v)); err != nil {
			return nil, fmt.Errorf("%w: %v", store.ErrInvalid, err)
		}
	}
	return out, nil
}

func toJSONValue(v any) any {
	raw, _ := json.Marshal(v)
	return json.RawMessage(raw)
}

// manageRules checks that the caller may change the rules of a project, or of the server.
func (s *Server) manageRules(ctx context.Context, project string) error {
	if project == "" {
		return s.mirrorAdmin(ctx)
	}
	p, err := me(ctx)
	if err != nil {
		return err
	}
	_, err = s.Authz.Project(ctx, p, authz.Manage, project)
	return err
}

func (s *Server) rulesEffect(ctx context.Context, b *LayerRulesChange) (*LayerRulesEffect, error) {
	changes, err := b.changes()
	if err != nil {
		return nil, err
	}
	cfg := s.cfg
	for k, v := range changes {
		if cfg, err = cfg.With(rulesRef(b.ProjectID), k, toJSONValue(v)); err != nil {
			return nil, fmt.Errorf("%w: %v", store.ErrInvalid, err)
		}
	}
	e, err := s.layerEyes(ctx, "")
	if err != nil {
		return nil, err
	}
	read, err := s.readLayers(ctx, setLayersRefresh.Get(s.cfg, config.Instance))
	if err != nil {
		return nil, err
	}
	p, err := s.layerPolicy(ctx, cfg)
	if err != nil {
		return nil, err
	}
	before, err := s.layerPolicy(ctx, s.cfg)
	if err != nil {
		return nil, err
	}
	out := &LayerRulesEffect{Items: []Layer{}}
	everything, more := true, false
	caches := slices.DeleteFunc(slices.Clone(read.caches), func(c *layerSet) bool { return c.info.Outside })
	sets, now := (&layerRead{caches: caches}).sets(), time.Now()
	gone, due := layers.Sweep(&p, sets, now), layers.Sweep(&before, sets, now)
	for n, c := range caches {
		everything = everything && nothingLeft(c.Set, &p, gone[n])
		// What goes anyway is not this change's doing: a pin never needs the words.
		anyway := make(map[*layers.Layer]bool, len(due[n]))
		for _, l := range due[n] {
			anyway[l] = true
		}
		more = more || slices.ContainsFunc(gone[n], func(l *layers.Layer) bool { return !anyway[l] })
		verdicts := p.Judge(c.Set)
		at := map[*layers.Layer]int{}
		for i, l := range c.Layers {
			at[l] = i
		}
		for _, l := range gone[n] {
			g := e.group(l)
			if b.ProjectID != "" && !slices.ContainsFunc(l.Owners, func(u layers.Use) bool { return u.Owner.Project() == b.ProjectID }) {
				continue
			}
			out.Layers, out.Bytes = out.Layers+1, out.Bytes+l.Size
			if g != groupOther {
				out.Items = append(out.Items, e.view(c, &p, l, verdicts[at[l]]))
			}
		}
	}
	if everything && more && out.Layers > 0 {
		out.Confirm = confirmAll
	}
	if b.ProjectID == "" {
		out.Images, out.Pulled = s.sweepImages(ctx, int64(setImagesMax.Get(cfg, config.Instance)), true)
	}
	slices.SortStableFunc(out.Items, func(a, b Layer) int { return cmp.Compare(b.Bytes, a.Bytes) })
	out.Items = out.Items[:min(len(out.Items), 50)]
	return out, nil
}

func (s *Server) saveRules(ctx context.Context, b *LayerRulesChange) error {
	s.layers.edit.Lock()
	defer s.layers.edit.Unlock()
	return s.writeRules(ctx, b)
}

// writeRules is saveRules for a caller that holds edit.
func (s *Server) writeRules(ctx context.Context, b *LayerRulesChange) error {
	if err := s.manageRules(ctx, b.ProjectID); err != nil {
		return err
	}
	p, _ := me(ctx)
	changes, err := b.changes()
	if err != nil {
		return err
	}
	ref := rulesRef(b.ProjectID)
	for k := range changes {
		if lock := s.cfg.Resolve(k, config.Instance).Locked; ref.Scope == config.ScopeInstance && lock != "" {
			return problem(http.StatusConflict, "setting_locked", "Set outside Kild", fmt.Sprintf("%s is set by %s; change it there.", k, lock))
		}
	}
	effect, err := s.rulesEffect(ctx, b)
	if err != nil {
		return err
	}
	if effect.Confirm != "" && strings.TrimSpace(b.Confirm) != effect.Confirm {
		return problem(http.StatusUnprocessableEntity, "confirm_mismatch", "These rules delete every layer",
			fmt.Sprintf("The next build of every service starts from nothing. Type %q to save them, or keep more.", confirmAll))
	}
	for k, v := range changes {
		if err := s.changeSetting(ctx, ref, k, toJSONValue(v), p.User.ID); err != nil {
			return err
		}
		s.publishSetting(ctx, ref, k)
	}
	s.layersChanged(ctx, false)
	s.armSweep()
	return nil
}

// keepStep writes the one rule of a service's step: a pin, a time, or none.
func (s *Server) keepStep(ctx context.Context, project, service, step, keep string, hours int64) error {
	if err := s.manageRules(ctx, project); err != nil {
		return err
	}
	if keep != "default" { // a typing mistake would only show as a layer that is gone one day
		e, err := s.layerEyes(ctx, project)
		if err != nil {
			return err
		}
		if e.services[project+"/"+service] == "" {
			return fmt.Errorf("service %s: %w", service, store.ErrNotFound)
		}
		if known, err := s.knownStep(ctx, project, service, step); err != nil {
			return err
		} else if !known {
			return problem(http.StatusNotFound, "step_unknown", "No such step", fmt.Sprintf("No build of %s that Kild remembers had the step %q, and no layer is from it. kild cache steps lists them; copy the step as it stands there.", e.services[project+"/"+service], clip(step, 200)))
		}
	}
	s.layers.edit.Lock() // two pins at the same moment
	defer s.layers.edit.Unlock()
	rules, _ := s.rulesAt(s.cfg, rulesRef(project))
	rules = slices.DeleteFunc(rules, func(r layers.Rule) bool { return r.Service == service && r.Step == step })
	r := layers.Rule{ID: domain.NewID("rule"), Service: service, Step: step}
	switch keep {
	case "always":
		r.Never = true
	case "hours":
		if hours < 1 {
			return fmt.Errorf("%w: hours says how long to keep the step, at least 1", store.ErrInvalid)
		}
		r.Hours = hours
	}
	if keep != "default" {
		rules = append([]layers.Rule{r}, rules...) // before the wider ones, which would win
	}
	return s.writeRules(ctx, &LayerRulesChange{ProjectID: project, Rules: &rules, Confirm: confirmAll}) // one step is no clean-up: the others go by rules that were there
}

// knownStep reports whether a service has a step, or had it in a build that is remembered.
func (s *Server) knownStep(ctx context.Context, project, service, step string) (bool, error) {
	for _, b := range s.stepsOf(project, service, "") {
		if _, _, had := s.layers.stepIn(b, step); had {
			return true, nil
		}
	}
	read, err := s.readLayers(ctx, setLayersRefresh.Get(s.cfg, config.Instance))
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(read.caches, func(c *layerSet) bool {
		return slices.ContainsFunc(c.Layers, func(l *layers.Layer) bool { return l.Step() == step && usedBy(l, service) })
	}), nil
}

func (s *Server) registerLayerCleaning() {
	tags := []string{"Build cache"}
	type previewCleanupIn struct{ Body LayerSelection }
	huma.Register(s.api, huma.Operation{OperationID: "preview-cache-cleanup", Method: http.MethodPost, Path: "/v1/cache/cleanup/preview", Tags: tags,
		Summary:     "What a clean-up would delete",
		Description: "Deletes nothing. A layer that a build uses, that another one stands on, or that a rule keeps for good stays, and so does what builds of projects you may not deploy use. Start the clean-up with the token."},
		func(ctx context.Context, in *previewCleanupIn) (*struct{ Body LayerPreview }, error) {
			out, err := s.previewCleanup(ctx, in.Body)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body LayerPreview }{*out}, nil
		})

	type runCleanupIn struct {
		Body struct {
			Token   string `json:"token"`
			Confirm string `json:"confirm,omitempty" doc:"The preview's confirm, when it has one."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "run-cache-cleanup", Method: http.MethodPost, Path: "/v1/cache/cleanup", Tags: tags,
		Summary:     "Delete the layers of a preview",
		Description: "At most what the preview showed: layers a build used since then stay. Live: how far it is comes as cache.changed on the instance topic."},
		func(ctx context.Context, in *runCleanupIn) (*struct{ Body LayerFreed }, error) {
			out, err := s.runCleanup(ctx, in.Body.Token, in.Body.Confirm, nil)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body LayerFreed }{*out}, nil
		})

	type rulesIn struct {
		ProjectID string `query:"projectId" doc:"The project's rules. Empty: the server's."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-cache-rules", Method: http.MethodGet, Path: "/v1/cache/rules", Tags: tags,
		Summary: "The rules for how long layers are kept", Description: "A project's rules count before the server's. The settings cache.prune.max_age and cache.layers.max_bytes come last."},
		func(ctx context.Context, in *rulesIn) (*struct{ Body LayerRulesView }, error) {
			out, err := s.rulesView(ctx, in.ProjectID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body LayerRulesView }{*out}, nil
		})

	type tryRulesIn struct{ Body LayerRulesChange }
	huma.Register(s.api, huma.Operation{OperationID: "preview-cache-rules", Method: http.MethodPost, Path: "/v1/cache/rules/preview", Tags: tags,
		Summary: "What rules would delete", Description: "Saves nothing."},
		func(ctx context.Context, in *tryRulesIn) (*struct{ Body LayerRulesEffect }, error) {
			if err := s.manageRules(ctx, in.Body.ProjectID); err != nil {
				return nil, s.fail(err)
			}
			out, err := s.rulesEffect(ctx, &in.Body)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body LayerRulesEffect }{*out}, nil
		})

	type saveRulesIn struct{ Body LayerRulesChange }
	huma.Register(s.api, huma.Operation{OperationID: "set-cache-rules", Method: http.MethodPut, Path: "/v1/cache/rules", Tags: tags,
		Summary: "Change the rules", Description: "Writes the settings cache.rules, cache.limits, cache.prune.max_age, cache.layers.max_bytes and cache.images.max_bytes. Needs the right to manage the project, or the server. Applied a little later (cache.layers.sweep_delay)."},
		func(ctx context.Context, in *saveRulesIn) (*struct{ Body LayerRulesView }, error) {
			if err := s.saveRules(ctx, &in.Body); err != nil {
				return nil, s.fail(err)
			}
			out, err := s.rulesView(ctx, in.Body.ProjectID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body LayerRulesView }{*out}, nil
		})

	type keepIn struct {
		Body struct {
			ProjectID string `json:"projectId"`
			ServiceID string `json:"serviceId"`
			Step      string `json:"step" doc:"A layer's step."`
			Keep      string `json:"keep" enum:"always,hours,default" doc:"always: pin its newest layer. default: take the step's own rule away."`
			Hours     int64  `json:"hours,omitempty" minimum:"0"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "keep-cache-step", Method: http.MethodPut, Path: "/v1/cache/keep", Tags: tags,
		Summary: "Pin a step of a service, or keep it for a time", Description: "Writes one rule of the project, before its others. A pin keeps the newest layer of the step, also after it was built again."},
		func(ctx context.Context, in *keepIn) (*struct{}, error) {
			if in.Body.ProjectID == "" || in.Body.ServiceID == "" || in.Body.Step == "" {
				return nil, s.fail(fmt.Errorf("%w: projectId, serviceId and step name what to keep", store.ErrInvalid))
			}
			return nil, s.fail(s.keepStep(ctx, in.Body.ProjectID, in.Body.ServiceID, in.Body.Step, in.Body.Keep, in.Body.Hours))
		})
}
