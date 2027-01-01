//go:build linux

package microvm

// Tests with real VMs: root, KVM, a containerd, and what a VM is made of.
// `just test-kvm` (scripts/test-root.sh, the groups microvm-*) prepares all of
// it. A test that fails prints the console of each of its VMs, with everything
// the guest's kernel, kild-init and Firecracker had to say.
//
//	KILD_TEST_KVM=1                      they may run
//	KILD_TEST_CONSOLES=<directory>       where those consoles are until then
//	KILD_TEST_CONTAINERD=<socket>        the containerd to use
//	KILD_TEST_C_MICROVM, _GUEST_KERNEL, _KILD_INIT, _PROBE    what was built for them
//	KILD_TEST_NET_BRIDGE, _C_CONTAINER   for TestReachByName
//
// Everything they make on the machine is named kild-runtime-test or
// kild-microvm-test and removed.

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	"github.com/opencontainers/go-digest"
	specv "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/telemetry/cgroup"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
	"github.com/lu2000luk/kild/plugins/volume/dir"
	"github.com/lu2000luk/kild/plugins/volume/image"
	"github.com/lu2000luk/kild/test/conformance"
)

const (
	kvmNamespace = "kild-runtime-test"
	kvmCgroup    = "/kild-microvm-test"
	probeImage   = "docker.io/kild-test/probe:1" // only ever in the test's containerd
)

const (
	running = containerv1.WorkloadState_WORKLOAD_STATE_RUNNING
	exited  = containerv1.WorkloadState_WORKLOAD_STATE_EXITED
	broken  = containerv1.WorkloadState_WORKLOAD_STATE_FAILED
)

func kvmEnv(t *testing.T, name string) string {
	t.Helper()
	if os.Getenv("KILD_TEST_KVM") == "" {
		t.Skip("starts real VMs: run `just test-kvm` on a machine with KVM")
	}
	v := os.Getenv(name)
	if v == "" {
		t.Fatalf("%s is not set; `just test-kvm` sets it", name)
	}
	return v
}

func kvmConfig(t *testing.T, change map[string]any) map[string]any {
	t.Helper()
	address := kvmEnv(t, "KILD_TEST_CONTAINERD") // skips an ordinary `go test`, before anything is made
	vol := "/var/lib/kild-runtime-test-vol"
	if err := os.MkdirAll(vol, 0o711); err != nil {
		t.Fatal(err)
	}
	c := map[string]any{"namespace": kvmNamespace, "cgroupParent": kvmCgroup, "containerdAddress": address, "volumeRoot": vol, "logPollMs": 50, "eventRetryMs": 200,
		"kernel": kvmEnv(t, "KILD_TEST_GUEST_KERNEL"), "init": kvmEnv(t, "KILD_TEST_KILD_INIT"), "volumePollMs": 200, "bootTimeoutMs": 30000, "bootCheck": false,
		"consoleDir": consoles(t), "consoleVerbose": true}
	for k, v := range change {
		c[k] = v
	}
	return c
}

// consoles is a directory for the consoles of this test's VMs. They are printed when it fails.
func consoles(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(kvmEnv(t, "KILD_TEST_CONSOLES"), strings.ReplaceAll(t.Name(), "/", "_"))
	t.Cleanup(func() {
		files, _ := filepath.Glob(filepath.Join(dir, "*.log"))
		for _, p := range files {
			if !t.Failed() {
				break
			}
			b, err := os.ReadFile(p)
			fmt.Printf("::group::%s: the VM %s, console and Firecracker's log (%d bytes, %v)\n", t.Name(), strings.TrimSuffix(filepath.Base(p), ".log"), len(b), err)
			for _, l := range strings.Split(string(b), "\n") {
				fmt.Println("|", printable(l, 1000)) // the bar: nothing a guest writes is a command to GitHub
			}
			fmt.Println("::endgroup::")
		}
		if len(files) == 0 && t.Failed() {
			fmt.Printf("%s: no VM of it got as far as its console\n", t.Name())
		}
		_ = os.RemoveAll(dir)
	})
	return dir
}

func microvmDefinition(t *testing.T) component.Definition {
	return component.Definition{ID: ID, Mode: component.ModeProcess, Binary: kvmEnv(t, "KILD_TEST_C_MICROVM")}
}

// TestConformanceMicrovm is c/container's own suite against VMs, each scenario
// as it is. Each has a component of its own, so that one that fails shows its
// own VMs and no others.
func TestConformanceMicrovm(t *testing.T) {
	for _, s := range conformance.Scenarios("container") {
		t.Run(s.Name, func(t *testing.T) {
			raw, err := json.Marshal(kvmConfig(t, nil))
			if err != nil {
				t.Fatal(err)
			}
			results, err := conformance.Run(t.Context(), conformance.Options{Kind: "container", Config: raw, Definition: microvmDefinition(t), Filter: "/" + regexp.QuoteMeta(s.Name) + "$"})
			if err != nil {
				t.Fatal(err)
			}
			conformance.Report(t, results)
		})
	}
}

