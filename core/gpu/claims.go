package gpu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	specs "github.com/opencontainers/runtime-spec/specs-go"
)

// nodesDir has nodes of Kild's own for the cards of makers that need nothing
// else (Vendor.Own). Most systems let only one group of their users open a card,
// and nobody in a container with a user namespace is in it, so these are open to
// everybody. On the machine nobody but root gets into the folder, and what a
// container may open its cgroup decides. It is below /dev because devices do not
// work in /run, and like that it is empty after a restart.
const nodesDir = "/dev/kild-gpus"

// One card, one container, over every backend of the machine. c/container and
// c/gvisor each see only their own containers, so each writes down what those
// have in one file, under one lock:
//
//   - A backend's own containers count by the label on them (Label), so the
//     file is never the only one that knows, and losing it loses nothing.
//   - A claim counts as long as a process runs in the container's cgroup, which
//     has the container's name. The kernel answers that also when Kild, the
//     backend or its runtime are gone, so a card is neither given twice nor
//     lost after a crash.
//   - Until there is a process, a claim counts while the one that wrote it
//     lives, and a moment longer: a runtime may still be at work on the start.
//   - What a container has are device nodes, that is numbers. An admin who puts
//     a split card together, or loads the driver anew, can give a number to
//     another card while a container that has it runs, so a card is taken when a
//     container can open its nodes, not only when it was given out by name.
//
// The folder is in /run, so nothing is left of it after a restart of the
// machine, as of the containers.
const claimsDir = "/run/kild-gpus"

// claim says that a container has devices.
type claim struct {
	Backend   string   `json:"backend"`   // the component's instance
	Container string   `json:"container"` // its name there, and that of its cgroup
	Workload  string   `json:"workload"`
	GPUs      []string `json:"gpus"` // UUIDs
	Nodes     []string `json:"nodes,omitempty"`
	// Starting, PID, Began and Since are for a container without a process yet.
	Starting bool   `json:"starting,omitempty"`
	PID      int    `json:"pid,omitempty"`   // who starts it
	Began    string `json:"began,omitempty"` // and when that process began: numbers are used again
	Since    int64  `json:"since,omitempty"` // Unix ms
}

// reaches reports whether the container can use the device.
func (x claim) reaches(d Device) bool {
	if slices.Contains(x.GPUs, d.UUID) {
		return true
	}
	own := d.Nodes
	if len(own) > 0 && d.Part() && slices.ContainsFunc(x.GPUs, func(uuid string) bool { return Device{UUID: uuid}.Part() }) {
		own = own[len(own)-1:] // parts of a card share the others, each has a right of its own
	}
	return slices.ContainsFunc(own, func(n string) bool { return slices.Contains(x.Nodes, n) })
}

// Container is one of a backend's containers.
type Container struct {
	Workload string
	Devices  []string // from Label
	Nodes    []string // NodesIn, if it has Devices
}

// NodesIn are the devices that core/gpu gave a container, by their usual paths,
// read from the spec it was made with (OCI, as JSON).
func NodesIn(spec []byte) ([]string, error) {
	var s struct {
		Mounts []specs.Mount
		Linux  struct{ Devices []specs.LinuxDevice }
	}
	err := json.Unmarshal(spec, &s)
	var out []string
	for _, d := range s.Linux.Devices {
		out = append(out, d.Path)
	}
	for _, m := range s.Mounts {
		if strings.HasPrefix(m.Source, nodesDir+"/") {
			out = append(out, m.Destination)
		}
	}
	return out, err
}

type claims struct {
	dir   string // claimsDir
	proc  string // /proc
	trust func(string) error
	grace time.Duration // how long a start may go on after its process ended
}

