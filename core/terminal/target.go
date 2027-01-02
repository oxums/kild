package terminal

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/store"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	"github.com/oxums/kild/gen/kild/container/v1/containerv1connect"
)

// Workloads finds the running workloads of a service: the web terminal,
// the file browser and the SSH gateway all start here.
type Workloads struct {
	Store  store.Store
	Engine *deploy.Engine
}

// Replica is one running copy of a service.
type Replica struct {
	Index     int    `json:"index" doc:"0-based replica number."`
	Handle    string `json:"handle" doc:"The container backend's handle."`
	StartedMs int64  `json:"startedMs,omitempty"`
	Healthy   bool   `json:"healthy"`
	// The image's own command (Workload.image_command), when the backend said.
	ImageCommand []string `json:"-"`
}

// Workload is the replica a call works on, and how to reach it.
type Workload struct {
	Backend      containerv1connect.ContainerServiceClient
	BackendID    string // component instance id
	Caps         *containerv1.Capabilities
	DeploymentID string
	Replica      Replica
	Replicas     []Replica // every running replica, by index
	Snapshot     deploy.Snapshot
	// Find lists this workload (labels) to read what Replica lacks, such as
	// its image command; nil when Replica came from a listing already.
	Find map[string]string
}

// VM reports a virtual machine: it has a console instead of shells (D368).
func (w *Workload) VM() bool {
	return w.Snapshot.Resource != nil && w.Snapshot.Resource.Kind == domain.KindVM
}

// Problem is an error a person can act on: what happened, why, how to fix.
type Problem struct {
	Code   string // stable: not_deployed, not_running, unsupported, no_replica, backend
	Title  string
	Detail string
	Status int // HTTP status
}

func (p *Problem) Error() string { return p.Title + ": " + p.Detail }

func problem(status int, code, title, detail string) *Problem {
	return &Problem{Code: code, Title: title, Detail: detail, Status: status}
}

// Find returns replica (or the first running one when replica < 0) of a
// service's serving deployment, for who opens something in it: one that is
// paused while it sleeps is woken, since nothing answers in it.
func (w *Workloads) Find(ctx context.Context, envID string, res *domain.Resource, resID string, replica int) (*Workload, error) {
	return w.find(ctx, envID, res, resID, replica, true)
}

// Look is Find for who only shows what runs. It wakes nothing.
func (w *Workloads) Look(ctx context.Context, envID string, res *domain.Resource, resID string) (*Workload, error) {
	return w.find(ctx, envID, res, resID, -1, false)
}

func (w *Workloads) find(ctx context.Context, envID string, res *domain.Resource, resID string, replica int, wake bool) (*Workload, error) {
	name := resID
	if res != nil && res.Name != "" {
		name = res.Name
	}
	serving, err := w.Store.ServingDeployments(ctx, envID)
	if err != nil {
		return nil, err
	}
	d := serving[resID]
	if d == nil {
		return nil, problem(409, "not_deployed", name+" is not running",
			"It has no live deployment, so there is no container to open. Deploy it first: Deployments tab → Deploy, or `kild up`.")
	}
	if wake {
		if d, err = w.Engine.Thaw(ctx, d); err != nil {
			return nil, problem(409, "wake_failed", name+" is asleep and did not wake up",
				strings.TrimSuffix(err.Error(), ".")+". Its deploy logs say more. Start it from its menu, then try again.")
		}
	}
	if d.State == domain.DeploySleeping {
		return nil, problem(409, "sleeping", name+" is asleep",
			"Serverless services sleep when idle and have no container until a request wakes them. Open its URL to wake it, then try again.")
	}
	snap := deploy.ReadSnapshot(d)
	backendID := snap.Bindings[deploy.KindContainer]
	if backendID == "" {
		return nil, problem(409, "backend", "No container backend", "The live deployment names no container backend. Redeploy the service.")
	}
	be, err := w.Engine.Components().Container(backendID)
	if err != nil {
		return nil, problem(503, "backend", "Container backend unreachable", err.Error())
	}
	caps, err := be.GetCapabilities(ctx, connect.NewRequest(&containerv1.GetCapabilitiesRequest{}))
	if err != nil {
		return nil, problem(503, "backend", "Container backend unreachable",
			fmt.Sprintf("%s did not answer (%s). Check it in Settings → Components; its logs say why.", backendID, connectMsg(err)))
	}
	list, err := be.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{deploy.LabelDeployment: d.ID}}))
	if err != nil {
		return nil, problem(503, "backend", "Container backend unreachable", connectMsg(err))
	}
	out := &Workload{Backend: be, BackendID: backendID, Caps: caps.Msg.Capabilities, DeploymentID: d.ID, Snapshot: snap}
	silent := false
	for _, wl := range list.Msg.Workloads {
		silent = silent || deploy.Silent(wl)
		if wl.State != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING || wl.GetSpec().GetLabels()[deploy.LabelCron] == "1" {
			continue
		}
		idx, _ := strconv.Atoi(wl.GetSpec().GetLabels()[deploy.LabelReplica])
		out.Replicas = append(out.Replicas, Replica{Index: idx, Handle: wl.Handle, StartedMs: wl.StartedAtMs, ImageCommand: wl.ImageCommand,
			Healthy: wl.Health != containerv1.Health_HEALTH_UNHEALTHY})
	}
	slices.SortFunc(out.Replicas, func(a, b Replica) int { return a.Index - b.Index })
	if len(out.Replicas) == 0 && silent {
		return nil, problem(503, "backend", "The machine "+name+" runs on does not answer",
			"Nobody can say what runs there until it is back. Check it in Settings → Nodes, then try again.")
	}
	if len(out.Replicas) == 0 {
		return nil, problem(409, "not_running", name+" has no running container",
			"Its deployment exists but no replica is running right now (starting, restarting or crashed). Check its runtime logs, then try again.")
	}
	if replica < 0 {
		out.Replica = out.Replicas[0]
		return out, nil
	}
	for _, r := range out.Replicas {
		if r.Index == replica {
			out.Replica = r
			return out, nil
		}
	}
	return nil, problem(404, "no_replica", fmt.Sprintf("No replica %d", replica),
		fmt.Sprintf("%s runs %d replica(s) right now: %s. Pick one of those.", name, len(out.Replicas), replicaList(out.Replicas)))
}

// RunsSince reports whether the replica still runs in the container it had at t.
func (w *Workload) RunsSince(ctx context.Context, t time.Time) (bool, error) {
	labels := w.Find
	if labels == nil {
		labels = map[string]string{deploy.LabelDeployment: w.DeploymentID}
	}
	list, err := w.Backend.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: labels}))
	if err != nil {
		return false, err
	}
	for _, x := range list.Msg.Workloads {
		if x.Handle == w.Replica.Handle {
			return x.State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING && x.StartedAtMs <= t.UnixMilli(), nil
		}
	}
	return false, nil
}

func replicaList(rs []Replica) string {
	s := ""
	for i, r := range rs {
		if i > 0 {
			s += ", "
		}
		s += strconv.Itoa(r.Index)
	}
	return s
}

func connectMsg(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}

// Problem lets the API turn it into an RFC 9457 problem (core/api fail).
func (p *Problem) Problem() (int, string, string, string) { return p.Status, p.Code, p.Title, p.Detail }
