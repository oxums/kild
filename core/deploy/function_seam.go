package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/lu2000luk/kild/core/activator"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/logmark"
	"github.com/lu2000luk/kild/core/store"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Isolate-tier functions (P3, functions agent; docs/10 "Function runners"):
// a function resource whose runner is f/workerd, f/deno, f/wasm or f/fake runs inside
// the runner's runtime process, not in a container. Its deployment skips the
// build and the container steps and asks core/functions to deploy it on the
// runner instead, then goes Active like any other. Process-tier functions
// (f/oci, f/source) carry an image or an inline Dockerfile in their spec and
// deploy as services do. Set by core/functions; nil: every function deploys
// as a service.
var (
	// IsolateFunction reports whether a function resource runs in the isolate tier.
	IsolateFunction func(r *domain.Resource) bool
	// DeployIsolate deploys one on its runner with its resolved variables.
	// fail is the explanation when it cannot run (the deployment fails);
	// err is for transient trouble (the job retries).
	DeployIsolate func(ctx context.Context, d *domain.Deployment, r *domain.Resource, env map[string]string) (fail string, err error)

	// FetchFunction is how an isolate function's code is fetched at deploy
	// time when its source is a repository file or a build's output (D121);
	// nil: its code is in the snapshot already (Manual, or a rollback).
	FetchFunction func(r *domain.Resource) *FetchPlan
	// FetchedFunction reads the code out of the image the fetch built and
	// returns the resource as the deployment runs it (its files, entry and
	// where they came from); notes go to the build log, fail explains why the
	// code cannot be used and how to fix it.
	FetchedFunction func(ctx context.Context, snap *Snapshot, plan *FetchPlan, image string) (r *domain.Resource, notes []string, fail string)

	// FunctionEndpoint is where routers send an isolate function's domains:
	// core/functions' gateway, a loopback listener that invokes the function
	// (as core/activator stands in for sleeping services). "" when it can't
	// listen; nil: isolate functions get routes without endpoints.
	FunctionEndpoint func(d *domain.Deployment) string
)

// FunctionHeader names the function a gateway request is for, as
// "<environment id>/<resource id>". Routers set it on function routes,
// replacing whatever a client sent.
const FunctionHeader = "X-Kild-Function"

// functionEndpoints are an isolate function's route endpoints: the gateway
// while a deployment serves (Active, or Draining during its overlap; DRAINING
// once it stops), none while one is on its way or failed, so the building
// and deploy failed pages still show.
func functionEndpoints(d *domain.Deployment, snap *Snapshot, state ingressv1.EndpointState, deadline int64) []*ingressv1.Endpoint {
	if d.State != domain.DeployActive && d.State != domain.DeployDraining {
		return nil
	}
	addr := ""
	switch {
	case staticSite(snap): // kild static-serve (static_seam.go)
		if StaticEndpoint != nil {
			addr = StaticEndpoint()
		}
	case FunctionEndpoint != nil:
		addr = FunctionEndpoint(d)
	}
	if addr == "" {
		return nil
	}
	return []*ingressv1.Endpoint{{Address: addr, State: state, DrainDeadlineMs: deadline, Weight: 1, DeploymentId: d.ID}}
}

// FetchPlan is the build that fetches a function's code: a repository built
// by a builder (an inline Dockerfile that copies one path, or the project's
// own build), then Dir read out of the image.
type FetchPlan struct {
	ResourceID       string // whose code it is (set by the engine, as are the next two)
	EnvironmentID    string
	DeploymentID     string
	Pull             bool // nothing to build: FetchedFunction pulls it from a registry itself
	Compile          bool // nothing to fetch: FetchedFunction compiles the function's own files (D363)
	Repo, Branch     string
	Builder          string // the builder setting, as a service's (empty: the default builder)
	RootDirectory    string
	DockerfileInline string
	Dir              string // the file or folder of the image that is the code
	What             string // for the log: "src/worker.ts of github.com/o/r@main"
	Hint             string // appended to a failed build's message: what to check
}

