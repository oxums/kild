package container

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/containerd/containerd/api/types/task"
	containerd "github.com/containerd/containerd/v2/client"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/lu2000luk/kild/core/gpu"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// GPUs against a real containerd (D381). No machine of ours has a card, so
// three are made up: devices of drivers that every kernel has and that no
// container may open by itself. Two are of a maker like NVIDIA, with a device
// file and a hook program written the way its toolkit writes them, and the third
// is of one like AMD, whose cards need nothing but their devices. Everything
// after that is what a real card goes through.

// gpuDir belongs to root with every folder above it, as a device file has to.
const gpuDir = "/var/lib/kild-runtime-test-gpu"

// ownNode is Kild's node for the third card, autofs.
const ownNode = "/dev/kild-gpus/10-235"

func gpuBackend(t *testing.T, userNamespaces bool) *backend {
	t.Helper()
	needContainerd(t)
	nodes := map[string]int{"0": int(unix.Mkdev(10, 229)), "1": int(unix.Mkdev(10, 237)), "ctl": int(unix.Mkdev(1, 3))} // fuse, loop-control, null
	clean := func() {
		_ = os.RemoveAll(gpuDir)
		_ = os.RemoveAll(filepath.Dir(ownNode))
		for n := range nodes {
			_ = os.Remove("/dev/kild-test-gpu" + n)
		}
	}
	clean()
	t.Cleanup(clean)
	for n, dev := range nodes {
		if err := errors.Join(unix.Mknod("/dev/kild-test-gpu"+n, unix.S_IFCHR, dev), os.Chmod("/dev/kild-test-gpu"+n, 0o666)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(os.Mkdir(filepath.Dir(ownNode), 0o700), unix.Mknod(ownNode, unix.S_IFCHR|0o600, int(unix.Mkdev(10, 235)))); err != nil { // left by an agent that was cut off before it opened it to everybody
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		// A hook finds the container's files through the state on its input (runtime-spec, "State").
		"bin/kild-test-hook": `[ "$1" != --version ] || { echo "a made-up toolkit, version 9.9.9"; exit; }
bundle=$(sed -n 's/.*"bundle" *: *"\([^"]*\)".*/\1/p')
{ echo "hook: $*"; env; } >"$bundle/rootfs/hook"`,
		"lib/nvidia-smi": `for n in 0 1; do
	[ ! -e /dev/kild-test-gpu$n ] || { exec 3<>/dev/kild-test-gpu$n && echo "GPU $n: made up"; } || exit 6
done`,
	} {
		if err := errors.Join(os.MkdirAll(filepath.Dir(filepath.Join(gpuDir, name)), 0o755), os.WriteFile(filepath.Join(gpuDir, name), []byte("#!/bin/sh\n"+text+"\n"), 0o755)); err != nil { //nolint:gosec // programs for this test
			t.Fatal(err)
		}
	}
	if err := errors.Join(os.MkdirAll(gpuDir+"/cdi", 0o755), os.WriteFile(gpuDir+"/cdi/test.yaml", []byte(strings.ReplaceAll(`cdiVersion: 0.5.0
kind: kild.test/gpu
devices:
    - {name: GPU-a, containerEdits: {deviceNodes: [{path: /dev/kild-test-gpu0}]}}
    - {name: GPU-b, containerEdits: {deviceNodes: [{path: /dev/kild-test-gpu1}]}}
    - {name: all, containerEdits: {deviceNodes: [{path: /dev/kild-test-gpu0}, {path: /dev/kild-test-gpu1}]}}
containerEdits:
    env: [KILD_TEST_CARD=yes, NVIDIA_VISIBLE_DEVICES=void]
    deviceNodes: [{path: /dev/kild-test-gpuctl}]
    mounts: [{hostPath: DIR/lib/nvidia-smi, containerPath: /usr/bin/nvidia-smi, options: [rw, nosuid, nodev, rbind, rprivate]}]
    hooks: [{hookName: createContainer, path: DIR/bin/kild-test-hook, args: [kild-test-hook, update-ldcache], env: [NVIDIA_CTK_DEBUG=false]}]
`, "DIR", gpuDir)), 0o644)); err != nil { //nolint:gosec // a device file is read by everybody
		t.Fatal(err)
	}
	t.Setenv("PATH", gpuDir+"/bin:"+os.Getenv("PATH"))
	return startBackend(t, t.TempDir(), func(b *backend, cfg map[string]any) {
		cfg["gpu"], cfg["gpuCdiDirs"], cfg["gpuTestImage"], cfg["userNamespaces"] = true, []string{gpuDir + "/cdi"}, "docker.io/library/alpine:3.20", userNamespaces
		card := func(uuid, node string) gpu.Device {
			return gpu.Device{UUID: uuid, Model: "Card", Memory: 8 << 30, Nodes: []string{node}}
		}
		b.gpuVendors = []gpu.Vendor{
			{Name: "test", Title: "Test", Kind: "kild.test/gpu", Nodes: []string{"/dev/kild-test-gpuctl"}, Files: []string{gpuDir + "/lib/"}, Hooks: []string{"kild-test-hook"}, Try: gpu.NVIDIA.Try,
				List: func(context.Context) (gpu.Listing, error) {
					return gpu.Listing{Driver: "1", Devices: []gpu.Device{card("GPU-a", "/dev/kild-test-gpu0"), card("GPU-b", "/dev/kild-test-gpu1")}}, nil
				}},
			{Name: "own", Title: "Own", Kind: "own.test/gpu", Try: gpu.AMD.Try,
				List: func(context.Context) (gpu.Listing, error) {
					return gpu.Listing{Devices: []gpu.Device{card("GPU-c", "/dev/dri/renderD200")}}, nil
				},
				Own: func(gpu.Device) ([]gpu.Node, error) {
					return []gpu.Node{{Path: "/dev/dri/renderD200", Major: 10, Minor: 235}, {Path: "/dev/kfd", Major: 1, Minor: 3}}, nil
				}},
		}
	})
}

// opens reports whether a process with every right of the host, but in the
// container's cgroup, can open a device: what is refused there is refused to
// whatever comes out of the container's own limits, too.
func opens(t *testing.T, pid uint32, node string) bool {
	t.Helper()
	group := cgroupDir(t, pid)
	out, err := exec.Command("sh", "-c", join+`exec 3<>"$1"`, group, node).CombinedOutput() //nolint:gosec // this test's own paths
	if err != nil && !strings.Contains(string(out), "not permitted") {
		t.Fatalf("open %s in %s: %v %s", node, group, err, out)
	}
	return err == nil
}

// join moves a shell into the cgroup $0.
const join = `echo $$ >"$0/cgroup.procs" || { echo "cannot join $0"; exit 1; }; `

func cgroupDir(t *testing.T, pid uint32) string {
	t.Helper()
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		t.Fatal(err)
	}
	return "/sys/fs/cgroup" + strings.TrimSpace(strings.TrimPrefix(string(data), "0::"))
}

// pretend runs a program in a cgroup inside of a container's that is called
// like the one of another container. A runtime may let a container do that.
func pretend(t *testing.T, pid uint32, name string) {
	t.Helper()
	dir := filepath.Join(cgroupDir(t, pid), "kild", name)
	cmd := exec.Command("sh", "-c", join+"echo in; exec sleep 3600", dir) //nolint:gosec // as above
	said, err := cmd.StdoutPipe()
	if err := errors.Join(err, os.MkdirAll(dir, 0o755), cmd.Start()); err != nil { //nolint:gosec // a cgroup
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = os.Remove(dir)
		_ = os.Remove(filepath.Dir(dir))
	})
	if line, _ := bufio.NewReader(said).ReadString('\n'); line != "in\n" {
		t.Fatalf("no program runs in %s: %s", dir, line)
	}
}

