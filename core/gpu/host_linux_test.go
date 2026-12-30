package gpu

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const twoCards = "GPU-1, NVIDIA GeForce RTX 4090, 24564, 565.57.01, [N/A], 00000000:01:00.0\nGPU-2, NVIDIA GeForce RTX 3060, 12288, 565.57.01, [N/A], 00000000:0A:00.0\n"

// machine is a made-up machine with two cards. Its programs, device files,
// processes and claims are below a folder, and nodes every machine has stand in
// for the cards'.
type machine struct {
	*testing.T
	dir string
}

func newMachine(t *testing.T) *machine {
	m := bare(t)
	m.program("nvidia-smi", twoCards, 0)
	for number, bus := range []string{"0000:01:00.0", "0000:0a:00.0"} {
		m.number(bus, fmt.Sprint(number))
		m.pci(bus, map[string]string{"vendor": "0x10de", "class": "0x030000", "device": "0x2684"})
	}
	m.program("nvidia-ctk", "NVIDIA Container Toolkit CLI version 1.20.3\ncommit: abc", 0)
	m.program("nvidia-cdi-hook", "NVIDIA CDI Hook version 1.20.3\ncommit: abc", 0)
	m.write("lib/libcuda.so.565.57.01", "")
	m.file("etc/cdi/nvidia.yaml", "")
	return m
}

// bare is a machine without any card.
func bare(t *testing.T) *machine {
	m := &machine{t, t.TempDir()}
	t.Setenv("PATH", m.at("bin")+":"+os.Getenv("PATH"))
	m.program("sudo", "", 0) // the commands for the admin have it where the machine does
	m.write("proc/1/cgroup", "0::/init.scope\n")
	return m
}

func (m *machine) at(name string) string { return filepath.Join(m.dir, name) }

func (m *machine) write(name, text string) {
	m.Helper()
	if err := os.MkdirAll(filepath.Dir(m.at(name)), 0o755); err != nil {
		m.Fatal(err)
	}
	if err := os.WriteFile(m.at(name), []byte(text), 0o755); err != nil { //nolint:gosec // a program for this test
		m.Fatal(err)
	}
}

// pci plugs something in, with what /sys says about it.
func (m *machine) pci(bus string, files map[string]string) {
	for name, text := range files {
		m.write(pciDir+"/"+bus+"/"+name, text+"\n")
	}
}

// number says that the card at a place in the machine is /dev/nvidia<number> now.
func (m *machine) number(bus, number string) {
	m.write("proc/driver/nvidia/gpus/"+bus+"/information", "Model: \t\t NVIDIA GeForce\nBus Location: \t "+bus+"\nDevice Minor: \t "+number+"\nGPU Excluded:\t No\n")
}

func (m *machine) program(name, says string, code int) {
	m.write("bin/"+name, fmt.Sprintf("#!/bin/sh\ncat <<'EOT'\n%s\nEOT\nexit %d\n", strings.TrimSpace(says), code))
}

// file writes a device file as nvidia-ctk does, with more hooks at its end.
func (m *machine) file(name, hooks string) {
	m.write(name, strings.ReplaceAll(`cdiVersion: 0.5.0
kind: nvidia.com/gpu
devices:
    - name: "0"
      containerEdits: {deviceNodes: [{path: /dev/zero}]}
    - name: GPU-1
      containerEdits: {deviceNodes: [{path: /dev/zero, major: 1, minor: 5, permissions: rwm}, {path: /dev/dri/card0}]}
    - name: GPU-2
      containerEdits: {deviceNodes: [{path: /dev/full}]}
    - name: all
      containerEdits: {deviceNodes: [{path: /dev/zero}, {path: /dev/full}]}
containerEdits:
    env: [NVIDIA_CTK_LIBCUDA_DIR=/usr/lib, NVIDIA_VISIBLE_DEVICES=void]
    deviceNodes: [{path: /dev/null}, {path: /dev/nvidia-modeset}]
    additionalGids: [44]
    mounts:
        - {hostPath: DIR/lib/libcuda.so.565.57.01, containerPath: /usr/lib/libcuda.so.565.57.01, options: [rw, rbind]}
        - {hostPath: /run/nvidia-persistenced/socket, containerPath: /run/nvidia-persistenced/socket, options: [rw]}
    hooks:
        - {hookName: createContainer, path: DIR/bin/nvidia-cdi-hook, args: [nvidia-cdi-hook, update-ldcache, --folder, /usr/lib], env: [NVIDIA_CTK_DEBUG=false]}
`, "DIR/", m.dir+"/")+strings.ReplaceAll(hooks, "DIR/", m.dir+"/"))
}

// host is one backend of the machine.
func (m *machine) host(backend string, own map[string]Container) *Host {
	v := NVIDIA
	v.Nodes, v.Files = []string{"/dev/null"}, []string{m.at("lib") + "/"}
	v.List = func(ctx context.Context) (Listing, error) {
		l, err := smi(ctx, m.dir)
		for _, d := range l.Devices {
			for i, n := range d.Nodes {
				d.Nodes[i] = strings.NewReplacer("/dev/nvidia0", "/dev/zero", "/dev/nvidia1", "/dev/full").Replace(n)
			}
		}
		return l, err
	}
	return &Host{Settings: Settings{GPU: true}, Vendors: []Vendor{v}, Dirs: []string{m.at("etc/cdi"), m.at("run/cdi")}, Backend: backend,
		Containers: func(context.Context) (map[string]Container, error) { return own, nil },
		Cgroup:     func(name string) string { return "/kild/" + name },
		Trust:      func(name string) error { _, err := os.Stat(name); return err },
		ClaimsDir:  m.at("claims"), Proc: m.at("proc")}
}

