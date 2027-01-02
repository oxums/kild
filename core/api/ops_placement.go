package api

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/oxums/kild/core/agent"
	"github.com/oxums/kild/core/audit"
	"github.com/oxums/kild/core/authz"
	"github.com/oxums/kild/core/backup"
	"github.com/oxums/kild/core/buildnodes"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/flags"
	"github.com/oxums/kild/core/hostmem"
	"github.com/oxums/kild/core/iac"
	"github.com/oxums/kild/core/nodes"
	"github.com/oxums/kild/core/notify"
	"github.com/oxums/kild/core/placement"
	"github.com/oxums/kild/core/registry"
	"github.com/oxums/kild/core/store"
	agentv1 "github.com/oxums/kild/gen/kild/agent/v1"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	volumev1 "github.com/oxums/kild/gen/kild/volume/v1"
)

// Services on several machines (core/placement, core/deploy/place*.go, D356):
// what the engine asks about the machines, and the API.

// FlagPlacement switches placing services on nodes. What is placed already stays where it is.
var FlagPlacement = flags.Define("placement", true, flags.Beta, "Services on several nodes",
	"Run services, databases and cron jobs on every node, not only on the server's own machine.")

var setRemoveWait = config.NewDuration("placement.remove_wait", 2*time.Minute, config.GroupOf("Placement"), config.IsAdvanced(), config.UnitOf("ms"), config.Range(1000, 3_600_000),
	config.Desc("Wait for services when removing a node", "Removing a connected node starts its services on others first and waits this long for them. After that the node stays, closed for new work, and says what is still there."))

func init() {
	notify.RegisterEvent(notify.EventType{Name: "service.moved", Group: "Nodes", Title: "Service moved to another node", Description: "Replicas of a lost node were started elsewhere, or a volume was moved.", Severity: notify.Info})
	notify.RegisterEvent(notify.EventType{Name: "service.waits_for_node", Group: "Nodes", Title: "Service waits for a node", Description: "A node with replicas or a volume of a service is unreachable, and nothing can take over by itself.", Severity: notify.Critical})
}

// newFleet connects the engine to the machines.
func (s *Server) newFleet() *deploy.Fleet {
	return &deploy.Fleet{Book: placement.NewBook(s.st), Machines: &fleetMachines{s: s, seen: map[string]nodeRuns{}}, Config: s.cfg, Staged: s.stagedOn, Sources: s.imageSources}
}

// imageSources is where a node gets the layers of a base image (Smart layer
// transfer, D506). Whatever is not known here, it gets from this server.
func (s *Server) imageSources(ctx context.Context, ref string, labels map[string]string) *containerv1.ImageSources {
	img, own := registry.Own(s.cfg, ref)
	project := labels[deploy.LabelProject]
	if !own || s.cache.reg == nil || project == "" {
		return nil
	}
	pr, err := s.st.GetProject(ctx, project)
	if err != nil || !buildnodes.SetSmart.Get(s.cfg, append(s.chainProject(pr), config.Ref{Scope: config.ScopeEnvironment, ID: labels[deploy.LabelEnvironment]})) {
		return nil
	}
	out := &containerv1.ImageSources{WaitMs: registry.SetSourceNodeWait.Get(s.cfg, config.Instance).Milliseconds(), RetryAfterMs: registry.SetSourceRetry.Get(s.cfg, config.Instance).Milliseconds()}
	for _, from := range s.cache.reg.Sources(img) {
		out.From = append(out.From, &containerv1.ImageSource{Repository: from.Repository, Layers: from.Layers})
	}
	return out
}

type nodeRuns struct {
	at   time.Time
	list []*agentv1.ComponentInstance
}

// fleetMachines is deploy.Machines over core/nodes and core/mesh.
type fleetMachines struct {
	s    *Server
	mu   sync.Mutex
	seen map[string]nodeRuns
}

func (m *fleetMachines) Exists() bool {
	return m.s.nodes.ForServices() && FlagPlacement.On(m.s.cfg, config.Instance)
}

func (m *fleetMachines) List() []placement.Node {
	_, u := agent.ThisMachine(firstNonEmpty(m.s.dataDir, "."))
	server := placement.Node{ID: placement.Server, Name: placement.Server, Region: placement.SetServerRegion.Get(m.s.cfg, config.Instance), Arch: runtime.GOARCH, MemoryFree: -1}
	if use := nodes.UsageOf(u); use.MemoryTotal > 0 {
		server.MemoryFree, server.MemoryTotal = int64(use.MemoryAvailable), int64(use.MemoryTotal) //nolint:gosec // UsageOf keeps them below
		server.DiskFree = use.DiskFree
	}
	out := []placement.Node{server}
	list, _ := m.s.nodes.Places()
	off := !FlagPlacement.On(m.s.cfg, config.Instance)
	for _, p := range list {
		n := placement.Node{ID: p.ID, Name: p.Name, Region: p.Region, Arch: p.Arch, Out: p.Out, Gone: p.Away, OnlyBuilds: p.OnlyBuilds, MemoryFree: p.MemoryFree, MemoryTotal: p.MemoryTotal, DiskFree: p.DiskFree}
		if off && n.Out == "" {
			n.Out = "Services on several nodes are switched off (turn it on: kild flags on flags.placement)"
		}
		out = append(out, n)
	}
	return out
}

func (m *fleetMachines) Health(ids []string) map[string]placement.Health {
	out := map[string]placement.Health{}
	list, known := m.s.nodes.Places()
	for _, id := range ids {
		if id == "" || id == placement.Server {
			continue
		}
		i := slices.IndexFunc(list, func(p nodes.Place) bool { return p.ID == id })
		switch {
		case i >= 0:
			out[id] = placement.Health{Name: list[i].Name, Gone: list[i].Away, Since: list[i].Since}
		case known && !m.s.nodes.Has(id):
			out[id] = placement.Health{Name: "a node that is gone", Gone: true, Removed: true}
		default: // the nodes could not be read: nobody is taken for lost
			out[id] = placement.Health{Name: id}
		}
	}
	return out
}

