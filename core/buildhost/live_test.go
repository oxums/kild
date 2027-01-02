//go:build linux

package buildhost

// Builds in namespaces of their own with a real BuildKit (fact F35). It needs
// root, cgroups v2 and the network: just test-root nodebuilds

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/sys/unix"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/telemetry/cgroup"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
	_ "github.com/lu2000luk/kild/plugins/builder/dockerfile"
	_ "github.com/lu2000luk/kild/plugins/builder/nixpacks"
	_ "github.com/lu2000luk/kild/plugins/builder/railpack"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// TestMain lets this program be what the agent starts, and an agent to kill.
func TestMain(m *testing.M) {
	if len(os.Args) > 2 {
		var err error
		switch os.Args[1] {
		case "build-init":
			err = Init(os.Args[2:])
		case "component":
			f, _ := sdk.Builtin(os.Args[2])
			sdk.Main(f)
		case "agent-to-kill":
			err = agentToKill(os.Args[2], os.Args[3], os.Args[4])
		default:
			os.Exit(m.Run())
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

const liveUID = 4_000_000_000

func liveHost(dir, group string, server http.RoundTripper, log *slog.Logger) *Host {
	exe, _ := os.Executable()
	is := func(d time.Duration) func() time.Duration { return func() time.Duration { return d } }
	return New(Options{Dir: dir, Cgroup: group, Server: server, Log: log, Init: []string{exe, "build-init"}, Builder: []string{exe, "component"},
		FirstUID: func() uint32 { return liveUID }, Stop: is(15 * time.Second), Start: is(time.Minute), Look: is(200 * time.Millisecond), Peer: peerOf})
}

func peerOf(c net.Conn) (uid int, ok bool) {
	raw, err := c.(*net.UnixConn).SyscallConn()
	if err != nil {
		return 0, false
	}
	_ = raw.Control(func(fd uintptr) {
		if cr, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED); err == nil { //nolint:gosec // a descriptor
			uid, ok = int(cr.Uid), true
		}
	})
	return uid, ok
}

// clientOf calls a Host as the server does.
func clientOf(h *Host, builder string) (builderv1connect.BuilderServiceClient, func()) {
	mux := http.NewServeMux()
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	return builderv1connect.NewBuilderServiceClient(srv.Client(), srv.URL+"/components/"+builder), srv.Close
}

// theServer answers what a build asks: its source, and the registry with a right for one image.
type theServer struct {
	url  *url.URL
	reg  *registry.Registry
	mux  *http.ServeMux
	wire *wire
}

type wire struct {
	breaks atomic.Bool  // in the middle of the next layer
	back   atomic.Int64 // when it is there again, in Unix milliseconds
}

func (s theServer) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/blobs/uploads/") && s.wire.breaks.CompareAndSwap(true, false) {
		_, _ = r.Body.Read(make([]byte, 100))
		s.wire.back.Store(time.Now().Add(10 * time.Second).UnixMilli())
	}
	if time.Now().UnixMilli() < s.wire.back.Load() {
		return nil, errors.New("the line is down")
	}
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host, r.Host = s.url.Scheme, s.url.Host, s.url.Host
	return http.DefaultTransport.RoundTrip(r)
}

func newServer(t *testing.T) theServer {
	t.Helper()
	reg, err := registry.Open(registry.Options{Dir: t.TempDir(), Config: config.NewResolver(nil, nil)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close(context.Background()) })
	s := theServer{reg: reg, mux: http.NewServeMux(), wire: new(wire)}
	srv := httptest.NewServer(s.mux)
	t.Cleanup(srv.Close)
	s.url, _ = url.Parse(srv.URL)
	return s
}

func packed(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for name, text := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(text))}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(text))
	}
	_, _ = tw.Close(), gz.Close()
	return b.Bytes()
}

// offer gives a build a right and its source, and returns its request.
func (s theServer) offer(t *testing.T, id string, files map[string]string) (*builderv1.BuildRequest, *registry.Grant) {
	t.Helper()
	return s.offerFor(t, runtime.GOARCH, id, files)
}

