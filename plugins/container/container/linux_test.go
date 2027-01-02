//go:build linux

package container

// Integration tests against a real containerd. They run only when
// KILD_TEST_CONTAINERD is 1 or the path of a containerd socket (as root, on a
// host with containerd, crun or runc and cgroup v2; scripts/test-root.sh does it
// all). Everything they create is prefixed kild-runtime-test and removed.
//
//	KILD_TEST_CONTAINERD=1 KILD_TEST_C_CONTAINER=/path/to/c-container ./container.test -test.v

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"connectrpc.com/connect"
	"github.com/opencontainers/go-digest"

	"github.com/oxums/kild/core/component"
	"github.com/oxums/kild/core/gpu"
	"github.com/oxums/kild/core/image"
	"github.com/oxums/kild/core/telemetry/cgroup"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	"github.com/oxums/kild/gen/kild/container/v1/containerv1connect"
	"github.com/oxums/kild/plugins/volume/dir"
	sdk "github.com/oxums/kild/sdk/go"
	"github.com/oxums/kild/test/conformance"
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

// TestPauseLive is what a paused service asks of the kernel and containerd
// (D466): nothing runs and nothing is lost, only what somebody waits for wakes
// it, and it still ends in an orderly way.
// A registry that is said to have a layer of the base image sends other bytes, as many as
// it should (D506). containerd keeps them and fails on them in every pull from then on, also
// after the agent was killed. The image must start all the same, as soon as one has the layer.
func TestWrongLayerLive(t *testing.T) {
	needContainerd(t)
	blobs, manifests := map[string][]byte{}, map[string][]byte{}
	var spoilt string // the layer that comes wrong
	registry := func() (host string, wrong *atomic.Bool, asked *atomic.Int32) {
		wrong, asked = &atomic.Bool{}, &atomic.Int32{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			name := req.URL.Path[strings.LastIndexByte(req.URL.Path, '/')+1:]
			if m, ok := manifests[name]; ok {
				w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
				w.Header().Set("Docker-Content-Digest", digest.FromBytes(m).String())
				http.ServeContent(w, req, "", time.Time{}, bytes.NewReader(m))
				return
			}
			b, ok := blobs[name]
			if !ok {
				http.NotFound(w, req)
				return
			}
			if name == spoilt {
				if asked.Add(1); wrong.Load() {
					b = bytes.Repeat([]byte("x"), len(b))
				}
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			http.ServeContent(w, req, "", time.Time{}, bytes.NewReader(b))
		}))
		t.Cleanup(srv.Close)
		return strings.TrimPrefix(srv.URL, "http://"), wrong, asked
	}
	own, ownWrong, ownAsked := registry()
	hub, hubWrong, hubAsked := registry()
	hubWrong.Store(true)
	// pushed is a new image, and where its first layer is said to be too.
	pushed := func(tag string) (string, *image.Sources) {
		t.Helper()
		var layers []string
		for _, what := range []string{"base", "app"} {
			var b bytes.Buffer
			w := tar.NewWriter(&b)
			data := fmt.Sprint(what, tag, time.Now().UnixNano()) // not there from the last run
			if err := w.WriteHeader(&tar.Header{Name: what, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write([]byte(data)); err != nil || w.Close() != nil {
				t.Fatal(err)
			}
			dg := digest.FromBytes(b.Bytes()).String()
			blobs[dg] = b.Bytes()
			layers = append(layers, dg)
		}
		spoilt = layers[0]
		cfg := fmt.Appendf(nil, `{"architecture":%q,"os":"linux","rootfs":{"type":"layers","diff_ids":[%q,%q]}}`, runtime.GOARCH, layers[0], layers[1])
		blobs[digest.FromBytes(cfg).String()] = cfg
		m := fmt.Appendf(nil, `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},"layers":[`+
			`{"mediaType":"application/vnd.oci.image.layer.v1.tar","digest":%q,"size":%d},{"mediaType":"application/vnd.oci.image.layer.v1.tar","digest":%q,"size":%d}]}`,
			digest.FromBytes(cfg), len(cfg), layers[0], len(blobs[layers[0]]), layers[1], len(blobs[layers[1]]))
		manifests[tag], manifests[digest.FromBytes(m).String()] = m, m
		return own + "/kild-runtime-test/app:" + tag, &image.Sources{Layers: map[string]string{layers[0]: hub + "/library/base"}, Wait: 5 * time.Second, Retry: time.Hour}
	}
	start := func() *backend {
		return startBackend(t, t.TempDir(), func(_ *backend, cfg map[string]any) { // else it is not asked: it is not on the internet
			cfg["registries"] = []any{map[string]any{"host": hub, "insecure": true}}
		})
	}
	whole := func(b *backend, ref string, from *image.Sources) {
		t.Helper()
		t.Cleanup(func() { _ = b.images.Remove(context.Background(), ref) })
		img, err := b.images.EnsureFrom(t.Context(), ref, "", nil, from, nil)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := img.IsUnpacked(t.Context(), testConfig(t).Snapshotter); err != nil || !ok {
			t.Fatalf("it cannot start: %v, %v", ok, err)
		}
	}

	b := start()
	ref, from := pushed("one")
	whole(b, ref, from)
	if hubAsked.Load() == 0 || ownAsked.Load() == 0 {
		t.Errorf("the base image's registry was asked %d times, and the image's own %d times", hubAsked.Load(), ownAsked.Load())
	}

	ref, from = pushed("two")
	ownWrong.Store(true)
	if _, err := b.images.EnsureFrom(t.Context(), ref, "", nil, from, nil); err == nil {
		t.Fatal("an image with wrong bytes")
	}
	ownWrong.Store(false)
	whole(start(), ref, nil) // the agent starts again, and the setting is off
}

func TestPauseLive(t *testing.T) {
	needContainerd(t)
	b := startBackend(t, t.TempDir())
	ctx := t.Context()
	res, err := b.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{PreferLocalImage: true, Spec: &containerv1.WorkloadSpec{WorkloadId: "kild-runtime-test-pause",
		Image: &containerv1.Image{Ref: "docker.io/library/alpine:3.20"}, Stop: &containerv1.StopPolicy{Signal: "SIGTERM", GracePeriodMs: 20_000},
		Health:  &containerv1.HealthCheck{Probe: &containerv1.HealthCheck_Exec{Exec: "true"}, IntervalMs: 300, Continuous: true},
		Process: &containerv1.Process{Command: []string{"sh", "-c", `trap 'exit 7' TERM; nc -lk -p 8080 -e cat & nc -lu -p 5353 >/tmp/udp & i=0; while :; do i=$((i+1)); echo $i >/tmp/n; sleep 0.05; done`}}}}))
	if err != nil {
		t.Fatal(err)
	}
	h := res.Msg.Workload.Handle
	defer func() {
		_, _ = b.Delete(context.Background(), connect.NewRequest(&containerv1.DeleteRequest{Handle: h}))
	}()
	waitRunning(t, b, h)
	_, task, err := b.task(ctx, h)
	if err != nil || task == nil {
		t.Fatal(err)
	}
	pid := int(task.Pid())
	count := func() string {
		s, _ := os.ReadFile(fmt.Sprintf("/proc/%d/root/tmp/n", pid))
		return strings.TrimSpace(string(s))
	}
	until := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("never: %s", what)
			}
		}
	}
	pause := func() (*containerv1.Workload, error) {
		res, err := b.Pause(ctx, connect.NewRequest(&containerv1.PauseRequest{Handle: h, QuietMs: 200}))
		if err != nil {
			return nil, err
		}
		return res.Msg.Workload, nil
	}
	paused := func() *containerv1.Workload {
		t.Helper()
		list, err := b.List(ctx, connect.NewRequest(&containerv1.ListRequest{Paused: true}))
		if err != nil || len(list.Msg.Workloads) != 1 {
			t.Fatalf("the paused ones: %v (%v)", list, err)
		}
		return list.Msg.Workloads[0]
	}
	goOn := func() {
		t.Helper()
		if _, err := b.Unpause(ctx, connect.NewRequest(&containerv1.UnpauseRequest{Handle: h})); err != nil {
			t.Fatal(err)
		}
	}
	dial := func() net.Conn {
		t.Helper()
		c, err := dialInNetns(ctx, pid, "127.0.0.1:8080")
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(20 * time.Second))
		return c
	}
	echo := func(c net.Conn, s string) {
		t.Helper()
		buf := make([]byte, len(s))
		if _, err := c.Write([]byte(s)); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(c, buf); err != nil || string(buf) != s {
			t.Fatalf("it answered %q (%v), want %q", buf, err, s)
		}
	}

	var kept net.Conn
	until("it listens", func() bool {
		kept, err = dialInNetns(ctx, pid, "127.0.0.1:8080")
		return err == nil
	})
	defer func() { _ = kept.Close() }()
	_ = kept.(*net.TCPConn).SetKeepAliveConfig(net.KeepAliveConfig{Enable: true, Idle: time.Second, Interval: time.Second, Count: 5})
	echo(kept, "before")
	if _, err := pause(); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("a pause right after traffic: %v", err)
	}
	var first *containerv1.Workload
	until("it is at rest", func() bool { first, err = pause(); return err == nil }) // its health command may just run
	if first.Health != containerv1.Health_HEALTH_UNSPECIFIED {
		t.Errorf("a paused workload's health is unknown, not %s", first.Health)
	}
	used := func() cgroup.Sample { // what its graphs show
		t.Helper()
		ctr, _, err := b.task(ctx, h)
		if err != nil {
			t.Fatal(err)
		}
		_, s, ok := b.sampleOne(ctx, ctr)
		if !ok {
			t.Fatal("a paused workload has no metrics")
		}
		return s.cg
	}
	still, before := count(), used()
	time.Sleep(3 * time.Second) // keepalives come meanwhile
	if now := used(); now.CPUUsageUsec-before.CPUUsageUsec > 10_000 || now.MemoryBytes == 0 {
		t.Errorf("a paused workload used %d us of CPU in 3 s, and has %d bytes of memory", now.CPUUsageUsec-before.CPUUsageUsec, now.MemoryBytes)
	}
	if w := paused(); count() != still || w.Wanted || w.PausedAtMs != first.PausedAtMs {
		t.Fatalf("after 3 s: count %s, was %s; %v", count(), still, w)
	}

	// Update writes all labels back as it read them, so it waits for a pause that is under way: it would take its mark away.
	unlock, updated := b.pauseLock(h), make(chan error, 1)
	go func() {
		_, err := b.Update(ctx, connect.NewRequest(&containerv1.UpdateRequest{Handle: h, Resources: first.GetSpec().GetResources()}))
		updated <- err
	}()
	select {
	case err := <-updated:
		t.Errorf("an Update went through in the middle of a pause: %v", err)
		updated <- nil
	case <-time.After(time.Second):
	}
	unlock()
	if err := <-updated; err != nil {
		t.Fatal(err)
	}
	if w := paused(); w.PausedAtMs != first.PausedAtMs || count() != still {
		t.Fatalf("after an Update: count %s, was %s; %v", count(), still, w)
	}

	// The process of Kild ends, and another one finds it: still paused, and nothing asks it.
	b2 := startBackend(t, t.TempDir())
	b2.mu.Lock()
	asks := b2.probes[h] != nil
	b2.mu.Unlock()
	if w := paused(); asks || w.PausedAtMs != first.PausedAtMs || count() != still {
		t.Fatalf("after a restart: asks its health %v, %v", asks, w)
	}

	// A request on the connection it kept wakes it, and gets its answer.
	if _, err := kept.Write([]byte("after")); err != nil {
		t.Fatal(err)
	}
	until("data on an old connection wakes it", func() bool { return paused().Wanted })
	goOn()
	buf := make([]byte, 5)
	if _, err := io.ReadFull(kept, buf); err != nil || string(buf) != "after" {
		t.Fatalf("the answer after the pause: %q (%v)", buf, err)
	}
	until("it counts on", func() bool { return count() != still })
	until("its health is asked again", func() bool {
		list, _ := b.listAll(ctx, nil)
		return slices.ContainsFunc(list, func(w *containerv1.Workload) bool {
			return w.Handle == h && w.Health == containerv1.Health_HEALTH_HEALTHY
		})
	})

	// A command somebody runs in it is not left hanging.
	ctr, _, err := b.task(ctx, h)
	if err != nil {
		t.Fatal(err)
	}
	began, ended := make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := b.runProcess(ctx, ctr, task, []string{"sleep", "2"}, nil, false, 0, 0, nil, io.Discard, io.Discard, func(resizer) { close(began) })
		ended <- err
	}()
	<-began
	if _, err := pause(); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "a command runs in it") {
		t.Fatalf("a pause while a command runs: %v", err)
	}
	if err := <-ended; err != nil {
		t.Fatal(err)
	}

	// One with a GPU is stopped instead: it would keep its card.
	label := func(v string) {
		t.Helper()
		if _, err := ctr.SetLabels(ctx, map[string]string{gpu.Label: v}); err != nil {
			t.Fatal(err)
		}
	}
	label("some card")
	if _, err := pause(); connect.CodeOf(err) != connect.CodeUnimplemented || !strings.Contains(err.Error(), "has a GPU") {
		t.Fatalf("a pause with a GPU: %v", err)
	}
	label("")

	// A new connection wakes it; one that hangs up does not.
	until("it is at rest again", func() bool { _, err = pause(); return err == nil })
	_ = kept.Close()
	time.Sleep(200 * time.Millisecond)
	if paused().Wanted {
		t.Error("a far end that hung up wakes it")
	}
	c := dial()
	until("a new connection wakes it", func() bool { return paused().Wanted })
	goOn()
	echo(c, "new")
	_ = c.Close()

	// So does a packet on a UDP port.
	until("it is at rest again", func() bool { _, err = pause(); return err == nil })
	u, err := nsDial(ctx, uint32(pid), "udp", "127.0.0.1:5353") //nolint:gosec // a pid
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = u.Close() }()
	_, _ = u.Write([]byte("hello"))
	until("a UDP packet wakes it", func() bool { return paused().Wanted })
	goOn()

	// Somebody lets it go on with ctr: it is listed, and not as paused.
	until("it is at rest again", func() bool { _, err = pause(); return err == nil })
	if err := task.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	if w := paused(); w.PausedAtMs != 0 {
		t.Errorf("resumed by hand, and still paused since %d", w.PausedAtMs)
	}

	// Paused by hand as well: a stop still asks it, and it answers.
	if err := task.Pause(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Stop(ctx, connect.NewRequest(&containerv1.StopRequest{Handle: h})); err != nil {
		t.Fatal(err)
	}
	until("it stopped", func() bool {
		list, _ := b.listAll(ctx, nil)
		for _, w := range list {
			if w.Handle == h && w.State == containerv1.WorkloadState_WORKLOAD_STATE_EXITED {
				if w.ExitCode != 7 {
					t.Errorf("it ended with %d, want 7: it was killed without being asked", w.ExitCode)
				}
				return true
			}
		}
		return false
	})
}
