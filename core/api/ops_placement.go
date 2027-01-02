package api

import (
	"cmp"
	"context"
	"encoding/json"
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

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/oxums/kild/core/agent"
	"github.com/oxums/kild/core/audit"
	"github.com/oxums/kild/core/authz"
	"github.com/oxums/kild/core/backup"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/flags"
	"github.com/oxums/kild/core/hostmem"
	"github.com/oxums/kild/core/iac"
	"github.com/oxums/kild/core/nodes"
	"github.com/oxums/kild/core/notify"
	"github.com/oxums/kild/core/placement"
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
	return &deploy.Fleet{Fit: s.fitRequired, Book: placement.NewBook(s.st), Machines: &fleetMachines{s: s, seen: map[string]nodeRuns{}}, Config: s.cfg, Staged: s.stagedOn}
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
	server := placement.Node{ID: placement.Server, Name: placement.Server, Region: placement.SetServerRegion.Get(m.s.cfg, config.Instance), Labels: m.s.serverLabels(), Arch: runtime.GOARCH, MemoryFree: -1}
	if use := nodes.UsageOf(u); use.MemoryTotal > 0 {
		server.MemoryFree, server.MemoryTotal = int64(use.MemoryAvailable), int64(use.MemoryTotal) //nolint:gosec // UsageOf keeps them below
		server.DiskFree = use.DiskFree
	}
	out := []placement.Node{server}
	list, _ := m.s.nodes.Places()
	off := !FlagPlacement.On(m.s.cfg, config.Instance)
	for _, p := range list {
		n := placement.Node{ID: p.ID, Name: p.Name, Region: p.Region, Labels: p.Labels, Arch: p.Arch, Out: p.Out, Gone: p.Away, OnlyBuilds: p.OnlyBuilds, MemoryFree: p.MemoryFree, MemoryTotal: p.MemoryTotal, DiskFree: p.DiskFree}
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

// Pull has a node fetch an image, to its end.
func (m *fleetMachines) Pull(ctx context.Context, node, ref, arch string, login *containerv1.ImageAuth) error {
	at, err := m.s.nodeImage(node, ref)
	if err != nil {
		return err
	}
	req := &agentv1.PullImageRequest{Ref: at, Architecture: containerv1.Architecture(containerv1.Architecture_value["ARCHITECTURE_"+strings.ToUpper(arch)])}
	if login != nil {
		req.Auth = &agentv1.RegistryAuth{Username: login.Username, Password: login.Password}
	}
	st, err := agent.Over(m.s.nodes.Client(node)).Agent.PullImage(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	defer st.Close() //nolint:errcheck // what it had to say is in Err
	for st.Receive() {
	}
	return st.Err()
}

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
	Replica    int              `json:"replica" doc:"From 0: its number less one. Numbers have gaps when a place was taken away."`
	Number     int              `json:"number" doc:"Its number, from 1. It keeps it, and is called by it: api-2, 2.api.internal."`
	Place      string           `json:"place" doc:"Where it belongs: any, region:<name>, or a node's id."`
	Node       string           `json:"node,omitempty" doc:"server: the server's own machine. Empty: it waits for one."`
	NodeName   string           `json:"nodeName,omitempty"`
	Region     string           `json:"region,omitempty"`
	State      string           `json:"state" enum:"placed,waiting,unreachable,left_out,standby,live,replaced" doc:"unreachable: its machine does not answer, so nobody knows how it is. On chosen nodes also: left_out (it is not there for now, and nothing waits for it), standby (ready and stopped, for when it is needed), and while an update goes from node to node: live (this node has the new version already) and replaced (this node has handed over to it)."`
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
		o := nodes.Option{ID: n.ID, Name: n.Name, Arch: n.Arch, Region: n.Region, Labels: n.Labels, Usable: n.Out == "", Reason: n.Out}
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

// placementProp is where a service's replicas run (Settings, Replicas). The web widget "placement" draws it.
var placementProp = x{"x-kild-impact": "restart", "type": "object", "title": "Where the replicas run",
	"description": "Left out: on any node, on different ones first.",
	"properties": x{
		"replicas": x{"type": "object", "additionalProperties": x{"type": "integer", "minimum": 0}, "description": "Place to replicas, such as {\"any\": 2, \"region:eu\": 1, \"fra-1\": 1}. any: Kild picks a node, and another one when that is lost. region:<name>: the same, in that region. A node, by name or id (server: the one Kild itself runs on): they belong to it and never move. Together they are config.replicas."},
		"each":     x{"type": "boolean", "description": "One replica on each node, also on those that join later. There is no number of replicas then."},
		"needed":   x{"type": "object", "additionalProperties": x{"type": "object"}, "description": "Nodes whose replicas are ready but stopped until they are needed, each with its rule. At least one replica stays without."},
		"nodes":    x{"type": "array", "items": x{"type": "string"}, "description": "Replicas on any node and in a region only use these nodes, by name or id."},
		"spread":   x{"type": "string", "enum": []string{"spread", "pack", ""}, "description": "For replicas on any node and in a region. Empty: placement.strategy."},
		"required": x{"type": "array", "items": x{"type": "object"}, "description": "What a node needs to have to get a replica, whatever its place: all of it. Such as [{\"type\": \"label\", \"is\": \"ssd\"}, {\"type\": \"ram\", \"amount\": \"5gb+\"}], as in POST /v1/nodes/match. With each, a node that can never have it gets none."},
		"regions":  x{"type": "object", "additionalProperties": x{"type": "integer", "minimum": 0}, "description": "As it was written before: region to replicas, such as {\"eu\": 2}. Counts instead of config.replicas. Use replicas with region:eu."},
	},
	"additionalProperties": false,
	"x-ui":                 x{"widget": "placement", "group": "Resources", "order": 1.5, "docs": "../site/src/content/docs/guides/nodes.mdx#services-on-nodes"}}

func init() { serviceSchema = withProps(serviceSchema, map[string]any{"placement": placementProp}) }

// settlePlaces puts how many replicas a service has, and where they run, into one
// form before it is saved (docs/39, part 1): the total and the places agree, and a
// node is named by its id, so a replica keeps it when it is renamed. cfg is what is
// saved. cur is what there was, for a change of some fields; nil: cfg is all there is.
// doc has the services and volumes that config.placement.required may name; nil: they are not checked.
func (s *Server) settlePlaces(at config.Chain, doc *domain.Document, cfg map[string]any, cur *domain.Resource) error {
	_, placed := cfg["placement"]
	if _, counted := cfg["replicas"]; !placed && !counted {
		return nil
	}
	var in struct {
		Replicas  *float64        `json:"replicas"`
		Placement *placement.Spec `json:"placement"`
	}
	bad := func(field, why string) error { return fmt.Errorf("%w: config.%s: %s", store.ErrInvalid, field, why) }
	if err := remarshal(x{"replicas": cfg["replicas"], "placement": cfg["placement"]}, &in); err != nil {
		return bad("placement", err.Error()+". Write it as {\"replicas\": {\"any\": 2, \"fra-1\": 1}} or {\"each\": true}")
	}
	total := 0.0
	if in.Replicas != nil {
		total = *in.Replicas
	}
	was := placement.PlacesOf(cur)
	named := was.Total() > was.Any // some are in a region or on a node
	var p placement.Places
	switch spec := in.Placement; {
	case spec == nil && (placed || cur == nil): // on any node, however it was
		p.Any = int(total)
	case spec == nil && was.Each:
		if in.Replicas == nil {
			return nil
		}
		return bad("replicas", "It has one replica on each node, so there is no number to set. Say first where they run, with config.placement: {\"replicas\": {\"any\": "+fmt.Sprint(total)+"}}")
	case spec == nil && named: // only the number: more or fewer on any node
		if p = was; in.Replicas == nil {
			cfg["replicas"] = float64(p.Total())
			break
		}
		var ok bool
		if p, ok = was.Scale(int(total)); !ok {
			least := was.Total() - was.Any
			return bad("replicas", fmt.Sprintf("%v in all is too few: %d have a place already (%s). Give those fewer with config.placement, or ask for %d or more", total, least, s.placesText(was, true), least))
		}
		if p.Any != was.Any {
			cfg["placement"] = placementWith(specOf(cur).Config["placement"], p)
		}
	case spec == nil:
		p.Any = int(total)
	default:
		if why := s.checkPlaces(spec, was); why != "" {
			return bad("placement", why)
		}
		if why := s.checkRequired(spec, doc, was); why != "" {
			return bad("placement.required", why)
		}
		raw := x{}
		if err := remarshal(cfg["placement"], &raw); err != nil {
			return err
		}
		if delete(raw, "required"); len(spec.Required) > 0 {
			var list []any
			if err := remarshal(spec.Required, &list); err != nil {
				return err
			}
			raw["required"] = list
		}
		switch p = spec.Places(total); {
		case p.Each && in.Replicas != nil:
			return bad("replicas", "With one replica on each node (config.placement.each) there is no number to set. Leave replicas out")
		case p.Each:
			if delete(cfg, "replicas"); cur != nil {
				cfg["replicas"] = nil
			}
		case spec.Replicas == nil: // only which nodes, or regions as they were written before: nothing to settle
			if in.Replicas == nil && p.Total() == p.Any {
				p.Any = 0 // the number stays as it is
			}
		case len(spec.Replicas) > 0 && in.Replicas != nil && int(total) != p.Total():
			return bad("replicas", fmt.Sprintf("replicas is %v, and the places add up to %d (%s). Change one of them, or leave replicas out", total, p.Total(), s.placesText(p, false)))
		default:
			cfg["replicas"] = float64(p.Total())
		}
		if spec.Needed != nil {
			needed := map[string]any{}
			for id, rule := range spec.Needed {
				needed[id] = rule
			}
			raw["needed"] = needed
		}
		if spec.Replicas != nil {
			raw = placementWith(raw, p)
		}
		if cfg["placement"] = raw; len(raw) == 0 && spec.Replicas != nil { // only on any node: as if nobody had said where
			if delete(cfg, "placement"); cur != nil {
				cfg["placement"] = nil
			}
		}
	}
	if why := s.onlyNeeded(p); why != "" {
		return bad("placement", why)
	}
	if most := placement.SetMax.Get(s.cfg, at); p.Total() > most {
		return bad("replicas", fmt.Sprintf("That is %d replicas, and a service has at most %d here. Choose fewer, or raise the limit: kild config set placement.replicas.max %d", p.Total(), most, p.Total()))
	}
	return nil
}

// placementWith is raw, a saved config.placement, with the places of p. Everything else in it stays.
func placementWith(raw any, p placement.Places) x {
	out := x{}
	_ = remarshal(raw, &out) // it was read before
	if out == nil {
		out = x{}
	}
	delete(out, "regions")
	delete(out, "replicas")
	if of := p.Spec().Replicas; len(of) > 0 {
		to := x{}
		for place, n := range of {
			to[place] = float64(n)
		}
		out["replicas"] = to
	}
	return out
}

// checkPlaces refuses places there are not, and puts the nodes' ids in place of their
// names. was are the places there were: a node that is gone by now may stay in them.
func (s *Server) checkPlaces(p *placement.Spec, was placement.Places) string {
	switch {
	case p.Each && len(p.Replicas)+len(p.Before) > 0:
		return "It has both each, which is one replica on every node, and a list of places. Keep one of them"
	case p.Each && len(p.Nodes) > 0:
		return "each puts a replica on every node, so nodes cannot narrow it down. Say with required what a node needs to have, such as [{\"type\": \"label\", \"is\": \"ssd\"}], or name the nodes in replicas, such as {\"replicas\": {\"fra-1\": 1, \"ber-1\": 1}}"
	case len(p.Replicas) > 0 && len(p.Before) > 0:
		return "It has both replicas and regions, which is how it was written before. Move the regions into replicas, such as {\"region:eu\": 2}"
	}
	ids := map[string]string{placement.Server: placement.Server} // name or id → id
	for id := range was.Nodes {
		ids[id] = id
	}
	for id := range was.Needed {
		ids[id] = id
	}
	var names, regions []string
	for _, n := range s.fleet.List() {
		ids[n.ID], ids[n.Name], names = n.ID, n.ID, append(names, n.Name)
		if n.Region != "" && !slices.Contains(regions, n.Region) {
			regions = append(regions, n.Region)
		}
	}
	if r := placement.SetServerRegion.Get(s.cfg, config.Instance); r != "" && !slices.Contains(regions, r) {
		regions = append(regions, r)
	}
	slices.Sort(regions)
	if len(names) == 0 {
		names = []string{placement.Server}
	}
	noNode := func(name string) string {
		return fmt.Sprintf("There is no node %q. There are: %s", name, strings.Join(names, ", "))
	}
	inRegion := func(r string, n int) string {
		switch {
		case n < 0:
			return fmt.Sprintf("Region %s cannot have %d replicas. Give it 0 or more", r, n)
		case n == 0 || slices.Contains(regions, r):
			return ""
		case len(regions) == 0:
			return fmt.Sprintf("There is no region %q. No node has a region yet: give one to a node on Settings, Nodes", r)
		}
		return fmt.Sprintf("There is no region %q. There are: %s", r, strings.Join(regions, ", "))
	}
	for _, r := range slices.Sorted(maps.Keys(p.Before)) {
		if why := inRegion(r, p.Before[r]); why != "" {
			return why
		}
	}
	for _, n := range p.Nodes {
		if ids[n] == "" {
			return noNode(n)
		}
	}
	if p.Replicas != nil {
		to, some := map[string]int{}, false
		for _, place := range slices.Sorted(maps.Keys(p.Replicas)) {
			n, id := p.Replicas[place], place
			switch {
			case place == placement.AnyNode && n < 0:
				return fmt.Sprintf("any cannot be %d. Give it 0 or more", n)
			case place == placement.AnyNode:
			case placement.RegionOf(place) != "":
				if why := inRegion(placement.RegionOf(place), n); why != "" {
					return why
				}
			default:
				if id = ids[place]; id == "" {
					return noNode(place) + ". Other places are any and region:<name>"
				}
				if n < 0 {
					return fmt.Sprintf("Node %q cannot have %d replicas. Give it 0 or more", place, n)
				}
			}
			if _, twice := to[id]; twice {
				return fmt.Sprintf("Node %q is there twice, by its name and by its id. Keep one", place)
			}
			if to[id] = n; n == 0 {
				delete(to, id)
			}
			some = some || n > 0
		}
		if !some {
			return "No place has a replica, so the service would run nowhere. Give one of them at least 1, or pause the service instead"
		}
		p.Replicas = to
	}
	if p.Needed != nil {
		to := map[string]json.RawMessage{}
		for _, name := range slices.Sorted(maps.Keys(p.Needed)) {
			id := ids[name]
			if id == "" {
				return noNode(name)
			}
			if p.Replicas[id] < 1 && !p.Each {
				return fmt.Sprintf("Node %q is under needed, and no replica belongs to it. Give it one in replicas, or take it out of needed", name)
			}
			to[id] = p.Needed[name]
		}
		p.Needed = to
	}
	return ""
}

// onlyNeeded says why places whose replicas all wait until they are needed (D519) cannot be.
func (s *Server) onlyNeeded(p placement.Places) string {
	always := p.Free() > 0 || len(p.Needed) == 0
	if p.Each {
		always = len(p.Needed) < len(s.fleet.List())
	}
	for id := range p.Nodes {
		always = always || !p.NeedsCall(id)
	}
	if always || p.Total() == 0 && !p.Each {
		return ""
	}
	return "Every replica only runs when it is needed, so none would answer until then. Let at least one run all the time: take its node out of needed"
}

// placesText is where replicas run, such as "any 2, region eu 1, berlin-1 1". named: without those on any node.
func (s *Server) placesText(p placement.Places, named bool) string {
	var out []string
	if p.Any > 0 && !named {
		out = append(out, fmt.Sprintf("any %d", p.Any))
	}
	for _, r := range slices.Sorted(maps.Keys(p.Regions)) {
		out = append(out, fmt.Sprintf("region %s %d", r, p.Regions[r]))
	}
	for _, id := range slices.SortedFunc(maps.Keys(p.Nodes), placement.ServerFirst) {
		out = append(out, fmt.Sprintf("%s %d", s.nodes.Name(id), p.Nodes[id]))
	}
	return strings.Join(out, ", ")
}

// placesAt is where a limit for an environment's services is looked up.
func placesAt(projectID, envID string) config.Chain {
	at := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: projectID}}
	if envID != "" {
		at = append(at, config.Ref{Scope: config.ScopeEnvironment, ID: envID})
	}
	return at
}

// placementProblems checks where the replicas of a project file run, against the machines there are,
// and writes it as it is saved. So it comes before the file is compared with what there is.
func (s *Server) placementProblems(at config.Chain, b *iac.Body, live *domain.Document) []iac.Problem {
	var out []iac.Problem
	for key, r := range b.Resources {
		if r == nil {
			continue
		}
		cfg, _ := r.Spec["config"].(map[string]any)
		if err := s.settlePlaces(at, withFile(live, b), cfg, nil); err != nil {
			out = append(out, iac.Problem{Path: "/resources/" + strings.NewReplacer("~", "~0", "/", "~1").Replace(key) + "/spec/config/placement", Message: strings.TrimPrefix(err.Error(), store.ErrInvalid.Error()+": ")})
		}
	}
	slices.SortFunc(out, func(a, b iac.Problem) int { return strings.Compare(a.Path, b.Path) })
	return out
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
		home := placement.HomeOf(d.Place) // the node it belongs to
		x := ReplicaPlace{Replica: r.Replica, Number: r.Replica + 1, Place: cmp.Or(d.Place, placement.AnyNode), Node: r.Node, Region: d.Region, State: "placed", Reason: d.Reason, Looked: d.Looked}
		if !d.At.IsZero() {
			x.At = &d.At
		}
		if d.From != "" {
			x.MovedFrom = v.name(d.From)
		}
		switch {
		case r.State == placement.StateYielded:
			x.State = "replaced"
		case r.State != placement.StatePlaced:
			x.State = r.State // the rest have the names people see
		case r.Node == "":
			x.State = "waiting"
		}
		if node := firstNonEmpty(r.Node, home); node != "" { // one that belongs to a node says so while it waits, too
			x.NodeName = v.name(node)
		}
		if h := v.health[r.Node]; h.Gone {
			x.State = "unreachable"
			if !h.Since.IsZero() {
				since := h.Since
				x.GoneSince = &since
				if !r.Bound && home == "" { // one that belongs to a node waits for it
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
