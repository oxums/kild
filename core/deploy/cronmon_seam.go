package deploy

import (
	"context"
	"strings"
	"time"
)

// CronJob returns a cron service's schedule and run timeout from its active
// deployment (core/cronmon watches it). ErrNoCron when it has none.
func (e *Engine) CronJob(ctx context.Context, projectID, envID, resID string) (schedule string, timeout time.Duration, err error) {
	d, err := e.cronDeployment(ctx, envID, resID)
	if err != nil {
		return "", 0, err
	}
	snap := ReadSnapshot(d)
	cfg := specOf(snap.Resource).Config
	timeout = setCronMax.Get(e.cfg, e.chain(projectID, envID))
	if cfg.CronTimeout > 0 {
		timeout = seconds(cfg.CronTimeout)
	}
	return strings.TrimSpace(cfg.CronSchedule), timeout, nil
}
