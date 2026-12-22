package deploy

import (
	"context"
	"errors"
	"time"

	"github.com/lu2000luk/kild/core/activator"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// ErrNotServing is Address's answer for a service with no active or
// sleeping deployment (never deployed, paused, crashed, or deleted).
var ErrNotServing = errors.New("the service has no running deployment")

// WakeTimeout is how long a request waits for a sleeping service (deploy.sleep.wake_timeout).
func WakeTimeout(cfg *config.Resolver) time.Duration { return setWakeTimeout.Get(cfg, config.Instance) }

// Address is where a service answers HTTP on port, for a queue's push
// delivery (D207): the active deployment, or the sleeping one, woken first
// (the wake is the caller's wait, not a delivery attempt). Sleep schedules
// that forbid a wake answer with their reason.
func (e *Engine) Address(ctx context.Context, envID, resID string, port int) (string, error) {
	d, err := e.serving(ctx, envID, resID, domain.DeployActive)
	if errors.Is(err, store.ErrConflict) {
		d, err = e.serving(ctx, envID, resID, domain.DeploySleeping)
	}
	if errors.Is(err, store.ErrConflict) {
		return "", ErrNotServing
	}
	if err != nil {
		return "", err
	}
	return e.wakeTarget(ctx, activator.Key{Deployment: d.ID, Port: port, Proto: "http"})
}
