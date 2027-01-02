package deploy

import (
	"cmp"
	"encoding/json"
	"maps"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/gpu"
	"github.com/oxums/kild/core/placement"
	"github.com/oxums/kild/core/vars"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
)

// Labels set on every workload (also read by the telemetry collector).
const (
	LabelManaged     = "kild.managed" // "1": the engine owns it and may delete it as an orphan
	LabelProject     = "kild.project"
	LabelEnvironment = "kild.environment"
	LabelResource    = "kild.resource"
	LabelDeployment  = "kild.deployment"
	LabelReplica     = "kild.replica" // 0-based index
	LabelCron        = "kild.cron"    // "1" on a scheduled run
)

// Snapshot is a deployment's frozen spec (Deployment.Snapshot): everything
// needed to run it again, so a rollback reproduces it exactly without a
// rebuild. The JSON keys of the display fields match the API's view.
type Snapshot struct {
	Resource  *domain.Resource `json:"resource,omitempty"`
	Title     string           `json:"title,omitempty"`
	Deleted   []string         `json:"deleted,omitempty"` // by the same change (Request.Deleted)
	CommitSha string           `json:"commitSha,omitempty"`
	RepoURL   string           `json:"repoUrl,omitempty"` // git repositories only (a link people can open)
	Repo      string           `json:"repo,omitempty"`    // as source providers name it: github.com/o/n, or an upload's name
	// Node is the machine it failed on, by its id ("server": this one), and
	// NodeName a node's name then. Unset while it runs (its replicas have
	// places), and when it failed on several or in a cluster.
	Node     string `json:"node,omitempty"`
	NodeName string `json:"nodeName,omitempty"`

	back time.Duration // how much longer it may take to be ready while its memory comes back from swap (unfreeze)

	ProjectID string            `json:"projectId,omitempty"`
	Hostname  string            `json:"hostname,omitempty"` // effective hostname (DNS alias on the private network)
	Image     string            `json:"image,omitempty"`    // what to run when known up front (image source, rollback)
	Bindings  map[string]string `json:"bindings,omitempty"` // kind → component instance id
	Chosen    map[string]Chosen `json:"chosen,omitempty"`   // with volumes: where the backend and the volume driver came from
	Git       vars.Git          `json:"git,omitempty"`
	Volumes   []Mount           `json:"volumes,omitempty"`
	Files     []SnapFile        `json:"files,omitempty"` // rendered file mounts (D24)
	Port      int               `json:"port,omitempty"`  // HTTP port, 0 = none
	// Architecture is the one it builds for and runs on (arch.go, D91); Emulated:
	// not the host's, so it runs under QEMU.
	Architecture string `json:"architecture,omitempty"`
	Emulated     bool   `json:"emulated,omitempty"`
	// BuiltOn is the machine its image is built on (build_nodes.go).
	BuiltOn *BuiltOn `json:"builtOn,omitempty"`
	// BuildWhy is how that one was picked, for its page alone: lists of
	// deployments would carry every machine with each.
	BuildWhy *BuildWhy `json:"buildWhy,omitempty"`
	// BuildOn is the machine somebody chose for this one build (D495).
	BuildOn *BuildOn `json:"buildOn,omitempty"`
	// ClearCache: after the build, the machine deletes what only this service has in its build cache.
	ClearCache bool `json:"clearCache,omitempty"`
	// Foreign: its backend is a cluster with a network of its own (foreign.go).
	Foreign bool `json:"foreign,omitempty"`
	// Heaps are the variables with the size of a heap that its programs are told (memory_runtimes.go).
	// nil: nobody decided it, since it has no memory limit or is older than that.
	Heaps map[string]string `json:"heaps,omitzero"`
	// Units1024: kb, mb and gb in its kill line count in steps of 1024. False: it is
	// from before they did, and keeps the line it was deployed with (memory.go).
	Units1024 bool `json:"units1024,omitempty"`
	// Named are services that are really called like a replica of this one (api-2), which is then not found under that name.
	Named []string `json:"named,omitempty"`
	// Back: this version goes from node to node, something went wrong or somebody
	// cancelled it, and the version before it gets its nodes back (place_nodes.go).
	Back *Back `json:"back,omitempty"`
	// Trigger is what started it (Trigger* in deps_gate.go): approvals and
	// freeze windows can apply to some triggers only (core/gates).
	Trigger string `json:"trigger,omitempty"`
	// SameAs is the deployment whose version this one runs again without anybody
	// having asked for a new one: on another machine, or after a secret rotation.
	SameAs string `json:"sameAs,omitempty"`
	// NoCache is the key it was deployed without the build cache under (owncache.go).
	NoCache string `json:"noCache,omitempty"`
	// Hold: it is built and stays paused until somebody resumes it (travel_seam.go).
	Hold bool `json:"hold,omitempty"`
	// TriggeredByName is the name of the user who started it, as it was then
	// (the deployment's triggeredBy is the id): views show it without a lookup.
	TriggeredByName string `json:"triggeredByName,omitempty"`

	// Resolved variables. Values built from sealed ones are stored sealed
	// (SecretEnv, bound to the environment and resource) and opened at Apply.
	Env          map[string]string `json:"env,omitempty"`
	SecretEnv    map[string]string `json:"secretEnv,omitempty"`
	BuildArgs    map[string]string `json:"buildArgs,omitempty"`
	BuildSecrets map[string]string `json:"buildSecrets,omitempty"`
	Warnings     []string          `json:"warnings,omitempty"`
	// Error, when set, fails the deployment at its first step with this
	// explanation (variables that could not be resolved, a missing backend).
	Error string `json:"error,omitempty"`

	noGPU bool // what runs of it gets none (gpu.go)

	hint  string // added to a failed build's message (a function's code fetch, function_seam.go)
	kept  bool   // replaced, and kept for its workflow runs: one replica that nothing else finds (hold.go)
	quiet bool   // its replicas get no names yet: the version before it has them on that node (place_nodes.go)
	// watch sees what the backend says while waitReady waits for others, and ends that with a message.
	watch func(byID map[string]*containerv1.Workload) string
}