// vmTest is a running c/microvm, as a process of its own.
type vmTest struct {
	*conformance.T
}

// onVMs runs f against c/microvm in process mode, with the probe's image there.
func onVMs(t *testing.T, change map[string]any, f func(v vmTest)) {
	t.Helper()
	raw, err := json.Marshal(kvmConfig(t, change))
	if err != nil {
		t.Fatal(err)
	}
	importProbe(t)
	name := "microvm-" + strings.ToLower(t.Name())
	conformance.Register("container", conformance.Scenario{Name: name, Description: t.Name(), Run: func(ct *conformance.T) { f(vmTest{ct}) }})
	log := slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelWarn}))
	results, err := conformance.Run(t.Context(), conformance.Options{Kind: "container", Config: raw, Definition: microvmDefinition(t), Filter: "^container/" + name + "$", Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 {
		t.Fatalf("%d scenarios ran", len(results))
	}
	conformance.Report(t, results)
	leftovers(t)
}

// leftovers fails the test when a VM left anything on the machine.
func leftovers(t *testing.T) {
	t.Helper()
	find := func() (left []string) {
		for _, p := range []string{filepath.Join("/run/containerd/runc", kvmNamespace, "*"), filepath.Join("/run/kild-microvm", "*", "*"), filepath.Join(cgroup.Root, kvmCgroup, "*", "cgroup.procs")} {
			m, _ := filepath.Glob(p)
			left = append(left, m...)
		}
		// crun keeps its compiled seccomp filters there: TestReachByName starts a container beside the VM.
		left = slices.DeleteFunc(left, func(p string) bool { return p == filepath.Join("/run/containerd/runc", kvmNamespace, ".cache") })
		ps, _ := filepath.Glob("/proc/[0-9]*")
		for _, p := range ps {
			var st unix.Stat_t
			if unix.Stat(p, &st) == nil && st.Uid >= 0x70000000 && st.Uid <= 0x7fffffff {
				left = append(left, p)
			}
		}
		return left
	}
	left := find()
	for end := time.Now().Add(5 * time.Second); len(left) > 0 && time.Now().Before(end); left = find() {
		time.Sleep(100 * time.Millisecond)
	}
	if len(left) > 0 {
		t.Errorf("left on the machine: %v", left)
	}
}

func (v vmTest) c() containerv1connect.ContainerServiceClient {
	c := v.Conn()
	return containerv1connect.NewContainerServiceClient(c.HTTPClient, c.BaseURL)
}

// probeSpec is a workload of the probe's image, whose entrypoint is /probe.
func probeSpec(name string, command ...string) *containerv1.WorkloadSpec {
	return &containerv1.WorkloadSpec{
		WorkloadId: fmt.Sprintf("kvm-%s-%d", name, time.Now().UnixNano()), Image: &containerv1.Image{Ref: probeImage}, Process: &containerv1.Process{Command: command},
		Resources: &containerv1.Resources{CpuMillis: 1000, MemoryBytes: 128 << 20, Pids: 64}, Stop: &containerv1.StopPolicy{Signal: "SIGTERM", GracePeriodMs: 5000},
	}
}

func (v vmTest) apply(s *containerv1.WorkloadSpec) string {
	res, err := v.c().Apply(v.Context(), connect.NewRequest(&containerv1.ApplyRequest{Spec: s}))
	v.Must(err, "Apply")
	h := res.Msg.Workload.Handle
	v.Cleanup(func() { v.remove(h) })
	return h
}

func (v vmTest) remove(handle string) {
	_, _ = v.c().Stop(v.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: handle}))
	_, _ = v.c().Delete(v.Context(), connect.NewRequest(&containerv1.DeleteRequest{Handle: handle}))
}

func (v vmTest) find(handle string) *containerv1.Workload {
	res, err := v.c().List(v.Context(), connect.NewRequest(&containerv1.ListRequest{}))
	v.Must(err, "List")
	for _, w := range res.Msg.Workloads {
		if w.Handle == handle {
			return w
		}
	}
	return nil
}

func (v vmTest) until(handle string, states ...containerv1.WorkloadState) *containerv1.Workload {
	var w *containerv1.Workload
	var last string
	defer func() {
		if w == nil || !slices.Contains(states, w.State) {
			v.Errorf("the last state was %s", last)
		}
	}()
	v.Eventually(45*time.Second, fmt.Sprintf("the VM never was %v", states), func() bool {
		if w = v.find(handle); w == nil {
			return false
		}
		last = w.State.String() + ": " + w.Message
		if w.State == broken && !slices.Contains(states, broken) {
			v.Fatalf("it failed: %s", w.Message)
		}
		return slices.Contains(states, w.State)
	})
	return w
}