func (m *fleetMachines) Memory(ctx context.Context, node string, a hostmem.Ask) (hostmem.Answer, error) {
	return m.s.nodes.ReadMemory(ctx, node, a)
}
func (m *fleetMachines) SwapBy(node string) string { return m.s.nodes.SwapBy(node) }

func (m *fleetMachines) Reach(node string) error { return m.s.nodes.Reach(node) }
func (m *fleetMachines) Path(node string) error  { return m.s.mesh.Reaches(node) }
func (m *fleetMachines) Where(node, workload string) string {
	return m.s.mesh.Where(node, workload)
}

func (m *fleetMachines) Names(ctx context.Context, node, workload string, aliases []string) {
	m.s.mesh.Names(ctx, node, workload, aliases)
}
func (m *fleetMachines) Image(node, ref string) (string, error) { return m.s.nodeImage(node, ref) }

// Instance looks at what a node runs; an answer counts for as long as one may be waited for.
func (m *fleetMachines) Instance(ctx context.Context, node, kind, name string) error {
	if err := m.s.nodes.Reach(node); err != nil {
		return err
	}
	keep := deploy.SetAskTimeout.Get(m.s.cfg, config.Instance)
	m.mu.Lock()
	runs, ok := m.seen[node]
	m.mu.Unlock()
	if !ok || time.Since(runs.at) > keep {
		cctx, cancel := context.WithTimeout(ctx, keep)
		defer cancel()
		list, err := m.s.nodeInstances(cctx, agent.Over(m.s.nodes.Client(node)))
		if err != nil {
			return fmt.Errorf("%s did not say what it runs: %w", m.s.nodes.Name(node), err)
		}
		runs = nodeRuns{time.Now(), list}
		m.mu.Lock()
		m.seen[node] = runs
		m.mu.Unlock()
	}
	for _, ci := range runs.list {
		if ci.Name == name && strings.HasPrefix(ci.Component, kindPrefix[kind]) {
			return nil
		}
	}
	return lacksComponent{problem(http.StatusConflict, "node_lacks_component", "The node does not run that component",
		fmt.Sprintf("%s runs no component called %s. Add it there with the settings it has on the server: Settings, Components", m.s.nodes.Name(node), name))}
}

type lacksComponent struct{ *Problem }

func (lacksComponent) Is(err error) bool { return err == deploy.ErrNoComponent }
func (l lacksComponent) Unwrap() error   { return l.Problem }

// kindPrefix is how component ids of a kind start.
var kindPrefix = map[string]string{deploy.KindContainer: "c/", deploy.KindNetwork: "net/", deploy.KindVolume: "v/", deploy.KindIngress: "n/"}

// stagedOn picks the machine for the new volume of a restore: the one a person
// chose, else where the volume it replaces is.
// shortcut: a restore into a service that never had a volume lands on the server; give it to core/placement when that is asked for.
func (s *Server) stagedOn(ctx context.Context, spec *volumev1.VolumeSpec) (string, error) {
	r, err := s.st.GetRestore(ctx, spec.GetLabels()[deploy.LabelStaged])
	if errors.Is(err, store.ErrNotFound) {
		return placement.Server, nil // a scratch volume of something else
	}
	if err != nil {
		return "", err
	}
	env, vol := r.TargetEnvironmentID, ""
	if r.Purpose == backup.PurposeTravel { // D379: the service it is for may not exist (any more, or yet)
		env, vol, err = s.backupService().TravelBeside(ctx, r)
	} else {
		vol, err = s.dataVolumeOf(ctx, env, r.TargetResourceID)
	}
	if err != nil {
		return "", err
	}
	return s.deploy.RestoreNode(ctx, env, vol)
}

// dataVolumeOf is the volume a resource's data is on: itself, or its first one.
func (s *Server) dataVolumeOf(ctx context.Context, envID, resID string) (string, error) {
	rev, err := s.st.GetRevision(ctx, envID, 0)
	if err != nil {
		return "", err
	}
	if r := rev.Document.Resources[resID]; r != nil && r.Kind != domain.KindVolume && len(r.Volumes) > 0 {
		return r.Volumes[0].Volume, nil
	}
	return resID, nil
}

// lostData says why a resource's current data cannot be read, "" when it can:
// a restore cannot back up first what is on a machine that is gone.
func (s *Server) lostData(ctx context.Context, envID, resID string) string {
	if !s.fleet.On() {
		return ""
	}
	vol, err := s.dataVolumeOf(ctx, envID, s.haPrimary(ctx, nil, resID))
	if err != nil {
		return ""
	}
	return s.deploy.VolumeLost(envID, vol)
}

// placementNotify tells people about replicas that moved or wait.
func (s *Server) placementNotify(ctx context.Context, d *domain.Deployment, projectID, title, body string, bad bool) {
	n := notify.Notification{Event: "service.moved", Severity: notify.Info, Title: title, Body: body, ProjectID: projectID, EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID}
	if bad {
		n.Event, n.Severity = "service.waits_for_node", notify.Critical
	}
	if err := (lazyNotify{s}).Send(ctx, n); err != nil {
		s.log.Warn("telling people about a service on a node", "err", err)
	}
}

// ---- services on the nodes page, draining and removing ----

const (
	workService = "service"
	workBound   = "service with a volume"
	workVolume  = "volume"
)

