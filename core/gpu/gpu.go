// Package gpu gives the GPUs of a machine to the containers that asked for them
// (D381, docs/36-p4b-build.md "gpu"). c/container and c/gvisor use it, each on
// the machine whose cards it hands out.
//
// A GPU's driver runs in the host's kernel, so a container that has one is
// closer to the host than others. Three rules hold on every backend:
//
//   - One card belongs to one container, over all backends of the machine
//     (claims.go).
//   - A container gets the device nodes the driver says are its card's now, and
//     no other card's. AMD's and Intel's cards need nothing else of the machine
//     (drm.go). NVIDIA's need files of the driver and hooks, which a device file
//     (CDI) names that NVIDIA's toolkit wrote about this machine, and only what
//     cdi.go lists is taken from it: files nobody can write to, and hooks that
//     run inside the container's namespaces.
//   - Device files and the programs their hooks start belong to root and are
//     closed to everybody else, and the toolkit is not one with a known way out
//     of the container (MinToolkit).
package gpu

import (
	"cmp"
	"context"
	"errors"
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
	Name  string // as in GpuRequest.vendor
	Title string // as people write it
	Kind  string // of the names of its cards, "<kind>=<uuid>"
	// List asks for the cards of this machine. errNoCard: it has none of this maker.
	List func(ctx context.Context) (Listing, error)
	// Try is what the checklist's container runs to use its card, Tried what
	// that shows.
	Try   []string
	Tried string
	// Own are the device nodes of one card now, for a maker whose cards need
	// nothing else. nil: device files say what they need, within the next four.
	Own func(d Device) ([]Node, error)

	// Nodes are the device nodes every container with a card needs beside the
	// card's own (Device.Nodes), Extra those it may have too. No other one is
	// ever given.
	Nodes, Extra []string
	// Files are the folders its driver is installed in. A container sees no
	// other file of the machine, whatever a device file says.
	Files []string
	// Hooks are the programs its device files may start.
	Hooks []string
}

// Listing is what is known about a maker's cards in this machine.
type Listing struct {
	Driver  string // its version, for a driver that all cards share
	Devices []Device
	Trouble string // what was said about cards that could not be listed
}

// NVIDIA's cards need its driver, which is no part of Linux, and its toolkit.
var NVIDIA = Vendor{
	Name: "nvidia", Title: "NVIDIA", Kind: "nvidia.com/gpu",
	List: func(ctx context.Context) (Listing, error) { return smi(ctx, "/") },
	Try:  []string{"nvidia-smi", "-L"}, Tried: "nvidia-smi ran in it",
	Nodes: []string{"/dev/nvidiactl", "/dev/nvidia-uvm"}, Extra: []string{"/dev/nvidia-uvm-tools"},
	Files: []string{"/usr/", "/lib/", "/lib64/", "/bin/", "/sbin/", "/etc/OpenCL/", "/etc/X11/", "/etc/egl/", "/etc/glvnd/", "/etc/nvidia/", "/etc/vulkan/"},
	Hooks: []string{"nvidia-cdi-hook", "nvidia-ctk"},
}

// Vendors are the makers Kild knows.
var Vendors = []Vendor{NVIDIA, AMD, Intel}

// errNoCard: a maker has no card in this machine, so the checklist does not mention it.
var errNoCard = errors.New("this machine has no such card")

// Device is a GPU, or a part of one that its admin split (MIG).
type Device struct {
	Vendor string // Vendor.Name
	UUID   string // "GPU-…", for a part "MIG-…"; for a card without a number of its own its place, "0000:03:00.0"
	Model  string // "GeForce RTX 4090"; "" when only the device file knows it
	Memory uint64 // bytes; 0: not known, or it uses the machine's
	Driver string // its version
	// Builtin: it is part of the machine's processor.
	Builtin bool
	Reason  string // why nobody can have it, "" when somebody can
	// Nodes are the device nodes that lead to this one and to no other, by what
	// the driver says now. A device file may be older than the last card that
	// was added, and then its nodes are another card's.
	Nodes []string

	bus     string   // its place in the machine (PCI)
	card    string   // the UUID of the card that a part belongs to
	problem error    // why it does not run, with what helps
	warning *Problem // what an admin should know about it although it runs
}

// Node is a device node a container gets, by its numbers on this machine.
type Node struct {
	Path         string // in the container, and by its usual rights on the machine
	Major, Minor int64
}

