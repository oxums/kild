package deploy

// The image scan seam (P3b scan, D203, D204). The deploy gate (deps_gate.go)
// is asked at Queued, before a build, when a built image's digest is not
// known yet; the image gate is asked again at the start of Deploying, once
// it is. A deployment it holds stays in Deploying with the reason as its
// message (Deploying cannot go back to Waiting) and its job is run again
// after deploy.image_gate.recheck. ResultObserver hands each finished build
// to core/scan (the bill of materials and base images it reported).

import (
	"context"
	"strconv"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/store"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

var setImageGateRecheck = config.NewDuration("deploy.image_gate.recheck", 5*time.Second,
	config.Desc("Held for the image scan: re-check", "How often a deployment held at Deploying for its image's scan (policy block) checks whether the scan finished."),
	config.UnitOf("ms"), config.Range(500, 600_000), config.IsAdvanced())

// ResultObserver, when set (once, at startup), is told about every build
// that produced an image, before the deployment moves on.
var ResultObserver func(ctx context.Context, d *domain.Deployment, snap *Snapshot, image string, res *builderv1.BuildResult)

// SetImageGate installs the gate asked once the image is known. Call before jobs start.
func (e *Engine) SetImageGate(f GateFunc) { e.imageGate = f }

// holdForImage asks the image gate; held: the deployment must not start now
// (it failed, or waits with its job scheduled again).
func (e *Engine) holdForImage(ctx context.Context, d *domain.Deployment, snap *Snapshot) (bool, error) {
	if e.imageGate == nil || d.State != domain.DeployDeploying {
		return false, nil
	}
	v, err := e.imageGate(ctx, d, snap)
	if err != nil {
		return true, err
	}
	if v.Fail != "" {
		e.logs(d.ResourceID, d.ID, "stderr", v.Fail)
		_, err := e.fail(ctx, d, domain.DeployFailed, v.Fail)
		return true, err
	}
	if !v.Wait {
		return false, nil
	}
	at := v.Until
	if at.IsZero() {
		at = time.Now().Add(setImageGateRecheck.Get(e.cfg, config.Instance))
	}
	err = e.st.Tx(ctx, func(tx store.Tx) error {
		if d.Message != v.Reason {
			cur := *d
			cur.Message = v.Reason
			if err := tx.UpdateDeploymentProgress(ctx, &cur); err != nil {
				return err
			}
			evs, err := e.eventsFor(ctx, tx, "deployment.updated", &cur)
			if err != nil {
				return err
			}
			if err := tx.Emit(evs...); err != nil {
				return err
			}
		}
		// Its own key per time: the job running now holds JobRun's usual key.
		_, err := jobs.Enqueue(ctx, tx, e.cfg, JobRun, jobArgs{DeploymentID: d.ID},
			jobs.UniqueKey("imagegate:"+d.ID+":"+strconv.FormatInt(at.UnixMilli(), 10)), jobs.At(at))
		return err
	})
	return true, err
}
