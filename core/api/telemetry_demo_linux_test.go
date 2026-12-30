//go:build linux

package api_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/telemetry"
	"github.com/lu2000luk/kild/core/telemetry/cgroup"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	_ "github.com/lu2000luk/kild/plugins/telemetry/victoria"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// The observability demo (OXU-637): a real process in a real cgroup, behind a
// minimal container backend (c/obs-demo), its logs and cgroup metrics flowing
// through the collector into o/victoria, and back out through the logs API
// (past the in-memory ring), the live metrics topic and the metrics history.
//
// Opt-in, Linux, root, and VictoriaLogs/VictoriaMetrics available (downloaded
// to KILD_OBS_DEMO_BIN once):
//
//	KILD_OBS_DEMO=1 KILD_OBS_DEMO_BIN=/var/lib/kild-obs/bin go test -run TestObservabilityDemo ./core/api
//
// Everything it creates is named kild-obs-demo and removed at the end.

var demoWL struct {
	mu     sync.Mutex
	labels map[string]string
	lines  []*containerv1.LogEntry
	cg     string
	pid    int
}

func init() {
	sdk.Register("c/obs-demo", func(env *sdk.Env) (*sdk.Plugin, error) {
		return &sdk.Plugin{
			Info: sdk.Info{ID: "c/obs-demo", Kind: "container", Version: "0.0.1", DisplayName: "Observability demo backend",
				Contracts: map[string][]string{"container": {"1.0"}}, InstanceSchema: []byte(`{"type":"object","properties":{}}`), ConfigVersion: 1},
			Configure: func(context.Context, json.RawMessage) error { return nil },
			Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
				mux.Handle(containerv1connect.NewContainerServiceHandler(demoBackend{}, opts...))
			},
		}, nil
	})
}

type demoBackend struct {
	containerv1connect.UnimplementedContainerServiceHandler
}

func (demoBackend) List(context.Context, *connect.Request[containerv1.ListRequest]) (*connect.Response[containerv1.ListResponse], error) {
	demoWL.mu.Lock()
	defer demoWL.mu.Unlock()
	out := &containerv1.ListResponse{}
	if demoWL.labels != nil {
		out.Workloads = append(out.Workloads, &containerv1.Workload{Handle: "kild-obs-demo", State: containerv1.WorkloadState_WORKLOAD_STATE_RUNNING,
			Spec: &containerv1.WorkloadSpec{Labels: demoWL.labels}})
	}
	return connect.NewResponse(out), nil
}

