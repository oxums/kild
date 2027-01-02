package deploy

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/build"
	"github.com/lu2000luk/kild/core/buildnodes"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/fixes"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/logmark"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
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
	ctx, clock, stop := startClock(ctx, timeout) // stands still while the build waits for a machine (build_nodes.go)
	defer stop()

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
	if arch := archOf(snap); arch != runtime.GOARCH { // build for the platform it runs on (D91), also where that one is a node's own; the host's needs no flag
		req.Platforms = []string{"linux/" + arch}
		if component, forge := e.builds(id); forge != "" {
			e.logs(d.ResourceID, d.ID, "build", "Building for linux/"+arch+" with "+component)
		} else if e.picks(cmp.Or(snap.BuildOn, &BuildOn{}).Node) { // which machine, and whether it emulates, is said once it is known
		} else if err := build.Emulate(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID), arch); err != nil {
			_, ferr := e.fail(ctx, d, domain.DeployFailed, "Nothing was built: "+err.Error()+". Or let GitHub Actions, GitLab CI or Forgejo build it: pick one in the service's Build settings.")
			return "", ferr
		} else {
			e.logs(d.ResourceID, d.ID, "build", "Building for linux/"+arch+" (emulated on this "+runtime.GOARCH+" host: slower than a native build)")
		}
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
			// The plaintext goes over the builder's own connection only; the builder never logs it.
			req.Secrets = append(req.Secrets, &builderv1.SecretMount{Id: k, Value: v})
			delete(req.BuildArgs, k)
		}
	}
	if cid := snap.Bindings[KindCache]; cid != "" {
		req.Cache = e.cacheFor(ctx, cid, d, snap)
	}
	var own OwnCache
	_, forge := e.builds(id)
	if forge == "" { // on the machines of a forge there is no cache of Kild's (owncache.go)
		if own, err = e.ownCache(ctx, d, snap, req); err != nil {
			return "", err
		}
	}
	share := false
	if forge == "" {
		if share, err = e.listCache(ctx, d, snap, req); err != nil {
			return "", err
		}
	}
	secrets := req.Secrets                      // of the service. Those of the server's own caches never leave it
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
	stats := BuildStats{DeploymentID: d.ID, EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID, ProjectID: snap.ProjectID, CacheInstance: snap.Bindings[KindCache], Started: time.Now(),
		Branch: snap.Git.Branch, Commit: snap.CommitSha, Architecture: archOf(snap)}
	names := map[string]string{}
	stale := "" // why an old cache may be to blame, when the log looks like it
	at, queued, over := e.placed(ctx, d, snap, clock)
	waits, again := false, e.retry(snap)
	again.had = new(time.Time)
	run := func(b builderv1connect.BuilderServiceClient) error {
		if waits { // the builder ended meanwhile, and its queue with it
			waits = false
			queued(0)
		}
		defer func() {
			if waits {
				*again.had = time.Now()
			}
		}()
		stream, err := b.Build(ctx, connect.NewRequest(req))
		if err != nil {
			return err
		}
		defer func() { _ = stream.Close() }()
		stats.Steps, stats.Cached, stats.StepList = 0, 0, nil // an attach replays the build from its first event
		ended := map[string]endedStep{}
		for stream.Receive() {
			msg := stream.Msg()
			switch ev := msg.Event.(type) {
			case *builderv1.BuildResponse_StepStarted:
				names[ev.StepStarted.StepId] = ev.StepStarted.Name
				e.logs(d.ResourceID, d.ID, "build", logmark.Step(ev.StepStarted.Name))
			case *builderv1.BuildResponse_Log:
				e.logs(d.ResourceID, d.ID, "build", strings.Split(strings.TrimRight(ev.Log.Text, "\n"), "\n")...)
				if stale == "" {
					stale = fixes.StaleCache(ev.Log.Text)
				}
			case *builderv1.BuildResponse_StepFinished:
				stats.finished(names[ev.StepFinished.StepId], ev.StepFinished, ended)
				if ev.StepFinished.Error != "" {
					e.logs(d.ResourceID, d.ID, "build", logmark.Color("red", "ERROR: "+ev.StepFinished.Error))
				}
			case *builderv1.BuildResponse_Result:
				result = ev.Result
			case *builderv1.BuildResponse_Hold:
				if err := e.Hold(ctx, req, ev.Hold); err != nil {
					return err
				}
			case *builderv1.BuildResponse_Waiting:
				waits = ev.Waiting.GetPlace() > 0
				queued(ev.Waiting.GetPlace())
			}
		}
		return stream.Err()
	}
	in := build.IsolatedBuild{Deployment: d.ID, Project: snap.ProjectID, Environment: d.EnvironmentID, Service: d.ResourceID, Log: func(l string) { e.logs(d.ResourceID, d.ID, "build", l) },
		Name: resName(snap), List: cfg.BuildList, Secrets: secrets, Tried: map[string]string{}, At: at, Share: share}
	if on := snap.BuildOn; on != nil {
		in.On, in.Anyway = on.Node, on.Anyway
	}
	err = retryUnavailable(ctx, again, func() error { return e.Isolate(ctx, in, id, b, req, run) })
	snap.BuiltOn = over() // ResultObserver asks for it
	if why := context.Cause(ctx); errors.Is(why, errCancelled) || errors.Is(why, context.DeadlineExceeded) {
		// Else it keeps its place in the queue, or goes on, until nobody has watched it for a while. After a restart of the server it is wanted again.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), build.StopTimeout(e.cfg))
		_, _ = b.Cancel(cctx, connect.NewRequest(&builderv1.CancelRequest{BuildId: req.BuildId}))
		cancel()
	}
	switch {
	case errors.Is(context.Cause(ctx), context.DeadlineExceeded):
		_, ferr := e.fail(context.WithoutCancel(ctx), d, domain.DeployFailed,
			fmt.Sprintf("Build timed out after %s. Speed it up (a build cache, a smaller context) or raise deploy.build.timeout.", timeout))
		return "", ferr
	case ctx.Err() != nil:
		return "", ctx.Err() // cancelled (abort, supersede, shutdown): the job sees the stored state
	case errors.As(err, new(*buildnodes.Nothing)):
		_, ferr := e.fail(ctx, d, domain.DeployFailed, err.Error())
		return "", ferr
	case err != nil:
		note := ""
		if stale = cmp.Or(stale, fixes.StaleCache(connectMsg(err))); stale != "" && forge == "" && own.Used() && !req.Cache.GetDisabled() {
			note = fixes.StaleNote(stale)
		}
		_, ferr := e.fail(ctx, d, domain.DeployFailed, "Build failed: "+connectMsg(err)+e.baseArchs(ctx, d, snap, connectMsg(err))+snap.hint+note)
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
	e.builtFresh(ctx, d, snap, own, img)
	if result.ExternalUrl != "" {
		e.logs(d.ResourceID, d.ID, "build", "Built elsewhere: "+result.ExternalUrl)
	}
	e.logs(d.ResourceID, d.ID, "build", "Build finished: "+img)
	if obs := ResultObserver; obs != nil { // base images and the image scan (scan_seam.go)
		obs(ctx, d, snap, img, result)
	}
	if obs := BuildObserver; obs != nil {
		stats.Duration = clock.ran()
		if stats.Node = placement.Server; forge != "" {
			stats.Node = ""
		} else if on := snap.BuiltOn; on != nil && on.Node != "" {
			stats.Node, stats.Emulated = on.Node, on.Emulated
		}
		stats.Changed, stats.ChangedTotal, stats.ChangedKnown = result.ChangedFiles, int(result.ChangedFilesTotal), result.ChangedFilesKnown
		obs(stats)
	}
	return img, nil
}

