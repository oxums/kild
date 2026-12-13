package deploy

import (
	"context"

	"github.com/lu2000luk/kild/core/domain"
)

// Seams for the web terminal, the file browser and the SSH gateway
// (core/terminal, core/filebrowser, core/sshgw): they reach the same
// component instances the engine deploys with.

// Components is how the engine reaches component instances.
func (e *Engine) Components() Components { return e.comps }

// VolumeKey is the volume driver's id of a volume resource in an environment.
func VolumeKey(envID, resID string) string { return volumeKey(envID, resID) }

// DefaultVolumeDriver is the volume driver instance an environment's volumes
// get when no running deployment names one: the document's bindings, then the
// configured defaults, the way a deployment would pick it.
func (e *Engine) DefaultVolumeDriver(ctx context.Context, env *domain.Environment, doc *domain.Document) (string, error) {
	b, err := e.bindings(ctx, e.chain(env.ProjectID, env.ID), doc, &domain.Resource{})
	if err != nil {
		return "", err
	}
	return b[KindVolume], nil
}
