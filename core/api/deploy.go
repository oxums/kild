package api

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/store"
	"github.com/oxums/kild/core/telemetry"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	livev1 "github.com/oxums/kild/gen/kild/live/v1"
	"github.com/oxums/kild/sdk/go/sim"
)

// Deployments run on the deploy engine (core/deploy), which drives the
// component instances bound to each resource through their contracts: the
// fakes in development and tests, the real components on a server. This file
// wires it to the API: creating deployments, and the status events every
// deployment change carries.

var (
	setFakeLogEvery = config.NewDuration("deploy.fake.runtime_log_interval", 1500*time.Millisecond,
		config.Desc("Simulated request log interval", "How often a running fake service writes a request log line while someone watches its logs."),
		config.UnitOf("ms"), config.Range(50, 600_000))
	setMetricsEvery = config.NewDuration("live.metrics.interval", time.Second,
		config.Desc("Metrics sample interval", "How often env.<id>.metrics samples are sent while someone watches."), config.UnitOf("ms"), config.Range(100, 600_000))
	setWiresEvery = config.NewDuration("live.wires.interval", time.Second,
		config.Desc("Wire traffic sample interval", "How often env.<id>.wires samples are sent while someone watches."), config.UnitOf("ms"), config.Range(100, 600_000))
)

// newEngine builds the deploy engine on the server's store, jobs and components.
func (s *Server) newEngine() *deploy.Engine {
	comps := &deploy.HostComponents{Host: s.host, Store: s.st, Agent: s.agent, Nodes: s.nodes, Mesh: s.mesh, Fleet: s.fleet, Logins: s.regLogins()}
	s.isolator = s.newIsolator(comps) // builds in microVMs (build_isolation.go, D359)
	return deploy.New(deploy.Options{
		Store: s.st, Config: s.cfg, Jobs: s.jobs, Version: s.version, Logger: s.log,
		Components: comps,
		Fleet:      s.fleet,
		Isolator:   s.isolator,
		Limiter:    s.limiter,
		Builders:   s.builders,
		Untrusted:  fromFork,
		Logins:     s.regLogins(),             // registry logins of the project (ops_registry_logins.go, D372)
		Logs:       s.watchOOM(s.logs.append), // right-sizing hears out-of-memory kills (ops_insight.go, D214)
		Admit:      s.admitDeployment,         // quotas and component grants (ops_team_init.go)
		Pull:       s.publishPull,
		Redact: func(resID, text string) string { // set once telemetry is wired (telemetry.go)
			if s.logs.redact == nil {
				return text
			}
			return s.logs.redact(resID, "", text)
		},
		ImageArchs: s.imageArchs,
		ImageLayers: func(_ context.Context, ref string) ([]string, error) {
			repo, digest, ok := deploy.LocalImage(s.cfg, ref)
			if !ok || s.cache.reg == nil {
				return nil, fmt.Errorf("%s is not in Kild's registry", ref)
			}
			return s.cache.reg.ImageLayers(repo, digest)
		},
		ReadLog: func(ctx context.Context, instance, handle string, w *containerv1.Workload) { // set once telemetry is wired
			if s.obs != nil && s.obs.coll != nil {
				s.obs.coll.ReadToEnd(ctx, instance, handle, w)
			}
		},
		Events: func(ctx context.Context, tx store.Tx, kind string, d *domain.Deployment) ([]domain.Event, error) {
			st, err := s.statusEvent(ctx, tx, d.EnvironmentID, d.ResourceID)
			if err != nil {
				return nil, err
			}
			return []domain.Event{st, store.NewEvent(ctx, domain.TopicEnv(d.EnvironmentID), kind, d.ID, deploymentView(d))}, nil
		},
	})
}

// publishPull sends a starting deployment's image pull to env.<id> watchers
// (ephemeral, kind "deployment.pull", typed kild.live.v1.ImagePull).
func (s *Server) publishPull(envID string, p deploy.PullState) {
	s.bus.PublishEphemeral(domain.Event{Topic: domain.TopicEnv(envID), Kind: "deployment.pull", SubjectID: p.DeploymentID, Time: time.Now(), Data: livePull(p)})
}

// publishSandboxPull sends a starting sandbox's image pull to env.<id> watchers
// (ephemeral, kind "sandbox.pull", typed kild.live.v1.ImagePull with resourceId the sandbox's id).
func (s *Server) publishSandboxPull(envID string, p deploy.PullState) {
	s.bus.PublishEphemeral(domain.Event{Topic: domain.TopicEnv(envID), Kind: "sandbox.pull", SubjectID: p.ResourceID, Time: time.Now(), Data: livePull(p)})
}

func livePull(p deploy.PullState) *livev1.ImagePull {
	out := &livev1.ImagePull{DeploymentId: p.DeploymentID, ResourceId: p.ResourceID, Image: p.Image, Phase: p.Phase,
		DoneBytes: p.DoneBytes, TotalBytes: p.TotalBytes, SavedBytes: p.SavedBytes, SavedFrom: p.SavedFrom, LayersUnknown: uint32(max(p.LayersUnknown, 0)), BytesPerSec: p.BytesPerSec, EtaMs: p.EtaMs, //nolint:gosec // a layer count
		StartedAtMs: p.StartedAt.UnixMilli(), Cached: p.Cached, Error: p.Error, Reason: p.Reason, To: p.To}
	if p.FinishedAt != nil {
		out.FinishedAtMs = p.FinishedAt.UnixMilli()
	}
	for _, l := range p.Layers {
		out.Layers = append(out.Layers, &livev1.PullLayer{Id: l.ID, Status: l.Status, Current: l.Current, Total: l.Total, From: l.From})
	}
	return out
}

