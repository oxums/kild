// Package gpu gives the GPUs of a machine to the containers that asked for them
// (D381, docs/36-p4b-build.md "gpu"). c/container and c/gvisor use it, each on
// the machine whose cards it hands out.
//
// A GPU's driver runs in the host's kernel, so a container that has one is
// closer to the host than others. Three rules hold on every backend:
//
//   - One card belongs to one container, over all backends of the machine
//     (claims.go).
//   - What a container gets is read from the device file (CDI) the maker's
//     toolkit wrote about this machine, and only what cdi.go lists is taken
//     from it: the nodes the driver says are this card's now, files of the
//     driver nobody can write to, and hooks that run inside the container's
//     namespaces.
//   - Device files and the programs their hooks start belong to root and are
//     closed to everybody else, and the toolkit is not one with a known way out
//     of the container (MinToolkit).
package gpu

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/sdk/go/require"
)

// MinToolkit is the oldest NVIDIA Container Toolkit whose hooks may run. Up to
// 1.19.0 an image can win a race against them and reach the host as root
// (CVE-2026-24260, NVIDIA's bulletin 5850); before 1.17.8 it did not even need
// the race (CVE-2025-23266). The setting gpuMinToolkit raises it, never lowers it.
const MinToolkit = "1.19.1"

// Label names the devices a container has, on the container itself. It is
// written before the container starts and is what counts after a restart.
const Label = "kild.gpus"

// Vendor is a maker of GPUs.
type Vendor struct {
	Name string // as in GpuRequest.vendor
	Kind string // the kind of its device files
	// Nodes are the device nodes every container with a card needs beside the
	// card's own (Device.Nodes), Extra those it may have too. No other one is
	// ever given.
	Nodes, Extra []string
	// Files are the folders its driver is installed in. A container sees no
	// other file of the machine, whatever a device file says.
	Files []string
	// Hooks are the programs its device files may start.
	Hooks []string
	// List asks for the cards of this machine.
	List func(ctx context.Context) (Listing, error)
}

// Listing is what a maker's own tool says about this machine.
type Listing struct {
	Driver  string // its version
	Devices []Device
	Trouble string // what it said about cards it could not list
}

// NVIDIA is the only maker until D383.
var NVIDIA = Vendor{
	Name: "nvidia", Kind: "nvidia.com/gpu",
	Nodes: []string{"/dev/nvidiactl", "/dev/nvidia-uvm"}, Extra: []string{"/dev/nvidia-uvm-tools"},
	Files: []string{"/usr/", "/lib/", "/lib64/", "/bin/", "/sbin/", "/etc/OpenCL/", "/etc/X11/", "/etc/egl/", "/etc/glvnd/", "/etc/nvidia/", "/etc/vulkan/"},
	Hooks: []string{"nvidia-cdi-hook", "nvidia-ctk"},
	List:  func(ctx context.Context) (Listing, error) { return smi(ctx, "/") },
}

// Device is a GPU, or a part of one that its admin split (MIG).
type Device struct {
	UUID   string // "GPU-…", for a part "MIG-…"
	Model  string // "GeForce RTX 4090"; "" when only the device file knows it
	Memory uint64 // bytes
	Reason string // why nobody can have it, "" when somebody can
	// Nodes are the device nodes that lead to this one and to no other, by what
	// the driver says now. A device file may be older than the last card that
	// was added, and then its nodes are another card's.
	Nodes []string
}

// Part tells a part of a card from a whole one.
func (d Device) Part() bool { return strings.HasPrefix(d.UUID, "MIG-") }

func (d Device) String() string {
	switch {
	case d.Model == "":
		return d.UUID
	case d.Memory == 0:
		return d.Model
	}
	return fmt.Sprintf("%s (%.0f GB)", d.Model, float64(d.Memory)/(1<<30))
}

// Request is what a service asked for.
type Request struct {
	Count         int
	Vendor, Model string // "": any
}

// RequestOf reads the request of a workload.
func RequestOf(r *containerv1.Resources) Request {
	return Request{Count: int(r.GetGpus()), Vendor: r.GetGpuRequest().GetVendor(), Model: strings.TrimSpace(r.GetGpuRequest().GetModel())}
}

func (r Request) String() string {
	what := "GPU"
	if r.Model != "" {
		what = r.Model
	} else if r.Count != 1 {
		what = "GPUs"
	}
	return strconv.Itoa(r.Count) + " " + what
}

var (
	words      = regexp.MustCompile(`[a-z0-9]+`)
	withMemory = regexp.MustCompile(`(?i)^(.*\S)\s+(\d+)\s*(?:GB|GiB|G)$`)
)