// noBuildRe is how a builder says that a base image lacks the processor (plugins/builder/internal/bk).
var noBuildRe = regexp.MustCompile(`(\S+) has no \w+ build\. Start FROM`)

// baseArchs names the processors that the base image of a failed build does have. "" when that is
// not why it failed, or the registry does not say.
func (e *Engine) baseArchs(ctx context.Context, d *domain.Deployment, snap *Snapshot, msg string) string {
	m := noBuildRe.FindStringSubmatch(msg)
	if m == nil || e.imageArchs == nil {
		return ""
	}
	if e.untrusted != nil {
		if fork, err := e.untrusted(ctx, e.st, d.EnvironmentID); fork || err != nil { // its code chose the image
			ctx = registry.ForFork(ctx)
		}
	}
	archs, err := e.imageArchs(ctx, snap.ProjectID, m[1])
	if err != nil || len(archs) == 0 {
		return ""
	}
	return ". " + m[1] + " has builds for " + strings.Join(archs, ", ")
}

// buildDone writes the last line of a build that worked, which ends every step
// still open in the log. d is as it was read when the build started: UpdatedAt
// is when it began, also after a restart of the server in the middle of it.
func (e *Engine) buildDone(d *domain.Deployment) {
	took := max(time.Since(d.UpdatedAt).Round(time.Second), time.Second)
	e.logs(d.ResourceID, d.ID, "build", logmark.Done("Build succeeded in "+took.String()))
}

