package deploy

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/oxums/kild/core/component"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/hostmem"
	"github.com/oxums/kild/core/nodematch"
	"github.com/oxums/kild/core/placement"
	"github.com/oxums/kild/core/store"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	"github.com/oxums/kild/gen/kild/container/v1/containerv1connect"
	filesv1 "github.com/oxums/kild/gen/kild/files/v1"
	networkv1 "github.com/oxums/kild/gen/kild/network/v1"
	"github.com/oxums/kild/gen/kild/network/v1/networkv1connect"
	volumev1 "github.com/oxums/kild/gen/kild/volume/v1"
	"github.com/oxums/kild/gen/kild/volume/v1/volumev1connect"
)

// Services on several machines (D356). A deployment keeps the bindings it always
// had ("agent:container"), and the clients of those are what knows that a part
// of it runs elsewhere: a call about a workload, a handle, an attachment or a
// volume goes to the machine that has it, and a list is every machine's. So
// everything built on these contracts (terminals, files, backups, metrics,
// restarts) works wherever something runs, without knowing.
//
// The two tables (core/placement.Book) decide where that is, never what a
// machine says it runs: a copy that was replaced while its machine was away is
// not in any list. The supervisor removes those (place_lost.go).

// Machines is what the engine asks about the machines of this Kild (core/api over core/nodes and core/mesh).
type Machines interface {
	// Exists reports whether another machine than the server's ever joined.
	Exists() bool
	// List is every machine, the server first, with what it has free. Lacks,
	// Image and Replicas are the engine's to fill in.
	List() []placement.Node
	// Health is what is known of the machines something was placed on, removed ones included.
	Health(ids []string) map[string]placement.Health
	// Reach is nil while a machine is connected, else says since when it is not.
	Reach(node string) error
	// Path is nil when a machine and the server share a network (core/mesh).
	Path(node string) error
	// Where is the address of a workload on another machine, "" for none.
	Where(node, workload string) string
	// Names changes what a workload is found under in its environment, without
	// asking its machine; nil: nothing of it is known any more.
	Names(ctx context.Context, node, workload string, aliases []string)
	// Image is an image as a machine asks for it.
	Image(node, ref string) (string, error)
	// Pull has a machine fetch an image now, for a start that comes later. login: nil for none.
	Pull(ctx context.Context, node, ref, arch string, login *containerv1.ImageAuth) error
	// Instance says whether a machine runs a component, and if not why: it is
	// ErrNoComponent only when the machine said so. Anything else is no answer.
	Instance(ctx context.Context, node, kind, name string) error
	// Memory is how another machine is off for memory now.
	Memory(ctx context.Context, node string, a hostmem.Ask) (hostmem.Answer, error)
	// SwapBy is who manages another machine's swap (SwapKild, SwapSystem), "" when nobody chose.
	SwapBy(node string) string
}

// ErrNoComponent: a machine answered, and what it runs does not include the component.
var ErrNoComponent = errors.New("the node does not run that component")

// Fleet is where everything runs.
type Fleet struct {
	Book *placement.Book
	Machines
	Config *config.Resolver
	// Staged picks the machine for a volume a restore makes (LabelStaged is set), whose service it is for.
	Staged func(ctx context.Context, spec *volumev1.VolumeSpec) (node string, err error)
	// Fit says which machines have what a service of an environment requires, by id. there: it runs on those, so only what they are counts, not what is free.
	Fit func(ctx context.Context, envID string, required []nodematch.Need, there map[string]bool) (map[string]nodematch.Place, error)
}

// LabelBeside names a volume whose machine a workload runs on without mounting it.
const LabelBeside = "kild.beside"

// LabelStaged marks a volume a restore fills (core/backup.LabelBackup).
const LabelStaged = "kild.backup"

// SetAskTimeout is how long one machine may keep an answer about all of them waiting.
var SetAskTimeout = config.NewDuration("placement.ask_timeout", 5*time.Second, config.GroupOf("Placement"), config.IsAdvanced(), config.UnitOf("ms"), config.Range(200, 60_000),
	config.Desc("Wait for one node", "How long a node may take to say what it runs before the answer is given without it, and what is placed there counts as unknown."))

// On reports whether there is more than the server to look at. Until the rows
// are read nobody knows, and every call says so instead of taking the server for all there is.
func (f *Fleet) On() bool { return f != nil && (!f.Book.Loaded() || f.Book.Rows() || f.Exists()) }

// Several reports whether anything runs, or can run, on another machine. A
// server alone has rows too, for what has a GPU (gpu.go).
func (f *Fleet) Several() bool { return f != nil && (f.Exists() || f.Book.Away()) }

var errNotLoaded = connect.NewError(connect.CodeUnavailable, errors.New("which machine runs what is still being read from the database"))

// Node is the machine a workload runs on, "" for the server's own.
func (f *Fleet) Node(workload string) string {
	if f == nil {
		return ""
	}
	r, _ := f.Book.At(workload)
	return nodeID(r.Node)
}

// home is the machine a workload belongs on: where its row says, else where the
// volume it mounts is (a restore's helper has no row).
func (f *Fleet) home(wid string, spec *containerv1.WorkloadSpec) (string, error) {
	if !f.Book.Loaded() {
		return "", errNotLoaded // it could belong elsewhere
	}
	if r, ok := f.Book.At(wid); ok {
		if r.Node == "" {
			return "", connect.NewError(connect.CodeUnavailable, errWaiting)
		}
		return nodeID(r.Node), nil
	}
	for _, m := range spec.GetMounts() {
		if l, ok := f.Book.Lease(m.VolumeId); ok {
			return nodeID(l.Node), nil
		}
	}
	if l, ok := f.Book.Lease(spec.GetLabels()[LabelBeside]); ok {
		return nodeID(l.Node), nil
	}
	return "", nil
}

