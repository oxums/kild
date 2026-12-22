package deploy

// Architecture choice (D91, D12): a service's architecture setting, else its
// project's runtime.architecture, else the host's. A foreign one is built for
// that platform and run under QEMU through binfmt_misc on c/container
// (emulation on); the deployment is labelled emulated and its health check
// gets deploy.emulation.health_factor times longer, as emulated code runs
// several times slower.

import (
	"runtime"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
)

var (
	setArchitecture = config.NewEnum("runtime.architecture", "host", []string{"host", "amd64", "arm64", "riscv64"},
		config.Desc("Architecture", "The CPU architecture services build for and run on, unless a service picks its own. Host: the server's own. "+
			"Another one runs under emulation (QEMU), which c/container allows only with its emulation setting on and the host's binfmt_misc handler installed; "+
			"emulated services are labelled \"emulated\" and run several times slower."),
		config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment))
	setEmulationFactor = config.NewFloat("deploy.emulation.health_factor", 3,
		config.Desc("Emulated health check allowance", "An emulated deployment (another architecture under QEMU) gets this many times the health check timeout, as emulated programs start several times slower."),
		config.Range(1, 20), config.StepOf(0.5), scoped)
)

// architecture is the GOARCH-style architecture r deploys for.
func (e *Engine) architecture(r *domain.Resource, projectID, envID string) string {
	if a := strings.TrimSpace(specOf(r).Config.Architecture); a != "" && a != "default" {
		return a
	}
	if a := setArchitecture.Get(e.cfg, e.chain(projectID, envID)); a != "" && a != "host" {
		return a
	}
	return runtime.GOARCH
}

// archOf is the snapshot's architecture; deployments made before D91 ran on the host's.
// shortcut: services run on the server's own machine, so its GOARCH is right; read the node's once they can run on nodes (placement, D356). Sandboxes name no architecture, so each node pulls its own.
func archOf(snap *Snapshot) string {
	if snap.Architecture != "" {
		return snap.Architecture
	}
	return runtime.GOARCH
}

// stretch is t, times deploy.emulation.health_factor for an emulated deployment.
func (e *Engine) stretch(snap *Snapshot, t time.Duration) time.Duration {
	if !snap.Emulated {
		return t
	}
	return time.Duration(float64(t) * max(1, setEmulationFactor.Get(e.cfg, e.chain(snap.ProjectID, ""))))
}
