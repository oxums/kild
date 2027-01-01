package api

// The steps of one service, build after build (D395): why was my build slow?
// It comes from Kild's own history of builds; the layers only add their sizes.

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/layers"
	"github.com/lu2000luk/kild/core/store"
)

var (
	setTipBuilds = config.NewInt("cache.tips.min_builds", 4,
		config.Desc("Builds before a tip", "The Services page of the build cache says how a Dockerfile could reuse more once it has seen this many builds of the service."),
		config.Range(1, 1000), config.IsAdvanced())
	setTipStep = config.NewDuration("cache.tips.min_step", 5*time.Second,
		config.Desc("Shortest step worth a tip", "Steps that take less time than this get no tip."),
		config.UnitOf("ms"), config.Range(0, 3_600_000), config.IsAdvanced())
)

// LayerService is a service in the list of the Services page.
type LayerService struct {
	ProjectID   string  `json:"projectId"`
	Project     string  `json:"project"`
	ServiceID   string  `json:"serviceId"`
	Service     string  `json:"service"`
	Bytes       int64   `json:"bytes" doc:"All layers its builds use, also those others use too."`
	Builds      int     `json:"builds"`
	Reused      float64 `json:"reused" doc:"Steps that were reused, 0..1."`
	LastBuildAt string  `json:"lastBuildAt,omitempty" format:"date-time"`
	MayDelete   bool    `json:"mayDelete" doc:"You may delete the layers that are only its own."`
	Ignored     int64   `json:"ignoredBytes,omitempty" doc:"What of bytes its next builds do not use (clear-build-cache)."`
}

// StepRow is one step of a service's build.
type StepRow struct {
	Label        string      `json:"label"`
	Step         string      `json:"step" doc:"What a rule calls it."`
	Command      string      `json:"command"`
	Kind         layers.Kind `json:"kind" enum:"base,system,deps,folder,app,source,own"`
	Bytes        int64       `json:"bytes" doc:"0: its layer is not there."`
	Layer        *LayerRef   `json:"layer,omitempty"`
	Ignored      bool        `json:"ignored,omitempty" doc:"Its next builds do not use that layer, and make a new one."`
	Cells        []string    `json:"cells" nullable:"false" doc:"For each of builds: reused, ran, or - when that build had no such step. Empty for a build folder, which stays between builds."`
	TookMs       int64       `json:"tookMs" doc:"How long it took when it last ran."`
	Keep         string      `json:"keep" enum:"always,hours,default" doc:"The step's own rule. default: it has none."`
	Hours        int64       `json:"hours,omitempty"`
	DefaultNever bool        `json:"defaultNever,omitempty" doc:"Without a rule of its own a wider rule keeps it for good."`
	DefaultHours int64       `json:"defaultHours,omitempty" doc:"Without a rule of its own it is kept this long. 0: until the space is needed."`
}

// StepBuild is one build in the cells.
type StepBuild struct {
	DeploymentID  string `json:"deploymentId"`
	EnvironmentID string `json:"environmentId"`
	StartedAt     string `json:"startedAt" format:"date-time"`
	DurationMs    int64  `json:"durationMs"`
	Commit        string `json:"commit,omitempty"`
	Branch        string `json:"branch,omitempty"`
}

// StepBreak is where the last build stopped reusing.
type StepBreak struct {
	Row     int      `json:"row" doc:"Index in steps."`
	Why     string   `json:"why" enum:"files,new,gone,unknown" doc:"files: they changed. new: the build before had no such step. gone: nothing changed, but its layer was not there. unknown: no files to compare."`
	Files   []string `json:"files" nullable:"false"`
	Total   int      `json:"total" doc:"How many files changed in all."`
	ExtraMs int64    `json:"extraMs" doc:"How long the steps took that ran."`
	Commit  string   `json:"commit,omitempty"`
}