// run executes the probe in a VM.
func (v vmTest) run(handle string, args ...string) (string, int32) {
	s := v.c().Exec(v.Context())
	v.Must(s.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Start{Start: &containerv1.ExecStart{Handle: handle, Command: append([]string{"/probe"}, args...)}}}), "Exec")
	defer func() { _ = s.CloseRequest(); _ = s.CloseResponse() }()
	var out strings.Builder
	for {
		res, err := s.Receive()
		if err != nil {
			v.Fatalf("probe %v: %v (%q)", args, err, out.String())
		}
		out.Write(res.GetStdout())
		out.Write(res.GetStderr())
		if x, ok := res.Msg.(*containerv1.ExecResponse_ExitCode); ok {
			return out.String(), x.ExitCode
		}
	}
}

func (v vmTest) logs(handle string) string {
	s, err := v.c().Logs(v.Context(), connect.NewRequest(&containerv1.LogsRequest{Handle: handle}))
	v.Must(err, "Logs")
	defer func() { _ = s.Close() }()
	var out strings.Builder
	for s.Receive() {
		for _, e := range s.Msg().Entries {
			out.WriteString(e.Text + "\n")
		}
	}
	return out.String()
}

// host is what the runtime knows of a VM.
func (v vmTest) host(handle string) (stateFile, *vmFile) {
	var st stateFile
	var f vmFile
	v.Must(readJSON(runDir(filepath.Join("/run/containerd/runc", kvmNamespace, handle)).state(), &st), "the VM's state")
	v.Must(readJSON(st.Config, &f), "the VM's settings")
	return st, &f
}

// fact is a value of "Key: 123 kB" lines.
func fact(text, key string) string {
	for _, l := range strings.Split(text, "\n") {
		if k, val, ok := strings.Cut(l, ":"); ok && k == key {
			return strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(val), " kB"))
		}
	}
	return ""
}

// ---- the tests ----

// TestDistrolessGuest: nothing but one program in the image. It runs, it has the
// memory it is set to and a kernel of its own, files work, and a missing shell is
// said plainly.
func TestDistrolessGuest(t *testing.T) {
	onVMs(t, nil, func(v vmTest) {
		h := v.apply(probeSpec("distroless", "serve"))
		v.until(h, running)
		out, code := v.run(h, "facts")
		var host unix.Utsname
		_ = unix.Uname(&host)
		if k := fact(out, "Kernel"); code != 0 || k == "" || k == unix.ByteSliceToString(host.Release[:]) {
			v.Errorf("exit code %d, kernel %q", code, k)
		}
		// The service is set to 128 MiB: the VM has them, and what its kernel needs on top.
		if total, _ := strconv.Atoi(fact(out, "MemTotal")); total < 128<<10 || total > (128+48)<<10 {
			v.Errorf("the guest has %d kB: overheadMemoryMiB no longer fits its kernel", total)
		}
		if caps, nnp := fact(out, "CapEff"), fact(out, "NoNewPrivs"); caps != "00000000800405fb" || nnp != "1" { // c/container's
			v.Errorf("the workload has the capabilities %s, NoNewPrivs %s", caps, nnp)
		}
		ls, err := v.c().Files(v.Context(), connect.NewRequest(&filesv1.FilesRequest{Target: h, Op: &filesv1.FilesRequest_List{List: &filesv1.ListOp{Path: "/"}}}))
		v.Must(err, "Files")
		if !slices.ContainsFunc(ls.Msg.Entries, func(e *filesv1.FileInfo) bool { return e.Name == "probe" }) {
			v.Errorf("the image's file is not listed: %v", ls.Msg.Entries)
		}
		s := v.c().Exec(v.Context())
		v.Must(s.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Start{Start: &containerv1.ExecStart{Handle: h, Command: []string{"sh"}}}}), "Exec")
		defer func() { _ = s.CloseRequest(); _ = s.CloseResponse() }()
		for {
			res, err := s.Receive()
			if err != nil {
				if !strings.Contains(err.Error(), "sh") || strings.Contains(err.Error(), "EOF") {
					v.Errorf("a missing shell is explained as: %v", err)
				}
				break
			}
			if x, ok := res.Msg.(*containerv1.ExecResponse_ExitCode); ok {
				if x.ExitCode != 127 {
					v.Errorf("a missing shell exits with %d", x.ExitCode)
				}
				break
			}
		}
		_, err = v.c().Stop(v.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: h}))
		v.Must(err, "Stop")
		if w := v.until(h, exited); w.ExitCode != 0 || !strings.Contains(v.logs(h), "told to stop") {
			v.Errorf("exit code %d, log %q", w.ExitCode, v.logs(h))
		}
	})
}

