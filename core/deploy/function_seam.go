package deploy

import (
	"context"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/logmark"
)

// Isolate-tier functions (P3, functions agent; docs/10 "Function runners"):
// a function resource whose runner is f/workerd, f/deno or f/fake runs inside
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
)

func isolate(snap *Snapshot) bool {
	return IsolateFunction != nil && DeployIsolate != nil && snap.Resource != nil && snap.Resource.Kind == domain.KindFunction && IsolateFunction(snap.Resource)
}

// stepIsolate is stepQueued for an isolate function: gates, then straight to Deploying.
func (e *Engine) stepIsolate(ctx context.Context, d *domain.Deployment, snap *Snapshot) (bool, error) {
	if wait, err := e.checkGate(ctx, d, snap); wait || err != nil {
		return true, err
	}
	for _, w := range snap.Warnings {
		e.logs(d.ResourceID, d.ID, "system", "Warning: "+w)
	}
	_, err := e.transition(ctx, d, domain.DeployDeploying, "start", "Deploying")
	return false, err
}

// deployIsolate is deploy for an isolate function.
func (e *Engine) deployIsolate(ctx context.Context, d *domain.Deployment, snap *Snapshot) error {
	env, err := e.openEnv(ctx, d, snap.Env, snap.SecretEnv)
	if err != nil {
		_, ferr := e.fail(ctx, d, domain.DeployFailed, err.Error())
		return ferr
	}
	e.logs(d.ResourceID, d.ID, "system", logmark.Step("Deploying the function on its runner"))
	msg, err := DeployIsolate(ctx, d, snap.Resource, env)
	if err != nil {
		return err
	}
	if msg != "" {
		_, ferr := e.fail(ctx, d, domain.DeployFailed, msg)
		return ferr
	}
	e.logs(d.ResourceID, d.ID, "system", "Running on the runner: switching triggers to this deployment")
	return e.cutover(ctx, d, snap, "Running")
}

// RunEnv opens a deployment's run environment (sealed values opened), for
// core/functions to put an isolate deployment back on a runner that lost it.
func (e *Engine) RunEnv(ctx context.Context, d *domain.Deployment) (map[string]string, error) {
	snap := ReadSnapshot(d)
	return e.openEnv(ctx, d, snap.Env, snap.SecretEnv)
}
