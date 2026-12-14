package deploy

import (
	"fmt"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// setProgressEvery paces the "still waiting" lines a starting deployment
// writes, so a long image preparation or health check never looks stuck.
var setProgressEvery = config.NewDuration("deploy.start.progress_interval", 15*time.Second,
	config.Desc("Start progress interval", "While a deployment waits for its image or its health check, how often the deploy log says what it is waiting for. 0 turns these lines off."),
	config.UnitOf("ms"), config.Range(0, 600_000), scoped)

func (e *Engine) progressEvery(snap *Snapshot) time.Duration {
	return setProgressEvery.Get(e.cfg, e.chain(snap.ProjectID, ""))
}

// waitNote says what a starting deployment is waiting for: its replicas to run
// (image pull and file preparation, until prepLeft runs out) or, once all run,
// their health check (until healthLeft runs out).
func waitNote(running, ready, n int, waited, prepLeft, healthLeft time.Duration, healthPath string, port int) string {
	r := func(d time.Duration) string { return max(d, 0).Round(time.Second).String() }
	if running < n {
		return fmt.Sprintf("Still preparing: %d of %d replica(s) running after %s (pulling the image, preparing its files or starting the process; gives up in %s)",
			running, n, r(waited), r(prepLeft))
	}
	if healthPath != "" && port > 0 {
		return fmt.Sprintf("Waiting for the health check: %d of %d replica(s) answer 200 on %s port %d (%s so far, gives up in %s)",
			ready, n, healthPath, port, r(waited), r(healthLeft))
	}
	return fmt.Sprintf("Waiting for %d of %d replica(s) to report healthy (%s so far, gives up in %s)", n-ready, n, r(waited), r(healthLeft))
}
