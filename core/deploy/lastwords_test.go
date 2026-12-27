package deploy_test

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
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
	read := w.bootWithLog(sink)

	d := w.waitState(w.deploy("v1").ID, domain.DeployCrashed, 15*time.Second)
	if !strings.Contains(d.Message, "Exited with code 1 while starting. Its last output: “Error: simulated crash (simulateCrash is on in this service's [redacted]) ⏎ at start (/app/server.[line]:9)”.") {
		t.Errorf("message %q: want the quoted last output, redacted", d.Message)
	}
	if logs := sink.all(); !strings.Contains(logs, "system What the process printed before it exited with code 1:") ||
		!strings.Contains(logs, "system   Error: simulated crash") {
		t.Errorf("deploy logs lack the replica's output:\n%s", logs)
	}

	// The mask comes before the cut: half a secret is not recognised.
	must(t, w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "deploy.crash.message_chars", 7, ""))
	if d := w.waitState(w.deploy("v2").ID, domain.DeployCrashed, 15*time.Second); !strings.Contains(d.Message, "“…ine]:9)”") {
		t.Errorf("message %q: want the end of the output as it is masked", d.Message)
	}

	// The log gets the same lines as the replica wrote them, before what Kild says about them.
	if got := read.all(); len(got) == 0 || got[0] != d.ID+"-0 "+simulated {
		t.Errorf("read before it was deleted: %q", got)
	}
	if logs := sink.all(); strings.Index(logs, "read "+simulated) > strings.Index(logs, "What the process printed") {
		t.Errorf("what the replica printed comes after what is said about it:\n%s", logs)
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

// simulated is what a replica prints with simulateCrash.
const simulated = "Error: simulated crash (simulateCrash is on in this service's settings)|    at start (/app/server.js:12:9)"

// readLives is what a log collector was asked to read to the end: "workload lines", once per exit.
type readLives struct {
	mu   sync.Mutex
	ends map[string]int64
	got  []string
}

func (r *readLives) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.got)
}

// wait is all once n lives were read: a deployment is crashed first, then cleaned up.
func (r *readLives) wait(n int) []string {
	for end := time.Now().Add(5 * time.Second); len(r.all()) < n && time.Now().Before(end); {
		time.Sleep(20 * time.Millisecond)
	}
	return r.all()
}

// supervised lets the supervisor find the container backend, which the harness keeps out of the store.
type supervised struct {
	*spy
	id string
}

func (s supervised) Instances(ctx context.Context, kind string) ([]*domain.ComponentInstance, error) {
	if kind == deploy.KindContainer {
		return []*domain.ComponentInstance{{ID: s.id, Kind: kind, Component: "c/fake", Name: "c", IsDefault: true, Enabled: true}}, nil
	}
	return s.spy.Instances(ctx, kind)
}

// bootWithLog starts an engine with a log collector that comes only when it is
// asked: every pass of it is too late. It reads from the backend, as the real one does.
func (w *world) bootWithLog(sink *logSink) *readLives {
	r := &readLives{ends: map[string]int64{}}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.runner = jobs.New(w.st, w.cfg)
	w.eng = deploy.New(deploy.Options{Store: w.st, Config: w.cfg, Jobs: w.runner, Components: supervised{w.spy, w.inst["c"]}, Version: "test",
		Logger: slog.New(slog.DiscardHandler), Logs: sink.add, Redact: func(_, s string) string {
			return strings.NewReplacer("settings", "[redacted]", "js:12", "[line]").Replace(s)
		},
		ReadLog: func(ctx context.Context, inst, handle string, x *containerv1.Workload) {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.ends[handle] == x.FinishedAtMs {
				return
			}
			c, err := w.spy.Container(inst)
			if err != nil {
				w.t.Error(err)
				return
			}
			st, err := c.Logs(ctx, connect.NewRequest(&containerv1.LogsRequest{Handle: handle}))
			if err != nil {
				w.t.Error(err)
				return
			}
			defer func() { _ = st.Close() }()
			var out []string
			for st.Receive() {
				for _, l := range st.Msg().Entries {
					if l.Stream != containerv1.LogStream_LOG_STREAM_SYSTEM {
						out = append(out, l.Text)
					}
				}
			}
			if st.Err() != nil {
				w.t.Errorf("%s was deleted before it was read: %v", handle, st.Err())
			}
			r.ends[handle] = x.FinishedAtMs
			text := strings.Join(out, "|")
			r.got = append(r.got, x.WorkloadId+" "+text)
			sink.add("", "", "read", text)
		}})
	w.runner.Start(w.ctx)
	w.eng.Start(w.ctx)
	return r
}

