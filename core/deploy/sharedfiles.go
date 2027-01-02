package deploy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/oxums/kild/core/activity"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/jobs"
	"github.com/oxums/kild/core/logmark"
	"github.com/oxums/kild/core/store"
	"github.com/oxums/kild/core/vars"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
)

// Shared files and live reload (P2b, docs/17 "File mounts").
//
// Shared files live in the environment document (D24); editing one changes
// no resource, so DeployDiff adds every service that mounts a changed shared
// file to what a deploy redeploys ("editing one stages a change for every
// service that mounts it").
//
// Live reload follows Kubernetes ConfigMap volumes
// (kubernetes.io/docs/concepts/configuration/configmap/#mounted-configmaps-are-updated-automatically):
// the running workload keeps going and sees the new content; the app is
// told by a signal (nginx, HAProxy, Prometheus reload on SIGHUP) or a
// command (`nginx -s reload`), as configmap-reload and Reloader do. Unlike
// a ConfigMap's symlink swap, a single-file bind mount keeps pointing at the
// old inode if the file is replaced by rename (kubernetes/kubernetes#50345,
// the subPath caveat), so backends rewrite it in place and declare it
// (capabilities.live_file_reload). When every change of a deploy is the
// content of files that opted in, Kild renders them exactly as a deploy
// would (variables, templates, secrets), keeps them on the serving
// deployment as a live override (restarts use it too) and a job rewrites
// them in every replica and runs the reload. Anything else redeploys.

var (
	setLiveReload = config.NewBool("deploy.files.live_reload", true, scoped, config.GroupOf("Files"),
		config.Desc("Live reload of file mounts", "Files set to reload on change are rewritten in the running service and a signal or command tells it, instead of a redeploy. Off: every change redeploys."))
	setReloadSignal = config.NewString("deploy.files.reload_signal", "SIGHUP", scoped, config.GroupOf("Files"),
		config.Desc("Default reload signal", "Sent to the main process after a file set to reload with a signal changes, when the file does not name its own."))
	setReloadTimeout = config.NewDuration("deploy.files.reload_timeout", 30*time.Second, scoped, config.GroupOf("Files"),
		config.Desc("Reload command timeout", "How long a reload command may run in each replica before it counts as failed."), config.UnitOf("ms"), config.Range(1000, 600_000))
)

// JobLiveFiles rewrites a serving deployment's files in place and runs the reload actions.
const JobLiveFiles = "deploy.livefiles"

// kindLiveFiles is the record of a deployment's live file override (id = deployment id).
const kindLiveFiles = "deploy.livefiles"

// Reloadable reports whether a file mount opted into live reload.
func Reloadable(f domain.FileMount) bool { return f.OnChange == "signal" || f.OnChange == "command" }

// ChangedSharedFiles returns the shared files whose content or settings differ between two documents.
func ChangedSharedFiles(a, b *domain.Document) map[string]bool {
	out := map[string]bool{}
	var am, bm map[string]domain.SharedFile
	if a != nil {
		am = a.SharedFiles
	}
	if b != nil {
		bm = b.SharedFiles
	}
	for name, sf := range bm {
		if old, ok := am[name]; !ok || !sameShared(old, sf) {
			out[name] = true
		}
	}
	return out
}

func sameShared(a, b domain.SharedFile) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return bytes.Equal(ja, jb)
}

// DeployDiff is domain.Diff plus every service that mounts a changed shared
// file: what a deploy of b after a has to redeploy (or reload).
func DeployDiff(a, b *domain.Document) domain.DocumentDiff {
	a, b = domain.HARunning(a), domain.HARunning(b)
	d := domain.Diff(a, b)
	shared := ChangedSharedFiles(a, b)
	if len(shared) == 0 || b == nil {
		return d
	}
	listed := map[string]bool{}
	for _, rd := range d.Resources {
		listed[rd.ID] = true
	}
	for _, id := range slices.Sorted(maps.Keys(b.Resources)) {
		r := b.Resources[id]
		if r == nil || listed[id] || a == nil || a.Resources[id] == nil {
			continue
		}
		for _, f := range r.Files {
			if shared[f.Shared] {
				d.Resources = append(d.Resources, domain.ResourceDiff{ID: id, Change: domain.ResourceChanged, Name: r.Name, Kind: r.Kind,
					Fields: []domain.FieldChange{{Path: "/sharedFiles/" + f.Shared, Before: "shared file " + f.Shared, After: "shared file " + f.Shared + " (changed)"}}})
				break
			}
		}
	}
	return d
}

