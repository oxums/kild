package deploy

import (
	"context"
	"sync"

	"github.com/lu2000luk/kild/core/domain"
)

// Wake guard (envlife seam, core/api/ops_envs_sleep.go): a sleep schedule
// decides whether a request may wake a sleeping service during sleep hours.
// Kept in its own file and map so engine.go stays untouched.

// WakeGuard returns nil to let a request wake the resource, or an error
// (shown to the client) to keep it asleep.
type WakeGuard func(ctx context.Context, envID, resID string) error

var wakeGuards sync.Map // *Engine → WakeGuard

// SetWakeGuard installs the guard asked before a request wakes a deployment.
func (e *Engine) SetWakeGuard(g WakeGuard) { wakeGuards.Store(e, g) }

func (e *Engine) wakeAllowed(ctx context.Context, d *domain.Deployment) error {
	if d.State != domain.DeploySleeping && !Kept(d) {
		return nil // somebody woke it already, or it cannot be woken
	}
	if Kept(d) { // also while it is awake, or it would never get to its rest
		if stop, err := e.down(ctx, d.EnvironmentID, d.ResourceID); err != nil {
			return err
		} else if stop != nil {
			return stop
		}
		if f := e.yields(d); f != nil {
			return f
		}
	}
	g, ok := wakeGuards.Load(e)
	if !ok {
		return nil
	}
	return g.(WakeGuard)(ctx, d.EnvironmentID, d.ResourceID)
}
