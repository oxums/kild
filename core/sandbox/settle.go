package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Saving or restoring a sandbox can lose its answer: the connection to a node
// ends, or a restart comes between. No answer is not a no. What the backend shows
// decides, and until it can show something the sandbox stays "pausing" or
// "resuming", with nothing deleted, and the reaper asks for the same thing again.

const (
	codeEnded   = "sandbox_ended"
	codeUnclear = "outcome_unknown"
)

// Ended reports that a pause found the sandbox's process gone with nothing
// saved, so there is nothing left to keep.
func Ended(err error) bool {
	var p *Problem
	return errors.As(err, &p) && p.Code == codeEnded
}

// Unclear reports that a failed call does not say what became of the sandbox:
// its backend or node did not answer. Try again later, and delete nothing for it.
func Unclear(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var p interface {
		Problem() (int, string, string, string)
	}
	if !errors.As(err, &p) {
		return false
	}
	status, code, _, _ := p.Problem()
	return code == codeUnclear || code == "node_outcome_unknown" || status == 503
}

// saving is the context of a save or a restore. It outlives the request: a
// browser that leaves must not end one half-way.
func (m *Manager) saving(ctx context.Context, rec *record) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), setSaveTimeout.Get(m.cfg, rec.env().chain()))
	stop := context.AfterFunc(m.ctx, cancel)
	return ctx, func() { stop(); cancel() }
}

type seen int

const (
	unknown seen = iota // no answer, half-way through a start, or a state its backend cannot read
	runs
	saved // its process ended when its checkpoint was written
	ended // its process is gone, and nothing says it was saved
)

var reSaved = regexp.MustCompile(`saved as checkpoint (\S+)`)

// look asks the backend what became of a sandbox. A checkpoint it names becomes rec's.
func (m *Manager) look(ctx context.Context, rec *record) (seen, *containerv1.Workload) {
	c, err := m.comps.Container(rec.Backend)
	if err != nil || m.ctx.Err() != nil {
		return unknown, nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), link.SetCallTimeout.Get(m.cfg, config.Instance))
	defer cancel()
	res, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{LabelSandbox: rec.ID}}))
	if err != nil {
		return unknown, nil
	}
	for _, w := range res.Msg.Workloads {
		if w.GetSpec().GetLabels()[LabelSandbox] != rec.ID {
			continue
		}
		switch w.State {
		case containerv1.WorkloadState_WORKLOAD_STATE_RUNNING, containerv1.WorkloadState_WORKLOAD_STATE_STOPPING:
			return runs, w
		case containerv1.WorkloadState_WORKLOAD_STATE_FAILED: // a start from the files that did not work out: nothing runs
			return ended, w
		case containerv1.WorkloadState_WORKLOAD_STATE_EXITED:
			if s := reSaved.FindStringSubmatch(w.Message); s != nil && strings.HasPrefix(s[1], rec.ID+"-pause-") {
				rec.Checkpoint = s[1]
				return saved, w
			}
			return ended, w
		}
		return unknown, w
	}
	return ended, nil
}

// lost: this error leaves open whether the call happened.
func lost(err error) bool {
	switch connect.CodeOf(err) {
	case connect.CodeFailedPrecondition, connect.CodeNotFound, connect.CodeUnimplemented, connect.CodeInvalidArgument:
		return false
	}
	return true
}

// begun: this error leaves open whether the backend is at work on the call since
// now, unlike one that says what went wrong.
func begun(err error) bool {
	switch connect.CodeOf(err) {
	case connect.CodeUnknown, connect.CodeUnavailable, connect.CodeAborted, connect.CodeDeadlineExceeded, connect.CodeCanceled:
		return !neverSent(err)
	}
	return false
}

// atWork: the backend is still at the call, however long that takes: it says so, or
// the first one got no answer in time. A sandbox that "runs" may end any moment then.
func atWork(err error, again bool) bool {
	return connect.CodeOf(err) == connect.CodeAborted || !again && begun(err)
}

// neverSent: the call did not leave the server, so nothing happened.
func neverSent(err error) bool {
	var u *nodes.Unreachable
	return errors.As(err, &u)
}

