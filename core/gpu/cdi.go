package gpu

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"go.yaml.in/yaml/v3"

	"github.com/lu2000luk/kild/sdk/go/require"
)

// Device files are the Container Device Interface (CDI,
// https://github.com/cncf-tags/container-device-interface/blob/main/SPEC.md).
// Kild reads them itself: the CDI library, which containerd's WithCDIDevices
// uses, looks at neither the owner of a file nor at where a hook runs, and
// applies whatever is in it.
//
// Taken from a file are: variables; the character devices of the card (as the
// driver knows it, Device.Nodes) and those every card needs (Vendor.Nodes),
// without the right to make new ones; files of the driver (Vendor.Files),
// always read-only; and hooks of the kind createContainer, which run in the
// container's own namespaces. Everything else a file may have is left out: other
// devices, such as the machine's screens; ways to programs that run on the
// machine, such as the sockets of NVIDIA's daemons; hooks in the host's
// namespaces, network devices, further groups, cache settings.

type file struct {
	Kind    string `yaml:"kind"`
	Devices []struct {
		Name  string `yaml:"name"`
		Edits edits  `yaml:"containerEdits"`
	} `yaml:"devices"`
	Edits edits `yaml:"containerEdits"`

	path   string
	folder int // which of Host.Dirs
	time   time.Time
}

type edits struct {
	Env   []string `yaml:"env"`
	Nodes []struct {
		Path     string `yaml:"path"`
		HostPath string `yaml:"hostPath"`
	} `yaml:"deviceNodes"`
	Mounts []struct {
		HostPath      string `yaml:"hostPath"`
		ContainerPath string `yaml:"containerPath"`
	} `yaml:"mounts"`
	Hooks []struct {
		Name string   `yaml:"hookName"`
		Path string   `yaml:"path"`
		Args []string `yaml:"args"`
		Env  []string `yaml:"env"`
	} `yaml:"hooks"`
}

// Edits are what a container gets with its devices.
type Edits struct {
	Env     []string
	Devices []specs.LinuxDevice
	Rules   []specs.LinuxDeviceCgroup // what it may open
	Mounts  []specs.Mount
	Hooks   []specs.Hook // createContainer
}

