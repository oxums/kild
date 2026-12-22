package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/build"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/logmark"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

var commitLike = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

// SetInlineMax bounds a service's inline Dockerfile (dockerfileInline, D72);
// the API refuses a larger one when it is staged, the build when it runs.
var SetInlineMax = config.NewInt("deploy.build.dockerfile_inline_max_bytes", 64*1024,
	config.Desc("Inline Dockerfile size", "The largest inline Dockerfile a service may set (its Build settings, or a template's build.dockerfile_inline). A longer one belongs in the repository."),
	config.UnitOf("B"), config.Range(1024, 1<<20))

// build runs the builder and returns the image to run ("" when the
// deployment failed and that is recorded). A build interrupted by a crash
// runs again under the same build id: the builder attaches to the build
// still running, or replays the finished one's result.
func (e *Engine) build(ctx context.Context, d *domain.Deployment, snap *Snapshot) (string, error) {
	id := snap.Bindings[KindBuilder]
	if ci, why := e.ciBuilderFor(ctx, snap); ci != "" || why != "" {
		if why != "" {
			_, err := e.fail(ctx, d, domain.DeployFailed, why)
			return "", err
		}
		id = ci // builders "actions", "gitlab", "forgejo": b/gh, b/gl, b/fj, unless the resource binds a builder itself (forgebuild.go)
	}
	if id == "" {
		_, err := e.fail(ctx, d, domain.DeployFailed, missingBinding(KindBuilder))
		return "", err
	}
	cfg := specOf(snap.Resource).Config
	if n, limit := len(cfg.DockerfileInline), SetInlineMax.Get(e.cfg, config.Instance); n > limit {
		_, err := e.fail(ctx, d, domain.DeployFailed, fmt.Sprintf("The inline Dockerfile is %d bytes, over the %d-byte limit (deploy.build.dockerfile_inline_max_bytes). "+
			"Commit it to the repository and clear the service's inline Dockerfile, or raise that setting.", n, limit))
		return "", err
	}
	id = e.namedBuilder(ctx, snap, id, cfg.Builder) // builder "nixpacks": b/nixpacks (core/deploy/builder_named.go)
	id, toDockerfile := e.dockerfileBuilder(ctx, snap, id, cfg.Builder == "dockerfile" || ciBuilders[cfg.Builder].component == "" && cfg.DockerfileInline != "")
	b, err := e.comps.Builder(id)
	if err != nil {
		return "", err
	}
	timeout := setBuildTimeout.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID))
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ref := ""
	switch b := snap.Git.Branch; {
	case strings.HasPrefix(b, "refs/"), commitLike.MatchString(b): // a tag or commit (templates: Compose's #ref)
		ref = b
	case b != "":
		ref = "refs/heads/" + b
	}
	var src *builderv1.Source
	if snap.repo() == "" { // an inline Dockerfile: with a function's files, or an empty context
		var done func()
		if src, done, err = inlineSource(snap.Resource); err != nil {
			_, ferr := e.fail(ctx, d, domain.DeployFailed, "Nothing to build from: "+err.Error())
			return "", ferr
		}
		defer done()
	} else {
		var notes []string
		src, notes, err = build.ResolveSource(ctx, e.comps, snap.repo(), ref, snap.CommitSha)
		for _, n := range notes {
			e.logs(d.ResourceID, d.ID, "build", "Note: "+n)
		}
		if err != nil {
			_, ferr := e.fail(ctx, d, domain.DeployFailed, "Nothing to build from: "+err.Error()+snap.hint)
			return "", ferr
		}
		src.RootDir = cfg.RootDirectory
	}
	src.DockerfileInline = cfg.DockerfileInline
	req := &builderv1.BuildRequest{
		BuildId:   d.ID,
		Source:    src,
		BuildArgs: snap.BuildArgs,
		Resources: &builderv1.BuildResources{TimeoutMs: uint32(min(timeout.Milliseconds(), 1<<31))},
		ImageRef:  strings.ToLower(fmt.Sprintf("%s/%s/%s:%s", e.imageRepo(snap), snap.ProjectID, d.ResourceID, d.ID)),
	}
	if snap.Emulated { // build for the platform it runs on (D91); the host's needs no flag
		req.Platforms = []string{"linux/" + snap.Architecture}
		e.logs(d.ResourceID, d.ID, "build", "Building for linux/"+snap.Architecture+" (emulated on this "+runtime.GOARCH+" host: slower than a native build)")
	}
	if cfg.Builder == "dockerfile" && cfg.DockerfileInline == "" {
		// A Dockerfile path is what tells another builder (b/railpack) to build the Dockerfile; b/dockerfile searches its names without one.
		req.Source.ConfigPath = cfg.DockerfilePath
		if req.Source.ConfigPath == "" && !toDockerfile {
			req.Source.ConfigPath = "Dockerfile"
		}
	}
	if len(snap.BuildSecrets) > 0 {
		open, err := e.openEnv(ctx, d, nil, snap.BuildSecrets)
		if err != nil {
			_, ferr := e.fail(ctx, d, domain.DeployFailed, err.Error())
			return "", ferr
		}
		for k, v := range open {
			// The plaintext goes over the local component socket only; the builder never logs it.
			req.Secrets = append(req.Secrets, &builderv1.SecretMount{Id: k, Value: v})
			delete(req.BuildArgs, k)
		}
	}
	if cid := snap.Bindings[KindCache]; cid != "" {
		req.Cache = e.cacheFor(ctx, cid, d, snap)
	}
	e.addToolCaches(ctx, d, snap, req, timeout) // Turborepo, Bazel and other tools' caches (toolcache_seam.go, D206)

	req.Options = builderOptions(snap.Resource)
	if cb, ok := ciBuilders[cfg.Builder]; ok && (req.Options[cb.name] == "" || req.Options["executable"] == "") {
		// Not set in the service: take the CI builder's proposals (core/build.PlanOptions; the service's own values win).
		if det, err := b.Detect(ctx, connect.NewRequest(&builderv1.DetectRequest{Source: src, Options: req.Options})); err != nil {
			e.logs(d.ResourceID, d.ID, "build", "Note: could not ask the builder which "+cb.name+" and executable to use: "+err.Error())
		} else if det.Msg.Matched {
			req.Options = build.PlanOptions(req.Options, det.Msg.Plan)
			e.logs(d.ResourceID, d.ID, "build", fmt.Sprintf("Using the builder's proposals: %s %q, artifact %q, executable %q. Set them in the service's Build settings to pin them.",
				cb.name, req.Options[cb.name], req.Options["artifact"], req.Options["executable"]))
		}
	}
	var result *builderv1.BuildResult
	stats := BuildStats{DeploymentID: d.ID, EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID, ProjectID: snap.ProjectID, CacheInstance: snap.Bindings[KindCache], Started: time.Now()}
	err = retryUnavailable(ctx, e.retry(snap), func() error {
		stream, err := b.Build(ctx, connect.NewRequest(req))
		if err != nil {
			return err
		}
		defer func() { _ = stream.Close() }()
		stats.Steps, stats.Cached = 0, 0 // an attach replays the build from its first event
		for stream.Receive() {
			msg := stream.Msg()
			switch ev := msg.Event.(type) {
			case *builderv1.BuildResponse_StepStarted:
				e.logs(d.ResourceID, d.ID, "build", logmark.Step(ev.StepStarted.Name))
			case *builderv1.BuildResponse_Log:
				e.logs(d.ResourceID, d.ID, "build", strings.Split(strings.TrimRight(ev.Log.Text, "\n"), "\n")...)
			case *builderv1.BuildResponse_StepFinished:
				stats.Steps++
				if ev.StepFinished.Cached {
					stats.Cached++
				}
				if ev.StepFinished.Error != "" {
					e.logs(d.ResourceID, d.ID, "build", logmark.Color("red", "ERROR: "+ev.StepFinished.Error))
				}
			case *builderv1.BuildResponse_Result:
				result = ev.Result
			}
		}
		return stream.Err()
	})
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		_, ferr := e.fail(context.WithoutCancel(ctx), d, domain.DeployFailed,
			fmt.Sprintf("Build timed out after %s. Speed it up (a build cache, a smaller context) or raise deploy.build.timeout.", timeout))
		return "", ferr
	case ctx.Err() != nil:
		return "", ctx.Err() // cancelled (abort, supersede, shutdown): the job sees the stored state
	case err != nil:
		_, ferr := e.fail(ctx, d, domain.DeployFailed, "Build failed: "+connectMsg(err)+snap.hint)
		return "", ferr
	case result.GetSkipped():
		// Nothing to deploy on purpose (b/gh: the workflow run failed): Skipped, not Failed.
		msg := firstOf(result.SkipReason, "The builder skipped this build")
		if result.ExternalUrl != "" {
			e.logs(d.ResourceID, d.ID, "build", "Built elsewhere: "+result.ExternalUrl)
		}
		e.logs(d.ResourceID, d.ID, "build", "Skipped: "+msg)
		_, terr := e.transition(ctx, d, domain.DeploySkipped, "", msg)
		return "", terr
	case result == nil || result.ImageRef == "":
		_, ferr := e.fail(ctx, d, domain.DeployFailed, "Build failed: the builder finished without reporting an image. Check the build logs above.")
		return "", ferr
	}
	img := result.ImageRef
	if result.Digest != "" && !strings.Contains(img, "@") {
		img += "@" + result.Digest
	}
	if result.ExternalUrl != "" {
		e.logs(d.ResourceID, d.ID, "build", "Built elsewhere: "+result.ExternalUrl)
	}
	e.logs(d.ResourceID, d.ID, "build", "Build finished: "+img)
	if obs := ResultObserver; obs != nil { // base images and the image scan (scan_seam.go)
		obs(ctx, d, snap, img, result)
	}
	if obs := BuildObserver; obs != nil {
		stats.Duration = time.Since(stats.Started)
		obs(stats)
	}
	return img, nil
}