// liveFiles is a deployment's live override: the files it runs with now.
type liveFiles struct {
	Revision int64      `json:"revision"`
	Files    []SnapFile `json:"files"`
	Actions  []reload   `json:"actions"` // what to run after rewriting, in order
	Changed  []string   `json:"changed"` // the paths that changed
	At       time.Time  `json:"at"`
}

type reload struct {
	Path    string `json:"path"`
	Signal  string `json:"signal,omitempty"`
	Command string `json:"command,omitempty"`
}

// withoutReloadable is a resource's JSON with the content of files that
// opted into live reload left out: two resources equal here differ, at
// most, in content that can be reloaded.
func withoutReloadable(r *domain.Resource) []byte {
	c := *r
	c.Files = slices.Clone(r.Files)
	for i, f := range c.Files {
		if Reloadable(f) {
			c.Files[i].Content, c.Files[i].Encoding = "", ""
		}
	}
	b, _ := json.Marshal(&c)
	return b
}

// LiveReload handles a deploy of req's resource by rewriting its files in
// the serving deployment, when that is all the deploy would change. ok
// false: deploy as usual (the reason is in the deploy logs when it matters).
func (e *Engine) LiveReload(ctx context.Context, tx store.Tx, req Request) (*domain.Deployment, bool, error) {
	r := domain.HARunning(req.Doc).Resources[req.Resource]
	if r == nil || len(r.Files) == 0 || !slices.ContainsFunc(r.Files, Reloadable) || !setLiveReload.Get(e.cfg, e.chain(req.Env.ProjectID, req.Env.ID)) {
		return nil, false, nil
	}
	serving, err := tx.ServingDeployments(ctx, req.Env.ID)
	if err != nil {
		return nil, false, err
	}
	d := serving[req.Resource]
	if d == nil || d.State != domain.DeployActive {
		return nil, false, nil
	}
	old := ReadSnapshot(d)
	if old.Resource == nil || !bytes.Equal(withoutReloadable(old.Resource), withoutReloadable(r)) {
		return nil, false, nil
	}
	scratch := &Snapshot{Resource: r, ProjectID: old.ProjectID, Git: old.Git, Volumes: old.Volumes, Port: old.Port, Hostname: old.Hostname}
	if err := e.freezeVariables(ctx, tx, req, d.ID, scratch, setDefaultPort.Get(e.cfg, e.chain(req.Env.ProjectID, req.Env.ID))); err != nil {
		return nil, false, nil // the deploy reports it
	}
	if !maps.Equal(scratch.Env, old.Env) || !slices.Equal(slices.Sorted(maps.Keys(scratch.SecretEnv)), slices.Sorted(maps.Keys(old.SecretEnv))) {
		return nil, false, nil // variables changed: they need a new process
	}
	prev := old.Files
	if lf, err := e.liveOverride(ctx, tx, d.ID); err == nil && lf != nil {
		prev = lf.Files
	}
	open := vars.NewOpener(e.st.Sealer(), tx, req.Env.ID)
	plain := func(f SnapFile) []byte {
		if f.Sealed == "" {
			return f.Content
		}
		pt, err := open(ctx, "deploy."+req.Resource, "file:"+f.Path, f.Sealed)
		if err != nil {
			return nil
		}
		return []byte(pt)
	}
	before := map[string]SnapFile{}
	for _, f := range prev {
		before[f.Path] = f
	}
	mounts := map[string]domain.FileMount{}
	for _, f := range r.Files {
		mounts[f.Path] = f
	}
	lf := &liveFiles{Revision: req.Revision, Files: scratch.Files, At: time.Now().UTC()}
	seen := map[string]bool{}
	for _, f := range scratch.Files {
		b, ok := before[f.Path]
		if !ok || b.Mode != f.Mode {
			return nil, false, nil // a new file, or a new mode: mounts change
		}
		if bytes.Equal(plain(b), plain(f)) {
			continue
		}
		m := mounts[f.Path]
		if !Reloadable(m) {
			return nil, false, nil
		}
		lf.Changed = append(lf.Changed, f.Path)
		a := reload{Path: f.Path}
		if m.OnChange == "command" {
			a.Command = strings.TrimSpace(m.ReloadCommand)
			if a.Command == "" {
				return nil, false, nil
			}
		} else {
			a.Signal = firstOf(strings.TrimSpace(m.ReloadSignal), setReloadSignal.Get(e.cfg, e.chain(req.Env.ProjectID, req.Env.ID)))
		}
		if k := a.Signal + "\x00" + a.Command; !seen[k] {
			seen[k] = true
			lf.Actions = append(lf.Actions, a)
		}
	}
	if len(scratch.Files) != len(before) || len(lf.Changed) == 0 {
		return nil, false, nil // nothing to reload (a plain redeploy): deploy as usual
	}
	c, err := e.comps.Container(old.Bindings[KindContainer])
	if err != nil {
		return nil, false, nil
	}
	caps, err := c.GetCapabilities(ctx, connect.NewRequest(&containerv1.GetCapabilitiesRequest{}))
	if err != nil || !caps.Msg.GetCapabilities().GetLiveFileReload() {
		e.logs(d.ResourceID, d.ID, "system", "Files changed that are set to reload live, but this container backend cannot rewrite mounted files in place: redeploying instead")
		return nil, false, nil
	}
	data, err := json.Marshal(lf)
	if err != nil {
		return nil, false, err
	}
	if err := tx.PutRecord(ctx, &store.Record{Kind: kindLiveFiles, ID: d.ID, Scope: "deployment", ScopeID: d.ID, Data: data}); err != nil {
		return nil, false, err
	}
	if _, err := jobs.Enqueue(ctx, tx, e.cfg, JobLiveFiles, map[string]any{"deploymentId": d.ID, "revision": req.Revision},
		jobs.UniqueKey(fmt.Sprintf("livefiles:%s:%d", d.ID, req.Revision))); err != nil {
		return nil, false, err
	}
	return d, true, nil
}