func (b *backend) holders(ctx context.Context) string {
	b.gpus().Look(ctx)
	var out []string
	for _, g := range b.gpus().List(ctx) {
		out = append(out, g.Uuid+"="+strings.TrimPrefix(g.Holder, "kild-runtime-test-gpu-"))
	}
	return strings.Join(out, " ")
}

func gpuLive(t *testing.T, userNamespaces bool) {
	b := gpuBackend(t, userNamespaces)
	ctx := t.Context()
	remove := func(h string) {
		_, _ = b.Delete(context.WithoutCancel(ctx), connect.NewRequest(&containerv1.DeleteRequest{Handle: h}))
	}
	var check *containerv1.HealthCheck
	apply := func(name string, gpus uint32, maker string) string {
		t.Helper()
		res, err := b.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{PreferLocalImage: true, Spec: &containerv1.WorkloadSpec{WorkloadId: "kild-runtime-test-gpu-" + name,
			Image: &containerv1.Image{Ref: "docker.io/library/alpine:3.20"}, Process: &containerv1.Process{Command: []string{"sleep", "3600"}}, Health: check,
			Env: map[string]string{"MINE": "1", gpu.Visible: "all"}, Resources: &containerv1.Resources{Gpus: gpus, GpuRequest: &containerv1.GpuRequest{Vendor: maker}, MemoryBytes: 64 << 20}}}))
		if err != nil {
			t.Fatal(err)
		}
		h := res.Msg.Workload.Handle
		t.Cleanup(func() { remove(h) })
		return h
	}
	pid := func(h string) uint32 {
		t.Helper()
		waitRunning(t, b, h)
		_, task, err := b.task(ctx, h)
		if err != nil || task == nil {
			t.Fatalf("task: %v", err)
		}
		return task.Pid()
	}
	first, second := apply("first", 1, "test"), apply("second", 1, "test")
	check = &containerv1.HealthCheck{Probe: &containerv1.HealthCheck_Exec{Exec: "sleep 3600 | cat"}, IntervalMs: 200, TimeoutMs: 1000, Retries: 5, Continuous: true}
	own := apply("own", 1, "own")
	check = nil
	plain := apply("plain", 0, "")
	pids := []uint32{pid(first), pid(second), pid(own), pid(plain)}
	if ids, err := os.ReadFile(fmt.Sprintf("/proc/%d/uid_map", pids[0])); err != nil || (strings.Fields(string(ids))[1] != "0") != userNamespaces {
		t.Fatalf("root in the container is %q outside, %v", ids, err)
	}
	if got := b.holders(ctx); got != "GPU-a=first GPU-b=second GPU-c=own" && got != "GPU-a=second GPU-b=first GPU-c=own" {
		t.Fatalf("the cards are given to %s", got)
	} else if strings.HasPrefix(got, "GPU-a=second") { // which one starts first is not decided
		first, pids[0], pids[1] = second, pids[1], pids[0]
	}
	for i, want := range [][3]bool{{true, false, false}, {false, true, false}, {false, false, true}, {false, false, false}} {
		if got := [3]bool{opens(t, pids[i], "/dev/kild-test-gpu0"), opens(t, pids[i], "/dev/kild-test-gpu1"), opens(t, pids[i], ownNode)}; got != want {
			t.Errorf("the container %d can open the cards %v, want %v", i, got, want)
		}
	}
	out, _, code, err := b.runTool(ctx, first, nil, nil, "sh", "-c", `nvidia-smi; ls /dev/kild-test-gpu*; echo x 2>/dev/null >>/usr/bin/nvidia-smi && echo "it can change the driver's files"; cat /hook; echo "---"; env`)
	if err != nil || code != 0 {
		t.Fatalf("in the container: %v, %d: %s", err, code, out)
	}
	hook, env, _ := strings.Cut(string(out), "---")
	if want := "GPU 0: made up\n/dev/kild-test-gpu0\n/dev/kild-test-gpuctl\nhook: update-ldcache\n"; !strings.HasPrefix(hook, want) || !strings.Contains(hook, "NVIDIA_CTK_DEBUG=false") || strings.Contains(hook, "MINE=") || strings.Contains(hook, gpu.Visible) {
		t.Errorf("the container says\n%s\nand it should begin with\n%s, and its hook sees no variable of the service", hook, want)
	}
	if strings.Count(env, gpu.Visible) != 1 || !strings.Contains(env, gpu.Visible+"=void") || !strings.Contains(env, "KILD_TEST_CARD=yes") || !strings.Contains(env, "MINE=1") {
		t.Errorf("its variables are %s", env)
	}
	// The third as an ordinary user, whom the machine's own node would keep out.
	out, said, _, err := b.runTool(ctx, own, nil, nil, "sh", "-c", `su -s /bin/sh nobody -c "$0" && echo opened; find /dev -type c; ls /hook 2>/dev/null`, gpu.AMD.Try[2])
	if err != nil || !strings.HasPrefix(string(out), "opened\n") || !strings.Contains(string(out), "/dev/dri/renderD200\n") || !strings.Contains(string(out), "/dev/kfd\n") || strings.Count(string(out), "/dev/dri/") != 1 || strings.Contains(string(out), "kild-test") || strings.Contains(string(out), "hook") {
		t.Errorf("the container with a card that needs no device file: %v: %s\n%s", err, said, out)
	}
	if st, err := os.Stat(filepath.Dir(ownNode)); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("everybody on the machine gets to Kild's own nodes: %v, %v", st, err)
	}
	if out, _, _, err := b.runTool(ctx, plain, nil, nil, "sh", "-c", "ls /dev /usr/bin/nvidia-smi /hook 2>/dev/null; env"); err != nil || strings.Contains(string(out), "kild-test") || strings.Contains(string(out), "dri") || strings.Contains(string(out), "nvidia-smi") || strings.Contains(string(out), "hook") || !strings.Contains(string(out), gpu.Visible+"=void") {
		t.Errorf("a container that asked for no card has %s, %v", out, err)
	}

	if _, err := b.Update(ctx, connect.NewRequest(&containerv1.UpdateRequest{Handle: first, Resources: &containerv1.Resources{MemoryBytes: 128 << 20}})); err == nil || !strings.Contains(err.Error(), "keeps the GPUs it started with") {
		t.Errorf("a change of the limits that takes the card away: %v", err)
	}

	third := apply("third", 1, "test")
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		w := b.opWorkload(third)
		if w.GetState() == containerv1.WorkloadState_WORKLOAD_STATE_FAILED {
			if !strings.Contains(w.Message, "2 in use by other services") {
				t.Errorf("without a free card it says %q", w.Message)
			}
			break
		}
		if time.Now().After(end) {
			t.Fatalf("without a free card it is %v", w)
		}
	}
	if err := os.Remove("/run/kild-gpus/claims.json"); err != nil { // the containers themselves say what they have
		t.Error(err)
	}
	before := b.holders(ctx)
	if !strings.HasPrefix(before, "GPU-a=") || strings.Contains(before, "= ") || !strings.HasSuffix(before, " GPU-c=own") {
		t.Errorf("without its list, the cards are given to %s", before)
	}
	has, err := b.gpuContainers(ctx)
	if err != nil || strings.Join(has[first].Nodes, " ") != "/dev/kild-test-gpuctl /dev/kild-test-gpu0" || strings.Join(has[own].Nodes, " ") != "/dev/dri/renderD200 /dev/kfd" {
		t.Errorf("the containers' devices are %v and %v, %v", has[first], has[own], err)
	}

	// Containerd ends the shell of a check whose time is over, and not what that started. On a card that failed those
	// would pile up. It also waits 10 s for their output, so five checks end in time only if they are ended before that.
	for end := time.Now().Add(30 * time.Second); waitRunning(t, b, own).Health != containerv1.Health_HEALTH_UNHEALTHY; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("a check that never ends does not fail")
		}
	}
	if list, err := os.ReadFile(cgroupDir(t, pids[2]) + "/cgroup.procs"); err != nil || len(strings.Fields(string(list))) > 8 {
		t.Errorf("after 5 checks that ran out of time the container has the programs %q, %v; want its own and those of a check or two", list, err)
	}

	pretend(t, pids[3], first)
	remove(first)
	remove(own)
	if got := b.holders(ctx); !strings.HasPrefix(got, "GPU-a= ") || !strings.HasSuffix(got, " GPU-c=") {
		t.Errorf("after their end, the cards are given to %s", got)
	}
	raw, _ := json.Marshal(b.cfg.Get())
	res := b.test(ctx, raw)
	if n := len(res.Steps); !res.Ok || res.Steps[n-2].Id != "gpu-test-test" || res.Steps[n-1].Id != "gpu-test-own" || !strings.Contains(res.Steps[n-2].Message, "GPU-a") || !strings.Contains(res.Steps[n-1].Message, "GPU-c") {
		t.Errorf("Test connection says %v", res)
	}
	if got := b.holders(ctx); !strings.HasPrefix(got, "GPU-a= ") || !strings.HasSuffix(got, " GPU-c=") {
		t.Errorf("after the test, the cards are given to %s", got)
	}
	if left, err := b.client.Containers(ctx, `labels."`+labelManaged+`"=="`+b.id()+`-gpu-check"`); err != nil || len(left) > 0 {
		t.Errorf("the test left %v, %v", left, err)
	}
}

