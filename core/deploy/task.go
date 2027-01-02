package deploy

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/logmark"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
)

// Tasks are one-off runs of a deployment's image to completion: cron
// firings and the pre-deploy command. They join the private network without
// a service alias, carry kild.cron=1 so replica logic (readiness, restart
// policy) never counts them, and kild.task names which kind they are.

var (
	setFakeTask = config.NewDuration("deploy.fake.task_runtime", time.Second,
		config.Desc("Simulated run length", "Fake container backend only: how long a cron run or pre-deploy command takes. A command ending in `exit N` exits with N."),
		config.UnitOf("ms"), config.Range(1, 3_600_000), config.IsAdvanced())
	exitRe = regexp.MustCompile(`\bexit\s+(\d+)\s*;?\s*$`)
)

// LabelTask names a one-off run's kind: "cron" or "predeploy".
const LabelTask = "kild.task"

type task struct {
	ID       string        // workload id, stable per run so a resumed job adopts it
	Kind     string        // "cron" | "predeploy"
	Command  string        // replaces the image's command when set (through /bin/sh -c)
	Limit    time.Duration // stopped after this long
	NoMounts bool          // volumes are not mounted (pre-deploy, as on Railway)
	Started  func(handle string)
}

type taskResult struct {
	ExitCode int32
	Failed   bool   // could not start
	Message  string // the backend's reason when Failed
	TimedOut bool
	Took     time.Duration
	Tail     []string // last lines of output, for error messages
	Node     string   // the machine it ran on, "" when that is not known
}

// ok reports a clean exit.
func (r taskResult) ok() bool { return !r.Failed && !r.TimedOut && r.ExitCode == 0 }

// errTaskSetup marks failures before the run started (retried by the caller's job).
var errTaskSetup = errors.New("task setup")

// errTaskOver: somebody paused or ended the deployment right before its scheduled run started.
var errTaskOver = errors.New("its deployment does not run any more")