// cacheFor resolves the build cache descriptors; a cache that cannot be reached only makes the build slower.
func (e *Engine) cacheFor(ctx context.Context, id string, d *domain.Deployment, snap *Snapshot) *buildcachev1.CacheDescriptors {
	c, err := e.comps.Cache(id)
	if err != nil {
		return nil
	}
	p, err := e.st.GetProject(ctx, snap.ProjectID)
	if err != nil {
		e.logs(d.ResourceID, d.ID, "build", "Build cache skipped: cannot read the project ("+err.Error()+"); building without it")
		return nil
	}
	// The architecture the deployment runs on (arch.go): caches never mix platforms.
	res, err := c.Resolve(ctx, connect.NewRequest(&buildcachev1.ResolveRequest{Scope: &buildcachev1.Scope{
		WorkspaceId: p.WorkspaceID, ProjectId: snap.ProjectID, ServiceId: d.ResourceID, Branch: snap.Git.Branch,
		DefaultBranch: firstOf(specOf(snap.Resource).Source.Branch, snap.Git.Branch), Architecture: archOf(snap)}}))
	if err != nil {
		e.logs(d.ResourceID, d.ID, "build", "Build cache unavailable ("+connectMsg(err)+"); building without it")
		return nil
	}
	return res.Msg.Descriptors
}

