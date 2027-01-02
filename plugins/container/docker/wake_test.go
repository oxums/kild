package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	sdk "github.com/oxums/kild/sdk/go"
)

// A wake never asks the registry when the image is here, also with pullPolicy
// "always"; a pull of which nothing arrives ends as stalled (D373).
func TestWakePullsOnlyWhatIsMissing(t *testing.T) {
	var pulls atomic.Int32
	var gone atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/images/create") {
			pulls.Add(1)
			if gone.Load() {
				_, _ = w.Write([]byte(`{"status":"Downloading","id":"a","progressDetail":{"current":3000000,"total":9000000}}` + "\n"))
				w.(http.Flusher).Flush()
				<-r.Context().Done() // the registry went silent
			}
			return
		}
		if gone.Load() {
			http.Error(w, `{"message":"No such image"}`, http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"Architecture":"amd64"}`))
	}))
	defer srv.Close()
	b := newBackend(&sdk.Env{InstanceID: "wake", Logger: slog.New(slog.DiscardHandler)})
	defer b.close()
	if _, err := b.cfg.Set(json.RawMessage(`{"pullPolicy":"always","pullStallMs":1000}`)); err != nil {
		t.Fatal(err)
	}
	cl := &client{endpoint: srv.URL, base: srv.URL, http: srv.Client(), stream: srv.Client()}
	if err := b.ensureImage(context.Background(), cl, "app:1", "", "h", true, nil); err != nil || pulls.Load() != 0 {
		t.Fatalf("a wake: %d pulls, %v", pulls.Load(), err)
	}
	if err := b.ensureImage(context.Background(), cl, "app:1", "", "h", false, nil); err != nil || pulls.Load() != 1 {
		t.Fatalf("a deploy with always: %d pulls, %v", pulls.Load(), err)
	}
	gone.Store(true)
	began := time.Now()
	err := b.ensureImage(context.Background(), cl, "app:1", "", "h", true, nil)
	if err == nil || !strings.Contains(err.Error(), "the download stalled") || !strings.Contains(err.Error(), "3.0 of 9.0 MB") || time.Since(began) > 5*time.Second {
		t.Fatalf("after %s: %v", time.Since(began), err)
	}
}

func TestFastFirstChecks(t *testing.T) {
	h := &containerv1.HealthCheck{Probe: &containerv1.HealthCheck_Http{Http: &containerv1.HttpProbe{Port: 80}}, IntervalMs: 2000}
	d := HealthDefaults{IntervalMs: 10_000, TimeoutMs: 5000, Retries: 3} // firstMs unset: a config saved before it
	if c := healthFor(h, d); c.StartInterval != 500*int64(time.Millisecond) || c.steady != 10*int64(time.Second) || c.Retries != 3 || c.StartPeriod != 2*int64(time.Second) || c.Interval != 2*int64(time.Second) {
		t.Fatalf("%+v", c)
	}
	h.StartPeriodMs = 60_000
	if c := healthFor(h, d); c.StartInterval != 500*int64(time.Millisecond) || c.StartPeriod != 60*int64(time.Second) {
		t.Fatalf("a long start period: %+v", c)
	}
	h.Continuous = true
	if c := healthFor(h, d); c.steady != 2*int64(time.Second) {
		t.Fatalf("a liveness check keeps its interval: %+v", c)
	}
	b := newBackend(&sdk.Env{InstanceID: "api", Logger: slog.New(slog.DiscardHandler)})
	defer b.close()
	if _, err := b.cfg.Set(json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	for api, want := range map[string]string{"1.43": "/containers/create", "1.52": "!/v1.44/containers/create"} {
		b.engine = engineInfo{Engine: "docker", APIVersion: api}
		c := &healthConfig{Interval: 2, steady: 10}
		if got := b.createPath(&createBody{Healthcheck: c}); got != want || (c.Interval == 10) != (api == "1.52") {
			t.Errorf("API %s: %s, interval %d", api, got, c.Interval)
		}
		if got := b.createPath(&createBody{}); got != "/containers/create" {
			t.Errorf("without a health check: %s", got)
		}
	}
}

// TestWakeLive is what a wake asks of a real daemon (D373): StartInterval is
// taken, the service is seen healthy soon after it is, and a missing image is
// pulled and told.
func TestWakeLive(t *testing.T) {
	cfg := os.Getenv("KILD_DOCKER_CONFORMANCE")
	if cfg == "" {
		t.Skip("set KILD_DOCKER_CONFORMANCE to run against a real daemon")
	}
	ctx := context.Background()
	m := defaultsOver(t, cfg)
	m["namePrefix"] = "kild-docker-"
	m["healthDefaults"] = map[string]any{"intervalMs": 10000, "timeoutMs": 5000, "retries": 3, "firstMs": 200}
	full, _ := json.Marshal(m)
	b := newBackend(&sdk.Env{InstanceID: "wakelive", Logger: slog.New(slog.DiscardHandler)})
	defer b.close()
	if err := b.configure(ctx, full); err != nil {
		t.Fatal(err)
	}
	const ref = "docker.io/library/alpine:3.20"
	h := handleFor("kild-docker-", "wake-live")
	wake := func(what string) (time.Duration, *containerv1.Workload) {
		t.Helper()
		spec := &containerv1.WorkloadSpec{WorkloadId: "wake-live", Image: &containerv1.Image{Ref: ref},
			Process: &containerv1.Process{Command: []string{"sh", "-c", "sleep 0.5; touch /tmp/ready; exec sleep 3600"}},
			Health:  &containerv1.HealthCheck{Probe: &containerv1.HealthCheck_Exec{Exec: "test -f /tmp/ready"}, IntervalMs: 30_000, Continuous: true}} // a liveness check, the slowest there is
		began := time.Now()
		defer func() { _, _ = b.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: h})) }()
		if _, err := b.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: spec, PreferLocalImage: true})); err != nil {
			t.Fatal(err)
		}
		for time.Since(began) < 90*time.Second {
			list, err := b.List(ctx, connect.NewRequest(&containerv1.ListRequest{}))
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range list.Msg.Workloads {
				if w.Handle == h && w.Health == containerv1.Health_HEALTH_HEALTHY {
					took := time.Since(began).Round(10 * time.Millisecond)
					t.Logf("%s: healthy after %s, pull %v", what, took, w.Pull)
					return took, w
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("%s: never healthy", what)
		return 0, nil
	}
	wake("the first start")
	if took, _ := wake("a wake"); took > 5*time.Second {
		t.Errorf("a wake took %s; before D373 it was 10 s and more", took)
	}
	cl, err := b.conn()
	if err != nil {
		t.Fatal(err)
	}
	if err := cl.do(ctx, "DELETE", "/images/"+ref+"?force=1", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, w := wake("a wake without its image"); w.Pull == nil {
		t.Error("the wake pulled and did not say so")
	}
}

// TestStopPausedByHandLive: a container somebody paused with the daemon's own
// command is still asked to stop, and answers (D466).
func TestStopPausedByHandLive(t *testing.T) {
	cfg := os.Getenv("KILD_DOCKER_CONFORMANCE")
	if cfg == "" {
		t.Skip("set KILD_DOCKER_CONFORMANCE to run against a real daemon")
	}
	m := defaultsOver(t, cfg)
	m["namePrefix"] = "kild-docker-"
	full, _ := json.Marshal(m)
	b := newBackend(&sdk.Env{InstanceID: "pausedlive", Logger: slog.New(slog.DiscardHandler)})
	defer b.close()
	if err := b.configure(t.Context(), full); err != nil {
		t.Fatal(err)
	}
	h := handleFor("kild-docker-", "paused-live")
	defer func() {
		_, _ = b.Delete(context.Background(), connect.NewRequest(&containerv1.DeleteRequest{Handle: h}))
	}()
	spec := &containerv1.WorkloadSpec{WorkloadId: "paused-live", Image: &containerv1.Image{Ref: "docker.io/library/alpine:3.20"},
		Process: &containerv1.Process{Command: []string{"sh", "-c", "trap 'exit 7' TERM; while :; do sleep 0.1; done"}}}
	if _, err := b.Apply(t.Context(), connect.NewRequest(&containerv1.ApplyRequest{Spec: spec, PreferLocalImage: true})); err != nil {
		t.Fatal(err)
	}
	wait := func(want containerv1.WorkloadState) *containerv1.Workload {
		t.Helper()
		for end := time.Now().Add(90 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			if w, err := b.describe(t.Context(), h); err == nil && w.State == want {
				return w
			}
		}
		t.Fatalf("it never became %s", want)
		return nil
	}
	wait(containerv1.WorkloadState_WORKLOAD_STATE_RUNNING)
	time.Sleep(500 * time.Millisecond) // the shell sets its trap
	cl, err := b.conn()
	if err != nil {
		t.Fatal(err)
	}
	if err := cl.do(t.Context(), "POST", "/containers/"+h+"/pause", nil, nil, nil); err != nil {
		t.Skip("this daemon pauses nothing: ", err) // rootless Podman without cgroup v2 delegation
	}
	if _, err := b.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: h, GracePeriodMs: 20_000})); err != nil {
		t.Fatal(err)
	}
	if w := wait(containerv1.WorkloadState_WORKLOAD_STATE_EXITED); w.ExitCode != 7 {
		t.Errorf("it ended with %d, want 7: it was killed without being asked", w.ExitCode)
	}
}

// TestListPortsLive: what a container listens on is read from the machine (D507, F111), found by its cgroup with Docker
// and with Podman. The host's own ports are not among them, and a paused one answers and stays paused.
func TestListPortsLive(t *testing.T) {
	cfg := os.Getenv("KILD_DOCKER_CONFORMANCE")
	if cfg == "" {
		t.Skip("set KILD_DOCKER_CONFORMANCE to run against a real daemon")
	}
	host, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = host.Close() }()
	m := defaultsOver(t, cfg)
	m["namePrefix"] = "kild-docker-"
	full, _ := json.Marshal(m)
	b := newBackend(&sdk.Env{InstanceID: "portslive", Logger: slog.New(slog.DiscardHandler)})
	defer b.close()
	if err := b.configure(t.Context(), full); err != nil {
		t.Fatal(err)
	}
	h := handleFor("kild-docker-", "ports-live")
	defer func() {
		_, _ = b.Delete(context.Background(), connect.NewRequest(&containerv1.DeleteRequest{Handle: h}))
	}()
	spec := &containerv1.WorkloadSpec{WorkloadId: "ports-live", Image: &containerv1.Image{Ref: "docker.io/library/alpine:3.20"},
		Process: &containerv1.Process{Command: []string{"sh", "-c", "nc -lk -p 8080 -e cat & nc -lk -s 127.0.0.1 -p 8081 -e cat & nc -lu -p 5353 >/dev/null & exec sleep 3600"}}}
	if _, err := b.Apply(t.Context(), connect.NewRequest(&containerv1.ApplyRequest{Spec: spec, PreferLocalImage: true})); err != nil {
		t.Fatal(err)
	}
	const want = "8080 PROTOCOL_TCP false\n8081 PROTOCOL_TCP true\n5353 PROTOCOL_UDP false\n"
	listens := func() (got string, err error) {
		res, err := b.ListPorts(t.Context(), connect.NewRequest(&containerv1.ListPortsRequest{Handle: h}))
		if err != nil {
			return "", err
		}
		for _, p := range res.Msg.Ports {
			got += fmt.Sprintln(p.Port, p.Protocol, p.Loopback)
		}
		return got, nil
	}
	for end := time.Now().Add(90 * time.Second); ; time.Sleep(50 * time.Millisecond) { // it is pulled first
		got, err := listens()
		if got == want {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("it listens on:\n%s(%v), want\n%sand the host listens on %s", got, err, want, host.Addr())
		}
	}
	cl, err := b.conn()
	if err != nil {
		t.Fatal(err)
	}
	if err := cl.do(t.Context(), "POST", "/containers/"+h+"/pause", nil, nil, nil); err != nil {
		t.Skip("this daemon pauses nothing: ", err) // rootless Podman without cgroup v2 delegation
	}
	if got, err := listens(); got != want {
		t.Errorf("paused it listens on:\n%s(%v)", got, err)
	}
	if d, err := b.inspect(t.Context(), h); err != nil || d.State.Status != "paused" {
		t.Errorf("looking woke it: %+v (%v)", d, err)
	}
}

// Podman knows no StartInterval: Kild has it check while the workload starts, also
// after a check that timed out, and stops once it is healthy or gone.
func TestPodmanChecksSoon(t *testing.T) {
	for last, answer := range map[string]func(http.ResponseWriter){
		"healthy": func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"Status":"healthy"}`)) },
		"gone":    func(w http.ResponseWriter) { http.Error(w, `{"message":"no such container"}`, http.StatusNotFound) },
	} {
		var asked atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch n := asked.Add(1); {
			case r.URL.Path != "/v4.0.0/libpod/containers/web/healthcheck":
				t.Errorf("asked %s", r.URL.Path)
			case n == 1:
				http.Error(w, `{"message":"healthcheck timed out"}`, http.StatusInternalServerError)
			case n < 4:
				_, _ = w.Write([]byte(`{"Status":"unhealthy"}`))
			default:
				answer(w)
			}
		}))
		b := newBackend(&sdk.Env{InstanceID: "podman", Logger: slog.New(slog.DiscardHandler)})
		if _, err := b.cfg.Set(json.RawMessage(`{}`)); err != nil {
			t.Fatal(err)
		}
		tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
		}}
		b.cl = &client{endpoint: srv.URL, base: srv.URL, http: &http.Client{Transport: tr}}
		b.checkSoon("web", healthConfig{StartInterval: int64(time.Millisecond), StartPeriod: int64(10 * time.Second)})
		if n := asked.Load(); n != 4 {
			t.Errorf("%s: %d checks", last, n)
		}
		b.close()
		srv.Close()
	}
}