// StepsView is the Services page of one service.
type StepsView struct {
	ProjectID     string      `json:"projectId"`
	Project       string      `json:"project"`
	ServiceID     string      `json:"serviceId"`
	Service       string      `json:"service"`
	Bytes         int64       `json:"bytes"`
	Architectures []string    `json:"architectures" nullable:"false"`
	Architecture  string      `json:"architecture"`
	Environments  []StepPlace `json:"environments" nullable:"false" doc:"Where it was built, the newest first."`
	EnvironmentID string      `json:"environmentId"`
	Builds        []StepBuild `json:"builds" nullable:"false" doc:"The oldest first."`
	Steps         []StepRow   `json:"steps" nullable:"false" doc:"The first step first."`
	Broke         *StepBreak  `json:"broke,omitempty"`
	Reused        float64     `json:"reused"`
	SavedMs       int64       `json:"savedMs" doc:"In builds together."`
	Tip           string      `json:"tip,omitempty"`
	MayKeep       bool        `json:"mayKeep" doc:"You may change how long steps are kept."`
	MayDelete     bool        `json:"mayDelete" doc:"You may delete the layers that are only its own."`
}

// StepPlace is an environment a service was built in.
type StepPlace struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (s *Server) layerServices(ctx context.Context) ([]LayerService, error) {
	e, err := s.layerEyes(ctx, "")
	if err != nil {
		return nil, err
	}
	read, err := s.readLayers(ctx, setLayersRefresh.Get(s.cfg, config.Instance))
	if err != nil {
		return nil, err
	}
	by := map[string]*LayerService{}
	get := func(project, service string) *LayerService {
		if service == "" || e.projects[project] == nil || e.services[project+"/"+service] == "" {
			return nil
		}
		k := project + "/" + service
		if by[k] == nil {
			by[k] = &LayerService{ProjectID: project, Project: e.project(project), ServiceID: service, Service: e.services[k], MayDelete: e.may(authz.Deploy, project)}
		}
		return by[k]
	}
	for _, c := range read.caches {
		for _, l := range c.Layers {
			counted := map[*LayerService]bool{}
			for _, u := range l.Owners {
				if x := get(u.Owner.Project(), u.Owner.Service()); x != nil && !counted[x] {
					counted[x] = true
					x.Bytes += l.Size
					if e.ignores(l, u) {
						x.Ignored += l.Size
					}
				}
			}
		}
	}
	steps := map[*LayerService][2]int{} // of the Dockerfile's steps, as the page of one service counts
	s.cache.statsMu.Lock()
	for _, b := range s.cache.stats {
		if x := get(b.ProjectID, b.ResourceID); x != nil && len(b.StepList) > 0 {
			n := steps[x]
			for _, st := range b.StepList {
				if n[1]++; st.Cached {
					n[0]++
				}
			}
			steps[x] = n
			x.Builds, x.LastBuildAt = x.Builds+1, rfc(b.Started)
		}
	}
	s.cache.statsMu.Unlock()
	out := make([]LayerService, 0, len(by))
	for _, x := range by {
		if n := steps[x]; n[1] > 0 {
			x.Reused = float64(n[0]) / float64(n[1])
		}
		out = append(out, *x)
	}
	slices.SortFunc(out, func(a, b LayerService) int {
		return cmp.Or(cmp.Compare(b.Bytes, a.Bytes), cmp.Compare(b.Builds, a.Builds), cmp.Compare(a.Service, b.Service), cmp.Compare(a.ServiceID, b.ServiceID))
	})
	return out, nil
}

// stepKeys names the steps of a build: two that run the same command are two steps.
func (s *Server) stepKeys(b deploy.BuildStats) (keys []string, steps []layers.Step) {
	n := map[string]int{}
	for _, x := range b.StepList {
		st := s.layers.step(x.Name)
		n[st.Command]++
		keys, steps = append(keys, fmt.Sprintf("%d %s", n[st.Command], st.Command)), append(steps, st)
	}
	return keys, steps
}

