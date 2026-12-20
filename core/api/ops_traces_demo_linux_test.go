//go:build linux

package api_test

import (
	"bytes"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// The P2 observability demo (OXU-643): real o/victoria (logs, metrics,
// traces), an OpenTelemetry-instrumented program (test/obs/otel-demo) sending
// with the OTEL_* variables Kild hands out, the trace read back through the
// API, and an uptime monitor firing and resolving as its target goes down and
// up. Prints the RSS of the Victoria processes.
//
//	KILD_OBS_P2_DEMO=1 KILD_OBS_DEMO_BIN=/var/lib/kild-obs/bin KILD_OBS_DEMO_APP=bin/linux/kild-obs-otel-demo \
//	  [KILD_OBS_DEMO_MODE=light|standard] go test -run TestObservabilityP2Demo ./core/api
//
// Ports 20001–20020; data in /var/lib/kild-obs/p2demo, removed at the end.
func TestObservabilityP2Demo(t *testing.T) {
	if os.Getenv("KILD_OBS_P2_DEMO") != "1" {
		t.Skip("opt-in: KILD_OBS_P2_DEMO=1 (Linux)")
	}
	app := os.Getenv("KILD_OBS_DEMO_APP")
	mode := os.Getenv("KILD_OBS_DEMO_MODE")
	if mode == "" {
		mode = "light"
	}
	dataDir := "/var/lib/kild-obs/p2demo"
	_ = os.RemoveAll(dataDir)
	t.Cleanup(func() { _ = os.RemoveAll(dataDir) })

	h := newHarness(t)
	owner := h.setupOwner()
	inst := config.Ref{Scope: config.ScopeInstance}
	for k, v := range map[string]any{"telemetry.pipeline.flush_interval": 200, "monitors.tick": 500, "monitors.min_interval": 1000,
		"monitors.uptime.allow_local": true} {
		if err := h.cfg.Set(inst, k, v, ""); err != nil {
			t.Fatal(k, err)
		}
	}
	var vic struct{ ID string }
	owner.ok("POST", "/v1/components", map[string]any{"component": "o/victoria", "name": "Telemetry", "config": map[string]any{
		"logsPort": 20001, "metricsPort": 20002, "tracesPort": 20003, "binDir": os.Getenv("KILD_OBS_DEMO_BIN"), "dataDir": dataDir, "mode": mode,
		"readyWaitSeconds": 120, "downloadTimeoutSeconds": 600, "traces": true}}, &vic)
	for deadline := time.Now().Add(3 * time.Minute); ; time.Sleep(100 * time.Millisecond) {
		var v struct {
			Instance struct{ State, Reason string }
		}
		owner.ok("GET", "/v1/components/"+vic.ID, nil, &v)
		if v.Instance.State == "serving" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("o/victoria: %s %s", v.Instance.State, v.Instance.Reason)
		}
	}
	p := owner.project("p2-demo")
	pid := p.Project.ID
	resID := deployedService(t, owner, p.Environment.ID)

	// ---- an instrumented program sends a trace ----
	var vars struct{ Env map[string]string }
	owner.ok("GET", "/v1/resources/"+resID+"/otlp", nil, &vars)
	cmd := exec.Command(app)
	cmd.Env = os.Environ()
	for k, v := range vars.Env {
		t.Logf("%s=%s", k, map[bool]string{true: v[:min(len(v), 40)] + "…", false: v}[k == "OTEL_EXPORTER_OTLP_HEADERS"])
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("otel-demo: %v %s", err, errb.String())
	}
	traceID := strings.TrimSpace(out.String())
	t.Logf("otel-demo sent trace %s", traceID)
	var trace struct {
		Spans []struct {
			Name, Service, ParentSpanID, StatusMessage, Kind string
			DurationUs                                       int64
			Error                                            bool
		}
	}
	for deadline := time.Now().Add(30 * time.Second); len(trace.Spans) < 3; time.Sleep(250 * time.Millisecond) {
		res := owner.do("GET", "/v1/projects/"+pid+"/traces/"+traceID, nil, &trace)
		_ = res.Body.Close()
		if time.Now().After(deadline) {
			t.Fatalf("trace never readable: %d spans", len(trace.Spans))
		}
	}
	for _, s := range trace.Spans {
		t.Logf("  span %-22s %-7s %6dµs error=%v %s (service.name=%s)", s.Name, s.Kind, s.DurationUs, s.Error, s.StatusMessage, s.Service)
	}
	var search struct {
		Items []struct{ TraceID, RootName string }
	}
	owner.ok("GET", "/v1/projects/"+pid+"/traces?errors=true&q=%40http.route%3D%2Fcheckout", nil, &search)
	if len(search.Items) != 1 || search.Items[0].TraceID != traceID || search.Items[0].RootName != "POST /checkout" {
		t.Fatalf("search: %+v", search.Items)
	}
	t.Logf("search by @http.route=/checkout errors=true found %s (%s)", traceID, search.Items[0].RootName)

	// ---- an uptime monitor fires and resolves ----
	target := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })}
	startTarget := func() {
		ln, err := net.Listen("tcp", "127.0.0.1:20020")
		if err != nil {
			t.Fatal(err)
		}
		target = &http.Server{Handler: target.Handler}
		go func() { _ = target.Serve(ln) }()
	}
	startTarget()
	var m struct{ ID string }
	owner.ok("POST", "/v1/projects/"+pid+"/monitors", map[string]any{"name": "Checkout up", "kind": "uptime", "url": "http://127.0.0.1:20020/health",
		"intervalSeconds": 1, "forSeconds": 2}, &m)
	wait := func(want string) {
		t.Helper()
		start := time.Now()
		var got struct {
			State struct{ State, Message string }
		}
		for deadline := time.Now().Add(30 * time.Second); got.State.State != want; time.Sleep(100 * time.Millisecond) {
			owner.ok("GET", "/v1/projects/"+pid+"/monitors/"+m.ID, nil, &got)
			if time.Now().After(deadline) {
				t.Fatalf("monitor %s, want %s", got.State.State, want)
			}
		}
		t.Logf("monitor %-8s after %4dms: %s", want, time.Since(start).Milliseconds(), got.State.Message)
	}
	wait("ok")
	_ = target.Close()
	t.Log("target stopped")
	wait("pending")
	wait("firing")
	startTarget()
	t.Log("target started")
	wait("ok")
	_ = target.Close()
	var act []struct{ Kind, Text string }
	owner.ok("GET", "/v1/projects/"+pid+"/activity", nil, &act)
	for _, a := range act {
		if strings.HasPrefix(a.Kind, "alert.") {
			t.Logf("activity: %s %q", a.Kind, a.Text)
		}
	}

	// ---- memory ----
	time.Sleep(5 * time.Second)
	procs, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, f := range procs {
		b, _ := os.ReadFile(f)
		cl := string(bytes.ReplaceAll(b, []byte{0}, []byte(" ")))
		if !strings.Contains(cl, dataDir) || !strings.Contains(cl, "victoria-") {
			continue
		}
		st, _ := os.ReadFile(filepath.Join(filepath.Dir(f), "status"))
		for _, l := range strings.Split(string(st), "\n") {
			if strings.HasPrefix(l, "VmRSS:") {
				name := filepath.Base(strings.Fields(cl)[0])
				kb, _ := strconv.Atoi(strings.Fields(l)[1])
				t.Logf("RSS (%s mode) %-22s %6.1f MiB", mode, name, float64(kb)/1024)
			}
		}
	}
}