// createDeployment starts a deployment of one resource of a revision (inside tx).
func (s *Server) createDeployment(ctx context.Context, tx store.Tx, env *domain.Environment, revision int64, doc *domain.Document, resID, title string) (*domain.Deployment, error) {
	return s.deployRequest(ctx, tx, deploy.Request{Env: env, Doc: doc, Revision: revision, Resource: resID, Title: title})
}

func (s *Server) deployRequest(ctx context.Context, tx store.Tx, req deploy.Request) (*domain.Deployment, error) {
	if req.Build() { // somebody wants a build
		return s.deploy.Create(ctx, tx, req)
	}
	// Only reloadable file content changed: rewrite it in the serving deployment instead (P2b, deploy/sharedfiles.go).
	if d, ok, err := s.deploy.LiveReload(ctx, tx, req); ok || err != nil {
		return d, err
	}
	return s.deploy.Create(ctx, tx, req)
}

// statusChange is the resource.status payload (kild.live.v1.StatusChange as JSON).
type statusChange struct {
	ResourceID         string `json:"resourceId"`
	DeploymentID       string `json:"deploymentId"`
	State              string `json:"state"`
	Message            string `json:"message,omitempty"`
	LastDeployFailed   bool   `json:"lastDeployFailed,omitempty"`
	FailedDeploymentID string `json:"failedDeploymentId,omitempty"`
	Restarting         bool   `json:"restarting,omitempty"`
	BlockedBy          string `json:"blockedBy,omitempty"`
}

// statusEvent reads a resource's newest and serving deployments (two queries)
// and returns its resource.status event: the same status the view shows.
func (s *Server) statusEvent(ctx context.Context, ops store.Ops, envID, resID string) (domain.Event, error) {
	latest, err := ops.LatestDeployments(ctx, envID)
	if err != nil {
		return domain.Event{}, err
	}
	serving, err := ops.ServingDeployments(ctx, envID)
	if err != nil {
		return domain.Event{}, err
	}
	sc := statusChange{ResourceID: resID}
	if v := resourceStatus(latest[resID], serving[resID], s.deploy.Restarting(resID)); v != nil {
		sc.DeploymentID, sc.State, sc.Message = v.DeploymentID, string(v.State), v.Message
		sc.LastDeployFailed, sc.FailedDeploymentID, sc.Restarting = v.LastDeployFailed, v.FailedDeploymentID, v.Restarting
		sc.BlockedBy = blockedBy(latest[resID], latest, serving)
	}
	return store.NewEvent(ctx, domain.TopicEnv(envID), "resource.status", resID, sc), nil
}

// cfgNum reads a number from a resource's config (JSON numbers are float64).
func cfgNum(cfg map[string]any, key string) float64 {
	v, _ := cfg[key].(float64)
	return v
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// sortedKeys returns a map's keys in order.
func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}

// ---- simulated metrics (stateless in time, so history and live agree) ----

type sample struct {
	CPU                 float64
	Mem, MemLimit, Swap uint64
	Rx, Tx              uint64
	DiskUsed, DiskLimit uint64
	Pids                uint32 // real stats only (the simulation leaves them 0)
	IORead, IOWrite     uint64
	GPUs                []telemetry.GPU
}

func metricsAt(resID string, r *domain.Resource, t time.Time, running bool) sample {
	sp := specOf(r)
	limit := uint64(1 * gib)
	if v, ok := sp.Config["memoryLimit"].(float64); ok && v > 0 {
		limit = uint64(v)
	}
	if !running {
		return sample{MemLimit: limit}
	}
	seed := sim.Seed(resID)
	base := 0.12
	if r.Kind == domain.KindDatabase {
		base = 0.06
	}
	cpu := base + 0.8*sim.Bursty(seed, t, 90*time.Second)
	if c := cfgNum(sp.Config, "cpuLimit"); c > 0 {
		cpu = min(cpu, c)
	}
	mem := float64(limit) * (0.18 + 0.25*sim.Smooth(seed+1, t, 10*time.Minute))
	rx := 2_000 + 400_000*sim.Bursty(seed+2, t, 40*time.Second)
	tx := 1_500 + 250_000*sim.Bursty(seed+3, t, 45*time.Second)
	// Speed limits (bytes/s, 0 = unlimited) cap the fake traffic; net/bridge shapes the real thing (D47).
	if c := cfgNum(sp.Config, "ingressLimit"); c > 0 {
		rx = min(rx, c)
	}
	if c := cfgNum(sp.Config, "egressLimit"); c > 0 {
		tx = min(tx, c)
	}
	return sample{CPU: cpu, Mem: uint64(mem), MemLimit: limit, Rx: uint64(rx), Tx: uint64(tx)}
}

func wireAt(a, b string, t time.Time) (uint64, uint64) {
	return uint64(500 + 120_000*sim.Bursty(sim.Seed(a+">"+b), t, 30*time.Second)),
		uint64(300 + 60_000*sim.Bursty(sim.Seed(b+">"+a), t, 35*time.Second))
}