// TestMicrovmReattach: VMs run on while the component is gone. The new one takes
// them over with their logs and exec, sees what ended meanwhile, and nothing is
// left of a VM whose monitor was killed.
func TestMicrovmReattach(t *testing.T) {
	onVMs(t, nil, func(v vmTest) {
		h, lost := v.apply(probeSpec("reattach", "serve")), v.apply(probeSpec("lost", "serve"))
		before := v.until(h, running)
		v.until(lost, running)
		st, f := v.host(h)
		v.Restart()
		_, err := v.c().Recover(v.Context(), connect.NewRequest(&containerv1.RecoverRequest{}))
		v.Must(err, "Recover")
		after := v.until(h, running)
		if now, _ := v.host(h); now.Pid != st.Pid || now.Start != st.Start || after.StartedAtMs != before.StartedAtMs {
			v.Errorf("the VM was started again: %+v, before %+v", now, st)
		}
		if out, code := v.run(h, "facts"); code != 0 {
			v.Errorf("exec after the restart: %d %s", code, out)
		}
		if !strings.Contains(v.logs(h), "ready") {
			v.Errorf("the log is gone")
		}

		// The monitor is killed: Firecracker goes with it, and the workload has ended.
		gone, lf := v.host(lost)
		v.Must(unix.Kill(gone.Pid, unix.SIGKILL), "kill the monitor")
		v.until(lost, exited, broken)
		v.Eventually(5*time.Second, "the VM outlived its monitor", func() bool { return cgroupOf(lf.Cgroup).read("cgroup.procs") == "" })
		for handle, vm := range map[string]*vmFile{lost: lf, h: f} {
			v.remove(handle)
			for _, p := range []string{vm.Disk, string(cgroupOf(vm.Cgroup)), filepath.Join("/run/containerd/runc", kvmNamespace, handle)} {
				if _, err := os.Lstat(p); !isMissing(err) {
					v.Errorf("%s is left: %v", p, err)
				}
			}
		}
		if es, err := os.ReadDir(filepath.Dir(f.Disk)); err != nil || len(es) != 0 {
			v.Errorf("files of VMs are left: %v %v", es, err)
		}
	})
}

// TestJailedFirecracker: threat model, a hostile guest kernel. What a guest that
// took Firecracker over would have: a user of its own without any right, a
// filter on its system calls, a root with nothing in it but this VM's files, the
// workload's network and the VM's limits.
func TestJailedFirecracker(t *testing.T) {
	onVMs(t, nil, func(v vmTest) {
		h := v.apply(probeSpec("jailed", "serve"))
		v.until(h, running)
		st, f := v.host(h)
		pids := strings.Fields(cgroupOf(f.Cgroup).read("cgroup.procs"))
		i := slices.IndexFunc(pids, func(p string) bool {
			b, _ := os.ReadFile("/proc/" + p + "/comm")
			return strings.HasPrefix(string(b), "firecracker")
		})
		if len(pids) != 2 || i < 0 || pids[1-i] != strconv.Itoa(st.Pid) {
			v.Fatalf("in the VM's cgroup: %v; the monitor is %d", pids, st.Pid)
		}
		proc := "/proc/" + pids[i]
		b, err := os.ReadFile(proc + "/status")
		v.Must(err, "status")
		uid := strconv.Itoa(int(f.UID))
		for k, want := range map[string]string{"Uid": strings.Repeat(uid+"\t", 3) + uid, "Gid": strings.Repeat(uid+"\t", 3) + uid, "Groups": "", "CapEff": "0000000000000000", "CapPrm": "0000000000000000", "NoNewPrivs": "1", "Seccomp": "2"} {
			if got := fact(string(b), k); got != want {
				v.Errorf("Firecracker's %s is %q, want %q", k, got, want)
			}
		}
		if ignored, _ := strconv.ParseUint(fact(string(b), "SigIgn"), 16, 64); ignored&(1<<(unix.SIGTERM-1)) == 0 {
			v.Errorf("Firecracker would end at once when the machine shuts down, before its workload has: SigIgn %x", ignored)
		}
		fcPid, _ := strconv.Atoi(pids[i])
		var most unix.Rlimit
		v.Must(unix.Prlimit(fcPid, unix.RLIMIT_FSIZE, nil, &most), "Firecracker's limits")
		if most.Max != f.largest() || most.Cur != most.Max || most.Max == 0 {
			v.Errorf("Firecracker can make its disks longer: up to %d bytes", most.Max)
		}
		es, err := os.ReadDir(proc + "/root")
		v.Must(err, "the jail's root")
		var names []string
		for _, e := range es {
			names = append(names, e.Name())
		}
		if want := []string{"dev", "disk.img", filepath.Base(f.Firecracker), filepath.Base(f.Firecracker) + ".pid", "initrd", "kernel", "root.img", "run", "snap"}; !slices.Equal(names, want) && !slices.Equal(names, append(want, "sys")) { // sys: the jailer's on arm64, the processor's caches
			v.Errorf("in the jail: %v, want %v", names, want)
		}
		for _, ns := range []string{"mnt", "net", "pid"} {
			own, _ := os.Readlink(proc + "/ns/" + ns)
			host, _ := os.Readlink("/proc/self/ns/" + ns)
			if own == "" || own == host {
				v.Errorf("Firecracker shares the host's %s namespace", ns)
			}
		}
		var dirStat unix.Stat_t
		v.Must(unix.Stat(runDir(filepath.Join("/run/containerd/runc", kvmNamespace, h)).shared(), &dirStat), "the sockets' directory")
		if dirStat.Uid != 0 || dirStat.Mode&0o777 != 0o711 {
			v.Errorf("Firecracker can put other sockets in place of its own: owner %d, mode %o", dirStat.Uid, dirStat.Mode&0o777)
		}
	})
}

