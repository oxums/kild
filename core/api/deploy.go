package api

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/sdk/go/sim"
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
	return deploy.New(deploy.Options{
		Store: s.st, Config: s.cfg, Jobs: s.jobs, Version: s.version, Logger: s.log,
		Components: &deploy.HostComponents{Host: s.host, Store: s.st, Agent: s.agent},
		Logs:       s.logs.append,
		Admit:      s.admitDeployment, // quotas and component grants (ops_team_init.go)
		Events: func(ctx context.Context, tx store.Tx, kind string, d *domain.Deployment) ([]domain.Event, error) {
			st, err := s.statusEvent(ctx, tx, d.EnvironmentID, d.ResourceID)
			if err != nil {
				return nil, err
			}
			return []domain.Event{st, store.NewEvent(ctx, domain.TopicEnv(d.EnvironmentID), kind, d.ID, deploymentView(d))}, nil
		},
	})
}

// createDeployment starts a deployment of one resource of a revision (inside tx).
func (s *Server) createDeployment(ctx context.Context, tx store.Tx, env *domain.Environment, revision int64, doc *domain.Document, resID, title string) (*domain.Deployment, error) {
	// Only reloadable file content changed: rewrite it in the serving deployment instead (P2b, deploy/sharedfiles.go).
	if d, ok, err := s.deploy.LiveReload(ctx, tx, deploy.Request{Env: env, Doc: doc, Revision: revision, Resource: resID, Title: title}); ok || err != nil {
		return d, err
	}
	return s.deploy.Create(ctx, tx, deploy.Request{Env: env, Doc: doc, Revision: revision, Resource: resID, Title: title})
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
	Mem, MemLimit       uint64
	Rx, Tx              uint64
	DiskUsed, DiskLimit uint64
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
