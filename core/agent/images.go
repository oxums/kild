package agent

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	containerd "github.com/containerd/containerd/v2/client"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/image"
)

// imageService connects to containerd on first use, so an agent whose
// containerd is down still starts and reports it through GetInfo.
type imageService struct {
	cfg *config.Resolver
	log *slog.Logger

	mu     sync.Mutex
	client *containerd.Client
	svc    *image.Service
}

func newImageService(cfg *config.Resolver, log *slog.Logger) *imageService {
	return &imageService{cfg: cfg, log: log}
}

func (s *imageService) get(ctx context.Context) (*image.Service, context.Context, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ns := setNamespace.Get(s.cfg, config.Instance)
	if s.svc == nil {
		addr := setContainerd.Get(s.cfg, config.Instance)
		cl, err := containerd.New(addr, containerd.WithDefaultNamespace(ns))
		if err == nil {
			_, err = cl.Version(ctx)
		}
		if err != nil {
			if cl != nil {
				_ = cl.Close()
			}
			return nil, ctx, errors.New("containerd is not reachable at " + addr + ": " + err.Error() +
				". Install and start it: apt-get install -y containerd && systemctl enable --now containerd")
		}
		s.client = cl
		s.svc = image.New(image.Options{Client: cl, MaxConcurrentDownloads: setPullConcurrency.Get(s.cfg, config.Instance),
			MinFreeBytes: uint64(setPullMinFree.Get(s.cfg, config.Instance) * (1 << 30))})
	}
	return s.svc, ctx, nil
}

func (s *imageService) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client != nil {
		_ = s.client.Close()
	}
}