// other reports a machine of another processor than the server's.
func (f *Fleet) other(node string) bool {
	return slices.ContainsFunc(f.List(), func(n placement.Node) bool { return n.ID == node && n.Arch != "" && n.Arch != runtime.GOARCH })
}

// nodeID is a machine's id in instance ids, where the server is "".
func nodeID(node string) string {
	if node == placement.Server {
		return ""
	}
	return node
}

// nodeName is the reverse.
func nodeName(node string) string { return firstOf(node, placement.Server) }

// at marks a handle or an attachment with its machine; on takes it apart again.
func at(node, id string) string {
	if node == "" || id == "" {
		return id
	}
	return "@" + node + "/" + id
}

func on(id string) (node, raw string) {
	if rest, ok := strings.CutPrefix(id, "@"); ok {
		if n, raw, ok := strings.Cut(rest, "/"); ok {
			return n, raw
		}
	}
	return "", id
}

// ---- containers ----

// onServer is the client for what runs on the server's own machine alone: a node
// that does not answer keeps nobody waiting.
func onServer(c containerv1connect.ContainerServiceClient) containerv1connect.ContainerServiceClient {
	if f, ok := c.(*fleetContainers); ok {
		return f.ContainerServiceClient
	}
	return c
}

// Containers is the client of a container backend that also knows the same
// backend on other machines. raw makes the client of one instance.
func (f *Fleet) Containers(id string, raw func(string) (containerv1connect.ContainerServiceClient, error), conn func(string) (component.Conn, error)) (containerv1connect.ContainerServiceClient, error) {
	base, err := raw(id)
	node, name, ok := ParseAgentID(id)
	if err != nil || !ok || node != "" || !f.On() {
		return base, err
	}
	c := &fleetContainers{ContainerServiceClient: base, f: f, name: name, raw: raw}
	c.streams = containerv1connect.NewContainerServiceClient(first{func(path string, msg []byte) (component.Conn, []byte, error) {
		var m proto.Message
		var h *string
		switch path[strings.LastIndexByte(path, '/')+1:] {
		case "Exec":
			r := &containerv1.ExecRequest{}
			if err := proto.Unmarshal(msg, r); err != nil || r.GetStart() == nil {
				return component.Conn{}, nil, errNoStart
			}
			m, h = r, &r.GetStart().Handle
		case "PortForward":
			r := &containerv1.PortForwardRequest{}
			if err := proto.Unmarshal(msg, r); err != nil || r.GetStart() == nil {
				return component.Conn{}, nil, errNoStart
			}
			m, h = r, &r.GetStart().Handle
		default:
			r := &filesv1.WriteFileRequest{}
			if err := proto.Unmarshal(msg, r); err != nil || r.GetStart() == nil {
				return component.Conn{}, nil, errNoStart
			}
			m, h = r, &r.GetStart().Target
		}
		var node string
		node, *h = on(*h)
		return dialed(conn, AgentID(node, name), m)
	}}, "http://fleet")
	return c, nil
}

type fleetContainers struct {
	containerv1connect.ContainerServiceClient // the server's own machine's
	f                                         *Fleet
	name                                      string
	raw                                       func(string) (containerv1connect.ContainerServiceClient, error)
	streams                                   containerv1connect.ContainerServiceClient
}

func (c *fleetContainers) of(node string) (containerv1connect.ContainerServiceClient, error) {
	if node == "" {
		return c.ContainerServiceClient, nil
	}
	return c.raw(AgentID(node, c.name))
}

// handled is one call about a handle, on its machine.
func handled[Req, Res any](ctx context.Context, c *fleetContainers, h *string, req *connect.Request[Req],
	call func(containerv1connect.ContainerServiceClient, context.Context, *connect.Request[Req]) (*connect.Response[Res], error), w func(*Res) *containerv1.Workload,
) (*connect.Response[Res], error) {
	node, raw := on(*h)
	cl, err := c.of(node)
	if err != nil {
		return nil, err
	}
	was := *h
	*h = raw
	res, err := call(cl, ctx, req)
	*h = was // the caller's own message
	if err == nil && w != nil && w(res.Msg) != nil {
		w(res.Msg).Handle = at(node, w(res.Msg).Handle)
	}
	return res, err
}

type containerClient = containerv1connect.ContainerServiceClient

func (c *fleetContainers) Validate(ctx context.Context, req *connect.Request[containerv1.ValidateRequest]) (*connect.Response[containerv1.ValidateResponse], error) {
	node, err := c.f.home(req.Msg.GetSpec().GetWorkloadId(), req.Msg.Spec)
	if err != nil {
		return nil, err
	}
	cl, err := c.of(node)
	if err != nil {
		return nil, err
	}
	return cl.Validate(ctx, req)
}

func (c *fleetContainers) Apply(ctx context.Context, req *connect.Request[containerv1.ApplyRequest]) (*connect.Response[containerv1.ApplyResponse], error) {
	node, err := c.f.home(req.Msg.GetSpec().GetWorkloadId(), req.Msg.Spec)
	if err != nil {
		return nil, err
	}
	cl, err := c.of(node)
	if err != nil {
		return nil, err
	}
	if node != "" { // as that machine asks for the image
		m := proto.CloneOf(req.Msg)
		ref, err := c.f.Image(node, m.GetSpec().GetImage().GetRef())
		if err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, err)
		}
		m.Spec.Image = imageOf(ref)
		// A service without one means the server's, on every machine. A helper beside a volume (a restore, an upgrade) has no row, and runs as the machine does.
		if _, placed := c.f.Book.At(m.Spec.WorkloadId); placed && m.Spec.Architecture == containerv1.Architecture_ARCHITECTURE_UNSPECIFIED && c.f.other(node) {
			m.Spec.Architecture = containerv1.Architecture(containerv1.Architecture_value["ARCHITECTURE_"+strings.ToUpper(runtime.GOARCH)])
		}
		req = connect.NewRequest(m)
	}
	res, err := cl.Apply(ctx, req)
	if err == nil && res.Msg.Workload != nil {
		res.Msg.Workload.Handle = at(node, res.Msg.Workload.Handle)
	}
	return res, err
}