// services adds what services have on each node.
func (w nodeWork) services(ctx context.Context, out map[string][]nodes.Work) error {
	on, err := w.s.deploy.WorkOnNodes(ctx)
	if err != nil {
		return err
	}
	for node, list := range on {
		for _, x := range list {
			v := nodes.Work{Kind: workVolume, ID: x.Volume.ResourceID, ProjectID: w.s.projectOf(ctx, x.Volume.EnvironmentID), EnvID: x.Volume.EnvironmentID, State: "at rest"}
			if x.Deployment != nil {
				v = nodes.Work{Kind: workService, ID: x.Deployment.ResourceID, Name: resourceLabel(x.Snapshot), ProjectID: x.Snapshot.ProjectID, EnvID: x.Deployment.EnvironmentID,
					State: string(x.Deployment.State), Running: true, InUse: x.Bound}
				if x.Replicas > 1 {
					v.Name += fmt.Sprintf(" (%d replicas)", x.Replicas)
				}
				if x.Bound {
					v.Kind = workBound
				}
				if r := x.Snapshot.Resource; r.InHA(domain.HADatabase, domain.HAMember, domain.HAVoter) { // D360: copied anew elsewhere, not moved
					v.Name += " (a part of a database's group: kild db ha " + w.s.hostnameOf(ctx, v.EnvID, r.HA.Of) + " --convert gives it another machine)"
				}
			} else {
				v.Name = w.s.resourceName(ctx, x.Volume.EnvironmentID, x.Volume.ResourceID)
			}
			out[node] = append(out[node], v)
		}
	}
	return nil
}

func resourceLabel(snap *deploy.Snapshot) string {
	if snap.Resource != nil && snap.Resource.Name != "" {
		return snap.Resource.Name
	}
	return "a service"
}

// resourceName is a resource's name now, its id once it was deleted.
func (s *Server) resourceName(ctx context.Context, envID, id string) string {
	if doc, _, err := s.index.state(ctx, envID); err == nil && doc.Resources[id] != nil && doc.Resources[id].Name != "" {
		return doc.Resources[id].Name
	}
	return id
}

// hostnameOf is a resource's name on the private network now, its id once it was deleted.
func (s *Server) hostnameOf(ctx context.Context, envID, id string) string {
	doc, _, err := s.index.state(ctx, envID)
	if err != nil {
		return id
	}
	return firstNonEmpty(domain.EffectiveHostnames(doc)[id], id)
}

// dataStays refuses to delete a node's work while volumes are on it: "delete
// what runs there" was never meant to delete data nobody can get back.
func (w nodeWork) dataStays(ctx context.Context, node string) error {
	on := map[string][]nodes.Work{}
	if err := w.services(ctx, on); err != nil {
		return err
	}
	for _, l := range w.s.fleet.Book.Leases(func(l store.VolumeLease) bool {
		return slices.ContainsFunc(placement.ReadLease(l).Kept, func(k placement.Kept) bool { return k.Node == node && k.Until.IsZero() })
	}) {
		name := w.s.resourceName(ctx, l.EnvironmentID, l.ResourceID)
		return fmt.Errorf("it has a copy of volume %s that may hold data nothing else has. Go on with it (kild volumes move %s --to %s --use-copy) or delete it (kild volumes delete-copy %s %s) first", name, name, w.s.nodes.Name(node), name, w.s.nodes.Name(node))
	}
	if names := workNames(on[node], func(x nodes.Work) bool { return x.Kind == workBound || x.Kind == workVolume }); names != "" {
		return fmt.Errorf("data of these is on it: %s. Move them first (the volume's page, Move to another node, or: kild volumes move <volume> --to <node>)", names)
	}
	return nil
}

