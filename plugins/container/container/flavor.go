package container

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/gpu"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// Flavor is what a backend built on c/container's runtime library changes
// (docs/05: "c/gvisor shares a runtime library with c/container"; D90). The
// zero Flavor is c/container itself. Everything else (containerd, images,
// logs, mounts, probes, exec, Watch, Recover) is shared.
type Flavor struct {
	// Info replaces c/container's. Its ID is also the containerd label value
	// that marks the flavor's containers, so two flavors sharing a namespace
	// never touch each other's workloads.
	Info sdk.Info
	// Runtime resolves the OCI runtime binary containerd's runc v2 shim
	// executes, once the instance config is read (raw is the whole config).
	Runtime func(ctx context.Context, c Config, raw json.RawMessage, stateDir string) (string, error)
	// Capabilities adjusts what GetCapabilities reports.
	Capabilities func(*containerv1.Capabilities)
	// Validate adds the flavor's own diagnostics after c/container's.
	Validate func(spec *containerv1.WorkloadSpec, d *componentv1.Diagnostics)
	// ExecFiles: Files, ReadFile and WriteFile run tools inside the workload
	// (execfs.go), for runtimes whose root filesystem is not on the host.
	ExecFiles bool
	// Checkpoints: Checkpoint, Restore, DeleteCheckpoint and
	// WorkloadSpec.restore_from work (checkpoint.go).
	Checkpoints bool
	// Starting runs right before a workload's task is created: on every start,
	// retry and restore. netns is the network namespace it joins ("": none).
	// The lines it returns go into the workload's log.
	Starting func(handle, netns string) []string
	// Fingerprint adds the flavor's own attributes to the Fingerprint answer
	// (kild.selftest: a self-test the Doctor shows, core/doctor SelfTest).
	Fingerprint func(ctx context.Context, attrs map[string]string)
	// StartFailed explains a task that was not created or did not start: what
	// the runtime itself logged about the workload since the attempt began
	// (appended to the workload's log) and the error to report in err's place.
	StartFailed func(handle string, since time.Time, err error) (log []string, out error)
	// NoPause says why Pause does not work with this flavor ("": it does).
	NoPause string
	// VM: each workload is a virtual machine of its own (vm.go), and none gets a GPU.
	VM VM
	// GPU adds what the flavor's runtime needs for NVIDIA's GPUs to the
	// checklist, from the whole config raw. NoGPU is why it cannot give such a
	// device, "" when it can.
	GPU   func(ctx context.Context, raw json.RawMessage, s *gpu.State)
	NoGPU func(d gpu.Device) string
}

// NewFlavor is the Factory of a backend built on this runtime library.
func NewFlavor(f Flavor) sdk.Factory {
	return func(env *sdk.Env) (*sdk.Plugin, error) {
		b := newBackend(env)
		b.fl = f
		return &sdk.Plugin{
			Info:      f.Info,
			Configure: b.configure,
			Test:      b.test,
			Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
				mux.Handle(containerv1connect.NewContainerServiceHandler(b, opts...))
			},
			Health: b.health,
			Close:  b.close,
		}, nil
	}
}

// InstanceSchema is c/container's instance schema, for flavors that extend it.
func InstanceSchema() []byte { return append([]byte(nil), instanceSchema...) }

// id is the component id: c/container's unless a flavor names another.
func (b *backend) id() string {
	if b.fl.Info.ID != "" {
		return b.fl.Info.ID
	}
	return ID
}

// managedFilter selects this backend's containers (keys with '-' and values with '/' must be quoted).
func (b *backend) managedFilter() string { return `labels."` + labelManaged + `"=="` + b.id() + `"` }