// A container opens the card it was given and nothing else, whatever rights it has.
func TestDeviceCgroup(t *testing.T) { gpuLive(t, false) }

// The same where root in the container is nobody on the machine: its hook has to work there, too.
func TestGPUWithUserNamespaces(t *testing.T) { gpuLive(t, true) }

// A shim that says nothing is what a busy machine and a kill that hangs look like. This
// containerd is a real one, and what it says of that container depends on its release.
// Nobody takes the container for ended or gone, nobody waits for it for ever, and what
// it was sent gets there once its shim goes on.
func TestShimSilent(t *testing.T) {
	needContainerd(t)
	b := startBackend(t, t.TempDir(), func(_ *backend, cfg map[string]any) { cfg["gpuTimeoutMs"] = 5000 })
	if v, err := b.client.Version(t.Context()); err == nil {
		t.Logf("containerd %s", v.Version)
	}
	silent := func(t *testing.T, name string) (h string, goOn func()) {
		t.Helper()
		res, err := b.Apply(t.Context(), connect.NewRequest(&containerv1.ApplyRequest{PreferLocalImage: true, Spec: &containerv1.WorkloadSpec{WorkloadId: "kild-runtime-test-silent-" + name,
			Image: &containerv1.Image{Ref: "docker.io/library/alpine:3.20"}, Process: &containerv1.Process{Command: []string{"sleep", "3600"}}}}))
		if err != nil {
			t.Fatal(err)
		}
		h = res.Msg.Workload.Handle
		var shim int
		goOn = func() { _ = syscall.Kill(shim, syscall.SIGCONT) }
		t.Cleanup(func() {
			if shim > 0 {
				goOn()
			}
			_, _ = b.Delete(context.Background(), connect.NewRequest(&containerv1.DeleteRequest{Handle: h}))
		})
		waitRunning(t, b, h)
		ctr, tsk, err := b.task(t.Context(), h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ctr.SetLabels(t.Context(), withCard); err != nil { // nobody looks for the card here
			t.Fatal(err)
		}
		status, _ := os.ReadFile(fmt.Sprintf("/proc/%d/status", tsk.Pid()))
		_, parent, _ := strings.Cut(string(status), "\nPPid:")
		if _, err := fmt.Sscan(parent, &shim); err != nil {
			t.Fatal(err)
		}
		if comm, _ := os.ReadFile(fmt.Sprintf("/proc/%d/comm", shim)); !strings.HasPrefix(string(comm), "containerd-shim") {
			what := shim
			shim = 0
			t.Fatalf("the parent of its program is %d, %q, and no shim", what, comm)
		}
		if err := syscall.Kill(shim, syscall.SIGSTOP); err != nil {
			t.Fatal(err)
		}
		return h, goOn
	}
	t.Run("stop", func(t *testing.T) {
		t.Parallel()
		h, goOn := silent(t, "stop")
		time.AfterFunc(10500*time.Millisecond, goOn) // four answers of 2 s each are late by then, and the signal waits for up to 5 s
		if _, err := b.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: h, GracePeriodMs: 1})); err != nil {
			t.Fatal(err)
		}
		for end := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) { // a sleep that is a container's first program ignores SIGTERM, so both have to get there
			_, tsk, err := b.task(t.Context(), h)
			if err != nil || tsk == nil {
				t.Fatalf("its task is %v, %v", tsk, err)
			}
			if st, err := tsk.Status(t.Context()); err == nil && st.Status == containerd.Stopped {
				break
			} else if time.Now().After(end) {
				t.Fatalf("it was stopped, and is still %s, %v", st.Status, err)
			}
		}
	})
	t.Run("removal", func(t *testing.T) {
		t.Parallel()
		h, goOn := silent(t, "removal")
		defer time.AfterFunc(time.Minute, goOn).Stop() // should its removal wait for the shim
		if err := b.remove(t.Context(), h, true); !errors.Is(err, errHangs) {
			t.Errorf("while its shim is silent its removal says %v", err)
		}
		if _, err := b.load(t.Context(), b.client, h); err != nil {
			t.Errorf("it still runs, and its record says %v", err)
		}
		goOn()
		if err := b.remove(t.Context(), h, true); err != nil {
			t.Errorf("after that its removal says %v", err)
		}
	})
}