// TestVsockIsolation: a VM reaches nothing over its vsock: not the host, not
// another VM, and not the program that started it.
func TestVsockIsolation(t *testing.T) {
	onVMs(t, nil, func(v vmTest) {
		a, b := v.apply(probeSpec("vsock-a", "serve")), v.apply(probeSpec("vsock-b", "serve"))
		v.until(a, running)
		v.until(b, running)
		out, code := v.run(a, "vsock")
		if code != 0 || !strings.HasSuffix(strings.TrimSpace(out), "open: 0") {
			v.Errorf("exit code %d: %s", code, out)
		}
		for _, h := range []string{a, b} { // and nobody was hurt by the tries
			if _, code := v.run(h, "facts"); code != 0 {
				v.Errorf("%s: exit code %d", h, code)
			}
		}
	})
}

// TestRealGuestOom: the workload uses more than its limit. The guest's kernel ends
// it, the reason is an out of memory, and the host lost nothing.
func TestRealGuestOom(t *testing.T) {
	onVMs(t, nil, func(v vmTest) {
		h := v.apply(probeSpec("oom", "eat", "400"))
		w := v.until(h, exited, broken)
		if !w.OomKilled || w.ExitCode != 137 {
			v.Errorf("%s, exit code %d, oom %v: %s", w.State, w.ExitCode, w.OomKilled, w.Message)
		}
	})
}

// TestRealGuestPanic: the guest's kernel panics (its first program ends). The start
// fails with the kernel's own reason, at once and not after the boot's timeout.
func TestRealGuestPanic(t *testing.T) {
	onVMs(t, map[string]any{"init": kvmEnv(t, "KILD_TEST_PROBE")}, func(v vmTest) {
		h := v.apply(probeSpec("panic", "serve"))
		w := v.until(h, broken, exited)
		if !strings.Contains(w.Message, "panicked") || !strings.Contains(w.Message, "kill init") {
			v.Errorf("%s: %s", w.State, w.Message)
		}
	})
}

// TestVMInSwap: a VM has the swap limit it is given, at its start and later, and still
// answers when much of its memory is in swap (F55).
func TestVMInSwap(t *testing.T) {
	onVMs(t, nil, func(v vmTest) { // it skips where no VM runs, so the machine gets its swap after that
		area := filepath.Join(t.TempDir(), "swap")
		if out, err := exec.Command("sh", "-c", "dd if=/dev/zero of="+area+" bs=1M count=256 status=none && chmod 600 "+area+" && mkswap "+area+" && swapon "+area).CombinedOutput(); err != nil { //nolint:gosec // the test's own
			v.Fatalf("%v: %s", err, out)
		}
		t.Cleanup(func() { _ = exec.Command("swapoff", area).Run() }) //nolint:gosec // the test's own
		s := probeSpec("swap", "serve")
		s.Resources.MemorySwapBytes = proto.Int64(200 << 20)
		h := v.apply(s)
		v.until(h, running)
		v.run(h, "facts") // all it needs for an answer was in use once
		_, f := v.host(h)
		c := cgroupOf(f.Cgroup)
		if got := c.read("memory.swap.max"); got != strconv.Itoa(200<<20) {
			v.Fatalf("it may have %q in swap, not 200 MiB", got)
		}
		was, _ := strconv.Atoi(c.read("memory.current"))
		ctx, cancel := context.WithTimeout(v.Context(), 30*time.Second)
		defer cancel()
		_, err := cgroup.Reclaim(ctx, f.Cgroup, uint64(was)/2, 0) //nolint:gosec // not negative
		v.Must(err, "taking half of its memory")
		in, _ := strconv.Atoi(c.read("memory.swap.current"))
		at := time.Now()
		_, code := v.run(h, "facts")
		took := time.Since(at)
		v.Logf("a VM of %d MiB had %d MiB of it moved to swap, and answered after %s", was>>20, in>>20, took.Round(time.Millisecond))
		if in < was/4 {
			v.Errorf("only %d of its %d MiB went to swap", in>>20, was>>20)
		}
		if code != 0 || took > 10*time.Second {
			v.Errorf("exit code %d after %s", code, took)
		}
		s.Resources.MemorySwapBytes = proto.Int64(16 << 20)
		_, err = v.c().Update(v.Context(), connect.NewRequest(&containerv1.UpdateRequest{Handle: h, Resources: s.Resources}))
		v.Must(err, "Update")
		if got := c.read("memory.swap.max"); got != strconv.Itoa(16<<20) {
			v.Errorf("after the update it may have %q in swap, not 16 MiB", got)
		}
	})
}

