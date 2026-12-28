package fake

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/sdk/go/portfwd"
)

// Virtual machines (D368), as c/kvm runs them: one workload that is changed in
// place, a disk that outlives every stop, and snapshots of it.

const (
	vmIgnoresStop = "fake/ignores-stop" // a system that never shuts down when asked
	vmShutsDown   = "fake/shuts-down"   // a system that shuts itself down as soon as it runs
	vmFirstStop   = 200                 // ms after it runs
)

// machine is what a pretend virtual machine has beside its workload.
type machine struct {
	Image     string                    `json:"image"`
	Disk      uint64                    `json:"disk"`
	Reason    containerv1.VmStopReason  `json:"reason,omitempty"`
	Retired   int64                     `json:"retired,omitempty"`
	Snapshots []*containerv1.VmSnapshot `json:"snapshots,omitempty"`
	Boots     int                       `json:"boots"` // it shuts itself down only on its first
}

var fakeImages = []*containerv1.VmImage{
	{Alias: "debian/13/cloud", Os: "Debian", Release: "trixie", Variant: "cloud", CloudInit: true, SizeBytes: 330 * mib},
	{Alias: "debian/13", Os: "Debian", Release: "trixie", Variant: "default", SizeBytes: 290 * mib},
	{Alias: "ubuntu/24.04/cloud", Os: "Ubuntu", Release: "noble", Variant: "cloud", CloudInit: true, SizeBytes: 370 * mib},
	{Alias: "alpine/3.23/cloud", Os: "Alpine", Release: "3.23", Variant: "cloud", CloudInit: true, SizeBytes: 91 * mib},
	{Alias: "fedora/43/cloud", Os: "Fedora", Release: "43", Variant: "cloud", CloudInit: true, SizeBytes: 460 * mib},
}

func (b *backend) ListVmImages(context.Context, *connect.Request[containerv1.ListVmImagesRequest]) (*connect.Response[containerv1.ListVmImagesResponse], error) {
	return connect.NewResponse(&containerv1.ListVmImagesResponse{Images: fakeImages}), nil
}

func validateVM(spec *containerv1.WorkloadSpec) *componentv1.Diagnostics {
	d := &componentv1.Diagnostics{}
	v := spec.GetVm()
	known := v.Image == vmIgnoresStop || v.Image == vmShutsDown || slices.ContainsFunc(fakeImages, func(i *containerv1.VmImage) bool { return i.Alias == v.Image })
	if !known && !v.MustExist {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/vm/image", Code: "unknown", Message: "the image server has no " + v.Image})
	}
	return d
}

func (b *backend) applyVM(spec *containerv1.WorkloadSpec) (*containerv1.Workload, error) {
	c, now, want := b.cfg.Get(), time.Now(), spec.GetVm()
	if d := validateVM(spec); len(d.Errors) > 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New(d.Errors[0].Message))
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var w *workload
	for _, x := range b.workloads {
		if x.WorkloadID == spec.WorkloadId {
			w = x
		}
	}
	ms := func(s float64) int64 { return int64(s * 1000) }
	if w == nil {
		if want.MustExist {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("there is no machine %s", spec.WorkloadId))
		}
		w = &workload{Handle: "fk-" + randHex(6), WorkloadID: spec.WorkloadId, spec: cloneSpec(spec), CreatedMs: now.UnixMilli(), PullMs: ms(c.PullSeconds),
			StartMs: ms(c.StartSeconds), StopMs: ms(c.StopSeconds), VM: &machine{Image: want.Image, Disk: max(want.DiskBytes, 1<<30), Boots: 1}}
		b.workloads[w.Handle] = w
		return w.proto(now), b.save()
	}
	if want.DiskBytes > 0 && want.DiskBytes < w.VM.Disk {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("a disk only grows"))
	}
	st, _ := w.state(now)
	off := st == containerv1.WorkloadState_WORKLOAD_STATE_EXITED || st == containerv1.WorkloadState_WORKLOAD_STATE_FAILED
	if !off && !proto.Equal(w.spec.Resources, spec.Resources) { // it has to start again for them
		if w.VM.Image == vmIgnoresStop {
			return nil, ignored(w)
		}
		off = true
	}
	w.spec, w.VM.Disk, w.VM.Retired = cloneSpec(spec), max(w.VM.Disk, want.DiskBytes), 0
	if off {
		w.VM.Boots++
		w.VM.Reason = 0
		b.restart(w, now)
	}
	return w.proto(now), b.save()
}

