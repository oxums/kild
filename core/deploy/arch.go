package deploy

// Architecture choice (D91, D12): a service's architecture setting, else its
// project's runtime.architecture, else the host's. A foreign one is built for
// that platform and run under QEMU through binfmt_misc on a machine where that
// is on (c/container, D391); the deployment is labelled emulated and its health check
// gets deploy.emulation.health_factor times longer, as emulated code runs
// several times slower.

import (
	"context"
	"runtime"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/slowhost"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

var (
	setArchitecture = config.NewEnum("runtime.architecture", "host", []string{"host", "amd64", "arm64", "riscv64"},
		config.Desc("Architecture", "The CPU architecture services build for and run on, unless a service picks its own. Host: the server's own. "+
			"Another one runs on nodes of that architecture. Without one it runs under emulation (QEMU) on a machine where that is turned on (Settings → Nodes); "+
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

// EmulatedWork is a service that runs emulated on a machine.
type EmulatedWork struct{ Architecture, Name, ProjectID, EnvironmentID, ResourceID string }

// EmulatedOn lists what runs emulated, by machine (placement.Server for the
// server's own), in one query.
func (e *Engine) EmulatedOn(ctx context.Context) (map[string][]EmulatedWork, error) {
	archs := map[string]string{placement.Server: runtime.GOARCH}
	if e.fleet != nil {
		if !e.fleet.Book.Loaded() {
			return nil, errNotLoaded
		}
		for _, n := range e.fleet.List() {
			archs[n.ID] = n.Arch
		}
	}
	out := map[string][]EmulatedWork{}
	for page := (store.Page{Limit: 500}); ; {
		list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{Unfinished: true}, page)
		if err != nil {
			return nil, err
		}
		for _, d := range list.Items {
			snap := ReadSnapshot(d)
			if snap.Foreign {
				continue
			}
			on := []string{placement.Server}
			if e.fleet != nil {
				if rows := e.fleet.Book.Of(d.ID); len(rows) > 0 {
					on = nil
					for _, r := range rows {
						on = append(on, r.Node)
					}
				}
			}
			slices.Sort(on)
			for _, node := range slices.Compact(on) {
				w := EmulatedWork{archOf(&snap), "", snap.ProjectID, d.EnvironmentID, d.ResourceID}
				if a := archs[node]; a == "" || a == w.Architecture || slices.ContainsFunc(out[node], func(x EmulatedWork) bool { // an old and a new deployment of it
					return x.ResourceID == w.ResourceID && x.EnvironmentID == w.EnvironmentID && x.Architecture == w.Architecture
				}) {
					continue
				}
				if snap.Resource != nil {
					w.Name = snap.Resource.Name
				}
				out[node] = append(out[node], w)
			}
		}
		if list.Next == "" {
			return out, nil
		}
		page.After = list.Next
	}
}