// TestRealLogFlood: every line of a workload that writes as fast as it can arrives, in order.
func TestRealLogFlood(t *testing.T) {
	onVMs(t, map[string]any{"logMaxMiB": 100}, func(v vmTest) {
		const n = 50_000
		h := v.apply(probeSpec("flood", "flood", strconv.Itoa(n)))
		v.until(h, running)
		v.Eventually(40*time.Second, "the flood's end is not in the log", func() bool { return strings.Contains(v.logs(h), "flood done") })
		next := 0
		for _, l := range strings.Split(v.logs(h), "\n") {
			if rest, ok := strings.CutPrefix(l, "line "); ok {
				if got, _ := strconv.Atoi(rest[:7]); got != next {
					v.Fatalf("line %d follows %d", got, next-1)
				}
				next++
			}
		}
		if next != n {
			v.Errorf("%d of %d lines", next, n)
		}
	})
}

// TestRealClock: the guest's time is this machine's.
func TestRealClock(t *testing.T) {
	onVMs(t, nil, func(v vmTest) {
		h := v.apply(probeSpec("clock", "serve"))
		v.until(h, running)
		before := time.Now().UnixMilli()
		out, _ := v.run(h, "facts")
		after := time.Now().UnixMilli()
		if at, _ := strconv.ParseInt(fact(out, "Time"), 10, 64); at < before-1000 || at > after+1000 {
			v.Errorf("the VM's clock says %d, this machine's %d to %d", at, before, after)
		}
	})
}

// TestRealVolume: a volume keeps what was written over a kill and a new VM, and
// grows while the VM runs.
func TestRealVolume(t *testing.T) {
	onVMs(t, nil, func(v vmTest) {
		var c struct{ VolumeRoot string }
		v.Must(json.Unmarshal(v.Config(), &c), "config")
		id := fmt.Sprintf("kvm-vol-%d", time.Now().UnixNano())
		s := probeSpec("volume", "serve")
		s.Stop.Signal = "SIGKILL"
		s.Mounts = []*containerv1.Mount{{VolumeId: id, Path: "/data", Name: "data", LeaseGeneration: 1}}
		home, disk := filepath.Join(c.VolumeRoot, id), image.DiskPath(c.VolumeRoot, id)
		v.Must(os.MkdirAll(home, 0o755), "volume")
		v.Cleanup(func() { _ = os.RemoveAll(home) })
		_, err := tool(v.Context(), "", "mkfs.ext4", "-q", disk, "64M")
		v.Must(err, "mkfs")
		lease := func(generation uint64, workload string) {
			v.Must(writeJSON(filepath.Join(home, "meta.json"), dir.Meta{VolumeID: id, Generation: generation, Lease: &dir.LeaseMeta{WorkloadID: workload, Generation: generation}}), "lease")
		}
		lease(1, s.WorkloadId)
		h := v.apply(s)
		v.until(h, running)
		if out, code := v.run(h, "write", "/data/kept", "still here"); code != 0 {
			v.Fatalf("write: %s", out)
		}
		mib := func(handle string) int {
			out, _ := v.run(handle, "size", "/data")
			n, _ := strconv.Atoi(strings.TrimSpace(out))
			return n
		}
		small := mib(h)
		v.Must(os.Truncate(disk, 256<<20), "grow")
		v.Eventually(15*time.Second, "the volume did not grow in the running VM", func() bool { return mib(h) > small+100 })
		_, err = v.c().Stop(v.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: h}))
		v.Must(err, "Stop") // a kill, and nothing was synced: the guest puts it on the disk all the same
		v.until(h, exited)
		v.remove(h)

		again := probeSpec("volume2", "serve")
		again.Mounts = []*containerv1.Mount{{VolumeId: id, Path: "/data", Name: "data", LeaseGeneration: 2}}
		lease(2, again.WorkloadId)
		h = v.apply(again)
		v.until(h, running)
		if out, _ := v.run(h, "read", "/data/kept"); out != "still here" {
			v.Errorf("the file has %q", out)
		}
		if n := mib(h); n < small+100 {
			v.Errorf("the volume has %d MiB again", n)
		}
		_, err = v.c().Stop(v.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: h}))
		v.Must(err, "Stop")
		v.remove(h)

		reader := probeSpec("volume3", "serve")
		reader.Mounts = []*containerv1.Mount{{VolumeId: id, Path: "/data", Name: "data", LeaseGeneration: 3, ReadOnly: true}}
		lease(3, reader.WorkloadId)
		h = v.apply(reader)
		v.until(h, running)
		if out, _ := v.run(h, "read", "/data/kept"); out != "still here" {
			v.Errorf("read-only, the file has %q", out)
		}
		if out, code := v.run(h, "write", "/data/kept", "changed"); code == 0 {
			v.Errorf("a read-only volume was written to: %s", out)
		}
	})
}