func (c *fleetContainers) Stop(ctx context.Context, req *connect.Request[containerv1.StopRequest]) (*connect.Response[containerv1.StopResponse], error) {
	return handled(ctx, c, &req.Msg.Handle, req, containerClient.Stop, (*containerv1.StopResponse).GetWorkload)
}

func (c *fleetContainers) Signal(ctx context.Context, req *connect.Request[containerv1.SignalRequest]) (*connect.Response[containerv1.SignalResponse], error) {
	return handled(ctx, c, &req.Msg.Handle, req, containerClient.Signal, nil)
}

func (c *fleetContainers) Pause(ctx context.Context, req *connect.Request[containerv1.PauseRequest]) (*connect.Response[containerv1.PauseResponse], error) {
	return handled(ctx, c, &req.Msg.Handle, req, containerClient.Pause, (*containerv1.PauseResponse).GetWorkload)
}

func (c *fleetContainers) Unpause(ctx context.Context, req *connect.Request[containerv1.UnpauseRequest]) (*connect.Response[containerv1.UnpauseResponse], error) {
	return handled(ctx, c, &req.Msg.Handle, req, containerClient.Unpause, (*containerv1.UnpauseResponse).GetWorkload)
}

func (c *fleetContainers) Delete(ctx context.Context, req *connect.Request[containerv1.DeleteRequest]) (*connect.Response[containerv1.DeleteResponse], error) {
	return handled(ctx, c, &req.Msg.Handle, req, containerClient.Delete, nil)
}

func (c *fleetContainers) Update(ctx context.Context, req *connect.Request[containerv1.UpdateRequest]) (*connect.Response[containerv1.UpdateResponse], error) {
	return handled(ctx, c, &req.Msg.Handle, req, containerClient.Update, (*containerv1.UpdateResponse).GetWorkload)
}

func (c *fleetContainers) Reclaim(ctx context.Context, req *connect.Request[containerv1.ReclaimRequest]) (*connect.Response[containerv1.ReclaimResponse], error) {
	return handled(ctx, c, &req.Msg.Handle, req, containerClient.Reclaim, nil)
}

func (c *fleetContainers) Files(ctx context.Context, req *connect.Request[filesv1.FilesRequest]) (*connect.Response[filesv1.FilesResponse], error) {
	return handled(ctx, c, &req.Msg.Target, req, containerClient.Files, nil)
}

func (c *fleetContainers) Checkpoint(ctx context.Context, req *connect.Request[containerv1.CheckpointRequest]) (*connect.Response[containerv1.CheckpointResponse], error) {
	return handled(ctx, c, &req.Msg.Handle, req, containerClient.Checkpoint, (*containerv1.CheckpointResponse).GetWorkload)
}

func (c *fleetContainers) Restore(ctx context.Context, req *connect.Request[containerv1.RestoreRequest]) (*connect.Response[containerv1.RestoreResponse], error) {
	return handled(ctx, c, &req.Msg.Handle, req, containerClient.Restore, (*containerv1.RestoreResponse).GetWorkload)
}

func (c *fleetContainers) Logs(ctx context.Context, req *connect.Request[containerv1.LogsRequest]) (*connect.ServerStreamForClient[containerv1.LogsResponse], error) {
	node, raw := on(req.Msg.Handle)
	cl, err := c.of(node)
	if err != nil {
		return nil, err
	}
	m := proto.CloneOf(req.Msg)
	m.Handle = raw
	return cl.Logs(ctx, connect.NewRequest(m))
}

func (c *fleetContainers) ReadFile(ctx context.Context, req *connect.Request[filesv1.ReadFileRequest]) (*connect.ServerStreamForClient[filesv1.ReadFileResponse], error) {
	node, raw := on(req.Msg.Target)
	cl, err := c.of(node)
	if err != nil {
		return nil, err
	}
	m := proto.CloneOf(req.Msg)
	m.Target = raw
	return cl.ReadFile(ctx, connect.NewRequest(m))
}

func (c *fleetContainers) Exec(ctx context.Context) *connect.BidiStreamForClient[containerv1.ExecRequest, containerv1.ExecResponse] {
	return c.streams.Exec(ctx)
}

func (c *fleetContainers) PortForward(ctx context.Context) *connect.BidiStreamForClient[containerv1.PortForwardRequest, containerv1.PortForwardResponse] {
	return c.streams.PortForward(ctx)
}

func (c *fleetContainers) WriteFile(ctx context.Context) *connect.ClientStreamForClient[filesv1.WriteFileRequest, filesv1.WriteFileResponse] {
	return c.streams.WriteFile(ctx)
}