// Mount is one attached volume.
type Mount struct {
	VolumeID  string `json:"volumeId"` // the volume resource's id
	Name      string `json:"name"`
	MountPath string `json:"mountPath"`
	ReadOnly  bool   `json:"readOnly,omitempty"`
	SizeBytes int64  `json:"sizeBytes,omitempty"` // the volume's config.sizeBytes; 0: driver default
	// The size group (D48) it shares, by its document id, and the group's max.
	GroupID       string `json:"groupId,omitempty"`
	GroupMaxBytes int64  `json:"groupMaxBytes,omitempty"`
}

// ReadSnapshot decodes a deployment's snapshot (empty on malformed data).
func ReadSnapshot(d *domain.Deployment) Snapshot {
	var s Snapshot
	_ = json.Unmarshal(d.Snapshot, &s) // malformed snapshots read as empty; the step reports what is missing
	s.kept = Kept(d)
	return s
}

// replicas is how many replicas a deployment starts with.
func (s *Snapshot) replicas() int {
	if s.kept {
		return 1
	}
	return specOf(s.Resource).Config.replicas()
}

// settings is the part of a resource's config the engine enforces (docs/20).
type settings struct {
	StartCommand       string      `json:"startCommand"`
	SizeBytes          int64       `json:"sizeBytes"` // volumes
	HealthcheckPath    string      `json:"healthcheckPath"`
	HealthcheckCommand string      `json:"healthcheckCommand"` // shell command run in the container (templates: Compose healthcheck.test)
	HealthcheckTimeout float64     `json:"healthcheckTimeout"` // seconds
	LivenessChecks     bool        `json:"livenessChecks"`
	LivenessInterval   float64     `json:"livenessInterval"` // seconds
	LivenessThreshold  float64     `json:"livenessThreshold"`
	RestartPolicy      string      `json:"restartPolicy"` // never | on-failure | always
	RestartMaxRetries  float64     `json:"restartMaxRetries"`
	CronSchedule       string      `json:"cronSchedule"`
	Replicas           float64     `json:"replicas"`
	CPULimit           float64     `json:"cpuLimit"`     // vCPU
	MemoryLimit        float64     `json:"memoryLimit"`  // bytes
	GPU                gpu.Request `json:"gpu"`          // for each replica alone (gpu.go)
	IngressLimit       float64     `json:"ingressLimit"` // bytes per second into the workload, 0 = unlimited (D47)
	EgressLimit        float64     `json:"egressLimit"`  // bytes per second out of it
	TeardownEnabled    bool        `json:"teardownEnabled"`
	DrainingSeconds    float64     `json:"drainingSeconds"`
	SkipBuilds         bool        `json:"skipBuilds"`
	Builder            string      `json:"builder"`
	DockerfilePath     string      `json:"dockerfilePath"`
	DockerfileInline   string      `json:"dockerfileInline"` // built instead of the repository's Dockerfile, or with an empty context (D72)
	RootDirectory      string      `json:"rootDirectory"`
	Domains            []struct {
		Kind       string `json:"kind"`
		Host       string `json:"host"`
		Port       int    `json:"port"`
		PublicPort int    `json:"publicPort"`
		TargetPort int    `json:"targetPort"` // generated/custom: the container port this domain reaches; 0 = the service's PORT (D73)
		Exposure   string `json:"exposure"`   // tunnel: the exposure instance (n/cf, n/ts) that publishes Host (D88)
		// tcp: connections reach the app with a PROXY protocol v2 header carrying the client's address (D98)
		ProxyProtocol bool `json:"proxyProtocol"`
		// tcp: the router does not listen on PublicPort; the service's HTTP addresses still carry it (core/tcphttp)
		Closed bool `json:"closed"`
		// tcp, udp: the server PublicPort is open on instead of this one (via.go, D436); generated: the publisher of Host (D126)
		Via string `json:"via"`
	} `json:"domains"`
	SimulateCrash        bool `json:"simulateCrash"`
	SimulateBuildFailure bool `json:"simulateBuildFailure"`

	// BuilderOptions are builder-specific settings passed as BuildRequest.options (b/gh: workflow, artifact, executable…).
	BuilderOptions map[string]string `json:"builderOptions"`

	// P2 runtime (OXU-642).
	PreDeployCommand  string  `json:"preDeployCommand"`  // runs once per deployment before traffic moves
	PreDeployTimeout  float64 `json:"preDeployTimeout"`  // seconds; 0 = deploy.predeploy.timeout
	CronOverlap       string  `json:"cronOverlap"`       // skip (default) | allow | replace
	CronTimeout       float64 `json:"cronTimeout"`       // seconds; 0 = deploy.cron.max_runtime
	SleepWhenIdle     bool    `json:"sleepWhenIdle"`     // scale to zero after sleepAfter without traffic
	SleepAfter        float64 `json:"sleepAfter"`        // seconds; 0 = deploy.sleep.idle_timeout
	PauseWhenSleeping bool    `json:"pauseWhenSleeping"` // asleep it is paused, not stopped (frozen.go)
	StickySessions    bool    `json:"stickySessions"`    // HTTP: a client keeps its replica (cookie)
	Workflows         bool    `json:"workflows"`         // it has durable workflows (core/workflows): old versions are kept for their runs (hold.go)

	// Volume ownership (D71).
	RunAsUser   string `json:"runAsUser"`   // the process's user instead of the image's USER: name or uid, optionally :group
	VolumeOwner string `json:"volumeOwner"` // uid[:gid] that owns a new volume's files instead of the image's owner or the user

	// Virtual machines (vm_seam.go, D368); SizeBytes is the disk.
	SSHKeys       []string `json:"sshKeys"`
	CloudInit     string   `json:"cloudInit"`
	StaticAddress bool     `json:"staticAddress"`

	Placement placement.Spec `json:"placement"` // read it with places (replicas.go)

	BuildCache   string `json:"buildCache"`   // on | off; empty or "default": deploy.build.cache (owncache.go)
	BuildList    string `json:"buildList"`    // which machines build it, by the id or name of a list; empty: build.list (buildnodes/lists.go)
	Architecture string `json:"architecture"` // amd64 | arm64 | riscv64; empty or "default": runtime.architecture (D91)
}