func (m *Manager) late(rec *record) bool {
	return m.o.Now().Sub(rec.Since) >= setSaveTimeout.Get(m.cfg, rec.env().chain())
}

// unclear keeps rec as it is, half-way, and says so.
func (m *Manager) unclear(ctx context.Context, rec *record, what string, err error) error {
	why := "Kild got no clear answer while " + what + " it, so it does not know yet whether that worked. Nothing was deleted, and it asks again on its own."
	if errors.Is(err, context.DeadlineExceeded) || connect.CodeOf(err) == connect.CodeDeadlineExceeded {
		why += " It took longer than sandbox.save_timeout allows: raise that if it happens often."
	}
	rec.Message = why
	if begun(err) {
		rec.Since = m.o.Now()
	}
	return m.saveWith(ctx, rec, problem(502, codeUnclear, "Not known yet", why+" The last answer: "+cmsg(err)))
}

// paused settles a pause. err is the backend's answer, nil when it saved the
// sandbox; again: this was not the first try, so an earlier one may still be at work.
func (m *Manager) paused(ctx context.Context, rec *record, err error, again bool) error {
	at, w := saved, (*containerv1.Workload)(nil)
	switch {
	case err == nil:
	case neverSent(err) && !again:
		at = runs
	default:
		// Without a clear answer an ended process is never the end of it, however long
		// that takes: what it had may be saved, and only the note of that is missing.
		if at, w = m.look(ctx, rec); at == unknown || at == ended && lost(err) || at == runs && atWork(err, again) || !m.late(rec) && (at == runs && lost(err) || at == ended && again) {
			return m.unclear(ctx, rec, "saving", err)
		}
	}
	now := m.o.Now()
	rec.Clock = m.clockAt(rec, now) // nothing ran down since the pause began
	rec.Since = time.Time{}
	switch at {
	case saved:
		at := now.UTC()
		rec.State, rec.Message, rec.PausedAt = StatePaused, "", &at
		return m.save(ctx, rec)
	case runs:
		rec.State, rec.Message = StateRunning, "It could not be paused, so it still runs: "+cmsg(err)
		if again && rec.Checkpoint != "" { // an earlier try may have left half of one
			m.dropCheckpoint(ctx, rec)
		}
		rec.Checkpoint = ""
		return m.saveWith(ctx, rec, backendErr("pause", rec.Backend, err))
	}
	rec.State, rec.Checkpoint = StateRunning, ""
	rec.overlay(w)
	return m.saveWith(ctx, rec, problem(409, codeEnded, "Nothing left to pause", rec.Message))
}

// saveWith saves rec and returns why, unless saving itself fails.
func (m *Manager) saveWith(ctx context.Context, rec *record, why error) error {
	if err := m.save(ctx, rec); err != nil {
		return err
	}
	return why
}

// resumed settles a resume, as paused does a pause.
func (m *Manager) resumed(ctx context.Context, rec *record, err error, again bool) error {
	at := runs
	switch {
	case err == nil:
	case neverSent(err) && !again:
		at = saved
	default:
		if at, _ = m.look(ctx, rec); at == unknown || at != runs && (lost(err) || again) && !m.late(rec) {
			return m.unclear(ctx, rec, "resuming", err)
		}
		if !again && !lost(err) { // it said no, so what runs is what was saved, on its way out
			at = saved
		}
	}
	rec.Since = time.Time{}
	if at != runs {
		rec.State, rec.Message, rec.FromFiles = StatePaused, "", false
		if !neverSent(err) {
			rec.Message = "Resuming failed: " + cmsg(err) + ". Its checkpoint is kept: resume again, or delete it."
		}
		return m.saveWith(ctx, rec, backendErr("resume", rec.Backend, err))
	}
	m.dropCheckpoint(ctx, rec)
	rec.FromFiles = false
	rec.Clock = m.clockAt(rec, m.o.Now()) // still resuming: nothing ran down while it was paused
	rec.State, rec.Message, rec.Checkpoint, rec.PausedAt = StateRunning, "", "", nil
	return m.save(ctx, rec)
}