// addFunctionRoutes routes an isolate function's domains to the gateway: its
// web domains on one route (<id>:fn, target ports ignored), its tunnel
// domains on one per exposure (<id>:fn:x:<exposure>, TLS off), each naming
// the function in FunctionHeader. Route rules may target it too (ups).
// WebSockets and streamed answers pass when its runner can do them.
func (e *Engine) addFunctionRoutes(t *ingressv1.RouteSnapshot, d *domain.Deployment, snap *Snapshot, eps []*ingressv1.Endpoint, ups map[string][]*ingressv1.Endpoint) {
	cfg := specOf(snap.Resource).Config
	ups[d.ResourceID] = append(ups[d.ResourceID], eps...)
	timeout := uint32(setRouteTimeout.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID)).Milliseconds())
	var hosts, vias []string
	tunnels := map[string][]string{}
	target := "" // the generated domain: routers check custom domains' DNS against it
	for _, dm := range cfg.Domains {
		if dm.Kind == "generated" && target == "" {
			target = dm.Host
		}
		switch {
		case dm.Host == "" || dm.Kind == "tcp" || dm.Kind == "udp":
		case dm.Kind == DomainTunnel:
			if dm.Exposure == "" {
				continue
			}
			if tunnels[dm.Exposure] == nil {
				vias = append(vias, dm.Exposure)
			}
			tunnels[dm.Exposure] = append(tunnels[dm.Exposure], strings.ToLower(dm.Host))
		default:
			hosts = append(hosts, dm.Host)
		}
	}
	add := func(id string, hosts []string, mk func(*ingressv1.HttpRoute)) {
		for _, r := range t.HttpRoutes {
			if r.Id == id {
				r.Endpoints = append(r.Endpoints, eps...)
				return
			}
		}
		hn, hv := routeHeader(snap, d) // X-Kild-Function, or a static site's X-Kild-Site
		r := &ingressv1.HttpRoute{Id: id, Hosts: hosts, ResourceId: d.ResourceID, TimeoutMs: timeout, Endpoints: append([]*ingressv1.Endpoint(nil), eps...),
			RequestHeaders: map[string]string{hn: hv}}
		mk(r)
		t.HttpRoutes = append(t.HttpRoutes, r)
	}
	id := d.ResourceID + ":fn"
	if staticSite(snap) {
		id = d.ResourceID + ":site"
	}
	if len(hosts) > 0 {
		add(id, hosts, func(r *ingressv1.HttpRoute) { r.DnsTarget = target })
	}
	for _, via := range vias {
		add(id+":x:"+via, tunnels[via], func(r *ingressv1.HttpRoute) {
			r.Tls, r.Exposure = &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_OFF}, via
		})
	}
}

// functionRuleTargets makes router rules that route to an isolate function
// work (D126): the rule's target is the gateway, so it names the function
// in FunctionHeader as the function's own routes do (routers set it,
// replacing whatever a client sent), and the hosts of every route whose
// rules send requests there are remembered for RuleHosts, which the gateway
// accepts for that function besides its own domains.
func (e *Engine) functionRuleTargets(tables map[string]*ingressv1.RouteSnapshot, fnIDs map[string][2]string) {
	hosts := map[string][]string{}
	for _, t := range tables {
		for _, r := range t.HttpRoutes {
			for id, tg := range r.RuleTargets {
				v, ok := fnIDs[id]
				if !ok || tg == nil {
					continue
				}
				tg.RequestHeaders = map[string]string{v[0]: v[1]} // a static site's target names it with SiteHeader
				for _, h := range r.Hosts {
					hosts[id] = append(hosts[id], strings.ToLower(h))
				}
			}
		}
	}
	e.pub.mu.Lock()
	e.pub.ruleHosts = hosts
	e.pub.mu.Unlock()
}

// RuleHosts are the hosts whose router rules route to the isolate function
// resID, as of the last route table computed: the gateway serves it on
// those too.
func (e *Engine) RuleHosts(resID string) []string {
	e.pub.mu.Lock()
	defer e.pub.mu.Unlock()
	return e.pub.ruleHosts[resID]
}

