package deploy

// The tool cache seam (P3b toolcache, D206): before a build, ToolCacheSecrets
// (set once at startup by the API server, core/toolcache) returns the build
// secrets that point each enabled build tool at the gateway (TURBO_TOKEN,
// kild_bazelrc, …), what the builder needs to fill the build's cache folders
// (D470), and log lines. A secret the service defines itself wins.
// Nothing here can fail a build: no secrets only means no tool caches.

import (
	"context"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/toolcache/folders"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

// ToolCacheSecrets, when set, returns a build's tool cache secrets and what
// to log (why there are none, or what was set up).
var ToolCacheSecrets func(ctx context.Context, d *domain.Deployment, projectID, prNumber string, timeout time.Duration) (map[string]string, *builderv1.FolderCaches, []string)

func (e *Engine) addToolCaches(ctx context.Context, d *domain.Deployment, snap *Snapshot, req *builderv1.BuildRequest, timeout time.Duration) {
	f := ToolCacheSecrets
	if f == nil || req.Cache.GetDisabled() {
		return
	}
	ctx = context.WithValue(ctx, ownKey{}, req.Cache.GetOwnKey())
	secrets, kept, notes := f(ctx, d, snap.ProjectID, snap.Git.PRNumber, timeout)
	for _, n := range notes {
		e.logs(d.ResourceID, d.ID, "build", n)
	}
	req.Folders = kept
	have := map[string]bool{}
	for _, s := range req.Secrets {
		have[s.Id] = true
	}
	for id, v := range secrets {
		if !have[id] {
			req.Secrets = append(req.Secrets, &builderv1.SecretMount{Id: id, Ref: folders.SecretRef, Value: v})
		}
	}
}