// Isolate runs a build where builder.isolation wants it (D359): run as it is,
// or in a microVM that req then names. Everything that asks a builder for an
// image goes through here: when a microVM is asked for and there is none, the
// build fails and never runs beside the others. in needs its Deployment,
// Project, Environment, Reads and Log. The build gets its project's registry
// logins here too, unless its code comes from a fork. run reads the build from
// the builder it is given, which is b or one on another machine (choose). The
// builder does the work, or a forge, so a job has no place among jobs.workers
// meanwhile: builds that wait for others keep no deployment from going on.
func (e *Engine) Isolate(ctx context.Context, in build.IsolatedBuild, builder string, b builderv1connect.BuilderServiceClient, req *builderv1.BuildRequest, run func(builderv1connect.BuilderServiceClient) error) error {
	in.Chain = e.chain(in.Project, in.Environment)
	if req.Cache.GetMountNamespace() == "" { // no cache said whose build it is, and two projects must not share the folders of RUN --mount=type=cache
		if req.Cache == nil {
			req.Cache = &buildcachev1.CacheDescriptors{}
		}
		req.Cache.MountNamespace = in.Project + "/" + in.Environment + "/" + in.Service
	}
	e.noCacheFor(in, req)
	if in.Project != "" { // the resolver finds the workspace too, but goes on without it when it cannot
		p, err := e.st.GetProject(ctx, in.Project)
		if err != nil {
			return connect.NewError(connect.CodeUnavailable, fmt.Errorf("the project's settings could not be read, so nothing was built: %w. Try again", err))
		}
		in.Chain = append(in.Chain, config.Ref{Scope: config.ScopeWorkspace, ID: p.WorkspaceID})
	}
	if err := build.CheckIsolation(ctx, e.cfg, in.Chain, e.st.ListOverrides); err != nil {
		return err
	}
	var err error
	if e.untrusted != nil && in.Environment != "" {
		in.Untrusted, err = e.untrusted(ctx, e.st, in.Environment)
	}
	if err == nil {
		e.giveLogins(ctx, in, req)
	} else { // it may be a fork's, so not even those of the try before
		req.RegistryLogins = nil
		in.Log("Note: Kild could not read whether this code comes from a fork (" + err.Error() + "), so this build gets no registry logins. If a private base image is refused, deploy again")
	}
	return jobs.Aside(ctx, func() error { return e.choose(ctx, in, builder, b, req, run, err) })
}

// isolate is Isolate on this server, once in is complete. err is why nobody knows
// whether the code comes from a fork.
func (e *Engine) isolate(ctx context.Context, in build.IsolatedBuild, builder string, b builderv1connect.BuilderServiceClient, req *builderv1.BuildRequest, run func() error, err error) error {
	if _, vm := build.IsolationFor(e.cfg, in.Chain, true); !vm { // not even for the code of a fork
		return e.limited(ctx, in, builder, b, req, run)
	}
	if err != nil {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("whether this environment runs the code of a fork could not be read, so nothing was built: %w. Try again", err))
	}
	setting, vm := build.IsolationFor(e.cfg, in.Chain, in.Untrusted)
	component, forge := e.builds(builder)
	if !vm || forge != "" { // on the forge's machines nothing of the code runs here
		return e.limited(ctx, in, builder, b, req, run)
	}
	res, err := b.GetCapabilities(ctx, connect.NewRequest(&builderv1.GetCapabilitiesRequest{}))
	if err != nil {
		return connect.NewError(connect.CodeOf(err), fmt.Errorf("ask the builder %s whether it builds in a microVM: %s", component, connectMsg(err)))
	}
	if !res.Msg.GetCapabilities().GetIsolation() || e.isolator == nil {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s asks for a microVM, and the builder %s cannot build in one. Pick Dockerfile, Railpack or Nixpacks in the service's Build settings. %s",
			setting, component, build.WayOut(setting, in.Untrusted)))
	}
	build.DropLogins(req.Cache, e.cfg)
	in.ImageRef, in.Cache, in.Repository = req.ImageRef, req.Cache, e.imageRepo(&Snapshot{ProjectID: in.Project})
	if in.Untrusted && !strings.HasPrefix(in.ImageRef, registry.RefHost(e.cfg)+"/") {
		in.Log("Note: this code comes from a fork, so its microVM gets no login of " + in.Repository + " (deploy.build.image_repository). The push works only when that registry takes it without one")
	}
	return e.inMicroVM(ctx, &in, setting, req, run)
}

