package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/sdk/go/sim"
)

// The P0 deploy pipeline: applied revisions become deployments that move
// Queued → Building → Deploying → Active on a simulated backend, with log
// lines, as a durable job (resumes from the stored state after a restart).
//
// shortcut: deployments are simulated here; P1 drives the default c/* and b/*
// component instances through their contracts instead.

const jobDeploy = "deploy.fake"

var (
	setFakeQueue = config.NewDuration("deploy.fake.queue_time", 400*time.Millisecond,
		config.Desc("Simulated queue time", "How long a fake deployment waits in Queued."), config.UnitOf("ms"), config.Range(0, 600_000))
	setFakeBuild = config.NewDuration("deploy.fake.build_time", 4*time.Second,
		config.Desc("Simulated build time", "How long a fake build takes (resources built from a repository)."), config.UnitOf("ms"), config.Range(0, 3_600_000))
	setFakeDeploy = config.NewDuration("deploy.fake.deploy_time", 2*time.Second,
		config.Desc("Simulated deploy time", "How long a fake deployment takes to start and pass its health check."), config.UnitOf("ms"), config.Range(0, 3_600_000))
	setFakeCrash = config.NewFloat("deploy.fake.crash_rate", 0,
		config.Desc("Simulated crash rate", "Chance (0–1) that a fake deployment crashes after starting. A resource's simulateCrash setting forces it."),
		config.Range(0, 1), config.StepOf(0.05))
	setFakeBuildFail = config.NewFloat("deploy.fake.build_failure_rate", 0,
		config.Desc("Simulated failed deploy rate", "Chance (0–1) that a fake build (or image pull) fails. A resource's simulateBuildFailure setting forces it."),
		config.Range(0, 1), config.StepOf(0.05))
	setFakeRestart = config.NewDuration("deploy.fake.restart_time", 2500*time.Millisecond,
		config.Desc("Simulated restart time", "How long a fake restart keeps a service in Restarting."), config.UnitOf("ms"), config.Range(0, 600_000))
	setFakeLogEvery = config.NewDuration("deploy.fake.runtime_log_interval", 1500*time.Millisecond,
		config.Desc("Simulated request log interval", "How often a running fake service writes a request log line while someone watches its logs."),
		config.UnitOf("ms"), config.Range(50, 600_000))
	setMetricsEvery = config.NewDuration("live.metrics.interval", time.Second,
		config.Desc("Metrics sample interval", "How often env.<id>.metrics samples are sent while someone watches."), config.UnitOf("ms"), config.Range(100, 600_000))
	setWiresEvery = config.NewDuration("live.wires.interval", time.Second,
		config.Desc("Wire traffic sample interval", "How often env.<id>.wires samples are sent while someone watches."), config.UnitOf("ms"), config.Range(100, 600_000))
)

type deployArgs struct {
	DeploymentID string `json:"deploymentId"`
	Op           string `json:"op,omitempty"` // "" deploy, "teardown", "restart"
	ResourceID   string `json:"resourceId,omitempty"`
	EnvID        string `json:"envId,omitempty"`
}

// createDeployment stores a queued deployment, enqueues its job and publishes it (inside tx).
func (s *Server) createDeployment(ctx context.Context, tx store.Tx, envID, resID string, revision int64, r *domain.Resource, meta deploymentMeta, rollbackOf string) (*domain.Deployment, error) {
	meta.Resource = r
	if sp := specOf(r); sp.Source != nil && sp.Source.Repo != "" {
		meta.RepoURL = "https://" + sp.Source.Repo
		if meta.CommitSha == "" {
			meta.CommitSha = fmt.Sprintf("%07x", rand.Uint32()&0xfffffff)
		}
	}
	meta.Node = "fake-node-1"
	d := &domain.Deployment{EnvironmentID: envID, ResourceID: resID, Revision: revision, State: domain.DeployQueued,
		Snapshot: mustJSON(meta), TriggeredBy: store.Actor(ctx), RollbackOf: rollbackOf, Message: "Queued"}
	if err := tx.CreateDeployment(ctx, d); err != nil {
		return nil, err
	}
	if _, err := jobs.Enqueue(ctx, tx, s.cfg, jobDeploy, deployArgs{DeploymentID: d.ID}, jobs.UniqueKey("deploy:"+d.ID)); err != nil {
		return nil, err
	}
	st, err := s.statusEvent(ctx, tx, envID, resID)
	if err != nil {
		return nil, err
	}
	return d, tx.Emit(store.NewEvent(ctx, domain.TopicEnv(envID), "deployment.created", d.ID, deploymentView(d)), st)
}

