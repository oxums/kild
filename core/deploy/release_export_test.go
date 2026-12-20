package deploy

import (
	"context"
	"encoding/json"
	"time"

	"github.com/lu2000luk/kild/core/domain"
)

// Test hooks into the release machine (release_test.go).

// DriveAt runs one tick of release id as if the clock read now.
func (e *Engine) DriveAt(ctx context.Context, id string, now time.Time) error {
	r, err := e.loadRollout(ctx, e.st, id)
	if err != nil {
		return err
	}
	return e.drive(ctx, r, now)
}

// TickAt runs the release tick job for generation gen.
func (e *Engine) TickAt(ctx context.Context, id string, gen int64) error {
	raw, _ := json.Marshal(tickArgs{ID: id, Gen: gen})
	return e.releaseTickJob(ctx, &domain.Job{Args: raw})
}

// Replicas is how many replicas deployment id runs now (0: the service's count).
func (e *Engine) Replicas(id string) int {
	e.rel.mu.Lock()
	defer e.rel.mu.Unlock()
	return e.rel.replicas[id]
}

var (
	Judge          = judge
	CanaryReplicas = canaryReplicas
)