// TestCrashLoopIsRead: a service that went live and dies again and again. Every
// life of it is read before the restart deletes it, and before Kild says that it ended.
func TestCrashLoopIsRead(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setSpec(`{"source":{"image":"alpine"},"config":{"replicas":2,"restartPolicy":"on-failure","restartMaxRetries":4}}`)
	var applied atomic.Int32
	w.spy.onApply = func(s *containerv1.WorkloadSpec) {
		life := "50ms"
		if applied.Add(1) <= 2 {
			life = "2s" // long enough to go live on a busy machine
		}
		s.RuntimeHints["fake/exitAfter"], s.RuntimeHints["fake/exitCode"], s.RuntimeHints["fake/lastWords"] = life, "1", "Error: no connection"
	}
	sink := &logSink{}
	read := w.bootWithLog(sink)
	d := w.waitState(w.deploy("v1").ID, domain.DeployCrashed, 20*time.Second)
	if d.Attempt != 4 {
		t.Fatalf("it started again %d times, want 4: %s", d.Attempt, d.Message)
	}
	started := int(applied.Load())
	lives := read.wait(started)
	// Two replicas, started again four times together. The last crash also stops the other one, which may not have died yet.
	if died := strings.Count(strings.Join(lives, "\n"), "Error: no connection"); len(lives) != started || started != 6 || died < 5 {
		t.Errorf("%d of %d lives were read before they were deleted, %d of them with their error:\n%s", len(lives), started, died, sink.all())
	}
	reads, ended := 0, 0
	for _, l := range strings.Split(sink.all(), "\n") {
		switch {
		case strings.HasPrefix(l, "read "):
			reads++
		case strings.Contains(l, "exited with code 1"):
			if ended++; reads < ended {
				t.Errorf("Kild says that a replica ended before the log has what it printed:\n%s", sink.all())
			}
		}
	}
}

// TestEveryReplicaIsRead: one that crashes while it starts ends the deployment, and the others are deleted with it.
func TestEveryReplicaIsRead(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setSpec(`{"source":{"image":"alpine"},"config":{"replicas":3,"simulateCrash":true}}`)
	read := w.bootWithLog(&logSink{})
	w.waitState(w.deploy("v1").ID, domain.DeployCrashed, 15*time.Second)
	if got := read.wait(3); len(got) != 3 {
		t.Errorf("%d of 3 replicas were read before they were deleted: %q", len(got), got)
	}
}

// TestShortRunIsRead: a scheduled run is deleted as soon as it ends, mostly
// before the log collector's next pass; where Kild quotes it, it is masked.
func TestShortRunIsRead(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setSpec(`{"source":{"image":"alpine"},"config":{"cronSchedule":"0 0 1 1 *","simulateCrash":true}}`)
	read := w.bootWithLog(&logSink{})
	w.waitState(w.deploy("cron").ID, domain.DeployActive, 15*time.Second)
	must(t, w.st.Tx(w.ctx, func(tx store.Tx) error {
		_, err := w.engine().RunCronNow(w.ctx, tx, w.env.ID, w.resID)
		return err
	}))
	for end := time.Now().Add(15 * time.Second); ; time.Sleep(30 * time.Millisecond) {
		h, err := w.engine().CronHistory(w.ctx, w.proj.ID, w.env.ID, w.resID)
		must(t, err)
		if len(h) == 1 && h[0].Status == "failed" {
			if said := strings.Join(h[0].Output, "\n"); !strings.Contains(said, "in this service's [redacted]") {
				t.Errorf("the run's record is not masked: %q", said)
			}
			if got := read.all(); len(got) != 1 || !strings.HasSuffix(got[0], " "+simulated) {
				t.Errorf("read before the run was deleted: %q", got)
			}
			return
		}
		if time.Now().After(end) {
			t.Fatalf("the run did not end: %+v", h)
		}
	}
}
