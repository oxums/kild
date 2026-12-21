package deploy

import (
	"context"
	"encoding/json"
	"time"

	"github.com/lu2000luk/kild/core/domain"
)

// BuildStats describes one finished build, for build cache hit rates (the
// cache usage screen, core/api/ops_cache.go).
type BuildStats struct {
	DeploymentID, EnvironmentID, ResourceID, ProjectID string
	CacheInstance                                      string // the bound bc/* instance; "" when none
	Steps, Cached                                      int    // finished steps, and how many came from the cache
	Started                                            time.Time
	Duration                                           time.Duration
}

// BuildObserver, when set (once, at startup), is told about every build that
// produced an image. It must return quickly.
var BuildObserver func(BuildStats)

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