// List is what runs, wherever that is. A workload whose machine does not answer
// is in it with an unknown state (the contract's UNSPECIFIED: it may well run),
// so nobody takes it for gone and starts it a second time.
func (c *fleetContainers) List(ctx context.Context, req *connect.Request[containerv1.ListRequest]) (*connect.Response[containerv1.ListResponse], error) {
	if !c.f.Book.Loaded() {
		return nil, errNotLoaded
	}
	rows := c.f.Book.All()
	if dep := req.Msg.Labels[LabelDeployment]; dep != "" {
		rows = c.f.Book.Of(dep)
	}
	rows = slices.DeleteFunc(rows, func(r store.Placement) bool { return nodeID(r.Node) == "" || r.Backend != c.name })
	if req.Msg.Labels[LabelDeployment] == "" { // a restore's helper is where its volume is
		rows = append(rows, c.f.holders()...)
	}
	here := func(node string, w *containerv1.Workload) bool {
		at, err := c.f.home(w.WorkloadId, w.Spec)
		return err == nil && at == node
	}
	res, err := c.ContainerServiceClient.List(ctx, req)
	if err != nil {
		return nil, err
	}
	res.Msg.Workloads = slices.DeleteFunc(res.Msg.Workloads, func(w *containerv1.Workload) bool { return !here("", w) })
	for _, part := range eachNode(ctx, c.f, rows, func(ctx context.Context, node string, rows []store.Placement) []*containerv1.Workload {
		var got *connect.Response[containerv1.ListResponse]
		cl, err := c.of(node)
		if err == nil {
			got, err = cl.List(ctx, connect.NewRequest(proto.CloneOf(req.Msg)))
		}
		var out []*containerv1.Workload
		if err != nil {
			for _, r := range rows {
				if r.Workload == "" {
					continue // only a volume
				}
				if w := unknown(r, node, err); labelled(w, req.Msg.Labels) {
					out = append(out, w)
				}
			}
			return out
		}
		for _, w := range got.Msg.Workloads {
			if here(node, w) {
				w.Handle = at(node, w.Handle)
				out = append(out, w)
			}
		}
		return out
	}) {
		res.Msg.Workloads = append(res.Msg.Workloads, part...)
	}
	return res, nil
}

// unknown stands for a workload on a machine that does not answer. Its message says so.
func unknown(r store.Placement, node string, err error) *containerv1.Workload {
	w := &containerv1.Workload{Handle: at(node, r.Workload), WorkloadId: r.Workload, State: containerv1.WorkloadState_WORKLOAD_STATE_UNSPECIFIED, Message: connectMsg(err),
		CreatedAtMs: r.UpdatedAt.UnixMilli(),
		Spec: &containerv1.WorkloadSpec{WorkloadId: r.Workload, Labels: map[string]string{LabelManaged: "1", LabelEnvironment: r.EnvironmentID, LabelResource: r.ResourceID,
			LabelDeployment: r.DeploymentID}}}
	if r.Replica < 0 {
		w.Spec.Labels[LabelCron] = "1"
	} else {
		w.Spec.Labels[LabelReplica] = fmt.Sprint(r.Replica)
	}
	return w
}

// Silent reports a workload nobody can say anything about: its machine does not answer.
func Silent(w *containerv1.Workload) bool {
	node, _ := on(w.GetHandle())
	return node != "" && w.GetState() == containerv1.WorkloadState_WORKLOAD_STATE_UNSPECIFIED
}

func labelled(w *containerv1.Workload, want map[string]string) bool {
	for k, v := range want {
		if w.Spec.Labels[k] != v {
			return false
		}
	}
	return true
}

// eachNode asks the machines rows are on, all at the same time.
func eachNode[T any](ctx context.Context, f *Fleet, rows []store.Placement, ask func(ctx context.Context, node string, rows []store.Placement) T) []T {
	by := map[string][]store.Placement{}
	var ids []string
	for _, r := range rows {
		if by[r.Node] == nil {
			ids = append(ids, r.Node)
		}
		by[r.Node] = append(by[r.Node], r)
	}
	slices.Sort(ids)
	out := make([]T, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() {
			cctx, cancel := context.WithTimeout(ctx, SetAskTimeout.Get(f.Config, config.Instance))
			defer cancel()
			out[i] = ask(cctx, id, by[id])
		})
	}
	wg.Wait()
	return out
}

// ---- networks ----

// Networks is the client of a network component that also knows the same one on
// other machines. A workload is attached on its own machine: attachAs asks for
// that one by its id.
func (f *Fleet) Networks(id string, raw func(string) (networkv1connect.NetworkServiceClient, error)) (networkv1connect.NetworkServiceClient, error) {
	base, err := raw(id)
	node, name, ok := ParseAgentID(id)
	if err != nil || !ok || node != "" || !f.On() {
		return base, err
	}
	return &fleetNetworks{NetworkServiceClient: base, f: f, name: name, raw: raw}, nil
}

type fleetNetworks struct {
	networkv1connect.NetworkServiceClient
	f    *Fleet
	name string
	raw  func(string) (networkv1connect.NetworkServiceClient, error)
}

// ListAttachments leaves out what is on machines that do not answer: nothing can be sent there.
func (c *fleetNetworks) ListAttachments(ctx context.Context, req *connect.Request[networkv1.ListAttachmentsRequest]) (*connect.Response[networkv1.ListAttachmentsResponse], error) {
	res, err := c.NetworkServiceClient.ListAttachments(ctx, req)
	if connect.CodeOf(err) == connect.CodeNotFound {
		res, err = connect.NewResponse(&networkv1.ListAttachmentsResponse{}), nil // this environment only runs elsewhere
	}
	if err != nil {
		return nil, err
	}
	res.Msg.Attachments = slices.DeleteFunc(res.Msg.Attachments, func(a *networkv1.Attachment) bool { return c.f.Node(a.WorkloadId) != "" })
	rows := slices.DeleteFunc(c.f.Book.All(), func(r store.Placement) bool {
		return nodeID(r.Node) == "" || req.Msg.NetworkId != "" && r.EnvironmentID != req.Msg.NetworkId
	})
	for _, part := range eachNode(ctx, c.f, rows, func(ctx context.Context, node string, _ []store.Placement) []*networkv1.Attachment {
		cl, err := c.raw(AgentID(node, c.name))
		if err != nil {
			return nil
		}
		got, err := cl.ListAttachments(ctx, connect.NewRequest(proto.CloneOf(req.Msg)))
		if err != nil {
			return nil
		}
		var out []*networkv1.Attachment
		for _, a := range got.Msg.Attachments {
			if c.f.Node(a.WorkloadId) == node {
				a.Id = at(node, a.Id)
				out = append(out, a)
			}
		}
		return out
	}) {
		res.Msg.Attachments = append(res.Msg.Attachments, part...)
	}
	return res, nil
}