type source struct {
	Repo   string `json:"repo,omitempty"`
	Branch string `json:"branch,omitempty"`
	Image  string `json:"image,omitempty"`
}

type resourceSpec struct {
	Source *source  `json:"source,omitempty"`
	Config settings `json:"config"`
	URL    string   `json:"url,omitempty"`
}

func specOf(r *domain.Resource) resourceSpec {
	var s resourceSpec
	if r != nil && len(r.Spec) > 0 {
		_ = json.Unmarshal(r.Spec, &s) // as everywhere: a malformed spec reads as defaults
	}
	if s.Source == nil {
		s.Source = &source{}
	}
	return s
}

func (s settings) restartPolicy() string {
	switch s.RestartPolicy {
	case "never", "always":
		return s.RestartPolicy
	}
	return "on-failure"
}

func (s settings) maxRestarts() int {
	if n := int(s.RestartMaxRetries); n > 0 {
		return n
	}
	return 10
}

func seconds(f float64) time.Duration { return time.Duration(f * float64(time.Second)) }

// workloadID is a replica's stable id: Apply is idempotent on it.
func workloadID(depID string, replica int) string { return depID + "-" + strconv.Itoa(replica) }

// workloadSpec builds what the backend runs for one replica (docs/05: an
// allowlist; volume references only, never host paths). wid is the replica's id, or that of a run or
// a task, whose machine can be another one.
func (e *Engine) workloadSpec(d *domain.Deployment, snap *Snapshot, image string, env map[string]string, replica int, wid string, net *containerv1.NetworkJoin) *containerv1.WorkloadSpec {
	r := snap.Resource
	cfg := specOf(r).Config
	env = e.replicaEnv(d, snap, wid, replica, env)
	env["KILD_REPLICA_ID"] = workloadID(d.ID, replica)
	env["KILD_REPLICA_INDEX"] = strconv.Itoa(replica + 1)
	if _, ok := env["RAILWAY_DEPLOYMENT_ID"]; ok {
		env["RAILWAY_REPLICA_ID"] = env["KILD_REPLICA_ID"]
	}
	e.regionEnv(wid, env)
	if WorkloadEnv != nil { // seam: OTEL_* variables (workload_env.go)
		WorkloadEnv(snap.ProjectID, d.EnvironmentID, d.ResourceID, d.ID, replica, net, env)
	}
	spec := &containerv1.WorkloadSpec{
		WorkloadId: wid,
		Image:      imageOf(image),
		Env:        env,
		Labels: map[string]string{
			LabelManaged: "1", LabelProject: snap.ProjectID, LabelEnvironment: d.EnvironmentID,
			LabelResource: d.ResourceID, LabelDeployment: d.ID, LabelReplica: strconv.Itoa(replica),
		},
		Stop:         &containerv1.StopPolicy{Signal: stopSignal(r), GracePeriodMs: uint32(e.stopGrace(d, snap).Milliseconds())},
		RuntimeHints: map[string]string{},
		Network:      net,
	}
	if snap.Emulated || archOf(snap) != runtime.GOARCH { // the backend refuses it unless it can emulate it (c/container emulation, D91), or it is a node of that architecture
		spec.Architecture = containerv1.Architecture(containerv1.Architecture_value["ARCHITECTURE_"+strings.ToUpper(snap.Architecture)])
	}
	spec.Process = ProcessOf(r)
	res := &containerv1.Resources{}
	if cfg.CPULimit > 0 {
		res.CpuMillis = uint32(cfg.CPULimit * 1000)
	}
	if cfg.MemoryLimit > 0 {
		res.MemoryBytes = uint64(cfg.MemoryLimit)
	}
	spec.Resources = res
	e.askCard(snap, spec)
	e.applyMemory(d, snap, spec) // P2b memory policy and kill line (oom.go)
	if snap.Port > 0 {
		spec.Ports = []*containerv1.Port{{Name: "http", Port: uint32(snap.Port), Protocol: containerv1.Protocol_PROTOCOL_TCP}}
	}
	httpPorts := map[int]bool{snap.Port: true}
	raw := map[string]bool{} // two public ports may lead to one port of the app
	addRaw := func(kind string, port int, proto containerv1.Protocol) {
		if name := kind + "-" + strconv.Itoa(port); port > 0 && !raw[name] {
			raw[name] = true
			spec.Ports = append(spec.Ports, &containerv1.Port{Name: name, Port: uint32(port), Protocol: proto})
		}
	}
	for _, dm := range cfg.Domains {
		if p := dm.TargetPort; dm.Kind != "tcp" && dm.Kind != "udp" && p > 0 && !httpPorts[p] { // a domain's own target port (D73)
			httpPorts[p] = true
			spec.Ports = append(spec.Ports, &containerv1.Port{Name: "http-" + strconv.Itoa(p), Port: uint32(p), Protocol: containerv1.Protocol_PROTOCOL_TCP})
		}
		switch dm.Kind {
		case "tcp":
			addRaw("tcp", dm.Port, containerv1.Protocol_PROTOCOL_TCP)
		case "udp":
			addRaw("udp", dm.Port, containerv1.Protocol_PROTOCOL_UDP)
		}
	}
	noCopy := !setCopyUp.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID))
	for _, m := range snap.Volumes {
		spec.Mounts = append(spec.Mounts, &containerv1.Mount{VolumeId: volumeKey(d.EnvironmentID, m.VolumeID), Path: m.MountPath, ReadOnly: m.ReadOnly, Name: m.Name,
			Owner: strings.TrimSpace(cfg.VolumeOwner), NoCopy: noCopy})
	}
	if h := e.healthCheck(r, snap, cfg); h != nil {
		spec.Health = h
	}
	maps.Copy(spec.RuntimeHints, crashHints(cfg))
	if cfg.SimulateBuildFailure && d.RollbackOf == "" {
		spec.RuntimeHints["fake/failPull"] = "true"
	}
	return spec
}