func ignored(w *workload) error {
	return connect.NewError(connect.CodeAborted, fmt.Errorf("%s did not shut down when it was asked, and runs on", w.Handle))
}

// stopVM is Stop for a machine.
func (b *backend) stopVM(m *containerv1.StopRequest) (*containerv1.Workload, error) {
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	w, err := b.get(m.Handle)
	if err != nil {
		return nil, err
	}
	st, _ := w.state(now)
	if st != containerv1.WorkloadState_WORKLOAD_STATE_EXITED && st != containerv1.WorkloadState_WORKLOAD_STATE_FAILED {
		if w.VM.Image == vmIgnoresStop && !m.Force && !m.Retire {
			return nil, ignored(w)
		}
		w.StopAt, w.StopMs, w.VM.Reason = now.UnixMilli(), 0, containerv1.VmStopReason_VM_STOP_REASON_ASKED
	}
	if !m.Retire {
		w.VM.Retired = 0
	} else if w.VM.Retired == 0 {
		w.VM.Retired = now.UnixMilli()
	}
	return w.proto(now), b.save()
}

func (w *workload) vmProto(st containerv1.WorkloadState) *containerv1.VmStatus {
	v := &containerv1.VmStatus{Image: w.VM.Image, DiskBytes: w.VM.Disk, DiskUsedBytes: w.VM.Disk / 9, RetiredAtMs: w.VM.Retired}
	for _, s := range slices.Backward(w.VM.Snapshots) {
		v.Snapshots = append(v.Snapshots, proto.Clone(s).(*containerv1.VmSnapshot))
	}
	switch st {
	case containerv1.WorkloadState_WORKLOAD_STATE_RUNNING:
		v.Agent, v.CloudInit = true, &containerv1.VmCloudInit{Status: "done"}
	case containerv1.WorkloadState_WORKLOAD_STATE_EXITED:
		v.StopReason = w.VM.Reason
		if w.shutsDown() && v.StopReason == 0 {
			v.StopReason = containerv1.VmStopReason_VM_STOP_REASON_GUEST
		}
	}
	return v
}

func (w *workload) shutsDown() bool {
	return w.VM != nil && w.VM.Image == vmShutsDown && w.VM.Boots == 1
}

// vmOf finds the machine a checkpoint id ("<handle>.<name>") is of. Callers hold b.mu.
func (b *backend) vmOf(id string) (*workload, string) {
	h, name, _ := strings.Cut(id, ".")
	if w := b.workloads[h]; w != nil && w.VM != nil {
		return w, name
	}
	return nil, ""
}

// checkpointVM, restoreVM and deleteVMSnapshot answer for a machine; ok is false for any other workload.
func (b *backend) checkpointVM(m *containerv1.CheckpointRequest) (_ *containerv1.CheckpointResponse, ok bool, _ error) {
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	w, name := b.vmOf(m.CheckpointId)
	if w == nil {
		return nil, false, nil
	}
	if slices.ContainsFunc(w.VM.Snapshots, func(s *containerv1.VmSnapshot) bool { return s.Name == name }) {
		return nil, true, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("snapshot %s already exists", name))
	}
	st, _ := w.state(now)
	s := &containerv1.VmSnapshot{Name: name, CreatedAtMs: now.UnixMilli(), Clean: st != containerv1.WorkloadState_WORKLOAD_STATE_STARTING, SizeBytes: w.VM.Disk / 40}
	w.VM.Snapshots = append(w.VM.Snapshots, s)
	return &containerv1.CheckpointResponse{Checkpoint: &containerv1.CheckpointInfo{Id: m.CheckpointId, Handle: w.Handle, Kind: containerv1.Checkpoint_CHECKPOINT_FS,
		SizeBytes: s.SizeBytes, CreatedAtMs: s.CreatedAtMs, Clean: s.Clean}, Workload: w.proto(now)}, true, b.save()
}

func (b *backend) restoreVM(m *containerv1.RestoreRequest) (_ *containerv1.RestoreResponse, ok bool, _ error) {
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	w, name := b.vmOf(m.CheckpointId)
	if w == nil {
		return nil, false, nil
	}
	if !slices.ContainsFunc(w.VM.Snapshots, func(s *containerv1.VmSnapshot) bool { return s.Name == name }) {
		return nil, true, connect.NewError(connect.CodeNotFound, fmt.Errorf("no snapshot %s", name))
	}
	w.StopAt, w.StopMs, w.VM.Reason = now.UnixMilli(), 0, containerv1.VmStopReason_VM_STOP_REASON_ASKED
	return &containerv1.RestoreResponse{Workload: w.proto(now)}, true, b.save()
}

