//go:build linux

package dockerfile

// Builds under limits (builder.limits.*, D393) with a real BuildKit. It needs
// root for the cgroups, and fetches BuildKit and a base image: just test-root builds

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/build"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/telemetry/cgroup"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// TestMain lets the test binary be the builder's own process, which on a real
// server runs as another user than what makes the cgroups.
func TestMain(m *testing.M) {
	if dir := os.Getenv("KILD_LIVE_BUILDER"); dir != "" {
		if err := serveBuilder(dir); err != nil {
			slog.Error("the builder ended", "err", err)
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}

func serveBuilder(dir string) error {
	p, err := New(&sdk.Env{InstanceID: "b", StateDir: dir, Logger: slog.New(slog.NewTextHandler(os.Stderr, nil))})
	if err != nil {
		return err
	}
	if err := p.Configure(context.Background(), json.RawMessage(`{"daemonStartSeconds":60}`)); err != nil {
		return err
	}
	mux := http.NewServeMux()
	p.Mount(mux)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	_, _ = os.Stdout.WriteString(ln.Addr().String() + "\n")
	return http.Serve(ln, mux) //nolint:gosec // a test's
}

// asAgent does what the kild agent does for a server of another user.
type asAgent struct {
	uid    int
	builds cgroup.Builds
}

func (a *asAgent) LimitBuild(_ context.Context, b cgroup.Build) error {
	b.Owner = a.uid
	return a.builds.Limit(b, 15*time.Second)
}
func (a *asAgent) EndBuild(_ context.Context, id string) error {
	return a.builds.End(id, 15*time.Second)
}

func TestLimitedBuildRootful(t *testing.T) {
	limitedBuild(t, os.Getenv("KILD_TEST_BUILD_LIMITS"), "root")
}

func TestLimitedBuildRootless(t *testing.T) {
	name := os.Getenv("KILD_TEST_BUILD_LIMITS")
	if name == "root" {
		t.Skip("no other user than root to build as")
	}
	limitedBuild(t, name, name)
}

func limitedBuild(t *testing.T, on, as string) {
	if on == "" || os.Geteuid() != 0 {
		t.Skip("it needs root, a cgroup v2 and the network: just test-root builds")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	client, uid := liveBuilder(t, ctx, as)
	regDir := t.TempDir()
	base := config.NewResolver(nil, nil)
	reg, err := registry.Open(registry.Options{Dir: regDir, Config: base})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close(context.Background()) })
	srv := httptest.NewServer(reg.Handler())
	t.Cleanup(srv.Close)

	// do builds a Dockerfile under limits, as core/deploy does.
	do := func(t *testing.T, set map[string]any, dockerfile string) (samples []cgroup.Sample, used string, err error) {
		cfg := config.NewResolver(nil, set)
		var mu sync.Mutex
		var holder build.Holder = &build.LocalHolder{Config: cfg}
		if uid != 0 {
			holder = &asAgent{uid: uid}
		}
		l := &build.Limiter{Config: cfg, Holder: holder, Install: func() string { return "livetest" }, Log: slog.New(slog.NewTextHandler(t.Output(), nil)), Read: func(dir string) (cgroup.Sample, error) {
			s, err := cgroup.Read(dir)
			if err == nil {
				mu.Lock()
				samples = append(samples, s)
				mu.Unlock()
			}
			return s, err
		}}
		limits, err := build.LimitsFor(cfg, config.Instance, l.Machine(), false)
		if err != nil {
			t.Fatal(err)
		}
		req := &builderv1.BuildRequest{Source: &builderv1.Source{DockerfileInline: dockerfile}, ImageRef: strings.TrimPrefix(srv.URL, "http://") + "/kild/limits:a"}
		h := l.Start(req, "dep_live", limits)
		err = func() error {
			st, err := client.Build(ctx, connect.NewRequest(req))
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()
			for st.Receive() {
				if hold := st.Msg().GetHold(); hold != nil {
					if err := l.Hold(ctx, req.BuildId, hold.Pid); err != nil {
						return err
					}
				}
				if s := st.Msg().GetLog().GetText(); s != "" {
					t.Log(s)
				}
			}
			return st.Err()
		}()
		used, err = h.End(ctx, err)
		t.Logf("%s (%v)", used, err)
		if _, serr := os.Stat(cgroup.Root + cgroup.BuildDir("livetest."+req.BuildId)); !errors.Is(serr, fs.ErrNotExist) {
			t.Errorf("the build's cgroup is still there: %v", serr)
		}
		return samples, used, err
	}
	// What a server that was killed left behind, and a build of another Kild on this machine.
	sleeps := func(id string) (dir string, ended chan struct{}) {
		cmd := exec.Command("sleep", "600")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		ended = make(chan struct{})
		go func() { _ = cmd.Wait(); close(ended) }()
		t.Cleanup(func() { _ = cgroup.End(cgroup.BuildDir(id), 15*time.Second) })
		if err := new(cgroup.Builds).Limit(cgroup.Build{ID: id, PID: cmd.Process.Pid, Pids: 100, Live: []string{id}}, time.Second); err != nil {
			t.Fatal(err)
		}
		return cgroup.Root + cgroup.BuildDir(id), ended
	}
	other, otherEnded := sleeps("livetest2.dep_a.lim_a")
	gone, goneEnded := sleeps("livetest.dep_gone.lim_a")
	const from = "FROM docker.io/library/busybox:1.37\n"

	t.Run("cpu", func(t *testing.T) {
		// Four processes that never wait, for longer than BuildKit needs to start and fetch the image.
		samples, used, err := do(t, map[string]any{"builder.limits.cpu": 0.5, "builder.limits.memory": 1 << 30},
			from+"RUN for i in 1 2 3 4; do timeout 12 sh -c 'while :; do :; done' & done; wait\n")
		if err != nil {
			t.Fatalf("a build within its limits failed: %v", err)
		}
		top := 0.0
		for i := 1; i < len(samples); i++ {
			if d := samples[i].Time.Sub(samples[i-1].Time); d > 500*time.Millisecond {
				top = max(top, cgroup.Rates(samples[i-1], samples[i]).CPU)
			}
		}
		if top < 0.35 || top > 0.65 {
			t.Errorf("four busy processes used %.2f vCPUs at most, want 0.5", top)
		}
		if !strings.Contains(used, "of 1 GiB of memory") || !strings.Contains(used, "vCPUs of 0.5 on average") {
			t.Errorf("last line %q", used)
		}
	})
	t.Run("leftovers", func(t *testing.T) { // the build above came after them
		select {
		case <-goneEnded:
		case <-time.After(5 * time.Second):
			t.Error("what a killed server left behind still runs")
		}
		if _, err := os.Stat(gone); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("its cgroup is still there: %v", err)
		}
		select {
		case <-otherEnded:
			t.Error("the build of another Kild was ended")
		default:
		}
		if _, err := os.Stat(other); err != nil {
			t.Errorf("the cgroup of another Kild's build: %v", err)
		}
	})
	t.Run("memory", func(t *testing.T) {
		start := time.Now()
		_, _, err := do(t, map[string]any{"builder.limits.memory": 512 << 20}, from+"RUN tail /dev/zero\n") // it keeps all it reads, for a line that never ends
		if err == nil {
			t.Fatal("a step took more memory than its build may have, and the build went on")
		}
		for _, want := range []string{"The build ran out of memory", "512 MiB (builder.limits.memory)", "builder.limits.memory: 1073741824 in instance.yaml"} { // where the test sets it
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%q does not say %q", err, want)
			}
		}
		if connect.CodeOf(err) != connect.CodeAborted {
			t.Errorf("it would be tried again: %v", connect.CodeOf(err))
		}
		t.Logf("ended after %s", time.Since(start).Round(time.Second))
	})
}

