package sandbox

import (
	"time"

	"github.com/lu2000luk/kild/core/deploy"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// The image pull of a starting sandbox (D150): the backend reports it on the
// workload (container.v1 Workload.pull) while waitRunning polls; deploy's
// tracker turns it into bytes, a smoothed speed and an ETA. Get and List show
// it while the sandbox starts, Options.Pull publishes it (sandbox.pull on
// env.<id>), and the boot keeps how long the pull and the rest took.

// pullWatch follows one start's pull.
type pullWatch struct {
	t      *deploy.PullTracker
	envID  string
	every  time.Duration
	window time.Duration
	sent   time.Time
}

// watchPull starts following rec's pull; the start drops it with endPull.
func (m *Manager) watchPull(rec *record) *pullWatch {
	c := rec.env().chain()
	w := &pullWatch{t: deploy.NewPullTracker(rec.ID, rec.Image), envID: rec.EnvironmentID, every: setPullPublishEvery.Get(m.cfg, c), window: setPullSpeedWindow.Get(m.cfg, c)}
	m.mu.Lock()
	m.pulls[rec.ID] = w
	m.mu.Unlock()
	return w
}

func (m *Manager) endPull(id string) {
	m.mu.Lock()
	delete(m.pulls, id)
	m.mu.Unlock()
}

// observePull feeds one poll's workload to rec's pull, if a start follows one,
// and publishes it on a phase change or every sandbox.pull.publish_interval.
func (m *Manager) observePull(rec *record, wl *containerv1.Workload) {
	m.mu.Lock()
	w := m.pulls[rec.ID]
	m.mu.Unlock()
	if w == nil || wl.GetPull() == nil {
		return
	}
	now := m.o.Now()
	was, is := w.t.Observe(now, w.window, wl.GetPull())
	if m.o.Pull != nil && (is != was || now.Sub(w.sent) >= w.every) {
		w.sent = now
		st, _ := w.t.State()
		m.o.Pull(w.envID, st)
	}
}

// withPull fills in a starting sandbox's pull for the API.
func (m *Manager) withPull(rec *record) {
	if rec.State != StateCreating {
		return
	}
	m.mu.Lock()
	w := m.pulls[rec.ID]
	m.mu.Unlock()
	if w == nil {
		return
	}
	if st, ok := w.t.State(); ok {
		rec.Pull = &st
	}
}

// bootTimes splits a start that took took into the image pull (as the
// backend timed it; none when cached) and the rest, in milliseconds. The rest
// is at least 1, as 0 means not measured.
func bootTimes(took time.Duration, st deploy.PullState, pulled bool) (bootMs, pullMs int64) {
	var pull time.Duration
	if pulled && !st.Cached && st.FinishedAt != nil {
		pull = min(max(st.FinishedAt.Sub(st.StartedAt), 0), took)
	}
	return max((took - pull).Milliseconds(), 1), pull.Milliseconds()
}