// TestBootCheck: the component starts a VM of nothing by itself, the Doctor gets the
// result, and the VM of a component that was killed meanwhile does not stay.
func TestBootCheck(t *testing.T) {
	onVMs(t, map[string]any{"bootCheck": true, "consoleVerbose": false}, func(v vmTest) { // not verbose: the time is that of a VM in real use
		v.Restart() // most likely in the middle of it
		var got selfTest
		v.Eventually(50*time.Second, "the test VM has no result", func() bool {
			res, err := v.c().Fingerprint(v.Context(), connect.NewRequest(&containerv1.FingerprintRequest{}))
			v.Must(err, "Fingerprint")
			_ = json.Unmarshal([]byte(res.Msg.Attributes[selfTestAttr]), &got)
			return got.Status == "ok" || got.Status == "warn"
		})
		if !strings.HasPrefix(got.Value, "boots a VM in ") {
			v.Errorf("%+v", got)
		}
		v.Logf("%s. %s", got.Value, got.Detail)
		fmt.Printf("::notice title=microVM (%s)::%s\n", thisHost().arch, got.Value) // on the run's page in CI
	})
}

// TestReachByName: a container and a microVM in one environment open each other
// by name, through the same network component.
func TestReachByName(t *testing.T) {
	importProbe(t)
	h := component.New(component.Options{Config: config.NewResolver(nil, nil), Logger: slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelWarn})), StateDir: t.TempDir()})
	ctx := t.Context()
	h.Register(microvmDefinition(t))
	h.Register(component.Definition{ID: "c/container", Mode: component.ModeProcess, Binary: kvmEnv(t, "KILD_TEST_C_CONTAINER")})
	h.Register(component.Definition{ID: "net/bridge", Mode: component.ModeProcess, Binary: kvmEnv(t, "KILD_TEST_NET_BRIDGE")})
	if err := h.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, in := range h.List() {
			lines, _ := h.Logs(in.ID)
			for _, l := range lines {
				if t.Failed() {
					t.Log(in.Component, l.Level, l.Msg, l.Attrs)
				}
			}
		}
		c, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = h.Close(c)
	})
	conn := func(id string, change map[string]any) component.Conn {
		t.Helper()
		info, err := h.Describe(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		c := map[string]any{}
		if err := json.Unmarshal(info.Defaults, &c); err != nil {
			t.Fatal(err)
		}
		for k, v := range change {
			c[k] = v
		}
		raw, _ := json.Marshal(c)
		sn, err := h.Create(ctx, component.CreateRequest{Component: id, Name: "test", Config: raw})
		if err != nil {
			t.Fatal(err)
		}
		for end := time.Now().Add(time.Minute); ; time.Sleep(50 * time.Millisecond) {
			s, _ := h.Get(sn.ID)
			if c, err := h.Conn(sn.ID); err == nil && s.State == component.StateServing {
				return c
			}
			if time.Now().After(end) || s.State == component.StateDegraded {
				t.Fatalf("%s does not serve: %s %s", id, s.State, s.Reason)
			}
		}
	}
	nc := conn("net/bridge", map[string]any{"namePrefix": "kild-net-", "ipv4Pool": "10.98.0.0/16", "minIntervalMillis": 50, "egressTableBase": 7900, "egressMarkBase": 20900})
	net := networkv1connect.NewNetworkServiceClient(nc.HTTPClient, nc.BaseURL)
	client := func(c component.Conn) containerv1connect.ContainerServiceClient {
		return containerv1connect.NewContainerServiceClient(c.HTTPClient, c.BaseURL)
	}
	vms := client(conn(ID, kvmConfig(t, nil)))
	containers := client(conn("c/container", map[string]any{"namespace": kvmNamespace, "cgroupParent": "/kild-runtime-test", "containerdAddress": kvmEnv(t, "KILD_TEST_CONTAINERD"), "logPollMs": 50}))

	const env = "kvm-names"
	nw, err := net.EnsureNetwork(ctx, connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: &networkv1.NetworkSpec{Id: env, EnvironmentId: env, Ipv4: true, Ipv6: true}}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = net.DeleteNetwork(context.WithoutCancel(ctx), connect.NewRequest(&networkv1.DeleteNetworkRequest{Id: env, Force: true}))
	})
	dns := nw.Msg.Network.Dns
	if dns == "" {
		dns = nw.Msg.Network.GatewayIpv4
	}
	start := func(c containerv1connect.ContainerServiceClient, name string) string {
		t.Helper()
		s := probeSpec(name, "serve")
		at, err := net.Attach(ctx, connect.NewRequest(&networkv1.AttachRequest{NetworkId: env, WorkloadId: s.WorkloadId, Aliases: []string{name}, Kind: networkv1.AttachmentKind_ATTACHMENT_KIND_NETNS}))
		if err != nil {
			t.Fatal(err)
		}
		s.Network = &containerv1.NetworkJoin{NetnsPath: at.Msg.Attachment.NetnsPath, DnsServers: []string{dns}, Hostname: name}
		res, err := c.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: s}))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			bg := context.WithoutCancel(ctx)
			if t.Failed() {
				for _, cmd := range []string{"ip -br addr", "ip route", "ip neigh", "nft list ruleset"} {
					out, err := tool(bg, "", "nsenter", append([]string{"--net=" + s.Network.NetnsPath}, strings.Fields(cmd)...)...)
					t.Logf("%s, %s: %v\n%s", name, cmd, err, out)
				}
			}
			_, _ = c.Stop(bg, connect.NewRequest(&containerv1.StopRequest{Handle: res.Msg.Workload.Handle}))
			_, _ = c.Delete(bg, connect.NewRequest(&containerv1.DeleteRequest{Handle: res.Msg.Workload.Handle}))
		})
		return res.Msg.Workload.Handle
	}
	get := func(c containerv1connect.ContainerServiceClient, from, to string) error {
		s := c.Exec(ctx)
		defer func() { _ = s.CloseRequest(); _ = s.CloseResponse() }()
		if err := s.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Start{Start: &containerv1.ExecStart{Handle: from, Command: []string{"/probe", "get", "http://" + to + ".internal:8080/"}}}}); err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		var out strings.Builder
		for {
			res, err := s.Receive()
			if err != nil {
				return err
			}
			out.Write(res.GetStdout())
			out.Write(res.GetStderr())
			if _, ok := res.Msg.(*containerv1.ExecResponse_ExitCode); ok {
				if out.String() != "this is "+to {
					return fmt.Errorf("the answer is %q", out.String())
				}
				return nil
			}
		}
	}
	vm, other, ctr := start(vms, "in-a-vm"), start(vms, "in-another"), start(containers, "in-a-container")
	for _, c := range []struct {
		c        containerv1connect.ContainerServiceClient
		from, to string
	}{{containers, ctr, "in-a-vm"}, {vms, vm, "in-a-container"}, {vms, vm, "in-another"}, {vms, other, "in-a-vm"}} {
		var err error
		for end := time.Now().Add(40 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
			if err = get(c.c, c.from, c.to); err == nil {
				break
			}
		}
		if err != nil {
			t.Errorf("%s does not reach %s: %v", c.from, c.to, err)
		}
	}
}