// FunctionHosts are the hosts addFunctionRoutes routes for a snapshot (its
// web and tunnel domains), lower-case: the gateway serves only these.
func FunctionHosts(snap *Snapshot) []string {
	var out []string
	for _, dm := range specOf(snap.Resource).Config.Domains {
		if dm.Host != "" && dm.Kind != "tcp" && dm.Kind != "udp" && (dm.Kind != DomainTunnel || dm.Exposure != "") {
			out = append(out, strings.ToLower(dm.Host))
		}
	}
	return out
}

// Isolate reports whether snap runs without a container: in its function runner, or as files of a static site.
func Isolate(snap *Snapshot) bool { return isolate(snap) }

func isolate(snap *Snapshot) bool {
	return staticSite(snap) || // a static site goes the same way (static_seam.go)
		IsolateFunction != nil && DeployIsolate != nil && snap.Resource != nil && snap.Resource.Kind == domain.KindFunction && IsolateFunction(snap.Resource)
}

// stepIsolate is stepQueued for an isolate function: gates, then Building
// when its code is fetched from a repository or a build, else straight to Deploying.
func (e *Engine) stepIsolate(ctx context.Context, d *domain.Deployment, snap *Snapshot) (bool, error) {
	if wait, err := e.checkGate(ctx, d, snap); wait || err != nil {
		return true, err
	}
	for _, w := range snap.Warnings {
		e.logs(d.ResourceID, d.ID, "system", "Warning: "+w)
	}
	if plan := fetchPlan(snap); plan != nil {
		if staticSite(snap) {
			e.logs(d.ResourceID, d.ID, "build", logmark.Step("Building the site: "+plan.What))
			_, err := e.transition(ctx, d, domain.DeployBuilding, "build", "Building")
			return false, err
		}
		what, msg := "Fetching the function's code: ", "Fetching code"
		if plan.Compile {
			what, msg = "Compiling the function: ", "Compiling"
		}
		e.logs(d.ResourceID, d.ID, "build", logmark.Step(what+plan.What))
		_, err := e.transition(ctx, d, domain.DeployBuilding, "build", msg)
		return false, err
	}
	if staticSite(snap) && StaticFiles(snap.Resource) == "" { // uploads only: serve the live deployment's files again
		if done, err := e.staticAdopt(ctx, d, snap); done || err != nil {
			return true, err
		}
	}
	_, err := e.transition(ctx, d, domain.DeployDeploying, "start", "Deploying")
	return false, err
}

func fetchPlan(snap *Snapshot) *FetchPlan {
	if staticSite(snap) {
		if StaticFetch == nil || StaticFetched == nil {
			return nil
		}
		return StaticFetch(snap.Resource)
	}
	if FetchFunction == nil || FetchedFunction == nil {
		return nil
	}
	return FetchFunction(snap.Resource)
}