func (s *Server) serviceSteps(ctx context.Context, project, service, arch, env string, n int) (*StepsView, error) {
	e, err := s.layerEyes(ctx, project)
	if err != nil {
		return nil, err
	}
	name := e.services[project+"/"+service]
	if name == "" {
		return nil, fmt.Errorf("service %s: %w", service, store.ErrNotFound)
	}
	out := &StepsView{ProjectID: project, Project: e.project(project), ServiceID: service, Service: name, Architectures: []string{}, Environments: []StepPlace{}, Builds: []StepBuild{}, Steps: []StepRow{}}
	out.MayKeep, out.MayDelete = e.may(authz.Manage, project), e.may(authz.Deploy, project)
	envs, err := s.st.ListEnvironments(ctx, project)
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, x := range envs {
		names[x.ID] = x.Name
	}
	builds := slices.DeleteFunc(s.stepsOf(project, service, ""), func(b deploy.BuildStats) bool { return names[b.EnvironmentID] == "" })
	for _, b := range builds {
		if !slices.ContainsFunc(out.Environments, func(p StepPlace) bool { return p.ID == b.EnvironmentID }) {
			out.Environments = append(out.Environments, StepPlace{b.EnvironmentID, names[b.EnvironmentID]})
		}
	}
	if out.EnvironmentID = env; !slices.ContainsFunc(out.Environments, func(p StepPlace) bool { return p.ID == env }) && len(builds) > 0 {
		out.EnvironmentID = builds[0].EnvironmentID
	}
	builds = slices.DeleteFunc(builds, func(b deploy.BuildStats) bool { return b.EnvironmentID != out.EnvironmentID })
	for _, b := range builds {
		if b.Architecture != "" && !slices.Contains(out.Architectures, b.Architecture) {
			out.Architectures = append(out.Architectures, b.Architecture)
		}
	}
	if out.Architecture = arch; !slices.Contains(out.Architectures, arch) && len(builds) > 0 {
		out.Architecture = builds[0].Architecture
	}
	builds = slices.DeleteFunc(builds, func(b deploy.BuildStats) bool { return b.Architecture != out.Architecture })

	read, err := s.readLayers(ctx, setLayersRefresh.Get(s.cfg, config.Instance))
	if err != nil {
		return nil, err
	}
	type found struct {
		c     *layerSet
		l     *layers.Layer
		plain layers.Verdict // without the step's own rule
	}
	newest := map[string]found{}
	p, err := s.layerPolicy(ctx, s.cfg)
	if err != nil {
		return nil, err
	}
	p.Rules = slices.DeleteFunc(p.Rules, func(r layers.Rule) bool { return r.Project == project && r.Service == service && r.Step != "" })
	for _, c := range read.caches {
		verdicts := p.Judge(c.Set)
		for i, l := range c.Layers {
			if !usedBy(l, service) {
				continue
			}
			out.Bytes += l.Size
			if old, ok := newest[l.Step()]; !ok || l.Used.After(old.l.Used) || l.Used.Equal(old.l.Used) && l.Created.After(old.l.Created) {
				newest[l.Step()] = found{c, l, verdicts[i]}
			}
		}
	}
	own, _ := s.rulesAt(s.cfg, rulesRef(project))
	fill := func(r *StepRow) {
		r.Keep = "default"
		for _, x := range own {
			if x.Service == service && x.Step == r.Step {
				r.Keep, r.Hours = "hours", x.Hours
				if x.Never {
					r.Keep = "always"
				}
			}
		}
		f, ok := newest[r.Step]
		if !ok {
			r.DefaultHours = int64(setCachePruneMaxAge.Get(s.cfg, s.chainProject(e.projects[project])) / time.Hour)
			return
		}
		for _, u := range f.l.Owners {
			r.Ignored = r.Ignored || u.Owner.Service() == service && e.ignores(f.l, u)
		}
		r.Bytes, r.Layer, r.Kind, r.Label, r.DefaultNever = f.l.Size, &LayerRef{f.c.id, f.l.ID}, f.l.Kind, clip(layers.Label(f.l.Kind, f.l.Description), 200), f.plain.Never
		if !f.plain.Expires.IsZero() {
			r.DefaultHours = int64(f.plain.Expires.Sub(f.l.Used) / time.Hour)
		}
	}
	if len(builds) == 0 {
		return out, nil
	}

	last := builds[0]
	keys, steps := s.stepKeys(last)
	rows := map[string]int{} // key → row
	took := map[string]int64{}
	for _, b := range builds { // the newest time a step ran, also longer ago than the cells
		ks, _ := s.stepKeys(b)
		for i, k := range ks {
			if _, ok := took[k]; !ok && !b.StepList[i].Cached {
				took[k] = b.StepList[i].Ms
			}
		}
	}
	for i, k := range keys {
		st := steps[i]
		rows[k] = len(out.Steps)
		kind := read.kinds.Of("regular", last.StepList[i].Name)
		if strings.HasPrefix(st.Command, "FROM ") {
			kind = layers.Base
		}
		r := StepRow{Label: clip(cmp.Or(strings.TrimPrefix(st.Command, "FROM "), last.StepList[i].Name), 200), Step: st.Command, Command: clip(last.StepList[i].Name, maxCommand), Kind: kind, Cells: []string{}, TookMs: took[k]}
		fill(&r)
		out.Steps = append(out.Steps, r)
		for _, f := range st.Folders {
			if !slices.ContainsFunc(out.Steps, func(r StepRow) bool { return r.Kind == layers.Folder && r.Step == f }) {
				r := StepRow{Label: layers.Label(layers.Folder, "cached mount "+f+" from exec x"), Step: f, Command: "--mount=type=cache,target=" + f, Kind: layers.Folder, Cells: []string{}}
				fill(&r)
				out.Steps = append(out.Steps, r)
			}
		}
	}
	shown := slices.Clone(builds[:min(len(builds), n)])
	slices.Reverse(shown)
	reused, all := 0, 0
	for _, b := range shown {
		out.Builds = append(out.Builds, StepBuild{DeploymentID: b.DeploymentID, EnvironmentID: b.EnvironmentID, StartedAt: rfc(b.Started), DurationMs: b.Duration.Milliseconds(), Commit: b.Commit, Branch: b.Branch})
		ks, _ := s.stepKeys(b)
		state := map[string]string{}
		for i, k := range ks {
			all++
			state[k] = "ran"
			if b.StepList[i].Cached {
				reused++
				state[k] = "reused"
				out.SavedMs += took[k]
			}
		}
		for k, row := range rows {
			out.Steps[row].Cells = append(out.Steps[row].Cells, cmp.Or(state[k], "-"))
		}
	}
	if all > 0 {
		out.Reused = float64(reused) / float64(all)
	}
	if len(builds) > 1 {
		before, _ := s.stepKeys(builds[1])
		out.Broke = broke(last, keys, steps, before)
		if out.Broke != nil {
			out.Broke.Row = rows[keys[out.Broke.Row]]
		}
	}
	out.Tip = s.layerTip(shown, out.Steps)
	return out, nil
}

