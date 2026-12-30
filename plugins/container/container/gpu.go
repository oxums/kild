package container

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/pkg/oci"
	specs "github.com/opencontainers/runtime-spec/specs-go"

	"github.com/lu2000luk/kild/core/gpu"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// GPUs (D381). core/gpu finds them, chooses them and keeps the list of who has
// which; this file is what a container of containerd needs to get one.

// gpuSchema are the settings: core/gpu's, and where the device files are.
const gpuSchema = gpu.SettingsSchema + `
    "gpuCdiDirs": {"type": "array", "items": {"type": "string", "pattern": "^/"}, "uniqueItems": true, "default": ["/etc/cdi", "/var/run/cdi"], "title": "Folders with device files",
      "description": "Where NVIDIA's toolkit describes this machine's cards (CDI). The last folder that has a card wins. They and the files in them have to belong to root.",
      "x-ui": {"group": "GPUs", "order": 86.2, "advanced": true, "widget": "stringlist"}},`

var defaultCDIDirs = []string{"/etc/cdi", "/var/run/cdi"}

// newGPU are this machine's GPUs under a config that may not be saved yet.
func (b *backend) newGPU(c Config, raw json.RawMessage) *gpu.Host {
	h := &gpu.Host{Settings: c.Settings, Vendor: b.gpuVendor, Dirs: c.GPUCDIDirs, Backend: b.env.InstanceID, Containers: b.gpuContainers}
	if len(h.Dirs) == 0 { // also a config saved before the setting
		h.Dirs = defaultCDIDirs
	}
	if b.fl.GPU != nil {
		h.NoParts = b.fl.NoGPUParts
		h.Check = func(ctx context.Context, s *gpu.State) { b.fl.GPU(ctx, raw, s) }
	}
	return h
}

func (b *backend) gpus() *gpu.Host {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.gpu
}

// gpuContainers are all containers of this backend, with the GPUs their labels name.
func (b *backend) gpuContainers(ctx context.Context) (map[string]gpu.Container, error) {
	b.mu.Lock()
	cl := b.client
	b.mu.Unlock()
	if cl == nil {
		return nil, nil // not set up yet: it started none
	}
	cs, err := cl.Containers(ctx, b.managedFilter())
	if err != nil {
		return nil, err
	}
	out := map[string]gpu.Container{}
	for _, c := range cs {
		info, err := c.Info(ctx, containerd.WithoutRefreshedMetadata) // read with the list
		if err != nil {
			return nil, err
		}
		has := gpu.Container{Workload: info.Labels[labelWorkload], Devices: gpu.Labelled(info.Labels[gpu.Label])}
		if len(has.Devices) > 0 {
			var s struct {
				Linux struct{ Devices []specs.LinuxDevice }
			}
			if err := json.Unmarshal(info.Spec.GetValue(), &s); err != nil {
				return nil, fmt.Errorf("read the devices of %s: %w", c.ID(), err)
			}
			for _, d := range s.Linux.Devices {
				has.Nodes = append(has.Nodes, d.Path)
			}
		}
		out[c.ID()] = has
	}
	return out, nil
}

// takeGPU gives a workload that is about to start the GPUs it asked for, and
// labels its container with them. run releases them.
func (b *backend) takeGPU(ctx context.Context, o *op, labels map[string]string) (*gpu.Edits, error) {
	r := gpu.RequestOf(o.spec.GetResources())
	if r.Count == 0 {
		return nil, nil
	}
	g, err := b.gpus().Take(ctx, o.handle, o.spec.WorkloadId, r)
	if err != nil {
		return nil, err
	}
	o.gpu = g
	labels[gpu.Label] = strings.Join(g.IDs, ",")
	b.sysLog(o.handle, "it has "+g.String()+" to itself")
	return g.Edits, nil
}

// withGPU adds what core/gpu chose. Nothing else ever adds a device or a hook.
func withGPU(e *gpu.Edits) oci.SpecOpts {
	return func(ctx context.Context, cl oci.Client, ctr *containers.Container, s *specs.Spec) error {
		for _, d := range e.Devices {
			s.Linux.Devices = append(s.Linux.Devices, d)
			s.Linux.Resources.Devices = append(s.Linux.Resources.Devices, specs.LinuxDeviceCgroup{Allow: true, Type: d.Type, Major: &d.Major, Minor: &d.Minor, Access: "rw"})
		}
		s.Mounts = append(s.Mounts, e.Mounts...)
		s.Hooks = &specs.Hooks{CreateContainer: e.Hooks}
		return oci.WithEnv(e.Env)(ctx, cl, ctr, s)
	}
}