// Part tells a part of a card from a whole one.
func (d Device) Part() bool { return strings.HasPrefix(d.UUID, "MIG-") }

// ByName reports whether only a service that names its model gets the device.
// Who asks for "a GPU" means neither a part of one nor the graphics that come
// with the processor.
func (d Device) ByName() bool { return d.Part() || d.Builtin }

func (d Device) String() string {
	switch {
	case d.Model == "":
		return d.UUID
	case d.Memory == 0:
		return d.Model
	}
	return fmt.Sprintf("%s (%.0f GB)", d.Model, float64(d.Memory)/(1<<30))
}

// Request is what a service asked for, as in its config.gpu.
type Request struct {
	Count  int    `json:"count,omitempty"`
	Vendor string `json:"vendor,omitempty"` // "": any
	Model  string `json:"model,omitempty"`  // "": any
}

// Fits reports whether a device is what was asked for, whoever has it.
func (r Request) Fits(d Device) bool {
	return (r.Vendor == "" || strings.EqualFold(r.Vendor, d.Vendor)) && d.Is(r.Model)
}

// Exactly asks for just the cards that were chosen for r among all of a machine,
// so that who takes any card does not get one that was promised to somebody else.
// shortcut: cards of several models do not fit into one request, which then names
// their maker only. Name each card when services with several unlike cards turn up.
func (r Request) Exactly(got, all []Device) Request {
	if len(got) == 0 {
		return r
	}
	d := got[0]
	r.Vendor = d.Vendor
	if d.Model == "" || slices.ContainsFunc(got, func(x Device) bool { return x.Model != d.Model || x.Memory != d.Memory }) {
		return r
	}
	r.Model = d.Model
	other := func(x Device) bool { return (x.Model != d.Model || x.Memory != d.Memory) && r.Fits(x) }
	if slices.ContainsFunc(all, other) { // the same name, with more or less memory
		r.Model = fmt.Sprintf("%s %.0f GB", d.Model, float64(d.Memory)/(1<<30))
		if !r.Fits(d) || slices.ContainsFunc(all, other) {
			r.Model = d.Model
		}
	}
	return r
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
	if r.Vendor != "" {
		what += " (" + r.Vendor + ")"
	}
	return strconv.Itoa(r.Count) + " " + what
}

var (
	words      = regexp.MustCompile(`[a-z0-9]+`)
	withMemory = regexp.MustCompile(`(?i)^(.*\S)\s+(\d+)\s*(?:GB|GiB|G)$`)
)

// brands are what people leave out of a model's name.
var brands = []string{"nvidia", "geforce", "tesla", "quadro", "amd", "radeon", "instinct", "intel", "arc"}

// plain is a model's name without case, spaces, dashes and the brands at its beginning.
func plain(model string) string {
	w := words.FindAllString(strings.ToLower(model), -1)
	for len(w) > 1 && slices.Contains(brands, w[0]) {
		w = w[1:]
	}
	return strings.Join(w, "")
}