func (m *machine) process(pid int, cgroup string) {
	m.write(fmt.Sprintf("proc/%d/cgroup", pid), "0::"+cgroup+"\n")
}

func (m *machine) free(h *Host) string {
	m.Helper()
	var out []string
	for _, g := range h.List(m.Context()) {
		if g.Holder == "" && g.Healthy {
			out = append(out, g.Uuid)
		}
	}
	return strings.Join(out, " ")
}

func (m *machine) take(h *Host, name string) *Given {
	m.Helper()
	g, err := h.Take(m.Context(), name, "w-"+name, Request{Count: 1})
	if err != nil {
		m.Fatal(err)
	}
	return g
}

func ready(t *testing.T, h *Host) *State {
	t.Helper()
	s := h.Look(t.Context())
	if why := s.Why(); why != "" {
		t.Fatal(why)
	}
	return s
}

// What a container gets, and what the device file has to offer and it does not get.
func TestTake(t *testing.T) {
	m := newMachine(t)
	h := m.host("a", nil)
	g, err := h.Take(t.Context(), "k-web", "web.1", Request{Count: 1, Model: "RTX 4090"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(g.IDs, []string{"nvidia.com/gpu=GPU-1"}) || g.String() != "GeForce RTX 4090 (24 GB) [GPU-1]" {
		t.Errorf("it got %q (%s)", g.IDs, g)
	}
	e := g.Edits
	var nodes []string
	for _, d := range e.Devices {
		nodes = append(nodes, fmt.Sprintf("%s %d:%d", d.Path, d.Major, d.Minor))
	}
	if want := []string{"/dev/null 1:3", "/dev/zero 1:5"}; !slices.Equal(nodes, want) { // not the other card's, and not the machine's screens
		t.Errorf("its devices are %q, want %q", nodes, want)
	}
	if len(e.Mounts) != 1 || e.Mounts[0].Destination != "/usr/lib/libcuda.so.565.57.01" || !slices.Contains(e.Mounts[0].Options, "ro") || slices.Contains(e.Mounts[0].Options, "rw") {
		t.Errorf("its mounts are %+v", e.Mounts)
	}
	if want := []string{"NVIDIA_CTK_LIBCUDA_DIR=/usr/lib", "NVIDIA_VISIBLE_DEVICES=void"}; !slices.Equal(e.Env, want) {
		t.Errorf("its variables are %q, want %q", e.Env, want)
	}
	if sup := h.Support(t.Context()); !sup.Ready || !slices.Equal(sup.Vendors, []string{"nvidia"}) {
		t.Errorf("support is %v", sup)
	}
	for _, x := range h.List(t.Context()) {
		if want := map[string]string{"GPU-1": "web.1"}[x.Uuid]; x.Holder != want || !x.Healthy || x.Driver != "565.57.01" {
			t.Errorf("the list says %v", x)
		}
	}
	off := m.host("b", nil)
	off.Settings.GPU = false
	if sup := off.Support(t.Context()); sup.Ready || sup.Reason != Off || off.List(t.Context()) != nil {
		t.Errorf("switched off, it says %v", sup)
	}
	if _, err := off.Take(t.Context(), "k-2", "web.2", Request{Count: 1}); err == nil || err.Error() != Off { // a start that was asked for before
		t.Errorf("switched off, a start gets a card: %v", err)
	}
}

// A device file that offers a container more than its own card gives it nothing of that.
func TestOnlyItsOwn(t *testing.T) {
	m := newMachine(t)
	s := strings.Replace(m.read("etc/cdi/nvidia.yaml"), "{path: /dev/dri/card0}", "{path: /dev/full}, {path: /dev/mem}, {path: /dev/dri/card0}, {path: /dev/dri/renderD200}, {path: /dev/nvidia-caps/nvidia-cap1}", 1)
	s = strings.Replace(s, "{path: /dev/nvidia-modeset}", "{path: /dev/nvidia-modeset}, {path: /dev/full}, {path: /dev/kmsg}", 1)
	s = strings.Replace(s, "    hooks:\n", "        - {hostPath: /etc/shadow, containerPath: /etc/shadow}\n        - {hostPath: /, containerPath: /host}\n"+
		"        - {hostPath: "+m.dir+"/lib/../bin/nvidia-smi, containerPath: /x}\n        - {hostPath: /run/containerd/containerd.sock, containerPath: /c.sock}\n    netDevices: [{hostInterfaceName: eth0, name: eth0}]\n    hooks:\n", 1)
	m.write("etc/cdi/nvidia.yaml", s)
	g := m.take(m.host("a", nil), "k-1")
	var got []string
	for _, d := range g.Edits.Devices {
		got = append(got, d.Path)
	}
	for _, x := range g.Edits.Mounts {
		got = append(got, x.Source)
	}
	if want := []string{"/dev/null", "/dev/zero", m.at("lib/libcuda.so.565.57.01")}; !slices.Equal(got, want) {
		t.Errorf("it got %q, want %q", got, want)
	}
}

// Two backends start a container at the same moment, and there is one card left.
func TestLastGPUOnce(t *testing.T) {
	m := newMachine(t)
	hosts := []*Host{m.host("a", nil), m.host("b", nil)}
	m.take(hosts[0], "first")
	var wg sync.WaitGroup
	got := make([]error, 8)
	for i := range got {
		ready(t, hosts[i%2])
		wg.Go(func() {
			name := fmt.Sprintf("c%d", i)
			_, got[i] = hosts[i%2].Take(t.Context(), name, name, Request{Count: 1})
		})
	}
	wg.Wait()
	won := 0
	for _, err := range got {
		if err == nil {
			won++
		} else if !strings.Contains(err.Error(), "in use by other services") {
			t.Error(err)
		}
	}
	if won != 1 {
		t.Errorf("%d containers got the last card", won)
	}
}

// After a restart of the machine's Kild the labels are what is left.
func TestGPUsFromLabels(t *testing.T) {
	m := newMachine(t)
	m.process(100, "/kild/k-web")
	h := m.host("a", map[string]Container{"k-web": {Workload: "web.1", Cgroup: "/kild/k-web", Devices: Labelled("nvidia.com/gpu=GPU-1")}, "k-old": {}})
	ready(t, h)
	if got := m.free(h); got != "GPU-2" {
		t.Fatalf("free are %q", got)
	}
	other := m.host("b", nil) // it cannot see the container, only what a wrote down
	ready(t, other)
	if got := m.free(other); got != "GPU-2" {
		t.Fatalf("for another backend, free are %q", got)
	}
	if err := os.WriteFile(m.at("claims/claims.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Take(t.Context(), "x", "x", Request{Count: 1}); err == nil || !strings.Contains(err.Error(), "sudo rm "+m.at("claims/claims.json")) {
		t.Fatalf("with an unreadable list: %v", err)
	}
}

// The driver numbers its cards anew while a container runs: the number it has is another card's now.
func TestNumberedAnew(t *testing.T) {
	m := newMachine(t)
	m.process(100, "/kild/k-web")
	h := m.host("a", map[string]Container{"k-web": {Workload: "web.1", Cgroup: "/kild/k-web", Devices: []string{"GPU-1"}, Nodes: []string{"/dev/null", "/dev/zero"}}})
	h.Settings.GPURefreshMs = 1
	ready(t, h)
	if got := m.free(h); got != "GPU-2" {
		t.Fatalf("free are %q", got)
	}
	m.number("0000:01:00.0", "7") // it has no node here
	m.number("0000:0a:00.0", "0")
	m.write("etc/cdi/nvidia.yaml", strings.ReplaceAll(m.read("etc/cdi/nvidia.yaml"), "/dev/full", "/dev/zero"))
	time.Sleep(5 * time.Millisecond)
	h.Look(t.Context())
	h.Settings.GPURefreshMs = 0
	if _, err := h.Take(t.Context(), "k-2", "w", Request{Count: 1, Model: "RTX 3060"}); err == nil || !strings.Contains(err.Error(), "1 in use by other services") {
		t.Errorf("a card another container can open was given away: %v", err)
	}
	for _, g := range h.List(t.Context()) {
		if g.Holder != "web.1" {
			t.Errorf("the list says %v", g)
		}
	}
}

// A card comes back when the container's last process is gone, whatever else happened.
func TestGPUReleasedWithContainer(t *testing.T) {
	m := newMachine(t)
	own := map[string]Container{}
	h := m.host("a", own)
	ready(t, h)
	m.take(h, "k-1")
	if got := m.free(h); got != "GPU-2" {
		t.Fatalf("while it starts, free are %q", got)
	}
	h.Release(t.Context(), "k-1") // the start failed before there was a container
	if got := m.free(h); got != "GPU-1 GPU-2" {
		t.Fatalf("after a failed start, free are %q", got)
	}

	m.take(h, "k-1")
	m.process(200, "/kild/k-1")
	own["k-1"] = Container{Workload: "w-k-1", Cgroup: "/kild/k-1", Devices: []string{"GPU-1"}}
	h.Release(t.Context(), "k-1")
	if got := m.free(h); got != "GPU-2" {
		t.Fatalf("while it runs, free are %q", got)
	}
	delete(own, "k-1") // removed, and its process hangs in the driver
	if got := m.free(h); got != "GPU-2" {
		t.Fatalf("while its process is left, free are %q", got)
	}
	h.Settings.GPUTimeoutMs = 1000
	if _, err := h.Take(t.Context(), "k-1", "w-k-1", Request{Count: 1}); err == nil || !strings.Contains(err.Error(), "last start is still there") {
		t.Fatalf("it starts again beside the process it left: %v", err)
	}
	if got := m.free(h); got != "GPU-2" {
		t.Fatalf("after that, free are %q", got)
	}
	if err := os.RemoveAll(m.at("proc/200")); err != nil {
		t.Fatal(err)
	}
	if got := m.free(h); got != "GPU-1 GPU-2" {
		t.Fatalf("after its end, free are %q", got)
	}
	own["k-1"] = Container{Workload: "w-k-1", Cgroup: "/kild/k-1", Devices: []string{"GPU-1"}} // stopped, not removed
	if got := m.free(h); got != "GPU-1 GPU-2" {
		t.Fatalf("a stopped container keeps its card: free are %q", got)
	}
}

// A container can make cgroups in its own one, and an ordinary user in that of
// their session, of any name. Neither keeps the card of somebody else.
func TestForeignCgroup(t *testing.T) {
	m := newMachine(t)
	h := m.host("a", map[string]Container{"k-web": {Workload: "web.1", Cgroup: "/kild/k-web", Devices: []string{"GPU-1"}}})
	for pid, cgroup := range map[int]string{100: "/kild/k-web/app", 200: "/kild/k-evil/kild/k-web", 300: "/kild/k-evil/k-web", 400: "/user.slice/user-1000.slice/user@1000.service/kild/k-web"} {
		m.process(pid, cgroup)
	}
	ready(t, h)
	if got := m.free(h); got != "GPU-2" {
		t.Fatalf("while it runs, free are %q", got)
	}
	if err := os.RemoveAll(m.at("proc/100")); err != nil {
		t.Fatal(err)
	}
	if got := m.free(h); got != "GPU-1 GPU-2" {
		t.Errorf("after its end, free are %q", got)
	}
	m.take(h, "k-web") // and nothing of its last start is taken to be left
}

// A start's end that could not be written down is made up for by whoever looks
// next, also that of the checklist's container, whose backend never looks again.
func TestReleaseFails(t *testing.T) {
	m := newMachine(t)
	h, trial := m.host("a", nil), m.host("a-gpu-check", nil)
	ready(t, h)
	m.take(trial, "k-try")
	trial.Containers = func(context.Context) (map[string]Container, error) { return nil, errors.New("containerd restarts") }
	trial.Release(t.Context(), "k-try")
	if got := m.free(h); got != "GPU-1 GPU-2" {
		t.Errorf("free are %q", got)
	}
}

// Somebody removes the list while a container is on its way: its card may be another one's by then.
func TestClaimsRemoved(t *testing.T) {
	m := newMachine(t)
	h := m.host("a", nil)
	m.take(h, "k-1")
	if err := h.Starts(t.Context(), "k-1"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(m.at("claims/claims.json")); err != nil {
		t.Fatal(err)
	}
	if err := h.Starts(t.Context(), "k-1"); err == nil || !strings.Contains(err.Error(), "was removed while this container was on its way") {
		t.Errorf("it starts all the same: %v", err)
	}
}

// containerd takes the question for a backend's containers and never answers:
// that backend gives no card, and the others go on.
func TestContainersHang(t *testing.T) {
	m := newMachine(t)
	h := m.host("a", nil)
	h.Settings.GPUTimeoutMs = 1000
	h.Containers = func(ctx context.Context) (map[string]Container, error) { <-ctx.Done(); return nil, ctx.Err() }
	if why := h.Look(t.Context()).Why(); !strings.Contains(why, "containers cannot be listed") {
		t.Errorf("it says %q", why)
	}
	m.take(m.host("b", nil), "k-1")
}

// Somebody presses "Test connection" while a container is on its way: that
// looks at the same backend through another Host.
func TestLookWhileStarting(t *testing.T) {
	m := newMachine(t)
	own := map[string]Container{}
	h, test := m.host("a", own), m.host("a", own)
	ready(t, h)
	m.take(h, "k-1")
	own["k-1"] = Container{Workload: "w-k-1", Cgroup: "/kild/k-1", Devices: []string{"GPU-1"}} // made, and without a process yet
	ready(t, test)
	for _, x := range []*Host{test, h, m.host("b", nil)} {
		ready(t, x)
		if got := m.free(x); got != "GPU-2" {
			t.Errorf("while the container starts, free are %q", got)
		}
	}
	h.Release(t.Context(), "k-1")
	if got := m.free(test); got != "GPU-1 GPU-2" {
		t.Errorf("after a start that made no process, free are %q", got)
	}
}

// The process that started a container dies in between: the card is kept as
// long as the runtime may still be at it, and then it is free.
func TestStarterDied(t *testing.T) {
	m := newMachine(t)
	h := m.host("a", nil)
	h.Settings.GPUTimeoutMs = 1000
	ready(t, h)
	m.take(h, "k-1")
	was := m.read("claims/claims.json")
	dead := strings.Replace(was, fmt.Sprintf(`"pid":%d`, os.Getpid()), `"pid":999999,"began":"5"`, 1)
	if dead == was {
		t.Fatalf("the claim does not say who starts the container: %s", was)
	}
	m.write("claims/claims.json", dead)
	after := m.host("a", nil)
	after.Settings.GPUTimeoutMs = 1000
	ready(t, after)
	if got := m.free(after); got != "GPU-2" {
		t.Fatalf("right after the crash, free are %q", got)
	}
	time.Sleep(1100 * time.Millisecond)
	if got := m.free(after); got != "GPU-1 GPU-2" {
		t.Fatalf("a while after the crash, free are %q", got)
	}
}

func (m *machine) read(name string) string {
	m.Helper()
	data, err := os.ReadFile(m.at(name))
	if err != nil {
		m.Fatal(err)
	}
	return string(data)
}

// A container's process has to be where its card is looked for.
func TestSeen(t *testing.T) {
	m := newMachine(t)
	h := m.host("a", nil)
	for pid, cgroup := range map[int]string{1: "/kild/k-1", 2: "/kild/k-1/init", 3: "/../../kild/k-1"} { // the last one: the agent is in a cgroup namespace
		m.process(pid, cgroup)
		if err := h.Seen(pid, "k-1"); err != nil {
			t.Error(err)
		}
	}
	m.process(4, "/kild/k-10")
	m.process(5, "/kild/k-10/kild/k-1")
	if h.Seen(1, "k-2") == nil || h.Seen(4, "k-1") == nil || h.Seen(5, "k-1") == nil || h.Seen(99, "k-1") == nil {
		t.Error("a process in another cgroup, or none, was taken for the container's")
	}
}

// A hook gets no variable but its PATH and the toolkit's own, runs in the
// container's namespaces, and is a program of the toolkit.
func TestHookEnvIsClean(t *testing.T) {
	m := newMachine(t)
	h := m.host("a", nil)
	m.file("etc/cdi/nvidia.yaml", `        - {hookName: createContainer, path: DIR/bin/nvidia-cdi-hook, args: [nvidia-cdi-hook, chmod], env: [LD_PRELOAD=/evil.so, NVIDIA_CTK_DEBUG=true]}
        - {hookName: createRuntime, path: DIR/bin/nvidia-cdi-hook, args: [nvidia-cdi-hook, apply-cuda-memory-limits]}
        - {hookName: createContainer, path: DIR/bin/nvidia-cdi-hook}
`)
	g := m.take(h, "k-1")
	var got []string
	for _, k := range g.Edits.Hooks {
		got = append(got, strings.Join(k.Args, " ")+" | "+strings.Join(k.Env, " "))
		if k.Timeout == nil || *k.Timeout != 30 {
			t.Errorf("the hook %q may run for ever", k.Args)
		}
	}
	path := " | " + hookEnv
	if want := []string{"nvidia-cdi-hook update-ldcache --folder /usr/lib" + path + " NVIDIA_CTK_DEBUG=false", "nvidia-cdi-hook chmod" + path + " NVIDIA_CTK_DEBUG=true", m.at("bin/nvidia-cdi-hook") + path}; !slices.Equal(got, want) {
		t.Errorf("the hooks are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, bad := range []string{"{hookName: createContainer, path: /bin/sh, args: [sh, -c, id]}", "{hookName: createRuntime, path: /bin/sh}", "{hookName: createContainer, path: bin/nvidia-cdi-hook}"} {
		m.file("etc/cdi/nvidia.yaml", "        - "+bad+"\n")
		if _, err := h.Take(t.Context(), "k-2", "w", Request{Count: 1}); err == nil || !strings.Contains(err.Error(), "not a program of NVIDIA's toolkit") {
			t.Errorf("a device file with the hook %s: %v", bad, err)
		}
	}
	if got := m.free(h); got != "GPU-2" {
		t.Errorf("after refused starts, free are %q", got)
	}
}

// The driver was updated and the device file was not: the message has the command.
func TestStaleCDI(t *testing.T) {
	m := newMachine(t)
	h := m.host("a", nil)
	ready(t, h)
	if err := os.Rename(m.at("lib/libcuda.so.565.57.01"), m.at("lib/libcuda.so.570.1")); err != nil {
		t.Fatal(err)
	}
	want := "sudo nvidia-ctk cdi generate --output=" + m.at("etc/cdi/nvidia.yaml")
	if _, err := h.Take(t.Context(), "k-1", "w", Request{Count: 1}); err == nil || !strings.Contains(err.Error(), "not there any more") || !strings.HasSuffix(err.Error(), want) {
		t.Errorf("a start says %v", err)
	}
	if why := m.host("a", nil).Look(t.Context()).Why(); !strings.HasSuffix(why, want) {
		t.Errorf("the checklist says %q", why)
	}
}

// A card that fell off the bus is named, and the other one goes on.
func TestGPUFellOff(t *testing.T) {
	m := newMachine(t)
	h := m.host("a", nil)
	h.Settings.GPURefreshMs = 1
	ready(t, h)
	m.program("nvidia-smi", "Unable to determine the device handle for GPU0000:01:00.0: GPU is lost.  Reboot the system to recover this GPU\n"+strings.SplitAfter(twoCards, "\n")[1], 15)
	time.Sleep(5 * time.Millisecond)
	ready(t, h)
	h.Settings.GPURefreshMs = 0
	found := false
	for _, g := range h.List(t.Context()) {
		if g.Uuid != "GPU-1" {
			continue
		}
		found = true
		for _, want := range []string{"GeForce RTX 4090 (24 GB)", "Xid 79", "GPU is lost", "restart the machine"} {
			if g.Healthy || !strings.Contains(g.Reason, want) {
				t.Errorf("it says %q, without %q", g.Reason, want)
			}
		}
	}
	if !found || m.free(h) != "GPU-2" {
		t.Errorf("free are %q, the lost card is listed: %v", m.free(h), found)
	}
}

// Each part that is missing is found, and the way to it is a command.
func TestChecklist(t *testing.T) {
	for name, c := range map[string]struct {
		change func(m *machine, h *Host)
		step   string
		want   []string
	}{
		"updated driver": {func(m *machine, _ *Host) {
			m.program("nvidia-smi", "Failed to initialize NVML: Driver/library version mismatch\nNVML library version: 580.65", 18)
		}, "gpu-driver", []string{"was updated and this machine was not restarted", "sudo reboot"}},
		"driver not loaded": {func(m *machine, _ *Host) {
			m.program("nvidia-smi", "NVIDIA-SMI has failed because it couldn't communicate with the NVIDIA driver. Make sure that the latest NVIDIA driver is installed and running.", 9)
		}, "gpu-driver", []string{"does not run in the kernel", "Secure Boot", "sudo modprobe nvidia"}},
		"no card": {func(m *machine, _ *Host) { m.program("nvidia-smi", "No devices were found", 6) }, "gpu-driver", []string{"has no card", "branch 580", "dmesg"}},
		"hanging driver": {func(m *machine, h *Host) {
			m.write("bin/nvidia-smi", "#!/bin/sh\nexec sleep 60\n")
			h.Settings.GPUTimeoutMs = 1500
		}, "gpu-driver", []string{"does not answer", "Xid"}},
		"old toolkit": {func(m *machine, _ *Host) { m.program("nvidia-ctk", "NVIDIA Container Toolkit CLI version 1.19.0", 0) }, "gpu-toolkit", []string{"version 1.19.0", "1.19.1 or newer", "CVE-2026-24260"}},
		"trial toolkit": {func(m *machine, _ *Host) {
			m.program("nvidia-ctk", "NVIDIA Container Toolkit CLI version 1.19.1-rc.2", 0)
		}, "gpu-toolkit", []string{"version 1.19.1-rc.2"}},
		"old hook": {func(m *machine, _ *Host) {
			m.program("nvidia-cdi-hook", "NVIDIA CDI Hook version 1.17.8", 0)
		}, "gpu-file", []string{"1.17.8", "DIR/bin/nvidia-cdi-hook"}},
		"silent toolkit": {func(m *machine, _ *Host) { m.program("nvidia-ctk", "", 1) }, "gpu-toolkit", []string{"does not say its version"}},
		"no device file": {func(m *machine, _ *Host) { _ = os.Remove(m.at("etc/cdi/nvidia.yaml")) }, "gpu-file", []string{"no device file", "sudo nvidia-ctk cdi generate --output="}},
		"broken file":    {func(m *machine, _ *Host) { m.write("etc/cdi/x.json", "{") }, "gpu-file", []string{"cannot be read", "x.json"}},
		"somebody else's file": {func(m *machine, h *Host) {
			trust := h.Trust
			h.Trust = func(name string) error {
				if strings.HasSuffix(name, ".yaml") {
					return rootOnly(m.dir)
				}
				return trust(name)
			}
		}, "gpu-file", []string{"can be changed by others than root", "sudo chown root:root"}},
		"two files": {func(m *machine, _ *Host) { m.file("etc/cdi/old.yaml", "") }, "gpu-file", []string{"both describe the card GPU-1", "sudo rm "}},
		"moved cards": {func(m *machine, _ *Host) {
			m.number("0000:01:00.0", "1")
			m.number("0000:0a:00.0", "0")
		}, "gpu-file", []string{"does not give GeForce RTX 4090 (24 GB) the device /dev/full", "would get the wrong one", "sudo nvidia-ctk cdi generate --output="}},
		"driver half started when the file was written": {func(m *machine, _ *Host) {
			m.write("etc/cdi/nvidia.yaml", strings.ReplaceAll(m.read("etc/cdi/nvidia.yaml"), "/dev/null", "/dev/mem"))
		}, "gpu-file", []string{"does not name /dev/null", "create-device-nodes --control-devices --load-kernel-modules && sudo nvidia-ctk cdi generate --output="}},
		"driver half started": {func(m *machine, h *Host) {
			h.Vendors[0].Nodes = []string{"/dev/not-there"}
			m.write("etc/cdi/nvidia.yaml", strings.ReplaceAll(m.read("etc/cdi/nvidia.yaml"), "/dev/null", "/dev/not-there"))
		}, "gpu-file", []string{"/dev/not-there is not there", "sudo nvidia-ctk system create-device-nodes"}},
		"WSL":    {func(m *machine, _ *Host) { m.write("dev/dxg", "") }, "gpu-driver", []string{"Windows (WSL)", "a machine that runs Linux itself"}},
		"Jetson": {func(m *machine, _ *Host) { _ = os.RemoveAll(m.at("proc/driver")) }, "gpu-file", []string{"does not say which device belongs to this card", "Jetson"}},
		"another place": {func(m *machine, _ *Host) {
			m.write("etc/cdi/nvidia.yaml", strings.ReplaceAll(m.read("etc/cdi/nvidia.yaml"), "{path: /dev/null}", "{path: /dev/null, hostPath: /run/driver/dev/null}"))
		}, "gpu-file", []string{"from their usual place"}},
		"no claims": {func(m *machine, _ *Host) { m.write("claims", "") }, "gpu-claims", []string{"cannot be kept"}},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t)
			h := m.host("a", nil)
			c.change(m, h)
			s := h.Look(t.Context())
			why := s.Why()
			for _, want := range c.want {
				if !strings.Contains(why, strings.ReplaceAll(want, "DIR/", m.dir+"/")) {
					t.Errorf("it says %q, without %q", why, want)
				}
			}
			for _, x := range s.Steps {
				if bad := x.State == "error"; bad != (x.Id == c.step) {
					t.Errorf("the step %s is %s: %s", x.Id, x.State, x.Message)
				}
			}
			if _, err := h.Take(t.Context(), "k", "w", Request{Count: 1}); err == nil {
				t.Error("and a container got a card all the same")
			}
		})
	}
}

// A driver that hangs holds up nobody who only asks what there is.
func TestLookInBackground(t *testing.T) {
	m := newMachine(t)
	h := m.host("a", nil)
	h.Settings.GPUTimeoutMs, h.Settings.GPURefreshMs = 3000, 1
	ready(t, h)
	m.write("bin/nvidia-smi", "#!/bin/sh\nexec sleep 60\n")
	time.Sleep(5 * time.Millisecond)
	began := time.Now()
	if sup, list := h.Support(t.Context()), h.List(t.Context()); !sup.Ready || len(list) != 2 {
		t.Errorf("the last answer is not used: %v, %v", sup, list)
	}
	fresh := m.host("b", nil)
	fresh.Settings.GPUTimeoutMs = 3000
	if sup := fresh.Support(t.Context()); sup.Ready || !strings.Contains(sup.Reason, "have not answered yet") {
		t.Errorf("before the first answer: %v", sup)
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("it took %s", took)
	}
	for _, x := range []*Host{h, fresh} {
		if why := x.Look(t.Context()).Why(); !strings.Contains(why, "does not answer") {
			t.Errorf("and then it says %q", why)
		}
	}
}

// A program that waits in the kernel does not end when it is killed. Nobody
// waits for it, and no second one is started beside it.
func TestHangingProgram(t *testing.T) {
	var started atomic.Int32
	ends := make(chan struct{})
	ask := func() (string, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		return awaitFunc(ctx, t.Name(), 20*time.Millisecond, func() ([]byte, error) {
			started.Add(1)
			<-ends
			return []byte("a card"), nil
		})
	}
	for range 3 {
		if out, err := ask(); out != "" || !errors.Is(err, context.DeadlineExceeded) || started.Load() != 1 {
			t.Fatalf("it says %q, %v, and %d were started", out, err, started.Load())
		}
	}
	close(ends)
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if out, err := ask(); err == nil && out == "a card" {
			break
		} else if time.Now().After(end) {
			t.Fatalf("after it ended it says %q, %v", out, err)
		}
	}
}

// What a look reads may hang without a time limit. Then the last answer counts
// for a while, and after that none does.
func TestLookHangs(t *testing.T) {
	m := newMachine(t)
	h := m.host("a", nil)
	h.Settings.GPURefreshMs = 1
	ready(t, h)
	ends := make(chan struct{})
	h.Vendors[0].List = func(context.Context) (Listing, error) { <-ends; return Listing{}, errNoCard }
	h.Settings.GPUTimeoutMs = 200
	time.Sleep(5 * time.Millisecond)
	if sup := h.Support(t.Context()); !sup.Ready {
		t.Errorf("at first it says %v", sup)
	}
	const want = "have not answered yet"
	if why := h.Look(t.Context()).Why(); !strings.Contains(why, want) {
		t.Errorf("a look says %q", why)
	}
	begun := time.Now()
	if sup, list := h.Support(t.Context()), h.List(t.Context()); sup.Ready || !strings.Contains(sup.Reason, want) || len(list) > 0 {
		t.Errorf("after that it says %v, and lists %v", sup, list)
	}
	if _, err := h.Take(t.Context(), "k-1", "w", Request{Count: 1}); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("a start says %v", err)
	}
	if took := time.Since(begun); took >= h.Settings.tooLong() {
		t.Errorf("each start waits for it anew: %s", took)
	}
	close(ends)
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if why := h.Look(t.Context()).Why(); strings.Contains(why, "no GPU of NVIDIA, AMD or Intel") {
			break
		} else if time.Now().After(end) {
			t.Fatalf("once it goes on it says %q", why)
		}
	}
}