// checkGPU refuses GPUs where there are none to give.
func checkGPU(spec *containerv1.WorkloadSpec, c Config, bad func(p, code, msg string)) {
	if spec.GetResources().GetGpus() == 0 {
		return
	}
	a := spec.Architecture
	switch {
	case !c.GPU:
		bad("/resources/gpus", "unsupported", gpu.Off)
	case a != containerv1.Architecture_ARCHITECTURE_UNSPECIFIED && a != hostArch():
		bad("/resources/gpus", "unsupported", fmt.Sprintf("a GPU works only with programs made for this machine's own architecture (%s), and this service is set to %s. Set its architecture to %s, or take the GPU off",
			ociArch(hostArch()), ociArch(a), ociArch(hostArch())))
	case spec.RestoreFrom != "":
		bad("/restoreFrom", "unsupported", "a workload with a GPU cannot start from a checkpoint: what was in the GPU's memory is not in it. Start it from its image")
	}
}

// test backs "Test connection". It says more than "the config is valid" once GPUs are on.
func (b *backend) test(ctx context.Context, raw json.RawMessage) *componentv1.TestConfigResponse {
	c, err := sdk.Decode[Config](raw)
	switch {
	case err != nil:
		return &componentv1.TestConfigResponse{Message: err.Error()}
	case !c.GPU || b.fl.VM != nil:
		return &componentv1.TestConfigResponse{Ok: true, Message: "Config is valid"}
	}
	return b.gpuTrial.Test(ctx, b.newGPU(c, raw), b.tryGPU(c, raw))
}

// tryGPU starts the checklist's container on a backend of its own, which has
// the config under test and shares the rest: this one never lists, keeps or
// starts again what is in there.
func (b *backend) tryGPU(c Config, raw json.RawMessage) func(ctx context.Context, model string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.client == nil {
		return nil
	}
	const suffix = "-gpu-check"
	t := newBackend(b.env)
	t.fl, t.client, t.images, t.runtime, t.ids, t.gpuVendor = b.fl, b.client, b.images, b.runtime, b.ids, b.gpuVendor
	t.fl.Info.ID = b.id() + suffix
	t.gpu = t.newGPU(c, raw)
	t.gpu.Backend += suffix
	return func(ctx context.Context, model string) (string, error) {
		defer t.cancel()
		if _, err := t.cfg.Set(raw); err != nil {
			return "", err
		}
		spec := &containerv1.WorkloadSpec{WorkloadId: "kild" + suffix + "-" + b.env.InstanceID, Image: &containerv1.Image{Ref: c.TestImage()}, Process: &containerv1.Process{Entrypoint: []string{"nvidia-smi", "-L"}},
			Resources: &containerv1.Resources{Gpus: 1, GpuRequest: &containerv1.GpuRequest{Model: model}, MemoryBytes: 512 << 20}}
		o := &op{handle: handleFor(spec.WorkloadId), spec: spec, hash: specHash(spec), createdMs: time.Now().UnixMilli(), cancel: func() {}, done: closed()}
		defer func() {
			_ = t.remove(ctx, o.handle, true)
			for _, d := range []string{"logs", "files"} { // remove leaves them when there is no container
				_ = os.RemoveAll(filepath.Join(b.env.StateDir, d, o.handle))
			}
		}()
		err := t.create(ctx, o)
		t.gpu.Release(ctx, o.handle)
		if err != nil {
			return "", err
		}
		_, task, err := t.task(ctx, o.handle)
		if err != nil || task == nil {
			return "", errors.Join(errors.New("the test container was gone right after its start"), err)
		}
		ctx, cancel := context.WithTimeout(ctx, c.Timeout())
		defer cancel()
		end, err := task.Wait(ctx)
		if err != nil {
			return "", err
		}
		code, _, err := (<-end).Result()
		if ctx.Err() != nil {
			return "", fmt.Errorf("nvidia-smi did not end within %s in the test container, though it does outside of one. A card may hang: restart the machine and test again", c.Timeout())
		}
		if err != nil {
			return "", err
		}
		var said strings.Builder
		for i := 0; code != 0 && said.Len() == 0 && i < 20; i++ { // the logging driver may be a moment behind
			time.Sleep(50 * time.Millisecond)
			for _, l := range readWhole(filepath.Join(b.env.StateDir, "logs", o.handle, outputLog)) {
				said.WriteString(l.M + "\n")
			}
		}
		return "A container got " + o.gpu.String() + ", and nvidia-smi ran in it", t.gpu.Ran(int(code), said.String())
	}
}