// Is reports whether the device is what a request calls model: the whole name,
// so that an RTX 4070 is not an RTX 4070 Ti, and after it the memory if two
// cards share a name. "" is any that ByName leaves.
func (d Device) Is(model string) bool {
	if model == "" {
		return !d.ByName()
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

// Short is why a machine cannot give a request its cards.
type Short struct {
	Request    Request
	None       bool     // it has no GPU at all
	Fit        int      // cards that are what was asked for
	Free, Used int      // of them
	Broken     []string // why the others cannot be used
	Makers     []string // more than one: the request has to say whose
	Named      []string // what only goes to who asks for it by name
	Models     []string // all it has
}

// Choose picks the devices for a request among those nobody holds, all of one
// maker. Its error is a *Short, whose text goes to the person who deploys, so it
// never says who has the others.
func Choose(devices []Device, held map[string]bool, r Request) ([]Device, error) {
	var free []Device
	s := &Short{Request: r, None: len(devices) == 0}
	add := func(list *[]string, s string) {
		if !slices.Contains(*list, s) {
			*list = append(*list, s)
		}
	}
	for _, d := range devices {
		if d.Model != "" {
			add(&s.Models, d.String())
		}
		if r.Vendor != "" && !strings.EqualFold(r.Vendor, d.Vendor) {
			continue
		}
		if !d.Is(r.Model) {
			if r.Model == "" {
				add(&s.Named, d.String())
			}
			continue
		}
		s.Fit++
		switch {
		case held[d.UUID]:
			s.Used++
		case d.Reason != "":
			s.Broken = append(s.Broken, d.Reason)
			continue
		default:
			free = append(free, d)
		}
		add(&s.Makers, d.Vendor)
	}
	if s.Free = len(free); len(s.Makers) < 2 && s.Free >= r.Count {
		return free[:r.Count], nil
	}
	return nil, s
}

func (s *Short) Error() string {
	r := s.Request
	switch {
	case len(s.Makers) > 1:
		return fmt.Sprintf("this service asks for %s, and this machine has cards of more than one maker: %s. A program is made for one of them, so set the maker or the model in the service's GPU setting", r, strings.Join(s.Makers, ", "))
	case s.None:
		return fmt.Sprintf("this service asks for %s, and this machine has no GPU", r)
	case s.Fit == 0 && len(s.Named) > 0:
		return fmt.Sprintf("this service asks for %s, and this machine only has %s. A part of a card, and graphics that are built into a processor, go to services that ask for them by name, so set one of them as the model", r, strings.Join(s.Named, ", "))
	case s.Fit == 0:
		return fmt.Sprintf("this service asks for %s, and this machine has none. It has: %s. Choose one of them", r, strings.Join(s.Models, ", "))
	}
	why := fmt.Sprintf("this service asks for %s, and %d of %d here can be given to it", r, s.Free, s.Fit)
	if s.Used > 0 {
		why += fmt.Sprintf(": %d in use by other services", s.Used)
	}
	if len(s.Broken) > 0 {
		why += fmt.Sprintf("; %d cannot be used: %s", len(s.Broken), s.broken())
	}
	return why + ". Stop a service that has one, ask for fewer, or choose another model"
}

func (s *Short) broken() string {
	return strings.Join(slices.Compact(slices.Sorted(slices.Values(s.Broken))), "; ")
}

// Brief is that in a few words, for a line beside other machines. by is who has
// the cards in use, "" when nobody may know.
func (s *Short) Brief(by string) string {
	need := fmt.Sprintf("%s needed, and it ", s.Request)
	switch {
	case len(s.Makers) > 1:
		return need + "has cards of " + strings.Join(s.Makers, " and ") + ": choose the maker or the model in the service's GPU setting"
	case s.None:
		return need + "has no GPU"
	case s.Fit == 0 && len(s.Named) > 0:
		return need + "only has " + strings.Join(s.Named, ", ") + ", which goes to services that name it as their model"
	case s.Fit == 0:
		return need + "has " + strings.Join(s.Models, ", ")
	}
	why := need + fmt.Sprintf("has %d of %d free", s.Free, s.Fit)
	if s.Used > 0 && by != "" {
		why += " (used by " + by + ")"
	}
	if len(s.Broken) > 0 {
		why += fmt.Sprintf(". %d cannot be used: %s", len(s.Broken), s.broken())
	}
	return why
}

// steers reports whether a variable asks NVIDIA's or AMD's toolkit for devices
// or changes what NVIDIA's hooks do. The others (NVIDIA_DRIVER_CAPABILITIES,
// NVIDIA_REQUIRE_CUDA) only describe an image, or choose among the cards a
// program has (ROCR_VISIBLE_DEVICES, ZE_AFFINITY_MASK). Intel has no toolkit.
func steers(name string) bool {
	switch name {
	case Visible, "NVIDIA_MIG_CONFIG_DEVICES", "NVIDIA_MIG_MONITOR_DEVICES", "NVIDIA_IMEX_CHANNELS", "NVIDIA_GPU_MEMORY_REQUEST", "NVIDIA_GPU_MEMORY_LIMIT", "AMD_VISIBLE_DEVICES":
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
// at the word "void" (its internal/config/image/cuda_image.go), and AMD's finds
// no card of that name.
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
const IgnoredNote = "Kild takes this variable away: it would ask the toolkit of the GPU's maker for GPUs behind Kild's back. Use the service's GPU setting instead"

// Settings are a backend's settings for GPUs.
type Settings struct {
	GPU           bool     `json:"gpu"`
	GPUExclude    []string `json:"gpuExclude"`
	GPUMinToolkit string   `json:"gpuMinToolkit"`
	GPUTestImage  string   `json:"gpuTestImage"`
	GPUTimeoutMs  int      `json:"gpuTimeoutMs"` // 0: a config saved before it, like the next one
	GPURefreshMs  int      `json:"gpuRefreshMs"`
	GPUMetricsMs  int      `json:"gpuMetricsMs"`
}

// Timeout is how long one program of NVIDIA's, the checklist's container or the
// end of a container with a GPU may take.
func (s Settings) Timeout() time.Duration {
	return time.Duration(cmp.Or(s.GPUTimeoutMs, 30_000)) * time.Millisecond
}

// tooLong is when a look at the cards is given up. What it asks has a time
// limit of its own (Timeout), but for reading what a driver that hangs says in
// /sys.
func (s Settings) tooLong() time.Duration { return 4 * s.Timeout() }

func (s Settings) refresh() time.Duration {
	return time.Duration(cmp.Or(s.GPURefreshMs, 10_000)) * time.Millisecond
}

func (s Settings) metrics() time.Duration {
	return time.Duration(cmp.Or(s.GPUMetricsMs, 5_000)) * time.Millisecond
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
      "description": "Services may ask for the NVIDIA, AMD and Intel GPUs of this machine, once their project is allowed to. Only for projects whose code you trust: the GPU's driver runs in this machine's kernel, and a container with a GPU talks to it directly. Test connection checks the cards and their drivers, for NVIDIA also its toolkit and device file, and says what is missing.",
      "x-ui": {"group": "GPUs", "order": 86}},
    "gpuExclude": {"type": "array", "items": {"type": "string", "pattern": "^((nvidia|amd|intel)\\.com/gpu=)?((GPU|MIG)-[0-9a-zA-Z-]+|[0-9a-fA-F]{4,8}:[0-9a-fA-F]{2}:[0-9a-fA-F]{2}\\.[0-7])$"}, "uniqueItems": true, "default": [], "title": "GPUs taken out of use",
      "description": "Cards that no service gets, for example one that drives a screen, by their ids or by their places in the machine, such as 0000:03:00.0. Test connection shows the ids of AMD's and Intel's cards, nvidia-smi -L those of NVIDIA's. The parts of a card go with it. A service that has one keeps it until it is deployed again.",
      "x-ui": {"group": "GPUs", "order": 86.1, "widget": "stringlist"}},
    "gpuMinToolkit": {"type": "string", "default": "` + MinToolkit + `", "pattern": "^[0-9]+\\.[0-9]+\\.[0-9]+$", "title": "Oldest NVIDIA Container Toolkit",
      "description": "Its programs run as root on this machine whenever a container with a GPU starts. Up to 1.19.0 a prepared image can take over the machine through them (CVE-2026-24260), so Kild uses nothing older than ` + MinToolkit + `, whatever is set here.",
      "x-ui": {"group": "GPUs", "order": 86.3, "advanced": true}},
    "gpuTestImage": {"type": "string", "default": "docker.io/library/ubuntu:24.04", "title": "Image of the test container",
      "description": "Test connection starts it with one free GPU of each maker and tries that in it: with nvidia-smi for NVIDIA, by opening the card for AMD and Intel. NVIDIA's program needs glibc, so an Alpine image does not work.",
      "x-ui": {"group": "GPUs", "order": 86.4, "advanced": true}},
    "gpuTimeoutMs": {"type": "integer", "default": 30000, "minimum": 1000, "maximum": 600000, "title": "Time limit for a GPU's answer",
      "description": "How long nvidia-smi, each hook of NVIDIA's toolkit and the test container may take, and a container with a GPU to end after it was killed. A driver that hangs shows here first.",
      "x-ui": {"group": "GPUs", "order": 86.5, "unit": "ms", "advanced": true}},
    "gpuRefreshMs": {"type": "integer", "default": 10000, "minimum": 1000, "maximum": 3600000, "title": "Keep the list of GPUs for",
      "description": "The machine's cards are looked at again when the last answer is older than this.",
      "x-ui": {"group": "GPUs", "order": 86.6, "unit": "ms", "advanced": true}},
    "gpuMetricsMs": {"type": "integer", "default": 5000, "minimum": 1000, "maximum": 600000, "title": "Measure the GPUs every",
      "description": "How often a GPU that a service has is asked how busy and how hot it is. The services' metrics show it.",
      "x-ui": {"group": "GPUs", "order": 86.7, "unit": "ms", "advanced": true}},`