// fetchIsolate is Building for an isolate function (D121): the builder
// builds the fetch (the services' build path: source credentials, logs,
// timeout, cancellation), its image is read, and the files it holds are
// written into the deployment's snapshot with the image, so the deployment,
// its rollbacks and a runner that lost it run exactly this code.
func (e *Engine) fetchIsolate(ctx context.Context, d *domain.Deployment, snap *Snapshot) (bool, error) {
	plan := fetchPlan(snap)
	if plan == nil { // fetched already (resumed after it was stored)
		_, err := e.transition(ctx, d, domain.DeployDeploying, "start", "Deploying")
		return false, err
	}
	plan.ResourceID, plan.EnvironmentID, plan.DeploymentID = d.ResourceID, d.EnvironmentID, d.ID
	fetched, what, img := FetchedFunction, "Reading the function's code out of the image", ""
	if staticSite(snap) {
		fetched, what = StaticFetched, "Storing the site's files from the build"
	}
	if plan.Compile {
		what = "" // it says what it does itself
	} else if plan.Pull {
		what = "Pulling the function's code from its registry"
	} else {
		spec, err := json.Marshal(map[string]any{
			"source": map[string]string{"repo": plan.Repo, "branch": plan.Branch},
			"config": map[string]string{"builder": plan.Builder, "rootDirectory": plan.RootDirectory, "dockerfileInline": plan.DockerfileInline},
		})
		if err != nil {
			return true, err
		}
		fs := *snap
		fs.Resource = &domain.Resource{Kind: domain.KindService, Name: snap.Resource.Name, Bindings: snap.Resource.Bindings, Spec: spec}
		fs.Repo, fs.RepoURL = strings.TrimPrefix(strings.TrimPrefix(plan.Repo, "https://"), "http://"), ""
		fs.Git.Branch, fs.hint = plan.Branch, plan.Hint
		img, err = e.build(ctx, d, &fs)
		if err != nil || img == "" {
			return true, err // failed and recorded, or retried
		}
	}
	if what != "" {
		e.logs(d.ResourceID, d.ID, "build", logmark.Step(what))
	}
	r, notes, fail := fetched(ctx, snap, plan, img)
	for _, n := range notes {
		e.logs(d.ResourceID, d.ID, "build", "Note: "+n)
	}
	if fail != "" {
		_, err := e.fail(ctx, d, domain.DeployFailed, fail)
		return true, err
	}
	e.buildDone(d)
	snap.Resource = r
	raw, err := json.Marshal(snap)
	if err != nil {
		return true, err
	}
	err = e.st.Tx(ctx, func(tx store.Tx) error {
		if err := tx.SetDeploymentSnapshot(ctx, d.ID, raw); err != nil {
			return err
		}
		cur := *d
		cur.ImageDigest, cur.Message = img, "Code fetched"
		if plan.Compile {
			cur.Message = "Compiled"
		}
		if err := tx.UpdateDeploymentProgress(ctx, &cur); err != nil {
			return err
		}
		_, err := e.transitionTx(ctx, tx, &cur, domain.DeployDeploying, "start", "Deploying")
		return err
	})
	return false, err
}

// deployIsolate is deploy for an isolate function.
func (e *Engine) deployIsolate(ctx context.Context, d *domain.Deployment, snap *Snapshot) error {
	if staticSite(snap) {
		return e.deployStatic(ctx, d, snap) // static_seam.go
	}
	env, err := e.openEnv(ctx, d, snap.Env, snap.SecretEnv)
	if err != nil {
		_, ferr := e.fail(ctx, d, domain.DeployFailed, err.Error())
		return ferr
	}
	e.logs(d.ResourceID, d.ID, "system", logmark.Step("Deploying the function on its runner"))
	e.markRestarting(swapping(d.ResourceID), 1) // the runner may end what runs before cutover says so (Ended)
	defer e.markRestarting(swapping(d.ResourceID), -1)
	msg, err := DeployIsolate(ctx, d, snap.Resource, env)
	if err != nil {
		return err
	}
	if msg != "" {
		_, ferr := e.fail(ctx, d, domain.DeployFailed, msg)
		return ferr
	}
	e.logs(d.ResourceID, d.ID, "system", logmark.Step("Running on the runner: switching triggers to this deployment"))
	return e.cutover(ctx, d, snap, "Running")
}

// startIsolate puts an old version of a function that is kept for its workflow
// runs on its runner, beside the new one (core/functions gives it an id of its own).
func (e *Engine) startIsolate(ctx context.Context, d *domain.Deployment, snap *Snapshot) *activator.Failure {
	env, err := e.openEnv(ctx, d, snap.Env, snap.SecretEnv)
	msg := ""
	if err == nil {
		msg, err = DeployIsolate(ctx, d, snap.Resource, env)
	}
	if err != nil {
		msg = connectMsg(err)
	}
	if msg == "" {
		return nil
	}
	return &activator.Failure{Reason: "start", Visitor: visitorText("start"), Err: errors.New(msg)}
}

// RunEnv opens a deployment's run environment (sealed values opened), for
// core/functions to put an isolate deployment back on a runner that lost it.
func (e *Engine) RunEnv(ctx context.Context, d *domain.Deployment) (map[string]string, error) {
	snap := ReadSnapshot(d)
	return e.openEnv(ctx, d, snap.Env, snap.SecretEnv)
}