// inMicroVM runs one try of a build in a microVM of its own.
func (e *Engine) inMicroVM(ctx context.Context, in *build.IsolatedBuild, setting string, req *builderv1.BuildRequest, run func() error) error {
	vm, err := e.isolator.Start(ctx, *in)
	if err != nil {
		if connect.CodeOf(err) == connect.CodeFailedPrecondition {
			err = connect.NewError(connect.CodeFailedPrecondition, errors.New(connectMsg(err)+". "+build.WayOut(setting, in.Untrusted)))
		}
		return err
	}
	defer vm.Close()
	// A new id for every try: a builder answers an old one with what it kept of it, "connection lost" too.
	req.BuildId = in.Deployment + "." + vm.ID
	req.Isolation = &builderv1.Isolation{Address: vm.Address, CacheKeys: !in.Untrusted}
	if err := run(); err != nil {
		if ctx.Err() != nil {
			return err
		}
		return vm.Explain(ctx, err)
	}
	return nil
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

// listCache does with the build's caches what its build list says, or whoever asked
// to clear them after this one (D494, D495). share: another machine may use them too.
func (e *Engine) listCache(ctx context.Context, d *domain.Deployment, snap *Snapshot, req *builderv1.BuildRequest) (share bool, err error) {
	log := func(l string) { e.logs(d.ResourceID, d.ID, "build", l) }
	p, err := e.st.GetProject(ctx, snap.ProjectID)
	if err != nil {
		return false, fmt.Errorf("read the project for its build list: %w", err)
	}
	mode, err := e.builders.Lists().CacheOf(ctx, append(e.chain(snap.ProjectID, d.EnvironmentID), config.Ref{Scope: config.ScopeWorkspace, ID: p.WorkspaceID}), specOf(snap.Resource).Config.BuildList)
	switch {
	case snap.ClearCache || err == nil && mode == buildnodes.CacheClear:
		log("After this build, its machine deletes what only this service has in the build cache there")
		req.Cache.Clear, req.Cache.Exports = true, nil
		return false, nil
	case err != nil: // the choice of a machine waits until the lists are known
		log("Note: " + err.Error() + ". So this build keeps its cache to itself")
		return false, nil
	case mode != buildnodes.CacheShare || req.Cache.GetDisabled():
		return false, nil
	}
	if s := build.SharedCache(req.Cache, e.cfg); len(s.Exports) > 0 { // the environment has that cache already
		return true, nil
	}
	id, err := e.SharedCache(ctx)
	if err != nil {
		log("Note: this build keeps its cache to itself. " + err.Error())
		return false, nil
	}
	c := e.cacheFor(ctx, id, d, snap)
	if len(build.SharedCache(c, e.cfg).Exports) == 0 { // the log says why
		return false, nil
	}
	// A folder on this server has nothing that the server's BuildKit has not.
	folder := func(r *buildcachev1.CacheRef) bool { return r.GetType() == "local" }
	req.Cache.Imports = append(c.Imports, slices.DeleteFunc(req.Cache.Imports, folder)...)
	req.Cache.Exports = append(c.Exports, slices.DeleteFunc(req.Cache.Exports, folder)...)
	return true, nil
}

// SharedCache is the build cache through which machines share: a bc/registry that
// runs and is in Kild's own registry, as a machine gets no login for another one.
func (e *Engine) SharedCache(ctx context.Context) (string, error) {
	list, err := e.comps.Instances(ctx, KindCache)
	if err != nil {
		return "", fmt.Errorf("the build caches could not be read: %w", err)
	}
	pick, other := "", ""
	for _, ci := range list {
		if ci.Component != "bc/registry" || !ci.Enabled {
			continue
		}
		var c struct{ Registry string }
		_ = json.Unmarshal(ci.Config, &c) // it was checked before it was saved
		switch {
		case !build.InKild(cmp.Or(c.Registry, "127.0.0.1:5100"), e.cfg): // the component's own default
			other = ci.ID
		case pick == "" || ci.IsDefault:
			pick = ci.ID
		}
	}
	switch {
	case pick != "":
	case other != "":
		return "", fmt.Errorf("The build cache %s uses a registry of its own, and machines share through the one in Kild. Set its registry to %s, or add a second one", other, registry.RefHost(e.cfg)) //nolint:staticcheck // shown as it is
	default:
		return "", errors.New("Machines share through the component Registry build cache, and there is none. Add it on Settings, Components") //nolint:staticcheck // shown as it is
	}
	return pick, nil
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
type retry struct {
	every, budget time.Duration
	had           *time.Time // when the component last had the work in its queue: the budget starts again there. nil: it has none
}

func (e *Engine) retry(snap *Snapshot) retry {
	c := e.chain(snap.ProjectID, "")
	return retry{every: setRetryInterval.Get(e.cfg, c), budget: setRetryBudget.Get(e.cfg, c)}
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
		if r.had != nil && r.had.Add(r.budget).After(deadline) {
			deadline = r.had.Add(r.budget)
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
				for _, digest := range Digests(d) {
					live[digest] = true
				}
			}
			if list.Next == "" {
				return func(_, digest string) bool { return live[digest] }, nil
			}
			p.After = list.Next
		}
	}
}

// Digests are what a deployment needs of the registry: its image and its
// WebAssembly component.
func Digests(d *domain.Deployment) (out []string) {
	if _, digest, ok := strings.Cut(d.ImageDigest, "@"); ok {
		out = append(out, digest)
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
			out = append(out, sp.Function.Artifact.Manifest)
		}
	}
	return out
}
