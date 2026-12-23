package api

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"

	"github.com/lu2000luk/kild/core/build"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/previews"
	"github.com/lu2000luk/kild/core/store"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// newIsolator wires the builds in microVMs (builder.isolation, D359) to the
// registry, the egress policy and the data directory.
func (s *Server) newIsolator(comps *deploy.HostComponents) *build.Isolator {
	if s.dataDir == "" { // tests without a data directory
		return nil
	}
	return &build.Isolator{Config: s.cfg, Comps: comps, Dir: filepath.Join(s.dataDir, "buildvm"), Log: s.log.With("area", "build"),
		Registry: func() (http.Handler, string, string) { // set after New (SetRegistry)
			if s.cache.reg == nil {
				return nil, "", ""
			}
			user, password := s.cache.reg.Credentials()
			return s.cache.reg.Handler(), user, password
		},
		Egress: func(ctx context.Context, projectID, envID string) (*networkv1.EgressPolicy, error) {
			if deploy.EgressPolicy == nil { // read at call time, as for sandboxes
				return nil, nil
			}
			return deploy.EgressPolicy(ctx, projectID, envID, nil)
		},
		Memory: func() uint64 {
			h, err := deploy.ReadHostMemory()
			if err != nil {
				return 0
			}
			return h.TotalBytes
		},
	}
}

// fromFork is deploy.Options.Untrusted: a fork's preview runs code nobody on
// the team wrote, whatever is built there.
func fromFork(ctx context.Context, ops store.Ops, envID string) (bool, error) {
	p, err := previews.Get(ctx, ops, envID)
	if errors.Is(err, previews.ErrNotPreview) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return p.Fork, nil
}