func (m *Manager) dropCheckpoint(ctx context.Context, rec *record) {
	left := leftover{Checkpoint: rec.Checkpoint, Backend: rec.Backend, SandboxID: rec.ID}
	err := m.dropLeftover(ctx, left)
	if err == nil {
		return
	}
	if serr := m.leave(ctx, left); serr != nil {
		m.log.Warn("sandbox: its pause checkpoint stays on the disk of its backend", "sandbox", rec.ID, "backend", rec.Backend, "checkpoint", rec.Checkpoint, "err", errors.Join(err, serr))
		return
	}
	m.log.Info("sandbox: its pause checkpoint is deleted later", "sandbox", rec.ID, "checkpoint", rec.Checkpoint, "err", err)
}

// leftover names a checkpoint that nothing else does: one that is being saved as
// a snapshot, or one that could not be deleted. The reaper deletes it, also after
// a crash. Its record belongs to the instance, so it outlives the environment.
type leftover struct {
	Checkpoint string `json:"checkpoint"`
	Backend    string `json:"backend"`
	SandboxID  string `json:"sandboxId"` // its lock is held while the checkpoint is being saved
}

func (m *Manager) leave(ctx context.Context, l leftover) error {
	return m.st.PutRecord(ctx, &store.Record{Kind: KindLeftover, ID: l.Checkpoint, Scope: "instance", Data: mustJSON(l)})
}

// dropLeftover deletes a checkpoint, and then its record as a leftover, if it has one.
func (m *Manager) dropLeftover(ctx context.Context, l leftover) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), link.SetCallTimeout.Get(m.cfg, config.Instance))
	defer cancel()
	c, err := m.comps.Container(l.Backend)
	if err == nil {
		_, err = c.DeleteCheckpoint(ctx, connect.NewRequest(&containerv1.DeleteCheckpointRequest{CheckpointId: l.Checkpoint}))
	}
	// Without its backend, or its node, nothing of it can be reached any more.
	if err != nil && !errors.Is(err, component.ErrNotFound) && connect.CodeOf(err) != connect.CodeNotFound && !m.NodeGone(nodeOf(l.Backend)) {
		return err
	}
	if err := m.st.DeleteRecord(ctx, KindLeftover, l.Checkpoint); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return nil
}

// dropLeftovers tries again for those that are not being saved just now.
func (m *Manager) dropLeftovers(ctx context.Context) {
	// shortcut: 500 in a pass, more when machines leave that many behind
	list, err := m.st.ListRecords(ctx, store.RecordFilter{Kind: KindLeftover}, store.Page{Limit: 500})
	if err != nil {
		m.log.Warn("sandbox: listing checkpoints that are left over", "err", err)
		return
	}
	for _, r := range list.Items {
		var l leftover
		if json.Unmarshal(r.Data, &l) != nil || ctx.Err() != nil || m.away(l.Backend) {
			continue
		}
		unlock, ok := m.tryLock(l.SandboxID)
		if !ok {
			continue
		}
		if _, err := m.st.GetRecord(ctx, KindLeftover, l.Checkpoint); err == nil { // else it has become a snapshot since
			if err := m.dropLeftover(ctx, l); err != nil {
				m.log.Debug("sandbox: a checkpoint that is left over", "checkpoint", l.Checkpoint, "backend", l.Backend, "err", err)
			} else {
				m.log.Info("sandbox: deleted a checkpoint that was left over", "checkpoint", l.Checkpoint, "backend", l.Backend)
			}
		}
		unlock()
	}
}

// settle asks again for a pause or a resume whose answer was lost. One that is
// still at work holds the lock and is left alone.
func (m *Manager) settle(ctx context.Context, id string) {
	unlock, ok := m.tryLock(id)
	if !ok {
		return
	}
	defer unlock()
	rec, err := m.load(ctx, m.st, id)
	if err != nil {
		return
	}
	switch rec.State {
	case StatePausing:
		err = m.pause(ctx, rec)
	case StateResuming:
		err = m.resume(ctx, rec, 0)
	}
	if err != nil {
		m.log.Info("sandbox: settling a pause or resume whose answer was lost", "sandbox", id, "state", rec.State, "err", err)
	}
}