// hookEnv is all the environment a hook gets, next to the toolkit's own
// settings in the device file. A hook without one inherits the runtime's or
// even the image's, and with LD_PRELOAD in it that was CVE-2025-23266.
const hookEnv = "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// files reads the device files of the maker, at least one, the last folder
// first: a file there wins over one before it, as for every other program that
// reads them.
func (h *Host) files(v Vendor) ([]*file, error) {
	var out []*file
	for i := len(h.Dirs) - 1; i >= 0; i-- {
		dir := h.Dirs[i]
		err := h.trust(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		list, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, e := range list {
			if ext := path.Ext(e.Name()); ext != ".yaml" && ext != ".json" {
				continue
			}
			f, err := h.read(filepath.Join(dir, e.Name()))
			if err != nil {
				return nil, err
			}
			if f.Kind == v.Kind {
				f.folder = i
				out = append(out, f)
			}
		}
	}
	if len(out) == 0 {
		return nil, h.missing()
	}
	return out, nil
}

func (h *Host) read(name string) (*file, error) {
	if err := h.trust(name); err != nil { // of whatever kind: anybody who can write one could make it this kind
		return nil, err
	}
	f := &file{path: name}
	st, err := os.Stat(name)
	if err != nil {
		return nil, err
	}
	f.time = st.ModTime()
	data, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	if err := yaml.Unmarshal(data, f); err != nil {
		return nil, &Problem{What: fmt.Sprintf("the device file %s cannot be read: %v", name, err), Fix: "Write it again", Command: renew(name)}
	}
	return f, nil
}

// renew is the command that writes a device file again.
func renew(name string) string {
	return "sudo nvidia-ctk cdi generate --output=" + name
}

// fromFiles is what the given devices bring by their device files, checked.
// Those are read each time a container starts, so an answer never comes from one
// that was replaced since. checked remembers the hook programs that were looked at.
func (h *Host) fromFiles(ctx context.Context, v Vendor, files []*file, devices []Device, checked map[string]error) (*Edits, error) {
	b := builder{h: h, v: v, ctx: ctx, checked: checked}
	var used []*file
	for _, d := range devices {
		f, e, err := find(files, d.UUID)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(used, f) {
			used = append(used, f)
			if err := b.add(f, &f.Edits, nil); err != nil {
				return nil, err
			}
		}
		if err := b.add(f, e, d.Nodes); err != nil {
			return nil, err
		}
		for _, n := range d.Nodes {
			if !b.has(n) && !drawing(n) {
				return nil, &Problem{What: fmt.Sprintf("the device file %s does not give %s the device %s, and the driver says that is this card's. The cards were in other places when the file was written on %s, so a service would get the wrong one", f.path, d, n, f.date()),
					Fix: "Write it again", Command: renew(f.path)}
			}
		}
	}
	for _, n := range v.Nodes {
		if !b.has(n) {
			return nil, &Problem{What: fmt.Sprintf("the device file %s does not name %s, without which no program can use a card: that part of the driver did not run when the file was written on %s", used[0].path, n, used[0].date()),
				Fix: "Start it and write the file again", Command: makeNodes + " && " + renew(used[0].path)}
		}
	}
	b.out.Env = append(b.out.Env, Visible+"=void") // it has its cards, NVIDIA's own runtime adds none
	return &b.out, nil
}

// makeNodes makes the nodes that belong to no single card. The toolkit's
// service nvidia-cdi-refresh does the same at every start of the machine.
const makeNodes = "sudo nvidia-ctk system create-device-nodes --control-devices --load-kernel-modules"

// drawing tells the nodes for programs that draw. Only a card's own is given,
// and a card without one works.
func drawing(node string) bool { return strings.HasPrefix(node, "/dev/dri/") }

func (f *file) date() string { return f.time.Format("2 January 2006") }

// find looks up a device. Two files of one folder that both have it leave open which one counts.
func find(files []*file, id string) (*file, *edits, error) {
	var in *file
	var out *edits
	for _, f := range files {
		for i := range f.Devices {
			switch d := &f.Devices[i]; {
			case d.Name != id:
			case in == nil:
				in, out = f, &d.Edits
			case in.folder == f.folder && in != f:
				old := f
				if in.time.Before(f.time) {
					old = in
				}
				return nil, nil, &Problem{What: fmt.Sprintf("%s and %s both describe the card %s, and nothing says which one is right", in.path, f.path, id),
					Fix: "Remove the older one", Command: "sudo rm " + old.path}
			}
		}
	}
	if in == nil {
		return nil, nil, &Problem{What: fmt.Sprintf("the card %s is not in the device file %s: it was added or split after the file was written", id, files[0].path),
			Fix: "Write it again", Command: renew(files[0].path)}
	}
	return in, out, nil
}

type builder struct {
	h       *Host
	v       Vendor
	ctx     context.Context
	out     Edits
	checked map[string]error
}

func (b *builder) has(node string) bool {
	return slices.ContainsFunc(b.out.Devices, func(d specs.LinuxDevice) bool { return d.Path == node })
}

// add takes what is allowed from e. own are the nodes of the card that e is
// about, nil when it is about all of them.
func (b *builder) add(f *file, e *edits, own []string) error {
	for _, kv := range e.Env {
		if name, _, _ := strings.Cut(kv, "="); name != Visible && !slices.Contains(b.out.Env, kv) {
			b.out.Env = append(b.out.Env, kv)
		}
	}
	for _, n := range e.Nodes {
		if b.has(n.Path) || !slices.Contains(own, n.Path) && !slices.Contains(b.v.Nodes, n.Path) && !slices.Contains(b.v.Extra, n.Path) {
			continue
		}
		if err := b.node(f, n.Path, n.HostPath); err != nil {
			return err
		}
	}
	for _, m := range e.Mounts {
		if err := b.mount(f, m.HostPath, m.ContainerPath); err != nil {
			return err
		}
	}
	for _, k := range e.Hooks {
		if err := b.program(f, k.Path); err != nil {
			return err
		}
		if k.Name != "createContainer" { // it would run in the host's namespaces, outside of the container
			continue
		}
		timeout := int(b.h.Settings.Timeout().Seconds())
		hook := specs.Hook{Path: k.Path, Args: k.Args, Env: []string{hookEnv}, Timeout: &timeout}
		for _, kv := range k.Env {
			if strings.HasPrefix(kv, "NVIDIA_CTK_") {
				hook.Env = append(hook.Env, kv)
			}
		}
		if len(hook.Args) == 0 {
			hook.Args = []string{k.Path}
		}
		if !slices.ContainsFunc(b.out.Hooks, func(o specs.Hook) bool { return o.Path == hook.Path && slices.Equal(o.Args, hook.Args) }) {
			b.out.Hooks = append(b.out.Hooks, hook)
		}
	}
	return nil
}

func (b *builder) node(f *file, name, from string) error {
	if from != "" && from != name { // with a user namespace the runtimes take the one at name, not this one
		return &Problem{What: fmt.Sprintf("the device file %s takes %s from %s, and Kild gives devices from their usual place only", f.path, name, from),
			Fix: "Install the driver on the machine itself, not in a container, and write the file again", Command: renew(f.path)}
	}
	needless := drawing(name) || slices.Contains(b.v.Extra, name)
	major, minor, mode, err := node(name)
	switch {
	case errors.Is(err, fs.ErrNotExist) && needless:
		return nil
	case errors.Is(err, fs.ErrNotExist) && slices.Contains(b.v.Nodes, name):
		return &Problem{What: name + " is not there, and no program can use a card without it: that part of the driver was not started since the machine was",
			Fix: "Start it. NVIDIA's toolkit does that at every start of the machine if its service nvidia-cdi-refresh is on", Command: makeNodes}
	case errors.Is(err, fs.ErrNotExist):
		return stale(f, name)
	case err != nil:
		return err
	}
	if !openable(name, mode) {
		if needless {
			return nil
		}
		return &Problem{What: fmt.Sprintf("only some users of this machine may open %s (rights %#o), and those in a container are not among them", name, mode),
			Fix:     "Let the driver make its devices for everybody. Kild gives them to one container at a time. Then restart the machine",
			Command: "echo 'options nvidia NVreg_DeviceFileMode=0666' | sudo tee /etc/modprobe.d/nvidia-device-mode.conf && sudo reboot"}
	}
	b.out.Devices = append(b.out.Devices, specs.LinuxDevice{Path: name, Type: "c", Major: major, Minor: minor, FileMode: &mode})
	b.out.Rules = append(b.out.Rules, rule(major, minor))
	return nil
}

// openable reports whether everybody may use a node: a container's users are
// nobody to the machine. The nodes in nvidia-caps stand for the right to a part
// of a card, and are only ever read.
func openable(name string, mode fs.FileMode) bool {
	if strings.HasPrefix(name, "/dev/nvidia-caps/") {
		return mode&0o004 != 0
	}
	return mode&0o006 == 0o006
}

func (b *builder) mount(f *file, from, to string) error {
	if path.Clean(from) != from || !slices.ContainsFunc(b.v.Files, func(dir string) bool { return strings.HasPrefix(from, dir) }) {
		return nil
	}
	st, err := os.Stat(from)
	if errors.Is(err, fs.ErrNotExist) {
		return stale(f, from)
	}
	if err != nil {
		return err
	}
	if !path.IsAbs(to) || path.Clean(to) != to || to == "/" {
		return &Problem{What: fmt.Sprintf("the device file %s wants something at %q in the container", f.path, to), Fix: "Write it again", Command: renew(f.path)}
	}
	if !st.Mode().IsRegular() && !st.IsDir() {
		return nil
	}
	if !slices.ContainsFunc(b.out.Mounts, func(o specs.Mount) bool { return o.Destination == to }) {
		b.out.Mounts = append(b.out.Mounts, specs.Mount{Destination: to, Type: "bind", Source: from, Options: []string{"bind", "rprivate", "ro", "nosuid", "nodev"}})
	}
	return nil
}

// stale explains a device file that is older than the driver.
func stale(f *file, gone string) error {
	return &Problem{What: fmt.Sprintf("the device file %s names %s, which is not there any more: the driver or the toolkit was changed after the file was written on %s", f.path, gone, f.date()),
		Fix: "Write it again", Command: renew(f.path)}
}

var versionLine = regexp.MustCompile(`version:?\s+v?(\d+\.\d+\.\d+)([-~]rc\S*)?`)

// program checks what a hook starts as root: it has to be the toolkit's own
// program, changeable by root alone, and without the known holes.
func (b *builder) program(f *file, name string) error {
	if err, ok := b.checked[name]; ok {
		return err
	}
	err := func() error {
		if !path.IsAbs(name) || !slices.Contains(b.v.Hooks, path.Base(name)) {
			return &Problem{What: fmt.Sprintf("the device file %s starts %s as root with every container, and that is not a program of %s's toolkit", f.path, name, b.v.Title),
				Fix: "Write it again", Command: renew(f.path)}
		}
		err := b.h.trust(name)
		if errors.Is(err, fs.ErrNotExist) {
			return stale(f, name)
		}
		if err != nil {
			return err
		}
		_, err = b.h.toolkit(b.ctx, name)
		return err
	}()
	b.checked[name] = err
	return err
}

// toolkit is the version of one of the toolkit's programs, and an error when it is too old.
func (h *Host) toolkit(ctx context.Context, name string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, h.Settings.Timeout())
	defer cancel()
	cmd := exec.CommandContext(ctx, name, "--version") //nolint:gosec // a program that belongs to root, checked by the caller
	cmd.Env = []string{hookEnv}
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	m := versionLine.FindStringSubmatch(string(out))
	if m == nil {
		why := firstLine(string(out))
		if err != nil {
			why = strings.TrimSpace(err.Error() + " " + why)
		}
		return "", upgrade(fmt.Sprintf("%s does not say its version (%s), so Kild cannot tell whether it is safe to run", name, why))
	}
	lowest := h.Settings.minToolkit()
	if n := require.Compare(m[1], lowest); n < 0 || n == 0 && m[2] != "" {
		return "", upgrade(fmt.Sprintf("NVIDIA's container toolkit is version %s (%s), and Kild needs %s or newer: a prepared image can take over the machine through an older one (CVE-2026-24260, CVE-2025-23266)", m[1]+m[2], name, lowest))
	}
	return m[1], nil
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(l)
}