// broke finds the first step of the last build that ran again, and why.
func broke(last deploy.BuildStats, keys []string, steps []layers.Step, before []string) *StepBreak {
	i := slices.IndexFunc(last.StepList, func(x deploy.BuildStep) bool { return !x.Cached })
	if i < 0 {
		return nil
	}
	out := &StepBreak{Row: i, Files: []string{}, Total: last.ChangedTotal, Commit: last.Commit}
	for _, x := range last.StepList {
		if !x.Cached {
			out.ExtraMs += x.Ms
		}
	}
	copied := copies(steps[i].Command, last.Changed)
	switch {
	case !slices.Contains(before, keys[i]):
		out.Why = "new"
	case !last.ChangedKnown:
		out.Why = "unknown"
	case len(copied) > 0:
		out.Why, out.Files = "files", copied[:min(len(copied), 5)]
		if len(last.Changed) == last.ChangedTotal { // the list is whole
			out.Total = len(copied)
		}
	default:
		out.Why, out.Total = "gone", 0
	}
	return out
}

// copies are the changed files a COPY or ADD takes from the source.
func copies(command string, changed []string) []string {
	f := strings.Fields(strings.ReplaceAll(command, ",", " "))
	if len(f) < 2 || !strings.EqualFold(f[0], "COPY") && !strings.EqualFold(f[0], "ADD") {
		return nil
	}
	var from []string
	for _, a := range f[1:] {
		if strings.HasPrefix(a, "--from=") {
			return nil // from another stage
		}
		if !strings.HasPrefix(a, "--") {
			from = append(from, strings.Trim(a, `[]"`))
		}
	}
	if len(from) > 1 {
		from = from[:len(from)-1] // where they go
	}
	return slices.DeleteFunc(slices.Clone(changed), func(c string) bool {
		return !slices.ContainsFunc(from, func(src string) bool {
			src = path.Clean("/" + src)[1:]
			if src == "" || src == c || strings.HasPrefix(c, src+"/") {
				return true
			}
			// COPY src/*.ts, and COPY packages/* with whole folders.
			ok, _ := path.Match(src, strings.Join(strings.Split(c, "/")[:min(strings.Count(src, "/")+1, strings.Count(c, "/")+1)], "/"))
			return ok
		})
	})
}

