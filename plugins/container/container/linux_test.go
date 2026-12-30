//go:build linux

package container

// Integration tests against a real containerd. They run only when
// KILD_TEST_CONTAINERD is 1 or the path of a containerd socket (as root, on a
// host with containerd, crun or runc and cgroup v2; scripts/test-root.sh does it
// all). Everything they create is prefixed kild-runtime-test and removed.
//
//	KILD_TEST_CONTAINERD=1 KILD_TEST_C_CONTAINER=/path/to/c-container ./container.test -test.v

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/image"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	"github.com/lu2000luk/kild/plugins/volume/dir"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/test/conformance"
)

const testNS = "kild-runtime-test"

func needContainerd(t *testing.T) {
	if os.Getenv("KILD_TEST_CONTAINERD") == "" {
		t.Skip("set KILD_TEST_CONTAINERD=1, or to a containerd socket, to run against containerd (root, Linux)")
	}
}

// TestMain: the backend of the live tests runs in this binary, so containerd's
// shim starts it as the workloads' logging driver, as it does c-container.
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == LogDriverArg {
		RunLogDriver(os.Args[2])
	}
	os.Exit(m.Run())
}

func testCfg(t *testing.T, volRoot string) json.RawMessage {
	cfg := map[string]any{"namespace": testNS, "cgroupParent": "/kild-runtime-test", "volumeRoot": volRoot,
		"logPollMs": 50, "eventRetryMs": 200}
	if sock := os.Getenv("KILD_TEST_CONTAINERD"); sock != "1" {
		cfg["containerdAddress"] = sock
	}
	raw, _ := json.Marshal(cfg)
	return raw
}

// TestConformanceContainerd runs the container suite against c/container in
// process mode, so the restart scenario kills a real process.
func TestConformanceContainerd(t *testing.T) {
	needContainerd(t)
	bin := os.Getenv("KILD_TEST_C_CONTAINER")
	if bin == "" {
		t.Skip("set KILD_TEST_C_CONTAINER to the c-container binary")
	}
	vol := filepath.Join("/var/lib", "kild-runtime-test-vol")
	_ = os.MkdirAll(vol, 0o711)
	defer func() { _ = os.RemoveAll(vol) }()
	results, err := conformance.Run(context.Background(), conformance.Options{Kind: "container", Config: testCfg(t, vol),
		Definition: component.Definition{ID: ID, Mode: component.ModeProcess, Binary: bin}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

// startBackend runs c/container in this process. set changes it before it starts.
func startBackend(t *testing.T, volRoot string, set ...func(b *backend, cfg map[string]any)) *backend {
	t.Helper()
	b := newBackend(&sdk.Env{InstanceID: "test", StateDir: t.TempDir(), Logger: slog.New(slog.NewTextHandler(os.Stderr, nil))})
	defaults := map[string]any{}
	raw, _ := json.Marshal(testConfig(t))
	_ = json.Unmarshal(raw, &defaults)
	var over map[string]any
	_ = json.Unmarshal(testCfg(t, volRoot), &over)
	for k, v := range over {
		defaults[k] = v
	}
	for _, f := range set {
		f(b, defaults)
	}
	raw, _ = json.Marshal(defaults)
	if err := b.configure(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.close)
	return b
}

func statUID(fi os.FileInfo) uint32 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return st.Uid
	}
	return 0
}

func waitRunning(t *testing.T, b *backend, handle string) *containerv1.Workload {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		list, _ := b.listAll(context.Background(), nil)
		for _, w := range list {
			if w.Handle == handle {
				if w.State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
					return w
				}
				if w.State == containerv1.WorkloadState_WORKLOAD_STATE_FAILED {
					t.Fatalf("workload failed: %s", w.Message)
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("workload %s never ran", handle)
	return nil
}

func capEff(t *testing.T, pid uint32) uint64 {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(l, "CapEff:"); ok {
			n, _ := strconv.ParseUint(strings.TrimSpace(v), 16, 64)
			return n
		}
	}
	return 0
}

// capBits are the Linux capability numbers of allowedCaps (capability.h).
var capBits = map[string]uint{"CAP_CHOWN": 0, "CAP_DAC_OVERRIDE": 1, "CAP_FOWNER": 3, "CAP_FSETID": 4, "CAP_KILL": 5, "CAP_SETGID": 6,
	"CAP_SETUID": 7, "CAP_SETPCAP": 8, "CAP_NET_BIND_SERVICE": 10, "CAP_NET_RAW": 13, "CAP_SYS_CHROOT": 18, "CAP_MKNOD": 27,
	"CAP_AUDIT_WRITE": 29, "CAP_SETFCAP": 31}

// TestHostileLive runs the corpus's worst case for real (root user, a volume,
// every hint) and inspects the process on the host.
func TestHostileLive(t *testing.T) {
	needContainerd(t)
	volRoot := t.TempDir()
	b := startBackend(t, volRoot)
	ctx := context.Background()
	// A volume made the way v/dir makes it, leased to the workload.
	if err := os.MkdirAll(dir.DataPath(volRoot, "hostile-vol"), 0o755); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(dir.Meta{VolumeID: "hostile-vol", Generation: 1, Lease: &dir.LeaseMeta{WorkloadID: "kild-runtime-test-hostile", Generation: 1}})
	_ = os.WriteFile(filepath.Join(volRoot, "hostile-vol", "meta.json"), meta, 0o600)

	spec := &containerv1.WorkloadSpec{WorkloadId: "kild-runtime-test-hostile", Image: &containerv1.Image{Ref: "docker.io/library/alpine:3.20"},
		Process:      &containerv1.Process{Command: []string{"sh", "-c", "touch /data/proof && sleep 3600"}, User: "0:0"},
		Mounts:       []*containerv1.Mount{{VolumeId: "hostile-vol", Path: "/data", LeaseGeneration: 1}},
		RuntimeHints: map[string]string{"container/privileged": "true", "docker/privileged": "true"},
		Resources:    &containerv1.Resources{MemoryBytes: 64 << 20}}
	res, err := b.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: spec}))
	if err != nil {
		t.Fatal(err)
	}
	h := res.Msg.Workload.Handle
	t.Cleanup(func() { _, _ = b.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: h})) })
	waitRunning(t, b, h)
	_, task, err := b.task(ctx, h)
	if err != nil || task == nil {
		t.Fatalf("task: %v", err)
	}
	pid := task.Pid()

	checkProcess(t, "hostile", pid)
	// The volume works, and its file belongs to the workload's ID range, not host root.
	deadline := time.Now().Add(10 * time.Second)
	var st os.FileInfo
	for time.Now().Before(deadline) {
		if st, err = os.Stat(filepath.Join(dir.DataPath(volRoot, "hostile-vol"), "proof")); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("workload could not write to its volume: %v", err)
	}
	if uid := statUID(st); uid < 65536 {
		t.Errorf("volume file owned by host uid %d", uid)
	}
}