func (b *backend) deleteVMSnapshot(id string) (ok bool, _ error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	w, name := b.vmOf(id)
	if w == nil {
		return false, nil
	}
	w.VM.Snapshots = slices.DeleteFunc(w.VM.Snapshots, func(s *containerv1.VmSnapshot) bool { return s.Name == name })
	return true, b.save()
}

func (b *backend) ExportVm(_ context.Context, req *connect.Request[containerv1.ExportVmRequest], stream *connect.ServerStream[containerv1.ExportVmResponse]) error {
	b.mu.Lock()
	w, err := b.get(req.Msg.Handle)
	var a *containerv1.VmArchive
	if err == nil && w.VM != nil {
		a = &containerv1.VmArchive{Image: w.VM.Image, DiskBytes: w.VM.Disk, Clean: true}
	}
	b.mu.Unlock()
	if err != nil {
		return err
	}
	if a == nil {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s is not a virtual machine", req.Msg.Handle))
	}
	if err := stream.Send(&containerv1.ExportVmResponse{Msg: &containerv1.ExportVmResponse_Archive{Archive: a}}); err != nil {
		return err
	}
	data, _ := json.Marshal(a)
	return stream.Send(&containerv1.ExportVmResponse{Msg: &containerv1.ExportVmResponse_Data{Data: data}})
}

func (b *backend) ImportVm(_ context.Context, stream *connect.ClientStream[containerv1.ImportVmRequest]) (*connect.Response[containerv1.ImportVmResponse], error) {
	if !stream.Receive() || stream.Msg().GetStart() == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("the first message must be start"))
	}
	start := stream.Msg().GetStart()
	var data []byte
	for stream.Receive() {
		data = append(data, stream.Msg().GetData()...)
	}
	if err := stream.Err(); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	var a containerv1.VmArchive
	if err := json.Unmarshal(data, &a); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("this is not an archive of a machine: %w", err))
	}
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, x := range b.workloads {
		if x.WorkloadID == start.WorkloadId {
			return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("machine %s exists", start.WorkloadId))
		}
	}
	w := &workload{Handle: "fk-" + randHex(6), WorkloadID: start.WorkloadId, CreatedMs: now.UnixMilli(), StopAt: now.UnixMilli(), StartMs: 1,
		VM:   &machine{Image: a.Image, Disk: a.DiskBytes, Reason: containerv1.VmStopReason_VM_STOP_REASON_ASKED},
		spec: &containerv1.WorkloadSpec{WorkloadId: start.WorkloadId, Labels: start.Labels, Vm: &containerv1.VmSpec{Image: a.Image}}}
	b.workloads[w.Handle] = w
	return connect.NewResponse(&containerv1.ImportVmResponse{Workload: w.proto(now)}), b.save()
}

// display is a pretend screen: it gives back what it is sent.
func (b *backend) display(ctx context.Context, handle string, stream *connect.BidiStream[containerv1.PortForwardRequest, containerv1.PortForwardResponse]) error {
	if err := b.screen(handle); err != nil {
		return err
	}
	here, there := net.Pipe()
	go func() { _, _ = io.Copy(there, there); _ = there.Close() }()
	return portfwd.Pipe(ctx, here, stream)
}

// screen is nil for a machine that runs.
func (b *backend) screen(handle string) error {
	w, st, err := b.look(handle)
	switch {
	case err != nil:
		return err
	case w.VM == nil:
		return connect.NewError(connect.CodeInvalidArgument, errors.New("only a virtual machine has a screen"))
	case st != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING:
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("the machine is off. Start it first"))
	}
	return nil
}

func (b *backend) VmScreenshot(_ context.Context, req *connect.Request[containerv1.VmScreenshotRequest]) (*connect.Response[containerv1.VmScreenshotResponse], error) {
	if err := b.screen(req.Msg.Handle); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, 64, 40))); err != nil {
		return nil, err
	}
	return connect.NewResponse(&containerv1.VmScreenshotResponse{Png: buf.Bytes()}), nil
}