func (c *fleetNetworks) Detach(ctx context.Context, req *connect.Request[networkv1.DetachRequest]) (*connect.Response[networkv1.DetachResponse], error) {
	node, raw := on(req.Msg.AttachmentId)
	if node == "" {
		return c.NetworkServiceClient.Detach(ctx, req)
	}
	cl, err := c.raw(AgentID(node, c.name))
	if err != nil {
		return nil, err
	}
	return cl.Detach(ctx, connect.NewRequest(&networkv1.DetachRequest{AttachmentId: raw}))
}

// DeleteNetwork removes an environment's network from every machine that
// answers; what one that is away still has goes when the mesh looks at it again.
func (c *fleetNetworks) DeleteNetwork(ctx context.Context, req *connect.Request[networkv1.DeleteNetworkRequest]) (*connect.Response[networkv1.DeleteNetworkResponse], error) {
	res, err := c.NetworkServiceClient.DeleteNetwork(ctx, req)
	for _, n := range c.f.List() {
		if n.ID == placement.Server || c.f.Reach(n.ID) != nil {
			continue
		}
		if cl, cerr := c.raw(AgentID(n.ID, c.name)); cerr == nil {
			if _, derr := cl.DeleteNetwork(ctx, connect.NewRequest(proto.CloneOf(req.Msg))); derr != nil && connect.CodeOf(derr) != connect.CodeNotFound && err == nil {
				err = derr
			}
		}
	}
	return res, err
}

// ---- volumes ----

// Volumes is the client of a volume driver that sends a call about a volume to
// the machine that holds its data.
func (f *Fleet) Volumes(id string, raw func(string) (volumev1connect.VolumeServiceClient, error), conn func(string) (component.Conn, error)) (volumev1connect.VolumeServiceClient, error) {
	base, err := raw(id)
	node, name, ok := ParseAgentID(id)
	if err != nil || !ok || node != "" || !f.On() {
		return base, err
	}
	c := &fleetVolumes{VolumeServiceClient: base, f: f, name: name, raw: raw}
	c.streams = volumev1connect.NewVolumeServiceClient(first{func(_ string, msg []byte) (component.Conn, []byte, error) {
		r := &filesv1.WriteFileRequest{}
		if err := proto.Unmarshal(msg, r); err != nil || r.GetStart() == nil {
			return component.Conn{}, nil, errNoStart
		}
		node, err := c.node(r.GetStart().Target)
		if err != nil {
			return component.Conn{}, nil, err
		}
		return dialed(conn, AgentID(node, name), r)
	}}, "http://fleet")
	return c, nil
}

type fleetVolumes struct {
	volumev1connect.VolumeServiceClient
	f       *Fleet
	name    string
	raw     func(string) (volumev1connect.VolumeServiceClient, error)
	streams volumev1connect.VolumeServiceClient
}

type volumeClient = volumev1connect.VolumeServiceClient

func (c *fleetVolumes) node(volume string) (string, error) {
	if !c.f.Book.Loaded() {
		return "", errNotLoaded
	}
	l, _ := c.f.Book.Lease(volume)
	return nodeID(l.Node), nil
}

func (c *fleetVolumes) of(volume string) (volumeClient, error) {
	node, err := c.node(volume)
	if err != nil || node == "" {
		return c.VolumeServiceClient, err
	}
	return c.raw(AgentID(node, c.name))
}

func held[Req, Res any](ctx context.Context, c *fleetVolumes, volume string, req *connect.Request[Req],
	call func(volumeClient, context.Context, *connect.Request[Req]) (*connect.Response[Res], error),
) (*connect.Response[Res], error) {
	cl, err := c.of(volume)
	if err != nil {
		return nil, err
	}
	return call(cl, ctx, req)
}

func (c *fleetVolumes) Create(ctx context.Context, req *connect.Request[volumev1.CreateRequest]) (*connect.Response[volumev1.CreateResponse], error) {
	spec := req.Msg.GetSpec()
	staged := spec.GetLabels()[LabelStaged] != "" && c.f.Staged != nil && c.f.Book.Loaded()
	switch _, ok := c.f.Book.Lease(spec.GetVolumeId()); {
	case !staged:
		return held(ctx, c, spec.GetVolumeId(), req, volumeClient.Create)
	case ok: // an earlier try took the machine, and maybe never noted that the volume was made
		return made(ctx, c, spec, req, volumeClient.Create)
	}
	node, err := c.f.Staged(ctx, spec)
	if err != nil {
		return nil, err
	}
	if err := c.takeCopy(ctx, spec, nodeID(node)); err != nil {
		return nil, err
	}
	return made(ctx, c, spec, req, volumeClient.Create)
}

// made runs a call that makes a leased volume and then notes that it exists, so nobody makes it a second time.
func made[Req, Res any](ctx context.Context, c *fleetVolumes, spec *volumev1.VolumeSpec, req *connect.Request[Req],
	call func(volumeClient, context.Context, *connect.Request[Req]) (*connect.Response[Res], error),
) (*connect.Response[Res], error) {
	res, err := held(ctx, c, spec.GetVolumeId(), req, call)
	if l, ok := c.f.Book.Lease(spec.GetVolumeId()); err == nil && ok && l.State == placement.LeaseNew {
		next := l
		next.State = placement.LeaseReady
		if _, err := c.f.Book.Take(ctx, l, next, placement.ReadLease(l)); err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("the volume was made, and noting that failed: %w", err))
		}
	}
	return res, err
}