// liveOverride reads a deployment's live file override (nil when it has none).
func (e *Engine) liveOverride(ctx context.Context, ops interface {
	GetRecord(ctx context.Context, kind, id string) (*store.Record, error)
}, depID string) (*liveFiles, error) {
	r, err := ops.GetRecord(ctx, kindLiveFiles, depID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var lf liveFiles
	if err := json.Unmarshal(r.Data, &lf); err != nil {
		return nil, fmt.Errorf("live file override of %s is unreadable: %w", depID, err)
	}
	return &lf, nil
}

// withLiveFiles returns snap with a live override's files, when there is one (replicas started later get them too).
func (e *Engine) withLiveFiles(ctx context.Context, d *domain.Deployment, snap *Snapshot) *Snapshot {
	lf, err := e.liveOverride(ctx, e.st, d.ID)
	if err != nil || lf == nil {
		return snap
	}
	c := *snap
	c.Files = lf.Files
	return &c
}

// LiveFilesJob rewrites a deployment's changed files in every running
// replica and runs the reload actions (job JobLiveFiles).
func (e *Engine) LiveFilesJob(ctx context.Context, job *domain.Job) error {
	var a struct {
		DeploymentID string `json:"deploymentId"`
		Revision     int64  `json:"revision"`
	}
	if err := json.Unmarshal(job.Args, &a); err != nil || a.DeploymentID == "" {
		return jobs.Permanent(fmt.Errorf("bad live files job args %s: %v", job.Args, err))
	}
	ctx = store.WithActor(ctx, "system")
	d, err := e.st.GetDeployment(ctx, a.DeploymentID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if Frozen(d) || e.sleep.isFrozen(d.ID) { // it would go on with the old files; a start gets the new ones
		if err := e.settleFrozen(ctx, d.ID, "its files changed"); err != nil {
			return err // it just goes on: the job comes again
		}
		if d, err = e.st.GetDeployment(ctx, d.ID); err != nil {
			return err
		}
	}
	lf, err := e.liveOverride(ctx, e.st, d.ID)
	if err != nil || lf == nil || lf.Revision != a.Revision || d.State != domain.DeployActive {
		return err // superseded by a newer reload or deploy
	}
	snap := ReadSnapshot(d)
	c, err := e.comps.Container(snap.Bindings[KindContainer])
	if err != nil {
		return err
	}
	files, err := e.specFiles(ctx, d, &snap) // with the override
	if err != nil {
		return jobs.Permanent(err)
	}
	var changed []*containerv1.FileMount
	for _, f := range files {
		if slices.Contains(lf.Changed, f.Path) {
			changed = append(changed, f)
		}
	}
	lr, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{LabelDeployment: d.ID}}))
	if err != nil {
		return err
	}
	name := resName(&snap)
	e.logs(d.ResourceID, d.ID, "system", logmark.Step(fmt.Sprintf("Revision %d changed %s: rewriting in place and reloading (no redeploy)", a.Revision, strings.Join(lf.Changed, ", "))))
	var problems []string
	for _, w := range lr.Msg.Workloads {
		if w.Spec.GetLabels()[LabelCron] != "" || w.State != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
			continue
		}
		i, _ := strconv.Atoi(w.Spec.GetLabels()[LabelReplica])
		if _, err := c.Update(ctx, connect.NewRequest(&containerv1.UpdateRequest{Handle: w.Handle, Files: e.replicaFiles(d, &snap, w.WorkloadId, i, changed)})); err != nil {
			problems = append(problems, fmt.Sprintf("%s: rewriting failed (%s)", w.WorkloadId, connectMsg(err)))
			continue
		}
		for _, act := range lf.Actions {
			if err := e.runReload(ctx, c, w.Handle, act, snap.ProjectID, d.EnvironmentID); err != nil {
				problems = append(problems, fmt.Sprintf("%s: %v", w.WorkloadId, err))
			}
		}
	}
	msg := fmt.Sprintf("Reloaded %s live (revision %d)", strings.Join(lf.Changed, ", "), a.Revision)
	stream := "system"
	if len(problems) > 0 {
		msg = fmt.Sprintf("Live reload of revision %d had problems: %s. The files are rewritten; fix the reload signal or command in the file's settings, or redeploy", a.Revision, strings.Join(problems, "; "))
		stream = "stderr"
	}
	e.logs(d.ResourceID, d.ID, stream, msg)
	return e.st.Tx(context.WithoutCancel(ctx), func(tx store.Tx) error {
		cur, err := tx.GetDeployment(ctx, d.ID)
		if err != nil {
			return err
		}
		cur.Message = msg
		if err := tx.UpdateDeploymentProgress(ctx, cur); err != nil {
			return err
		}
		evs, err := e.eventsFor(ctx, tx, "deployment.updated", cur)
		if err != nil {
			return err
		}
		evs = append(evs, activity.Event(ctx, snap.ProjectID, activity.Entry{Kind: "files.reloaded", EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID,
			DeploymentID: d.ID, Revision: a.Revision, ActorID: "system", Text: name + ": " + msg}))
		return tx.Emit(evs...)
	})
}