// crashHints are dev/test switches for the fake backend (namespaced: real backends ignore fake/*).
func crashHints(cfg settings) map[string]string {
	if !cfg.SimulateCrash {
		return nil
	}
	// 0s: it exits as it starts. With 1ms it ran for a millisecond, and a readiness poll landing there made the deploy active.
	return map[string]string{"fake/exitAfter": "0s", "fake/exitCode": "1", "fake/lastWords": "Error: simulated crash (simulateCrash is on in this service's settings)\n    at start (/app/server.js:12:9)"}
}

// healthCheck is the deploy-time probe (healthcheckPath on the HTTP port,
// healthcheckTimeout), kept running as a liveness check when livenessChecks
// is on (livenessInterval, livenessThreshold failures in a row).
func (e *Engine) healthCheck(r *domain.Resource, snap *Snapshot, cfg settings) *containerv1.HealthCheck {
	path, cmd := strings.TrimSpace(cfg.HealthcheckPath), strings.TrimSpace(cfg.HealthcheckCommand)
	h := &containerv1.HealthCheck{
		IntervalMs:    uint32(setProbeInterval.Get(e.cfg, e.chain(snap.ProjectID, "")).Milliseconds()),
		TimeoutMs:     uint32(setProbeTimeout.Get(e.cfg, e.chain(snap.ProjectID, "")).Milliseconds()),
		StartPeriodMs: uint32(e.healthTimeout(snap).Milliseconds()),
	} // Retries: the component's own default, unless it keeps running (below)
	switch {
	case path != "" && snap.Port > 0 && r.Kind == domain.KindService:
		h.Probe = &containerv1.HealthCheck_Http{Http: &containerv1.HttpProbe{Path: path, Port: uint32(snap.Port)}}
	case cmd != "": // any kind: a database is ready once its own client answers (mysqladmin ping…)
		h.Probe = &containerv1.HealthCheck_Exec{Exec: cmd}
	default:
		return nil
	}
	if cfg.several() && setReadiness.Get(e.cfg, e.chain(snap.ProjectID, "")) {
		// Readiness (Kubernetes' readiness probe): with several replicas the
		// probe keeps running so a failing replica leaves the load balancer;
		// it is restarted only when livenessChecks is on.
		h.Continuous = true
		h.IntervalMs = uint32(setReadinessEvery.Get(e.cfg, e.chain(snap.ProjectID, "")).Milliseconds())
		h.Retries = cfg.livenessFails()
	}
	if cfg.LivenessChecks {
		h.Continuous = true
		h.IntervalMs = uint32(seconds(cmp.Or(max(cfg.LivenessInterval, 0), 30)).Milliseconds()) // unset: what its form shows (livenessInterval)
		h.Retries = cfg.livenessFails()
	}
	return h
}