// importProbe puts an image of one file into the test's containerd.
func importProbe(t *testing.T) {
	t.Helper()
	b, err := os.ReadFile(kvmEnv(t, "KILD_TEST_PROBE"))
	if err != nil {
		t.Fatal(err)
	}
	cl, err := containerd.New(kvmEnv(t, "KILD_TEST_CONTAINERD"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cl.Close() }()
	ctx := namespaces.WithNamespace(t.Context(), kvmNamespace)
	if _, err := cl.GetImage(ctx, probeImage); err == nil {
		return
	}
	var layer bytes.Buffer
	w := tar.NewWriter(&layer)
	if err := errors.Join(w.WriteHeader(&tar.Header{Name: "probe", Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(b))}), second(w.Write(b)), w.Close()); err != nil {
		t.Fatal(err)
	}
	put := func(kind string, data []byte, refs map[string]string) ocispec.Descriptor {
		t.Helper()
		d := ocispec.Descriptor{MediaType: kind, Digest: digest.FromBytes(data), Size: int64(len(data))}
		if err := content.WriteBlob(ctx, cl.ContentStore(), "kild-test-"+d.Digest.String(), bytes.NewReader(data), d, content.WithLabels(refs)); err != nil && !errdefs.IsAlreadyExists(err) {
			t.Fatal(err)
		}
		return d
	}
	encode := func(v any) []byte {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	ctx, done, err := cl.WithLease(ctx) // nothing refers to a blob until the image does
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = done(ctx) }()
	ld := put(ocispec.MediaTypeImageLayer, layer.Bytes(), nil)
	cd := put(ocispec.MediaTypeImageConfig, encode(ocispec.Image{Platform: ocispec.Platform{OS: "linux", Architecture: thisHost().arch},
		Config: ocispec.ImageConfig{Entrypoint: []string{"/probe"}}, RootFS: ocispec.RootFS{Type: "layers", DiffIDs: []digest.Digest{ld.Digest}}}), nil)
	md := put(ocispec.MediaTypeImageManifest, encode(ocispec.Manifest{Versioned: specv.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest, Config: cd, Layers: []ocispec.Descriptor{ld}}),
		map[string]string{"containerd.io/gc.ref.content.config": cd.Digest.String(), "containerd.io/gc.ref.content.l.0": ld.Digest.String()})
	img, err := cl.ImageService().Create(ctx, images.Image{Name: probeImage, Target: md})
	if err == nil {
		err = containerd.NewImage(cl, img).Unpack(ctx, "") // for c/container, which pulls one that is not
	}
	if err != nil {
		t.Fatal(err)
	}
}