func (demoBackend) Logs(ctx context.Context, req *connect.Request[containerv1.LogsRequest], stream *connect.ServerStream[containerv1.LogsResponse]) error {
	sent := 0
	for {
		demoWL.mu.Lock()
		var batch []*containerv1.LogEntry
		for _, e := range demoWL.lines[sent:] {
			if e.TimeMs >= req.Msg.SinceMs {
				batch = append(batch, e)
			}
		}
		sent = len(demoWL.lines)
		demoWL.mu.Unlock()
		if len(batch) > 0 {
			if err := stream.Send(&containerv1.LogsResponse{Entries: batch}); err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Stats is what a real backend does: cgroup v2 files for CPU and memory, the
// workload's net/dev for traffic.
func (demoBackend) Stats(ctx context.Context, _ *connect.Request[containerv1.StatsRequest], stream *connect.ServerStream[containerv1.StatsResponse]) error {
	var prev cgroup.Sample
	var prevNet cgroup.NetCounters
	for {
		demoWL.mu.Lock()
		cg, pid := demoWL.cg, demoWL.pid
		demoWL.mu.Unlock()
		if cur, err := cgroup.Read(cg); err == nil {
			r := cgroup.Rates(prev, cur)
			net, _ := cgroup.NetDev(pid)
			dt := cur.Time.Sub(prev.Time).Seconds()
			ws := &containerv1.WorkloadStats{Handle: "kild-obs-demo", Cpu: r.CPU, MemoryBytes: cur.MemoryBytes, MemoryLimitBytes: cur.MemoryLimitBytes,
				Pids: uint32(cur.Pids), IoReadBps: r.IOReadBps, IoWriteBps: r.IOWriteBps, OomKills: cur.OOMKills, CpuThrottledUs: r.ThrottledUsecs}
			if !prev.Time.IsZero() && dt > 0 {
				ws.NetRxBps, ws.NetTxBps = uint64(float64(net.RxBytes-prevNet.RxBytes)/dt), uint64(float64(net.TxBytes-prevNet.TxBytes)/dt)
				if err := stream.Send(&containerv1.StatsResponse{TimeMs: cur.Time.UnixMilli(), Stats: []*containerv1.WorkloadStats{ws}}); err != nil {
					return err
				}
			}
			prev, prevNet = cur, net
		}
		select {
		case <-ctx.Done():
			return nil
		// Not what is asked: the fake backend's container is the same replica, and the newest sample is
		// the one shown. The fake's come so rarely that the live topic cannot hit them each time.
		case <-time.After(130 * time.Millisecond):
		}
	}
}

func TestObservabilityDemo(t *testing.T) {
	if os.Getenv("KILD_OBS_DEMO") != "1" {
		t.Skip("opt-in: KILD_OBS_DEMO=1 (Linux, root, cgroup v2)")
	}
	if os.Geteuid() != 0 {
		t.Skip("needs root to create a cgroup")
	}
	binDir := os.Getenv("KILD_OBS_DEMO_BIN")
	dataDir := "/var/lib/kild-obs/demo"
	_ = os.RemoveAll(dataDir)
	t.Cleanup(func() { _ = os.RemoveAll(dataDir) })

	h := newHarness(t)
	owner := h.setupOwner()
	inst := config.Ref{Scope: config.ScopeInstance}
	for k, v := range map[string]any{"logs.buffer.lines": 5, "telemetry.pipeline.flush_interval": 200, "telemetry.collect.stats_interval": 5000, // the fake container of the same replica; the demo sends every 130 ms
		"telemetry.collect.discover_interval": 500, "telemetry.metrics.store_interval": 1000} {
		if err := h.cfg.Set(inst, k, v, ""); err != nil {
			t.Fatal(k, err)
		}
	}
	waitServing := func(id string) {
		t.Helper()
		for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(100 * time.Millisecond) {
			var v struct {
				Instance struct{ State, Reason string }
			}
			owner.ok("GET", "/v1/components/"+id, nil, &v)
			if v.Instance.State == "serving" {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("component %s: %s %s", id, v.Instance.State, v.Instance.Reason)
			}
		}
	}
	var vic, be struct{ ID string }
	owner.ok("POST", "/v1/components", map[string]any{"component": "o/victoria", "name": "Telemetry", "config": map[string]any{
		"logsPort": 18520, "metricsPort": 18521, "binDir": binDir, "dataDir": dataDir, "readyWaitSeconds": 120, "mode": "standard",
		"logsRetentionDays": 7, "metricsRetentionDays": 30, "maxDiskPercent": 10, "memoryPercent": 25, "lightMemoryMB": 64,
		"downloadURL": "https://github.com/VictoriaMetrics/{repo}/releases/download/{version}/{asset}", "downloadTimeoutSeconds": 600,
		"logsVersion": "v1.56.0", "metricsVersion": "v1.158.0", "streamFields": []string{"environment", "service", "deployment", "replica", "stream"},
		"defaultLimit": 100, "maxLimit": 10000, "maxPointsPerSeries": 11000, "queryTimeoutSeconds": 30, "startupGraceSeconds": 900,
		"stopTimeoutSeconds": 30, "restartBackoffSeconds": 30, "logFileMB": 10, "tailBuffer": 1024}}, &vic)
	waitServing(vic.ID)

	p := owner.project("obs-demo")
	resID := deployedService(t, owner, p.Environment.ID)
	var deps []struct{ ID string }
	owner.ok("GET", "/v1/resources/"+resID+"/deployments", nil, &deps)

	// The workload: a shell loop that logs and burns CPU, in its own cgroup with a memory limit.
	cg := filepath.Join(cgroup.Root, "kild-obs-demo")
	if err := os.Mkdir(cg, 0o755); err != nil && !os.IsExist(err) {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cg, "memory.max"), []byte("67108864"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", `i=0; while :; do echo "kild-obs-demo line $i"; i=$((i+1)); x=0; while [ $x -lt 3000 ]; do x=$((x+1)); done; done`)
	out, _ := cmd.StdoutPipe()
	// Started inside the cgroup: memory stays charged to the cgroup it was first used in, so a shell moved there later shows none.
	dir, err := os.Open(cg)
	if err != nil {
		t.Fatal(err)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(dir.Fd())}
	err = cmd.Start()
	_ = dir.Close()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		for i := 0; i < 50 && os.Remove(cg) != nil; i++ {
			time.Sleep(20 * time.Millisecond)
		}
	})
	demoWL.mu.Lock()
	demoWL.labels = map[string]string{telemetry.LabelResource: resID, telemetry.LabelDeployment: deps[0].ID,
		telemetry.LabelEnvironment: p.Environment.ID, telemetry.LabelReplica: "0"}
	demoWL.cg, demoWL.pid = cg, cmd.Process.Pid
	demoWL.mu.Unlock()
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			demoWL.mu.Lock()
			demoWL.lines = append(demoWL.lines, &containerv1.LogEntry{TimeMs: time.Now().UnixMilli(), Stream: containerv1.LogStream_LOG_STREAM_STDOUT, Text: sc.Text()})
			demoWL.mu.Unlock()
		}
	}()
	owner.ok("POST", "/v1/components", map[string]any{"component": "c/obs-demo", "name": "Demo backend", "config": map[string]any{}}, &be)
	waitServing(be.ID)

	// 1. Logs: far more lines than the ring keeps (5), so they came back from VictoriaLogs.
	var lines []logLine
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(300 * time.Millisecond) {
		owner.ok("GET", "/v1/resources/"+resID+"/logs?limit=200&q="+url.QueryEscape("kild-obs-demo line"), nil, &lines)
		if len(lines) >= 50 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d demo lines through the logs API", len(lines))
		}
	}
	for i := 1; i < len(lines); i++ {
		if lines[i].Seq <= lines[i-1].Seq {
			t.Fatalf("seqs not increasing at %d", i)
		}
	}
	t.Logf("logs API: %d demo lines (ring keeps 5), first %q, last %q", len(lines), lines[0].Text, lines[len(lines)-1].Text)

	// 2. Live metrics topic: the cgroup's CPU and memory, with its 64 MiB limit.
	u := h.srv.URL + "/v1/live/stream?topic=env." + p.Environment.ID + ".metrics"
	req, _ := http.NewRequest("GET", u, nil)
	req.Header.Set("Accept", "text/event-stream")
	srvURL, _ := url.Parse(h.srv.URL)
	for _, ck := range owner.hc.Jar.Cookies(srvURL) {
		req.AddCookie(ck)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := http.DefaultClient.Do(req.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	found, last := false, ""
	for sc.Scan() && !found {
		data, ok := strings.CutPrefix(sc.Text(), "data:")
		if ok {
			last = data
		}
		if !ok || !strings.Contains(data, resID) {
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(data), &ev) != nil {
			continue
		}
		if m := findResource(ev, resID); m != nil {
			cpu, _ := m["cpu"].(float64)
			mem, _ := strconv.ParseFloat(fmt.Sprint(m["memoryBytes"]), 64)
			lim, _ := strconv.ParseFloat(fmt.Sprint(m["memoryLimitBytes"]), 64)
			if cpu > 0.05 && mem > 0 && lim == 64<<20 {
				t.Logf("live metrics: cpu %.2f cores, memory %.1f MiB of %.0f MiB", cpu, mem/(1<<20), lim/(1<<20))
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("no live sample with the cgroup's numbers: %v; the last one: %s", sc.Err(), last)
	}

	// 3. Metric history from VictoriaMetrics.
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(time.Second) {
		var hist struct {
			CPU []float64 `json:"cpu"`
			Mem []uint64  `json:"mem"`
		}
		owner.ok("GET", "/v1/resources/"+resID+"/metrics?range=5m", nil, &hist)
		nonzero := 0
		for i := range hist.CPU {
			if hist.CPU[i] > 0 && hist.Mem[i] > 0 {
				nonzero++
			}
		}
		if nonzero >= 2 {
			t.Logf("metrics history: %d of %d points from VictoriaMetrics", nonzero, len(hist.CPU))
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("metric history has %d real points", nonzero)
		}
	}
}

// findResource finds the {resourceId: id, ...} object in a decoded live event.
func findResource(v any, id string) map[string]any {
	switch x := v.(type) {
	case map[string]any:
		if x["resourceId"] == id {
			return x
		}
		for _, c := range x {
			if m := findResource(c, id); m != nil {
				return m
			}
		}
	case []any:
		for _, c := range x {
			if m := findResource(c, id); m != nil {
				return m
			}
		}
	}
	return nil
}