func (c *fleetVolumes) Get(ctx context.Context, req *connect.Request[volumev1.GetRequest]) (*connect.Response[volumev1.GetResponse], error) {
	return held(ctx, c, req.Msg.VolumeId, req, volumeClient.Get)
}

func (c *fleetVolumes) Resize(ctx context.Context, req *connect.Request[volumev1.ResizeRequest]) (*connect.Response[volumev1.ResizeResponse], error) {
	return held(ctx, c, req.Msg.VolumeId, req, volumeClient.Resize)
}

func (c *fleetVolumes) Delete(ctx context.Context, req *connect.Request[volumev1.DeleteRequest]) (*connect.Response[volumev1.DeleteResponse], error) {
	res, err := held(ctx, c, req.Msg.VolumeId, req, volumeClient.Delete)
	if err == nil || connect.CodeOf(err) == connect.CodeNotFound {
		if derr := c.forget(ctx, req.Msg.VolumeId, req.Msg.KeepSnapshots); derr != nil {
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("the volume is deleted, and forgetting which machine it was on failed: %w", derr))
		}
	}
	return res, err
}

// forget deletes the copies a deleted volume's moves left, and its lease. While
// one is on a machine that is away or has to keep its snapshots, or a move may
// still be making one, the lease stays as a note of what is left to delete
// (Engine.dropOldCopies).
func (c *fleetVolumes) forget(ctx context.Context, volume string, keepSnapshots bool) error {
	l, ok := c.f.Book.Lease(volume)
	if !ok {
		return nil
	}
	d := placement.ReadLease(l)
	d.KeepSnapshots = d.KeepSnapshots || keepSnapshots
	d.Kept = slices.DeleteFunc(d.Kept, func(k placement.Kept) bool {
		v, err := c.raw(AgentID(nodeID(k.Node), c.name))
		if err == nil {
			_, err = v.Delete(ctx, connect.NewRequest(&volumev1.DeleteRequest{VolumeId: volume, KeepSnapshots: d.KeepSnapshots}))
		}
		return err == nil || connect.CodeOf(err) == connect.CodeNotFound
	})
	if len(d.Kept) == 0 && d.Move == "" {
		return c.f.Book.Drop(ctx, volume)
	}
	for i := range d.Kept {
		d.Kept[i].Until = time.Now().UTC()
	}
	next := l
	next.Node, next.State = "", placement.LeaseGone
	_, err := c.f.Book.Take(ctx, l, next, d)
	return err
}

// Attach carries the lease's number for callers that know nothing of leases (a
// backup's helper), so an old copy refuses them like everyone else.
func (c *fleetVolumes) Attach(ctx context.Context, req *connect.Request[volumev1.AttachRequest]) (*connect.Response[volumev1.AttachResponse], error) {
	if l, ok := c.f.Book.Lease(req.Msg.VolumeId); ok && req.Msg.Fence == 0 {
		if l.State == placement.LeaseHeld {
			return nil, connect.NewError(connect.CodeUnavailable, errors.New("the volume is being moved to another machine. Try again when that is done"))
		}
		m := proto.CloneOf(req.Msg)
		m.Fence, m.Reopen = l.Generation, true
		req = connect.NewRequest(m)
	}
	return held(ctx, c, req.Msg.VolumeId, req, volumeClient.Attach)
}

func (c *fleetVolumes) Detach(ctx context.Context, req *connect.Request[volumev1.DetachRequest]) (*connect.Response[volumev1.DetachResponse], error) {
	return held(ctx, c, req.Msg.VolumeId, req, volumeClient.Detach)
}

func (c *fleetVolumes) Usage(ctx context.Context, req *connect.Request[volumev1.UsageRequest]) (*connect.Response[volumev1.UsageResponse], error) {
	return held(ctx, c, req.Msg.VolumeId, req, volumeClient.Usage)
}

func (c *fleetVolumes) Snapshot(ctx context.Context, req *connect.Request[volumev1.SnapshotRequest]) (*connect.Response[volumev1.SnapshotResponse], error) {
	return held(ctx, c, req.Msg.VolumeId, req, volumeClient.Snapshot)
}

// SnapshotGroup asks every machine for the volumes it has, all at the same
// time. All of them or none, also over several machines.
func (c *fleetVolumes) SnapshotGroup(ctx context.Context, req *connect.Request[volumev1.SnapshotGroupRequest]) (*connect.Response[volumev1.SnapshotGroupResponse], error) {
	type part struct {
		cl  volumeClient
		req volumev1.SnapshotGroupRequest
		res *volumev1.SnapshotGroupResponse
		err error
	}
	parts := map[string]*part{}
	for _, s := range req.Msg.Snapshots {
		node, err := c.node(s.VolumeId)
		if err != nil {
			return nil, err
		}
		if parts[node] == nil {
			parts[node] = &part{}
			if parts[node].cl, err = c.of(s.VolumeId); err != nil {
				return nil, err
			}
		}
		parts[node].req.Snapshots = append(parts[node].req.Snapshots, s)
	}
	if len(parts) == 1 {
		for _, p := range parts {
			return p.cl.SnapshotGroup(ctx, req)
		}
	}
	start := time.Now()
	var wg sync.WaitGroup
	for _, p := range parts {
		wg.Go(func() {
			res, err := p.cl.SnapshotGroup(ctx, connect.NewRequest(&p.req))
			if p.err = err; err == nil {
				p.res = res.Msg
			}
		})
	}
	wg.Wait()
	// Two machines have two clocks: what counts is what this one saw.
	out, made := &volumev1.SnapshotGroupResponse{SpreadMs: time.Since(start).Milliseconds() + 1}, map[string]*volumev1.VolumeSnapshot{}
	var failed error
	for _, p := range parts {
		if failed == nil {
			failed = p.err
		}
		for _, s := range p.res.GetSnapshots() {
			made[s.SnapshotId] = s
		}
	}
	if failed != nil {
		for _, p := range parts {
			for _, s := range p.res.GetSnapshots() {
				if _, err := p.cl.DeleteSnapshot(context.WithoutCancel(ctx), connect.NewRequest(&volumev1.DeleteSnapshotRequest{SnapshotId: s.SnapshotId})); err != nil {
					failed = fmt.Errorf("%w (and snapshot %s, which was made meanwhile, could not be deleted: %v)", failed, s.SnapshotId, err)
				}
			}
		}
		return nil, failed
	}
	for _, s := range req.Msg.Snapshots {
		out.Snapshots = append(out.Snapshots, made[s.SnapshotId])
	}
	return connect.NewResponse(out), nil
}