// plain is a model's name without case, spaces, dashes and the names of
// NVIDIA's product lines, which people leave out.
func plain(model string) string {
	w := words.FindAllString(strings.ToLower(model), -1)
	for len(w) > 1 && slices.Contains([]string{"nvidia", "geforce", "tesla", "quadro"}, w[0]) {
		w = w[1:]
	}
	return strings.Join(w, "")
}

// Is reports whether the device is what a request calls model: the whole name,
// so that an RTX 4070 is not an RTX 4070 Ti, and after it the memory if two
// cards share a name. A part of a card is only ever taken by its own name.
func (d Device) Is(model string) bool {
	if model == "" {
		return !d.Part()
	}
	if plain(model) == plain(d.Model) {
		return true
	}
	m := withMemory.FindStringSubmatch(model)
	if m == nil || plain(m[1]) != plain(d.Model) {
		return false
	}
	// A card says less than its box: with error correction a sixteenth is missing.
	want, _ := strconv.ParseFloat(m[2], 64)
	return math.Abs(want-float64(d.Memory)/(1<<30)) <= want*0.08
}

// Choose picks the devices for a request among those nobody holds. Its errors
// go to the person who deploys, so they never say who has the others.
func Choose(vendor string, devices []Device, held map[string]bool, r Request) ([]Device, error) {
	if r.Vendor != "" && !strings.EqualFold(r.Vendor, vendor) {
		return nil, fmt.Errorf("this service asks for a GPU of %q, and Kild can only give those of %s here. Leave the maker out, or set it to %s", r.Vendor, vendor, vendor)
	}
	var free []Device
	var models, broken []string
	fit, used := 0, 0
	for _, d := range devices {
		if d.Model != "" && !slices.Contains(models, d.String()) {
			models = append(models, d.String())
		}
		switch {
		case !d.Is(r.Model):
			continue
		case held[d.UUID]:
			used++
		case d.Reason != "":
			broken = append(broken, d.Reason)
		default:
			free = append(free, d)
		}
		fit++
	}
	switch {
	case len(free) >= r.Count:
		return free[:r.Count], nil
	case len(devices) == 0:
		return nil, fmt.Errorf("this service asks for %s, and this machine has no GPU", r)
	case fit == 0 && r.Model == "":
		return nil, fmt.Errorf("this service asks for %s, and this machine only has parts of cards: %s. Choose one of them by its name", r, strings.Join(models, ", "))
	case fit == 0:
		return nil, fmt.Errorf("this service asks for %s, and this machine has none. It has: %s. Choose one of them, or any model", r, strings.Join(models, ", "))
	}
	why := fmt.Sprintf("this service asks for %s, and %d of %d here can be given to it", r, len(free), fit)
	if used > 0 {
		why += fmt.Sprintf(": %d in use by other services", used)
	}
	if len(broken) > 0 {
		why += fmt.Sprintf("; %d cannot be used: %s", len(broken), strings.Join(slices.Compact(slices.Sorted(slices.Values(broken))), "; "))
	}
	return nil, fmt.Errorf("%s. Stop a service that has one, ask for fewer, or choose another model", why)
}

// steers reports whether a variable asks NVIDIA's toolkit for devices or
// changes what its hooks do. The others (NVIDIA_DRIVER_CAPABILITIES,
// NVIDIA_REQUIRE_CUDA) only describe an image.
func steers(name string) bool {
	switch name {
	case Visible, "NVIDIA_MIG_CONFIG_DEVICES", "NVIDIA_MIG_MONITOR_DEVICES", "NVIDIA_IMEX_CHANNELS", "NVIDIA_GPU_MEMORY_REQUEST", "NVIDIA_GPU_MEMORY_LIMIT":
		return true
	}
	return strings.HasPrefix(name, "NVIDIA_CTK_") || strings.HasPrefix(name, "DOCKER_RESOURCE_") // the second: Docker Swarm's way
}

// Visible is the variable that says which cards NVIDIA's toolkit gives a
// container, every one of the machine if it is "all". It does so where its
// runtime is the default one or its hook is installed.
const Visible = "NVIDIA_VISIBLE_DEVICES"

// Void are the variables that take back what others, of an image or a service,
// ask for. An image with CUDA_VERSION and without Visible is from the time
// before it, and gets every card. All of the toolkit's ways to give devices end
// at the word "void" (its internal/config/image/cuda_image.go).
func Void(env []string) []string {
	var out []string
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if name == "CUDA_VERSION" {
			name = Visible
		}
		if steers(name) && !slices.Contains(out, name+"=void") {
			out = append(out, name+"=void")
		}
	}
	return out
}

