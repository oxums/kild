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

// setProgressMax caps the gap between those lines: each one waits twice as
// long as the one before, so a 20-minute image copy writes ~15 lines, not 80.
var setProgressMax = config.NewDuration("deploy.start.progress_max_interval", 2*time.Minute,
	config.Desc("Start progress longest interval", "The gap between \"still waiting\" lines doubles each time, up to this. Set it to the start progress interval to keep them evenly spaced."),
	config.UnitOf("ms"), config.Range(0, 3_600_000), scoped)

// What starting replicas do once their image is pulled (waitNote's stage).
const (
	stageCreating = "the image is ready; setting up the container"
	stageStarting = "the image is ready; starting the container"
)

func (e *Engine) progressEvery(snap *Snapshot) time.Duration {
	return setProgressEvery.Get(e.cfg, e.chain(snap.ProjectID, ""))
}

func (e *Engine) progressMax(snap *Snapshot) time.Duration {
	return setProgressMax.Get(e.cfg, e.chain(snap.ProjectID, ""))
}

// nextGap doubles the gap between progress lines, up to most (never below the first gap).
func nextGap(gap, most time.Duration) time.Duration {
	return max(min(gap*2, most), gap)
}

// waitNote says what a starting deployment is waiting for: its replicas to run
// (image pull and file preparation, until prepLeft runs out) or, once all run,
// their health check (until healthLeft runs out). stage names the step the
// replicas are in when the backend reported its pull ("" when it did not).
func waitNote(running, ready, n int, waited, prepLeft, healthLeft time.Duration, healthPath string, port int, stage string) string {
	r := func(d time.Duration) string { return max(d, 0).Round(time.Second).String() }
	if running < n {
		if stage == "" {
			stage = "pulling the image, preparing its files or starting the process"
		}
		return fmt.Sprintf("Still preparing: %d of %d replica(s) running after %s (%s; gives up in %s)", running, n, r(waited), stage, r(prepLeft))
	}
	if healthPath != "" && port > 0 {
		return fmt.Sprintf("Waiting for the health check: %d of %d replica(s) answer 200 on %s port %d (%s so far, gives up in %s)",
			ready, n, healthPath, port, r(waited), r(healthLeft))
	}
	return fmt.Sprintf("Waiting for %d of %d replica(s) to report healthy (%s so far, gives up in %s)", n-ready, n, r(waited), r(healthLeft))
}