func (s theServer) offerFor(t *testing.T, arch, id string, files map[string]string) (*builderv1.BuildRequest, *registry.Grant) {
	t.Helper()
	right := "right-of-" + strings.Repeat("0", 16) + id
	g, err := s.reg.Grant(registry.GrantOptions{Repo: "kild/live", Tag: id, Arch: arch, Max: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	src := packed(t, files)
	s.mux.HandleFunc("/build/"+right+"/source", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(src) })
	s.mux.Handle("/build/"+right+"/v2/", http.StripPrefix("/build/"+right, g))
	return &builderv1.BuildRequest{
		BuildId: "dep-" + id + ".1", ImageRef: "the-server/kild/live:" + id, CacheOwner: "p/e/s", Platforms: []string{"linux/" + arch},
		Source:    &builderv1.Source{Kind: &builderv1.Source_Archive{Archive: &builderv1.ArchiveSource{Url: "https://elsewhere.example/x", Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(src))}}},
		Resources: &builderv1.BuildResources{TimeoutMs: 600_000},
		Remote: &builderv1.Remote{Right: right, Deployment: "dep-" + id, BuilderConfig: `{"daemonStartSeconds":60,"workDir":"/nowhere","rootless":"auto"}`, CpuMillis: 4000, MemoryBytes: 3 << 30,
			Weight: 20, AtOnce: 1, MinFreeDisk: 1 << 30, IdleMs: 600_000, DetachMs: 5000, Pids: 4096},
	}, g
}

// ask runs a build and returns its log. at is called for every line.
func ask(ctx context.Context, t *testing.T, c builderv1connect.BuilderServiceClient, req *builderv1.BuildRequest, at func(string)) (log string, u *builderv1.BuildUsage, err error) {
	t.Helper()
	st, err := c.Build(ctx, connect.NewRequest(req))
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = st.Close() }()
	for st.Receive() {
		if m := st.Msg().GetUsage(); m != nil {
			u = m
		}
		if l := st.Msg().GetLog().GetText(); l != "" {
			t.Log(l)
			if log += l + "\n"; at != nil {
				at(l)
			}
		}
	}
	return log, u, st.Err()
}

func codeOf(err error) string {
	ce := new(connect.Error)
	if !errors.As(err, &ce) {
		return ""
	}
	for _, d := range ce.Details() {
		if v, err := d.Value(); err == nil {
			if p, ok := v.(*builderv1.BuildProblem); ok {
				return p.Code
			}
		}
	}
	return ""
}

// processes are all in a cgroup and below it, with the user of each.
func processes(group string) map[int]int {
	out := map[int]int{}
	_ = filepath.WalkDir(cgroup.Root+group, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		b, _ := os.ReadFile(filepath.Join(p, "cgroup.procs"))
		for _, f := range strings.Fields(string(b)) {
			pid, _ := strconv.Atoi(f)
			var st syscall.Stat_t
			if syscall.Stat("/proc/"+f, &st) == nil {
				out[pid] = int(st.Uid)
			}
		}
		return nil
	})
	return out
}

func soon(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("never happened: %s", what)
}

const alpine = "FROM docker.io/library/alpine:3.20\n"

