package gates

import (
	"context"
	"strings"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
)

// SetScan installs the image scan's verdict (core/scan, D203) behind Check,
// and as the deploy engine's image gate, asked again at Deploying once a
// built image's digest is known. Call before jobs start.
func (g *Gates) SetScan(f deploy.GateFunc) {
	g.scan = f
	if g.o.Deploy != nil {
		g.o.Deploy.SetImageGate(f)
	}
}

// scanVerdict asks the scan when the image is known now: a deployment that
// reuses or rolls back to an image, or one pinned by digest. A deployment
// that builds or pulls a tag is judged at Deploying instead.
func (g *Gates) scanVerdict(ctx context.Context, d *domain.Deployment, snap *deploy.Snapshot) (deploy.GateVerdict, error) {
	if g.scan == nil || d.ImageDigest == "" && !strings.Contains(snap.Image, "@sha256:") {
		return deploy.GateVerdict{}, nil
	}
	return g.scan(ctx, d, snap)
}