// A split card end to end: each part has the nodes that open it, and no other part's.
func TestSplitCard(t *testing.T) {
	m := newMachine(t)
	m.write("bin/nvidia-smi", `#!/bin/sh
case $1 in
-L) printf 'GPU 0: NVIDIA A100-SXM4-40GB (UUID: GPU-1)\n  MIG 1g.5gb      Device  0: (UUID: MIG-a)\n  MIG 3g.20gb     Device  1: (UUID: MIG-b)\nGPU 1: NVIDIA H100 PCIe (UUID: GPU-2)\n' ;;
-q) echo '<?xml version="1.0" ?><!DOCTYPE nvidia_smi_log SYSTEM "nvsmi_device_v12.dtd"><nvidia_smi_log><gpu id="0"><uuid>GPU-1</uuid><mig_devices><mig_device><index>0</index><gpu_instance_id>9</gpu_instance_id><compute_instance_id>0</compute_instance_id></mig_device><mig_device><index>1</index><gpu_instance_id>2</gpu_instance_id><compute_instance_id>0</compute_instance_id></mig_device></mig_devices></gpu><gpu id="1"><uuid>GPU-2</uuid><mig_devices>None</mig_devices></gpu></nvidia_smi_log>' ;;
*) printf 'GPU-1, NVIDIA A100-SXM4-40GB, 40960, 580.65.06, Enabled, 00000000:01:00.0\nGPU-2, NVIDIA H100 PCIe, 81559, 580.65.06, Disabled, 00000000:0A:00.0\n' ;;
esac
`)
	m.write("proc/driver/nvidia-caps/mig-minors", "config 1\nmonitor 2\ngpu0/gi2/access 12\ngpu0/gi2/ci0/access 13\ngpu0/gi9/access 39\ngpu0/gi9/ci0/access 40\ngpu1/gi9/access 174\n")
	m.write("sys/bus/pci/devices/0000:0a:00.0/drm/renderD129/uevent", "")
	l, err := smi(t.Context(), m.dir)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"GPU-2": "/dev/nvidia1 /dev/dri/renderD129", "MIG-a": "/dev/nvidia0 /dev/nvidia-caps/nvidia-cap39 /dev/nvidia-caps/nvidia-cap40", "MIG-b": "/dev/nvidia0 /dev/nvidia-caps/nvidia-cap12 /dev/nvidia-caps/nvidia-cap13"}
	for _, d := range l.Devices {
		if got := strings.Join(d.Nodes, " "); got != want[d.UUID] || d.Reason != "" {
			t.Errorf("%s has %q, want %q; %s", d.UUID, got, want[d.UUID], d.Reason)
		}
	}
	if len(l.Devices) != len(want) {
		t.Errorf("listed are %+v", l.Devices)
	}
	m.write("bin/nvidia-smi", "#!/bin/sh\n[ $1 = -L ] || [ $1 = -q ] || echo 'GPU-1, NVIDIA A100-SXM4-40GB, 40960, 580.65.06, Enabled, 00000000:01:00.0'\n")
	if _, err := smi(t.Context(), m.dir); err == nil || !strings.Contains(err.Error(), "none has a part yet") {
		t.Errorf("a split card without parts: %v", err)
	}
}