// livenessFails is how many checks in a row fail before a replica counts as
// unhealthy; unset: 3, which its form shows (livenessThreshold).
func (c settings) livenessFails() uint32 {
	if c.LivenessThreshold < 1 {
		return 3
	}
	return uint32(c.LivenessThreshold)
}

func imageOf(ref string) *containerv1.Image {
	img := &containerv1.Image{Ref: ref}
	if _, digest, ok := strings.Cut(ref, "@"); ok {
		img.Digest = digest
	}
	return img
}

// repo is what to build from; snapshots older than Repo only have RepoURL.
func (s *Snapshot) repo() string {
	return firstOf(s.Repo, strings.TrimPrefix(s.RepoURL, "https://"))
}

// gitOf splits a repository "github.com/owner/name" into owner and name.
func gitOf(repo string) (owner, name string) {
	parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(repo, "https://"), "http://"), ".git"), "/")
	if len(parts) >= 3 {
		return parts[len(parts)-2], parts[len(parts)-1]
	}
	return "", ""
}

// shellProcess runs a start or task command through a shell in place of the
// image's ENTRYPOINT and CMD, as on Railway ("the start command overrides the
// image's ENTRYPOINT") and as docs/templates.md promises: keeping the
// entrypoint would hand "/bin/sh -c …" to it as arguments (copyparty's
// cpp.sh passes them to copyparty, which exits 2 on unknown arguments).
func shellProcess(cmd string) *containerv1.Process {
	return &containerv1.Process{Entrypoint: []string{"/bin/sh", "-c"}, Command: []string{cmd}}
}

// stopSignal: a database closes its files at the signal its image names. At
// SIGTERM Postgres waits until every client has left, and the recovery archive
// never does, so it was killed each time. The members of a group run Patroni,
// which wants SIGTERM whatever the Postgres image below it says.
func stopSignal(r *domain.Resource) string {
	if r.Kind == domain.KindDatabase && r.HA == nil {
		return ""
	}
	return "SIGTERM"
}

// ProcessOf is what a service starts with: its start command and its user, nil for the image's own.
func ProcessOf(r *domain.Resource) (p *containerv1.Process) {
	cfg := specOf(r).Config
	if cmd := strings.TrimSpace(cfg.StartCommand); cmd != "" {
		p = shellProcess(cmd)
	}
	if u := strings.TrimSpace(cfg.RunAsUser); u != "" { // Railway's RAILWAY_RUN_UID, Compose's user:
		if p == nil {
			p = &containerv1.Process{}
		}
		p.User = u
	}
	return p
}
