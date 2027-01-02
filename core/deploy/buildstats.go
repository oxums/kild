package deploy

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/layers"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

// BuildStats describes one finished build, for build cache hit rates (the
// cache usage screen, core/api/ops_cache.go).
type BuildStats struct {
	DeploymentID, EnvironmentID, ResourceID, ProjectID string
	CacheInstance                                      string // the bound bc/* instance; "" when none
	Steps, Cached                                      int    // finished steps, and how many came from the cache
	Started                                            time.Time
	Duration                                           time.Duration

	// For the steps of a service on the cache screen (D395).
	Branch, Commit, Architecture string      `json:",omitempty"`
	StepList                     []BuildStep `json:",omitempty"`
	Node                         string      `json:",omitempty"` // the machine that built it. "": a forge, or from before this was kept
	Emulated                     bool        `json:",omitempty"`
	// Changed are files that were not as in the build before, ChangedTotal how
	// many in all. ChangedKnown is false when the builder could not compare.
	Changed      []string `json:",omitempty"`
	ChangedTotal int      `json:",omitempty"`
	ChangedKnown bool     `json:",omitempty"`
}

// BuildStep is one finished step of a build.
type BuildStep struct {
	Name   string `json:"n"`
	Cached bool   `json:"c,omitempty"`
	Ms     int64  `json:"ms,omitempty"`
}

// A build may have thousands of steps, with whole scripts as their names.
const maxBuildSteps, maxStepName = 200, 2000

type endedStep struct {
	cached bool
	listed int // its place in StepList, from 1; 0: not in it
}

// finished counts a step that ended. It may end twice (StepFinished): the last one counts.
func (b *BuildStats) finished(name string, fin *builderv1.StepFinished, ended map[string]endedStep) {
	was, again := ended[fin.StepId]
	if !again {
		b.Steps++
	}
	if was.cached {
		b.Cached--
	}
	if fin.Cached {
		b.Cached++
	}
	if !again && layers.IsStep(name) && len(b.StepList) < maxBuildSteps {
		if len(name) > maxStepName {
			name = strings.ToValidUTF8(name[:maxStepName], "") // never inside a character
		}
		b.StepList = append(b.StepList, BuildStep{Name: name})
		was.listed = len(b.StepList)
	}
	if was.listed > 0 {
		st := &b.StepList[was.listed-1]
		st.Cached, st.Ms = fin.Cached, fin.DurationMs
	}
	ended[fin.StepId] = endedStep{fin.Cached, was.listed}
}

// LayerCache, when set (once, at startup), says before each build on this
// machine whose layers it makes and which rules they are kept by (D395).
// ended is called when the build is over.
var LayerCache func(ctx context.Context, project, environment, service string, req *builderv1.BuildRequest) (ended func())

// CacheOwner, when set (once, at startup), is whose layers a build makes, also
// on another machine: its builder deletes what the service left behind (D481).
var CacheOwner func(ctx context.Context, project, environment, service string) string

// BuildObserver, when set (once, at startup), is told about every build that
// produced an image. It must return quickly.
var BuildObserver func(BuildStats)

// BuildsOf, when set (once, at startup), are the last builds of a service that are known, the newest first.
var BuildsOf func(project, service string) []BuildStats

// builderOptions are the resource's BuildRequest.options: its builderOptions
// map, plus the CI artifact fields of the settings form (builders "actions",
// "gitlab" and "forgejo": the job or workflow, artifact, executable…).
func builderOptions(r *domain.Resource) map[string]string {
	var sp struct {
		Config struct {
			BuilderOptions map[string]string `json:"builderOptions"`
			Builder        string            `json:"builder"`
			GhWorkflow     string            `json:"ghWorkflow"`
			GlJob          string            `json:"glJob"`
			GhArtifact     string            `json:"ghArtifact"`
			GhExecutable   string            `json:"ghExecutable"`
			GhArgs         string            `json:"ghArgs"`
			GhBaseImage    string            `json:"ghBaseImage"`
			GhBranch       string            `json:"ghBranch"`
			Port           json.Number       `json:"port"`
		} `json:"config"`
	}
	if r != nil && len(r.Spec) > 0 {
		_ = json.Unmarshal(r.Spec, &sp) // a malformed spec reads as no options, as everywhere
	}
	c := sp.Config
	out := map[string]string{}
	for k, v := range c.BuilderOptions {
		out[k] = v
	}
	if cb, ok := ciBuilders[c.Builder]; ok {
		name := c.GhWorkflow
		if cb.name == "job" {
			name = c.GlJob
		}
		for k, v := range map[string]string{cb.name: name, "artifact": c.GhArtifact, "executable": c.GhExecutable, "args": c.GhArgs,
			"baseImage": c.GhBaseImage, "branch": c.GhBranch, "port": c.Port.String()} {
			if v != "" && out[k] == "" {
				out[k] = v
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// dockerfileBuilder is the builder for a service that builds a Dockerfile
// (want: builder setting "dockerfile", or an inline Dockerfile, D72): when
// the resource binds no builder itself and the bound one isn't b/dockerfile,
// an enabled b/dockerfile instance (the default first). Without one it keeps
// id: b/fake and b/railpack build Dockerfiles too (the same BuildKit frontend).
// isDockerfile reports whether the instance is b/dockerfile.
func (e *Engine) dockerfileBuilder(ctx context.Context, snap *Snapshot, id string, want bool) (pick string, isDockerfile bool) {
	list, err := e.comps.Instances(ctx, KindBuilder)
	if err != nil {
		return id, false
	}
	if !want || snap.Resource == nil || snap.Resource.Bindings[aspects[KindBuilder]] != "" {
		for _, ci := range list {
			if ci.ID == id {
				return id, ci.Component == "b/dockerfile"
			}
		}
		return id, false
	}
	for _, ci := range list {
		if ci.ID == id && ci.Component == "b/dockerfile" {
			return id, true
		}
		if ci.Component == "b/dockerfile" && ci.Enabled && (pick == "" || ci.IsDefault) {
			pick = ci.ID
		}
	}
	if pick == "" {
		return id, false
	}
	return pick, true
}