// update gives change the claims and writes down what it returns. Nobody else
// reads or writes them meanwhile.
func (c *claims) update(ctx context.Context, wait time.Duration, change func([]claim) ([]claim, error)) error {
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return fmt.Errorf("the list of GPUs in use cannot be kept in %s: %w", c.dir, err)
	}
	if err := c.trust(c.dir); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	unlock, err := lock(ctx, filepath.Join(c.dir, "lock"))
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("another start holds the list of GPUs in use (%s) for longer than %s. Try again", c.dir, wait)
	}
	if err != nil {
		return fmt.Errorf("the list of GPUs in use (%s) cannot be locked: %w", c.dir, err)
	}
	defer unlock()
	name := filepath.Join(c.dir, "claims.json")
	var all []claim
	data, err := os.ReadFile(name)
	if err == nil {
		err = json.Unmarshal(data, &all)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return &Problem{What: "the list of GPUs in use cannot be read: " + err.Error(),
			Fix: "Remove it. Each backend writes it again from its own containers, so test the connection of each one that gives GPUs after that", Command: "sudo rm " + name}
	}
	if all, err = change(all); err != nil {
		return err
	}
	out, err := json.Marshal(all)
	if err != nil || string(out) == string(data) {
		return err
	}
	if err := os.WriteFile(name+".tmp", out, 0o600); err != nil {
		return fmt.Errorf("the list of GPUs in use cannot be written: %w", err)
	}
	return os.Rename(name+".tmp", name)
}

// live leaves out the claims of containers without a process.
func (c *claims) live(all []claim) ([]claim, error) {
	if len(all) == 0 {
		return all, nil
	}
	running, err := cgroupNames(c.proc)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(x claim) bool {
		if running[x.Container] {
			return false
		}
		return !x.Starting || began(c.proc, x.PID) != x.Began && time.Since(time.UnixMilli(x.Since)) > c.grace
	}), nil
}

// mine replaces what the list says about a backend's containers by what the
// backend knows: the labels on them, and which it is starting. A claim whose
// container is gone stays as long as live finds a process of it.
func (c *claims) mine(all []claim, backend string, own map[string]Container, starting func(container string) bool) []claim {
	pid := os.Getpid()
	me := began(c.proc, pid)
	for i := range all {
		if x := &all[i]; x.Backend == backend && x.PID == pid && x.Began == me && !starting(x.Container) {
			x.Starting = false // its end could not be written down
		}
	}
	all = slices.DeleteFunc(all, func(x claim) bool {
		_, exists := own[x.Container]
		return x.Backend == backend && !x.Starting && exists
	})
	for name, o := range own {
		listed := slices.ContainsFunc(all, func(x claim) bool { return x.Backend == backend && x.Container == name })
		if len(o.Devices) > 0 && !listed {
			all = append(all, claim{Backend: backend, Container: name, Workload: o.Workload, GPUs: o.Devices, Nodes: o.Nodes})
		}
	}
	slices.SortFunc(all, func(a, b claim) int {
		return strings.Compare(a.Backend+"\x00"+a.Container, b.Backend+"\x00"+b.Container)
	})
	return all
}

// cgroupNames are the names of all cgroups with a process in them: every part
// of every path, since a container may have more cgroups below its own.
func cgroupNames(proc string) (map[string]bool, error) {
	list, err := os.ReadDir(proc)
	if err != nil {
		return nil, fmt.Errorf("the processes of this machine cannot be read, so nobody knows which GPUs are in use: %w", err)
	}
	out := map[string]bool{}
	for _, e := range list {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join(proc, e.Name(), "cgroup"))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			continue // it ended
		}
		if err != nil {
			return nil, fmt.Errorf("the cgroup of process %s cannot be read, so nobody knows which GPUs are in use: %w", e.Name(), err)
		}
		addCgroups(out, string(data))
	}
	return out, nil
}

func addCgroups(out map[string]bool, file string) {
	for line := range strings.Lines(file) { // "0::/kild/k-web", in the old hierarchy "4:memory:/kild/k-web"
		f := strings.SplitN(strings.TrimSpace(line), ":", 3)
		if len(f) < 3 {
			continue
		}
		for name := range strings.SplitSeq(f[2], "/") {
			out[name] = true
		}
	}
}

// began is when a process started, in the kernel's own count; "" when there is none.
func began(proc string, pid int) string {
	data, err := os.ReadFile(filepath.Join(proc, strconv.Itoa(pid), "stat"))
	if err != nil {
		return ""
	}
	// "4711 (a name (with anything)) S …": the start time is the 22nd field, the 20th after the name.
	f := strings.Fields(string(data[strings.LastIndexByte(string(data), ')')+1:]))
	if len(f) < 20 {
		return ""
	}
	return f[19]
}