// moveAway starts what runs on a node somewhere else and waits until nothing of it is left there.
func (w nodeWork) moveAway(ctx context.Context, node string) error {
	if len(w.s.fleet.Book.On(node)) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, setRemoveWait.Get(w.s.cfg, config.Instance))
	defer cancel()
	if _, err := w.s.deploy.ClearNode(ctx, node, false); err != nil {
		return err
	}
	for {
		if len(w.s.fleet.Book.On(node)) == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			on := map[string][]nodes.Work{}
			_ = w.services(context.WithoutCancel(ctx), on) // only for the names
			return fmt.Errorf("these services still run there, because no other node could take them or they are still starting elsewhere: %s. Their pages say why. Drain the node, wait until it is empty and remove it then",
				firstNonEmpty(workNames(on[node], func(nodes.Work) bool { return true }), "a scheduled run"))
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// placedLabels are the labels of a service's workload on a node, from what this
// server placed there; nil when it placed no such thing.
func (s *Server) placedLabels(node string, lb map[string]string) map[string]string {
	run := lb[deploy.LabelCron] != "" // a scheduled run or a pre-deploy command, which is nobody's replica whatever its label says
	for _, r := range s.fleet.Book.Of(lb[deploy.LabelDeployment]) {
		if r.Node != node || run != (r.Replica < 0) || !run && lb[deploy.LabelReplica] != strconv.Itoa(r.Replica) {
			continue
		}
		out := map[string]string{deploy.LabelManaged: "1", deploy.LabelProject: s.projectOf(context.Background(), r.EnvironmentID), deploy.LabelEnvironment: r.EnvironmentID,
			deploy.LabelResource: r.ResourceID, deploy.LabelDeployment: r.DeploymentID}
		if run {
			out[deploy.LabelCron] = "1"
		} else {
			out[deploy.LabelReplica] = strconv.Itoa(r.Replica)
		}
		return out
	}
	return nil
}

// placedOn are the container backends on nodes that run services.
func (s *Server) placedOn() []string {
	var ids []string
	for _, r := range s.fleet.Book.All() {
		if id := deploy.AgentID(r.Node, r.Backend); r.Node != "" && r.Node != placement.Server && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// placedImages are the images services placed on a node run.
func (s *Server) placedImages(ctx context.Context, node string) ([]string, error) {
	if len(s.fleet.Book.On(node)) == 0 {
		return nil, nil
	}
	work, err := s.deploy.WorkOnNodes(ctx)
	var out []string
	for _, w := range work[node] {
		if w.Deployment != nil {
			out = append(out, firstNonEmpty(w.Deployment.ImageDigest, w.Snapshot.Image))
		}
	}
	return out, err
}

// ---- API ----

// PlacementOptions are the machines and regions a service can pick.
type PlacementOptions struct {
	On       bool              `json:"on" doc:"There is more than one machine. False: everything runs on the server's own, and there is nothing to choose."`
	Nodes    []nodes.Option    `json:"nodes" nullable:"false" doc:"The server's own machine first."`
	Regions  []PlacementRegion `json:"regions" nullable:"false" doc:"Regions a machine is in."`
	Strategy string            `json:"strategy" enum:"spread,pack"`
}

// PlacementRegion is one region.
type PlacementRegion struct {
	Name   string `json:"name"`
	Nodes  int    `json:"nodes"`
	Usable int    `json:"usable" doc:"Machines there that take new work now."`
}

// ReplicaPlace is where one replica runs, and why.
type ReplicaPlace struct {
	Replica    int              `json:"replica" doc:"From 0."`
	Node       string           `json:"node,omitempty" doc:"server: the server's own machine. Empty: it waits for one."`
	NodeName   string           `json:"nodeName,omitempty"`
	Region     string           `json:"region,omitempty"`
	State      string           `json:"state" enum:"placed,waiting,unreachable" doc:"unreachable: its machine does not answer, so nobody knows how it is."`
	Reason     string           `json:"reason" doc:"Why it is there, or why it waits."`
	Looked     []placement.Look `json:"looked" nullable:"false" doc:"Every machine that was looked at, and why it was not taken."`
	MovedFrom  string           `json:"movedFrom,omitempty" doc:"The name of the machine it was on before."`
	At         *time.Time       `json:"at,omitempty"`
	GoneSince  *time.Time       `json:"goneSince,omitempty" doc:"Since when its machine does not answer."`
	ReplacedAt *time.Time       `json:"replacedAt,omitempty" doc:"When it starts on another machine if its own stays away (placement.lost_after)."`
}

// VolumePlace is the machine a volume's data is on.
type VolumePlace struct {
	ID       string            `json:"id"`
	Name     string            `json:"name"`
	Node     string            `json:"node"`
	NodeName string            `json:"nodeName"`
	State    string            `json:"state" enum:"ready,moving,unreachable"`
	Since    *time.Time        `json:"since,omitempty" doc:"Since when its machine does not answer."`
	Kept     []VolumeCopy      `json:"kept" nullable:"false" doc:"Copies earlier moves left behind."`
	Move     *deploy.Move      `json:"move,omitempty" doc:"The move on its way."`
	Backup   *VolumeRestorable `json:"backup,omitempty" doc:"The newest backup, when its machine does not answer."`
}

// VolumeRestorable is a backup a lost volume could start from.
type VolumeRestorable struct {
	ID string    `json:"id"`
	At time.Time `json:"at" doc:"How old the data is."`
}

// VolumeCopy is a copy of a volume on a machine it moved away from.
type VolumeCopy struct {
	Node     string     `json:"node"`
	NodeName string     `json:"nodeName"`
	At       time.Time  `json:"at" doc:"How old its data is."`
	Until    *time.Time `json:"until,omitempty" doc:"Deleted then. Missing: only when someone deletes it."`
}

// ServicePlacement is where a service's replicas and volumes are.
type ServicePlacement struct {
	DeploymentID string         `json:"deploymentId"`
	ResourceID   string         `json:"resourceId"`
	Replicas     []ReplicaPlace `json:"replicas" nullable:"false"`
	Volumes      []VolumePlace  `json:"volumes" nullable:"false"`
}

// EnvironmentPlacement is ServicePlacement for a whole environment.
type EnvironmentPlacement struct {
	On       bool               `json:"on" doc:"There is more than one machine. False: everything is on the server's own, and the lists only have what has a GPU."`
	Services []ServicePlacement `json:"services" nullable:"false"`
	Volumes  []VolumePlace      `json:"volumes" nullable:"false" doc:"Every volume of the environment that was made."`
}

func (s *Server) registerPlacement() {
	s.deploy.SetPlaceNotify(s.placementNotify)
	tags := []string{"Nodes"}
	huma.Register(s.api, huma.Operation{OperationID: "get-placement-options", Method: http.MethodGet, Path: "/v1/placement", Tags: tags,
		Summary: "Machines and regions a service can choose", Description: "For the placement of a service (config.placement). No addresses and no sizes, so anyone who can sign in may read it."},
		func(ctx context.Context, _ *struct{}) (*struct{ Body PlacementOptions }, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body PlacementOptions }{s.placementOptions()}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-deployment-placement", Method: http.MethodGet, Path: "/v1/deployments/{id}/placement", Tags: tags,
		Summary:     "Where a deployment's replicas run, and why",
		Description: "The machine of each replica, every machine that was looked at with the reason it was not taken, and where its volumes are. While there is only the server's own machine, the lists are empty for a service without a GPU."},
		func(ctx context.Context, in *idPath) (*struct{ Body ServicePlacement }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			d, err := s.deployment(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			v := s.newPlaceView()
			out := ServicePlacement{DeploymentID: d.ID, ResourceID: d.ResourceID, Replicas: []ReplicaPlace{}, Volumes: []VolumePlace{}}
			if v == nil {
				return &struct{ Body ServicePlacement }{out}, nil
			}
			out.Replicas = v.replicas(v.f.Book.Of(d.ID))
			snap := deploy.ReadSnapshot(d)
			moves, err := s.deploy.Moves(ctx, d.EnvironmentID, true, 100)
			if err != nil {
				return nil, s.fail(err)
			}
			for _, m := range snap.Volumes {
				if l, ok := v.f.Book.Lease(deploy.VolumeKey(d.EnvironmentID, m.VolumeID)); ok {
					x := v.volume(l, m.Name, moves)
					if x.State == "unreachable" {
						x.Backup = s.newestBackup(ctx, d.EnvironmentID, d.ResourceID, m.VolumeID)
					}
					out.Volumes = append(out.Volumes, x)
				}
			}
			return &struct{ Body ServicePlacement }{out}, nil
		})

	type envPlacementIn struct {
		Env string `path:"env"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-environment-placement", Method: http.MethodGet, Path: "/v1/environments/{env}/placement", Tags: tags,
		Summary:     "Where everything in an environment runs",
		Description: "Live: deployment.updated and volume.move.updated on the environment's topic, and node.changed on the nodes topic, say when to read it again."},
		func(ctx context.Context, in *envPlacementIn) (*struct{ Body EnvironmentPlacement }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Read, in.Env)
			if err != nil {
				return nil, s.fail(err)
			}
			out := EnvironmentPlacement{Services: []ServicePlacement{}, Volumes: []VolumePlace{}}
			v := s.newPlaceView()
			if v == nil {
				return &struct{ Body EnvironmentPlacement }{out}, nil
			}
			out.On = v.f.Several()
			rows := map[string][]store.Placement{}
			var order []string
			for _, r := range v.f.Book.All() {
				if r.EnvironmentID == e.ID && r.Replica >= 0 {
					if rows[r.DeploymentID] == nil {
						order = append(order, r.DeploymentID)
					}
					rows[r.DeploymentID] = append(rows[r.DeploymentID], r)
				}
			}
			for _, id := range order {
				out.Services = append(out.Services, ServicePlacement{DeploymentID: id, ResourceID: rows[id][0].ResourceID, Replicas: v.replicas(rows[id]), Volumes: []VolumePlace{}})
			}
			moves, err := s.deploy.Moves(ctx, e.ID, true, 100)
			if err != nil {
				return nil, s.fail(err)
			}
			for _, l := range v.f.Book.Leases(func(l store.VolumeLease) bool { return l.EnvironmentID == e.ID }) {
				out.Volumes = append(out.Volumes, v.volume(l, s.resourceName(ctx, e.ID, l.ResourceID), moves))
			}
			return &struct{ Body EnvironmentPlacement }{out}, nil
		})

	s.registerVolumeMoves(tags)
}

func (s *Server) placementOptions() PlacementOptions {
	f := s.fleet
	out := PlacementOptions{Nodes: []nodes.Option{}, Regions: []PlacementRegion{}, Strategy: placement.SetStrategy.Get(s.cfg, config.Instance)}
	list := f.List()
	// Rows outlive the last node: with one machine left there is nothing to choose, unless something is still placed elsewhere.
	if out.On = f.On() && (slices.ContainsFunc(list, func(n placement.Node) bool { return n.ID != placement.Server && !n.OnlyBuilds }) || f.Book.Away()); !out.On {
		return out
	}
	for _, n := range list {
		o := nodes.Option{ID: n.ID, Name: n.Name, Arch: n.Arch, Region: n.Region, Usable: n.Out == "", Reason: n.Out}
		if n.ID == placement.Server && !placement.SetUseServer.Get(s.cfg, config.Instance) {
			o.Usable, o.Reason = false, "Services are kept off the server's own machine (placement.use_server)"
		}
		out.Nodes = append(out.Nodes, o)
		if o.Region == "" {
			continue
		}
		i := slices.IndexFunc(out.Regions, func(r PlacementRegion) bool { return r.Name == o.Region })
		if i < 0 {
			i, out.Regions = len(out.Regions), append(out.Regions, PlacementRegion{Name: o.Region})
		}
		out.Regions[i].Nodes++
		if o.Usable {
			out.Regions[i].Usable++
		}
	}
	slices.SortFunc(out.Regions, func(a, b PlacementRegion) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// maxReplicas is what a service may run, over all its regions.
const maxReplicas = 10

// placementProp is where a service's replicas go (Settings, Resources). The web widget "placement" draws it, only while there are nodes.
var placementProp = x{"x-kild-impact": "restart", "type": "object", "title": "Where it runs",
	"description": "With more than one node: how many replicas in which region, or only on some nodes. Left out: anywhere, on different nodes first.",
	"properties": x{
		"regions": x{"type": "object", "additionalProperties": x{"type": "integer", "minimum": 0, "maximum": maxReplicas}, "description": "Region to replicas, such as {\"eu-west\": 2, \"us-east\": 1}. Counts instead of replicas."},
		"nodes":   x{"type": "array", "items": x{"type": "string"}, "description": "Only on these nodes, by name or id. server is the server's own machine."},
		"spread":  x{"type": "string", "enum": []string{"spread", "pack", ""}, "description": "Empty: placement.strategy."},
	},
	"additionalProperties": false,
	"x-ui":                 x{"widget": "placement", "group": "Resources", "order": 1.5, "docs": "../site/src/content/docs/guides/nodes.mdx#services-on-nodes"}}

func init() { serviceSchema = withProps(serviceSchema, map[string]any{"placement": placementProp}) }

func (s *Server) checkPlacementConfig(cfg map[string]any) error {
	raw := cfg["placement"]
	if raw == nil {
		return nil
	}
	var p deploy.PlacementSpec
	if err := remarshal(raw, &p); err != nil {
		return fmt.Errorf("%w: config.placement: %v. Write it as {\"regions\": {\"eu-west\": 2}} or {\"nodes\": [\"fra-1\"]}", store.ErrInvalid, err)
	}
	if why := s.checkPlacement(p); why != "" {
		return fmt.Errorf("%w: config.placement: %s", store.ErrInvalid, why)
	}
	return nil
}

// placementProblems checks every placement of a project file against the machines there are.
func (s *Server) placementProblems(b *iac.Body) []iac.Problem {
	var out []iac.Problem
	for key, r := range b.Resources {
		if r == nil {
			continue
		}
		cfg, _ := r.Spec["config"].(map[string]any)
		if err := s.checkPlacementConfig(cfg); err != nil {
			out = append(out, iac.Problem{Path: "/resources/" + strings.NewReplacer("~", "~0", "/", "~1").Replace(key) + "/spec/config/placement", Message: strings.TrimPrefix(err.Error(), store.ErrInvalid.Error()+": ")})
		}
	}
	slices.SortFunc(out, func(a, b iac.Problem) int { return strings.Compare(a.Path, b.Path) })
	return out
}

// checkPlacement refuses a service's placement that names a region or a node there is not.
func (s *Server) checkPlacement(p deploy.PlacementSpec) string {
	if len(p.Regions) == 0 && len(p.Nodes) == 0 {
		return ""
	}
	o := s.placementOptions()
	var regions, names []string
	if !o.On { // one machine: its own region is the only one
		names = []string{placement.Server}
		if r := placement.SetServerRegion.Get(s.cfg, config.Instance); r != "" {
			regions = []string{r}
		}
	}
	for _, r := range o.Regions {
		regions = append(regions, r.Name)
	}
	for _, n := range o.Nodes {
		names = append(names, n.Name)
	}
	total := 0
	for _, r := range slices.Sorted(maps.Keys(p.Regions)) {
		n := p.Regions[r]
		if total += n; n < 0 || total > maxReplicas {
			return fmt.Sprintf("Region %s cannot have %d replicas. Give each 0 or more, and all of them together at most %d", r, n, maxReplicas)
		}
		if !slices.Contains(regions, r) {
			have := "No node has a region yet: give one to a node on Settings, Nodes"
			if len(regions) > 0 {
				have = "There are: " + strings.Join(regions, ", ")
			}
			return fmt.Sprintf("There is no region %q. %s", r, have)
		}
	}
	for _, n := range p.Nodes {
		if !slices.Contains(names, n) && !slices.ContainsFunc(o.Nodes, func(x nodes.Option) bool { return x.ID == n }) {
			return fmt.Sprintf("There is no node %q. There are: %s", n, strings.Join(names, ", "))
		}
	}
	return ""
}

// placeView is one look at the machines, for a whole answer.
type placeView struct {
	s      *Server
	f      *deploy.Fleet
	names  map[string]string
	health map[string]placement.Health
}

// newPlaceView is nil while everything runs on the server.
func (s *Server) newPlaceView() *placeView {
	f := s.fleet
	if !f.On() || !f.Book.Loaded() {
		return nil
	}
	v := &placeView{s: s, f: f, names: map[string]string{}}
	var ids []string
	for _, r := range f.Book.All() {
		ids = append(ids, r.Node)
	}
	for _, l := range f.Book.Leases(func(store.VolumeLease) bool { return true }) {
		ids = append(ids, l.Node)
	}
	v.health = f.Health(ids)
	for _, n := range f.List() {
		v.names[n.ID] = n.Name
	}
	for id, h := range v.health {
		if v.names[id] == "" {
			v.names[id] = h.Name
		}
	}
	return v
}

func (v *placeView) name(id string) string {
	if v.names[id] == "" {
		return id
	}
	return v.names[id]
}

func (v *placeView) replicas(rows []store.Placement) []ReplicaPlace {
	out := []ReplicaPlace{}
	for _, r := range rows {
		if r.Replica < 0 {
			continue
		}
		d := placement.ReadDetail(r)
		x := ReplicaPlace{Replica: r.Replica, Node: r.Node, Region: d.Region, State: "placed", Reason: d.Reason, Looked: d.Looked}
		if !d.At.IsZero() {
			x.At = &d.At
		}
		if d.From != "" {
			x.MovedFrom = v.name(d.From)
		}
		if r.Node == "" {
			x.State = "waiting"
		} else {
			x.NodeName = v.name(r.Node)
		}
		if h := v.health[r.Node]; h.Gone {
			x.State = "unreachable"
			if !h.Since.IsZero() {
				since := h.Since
				x.GoneSince = &since
				if !r.Bound {
					at := since.Add(placement.SetLostAfter.Get(v.s.cfg, config.Instance))
					x.ReplacedAt = &at
				}
			}
		}
		out = append(out, x)
	}
	return out
}

func (v *placeView) volume(l store.VolumeLease, name string, moves []*deploy.Move) VolumePlace {
	x := VolumePlace{ID: l.ResourceID, Name: name, Node: l.Node, NodeName: v.name(l.Node), State: "ready", Kept: []VolumeCopy{}}
	for _, k := range placement.ReadLease(l).Kept {
		c := VolumeCopy{Node: k.Node, NodeName: v.name(k.Node), At: k.At}
		if !k.Until.IsZero() {
			until := k.Until
			c.Until = &until
		}
		x.Kept = append(x.Kept, c)
	}
	if h := v.health[l.Node]; h.Gone {
		x.State = "unreachable"
		if !h.Since.IsZero() {
			since := h.Since
			x.Since = &since
		}
	}
	for _, m := range moves {
		if slices.ContainsFunc(m.Volumes, func(y deploy.MoveVolume) bool { return y.ID == l.ResourceID }) {
			x.State, x.Move = "moving", m
		}
	}
	return x
}

// newestBackup is the newest backup of a service or of its volume.
func (s *Server) newestBackup(ctx context.Context, envID string, resIDs ...string) *VolumeRestorable {
	var best *VolumeRestorable
	for _, id := range resIDs {
		list, err := s.st.ListBackups(ctx, store.BackupFilter{EnvironmentID: envID, ResourceID: id, States: []store.BackupState{store.BackupSucceeded}}, store.Page{Limit: 1})
		if err != nil || len(list.Items) == 0 {
			continue
		}
		if b := list.Items[0]; best == nil || b.CreatedAt.After(best.At) {
			best = &VolumeRestorable{ID: b.ID, At: b.CreatedAt}
		}
	}
	return best
}

// VolumeMovePlan is what moving a volume means, and where it can go.
type VolumeMovePlan struct {
	deploy.MovePlan
	Backup *VolumeRestorable `json:"backup,omitempty" doc:"The newest backup it could start from instead."`
}

func (s *Server) registerVolumeMoves(tags []string) {
	type movePlanIn struct {
		Env string `path:"env"`
		ID  string `path:"id" doc:"The volume resource's id."`
	}
	access := func(ctx context.Context, act authz.Action, env, id string) (context.Context, *volumeTarget, error) {
		p, err := me(ctx)
		if err != nil {
			return ctx, nil, err
		}
		t, err := s.volumeFor(ctx, act, env, id)
		return store.WithActor(ctx, p.UserID()), t, err
	}
	audited := func(ctx context.Context, e audit.Entry) error {
		return s.st.Tx(ctx, func(tx store.Tx) error {
			if _, ok := tx.(audit.Store); !ok {
				return nil
			}
			return audit.RecordWith(ctx, s.cfg, tx, e)
		})
	}
	owner := func(t *volumeTarget) string {
		for id, r := range t.doc.Resources {
			if slices.ContainsFunc(r.Volumes, func(v domain.VolumeAttachment) bool { return v.Volume == t.resID }) {
				return id
			}
		}
		return t.resID
	}
	huma.Register(s.api, huma.Operation{OperationID: "plan-volume-move", Method: http.MethodGet, Path: "/v1/environments/{env}/volumes/{id}/move", Tags: tags,
		Summary:     "What moving a volume to another node means",
		Description: "Everything that moves along, the machines it could go to and why others cannot take it, and about how long the copy and the downtime are. Nothing is changed. With a move on its way, that move."},
		func(ctx context.Context, in *movePlanIn) (*struct{ Body VolumeMovePlan }, error) {
			ctx, t, err := access(ctx, authz.Read, in.Env, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			plan, err := s.deploy.PlanMove(ctx, t.env.ID, t.resID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body VolumeMovePlan }{VolumeMovePlan{*plan, s.newestBackup(ctx, t.env.ID, owner(t), t.resID)}}, nil
		})

	type moveIn struct {
		Env     string `path:"env"`
		ID      string `path:"id" doc:"The volume resource's id."`
		Confirm string `query:"confirm" doc:"true: the service is stopped for the end of the move. With data=empty: the volume's name, because it starts without its data."`
		Body    struct {
			To       string `json:"to,omitempty" doc:"A node by name or id; server for the server's own machine. Empty: the best one."`
			Data     string `json:"data,omitempty" enum:"copy,there,empty,backup,"  doc:"copy (default): its files as they are; refused while that machine has a copy that only a person deletes. there: a copy that machine has from an earlier move, or because it came back. backup: the newest backup, or backupId. empty: nothing."`
			BackupID string `json:"backupId,omitempty" doc:"With data=backup. Empty: the newest."`
			Off      bool   `json:"sourceIsOff,omitempty" doc:"You made sure that the machine that does not answer is switched off. Asked for only when its volumes are on shared storage, which it could still be writing to."`
		}
	}
	type moveOut struct {
		Body struct {
			Move    *deploy.Move   `json:"move,omitempty"`
			Restore *store.Restore `json:"restore,omitempty" doc:"With data=backup: the restore that makes the volume there. Swap it when it is ready."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "move-volume", Method: http.MethodPost, Path: "/v1/environments/{env}/volumes/{id}/move", Tags: tags, DefaultStatus: http.StatusAccepted,
		Summary: "Move a volume and its service to another node",
		Description: "The files are copied while the service runs, then it stops, what changed since is copied, and it starts on the other machine. The old copy stays closed for placement.move.keep_old. " +
			"Until it runs there nothing is given up: a move that fails, or is cancelled, leaves the service where it was with its data. Live: volume.move.updated on the environment's topic. " +
			"data=backup is for a volume whose machine is gone: it starts a staged restore whose new volume is made on the chosen machine."},
		func(ctx context.Context, in *moveIn) (*moveOut, error) {
			act := authz.Edit // it goes on with other data than it has, as after a restore
			if in.Body.Data == "" || in.Body.Data == deploy.DataCopy {
				act = authz.Deploy
			}
			ctx, t, err := access(ctx, act, in.Env, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			plan, err := s.deploy.PlanMove(ctx, t.env.ID, t.resID)
			if err != nil {
				return nil, s.fail(err)
			}
			switch {
			case in.Body.Data == deploy.DataEmpty && in.Confirm != t.res.Name:
				return nil, confirmRequired("Starting "+firstNonEmpty(plan.Service, t.res.Name)+" with an empty volume "+t.res.Name+" (its data stays on "+plan.FromName+", unused)", "?confirm="+t.res.Name+" (the volume's name)")
			case in.Body.Data != deploy.DataEmpty && in.Confirm != "true" && in.Confirm != t.res.Name:
				what := "Volume " + t.res.Name + " leaves " + plan.FromName
				if plan.Running {
					what += fmt.Sprintf(", and %s is stopped for about %d s at the end of the copy", plan.Service, plan.DownSeconds)
				}
				return nil, problem(http.StatusPreconditionRequired, "confirmation_required", "Confirmation required", what+". Repeat the request with ?confirm=true.")
			}
			entry := audit.Entry{Action: "volume.move", ProjectID: t.env.ProjectID, TargetKind: "volume", TargetID: t.resID, TargetName: t.res.Name,
				Meta: map[string]string{"from": plan.FromName, "to": in.Body.To, "data": firstNonEmpty(in.Body.Data, deploy.DataCopy), "environmentId": t.env.ID}}
			out := &moveOut{}
			if in.Body.Data == "backup" {
				id := in.Body.BackupID
				if b := s.newestBackup(ctx, t.env.ID, owner(t), t.resID); id == "" && b != nil {
					id = b.ID
				}
				if id == "" {
					return nil, problem(http.StatusConflict, "no_backup", "There is no backup to start from",
						"Neither "+t.res.Name+" nor the service that uses it has a backup that succeeded. Bring "+plan.FromName+" back, or start over with an empty volume (data=empty).")
				}
				to := in.Body.To
				if to == "" {
					i := plan.Best(func(deploy.MoveTarget) bool { return true })
					if i < 0 {
						var why []string
						for _, x := range plan.Targets {
							why = append(why, x.Name+": "+firstNonEmpty(x.Why, "it cannot take it now"))
						}
						return nil, problem(http.StatusConflict, "no_node_fits", "No node can take volume "+t.res.Name+" now",
							strings.Join(why, ". ")+". Change that, or add a node (Settings, Nodes).")
					}
					to = plan.Targets[i].Node
				}
				b, err := s.st.GetBackup(ctx, id)
				if err != nil {
					return nil, s.fail(err)
				}
				if b.EnvironmentID != t.env.ID { // reading another environment's data needs a right to it
					p, _ := me(ctx)
					if _, _, err := s.Authz.Env(ctx, p, authz.Read, b.EnvironmentID); err != nil {
						return nil, s.fail(err)
					}
				}
				if err := s.backupService().Busy(ctx, t.env.ID, b.ResourceID); err != nil {
					return nil, s.fail(err)
				}
				// Last: the choice counts for the next restore of the volume, so nothing refused above may leave it behind.
				if err := s.deploy.RestoreTo(ctx, t.env.ID, t.resID, to); err != nil {
					return nil, s.fail(err)
				}
				if out.Body.Restore, err = s.backupService().StartRestore(ctx, backup.RestoreRequest{BackupID: id, TargetEnvironmentID: t.env.ID, TargetResourceID: b.ResourceID}); err != nil {
					return nil, s.fail(err)
				}
				return out, s.fail(audited(ctx, entry))
			}
			p, _ := me(ctx)
			if out.Body.Move, err = s.deploy.MoveVolume(ctx, deploy.MoveRequest{EnvironmentID: t.env.ID, VolumeID: t.resID, To: in.Body.To, Data: in.Body.Data, Off: in.Body.Off, By: p.UserID()}); err != nil {
				return nil, s.fail(err)
			}
			return out, s.fail(audited(ctx, entry))
		})

	huma.Register(s.api, huma.Operation{OperationID: "cancel-volume-move", Method: http.MethodDelete, Path: "/v1/environments/{env}/volumes/{id}/move", Tags: tags,
		Summary: "Cancel a volume's move", Description: "The service goes on where it was. Refused once it runs on the other machine: move it back then."},
		func(ctx context.Context, in *movePlanIn) (*struct{ Body deploy.Move }, error) {
			ctx, t, err := access(ctx, authz.Deploy, in.Env, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			m, err := s.deploy.CancelMove(ctx, t.env.ID, t.resID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body deploy.Move }{*m}, s.fail(audited(ctx, audit.Entry{Action: "volume.move.cancel", ProjectID: t.env.ProjectID, TargetKind: "volume", TargetID: t.resID, TargetName: t.res.Name}))
		})

	type copyIn struct {
		Env     string `path:"env"`
		ID      string `path:"id" doc:"The volume resource's id."`
		Node    string `path:"node" doc:"The machine with the old copy, by name or id."`
		Confirm bool   `query:"confirm" doc:"Required: the copy cannot be brought back. It may be newer than the volume: one left on a machine that was lost has no date it is deleted at."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-volume-copy", Method: http.MethodDelete, Path: "/v1/environments/{env}/volumes/{id}/copies/{node}", Tags: tags, DefaultStatus: http.StatusNoContent,
		Summary: "Delete the old copy of a moved volume", Description: "It is deleted within placement.recheck once its machine answers. The volume itself is not touched."},
		func(ctx context.Context, in *copyIn) (*empty, error) {
			ctx, t, err := access(ctx, authz.Edit, in.Env, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if !in.Confirm {
				return nil, confirmRequired("Deleting the old copy of volume "+t.res.Name, "?confirm=true")
			}
			if err := s.deploy.DropCopy(ctx, t.env.ID, t.resID, in.Node); err != nil {
				return nil, s.fail(err)
			}
			return nil, s.fail(audited(ctx, audit.Entry{Action: "volume.copy.delete", ProjectID: t.env.ProjectID, TargetKind: "volume", TargetID: t.resID, TargetName: t.res.Name, Meta: map[string]string{"node": in.Node}}))
		})
}
