package sandbox

import (
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// TestBootTimes: the pull (as the backend timed it) is taken out of the start; a cached image costs nothing.
func TestBootTimes(t *testing.T) {
	t0 := time.UnixMilli(1_000_000)
	end := t0.Add(38 * time.Second)
	pulled := deploy.PullState{Phase: "done", StartedAt: t0, FinishedAt: &end}
	cases := []struct {
		name         string
		took         time.Duration
		st           deploy.PullState
		ok           bool
		boot, pullMs int64
	}{
		{"pulled", 39400 * time.Millisecond, pulled, true, 1400, 38000},
		{"cached", 1500 * time.Millisecond, deploy.PullState{Phase: "done", Cached: true, StartedAt: t0, FinishedAt: &end}, true, 1500, 0},
		{"no report", 2 * time.Second, deploy.PullState{}, false, 2000, 0},
		{"unfinished", 2 * time.Second, deploy.PullState{Phase: "downloading", StartedAt: t0}, true, 2000, 0},
		{"pull longer than the start (clocks)", 10 * time.Second, pulled, true, 1, 10000},
		{"instant", 0, deploy.PullState{}, false, 1, 0},
	}
	for _, c := range cases {
		boot, pull := bootTimes(c.took, c.st, c.ok)
		if boot != c.boot || pull != c.pullMs {
			t.Errorf("%s: got boot %d pull %d, want %d %d", c.name, boot, pull, c.boot, c.pullMs)
		}
	}
}

// TestPullWatch: a starting sandbox's reports reach Get/List and the publisher; a running one shows none.
func TestPullWatch(t *testing.T) {
	now := time.UnixMilli(5_000_000)
	var sent []deploy.PullState
	m := New(Options{Config: config.NewResolver(config.NewMemStore(), nil), Now: func() time.Time { return now },
		Pull: func(envID string, p deploy.PullState) {
			if envID != "env_1" {
				t.Errorf("published on %q", envID)
			}
			sent = append(sent, p)
		}})
	rec := &record{Sandbox: Sandbox{ID: "sandbox_1", EnvironmentID: "env_1", Image: "node:22", State: StateCreating}}
	w := m.watchPull(rec)
	report := func(phase string, cur uint64) *containerv1.Workload {
		return &containerv1.Workload{Pull: &containerv1.ImagePull{Phase: phase, StartedAtMs: 5_000_000,
			Layers: []*containerv1.PullLayer{{Id: "a", Status: "downloading", Current: cur, Total: 1000}}}}
	}
	m.observePull(rec, &containerv1.Workload{}) // no pull reported
	m.withPull(rec)
	if rec.Pull != nil || len(sent) != 0 {
		t.Fatal("a workload without a pull report showed one")
	}
	m.observePull(rec, report("downloading", 100))
	now = now.Add(100 * time.Millisecond)
	m.observePull(rec, report("downloading", 200)) // within the publish interval
	if len(sent) != 1 || sent[0].ResourceID != "sandbox_1" || sent[0].Image != "node:22" {
		t.Fatalf("sent %+v, want one update for sandbox_1", sent)
	}
	now = now.Add(time.Second)
	m.observePull(rec, report("downloading", 600))
	if len(sent) != 2 || sent[1].DoneBytes != 600 || sent[1].TotalBytes != 1000 {
		t.Fatalf("second update %+v", sent)
	}
	m.withPull(rec)
	if rec.Pull == nil || rec.Pull.Phase != "downloading" || rec.Pull.DoneBytes != 600 {
		t.Fatalf("Get shows %+v", rec.Pull)
	}
	m.observePull(rec, report("done", 1000)) // a phase change goes out at once
	if len(sent) != 3 || sent[2].Phase != "done" {
		t.Fatalf("done not sent: %+v", sent)
	}
	if st, ok := w.t.State(); !ok || st.FinishedAt == nil {
		t.Fatal("a done pull has no end")
	}
	running := &record{Sandbox: Sandbox{ID: "sandbox_1", State: StateRunning}}
	m.withPull(running)
	if running.Pull != nil {
		t.Fatal("a running sandbox showed a pull")
	}
	m.endPull(rec.ID)
	rec.Pull = nil
	m.withPull(rec)
	if rec.Pull != nil {
		t.Fatal("a pull outlived its start")
	}
}
