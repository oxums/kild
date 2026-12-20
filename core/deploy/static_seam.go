package deploy

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/logmark"
	"github.com/lu2000luk/kild/core/store"
)

// Static sites (D208, core/static): a static resource runs no container. Its
// deployment goes the isolate functions' way (function_seam.go): gates, then
// Building when its files come from a repository's build (the build's output
// folder is copied out of the image and stored by hash), then Deploying,
// which makes the site's manifest and swaps its live pointer, then Active.
// The snapshot keeps the file set's hash, so a rollback is the same pointer
// swap. Routes go to kild static-serve with SiteHeader. Set by core/static;
// nil: static resources are not deployed.
var (
	// StaticFetch is the build that makes a static site's files; nil when the
	// snapshot names them already (an upload, a rollback, a settings change).
	StaticFetch func(r *domain.Resource) *FetchPlan
	// StaticFetched stores the files of the image the fetch built and returns
	// the resource naming them; notes go to the build log; fail explains why
	// they cannot be served and how to fix it.
	StaticFetched func(ctx context.Context, snap *Snapshot, plan *FetchPlan, image string) (r *domain.Resource, notes []string, fail string)
	// StaticFiles is the file set a resource's snapshot names ("" none).
	StaticFiles func(r *domain.Resource) string
	// StaticWithFiles returns a copy of r that names from's files.
	StaticWithFiles func(r, from *domain.Resource) *domain.Resource
	// StaticDeploy makes the manifest and swaps the live pointer; notes go to
	// the deploy log (rules files' warnings), fail explains why it cannot go live.
	StaticDeploy func(ctx context.Context, d *domain.Deployment, r *domain.Resource) (notes []string, fail string, err error)
	// StaticEndpoint is kild static-serve's address ("" when it is not configured).
	StaticEndpoint func() string
)

// SiteHeader names the site a kild static-serve request is for, as
// "<environment id>/<resource id>"; routers replace whatever a client sent.
const SiteHeader = "X-Kild-Site"

func staticSite(snap *Snapshot) bool {
	return snap != nil && snap.Resource != nil && snap.Resource.Kind == domain.KindStatic && StaticDeploy != nil && StaticFiles != nil
}

// routeHeader is the header and value naming an isolate function or a static site on its routes.
func routeHeader(snap *Snapshot, d *domain.Deployment) (string, string) {
	if staticSite(snap) {
		return SiteHeader, d.EnvironmentID + "/" + d.ResourceID
	}
	return FunctionHeader, d.EnvironmentID + "/" + d.ResourceID
}

// staticReuse makes a settings-only change of a static site serve the files
// of the deployment it replaces (no build): Create's Reuse.
func staticReuse(snap *Snapshot, from *domain.Deployment) bool {
	if !staticSite(snap) || StaticWithFiles == nil {
		return false
	}
	old := ReadSnapshot(from)
	if old.Resource == nil || StaticFiles(old.Resource) == "" {
		return false
	}
	snap.Resource = StaticWithFiles(snap.Resource, old.Resource)
	snap.CommitSha, snap.Git, snap.Repo, snap.RepoURL = old.CommitSha, old.Git, old.Repo, old.RepoURL
	return true
}

// staticAdopt gives a static deployment that has no files and nothing to
// build (a site of uploads, redeployed or with a changed setting) the files
// of the deployment serving now.
func (e *Engine) staticAdopt(ctx context.Context, d *domain.Deployment, snap *Snapshot) (bool, error) {
	serving, err := e.st.ServingDeployments(ctx, d.EnvironmentID)
	if err != nil {
		return true, err
	}
	cur := serving[d.ResourceID]
	var from *domain.Resource
	if cur != nil && cur.ID != d.ID {
		from = ReadSnapshot(cur).Resource
	}
	if from == nil || StaticFiles(from) == "" {
		_, err := e.fail(ctx, d, domain.DeployFailed, "This static site has nothing to serve yet: it has no repository to build and no files were uploaded. "+
			"Upload a folder (kild up --static ./dist, or drop it on the site's Deployments tab), or connect a repository in Settings → Source, then deploy again.")
		return true, err
	}
	snap.Resource = StaticWithFiles(snap.Resource, from)
	raw, err := json.Marshal(snap)
	if err != nil {
		return true, err
	}
	if err := e.st.Tx(ctx, func(tx store.Tx) error { return tx.SetDeploymentSnapshot(ctx, d.ID, raw) }); err != nil {
		return true, err
	}
	e.logs(d.ResourceID, d.ID, "system", "No build: this site's files come from uploads, so it serves the files of "+cur.ID+" again")
	return false, nil
}

// deployStatic is deploy for a static site: the manifest, the pointer swap, the cutover.
func (e *Engine) deployStatic(ctx context.Context, d *domain.Deployment, snap *Snapshot) error {
	e.logs(d.ResourceID, d.ID, "system", logmark.Step("Making the site's file list and switching it live"))
	notes, fail, err := StaticDeploy(ctx, d, snap.Resource)
	if err != nil {
		return err
	}
	for _, n := range notes {
		e.logs(d.ResourceID, d.ID, "system", "Warning: "+n)
	}
	if fail != "" {
		_, ferr := e.fail(ctx, d, domain.DeployFailed, fail)
		return ferr
	}
	e.logs(d.ResourceID, d.ID, "system", logmark.Step("Live: every new request gets this deployment's files"))
	return e.cutover(ctx, d, snap, "Live")
}

// staticRollbackCheck refuses a rollback to a static deployment whose files were cleaned up.
func staticRollbackCheck(snap *Snapshot, target *domain.Deployment) error {
	if !staticSite(snap) {
		return nil
	}
	if StaticFiles(snap.Resource) == "" {
		return fmt.Errorf("%w: deployment %s never stored any files (it is %s), so there is nothing to roll back to; pick a deployment that went live", store.ErrInvalid, target.ID, target.State)
	}
	return nil
}