// teardown enqueues removal of a deleted resource's running deployment.
func (s *Server) teardown(ctx context.Context, tx store.Tx, envID, resID string) error {
	_, err := jobs.Enqueue(ctx, tx, s.cfg, jobDeploy, deployArgs{Op: "teardown", ResourceID: resID, EnvID: envID}, jobs.UniqueKey("teardown:"+resID))
	return err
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
	if v := resourceStatus(latest[resID], serving[resID], s.restarts.has(resID)); v != nil {
		sc.DeploymentID, sc.State, sc.Message = v.DeploymentID, string(v.State), v.Message
		sc.LastDeployFailed, sc.FailedDeploymentID, sc.Restarting = v.LastDeployFailed, v.FailedDeploymentID, v.Restarting
	}
	return store.NewEvent(ctx, domain.TopicEnv(envID), "resource.status", resID, sc), nil
}

// restartSet is which resources are restarting on the fake backend.
//
// shortcut: in memory and simulated; P1 reads the restart from the c/* component's workload state.
type restartSet struct {
	mu  sync.Mutex
	ids map[string]int // resource id -> restarts in flight
}

func (r *restartSet) has(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ids[id] > 0
}

func (r *restartSet) add(id string, n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ids == nil {
		r.ids = map[string]int{}
	}
	if r.ids[id] += n; r.ids[id] <= 0 {
		delete(r.ids, id)
	}
}

// restart simulates restarting a resource's serving deployment: Restarting
// for deploy.fake.restart_time, with log lines, then back to Running.
func (s *Server) restart(ctx context.Context, envID, resID string, d *domain.Deployment, by string) error {
	s.restarts.add(resID, 1)
	publish := func(ctx context.Context) error {
		return s.st.Tx(ctx, func(tx store.Tx) error {
			ev, err := s.statusEvent(ctx, tx, envID, resID)
			if err != nil {
				return err
			}
			return tx.Emit(ev)
		})
	}
	if err := publish(ctx); err != nil {
		s.restarts.add(resID, -1)
		return err
	}
	s.logs.append(resID, d.ID, "system", "Restart requested by "+by, "Stopping container (SIGTERM)")
	time.AfterFunc(setFakeRestart.Get(s.cfg, config.Instance), func() {
		s.restarts.add(resID, -1)
		s.logs.append(resID, d.ID, "system", "Starting container")
		s.logs.append(resID, d.ID, "stdout", startupLine(&domain.Resource{}))
		ctx := store.WithActor(context.Background(), "system")
		if err := publish(ctx); err != nil {
			s.log.Warn("restart: publish status", "resource", resID, "err", err)
		}
	})
	return nil
}

// transition moves a deployment and publishes the status and the deployment in the same transaction.
func (s *Server) transition(ctx context.Context, d *domain.Deployment, to domain.DeploymentState, step, msg string) (*domain.Deployment, error) {
	var out *domain.Deployment
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		var err error
		out, err = tx.TransitionDeployment(ctx, d.ID, d.State, to, step, msg)
		if err != nil {
			return err
		}
		st, err := s.statusEvent(ctx, tx, d.EnvironmentID, d.ResourceID)
		if err != nil {
			return err
		}
		return tx.Emit(st, store.NewEvent(ctx, domain.TopicEnv(d.EnvironmentID), "deployment.updated", d.ID, deploymentView(out)))
	})
	return out, err
}