// A containerd that hangs itself sends no signal. Then the backend does, and only to
// what is in the container's cgroup.
func TestKilledByHand(t *testing.T) {
	here := strings.TrimPrefix(cgroupDir(t, uint32(os.Getpid())), "/sys/fs/cgroup") //nolint:gosec // a process's number
	if here == "/" {
		t.Skip("this test is in no cgroup, so nothing it starts would be ended")
	}
	for cgroup, want := range map[string]syscall.Signal{here: syscall.SIGKILL, "/kild/k-web": syscall.SIGTERM} {
		cmd := exec.Command("sleep", "600")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		h := &hanging{state: task.Status_RUNNING, pid: uint32(cmd.Process.Pid)} //nolint:gosec // as above
		b := h.backend(t, withCard)
		c := h.store.has["k-x"]
		c.Spec = &anypb.Any{Value: fmt.Appendf(nil, `{"linux": {"cgroupsPath": %q}}`, cgroup)}
		h.store.has["k-x"] = c
		if err := removal(t, b); !errors.Is(err, errHangs) {
			t.Errorf("its removal says %v", err)
		}
		_ = cmd.Process.Signal(syscall.SIGTERM) // the first signal is the one that counts
		_ = cmd.Wait()
		if got := cmd.ProcessState.Sys().(syscall.WaitStatus).Signal(); got != want {
			t.Errorf("with the container's cgroup %s a program in %s got %v, want %v", cgroup, here, got, want)
		}
	}
}