// isText is a file no program is built from.
func isText(f string) bool {
	base := strings.ToLower(path.Base(f))
	return strings.HasSuffix(base, ".md") || strings.HasPrefix(f, "docs/") || strings.HasPrefix(f, ".github/") || strings.HasPrefix(base, "license")
}

// layerTip is the one change that would help most, "" when none is known to.
func (s *Server) layerTip(builds []deploy.BuildStats, steps []StepRow) string {
	if len(builds) < setTipBuilds.Get(s.cfg, config.Instance) {
		return ""
	}
	text := 0
	for _, b := range builds {
		if b.ChangedKnown && b.ChangedTotal > 0 && b.ChangedTotal == len(b.Changed) && !slices.ContainsFunc(b.Changed, func(f string) bool { return !isText(f) }) &&
			slices.ContainsFunc(b.StepList, func(x deploy.BuildStep) bool { return !x.Cached }) {
			text++
		}
	}
	broad := false
	for _, r := range steps {
		if len(copies(r.Step, []string{"kild/any"})) > 0 {
			broad = true
		}
		ran := 0
		for _, c := range r.Cells {
			if c == "ran" {
				ran++
			}
		}
		if r.Kind == layers.Deps && broad && ran*2 > len(builds) && r.TookMs >= setTipStep.Get(s.cfg, config.Instance).Milliseconds() {
			return fmt.Sprintf("%d of %d builds ran %q again, because all files are copied before it. Copy the lock file first, install, then copy the rest.", ran, len(builds), clip(r.Label, 40))
		}
	}
	if text > 0 {
		return fmt.Sprintf("%d of %d builds ran steps again for text files alone. Put docs/ and *.md in .dockerignore.", text, len(builds))
	}
	return ""
}

func (s *Server) registerLayerServices() {
	tags := []string{"Build cache"}
	type servicesOut struct {
		Body struct {
			Items []LayerService `json:"items" nullable:"false"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-cache-services", Method: http.MethodGet, Path: "/v1/cache/services", Tags: tags,
		Summary: "Services with their layers and how much they reuse"},
		func(ctx context.Context, _ *struct{}) (*servicesOut, error) {
			list, err := s.layerServices(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &servicesOut{}
			out.Body.Items = list
			return out, nil
		})

	type stepsIn struct {
		ProjectID     string `path:"projectId"`
		ServiceID     string `path:"serviceId"`
		Architecture  string `query:"architecture" doc:"Empty: that of the last build."`
		EnvironmentID string `query:"environmentId" doc:"Empty: that of the last build."`
		Builds        int    `query:"builds" minimum:"1" maximum:"200" default:"24"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-cache-steps", Method: http.MethodGet, Path: "/v1/cache/services/{projectId}/{serviceId}/steps", Tags: tags,
		Summary:     "The steps of a service, and which its last builds reused",
		Description: "From the builds Kild remembers (cache.stats.keep_builds). broke says where the last build stopped reusing, and which files changed."},
		func(ctx context.Context, in *stepsIn) (*struct{ Body StepsView }, error) {
			v, err := s.serviceSteps(ctx, in.ProjectID, in.ServiceID, in.Architecture, in.EnvironmentID, in.Builds)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body StepsView }{*v}, nil
		})
}