// imageRepo is deploy.build.image_repository, or the embedded registry's.
func (e *Engine) imageRepo(snap *Snapshot) string {
	if r := strings.TrimSuffix(setImageRepo.Get(e.cfg, e.chain(snap.ProjectID, "")), "/"); r != "" {
		return r
	}
	return registry.RefHost(e.cfg) + "/kild"
}

func (e *Engine) poll(snap *Snapshot) time.Duration {
	return setPoll.Get(e.cfg, e.chain(snap.ProjectID, ""))
}

// retry is how unavailable components are retried for snap's environment.
type retry struct{ every, budget time.Duration }

func (e *Engine) retry(snap *Snapshot) retry {
	c := e.chain(snap.ProjectID, "")
	return retry{setRetryInterval.Get(e.cfg, c), setRetryBudget.Get(e.cfg, c)}
}

// retryUnavailable calls fn until it succeeds, fails for another reason, ctx
// ends, or the budget is spent; a component that is restarting answers
// Unavailable meanwhile. A spent budget is FailedPrecondition, so the step
// fails the deployment with the component's last error instead of looping.
func retryUnavailable(ctx context.Context, r retry, fn func() error) error {
	deadline := time.Now().Add(r.budget)
	for {
		err := fn()
		if err == nil || !unavailable(err) || ctx.Err() != nil {
			return err
		}
		if time.Now().Add(r.every).After(deadline) {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the component was still unavailable after %s of retries (deploy.component.retry_budget): %s", r.budget, connectMsg(err)))
		}
		if !sleep(ctx, r.every) {
			return err
		}
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// ProtectedImages is the registry retention hook (registry.SetProtect): it
// keeps every image and WebAssembly component (spec.function.artifact, by its
// manifest) a deployment that is not finished uses (queued to
// draining, active and sleeping included). Rollback targets are covered by
// registry.retention.keep, the newest N images of each repository.
func ProtectedImages(st store.Store) func(context.Context) (func(repo, digest string) bool, error) {
	return func(ctx context.Context) (func(string, string) bool, error) {
		live := map[string]bool{}
		p := store.Page{Limit: 1 << 30} // capped at store.page.max_limit: one query unless there are more live deployments
		for {
			list, err := st.ListDeployments(ctx, store.DeploymentFilter{Unfinished: true}, p)
			if err != nil {
				return nil, err
			}
			for _, d := range list.Items {
				if _, digest, ok := strings.Cut(d.ImageDigest, "@"); ok {
					live[digest] = true
				}
				if r := ReadSnapshot(d).Resource; r != nil && r.Kind == domain.KindFunction {
					var sp struct {
						Function struct {
							Artifact struct {
								Manifest string `json:"manifest"`
							} `json:"artifact"`
						} `json:"function"`
					}
					if json.Unmarshal(r.Spec, &sp) == nil && sp.Function.Artifact.Manifest != "" {
						live[sp.Function.Artifact.Manifest] = true
					}
				}
			}
			if list.Next == "" {
				return func(_, digest string) bool { return live[digest] }, nil
			}
			p.After = list.Next
		}
	}
}
