package deploy

import (
	"context"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/flags"
)

// ForgeFlag turns the GitLab CI and Forgejo Actions builders on (flags.forgebuild, D216).
var ForgeFlag = flags.Define("forgebuild", true, flags.Beta, "GitLab CI and Forgejo Actions builders",
	"Deploy what a GitLab CI job or a Forgejo Actions workflow built: Kild waits for the pipeline and wraps the artifact's executable in an image (b/gl, b/fj).")

// SetFJEnabled keeps b/fj off until its API is checked against a real
// server (owner question Q8): Forgejo's artifact endpoints are new.
var SetFJEnabled = config.NewBool("builders.fj.enabled", false, config.In(config.ScopeInstance), config.GroupOf("Builders"),
	config.Desc("Forgejo Actions builder", "Lets services use the “Forgejo Actions artifact” builder (b/fj). Off by default: it needs Forgejo 16 or Gitea 1.25, and its API has not yet been checked against a real server."))

// ciBuilder is a builder setting that deploys what a forge's CI built.
type ciBuilder struct {
	component string // the builder component
	name      string // the option naming what to follow
	title     string
}

// ciBuilders are the builder settings served by CI builders (b/gh, D9; b/gl and b/fj, D216).
var ciBuilders = map[string]ciBuilder{
	"actions": {"b/gh", "workflow", "GitHub Actions"},
	"gitlab":  {"b/gl", "job", "GitLab CI"},
	"forgejo": {"b/fj", "workflow", "Forgejo Actions"},
}

// ciBuilderFor is the CI builder instance for a resource whose builder
// setting names one and that binds no builder itself ("" otherwise), or why
// there is none.
func (e *Engine) ciBuilderFor(ctx context.Context, snap *Snapshot) (string, string) {
	if snap.Resource == nil || snap.Resource.Bindings[aspects[KindBuilder]] != "" {
		return "", ""
	}
	setting := specOf(snap.Resource).Config.Builder
	cb, ok := ciBuilders[setting]
	if !ok {
		return "", ""
	}
	if setting != "actions" && !ForgeFlag.OnFor(e.cfg, snap.ProjectID) {
		return "", "This service builds from a " + cb.title + " artifact, but the feature is off (flags.forgebuild). Turn it on for the project with `kild flags on flags.forgebuild --project <id>` (or in the project's feature flags), or pick another builder in the service's Build settings."
	}
	if setting == "forgejo" && !SetFJEnabled.Get(e.cfg, config.Instance) {
		return "", "This service builds from a Forgejo Actions artifact, but b/fj is off until an admin turns on builders.fj.enabled (its API has not yet been checked against a real server). Turn it on with `kild config set builders.fj.enabled true`, or pick another builder in the service's Build settings."
	}
	list, err := e.comps.Instances(ctx, KindBuilder)
	if err != nil {
		return "", "Cannot list builders to find " + cb.component + ": " + err.Error()
	}
	pick := ""
	for _, ci := range list {
		if ci.Component == cb.component && ci.Enabled && (pick == "" || ci.IsDefault) {
			pick = ci.ID
		}
	}
	if pick == "" {
		return "", "This service builds from a " + cb.title + " artifact, but no " + cb.component + " builder is set up. Add one in Settings → Components (component " + cb.component + "), or pick another builder in the service's Build settings."
	}
	return pick, ""
}