func (c *fleetVolumes) SetVolumeGroup(ctx context.Context, req *connect.Request[volumev1.SetVolumeGroupRequest]) (*connect.Response[volumev1.SetVolumeGroupResponse], error) {
	return held(ctx, c, req.Msg.VolumeId, req, volumeClient.SetVolumeGroup)
}

func (c *fleetVolumes) Files(ctx context.Context, req *connect.Request[filesv1.FilesRequest]) (*connect.Response[filesv1.FilesResponse], error) {
	return held(ctx, c, req.Msg.Target, req, volumeClient.Files)
}

func (c *fleetVolumes) ReadFile(ctx context.Context, req *connect.Request[filesv1.ReadFileRequest]) (*connect.ServerStreamForClient[filesv1.ReadFileResponse], error) {
	cl, err := c.of(req.Msg.Target)
	if err != nil {
		return nil, err
	}
	return cl.ReadFile(ctx, req)
}

func (c *fleetVolumes) WriteFile(ctx context.Context) *connect.ClientStreamForClient[filesv1.WriteFileRequest, filesv1.WriteFileResponse] {
	return c.streams.WriteFile(ctx)
}

func (c *fleetVolumes) SetOwner(ctx context.Context, req *connect.Request[volumev1.SetOwnerRequest]) (*connect.ServerStreamForClient[volumev1.SetOwnerResponse], error) {
	cl, err := c.of(req.Msg.VolumeId)
	if err != nil {
		return nil, err
	}
	return cl.SetOwner(ctx, req)
}

func (c *fleetVolumes) Export(ctx context.Context, req *connect.Request[volumev1.ExportRequest]) (*connect.ServerStreamForClient[volumev1.ExportResponse], error) {
	cl, err := c.of(req.Msg.VolumeId)
	if err != nil {
		return nil, err
	}
	return cl.Export(ctx, req)
}

// holders are the other machines that hold volumes.
func (f *Fleet) holders() []store.Placement {
	var out []store.Placement
	seen := map[string]bool{}
	for _, l := range f.Book.Leases(func(l store.VolumeLease) bool { return nodeID(l.Node) != "" }) {
		if !seen[l.Node] {
			seen[l.Node] = true
			out = append(out, store.Placement{Node: l.Node})
		}
	}
	return out
}

func (c *fleetVolumes) List(ctx context.Context, req *connect.Request[volumev1.ListRequest]) (*connect.Response[volumev1.ListResponse], error) {
	res, err := c.VolumeServiceClient.List(ctx, req)
	if err != nil {
		return nil, err
	}
	mine := func(node string, vs []*volumev1.Volume) []*volumev1.Volume { // not the copies a move left behind
		return slices.DeleteFunc(vs, func(v *volumev1.Volume) bool { n, _ := c.node(v.VolumeId); return n != node })
	}
	res.Msg.Volumes = mine("", res.Msg.Volumes)
	for _, part := range eachNode(ctx, c.f, c.f.holders(), func(ctx context.Context, node string, _ []store.Placement) []*volumev1.Volume {
		cl, err := c.raw(AgentID(node, c.name))
		if err != nil {
			return nil
		}
		got, err := cl.List(ctx, connect.NewRequest(proto.CloneOf(req.Msg)))
		if err != nil {
			return nil
		}
		return mine(node, got.Msg.Volumes)
	}) {
		res.Msg.Volumes = append(res.Msg.Volumes, part...)
	}
	return res, nil
}

func (c *fleetVolumes) ListSnapshots(ctx context.Context, req *connect.Request[volumev1.ListSnapshotsRequest]) (*connect.Response[volumev1.ListSnapshotsResponse], error) {
	if req.Msg.VolumeId != "" {
		return held(ctx, c, req.Msg.VolumeId, req, volumeClient.ListSnapshots)
	}
	res, err := c.VolumeServiceClient.ListSnapshots(ctx, req)
	if err != nil {
		return nil, err
	}
	for _, part := range eachNode(ctx, c.f, c.f.keepers(), func(ctx context.Context, node string, _ []store.Placement) []*volumev1.VolumeSnapshot {
		cl, err := c.raw(AgentID(node, c.name))
		if err != nil {
			return nil
		}
		got, err := cl.ListSnapshots(ctx, connect.NewRequest(proto.CloneOf(req.Msg)))
		if err != nil {
			return nil
		}
		return got.Msg.Snapshots
	}) {
		res.Msg.Snapshots = append(res.Msg.Snapshots, part...)
	}
	return res, nil
}

// keepers are the other machines a snapshot can be on: those that hold volumes
// first, then the rest, because a volume that moved away leaves its snapshots.
func (f *Fleet) keepers() []store.Placement {
	out := f.holders()
	for _, n := range f.List() {
		if id := nodeID(n.ID); id != "" && !slices.ContainsFunc(out, func(p store.Placement) bool { return p.Node == id }) {
			out = append(out, store.Placement{Node: id})
		}
	}
	return out
}