// CleanEnv keeps an image or a service from asking for cards by a variable.
// The variables of a container that does not ask stay as they are.
func CleanEnv(env []string) []string {
	if len(Void(env)) == 0 {
		return env
	}
	out := slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return steers(name)
	})
	return append(out, Visible+"=void")
}

// Ignored are the variables of a service that CleanEnv takes away.
func Ignored(env map[string]string) []string {
	var out []string
	for name := range env {
		if steers(name) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// IgnoredNote is what a service is told about such a variable.
const IgnoredNote = "Kild takes this variable away: it would ask NVIDIA's toolkit for GPUs behind Kild's back. Use the service's GPU setting instead"

// Settings are a backend's settings for GPUs.
type Settings struct {
	GPU           bool     `json:"gpu"`
	GPUExclude    []string `json:"gpuExclude"`
	GPUMinToolkit string   `json:"gpuMinToolkit"`
	GPUTestImage  string   `json:"gpuTestImage"`
	GPUTimeoutMs  int      `json:"gpuTimeoutMs"` // 0: a config saved before it, like the next one
	GPURefreshMs  int      `json:"gpuRefreshMs"`
}

// Timeout is how long one program of NVIDIA's may take.
func (s Settings) Timeout() time.Duration {
	return time.Duration(cmp.Or(s.GPUTimeoutMs, 30_000)) * time.Millisecond
}

func (s Settings) refresh() time.Duration {
	return time.Duration(cmp.Or(s.GPURefreshMs, 10_000)) * time.Millisecond
}

func (s Settings) minToolkit() string {
	if require.Compare(s.GPUMinToolkit, MinToolkit) > 0 {
		return s.GPUMinToolkit
	}
	return MinToolkit
}

// TestImage is the image of the checklist's container. It needs glibc, as
// NVIDIA's programs do.
func (s Settings) TestImage() string {
	return cmp.Or(s.GPUTestImage, "docker.io/library/ubuntu:24.04")
}

// SettingsSchema are the properties of Settings in a backend's instance schema.
const SettingsSchema = `
    "gpu": {"type": "boolean", "default": false, "title": "Give GPUs to services",
      "description": "Services may ask for the GPUs of this machine, once their project is allowed to. Only for projects whose code you trust: the GPU's driver runs in this machine's kernel, and a container with a GPU talks to it directly. Test connection checks the driver, NVIDIA's toolkit and the device file, and says what is missing.",
      "x-ui": {"group": "GPUs", "order": 86}},
    "gpuExclude": {"type": "array", "items": {"type": "string", "pattern": "^(nvidia\\.com/gpu=)?(GPU|MIG)-[0-9a-zA-Z-]+$"}, "uniqueItems": true, "default": [], "title": "GPUs taken out of use",
      "description": "Ids of cards that no service gets, for example one that drives a screen. nvidia-smi -L lists them. A service that has one keeps it until it is deployed again.",
      "x-ui": {"group": "GPUs", "order": 86.1, "widget": "stringlist"}},
    "gpuMinToolkit": {"type": "string", "default": "` + MinToolkit + `", "pattern": "^[0-9]+\\.[0-9]+\\.[0-9]+$", "title": "Oldest NVIDIA Container Toolkit",
      "description": "Its programs run as root on this machine whenever a container with a GPU starts. Up to 1.19.0 a prepared image can take over the machine through them (CVE-2026-24260), so Kild uses nothing older than ` + MinToolkit + `, whatever is set here.",
      "x-ui": {"group": "GPUs", "order": 86.3, "advanced": true}},
    "gpuTestImage": {"type": "string", "default": "docker.io/library/ubuntu:24.04", "title": "Image of the test container",
      "description": "Test connection starts it with one free GPU and runs nvidia-smi in it. It needs glibc: Alpine images do not work.",
      "x-ui": {"group": "GPUs", "order": 86.4, "advanced": true}},
    "gpuTimeoutMs": {"type": "integer", "default": 30000, "minimum": 1000, "maximum": 600000, "title": "Time limit for NVIDIA's programs",
      "description": "How long nvidia-smi and each hook of the toolkit may take. A driver that hangs shows here first.",
      "x-ui": {"group": "GPUs", "order": 86.5, "unit": "ms", "advanced": true}},
    "gpuRefreshMs": {"type": "integer", "default": 10000, "minimum": 1000, "maximum": 3600000, "title": "Keep the list of GPUs for",
      "description": "nvidia-smi is asked again when its answer is older than this.",
      "x-ui": {"group": "GPUs", "order": 86.6, "unit": "ms", "advanced": true}},`