// checkProcess inspects a workload process from the host.
func checkProcess(t *testing.T, name string, pid uint32) {
	t.Helper()
	var allowed uint64
	for _, c := range allowedCaps {
		allowed |= 1 << capBits[c]
	}
	if eff := capEff(t, pid); eff&^allowed != 0 {
		t.Errorf(name+": effective capabilities %#x exceed the allowlist %#x", eff, allowed)
	}
	for _, ns := range []string{"pid", "net", "mnt", "ipc", "uts", "cgroup", "user"} {
		self, _ := os.Readlink("/proc/self/ns/" + ns)
		theirs, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/%s", pid, ns))
		if err != nil || theirs == self {
			t.Errorf(name+": %s namespace shared with the host (%s, %v)", ns, theirs, err)
		}
	}
	uidMap, _ := os.ReadFile(fmt.Sprintf("/proc/%d/uid_map", pid))
	if f := strings.Fields(string(uidMap)); len(f) < 3 || f[0] != "0" || f[1] == "0" {
		t.Errorf(name+": root inside maps to host root: uid_map %q", uidMap)
	}
	status, _ := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if !strings.Contains(string(status), "NoNewPrivs:\t1") || !strings.Contains(string(status), "Seccomp:\t2") {
		t.Errorf(name+": no-new-privileges or seccomp missing:\n%s", status)
	}
}

