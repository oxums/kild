package deploy_test

import (
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
)

type logSink struct {
	mu    sync.Mutex
	lines []string
}

func (s *logSink) add(_, _, stream string, lines ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, l := range lines {
		s.lines = append(s.lines, stream+" "+l)
	}
}

func (s *logSink) all() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.lines, "\n")
}

// TestCrashWhileStartingKeepsItsOutput: a replica that exits before it is
// ready leaves its last output in the deploy logs and the crash message
// (it is deleted right after, with its logs), and the crashed service keeps
// its route with no endpoints, for the crashed page.
func TestCrashWhileStartingKeepsItsOutput(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setSpec(`{"source":{"repo":"github.com/acme/web","branch":"main"},
		"config":{"simulateCrash":true,"replicas":1,"domains":[{"host":"` + host + `","port":8080}]}}`)
	sink := &logSink{}
	gotCrash := make(chan string, 10)
	w.mu.Lock()
	w.runner = jobs.New(w.st, w.cfg)
	w.eng = deploy.New(deploy.Options{Store: w.st, Config: w.cfg, Jobs: w.runner, Components: w.spy, Version: "test",
		Logger: slog.New(slog.DiscardHandler), Logs: sink.add, Redact: func(_, s string) string { return strings.ReplaceAll(s, "settings", "[redacted]") },
		CrashOutput: func(res, dep, replica string, lines []string) {
			gotCrash <- strings.Join(append([]string{res, dep, replica}, lines...), "|")
		}})
	w.runner.Start(w.ctx)
	w.eng.Start(w.ctx)
	w.mu.Unlock()

	d := w.waitState(w.deploy("v1").ID, domain.DeployCrashed, 15*time.Second)
	if !strings.Contains(d.Message, "Exited with code 1 while starting. Its last output: “Error: simulated crash (simulateCrash is on in this service's [redacted]) ⏎ at start (/app/server.js:12:9)”.") {
		t.Errorf("message %q: want the quoted last output, redacted", d.Message)
	}
	if logs := sink.all(); !strings.Contains(logs, "system What the process printed before it exited with code 1:") ||
		!strings.Contains(logs, "system   Error: simulated crash") {
		t.Errorf("deploy logs lack the replica's output:\n%s", logs)
	}

	// The error reader gets the same lines as the replica wrote them (D375).
	if got := <-gotCrash; !strings.HasSuffix(got, "|"+d.ID+"|0|Error: simulated crash (simulateCrash is on in this service's settings)|    at start (/app/server.js:12:9)") {
		t.Errorf("crash output %q", got)
	}

	tables, err := w.engine().RouteTables(w.ctx)
	must(t, err)
	found := false
	for _, tb := range tables {
		for _, rt := range tb.HttpRoutes {
			if slices.Contains(rt.Hosts, host) {
				found = true
				if len(rt.Endpoints) != 0 {
					t.Errorf("crashed service's route has endpoints: %v", rt.Endpoints)
				}
			}
		}
	}
	if !found {
		t.Error("the crashed service lost its route: its domain would get no page (and no certificate)")
	}
}