// runReload sends a reload signal or runs a reload command in one replica.
func (e *Engine) runReload(ctx context.Context, c interface {
	Signal(context.Context, *connect.Request[containerv1.SignalRequest]) (*connect.Response[containerv1.SignalResponse], error)
	Exec(context.Context) *connect.BidiStreamForClient[containerv1.ExecRequest, containerv1.ExecResponse]
}, handle string, a reload, projectID, envID string) error {
	if a.Signal != "" {
		if _, err := c.Signal(ctx, connect.NewRequest(&containerv1.SignalRequest{Handle: handle, Signal: a.Signal})); err != nil {
			return fmt.Errorf("sending %s failed (%s)", a.Signal, connectMsg(err))
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, setReloadTimeout.Get(e.cfg, e.chain(projectID, envID)))
	defer cancel()
	st := c.Exec(ctx)
	if err := st.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Start{Start: &containerv1.ExecStart{Handle: handle, Command: []string{"/bin/sh", "-c", a.Command}}}}); err != nil {
		return fmt.Errorf("reload command %q could not start (%s)", a.Command, connectMsg(err))
	}
	_ = st.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_CloseStdin{CloseStdin: true}})
	_ = st.CloseRequest()
	var out strings.Builder
	for {
		m, err := st.Receive()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("reload command %q ended without an exit code (the workload stopped?)", a.Command)
		}
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("reload command %q took longer than deploy.files.reload_timeout", a.Command)
			}
			return fmt.Errorf("reload command %q failed (%s)", a.Command, connectMsg(err))
		}
		switch x := m.Msg.(type) {
		case *containerv1.ExecResponse_Stdout:
			out.Write(x.Stdout)
		case *containerv1.ExecResponse_Stderr:
			out.Write(x.Stderr)
		case *containerv1.ExecResponse_ExitCode:
			if x.ExitCode != 0 {
				tail := strings.TrimSpace(out.String())
				if len(tail) > 500 {
					tail = tail[len(tail)-500:]
				}
				return fmt.Errorf("reload command %q exited with %d: %s", a.Command, x.ExitCode, tail)
			}
			return nil
		}
	}
}