func (e *Engine) runTask(ctx context.Context, d *domain.Deployment, snap *Snapshot, t task) (out taskResult, err error) {
	c, err := e.comps.Container(snap.Bindings[KindContainer])
	if err != nil {
		return taskResult{}, err
	}
	find := func() (*containerv1.Workload, error) {
		lr, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{LabelDeployment: d.ID, LabelCron: "1"}}))
		if err != nil {
			return nil, err
		}
		for _, w := range lr.Msg.Workloads {
			if w.WorkloadId == t.ID {
				return w, nil
			}
		}
		return nil, nil
	}
	started := time.Now()
	defer func() {
		if e.fleet.On() {
			at, _ := e.fleet.Book.At(t.ID)
			out.Node = at.Node
		}
		if ctx.Err() == nil { // else the next server takes the run over where it is
			if err := e.forgetPlaces(ctx, d.ID, func(wid string) bool { return wid != t.ID }); err != nil {
				e.log.Warn("forgetting where a run was", "workload", t.ID, "err", err)
			}
		}
	}()
	w, err := find()
	if err != nil && !unavailable(err) {
		return taskResult{}, err
	}
	if w == nil { // not adopted from a run a crash interrupted: start it
		env, err := e.openMarked(ctx, d, snap.Env, snap.SecretEnv)
		if err != nil {
			return taskResult{}, fmt.Errorf("%w: %v", errTaskSetup, err)
		}
		if err := e.placeTask(ctx, d, snap, &t); err != nil { // any machine that fits, or its volumes' (place.go)
			return taskResult{}, err
		}
		net, attID, err := e.attach(ctx, d, snap, t.ID, -1)
		if err != nil {
			return taskResult{}, err
		}
		if attID != "" {
			defer e.detachOne(context.WithoutCancel(ctx), snap, attID)
		}
		spec := e.workloadSpec(d, snap, firstOf(d.ImageDigest, snap.Image), env, 0, t.ID, net)
		spec.Labels[LabelCron], spec.Labels[LabelTask] = "1", t.Kind
		spec.Health, spec.Ports = nil, nil
		if t.Command != "" {
			p := shellProcess(t.Command)
			p.User = spec.GetProcess().GetUser() // keep runAsUser
			spec.Process = p
		}
		// The fake backend runs nothing: make its one-off runs end like a
		// short command would ("exit N" at the end sets the code). Real
		// backends ignore fake/* hints.
		if spec.RuntimeHints["fake/exitAfter"] == "" {
			spec.RuntimeHints["fake/exitAfter"] = setFakeTask.Get(e.cfg, config.Instance).String()
			if m := exitRe.FindStringSubmatch(t.Command); m != nil {
				spec.RuntimeHints["fake/exitCode"] = m[1]
			}
		}
		files, err := e.specFiles(ctx, d, snap)
		if err != nil {
			return taskResult{}, fmt.Errorf("%w: %v", errTaskSetup, err)
		}
		spec.Files = e.replicaFiles(d, snap, t.ID, 0, files)
		if t.NoMounts {
			spec.Mounts = nil
		} else if err := e.leaseMounts(ctx, d, snap, spec); err != nil {
			return taskResult{}, fmt.Errorf("%w: %v", errTaskSetup, err)
		}
		unlock := func() {}
		if t.Kind == "cron" { // nothing would stop a run that starts after a pause
			if unlock, err = e.lockRunning(ctx, d.ID); err != nil {
				return taskResult{}, err
			} else if unlock == nil {
				return taskResult{}, errTaskOver
			}
		}
		res, err := c.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: spec}))
		unlock()
		if err != nil {
			return taskResult{}, err
		}
		w = res.Msg.Workload
	}
	if t.Started != nil {
		t.Started(w.GetHandle())
	}
	handle, limit, timedOut, grace := w.GetHandle(), t.Limit, false, e.stopGrace(d, snap)
	for asked := (time.Time{}); !stopped(w); {
		// Asked again while it runs on: the kill after the grace period is lost when the backend starts again in between.
		if limit > 0 && time.Since(started) > limit && time.Since(asked) > 2*grace+e.poll(snap) {
			if !timedOut {
				timedOut = true
				e.logs(d.ResourceID, d.ID, "stderr", logmark.Killed(fmt.Sprintf("%s still running after %s: stopping it", taskName(t.Kind), limit)))
			}
			asked = time.Now()
			_, _ = c.Stop(ctx, connect.NewRequest(&containerv1.StopRequest{Handle: handle, GracePeriodMs: uint32(grace.Milliseconds())}))
		}
		if timedOut && w.State == containerv1.WorkloadState_WORKLOAD_STATE_STOPPING && w.Message != "" && time.Since(started) > limit+grace {
			break // it was killed and does not end, for hours perhaps, and its message says why. The next run must not wait for that
		}
		if !sleep(ctx, e.poll(snap)) {
			return taskResult{}, ctx.Err()
		}
		got, err := find()
		if err != nil && !unavailable(err) {
			return taskResult{}, err
		}
		if err == nil {
			if got == nil {
				return taskResult{Failed: true, Message: "the backend lost the run", Took: time.Since(started)}, nil
			}
			w = got
			if Silent(w) && e.lostFor(w) {
				return taskResult{Failed: true, Message: "its node went away while it ran (" + w.Message + "). Its result is not known", Took: time.Since(started)}, nil
			}
		}
	}
	out = taskResult{ExitCode: w.ExitCode, Failed: w.State == containerv1.WorkloadState_WORKLOAD_STATE_FAILED || !stopped(w), Message: w.Message,
		TimedOut: timedOut, Took: time.Since(started)}
	out.Tail = e.tail(context.WithoutCancel(ctx), c, handle)
	if e.redact != nil { // it goes into the deployment's message and the run's record
		for i, t := range out.Tail {
			out.Tail[i] = e.redact(d.ResourceID, t)
		}
	}
	e.readLogs(context.WithoutCancel(ctx), snap.Bindings[KindContainer], w)
	_, _ = c.Delete(context.WithoutCancel(ctx), connect.NewRequest(&containerv1.DeleteRequest{Handle: handle}))
	return out, nil
}

// tail reads the last lines a finished workload wrote (best effort).
func (e *Engine) tail(ctx context.Context, c interface {
	Logs(context.Context, *connect.Request[containerv1.LogsRequest]) (*connect.ServerStreamForClient[containerv1.LogsResponse], error)
}, handle string) []string {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	st, err := c.Logs(ctx, connect.NewRequest(&containerv1.LogsRequest{Handle: handle, TailLines: 8}))
	if err != nil {
		return nil
	}
	defer func() { _ = st.Close() }()
	var out []string
	for st.Receive() {
		for _, l := range st.Msg().Entries {
			if t := strings.TrimRight(l.Text, "\r\n"); t != "" {
				out = append(out, t)
			}
		}
	}
	if len(out) > 8 {
		out = out[len(out)-8:]
	}
	return out
}

func taskName(kind string) string {
	if kind == "predeploy" {
		return "The pre-deploy command"
	}
	return "The scheduled run"
}

// describe is a finished task as one sentence.
func (r taskResult) describe(kind string) string {
	name := taskName(kind)
	switch {
	case r.Failed && r.TimedOut:
		return fmt.Sprintf("%s was still running after %s and could not be stopped: %s", name, r.Took.Round(time.Second), r.Message)
	case r.Failed:
		return name + " could not start: " + firstOf(r.Message, "the backend reported a failure")
	case r.TimedOut:
		return fmt.Sprintf("%s timed out after %s and was stopped", name, r.Took.Round(time.Second))
	}
	return fmt.Sprintf("%s finished with exit code %d in %s", name, r.ExitCode, r.Took.Round(time.Second))
}