// liveBuilder starts b/dockerfile as a process of the user.
func liveBuilder(t *testing.T, ctx context.Context, as string) (client builderv1connect.BuilderServiceClient, uid int) {
	u, err := user.Lookup(as)
	if err != nil {
		t.Fatal(err)
	}
	uid, _ = strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	dir, err := os.MkdirTemp("/var/tmp", "kild-bl") // short: a unix socket is in there
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	for _, d := range []string{dir, filepath.Join(dir, "s"), filepath.Join(dir, "run")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(d, uid, gid); err != nil {
			t.Fatal(err)
		}
	}
	exe := filepath.Join(dir, "builder.test") // the user may not read where root compiled it to
	b, err := os.ReadFile("/proc/self/exe")
	if err == nil {
		err = os.WriteFile(exe, b, 0o755) //nolint:gosec // run by another user
	}
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, exe)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "USER=" + as, "TMPDIR=" + dir, "XDG_RUNTIME_DIR=" + filepath.Join(dir, "run"), "KILD_LIVE_BUILDER=" + filepath.Join(dir, "s")}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}} //nolint:gosec // ids
	cmd.Stderr = t.Output()
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	addr, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatalf("the builder did not start: %v", err)
	}
	return builderv1connect.NewBuilderServiceClient(http.DefaultClient, "http://"+strings.TrimSpace(addr)), uid
}
