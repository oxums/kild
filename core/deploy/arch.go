package deploy

// Architecture choice (D91, D12): a service's architecture setting, else its
// project's runtime.architecture, else the host's. A foreign one is built for
// that platform and run under QEMU through binfmt_misc on c/container
// (emulation on); the deployment is labelled emulated and its health check
// gets deploy.emulation.health_factor times longer, as emulated code runs
// several times slower.

import (
	"context"
	"runtime"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/slowhost"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

var (
	setArchitecture = config.NewEnum("runtime.architecture", "host", []string{"host", "amd64", "arm64", "riscv64"},
		config.Desc("Architecture", "The CPU architecture services build for and run on, unless a service picks its own. Host: the server's own. "+
			"Another one runs on nodes of that architecture. Without one it runs under emulation (QEMU) on the server's machine, which c/container allows only with its emulation setting on and the host's binfmt_misc handler installed; "+
			"emulated services are labelled \"emulated\" and run several times slower."),
		config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment))
	setEmulationFactor = config.NewFloat("deploy.emulation.health_factor", 3,
		config.Desc("Emulated health check allowance", "An emulated deployment (another architecture under QEMU) gets this many times the health check timeout, as emulated programs start several times slower."),
		config.Range(1, 20), config.StepOf(0.5), scoped)
)

// Architecture is the GOARCH-style architecture r deploys for.
func (e *Engine) Architecture(r *domain.Resource, projectID, envID string) string {
	if a := strings.TrimSpace(specOf(r).Config.Architecture); a != "" && a != "default" {
		return a
	}
	if a := setArchitecture.Get(e.cfg, e.chain(projectID, envID)); a != "" && a != "host" {
		return a
	}
	return runtime.GOARCH
}

// Emulates lists the architectures that a container backend runs under emulation; none when it does not say.
// backend "" is the one that a service of doc gets when it names none itself.
func (e *Engine) Emulates(ctx context.Context, chain config.Chain, doc *domain.Document, backend string) []string {
	ctx, cancel := context.WithTimeout(ctx, SetAskTimeout.Get(e.cfg, config.Instance))
	defer cancel()
	if backend == "" {
		var err error
		if backend, _, err = e.resolve(ctx, chain, doc, &domain.Resource{}, KindContainer); err != nil {
			return nil
		}
	}
	c, err := e.comps.Container(backend)
	if err != nil {
		return nil
	}
	res, err := c.GetCapabilities(ctx, connect.NewRequest(&containerv1.GetCapabilitiesRequest{}))
	if err != nil {
		return nil
	}
	var out []string
	for _, a := range res.Msg.GetCapabilities().GetEmulatedArchitectures() {
		out = append(out, strings.ToLower(strings.TrimPrefix(a.String(), "ARCHITECTURE_")))
	}
	return out
}

// archOf is the snapshot's architecture; deployments made before D91 ran on the host's.
// A node of another architecture is no place for them (place.go): "host" is the server's own, on every machine.
func archOf(snap *Snapshot) string {
	if snap.Architecture != "" {
		return snap.Architecture
	}
	return runtime.GOARCH
}

// stretch is t, times runtime.slow_host_factor, and times deploy.emulation.health_factor for an emulated deployment.
//
// shortcut: the factor of the server also counts for its nodes: a fast node only waits longer for what is broken.
func (e *Engine) stretch(snap *Snapshot, t time.Duration) time.Duration {
	t = slowhost.Stretch(e.cfg, t)
	if !snap.Emulated {
		return t
	}
	return time.Duration(float64(t) * max(1, setEmulationFactor.Get(e.cfg, e.chain(snap.ProjectID, ""))))
}