// runDeployment is the job handler. Each step re-reads the stored state, so
// a job resumed after a crash continues where it stopped.
func (s *Server) runDeployment(ctx context.Context, job *domain.Job) error {
	var a deployArgs
	if err := json.Unmarshal(job.Args, &a); err != nil {
		return jobs.Permanent(err)
	}
	ctx = store.WithActor(ctx, "system")
	switch a.Op {
	case "teardown":
		return s.runTeardown(ctx, a.EnvID, a.ResourceID, "", 0)
	}
	for {
		d, err := s.st.GetDeployment(ctx, a.DeploymentID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if d.State.Terminal() || d.State == domain.DeployActive || d.State == domain.DeploySleeping || d.State == domain.DeployDraining {
			return nil
		}
		var meta deploymentMeta
		_ = json.Unmarshal(d.Snapshot, &meta)
		next, err := s.step(ctx, d, meta)
		if errors.Is(err, store.ErrConflict) {
			continue // someone else moved it (abort): re-read
		}
		if err != nil {
			return err
		}
		if next == nil {
			return nil
		}
	}
}

func (s *Server) step(ctx context.Context, d *domain.Deployment, meta deploymentMeta) (*domain.Deployment, error) {
	logs := func(stream string, lines ...string) { s.logs.append(d.ResourceID, d.ID, stream, lines...) }
	r := meta.Resource
	if r == nil {
		r = &domain.Resource{Kind: domain.KindService, Name: d.ResourceID}
	}
	sp := specOf(r)
	switch d.State {
	case domain.DeployQueued:
		if !sleep(ctx, setFakeQueue.Get(s.cfg, config.Instance)) {
			return nil, ctx.Err()
		}
		if sp.Source != nil && sp.Source.Repo != "" && d.RollbackOf == "" {
			logs("build", fmt.Sprintf("Cloning %s@%s", sp.Source.Repo, or(sp.Source.Branch, "main")))
			return s.transition(ctx, d, domain.DeployBuilding, "build", "Building")
		}
		image := "the image"
		if sp.Source != nil && sp.Source.Image != "" {
			image = sp.Source.Image
		}
		logs("system", "Using "+image)
		if s.failBuild(sp) && d.RollbackOf == "" {
			logs("stderr", "Error: pull access denied for "+image+" (simulated failure)")
			return s.transition(ctx, d, domain.DeployFailed, "pull", "Image pull failed")
		}
		return s.transition(ctx, d, domain.DeployDeploying, "pull", "Deploying")
	case domain.DeployBuilding, domain.DeployWaiting:
		steps := []string{
			"#1 [internal] load build definition from Dockerfile",
			"#2 [internal] load metadata for docker.io/library/node:22-alpine",
			"#3 [1/5] FROM docker.io/library/node:22-alpine",
			"#4 [2/5] WORKDIR /app",
			"#5 [3/5] COPY package.json bun.lock ./",
			"#6 [4/5] RUN bun install --frozen-lockfile",
			"#6 installed 412 packages in 3.1s",
			"#7 [5/5] COPY . .",
			"#8 exporting to image",
			"#8 writing image sha256:" + fmt.Sprintf("%016x", rand.Uint64()),
			"Build finished",
		}
		per := setFakeBuild.Get(s.cfg, config.Instance) / time.Duration(len(steps))
		failAt := len(steps)
		if s.failBuild(sp) {
			failAt = 6 // after "RUN bun install"
		}
		for i, line := range steps {
			if !sleep(ctx, per) {
				return nil, ctx.Err()
			}
			if i == failAt {
				logs("build", "#6 ERROR: process \"/bin/sh -c bun install --frozen-lockfile\" did not complete successfully: exit code: 1")
				logs("stderr", "error: lockfile had changes, but lockfile is frozen (simulated failure)")
				return s.transition(ctx, d, domain.DeployFailed, "build", "Build failed: bun install exited with code 1")
			}
			logs("build", line)
		}
		return s.transition(ctx, d, domain.DeployDeploying, "start", "Deploying")
	case domain.DeployDeploying:
		half := setFakeDeploy.Get(s.cfg, config.Instance) / 2
		logs("system", "Starting container on "+or(meta.Node, "fake-node-1"))
		if !sleep(ctx, half) {
			return nil, ctx.Err()
		}
		logs("stdout", startupLine(r))
		if !sleep(ctx, half) {
			return nil, ctx.Err()
		}
		crash := sp.Config["simulateCrash"] == true || rand.Float64() < setFakeCrash.Get(s.cfg, config.Instance)
		if crash {
			logs("stderr", "Error: connection refused (simulated crash)", "Process exited with code 1")
			return s.transition(ctx, d, domain.DeployCrashed, "start", "Exited with code 1")
		}
		// The fake health check answers after `half`; a shorter healthcheckTimeout fails it.
		if t := cfgNum(sp.Config, "healthcheckTimeout"); t > 0 && half > time.Duration(t*float64(time.Second)) {
			logs("stderr", fmt.Sprintf("Health check timed out after %gs", t))
			return s.transition(ctx, d, domain.DeployFailed, "start", "Health check timed out")
		}
		logs("system", "Health check passed")
		if _, err := s.transition(ctx, d, domain.DeployActive, "", "Running"); err != nil {
			return nil, err
		}
		var drain time.Duration
		if sp.Config["teardownEnabled"] == true {
			drain = time.Duration(cfgNum(sp.Config, "drainingSeconds") * float64(time.Second))
		}
		return nil, s.runTeardown(ctx, d.EnvironmentID, d.ResourceID, d.ID, drain) // replace the previous deployment
	}
	return nil, nil
}

// failBuild decides whether a fake build or image pull fails.
func (s *Server) failBuild(sp resourceSpec) bool {
	return sp.Config["simulateBuildFailure"] == true || rand.Float64() < setFakeBuildFail.Get(s.cfg, config.Instance)
}

// runTeardown drains and removes a resource's running deployments, except keep.
// With drain > 0 (the resource's teardown setting) the old ones stay in
// Draining that long, serving alongside the new one, before they are removed.
func (s *Server) runTeardown(ctx context.Context, envID, resID, keep string, drain time.Duration) error {
	list, err := s.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID,
		States: []domain.DeploymentState{domain.DeployActive, domain.DeploySleeping, domain.DeployDraining}}, store.Page{Limit: 100})
	if err != nil {
		return err
	}
	var draining []*domain.Deployment
	for _, d := range list.Items {
		if d.ID == keep {
			continue
		}
		if d.State != domain.DeployDraining {
			if d, err = s.transition(ctx, d, domain.DeployDraining, "", "Draining"); err != nil {
				if errors.Is(err, store.ErrConflict) {
					continue
				}
				return err
			}
		}
		draining = append(draining, d)
	}
	if len(draining) > 0 && !sleep(ctx, drain) {
		return ctx.Err()
	}
	for _, d := range draining {
		if _, err := s.transition(ctx, d, domain.DeployRemoved, "", "Replaced"); err != nil && !errors.Is(err, store.ErrConflict) {
			return err
		}
	}
	return nil
}

// cfgNum reads a number from a resource's config (JSON numbers are float64).
func cfgNum(cfg map[string]any, key string) float64 {
	v, _ := cfg[key].(float64)
	return v
}

func startupLine(r *domain.Resource) string {
	switch r.Kind {
	case domain.KindDatabase:
		return "Ready to accept connections"
	}
	return "Listening on http://0.0.0.0:8080"
}

func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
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