// The end of the checklist: a container that got a card, on its way, or refused.
func TestTrial(t *testing.T) {
	m := newMachine(t)
	h := m.host("a", nil)
	trial := &Trial{}
	test := func(ctx context.Context, try Try) (state, says string, ok bool) {
		t.Helper()
		res := trial.Test(ctx, h, try)
		last := res.Steps[len(res.Steps)-1]
		if want := map[bool]string{true: "gpu-test", false: "gpu-test-nvidia"}[try == nil]; last.Id != want {
			t.Fatalf("the checklist ends with %v", last)
		}
		return last.State, last.Message + " " + last.Command, res.Ok
	}
	removed := false
	if state, says, ok := test(t.Context(), func(_ context.Context, v Vendor, model string) (string, func(), error) {
		return "it ran on " + v.Title + " " + model, func() { removed = true }, nil
	}); state != "ok" || !ok || !strings.Contains(says, "NVIDIA GeForce RTX 4090") || !removed {
		t.Errorf("a good end is %s: %s, and the container is removed: %v", state, says, removed)
	}
	if state, says, ok := test(t.Context(), func(context.Context, Vendor, string) (string, func(), error) {
		return "", func() {}, h.Explain(errors.New("runc create failed: error running createContainer hook #0: exit status 1"))
	}); state != "error" || ok || !strings.Contains(says, "could not prepare the container") || !strings.Contains(says, renew(m.at("etc/cdi/nvidia.yaml"))) {
		t.Errorf("a failed hook is %s: %s", state, says)
	}
	if state, _, ok := test(t.Context(), nil); state != "skipped" || !ok {
		t.Errorf("before the backend runs it is %s", state)
	}

	trial = &Trial{}
	end := make(chan struct{})
	defer close(end)
	ctx, cancel := context.WithTimeout(t.Context(), 1200*time.Millisecond) // the answer has to be there a second before
	defer cancel()
	if state, says, ok := test(ctx, func(context.Context, Vendor, string) (string, func(), error) { <-end; return "", func() {}, nil }); state != "warn" || !ok || !strings.Contains(says, "Test again in a minute") {
		t.Errorf("a container that is still on its way is %s: %s", state, says)
	}

	// The container hangs on its card, and removing it takes for ever: that is said at once, and to whoever tests again meanwhile.
	trial = &Trial{}
	hangs := func(context.Context, Vendor, string) (string, func(), error) {
		return "", func() { <-end }, errors.New("it did not end")
	}
	never := func(context.Context, Vendor, string) (string, func(), error) { panic("there is no card for it") }
	if state, says, ok := test(t.Context(), hangs); state != "error" || ok || !strings.Contains(says, "it did not end") {
		t.Errorf("a container that hangs is %s: %s", state, says)
	}
	if _, err := h.Take(t.Context(), "k-1", TrialWorkload(NVIDIA, "a"), Request{Count: 1}); err != nil {
		t.Fatal(err)
	}
	m.take(h, "k-2")
	if state, says, ok := test(t.Context(), never); state != "error" || ok || !strings.Contains(says, "it did not end") {
		t.Errorf("and tested again meanwhile it is %s: %s", state, says)
	}
	trial = &Trial{} // Kild gave up on it, or was started again
	if state, says, ok := test(t.Context(), never); state != "error" || ok || !strings.Contains(says, "the container of an earlier test still has the GPU") {
		t.Errorf("with its container left it is %s: %s", state, says)
	}
	h.Release(t.Context(), "k-1")
	m.take(h, "k-3")
	if state, says, ok := test(t.Context(), never); state != "skipped" || !ok || !strings.Contains(says, "No GPU of NVIDIA is free") {
		t.Errorf("with every card in use it is %s: %s", state, says)
	}
}

// Who may change what: every folder on the way counts, also behind a link.
func TestRootOnly(t *testing.T) {
	if err := rootOnly("/etc/passwd"); err != nil {
		t.Errorf("/etc/passwd: %v", err)
	}
	if err := rootOnly("/etc/there-is-no-such-file"); !os.IsNotExist(err) {
		t.Errorf("a file that is not there: %v", err)
	}
	dir := t.TempDir()
	if err := os.Symlink("/etc/passwd", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{dir, filepath.Join(dir, "link"), "/tmp", "etc/passwd"} { // a link can be turned round by whoever owns its folder
		if err := rootOnly(name); err == nil || os.IsNotExist(err) {
			t.Errorf("%s passes as root's: %v", name, err)
		}
	}
	if err := rootOnly("/tmp"); err == nil || !strings.Contains(err.Error(), "sudo chown root:root /tmp && sudo chmod go-w /tmp") {
		t.Errorf("the way out for /tmp is %v", err)
	}
}