// withSnapshot is the driver of the machine a snapshot is on.
func (c *fleetVolumes) withSnapshot(ctx context.Context, id string) (volumeClient, string, error) {
	var silent error
	for _, h := range append([]store.Placement{{}}, c.f.keepers()...) {
		cl, err := volumeClient(c.VolumeServiceClient), error(nil)
		if h.Node != "" {
			cl, err = c.raw(AgentID(h.Node, c.name))
		}
		var res *connect.Response[volumev1.ListSnapshotsResponse]
		if err == nil {
			cctx, cancel := context.WithTimeout(ctx, SetAskTimeout.Get(c.f.Config, config.Instance))
			res, err = cl.ListSnapshots(cctx, connect.NewRequest(&volumev1.ListSnapshotsRequest{}))
			cancel()
		}
		if err != nil {
			if connect.CodeOf(err) != connect.CodeUnimplemented && !errors.Is(err, component.ErrNotFound) && (h.Node == "" || !errors.Is(c.f.Instance(ctx, h.Node, KindVolume, c.name), ErrNoComponent)) {
				silent = err // it may have it. One that was removed from Kild has nothing any more
			}
			continue
		}
		if slices.ContainsFunc(res.Msg.Snapshots, func(s *volumev1.VolumeSnapshot) bool { return s.SnapshotId == id }) {
			return cl, h.Node, nil
		}
	}
	if silent != nil {
		return nil, "", connect.NewError(connect.CodeUnavailable, fmt.Errorf("snapshot %s is on none of the machines that answered, and one did not: %w", id, silent))
	}
	return c.VolumeServiceClient, "", nil // whose answer says it best
}

// takeCopy puts the lease of a volume about to be made from a snapshot or a
// backup on the machine that makes it.
func (c *fleetVolumes) takeCopy(ctx context.Context, spec *volumev1.VolumeSpec, node string) error {
	if node == "" {
		return nil
	}
	was, _ := c.f.Book.Lease(spec.GetVolumeId())
	if was.Node == node {
		return nil
	}
	_, err := c.f.Book.Take(ctx, was, store.VolumeLease{Volume: spec.GetVolumeId(), EnvironmentID: spec.GetLabels()[LabelEnvironment], ResourceID: spec.GetLabels()[LabelResource],
		Node: node, State: placement.LeaseNew}, placement.LeaseDetail{Driver: c.name})
	return err
}

func (c *fleetVolumes) Clone(ctx context.Context, req *connect.Request[volumev1.CloneRequest]) (*connect.Response[volumev1.CloneResponse], error) {
	_, node, err := c.withSnapshot(ctx, req.Msg.SnapshotId)
	if err == nil {
		err = c.takeCopy(ctx, req.Msg.Spec, node)
	}
	if err != nil {
		return nil, err
	}
	return made(ctx, c, req.Msg.Spec, req, volumeClient.Clone)
}

func (c *fleetVolumes) Restore(ctx context.Context, req *connect.Request[volumev1.RestoreRequest]) (*connect.Response[volumev1.RestoreResponse], error) {
	_, node, err := c.withSnapshot(ctx, req.Msg.SnapshotId)
	if err == nil {
		err = c.takeCopy(ctx, req.Msg.Spec, node)
	}
	if err != nil {
		return nil, err
	}
	return made(ctx, c, req.Msg.Spec, req, volumeClient.Restore)
}

func (c *fleetVolumes) DeleteSnapshot(ctx context.Context, req *connect.Request[volumev1.DeleteSnapshotRequest]) (*connect.Response[volumev1.DeleteSnapshotResponse], error) {
	cl, _, err := c.withSnapshot(ctx, req.Msg.SnapshotId)
	if err != nil {
		return nil, err
	}
	return cl.DeleteSnapshot(ctx, req)
}

// ---- streams that name their target in the first message ----

var errNoStart = connect.NewError(connect.CodeInvalidArgument, errors.New("the first message does not say what it is about"))

// first is an HTTP client that reads the first message of a request that
// streams, asks route which machine it is for, and sends all of it there.
type first struct {
	route func(path string, msg []byte) (component.Conn, []byte, error)
}

// firstMax is far above what a start message holds.
const firstMax = 4 << 20

func (f first) Do(req *http.Request) (*http.Response, error) {
	// The Connect protocol puts a flags byte and a length before every message of a stream; flag 1 is compression, which these clients never ask for.
	var head [5]byte
	if _, err := io.ReadFull(req.Body, head[:]); err != nil {
		return nil, errNoStart
	}
	n := binary.BigEndian.Uint32(head[1:])
	if head[0] != 0 || n > firstMax {
		return nil, errNoStart
	}
	msg := make([]byte, n)
	if _, err := io.ReadFull(req.Body, msg); err != nil {
		return nil, errNoStart
	}
	conn, msg, err := f.route(req.URL.Path, msg)
	if err != nil {
		return nil, err
	}
	binary.BigEndian.PutUint32(head[1:], uint32(len(msg))) //nolint:gosec // about as long as it was
	out, err := http.NewRequestWithContext(req.Context(), req.Method, conn.BaseURL+req.URL.Path, struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(append(head[:], msg...)), req.Body), req.Body})
	if err != nil {
		return nil, err
	}
	out.Header = req.Header
	out.ContentLength = -1
	return conn.HTTPClient.Do(out)
}

func dialed(conn func(string) (component.Conn, error), id string, m proto.Message) (component.Conn, []byte, error) {
	c, err := conn(id)
	if err != nil {
		return c, nil, err
	}
	b, err := proto.Marshal(m)
	return c, b, err
}
