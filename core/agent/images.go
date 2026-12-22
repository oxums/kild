package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/namespaces"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/image"

	"github.com/lu2000luk/kild/core/initsys"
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
				". Install it (apt-get install -y containerd, or your distribution's package) and start it: " + initsys.Host().Hint("enable", "containerd"))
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

// imageNamespaces are the other containerd namespaces that hold Kild's
// images: those of the agent's c/container-flavoured instances on the same
// containerd (c/gvisor keeps sandboxes in kild-gvisor, c/microvm in kild-microvm). Never Docker's or
// Kubernetes': only namespaces an instance of this agent is configured with.
func (a *Agent) imageNamespaces(ctx context.Context) []string {
	own, addr := setNamespace.Get(a.cfg, config.Instance), setContainerd.Get(a.cfg, config.Instance)
	var out []string
	for _, snap := range a.host.List() {
		if snap.Component != "c/container" && snap.Component != "c/gvisor" && snap.Component != "c/microvm" {
			continue
		}
		rc, err := a.host.Config(ctx, snap.ID)
		if err != nil {
			continue
		}
		var c struct {
			Namespace         string `json:"namespace"`
			ContainerdAddress string `json:"containerdAddress"`
		}
		if json.Unmarshal(rc.Config, &c) != nil || c.Namespace == "" || c.Namespace == own ||
			c.ContainerdAddress != "" && c.ContainerdAddress != addr || slices.Contains(out, c.Namespace) {
			continue
		}
		out = append(out, c.Namespace)
	}
	return out
}

// inImageNamespace scopes ctx to ns, one ListImages reports ("": the agent's own).
func (a *Agent) inImageNamespace(ctx context.Context, ns string) (context.Context, error) {
	if ns == "" || ns == setNamespace.Get(a.cfg, config.Instance) {
		return ctx, nil
	}
	if !slices.Contains(a.imageNamespaces(ctx), ns) {
		return ctx, fmt.Errorf("containerd namespace %q holds no Kild images: no c/container, c/gvisor or c/microvm instance of this agent uses it. "+
			"List the images and their namespaces with `kild agent images ls`", ns)
	}
	return namespaces.WithNamespace(ctx, ns), nil
}
