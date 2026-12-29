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

func (e *Engine) wakeAllowed(ctx context.Context, depID string) error {
	g, ok := wakeGuards.Load(e)
	if !ok {
		return nil
	}
	d, err := e.st.GetDeployment(ctx, depID)
	if err != nil {
		return err
	}
	if d.State == domain.DeployActive {
		return nil // somebody woke it already
	}
	return g.(WakeGuard)(ctx, d.EnvironmentID, d.ResourceID)
}
