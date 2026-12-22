package deploy

import (
	"context"

	"github.com/lu2000luk/kild/core/domain"
)

// Seams for core/backup (P2 backup agent): staged restores create the new
// volume under the id a deployment will lease (VolumeKey, access.go), and run throwaway workloads on
// the component instances a deployment of the target would use.

// ResourceBindings resolves the component instance of every kind for one
// resource of doc, the way a deployment of it would (resource, environment,
// deploy.instance.<kind>, default instance, only instance). A volume's are
// those of the service that mounts it.
func (e *Engine) ResourceBindings(ctx context.Context, env *domain.Environment, doc *domain.Document, resID string) (map[string]string, error) {
	r := doc.Resources[resID]
	if r != nil && r.Kind == domain.KindVolume {
		r = mountedBy(doc)[resID]
	}
	if r == nil {
		r = &domain.Resource{}
	}
	return e.bindings(ctx, e.chain(env.ProjectID, env.ID), doc, r)
}