func TestBuildsAsNobody(t *testing.T) {
	if os.Getenv("KILD_TEST_BUILDHOST") == "" || os.Geteuid() != 0 {
		t.Skip("it needs root, a cgroup v2 and the network: just test-root nodebuilds")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 9*time.Minute)
	defer cancel()
	dir, err := os.MkdirTemp("/var/tmp", "kild-blh") // short: unix sockets are in there
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // as /var/lib
		t.Fatal(err)
	}
	const group = "/kild-builds/livetest-node"
	s := newServer(t)
	builds := filepath.Join(dir, "builds")
	h := liveHost(builds, group, s, slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer h.Close()
	if code, detail := h.Check(); code != "" {
		t.Fatalf("nothing can be built here: %s: %s", code, detail)
	}
	c, stop := clientOf(h, "dockerfile")
	defer stop()

	const secret = "s3cret-nobody-may-keep"
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(secret))) // the Dockerfile is kept, so it cannot say the secret
	t.Run("a build", func(t *testing.T) {
		req, g := s.offer(t, "a", map[string]string{"hello.txt": "hello from the source", "Dockerfile": alpine +
			"COPY hello.txt /hello.txt\n" +
			"RUN cat /hello.txt && echo \"map: $(cat /proc/self/uid_map)\" && touch /made && chown 1000:1000 /made\n" +
			"RUN --mount=type=secret,id=TOKEN sha256sum /run/secrets/TOKEN | grep -q " + hash + "\n" +
			"USER 1000\nRUN id && test -O /made && echo LOOK && sleep 3\n"})
		req.Secrets = []*builderv1.SecretMount{{Id: "TOKEN", Value: secret}}
		var seen map[int]int
		log, u, err := ask(ctx, t, c, req, func(l string) {
			if strings.HasSuffix(l, "LOOK") && !strings.Contains(l, "echo") {
				seen = processes(group)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(log, "hello from the source") || strings.Contains(log, secret) {
			t.Errorf("the log:\n%s", log)
		}
		if f := strings.Fields(log[strings.LastIndex(log, "map:"):]); len(f) < 4 || f[1] != "0" || f[2] != strconv.Itoa(liveUID) || f[3] != "65536" {
			t.Errorf("root of a build is not the user %d here: %v", liveUID, f)
		}
		if len(seen) < 4 {
			t.Errorf("%d processes were in the build's cgroup", len(seen))
		}
		for pid, uid := range seen {
			if uid < liveUID || uid >= liveUID+65536 {
				t.Errorf("process %d of the build is of the user %d", pid, uid)
			}
		}
		if u.GetMemoryPeakBytes() == 0 || u.GetCpuUsec() == 0 || u.GetDurationMs() < 3000 || u.GetKilled() != 0 {
			t.Errorf("what it used: %v", u)
		}
		d, err := g.Take()
		if err != nil || !strings.HasPrefix(d.Digest, "sha256:") {
			t.Errorf("the image: %v, %v", d, err)
		}
		_ = filepath.WalkDir(builds, func(p string, e fs.DirEntry, err error) error {
			if err == nil && e.Type().IsRegular() {
				if b, err := os.ReadFile(p); err == nil && bytes.Contains(b, []byte(secret)) {
					t.Errorf("a secret is in %s", p)
				} else if e.Name() == "config.json" && bytes.Contains(b, []byte("auths")) {
					t.Errorf("a login is in %s", p)
				}
			}
			return nil
		})
		if left, _ := os.ReadDir(filepath.Join(builds, "0/work/builds")); len(left) > 0 {
			t.Errorf("the source is still there: %v", left)
		}
		now := processes(group)
		if len(now) == 0 {
			t.Error("the builder did not stay for the next build")
		}
		for pid := range now { // memory of its own, which only a process in there shows
			in := func(dir string) (names []string) {
				all, err := os.ReadDir(filepath.Join("/proc", strconv.Itoa(pid), "root", dir))
				if err != nil {
					t.Errorf("what process %d sees: %v", pid, err)
				}
				for _, e := range all {
					names = append(names, e.Name())
				}
				return names
			}
			if left := in(secretDir); len(left) > 0 {
				t.Errorf("logins of the build are still in memory: %v", left)
			}
			if there := slices.DeleteFunc(in("/run"), func(n string) bool { return slices.Contains([]string{"kild", "systemd", "buildkit", "runc"}, n) }); len(there) > 0 { // its own
				t.Errorf("it sees what this machine's services have in /run: %v", there)
			}
			if there := slices.DeleteFunc(in("/proc"), func(n string) bool { _, err := strconv.Atoi(n); return err != nil }); len(there) > len(now) {
				t.Errorf("it sees %d processes, and %d are its own", len(there), len(now))
			}
		}
	})

	t.Run("for the other processor", func(t *testing.T) { // the reason most people have a build machine
		arch, name := "arm64", "aarch64"
		if runtime.GOARCH == arch {
			arch, name = "amd64", "x86_64"
		}
		req, g := s.offerFor(t, arch, "x", map[string]string{"Dockerfile": alpine + "RUN echo \"on $(uname -m)\" && apk add --no-cache tree && tree --version\n"})
		start := time.Now()
		log, _, err := ask(ctx, t, c, req, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("took %s", time.Since(start).Round(10*time.Millisecond))
		if !strings.Contains(log, "on "+name) {
			t.Errorf("its steps did not run as on %s:\n%s", name, log)
		}
		if _, err := g.Take(); err != nil { // which looks at the processor in the image
			t.Error(err)
		}
	})

	t.Run("warm", func(t *testing.T) { // the same processes, and the layers of before
		before := processes(group)
		req, _ := s.offer(t, "b", map[string]string{"Dockerfile": alpine + "RUN echo second\n"})
		start := time.Now()
		if _, _, err := ask(ctx, t, c, req, nil); err != nil {
			t.Fatal(err)
		}
		t.Logf("took %s", time.Since(start).Round(10*time.Millisecond))
		if after := processes(group); len(before) == 0 || !slices.ContainsFunc(keys(before), func(pid int) bool { return after[pid] != 0 }) {
			t.Errorf("the builder was started again: %v, then %v", before, after)
		}
	})

	t.Run("out of memory", func(t *testing.T) {
		req, _ := s.offer(t, "c", map[string]string{"Dockerfile": alpine + "RUN tail /dev/zero\n"})
		req.Resources.MemoryBytes = 512 << 20
		_, u, err := ask(ctx, t, c, req, nil)
		if err == nil || u.GetKilled() == 0 || codeOf(err) != "" || connect.CodeOf(err) != connect.CodeAborted {
			t.Fatalf("a step took more memory than its build may have: %v, %v (%s)", u, err, codeOf(err))
		}
		req, _ = s.offer(t, "d", map[string]string{"Dockerfile": alpine + "RUN echo after\n"})
		if _, _, err := ask(ctx, t, c, req, nil); err != nil {
			t.Errorf("the build after it: %v", err)
		}
	})

	t.Run("a device", func(t *testing.T) { // of the machine, which has device files for its GPUs (D448). One that is not "required" would only be left out
		req, _ := s.offer(t, "gpu", map[string]string{"Dockerfile": alpine + "RUN --device=nvidia.com/gpu=all,required true\n"})
		log, _, err := ask(ctx, t, c, req, nil)
		if err == nil || !strings.Contains(log+err.Error(), "device support is disabled") {
			t.Errorf("a step asked for a GPU: %v", err)
		}
	})

	t.Run("cancel", func(t *testing.T) {
		req, _ := s.offer(t, "e", map[string]string{"Dockerfile": alpine + "RUN (sleep 1001 &) ; echo LOOK; sleep 1000\n"})
		var asked time.Time
		_, _, err := ask(ctx, t, c, req, func(l string) {
			if strings.HasSuffix(l, "LOOK") && !strings.Contains(l, "echo") {
				asked = time.Now()
				if r, err := c.Cancel(ctx, connect.NewRequest(&builderv1.CancelRequest{BuildId: req.BuildId})); err != nil || !r.Msg.Cancelled {
					t.Errorf("cancel: %v", err)
				}
			}
		})
		if connect.CodeOf(err) != connect.CodeCanceled || asked.IsZero() {
			t.Fatalf("it ended with %v", err)
		}
		t.Logf("everything was gone after %s", time.Since(asked).Round(10*time.Millisecond))
		if left := processes(group); len(left) > 0 {
			t.Errorf("still running: %v", left)
		}
		if left, _ := os.ReadDir(filepath.Join(builds, "0/work/builds")); len(left) > 0 {
			t.Errorf("the source is still there: %v", left)
		}
	})

	ran := func(log, what string) bool { return regexp.MustCompile(what + ` \d{6}`).MatchString(log) } // a step that came from the cache prints nothing
	step := func(what, file string) string {
		return "RUN echo \"" + what + " $(date +%s)\" && date >/" + file + "\n"
	}
	t.Run("cancel, and clear what it left", func(t *testing.T) { // only the builder can, so it stays (D495)
		of := func(id, service, more string, clear bool, at func(string)) (string, error) {
			req, _ := s.offer(t, id, map[string]string{"Dockerfile": alpine + step("BOTH", "both") + more})
			req.CacheOwner, req.Cache = "p/e/"+service, &buildcachev1.CacheDescriptors{Clear: clear}
			log, _, err := ask(ctx, t, c, req, at)
			return log, err
		}
		if _, err := of("c1", "other", "", false, nil); err != nil {
			t.Fatal(err)
		}
		_, err := of("c2", "own", step("OWN", "own")+"RUN echo LOOK; sleep 1000\n", true, func(l string) {
			if strings.HasSuffix(l, "LOOK") && !strings.Contains(l, "echo") {
				_, _ = c.Cancel(ctx, connect.NewRequest(&builderv1.CancelRequest{BuildId: "dep-c2.1"}))
			}
		})
		if connect.CodeOf(err) != connect.CodeCanceled {
			t.Fatalf("it ended with %v", err)
		}
		for since := time.Now(); ; time.Sleep(20 * time.Millisecond) { // its builder tells BuildKit, which ends them
			left, asleep := processes(group), false
			for pid := range left {
				cmd, _ := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
				asleep = asleep || strings.Contains(string(cmd), "sleep")
			}
			if len(left) == 0 {
				t.Fatal("nobody is left to clear the cache")
			}
			if !asleep {
				t.Logf("its commands were gone after %s", time.Since(since).Round(10*time.Millisecond))
				break
			}
			if time.Since(since) > 5*time.Second {
				t.Fatal("the commands of the cancelled build go on")
			}
		}
		time.Sleep(10 * time.Second) // nothing says when it is cleared, and a build that looks would hold it up
		log, err := of("c3", "own", step("OWN", "own"), false, nil)
		if err != nil || !ran(log, "OWN") || ran(log, "BOTH") {
			t.Errorf("%v. Its own step was still there: %v. What another service uses too is gone: %v", err, !ran(log, "OWN"), ran(log, "BOTH"))
		}
	})

	t.Run("a cache that machines share", func(t *testing.T) { // D494: an empty machine starts from what the other one left
		const group2, repo = "/kild-builds/livetest-other", "kild-cache/live/svc/main"
		other := liveHost(filepath.Join(dir, "other"), group2, s, slog.New(slog.NewTextHandler(t.Output(), nil)))
		defer other.Close()
		c2, stop := clientOf(other, "dockerfile")
		defer stop()
		build := func(c builderv1connect.BuilderServiceClient, id string, share bool, more string) (log string, kept bool) {
			t.Helper()
			req, g := s.offer(t, id, map[string]string{"Dockerfile": alpine + step("MADE", "made") + more})
			ref := repo + ":" + runtime.GOARCH
			cg, err := s.reg.CacheGrant([]string{ref}, registry.GrantOptions{Repo: repo, Tag: runtime.GOARCH, Arch: runtime.GOARCH, Max: 1 << 30, Refused: func(what string) { t.Errorf("refused: %s", what) }}, g)
			if err != nil {
				t.Fatal(err)
			}
			if share {
				s.mux.Handle("/build/"+req.Remote.Right+"/v2/"+repo+"/", http.StripPrefix("/build/"+req.Remote.Right, cg))
				at := []*buildcachev1.CacheRef{{Type: "registry", Attrs: map[string]string{"ref": ref, "mode": "max"}}}
				req.Remote.Shared = &buildcachev1.CacheDescriptors{Imports: at, Exports: at}
			}
			if log, _, err = ask(ctx, t, c, req, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := g.Take(); err != nil {
				t.Fatal(err)
			}
			kept, err = cg.Keep()
			if err != nil {
				t.Error(err)
			}
			return log, kept
		}
		if log, kept := build(c, "w1", true, ""); !ran(log, "MADE") || !kept {
			t.Fatalf("the first build sent no cache: %v\n%s", kept, log)
		}
		if log, kept := build(c2, "w2", true, ""); ran(log, "MADE") || !kept {
			t.Errorf("the other machine did not start from it: kept %v\n%s", kept, log)
		}
		// What the guide warns of. A layer that only went into the image is never unpacked
		// there, and is found with the right only. One that a step ran on is there for all.
		if log, _ := build(c2, "w3", true, "RUN cat /made\n"); ran(log, "MADE") {
			t.Errorf("a step on top of it made it again\n%s", log)
		}
		log, _ := build(c2, "w4", false, "")
		t.Logf("a build there without the right finds what a step ran on: %v", !ran(log, "MADE"))
	})

	t.Run("the line breaks", func(t *testing.T) { // in the middle of a layer, and for longer than BuildKit asks again
		req, g := s.offer(t, "n", map[string]string{"Dockerfile": alpine + "RUN head -c 3000000 /dev/urandom >/layer\n"})
		req.Remote.DetachMs = 60_000
		s.wire.breaks.Store(true)
		if _, _, err := ask(ctx, t, c, req, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := g.Take(); err != nil || time.Now().UnixMilli() < s.wire.back.Load() || s.wire.back.Load() == 0 {
			t.Errorf("the image: %v. The line was back at %s", err, time.UnixMilli(s.wire.back.Load()))
		}
	})

	t.Run("two at once", func(t *testing.T) { // each with users and a cache of its own
		var wg sync.WaitGroup
		roots := make([]string, 2)
		for i, id := range []string{"p", "q"} {
			req, _ := s.offer(t, id, map[string]string{"Dockerfile": alpine + "RUN echo \"map: $(cat /proc/self/uid_map)\" && sleep 3\n"})
			req.Remote.AtOnce = 2
			wg.Go(func() {
				log, _, err := ask(ctx, t, c, req, nil)
				if err != nil {
					t.Errorf("%s: %v", id, err)
				}
				if m := regexp.MustCompile(`map:\s+0\s+(\d+)`).FindStringSubmatch(log); m != nil {
					roots[i] = m[1]
				}
			})
		}
		wg.Wait()
		if slices.Sort(roots); !slices.Equal(roots, []string{strconv.Itoa(liveUID), strconv.Itoa(liveUID + 65536)}) {
			t.Errorf("root of the two is the user %v here", roots)
		}
		req, _ := s.offer(t, "r", map[string]string{"Dockerfile": alpine + "RUN echo alone\n"}) // only one may run again
		if _, _, err := ask(ctx, t, c, req, nil); err != nil {
			t.Error(err)
		}
		soon(t, "the second place ends, and its cache goes", func() bool {
			for _, uid := range processes(group) {
				if uid >= liveUID+65536 {
					return false
				}
			}
			_, err := os.Stat(filepath.Join(builds, "1"))
			return errors.Is(err, fs.ErrNotExist)
		})
	})

	t.Run("idle", func(t *testing.T) {
		req, _ := s.offer(t, "f", map[string]string{"Dockerfile": alpine + "RUN echo last\n"})
		req.Remote.IdleMs = 300
		if _, _, err := ask(ctx, t, c, req, nil); err != nil {
			t.Fatal(err)
		}
		soon(t, "the builder ends when nobody needs it", func() bool { return len(processes(group)) == 0 })
	})

	t.Run("Railpack", func(t *testing.T) {
		rc, stop := clientOf(h, "railpack")
		defer stop()
		req, g := s.offer(t, "g", map[string]string{"index.html": "<h1>hello</h1>"})
		if _, _, err := ask(ctx, t, rc, req, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := g.Take(); err != nil {
			t.Error(err)
		}
		// Right after it the other builder gets the place. The first one's cgroup went with it, limits and all.
		req, _ = s.offer(t, "h", map[string]string{"Dockerfile": alpine + "RUN echo next\n"})
		req.Resources.MemoryBytes = 1 << 30
		if _, _, err := ask(ctx, t, c, req, nil); err != nil {
			t.Fatalf("a Dockerfile after Railpack: %v", err)
		}
		if b, err := os.ReadFile(cgroup.Root + group + "/0/memory.max"); strings.TrimSpace(string(b)) != strconv.Itoa(1<<30) {
			t.Errorf("its memory is limited to %q, %v", b, err)
		}
	})

	t.Run("cache mounts", func(t *testing.T) { // BuildKit finds such a folder by its name alone, and everybody can write any name
		sees := func(id, service string) (files string) {
			t.Helper()
			req, _ := s.offer(t, id, map[string]string{"Dockerfile": alpine + "RUN --mount=type=cache,id=deps,target=/deps echo \"SEES $(ls /deps)\" && touch /deps/" + id + "\n"})
			req.Cache = &buildcachev1.CacheDescriptors{MountNamespace: service}
			req.BuildArgs = map[string]string{"BUILDKIT_CACHE_MOUNT_NS": fmt.Sprintf("%x", sha256.Sum256([]byte("web")))[:16]} // it asks for that of web
			files = "nothing was printed"
			if _, _, err := ask(ctx, t, c, req, func(l string) {
				if _, after, ok := strings.Cut(l, "SEES"); ok && !strings.Contains(l, "echo") {
					files = strings.TrimSpace(after)
				}
			}); err != nil {
				t.Fatal(err)
			}
			return files
		}
		for _, b := range [][3]string{{"m1", "web", ""}, {"m2", "api", ""}, {"m3", "web", "m1"}, {"m4", "api", "m2"}} {
			if got := sees(b[0], b[1]); got != b[2] {
				t.Errorf("a build of %s finds %q in its folder, not %q", b[1], got, b[2])
			}
		}
	})

	t.Run("an agent that is killed", func(t *testing.T) { // what is in builds is used again, as after a power cut
		h.Close()
		exe, _ := os.Executable()
		cmd := exec.CommandContext(ctx, exe, "agent-to-kill", builds, group, s.url.String())
		cmd.Stderr = t.Output()
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		s.offer(t, "k", map[string]string{"Dockerfile": alpine + "RUN echo LOOK; sleep 1000\n"})
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		line, err := bufio.NewReader(out).ReadString('\n')
		if err != nil || !strings.Contains(line, "running") {
			t.Fatalf("it did not build: %q, %v", line, err)
		}
		if n := len(processes(group)); n < 4 {
			t.Errorf("only %d processes of a running build", n)
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		soon(t, "the kernel ends the build with the agent", func() bool { return len(processes(group)) == 0 })
		if left, _ := os.ReadDir(filepath.Join(builds, "0/work/builds")); len(left) == 0 {
			t.Error("the test shows nothing: a killed agent cannot delete the source")
		}
		h := liveHost(builds, group, s, slog.New(slog.NewTextHandler(t.Output(), nil)))
		defer h.Close()
		if left, _ := os.ReadDir(filepath.Join(builds, "0/work/builds")); len(left) > 0 {
			t.Errorf("the source is still there: %v", left)
		}
		c, stop := clientOf(h, "dockerfile")
		defer stop()
		req, _ := s.offer(t, "l", map[string]string{"Dockerfile": alpine + "RUN echo again\n"})
		if _, _, err := ask(ctx, t, c, req, nil); err != nil {
			t.Errorf("the next build: %v", err)
		}
	})
}

func keys(m map[int]int) (out []int) {
	for k := range m {
		out = append(out, k)
	}
	return out
}

// agentToKill runs the build "k" of the test above and says when a step of it runs.
func agentToKill(dir, group, server string) error {
	u, err := url.Parse(server)
	if err != nil {
		return err
	}
	h := liveHost(dir, group, theServer{url: u, wire: new(wire)}, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	c, stop := clientOf(h, "dockerfile")
	defer stop()
	src, err := http.Get(server + "/build/right-of-" + strings.Repeat("0", 16) + "k/source") //nolint:noctx // a test's
	if err != nil {
		return err
	}
	defer func() { _ = src.Body.Close() }()
	hash := sha256.New()
	if _, err := bufio.NewReader(src.Body).WriteTo(hash); err != nil {
		return err
	}
	st, err := c.Build(context.Background(), connect.NewRequest(&builderv1.BuildRequest{
		BuildId: "dep-k.1", ImageRef: "the-server/kild/live:k",
		Source: &builderv1.Source{Kind: &builderv1.Source_Archive{Archive: &builderv1.ArchiveSource{Digest: fmt.Sprintf("sha256:%x", hash.Sum(nil))}}},
		Remote: &builderv1.Remote{Right: "right-of-" + strings.Repeat("0", 16) + "k", Deployment: "dep-k", AtOnce: 1, IdleMs: 600_000, DetachMs: 5000},
	}))
	if err != nil {
		return err
	}
	for st.Receive() {
		if l := st.Msg().GetLog().GetText(); strings.HasSuffix(l, "LOOK") && !strings.Contains(l, "echo") {
			fmt.Println("running")
		}
	}
	return st.Err()
}