// TestHostileCorpusLive runs every corpus service that passes validation and
// inspects the real process: none of them gets privileges.
func TestHostileCorpusLive(t *testing.T) {
	needContainerd(t)
	b := startBackend(t, t.TempDir())
	ctx := context.Background()
	files, _ := filepath.Glob("testdata/hostile/*.yaml")
	ran := 0
	for _, f := range files {
		for name, s := range fromCompose(t, f) {
			label := filepath.Base(f) + "/" + name
			if d := validate(s, *b.cfg.Get()); len(d.Errors) > 0 {
				t.Logf("%s: refused before deploy (%s)", label, d.Errors[0].Message)
				continue
			}
			s.WorkloadId = "kild-runtime-test-" + name
			s.Resources = &containerv1.Resources{MemoryBytes: 64 << 20}
			res, err := b.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: s}))
			if err != nil {
				t.Fatalf("%s: %v", label, err)
			}
			h := res.Msg.Workload.Handle
			waitRunning(t, b, h)
			_, task, err := b.task(ctx, h)
			if err != nil || task == nil {
				t.Fatalf("%s: task: %v", label, err)
			}
			checkProcess(t, label, task.Pid())
			_, _ = b.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: h}))
			ran++
		}
	}
	if ran == 0 {
		t.Fatal("no corpus service ran")
	}
	t.Logf("%d corpus services ran unprivileged", ran)
}

// TestWakeLive is what a wake asks of containerd (D373): a service is seen
// healthy soon after it is, its image outlives a prune while it sleeps, and
// once the image is gone the wake pulls it and says so.
func TestWakeLive(t *testing.T) {
	needContainerd(t)
	b := startBackend(t, t.TempDir())
	ctx := context.Background()
	const ref = "docker.io/library/alpine:3.20"
	wake := func(what string) (time.Duration, *containerv1.Workload) {
		t.Helper()
		spec := &containerv1.WorkloadSpec{WorkloadId: "kild-runtime-test-wake", Image: &containerv1.Image{Ref: ref},
			Process: &containerv1.Process{Command: []string{"sh", "-c", "sleep 0.5; touch /tmp/ready; exec sleep 3600"}},
			Health:  &containerv1.HealthCheck{Probe: &containerv1.HealthCheck_Exec{Exec: "test -f /tmp/ready"}, IntervalMs: 2000}}
		began := time.Now()
		res, err := b.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: spec, PreferLocalImage: true}))
		if err != nil {
			t.Fatal(err)
		}
		h := res.Msg.Workload.Handle
		defer func() { _, _ = b.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: h})) }() // asleep again
		for {
			w := waitRunning(t, b, h)
			if w.Health == containerv1.Health_HEALTH_HEALTHY {
				took := time.Since(began).Round(10 * time.Millisecond)
				t.Logf("%s: healthy %s after the wake began, pull %v", what, took, w.Pull)
				return took, w
			}
			if time.Since(began) > 90*time.Second {
				t.Fatalf("%s: never healthy: %v", what, w)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	wake("the first start") // pulls, unless the script did
	if took, _ := wake("a wake"); took > 5*time.Second {
		t.Errorf("a wake took %s; before D373 it was 10 s and more", took)
	}
	has := func() bool {
		list, err := b.images.List(ctx)
		return err != nil || slices.ContainsFunc(list, func(in image.Info) bool { return in.Ref == ref })
	}
	if _, _, _, err := b.images.Prune(ctx, []string{ref}, 0, false); err != nil || !has() {
		t.Fatalf("a prune took the image of a sleeping service (%v)", err)
	}
	if _, _, _, err := b.images.Prune(ctx, nil, 0, false); err != nil || has() {
		t.Fatalf("the image is still there (%v)", err)
	}
	if _, w := wake("a wake without its image"); w.Pull == nil {
		t.Error("the wake pulled and did not say so")
	}
}

// TestStopSignalLive: without a signal in the spec a process gets the one its image names (nginx: SIGQUIT).
func TestStopSignalLive(t *testing.T) {
	needContainerd(t)
	b := startBackend(t, t.TempDir())
	for signal, want := range map[string]int32{"": 3, "SIGTERM": 4} {
		res, err := b.Apply(t.Context(), connect.NewRequest(&containerv1.ApplyRequest{PreferLocalImage: true, Spec: &containerv1.WorkloadSpec{WorkloadId: "kild-runtime-test-stop" + strings.ToLower(signal),
			Image: &containerv1.Image{Ref: "docker.io/library/nginx:1.27-alpine"}, Stop: &containerv1.StopPolicy{Signal: signal, GracePeriodMs: 20_000},
			Process: &containerv1.Process{Entrypoint: []string{"/bin/sh", "-c"}, Command: []string{"trap 'exit 3' QUIT; trap 'exit 4' TERM; touch /tmp/up; while :; do sleep 0.1; done"}}}}))
		if err != nil {
			t.Fatal(err)
		}
		h := res.Msg.Workload.Handle
		defer func() {
			_, _ = b.Delete(context.Background(), connect.NewRequest(&containerv1.DeleteRequest{Handle: h}))
		}()
		waitRunning(t, b, h)
		if _, _, _, err := b.runTool(t.Context(), h, nil, nil, "sh", "-c", "until [ -e /tmp/up ]; do sleep 0.1; done"); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: h})); err != nil {
			t.Fatal(err)
		}
		var w *containerv1.Workload
		for end := time.Now().Add(30 * time.Second); w.GetState() != containerv1.WorkloadState_WORKLOAD_STATE_EXITED; time.Sleep(50 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("it is %s", w.GetState())
			}
			list, _ := b.listAll(t.Context(), nil)
			if i := slices.IndexFunc(list, func(w *containerv1.Workload) bool { return w.Handle == h }); i >= 0 {
				w = list[i]
			}
		}
		if w.ExitCode != want {
			t.Errorf("with the signal %q it ended with %d, want %d", signal, w.ExitCode, want)
		}
	}
}

