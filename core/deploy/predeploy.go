package deploy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/logmark"
	"github.com/lu2000luk/kild/core/placement"
)

// The pre-deploy command (Railway's "pre-deploy command", Heroku's release
// phase, Render's pre-deploy): runs once per deployment, after the image is
// ready and before any replica starts, so the running deployment keeps
// serving the whole time. It runs the new image with the new variables and
// files, on the private network (database migrations reach the database),
// without volumes (docs/05: volumes are mounted at start only). A non-zero
// exit, a start failure or a timeout fails the deployment with the command's
// last output; nothing about traffic changes.
//
// Resumable: the step is recorded on the deployment ("predeploy" while
// running, "predeployed" after success) and the run's workload id is stable,
// so a server that crashes mid-run adopts the run instead of starting it twice.

var setPreDeployTimeout = config.NewDuration("deploy.predeploy.timeout", 10*time.Minute,
	config.Desc("Pre-deploy command timeout", "A pre-deploy command still running after this long is stopped and its deployment fails, unless the service sets its own timeout."),
	config.UnitOf("ms"), config.Range(1000, 24*3_600_000), scoped)

const (
	stepPreDeploy   = "predeploy"
	stepPreDeployed = "predeployed"
)

// preDeploy runs the command if the service has one. done=false: the
// deployment failed (recorded); stop.
func (e *Engine) preDeploy(ctx context.Context, d *domain.Deployment, snap *Snapshot) (*domain.Deployment, bool, error) {
	cfg := specOf(snap.Resource).Config
	cmd := strings.TrimSpace(cfg.PreDeployCommand)
	if cmd == "" || d.Step == stepPreDeployed {
		return d, true, nil
	}
	limit := setPreDeployTimeout.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID))
	if cfg.PreDeployTimeout > 0 {
		limit = seconds(cfg.PreDeployTimeout)
	}
	if d.Step != stepPreDeploy {
		cur := *d
		cur.Step, cur.Message = stepPreDeploy, "Running the pre-deploy command"
		if err := e.st.UpdateDeploymentProgress(ctx, &cur); err != nil {
			return d, false, err
		}
		d = &cur
		e.publish(ctx, d)
	}
	e.logs(d.ResourceID, d.ID, "system", logmark.Step(fmt.Sprintf("Running the pre-deploy command (up to %s): %s", limit, cmd)))
	bare := *snap
	bare.noGPU = true // the version that still serves may have the only one
	r, err := e.runTask(ctx, d, &bare, task{ID: d.ID + "-predeploy", Kind: "predeploy", Command: cmd, Limit: limit, NoMounts: true})
	if errors.Is(err, errTaskSetup) {
		_, ferr := e.failOn(ctx, d, placement.Server, domain.DeployFailed, "Could not prepare the pre-deploy command: "+strings.TrimPrefix(err.Error(), errTaskSetup.Error()+": "))
		return d, false, ferr
	}
	if err != nil {
		return d, false, err // retried by the job runner; the run is adopted
	}
	if !r.ok() {
		msg := preDeployFailure(cmd, r, limit)
		_, ferr := e.failOn(ctx, d, r.Node, domain.DeployFailed, msg) // not always where its replicas go: it has no volume
		return d, false, ferr
	}
	e.logs(d.ResourceID, d.ID, "system", r.describe("predeploy"))
	cur := *d
	cur.Step, cur.Message = stepPreDeployed, "Pre-deploy command done"
	if err := e.st.UpdateDeploymentProgress(ctx, &cur); err != nil {
		return d, false, err
	}
	return &cur, true, nil
}

// preDeployFailure explains a failed pre-deploy command: what, why, how to fix.
func preDeployFailure(cmd string, r taskResult, limit time.Duration) string {
	var b strings.Builder
	switch {
	case r.Failed && r.TimedOut:
		fmt.Fprintf(&b, "The pre-deploy command `%s` was still running after %s and could not be stopped: %s", cmd, limit, strings.TrimSuffix(r.Message, "."))
	case r.Failed:
		fmt.Fprintf(&b, "The pre-deploy command could not start (%s). Check that the image has /bin/sh and the command exists in it", firstOf(r.Message, "the backend reported a failure"))
	case r.TimedOut:
		fmt.Fprintf(&b, "The pre-deploy command `%s` was still running after %s and was stopped. Make it finish sooner, or raise preDeployTimeout in Settings → Deploy (default deploy.predeploy.timeout)", cmd, limit)
	default:
		fmt.Fprintf(&b, "The pre-deploy command `%s` exited with code %d after %s", cmd, r.ExitCode, r.Took.Round(time.Second))
	}
	b.WriteString(", so this deployment stopped before any traffic moved; the running deployment keeps serving.")
	if len(r.Tail) > 0 {
		b.WriteString(" Last output: " + strings.Join(r.Tail, " ⏎ "))
	}
	if !r.Failed && !r.TimedOut {
		b.WriteString(" Fix the command (Settings → Deploy → Pre-deploy command) or what it runs, and deploy again.")
	}
	return b.String()
}