// TestExecInputLive: a command that reads to the end of its input ends (every
// restore of a dump is one), and an input that broke off is never the end.
func TestExecInputLive(t *testing.T) {
	needContainerd(t)
	b := startBackend(t, t.TempDir())
	res, err := b.Apply(t.Context(), connect.NewRequest(&containerv1.ApplyRequest{PreferLocalImage: true, Spec: &containerv1.WorkloadSpec{WorkloadId: "kild-runtime-test-input",
		Image: &containerv1.Image{Ref: "docker.io/library/alpine:3.20"}, Process: &containerv1.Process{Command: []string{"sleep", "3600"}}}}))
	if err != nil {
		t.Fatal(err)
	}
	h := res.Msg.Workload.Handle
	defer func() {
		_, _ = b.Delete(context.Background(), connect.NewRequest(&containerv1.DeleteRequest{Handle: h}))
	}()
	waitRunning(t, b, h)
	run := func(limit time.Duration, in io.Reader, script string) (string, error) {
		ctx, cancel := context.WithTimeout(t.Context(), limit)
		defer cancel()
		out, _, _, err := b.runTool(ctx, h, in, nil, "sh", "-c", script)
		return strings.TrimSpace(string(out)), err
	}
	const size = 3 << 20 // more than the pipes on the way hold
	if out, err := run(30*time.Second, bytes.NewReader(make([]byte, size)), "wc -c"); err != nil || out != strconv.Itoa(size) {
		t.Fatalf("%q %v", out, err)
	}
	broken := io.MultiReader(strings.NewReader("half"), iotest.ErrReader(errors.New("the connection broke")))
	if out, err := run(2*time.Second, broken, "cat >/tmp/half && touch /tmp/whole"); err == nil {
		t.Fatalf("a broken input counted as a whole one: %q", out)
	}
	if out, err := run(30*time.Second, nil, "cat /tmp/half; ls /tmp/whole 2>/dev/null"); err != nil || out != "half" {
		t.Fatalf("%q %v", out, err)
	}
	// Over the wire only close_stdin ends it: a stream can also end because the other side is gone.
	mux := http.NewServeMux()
	mux.Handle(containerv1connect.NewContainerServiceHandler(b))
	srv := httptest.NewUnstartedServer(mux)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	for name, limit := range map[string]time.Duration{"closed": 30 * time.Second, "cut": 2 * time.Second} { // cut: it waits for more
		ctx, cancel := context.WithTimeout(t.Context(), limit)
		st := containerv1connect.NewContainerServiceClient(srv.Client(), srv.URL).Exec(ctx)
		msgs := []*containerv1.ExecRequest{
			{Msg: &containerv1.ExecRequest_Start{Start: &containerv1.ExecStart{Handle: h, Command: []string{"sh", "-c", "cat >/dev/null && touch /tmp/" + name}}}},
			{Msg: &containerv1.ExecRequest_Stdin{Stdin: []byte("half")}},
		}
		if name == "closed" {
			msgs = append(msgs, &containerv1.ExecRequest{Msg: &containerv1.ExecRequest_CloseStdin{CloseStdin: true}})
		}
		for _, m := range msgs {
			if err := st.Send(m); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}
		_ = st.CloseRequest()
		for err := error(nil); err == nil; {
			_, err = st.Receive()
		}
		_ = st.CloseResponse()
		cancel()
	}
	if out, err := run(30*time.Second, nil, "ls /tmp/closed /tmp/cut 2>/dev/null"); err != nil || out != "/tmp/closed" {
		t.Fatalf("commands that saw a whole input: %q %v", out, err)
	}
}
