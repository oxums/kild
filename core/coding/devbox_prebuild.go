package coding

// Dev box prebuilds (D212, D293): a push to a chosen branch sets a dev box
// up without anyone's secrets (clone, features, onCreateCommand and
// updateContentCommand, as GitHub Codespaces' prebuilds do) and keeps it as a
// sandbox snapshot plus a snapshot of its volume. A new dev box on that
// branch starts from the newest one, pulls, and runs only postCreateCommand
// and postStartCommand. A prebuild is keyed by the hash of the dev container
// files and the lockfiles (devbox.prebuilds.hash_files): when the key of the
// pulled checkout differs, the prebuild is stale and the dev box sets itself
// up from scratch. The newest push wins: a running prebuild of an older
// push is cancelled. Prebuilds run with no service variables and no git
// helper token, so nothing secret is in their snapshots.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/sandbox"
	"github.com/lu2000luk/kild/core/store"
	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

// Prebuild states.
const (
	PrebuildBuilding = "building"
	PrebuildReady    = "ready"
	PrebuildFailed   = "failed"
)

// PrebuildTarget is a branch prebuilt on every push.
type PrebuildTarget struct {
	Repository string `json:"repository" minLength:"3" maxLength:"300" doc:"owner/name"`
	Branch     string `json:"branch" minLength:"1" maxLength:"250"`
	Source     string `json:"source,omitempty" maxLength:"128" doc:"Source provider instance (g/*). Default: the default one."`
}

// PrebuildConfig is a project's prebuild settings.
type PrebuildConfig struct {
	EnvironmentID string           `json:"environmentId,omitempty" doc:"Where prebuilds run; dev boxes in this environment use them. Default: the project's first environment."`
	Targets       []PrebuildTarget `json:"targets" nullable:"false" maxItems:"50" doc:"Branches prebuilt on every push."`
}

// Prebuild is one prebuild.
type Prebuild struct {
	ID             string        `json:"id" doc:"prebuild_… id."`
	ProjectID      string        `json:"projectId"`
	EnvironmentID  string        `json:"environmentId"`
	Repository     string        `json:"repository"`
	Branch         string        `json:"branch"`
	Source         string        `json:"source"`
	Commit         string        `json:"commit,omitempty" doc:"The commit it was set up from."`
	Key            string        `json:"key,omitempty" doc:"Hash of the dev container files and lockfiles."`
	State          string        `json:"state" enum:"building,ready,failed"`
	Step           string        `json:"step,omitempty"`
	Message        string        `json:"message,omitempty"`
	Image          string        `json:"image,omitempty"`
	Config         *Devcontainer `json:"config,omitempty"`
	SnapshotID     string        `json:"snapshotId,omitempty" doc:"Its sandbox snapshot."`
	VolumeDriver   string        `json:"volumeDriver,omitempty"`
	VolumeID       string        `json:"volumeId,omitempty"`
	VolumeSnapshot string        `json:"volumeSnapshot,omitempty"`
	SandboxID      string        `json:"sandboxId,omitempty" doc:"While building."`
	Log            []string      `json:"log,omitempty"`
	CreatedAt      time.Time     `json:"createdAt"`
	FinishedAt     *time.Time    `json:"finishedAt,omitempty"`
}

type pbRun struct {
	id     string
	cancel context.CancelFunc
	done   chan struct{}
}

func (d *Devboxes) loadPrebuild(ctx context.Context, id string) (*Prebuild, error) {
	rec, err := d.Store.GetRecord(ctx, KindPrebuild, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, problem(404, "not_found", "No such prebuild", id+" does not exist: a newer one replaced it.")
		}
		return nil, err
	}
	var p Prebuild
	return &p, json.Unmarshal(rec.Data, &p)
}

func (d *Devboxes) savePrebuild(ctx context.Context, p *Prebuild) error {
	if mx := SetDevLogLines.Get(d.Config, config.Instance); len(p.Log) > mx {
		p.Log = p.Log[len(p.Log)-mx:]
	}
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	view := *p
	view.Log = nil
	return d.Store.Tx(ctx, func(tx store.Tx) error {
		if err := tx.PutRecord(ctx, &store.Record{Kind: KindPrebuild, ID: p.ID, Scope: "project", ScopeID: p.ProjectID, Data: data}); err != nil {
			return err
		}
		return tx.Emit(store.NewEvent(ctx, domain.TopicProject(p.ProjectID), "devbox.prebuild.updated", p.ID, view))
	})
}

func (d *Devboxes) listPrebuilds(ctx context.Context, projectIDs []string) ([]*Prebuild, error) {
	var out []*Prebuild
	page := store.Page{Limit: 500}
	for {
		l, err := d.Store.ListRecords(ctx, store.RecordFilter{Kind: KindPrebuild, Scope: "project", ScopeIDs: projectIDs}, page)
		if err != nil {
			return nil, err
		}
		for _, rec := range l.Items {
			var p Prebuild
			if json.Unmarshal(rec.Data, &p) == nil {
				out = append(out, &p)
			}
		}
		if l.Next == "" {
			sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
			return out, nil
		}
		page.After = l.Next
	}
}

// Prebuilds lists a project's prebuilds, newest first (without their logs).
func (d *Devboxes) Prebuilds(ctx context.Context, projectID string) ([]*Prebuild, error) {
	list, err := d.listPrebuilds(ctx, []string{projectID})
	for _, p := range list {
		p.Log = nil
	}
	return list, err
}

// GetPrebuild is one prebuild with its log.
func (d *Devboxes) GetPrebuild(ctx context.Context, id string) (*Prebuild, error) {
	return d.loadPrebuild(ctx, id)
}

// PrebuildSettings reads a project's prebuild settings.
func (d *Devboxes) PrebuildSettings(ctx context.Context, projectID string) (*PrebuildConfig, error) {
	rec, err := d.Store.GetRecord(ctx, KindPrebuildCfg, projectID)
	if errors.Is(err, store.ErrNotFound) {
		return &PrebuildConfig{Targets: []PrebuildTarget{}}, nil
	}
	if err != nil {
		return nil, err
	}
	var c PrebuildConfig
	if err := json.Unmarshal(rec.Data, &c); err != nil {
		return nil, err
	}
	if c.Targets == nil {
		c.Targets = []PrebuildTarget{}
	}
	return &c, nil
}

// SetPrebuildSettings replaces a project's prebuild settings (env: where they run).
func (d *Devboxes) SetPrebuildSettings(ctx context.Context, env DevEnv, c PrebuildConfig) (*PrebuildConfig, error) {
	seen := map[string]bool{}
	for i, t := range c.Targets {
		if err := t.check(); err != nil {
			err.Detail = fmt.Sprintf("targets[%d]: %s", i, err.Detail)
			return nil, err
		}
		k := strings.ToLower(t.Repository) + "@" + t.Branch
		if seen[k] {
			return nil, problem(422, "invalid", "Listed twice", t.Repository+" "+t.Branch+" is listed twice.")
		}
		seen[k] = true
		c.Targets[i] = t
	}
	was, err := d.PrebuildSettings(ctx, env.ProjectID)
	if err != nil {
		return nil, err
	}
	c.EnvironmentID = env.ID
	data, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	err = d.Store.Tx(ctx, func(tx store.Tx) error {
		if err := tx.PutRecord(ctx, &store.Record{Kind: KindPrebuildCfg, ID: env.ProjectID, Scope: "project", ScopeID: env.ProjectID, Data: data}); err != nil {
			return err
		}
		return tx.Emit(store.NewEvent(ctx, domain.TopicProject(env.ProjectID), "devbox.prebuilds.updated", env.ProjectID, c))
	})
	if err != nil {
		return nil, err
	}
	for _, t := range was.Targets {
		if !seen[strings.ToLower(t.Repository)+"@"+t.Branch] {
			d.wg.Go(func() { d.unprebuild(d.base, env.ProjectID, t) })
		}
	}
	return &c, nil
}

// check trims the target and says what is wrong with it.
func (t *PrebuildTarget) check() *Problem {
	t.Repository, t.Branch = strings.TrimSpace(t.Repository), strings.TrimSpace(t.Branch)
	if !repoName.MatchString(t.Repository) {
		return problem(422, "invalid", "Repository not valid", fmt.Sprintf("%q: give it as owner/name, e.g. acme/web.", t.Repository))
	}
	if !reBranch.MatchString(t.Branch) || strings.Contains(t.Branch, "..") {
		return problem(422, "invalid", "Branch not valid", fmt.Sprintf("%q is not a branch name.", t.Branch))
	}
	return nil
}

// unprebuild deletes the prebuilds of a branch that is not prebuilt any more:
// no push would ever replace them.
func (d *Devboxes) unprebuild(ctx context.Context, projectID string, t PrebuildTarget) {
	d.mu.Lock()
	run := d.pb[pbKey(projectID, t.Repository, t.Branch)]
	d.mu.Unlock()
	if run != nil {
		run.cancel()
		<-run.done
	}
	list, err := d.listPrebuilds(ctx, []string{projectID})
	if err != nil {
		d.Log.Warn("devbox: prebuilds", "project", projectID, "err", err)
		return
	}
	for _, p := range list {
		if strings.EqualFold(p.Repository, t.Repository) && p.Branch == t.Branch && p.State != PrebuildBuilding {
			d.dropPrebuild(ctx, p)
		}
	}
}

// OnPush prebuilds the branches a push names, in every project that lists
// them (build.Trigger.OnPush). One record listing for every project.
func (d *Devboxes) OnPush(ctx context.Context, instance string, ev *sourcev1.SourceEvent) error {
	branch, ok := strings.CutPrefix(ev.GetRef(), "refs/heads/")
	if !ok {
		return nil
	}
	page := store.Page{Limit: 500}
	for {
		l, err := d.Store.ListRecords(ctx, store.RecordFilter{Kind: KindPrebuildCfg, Scope: "project"}, page)
		if err != nil {
			return err
		}
		for _, rec := range l.Items {
			var c PrebuildConfig
			if json.Unmarshal(rec.Data, &c) != nil || c.EnvironmentID == "" {
				continue
			}
			for _, t := range c.Targets {
				if strings.EqualFold(t.Repository, ev.GetRepository()) && t.Branch == branch && (t.Source == "" || t.Source == instance) {
					t.Source = firstNonEmpty(t.Source, instance)
					env, err := d.envOf(ctx, rec.ScopeID, c.EnvironmentID)
					if err != nil {
						d.Log.Warn("devbox: prebuild environment", "project", rec.ScopeID, "err", err)
						continue
					}
					if _, err := d.RequestPrebuild(ctx, env, t, ev.GetCommit()); err != nil {
						d.Log.Warn("devbox: prebuild on push", "project", rec.ScopeID, "repository", t.Repository, "err", err)
					}
				}
			}
		}
		if l.Next == "" {
			return nil
		}
		page.After = l.Next
	}
}

// envOf is a prebuild's environment with the project's workspace (settings resolve under it).
func (d *Devboxes) envOf(ctx context.Context, projectID, envID string) (DevEnv, error) {
	pr, err := d.Store.GetProject(ctx, projectID)
	if err != nil {
		return DevEnv{}, err
	}
	return DevEnv{ID: envID, ProjectID: projectID, WorkspaceID: pr.WorkspaceID}, nil
}

func pbKey(projectID, repo, branch string) string {
	return projectID + "|" + strings.ToLower(repo) + "|" + branch
}

// RequestPrebuild starts a prebuild of t; one still running for the same
// branch is cancelled and forgotten (the newest push wins).
func (d *Devboxes) RequestPrebuild(ctx context.Context, env DevEnv, t PrebuildTarget, commit string) (*Prebuild, error) {
	if !SetDevEnabled.Get(d.Config, env.chain()) {
		return nil, problem(403, "devboxes_disabled", "Dev boxes are off here", "devbox.enabled is off for this project. Turn it on in Settings → Dev boxes, or on the Flags page.")
	}
	if err := t.check(); err != nil {
		return nil, err
	}
	src, err := d.CloneSource(ctx, t.Source)
	if err != nil {
		return nil, err
	}
	p := &Prebuild{ID: domain.NewID("prebuild"), ProjectID: env.ProjectID, EnvironmentID: env.ID, Repository: t.Repository, Branch: t.Branch, Source: src,
		Commit: commit, State: PrebuildBuilding, Message: "Waiting to start.", CreatedAt: d.Now().UTC()}
	if err := d.savePrebuild(ctx, p); err != nil {
		return nil, err
	}
	key := pbKey(env.ProjectID, t.Repository, t.Branch)
	ctx2, cancel := context.WithCancel(d.base)
	run := &pbRun{id: p.ID, cancel: cancel, done: make(chan struct{})}
	d.mu.Lock()
	prev := d.pb[key]
	d.pb[key] = run
	d.mu.Unlock()
	if prev != nil {
		prev.cancel()
	}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		defer close(run.done)
		defer cancel()
		defer func() {
			d.mu.Lock()
			if d.pb[key] == run {
				delete(d.pb, key)
			}
			d.mu.Unlock()
		}()
		if prev != nil {
			<-prev.done // one prebuild per branch at a time
		}
		if d.WaitForMemory != nil {
			d.WaitForMemory(ctx2, func(why string) {
				waits := *p
				waits.Message = why
				if err := d.savePrebuild(ctx2, &waits); err != nil {
					d.Log.Warn("devbox: a prebuild's page does not say that it waits for memory", "prebuild", p.ID, "err", err)
				}
			})
		}
		ctx3, stop := context.WithTimeout(ctx2, SetDevCreateTimeout.Get(d.Config, env.chain()))
		defer stop()
		d.buildPrebuild(ctx3, env, p.ID)
	}()
	return p, nil
}

// buildPrebuild sets a prebuild up in a sandbox of its own and keeps it.
func (d *Devboxes) buildPrebuild(ctx context.Context, env DevEnv, id string) {
	bg := context.WithoutCancel(ctx)
	p, err := d.loadPrebuild(bg, id)
	if err != nil {
		return
	}
	// A stand-in dev box: the same steps, stored on the prebuild. No owner, no service, no token.
	r := &devRecord{Devbox: Devbox{ID: p.ID, ProjectID: p.ProjectID, EnvironmentID: p.EnvironmentID, Repository: p.Repository, Branch: p.Branch,
		Source: p.Source, Network: sandbox.NetIsolated, Folder: DevVolumePath + "/" + repoBase(p.Repository)}}
	chain := env.chain()
	r.CPU, r.MemoryBytes, r.DiskBytes = SetDevCPU.Get(d.Config, chain), int64(SetDevMemory.Get(d.Config, chain)), int64(SetDevDisk.Get(d.Config, chain))
	x := &devRun{d: d, ctx: ctx, env: env, r: r}
	x.persist = func(cp *devRecord) error {
		p.Step, p.Message, p.Log, p.SandboxID, p.VolumeDriver = cp.Step, cp.Message, cp.Log, cp.SandboxID, cp.VolumeDriver
		if len(cp.Volumes) > 0 {
			p.VolumeID, p.Config = cp.Volumes[0].ID, cp.Config
		}
		return d.savePrebuild(bg, p)
	}
	if err = ctx.Err(); err == nil { // else a newer push came while it waited
		err = d.prebuildSteps(x, p)
	}
	switch {
	case err == nil:
	case ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled):
		// Superseded by a newer push (or the server stops): forget it.
		d.dropPrebuild(bg, p)
		return
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		err = errors.New("it took longer than devbox.create.timeout. Make the create commands faster, or raise the setting")
	}
	now := d.Now().UTC()
	p.FinishedAt, p.Step = &now, ""
	if err != nil {
		p.State, p.Message = PrebuildFailed, err.Error()
		p.Log = append(p.Log, "✗ "+err.Error())
		d.clear(bg, p)
	} else {
		// The snapshot is taken: the sandbox is not needed.
		if derr := d.Boxes.Delete(bg, p.SandboxID); derr != nil && !isNotFound(derr) {
			d.Log.Warn("devbox: deleting a prebuild's sandbox", "prebuild", p.ID, "err", derr)
		} else {
			p.SandboxID = ""
		}
		p.State, p.Message = PrebuildReady, ""
		p.Log = append(p.Log, "✓ Ready.")
	}
	if serr := d.savePrebuild(bg, p); serr != nil {
		d.Log.Warn("devbox: saving a prebuild", "prebuild", p.ID, "err", serr)
	}
	d.prune(bg, p)
}

func (d *Devboxes) prebuildSteps(x *devRun, p *Prebuild) error {
	r := x.r
	drv, err := d.VolumeDriver(x.ctx, r.EnvironmentID)
	if err != nil {
		return err
	}
	if drv == "" {
		return errors.New("prebuilds keep a snapshot of the dev box's volume, and this environment has no volume driver: add one that snapshots (v/dir, v/zfs, v/btrfs) in Settings → Components")
	}
	v, err := d.Volumes(drv)
	if err != nil {
		return err
	}
	caps, err := v.GetCapabilities(x.ctx, connect.NewRequest(&volumev1.GetCapabilitiesRequest{}))
	if err != nil {
		return fmt.Errorf("the volume driver %s did not answer: %s", drv, connectMsg(err))
	}
	if !caps.Msg.GetCapabilities().GetSnapshots() {
		return fmt.Errorf("prebuilds keep a snapshot of the dev box's volume, and %s cannot snapshot: use a driver that can (v/dir, v/zfs, v/btrfs) for this environment", drv)
	}
	if err := x.step(PrebuildBuilding, "boot", "Starting a sandbox."); err != nil {
		return err
	}
	if err := d.boot(x.ctx, x.env, r, nil, "", x.save); err != nil {
		return err
	}
	if err := x.save(); err != nil {
		return err
	}
	if err := d.waitRunning(x.ctx, r.SandboxID); err != nil {
		return fmt.Errorf("its sandbox did not start: %w", err)
	}
	if err := x.clone(); err != nil {
		return err
	}
	if err := x.readConfig(); err != nil {
		return err
	}
	if err := x.image(); err != nil {
		return err
	}
	if err := x.create(); err != nil {
		return err
	}
	if err := x.step(PrebuildBuilding, "snapshot", "Saving the prebuild."); err != nil {
		return err
	}
	key, commit, err := x.key()
	if err != nil {
		return err
	}
	p.Key, p.Commit, p.Config, p.Image = key, firstNonEmpty(commit, p.Commit), r.Config, r.Image
	snap, err := d.Boxes.TakeSnapshot(x.ctx, r.SandboxID, "prebuild "+repoBase(p.Repository)+" "+p.Branch, "prebuild")
	if err != nil {
		return fmt.Errorf("could not snapshot the prebuild's sandbox: %w", err)
	}
	p.SnapshotID = snap.ID
	vs, err := v.Snapshot(x.ctx, connect.NewRequest(&volumev1.SnapshotRequest{VolumeId: r.Volumes[0].ID, SnapshotId: r.Volumes[0].ID + ".snap",
		Labels: map[string]string{"kild/reason": "prebuild"}}))
	if err != nil {
		return fmt.Errorf("could not snapshot the prebuild's volume: %s", connectMsg(err))
	}
	p.VolumeSnapshot = vs.Msg.GetSnapshotId()
	return nil
}

// keyScript prints a hash line per key file that exists, and the commit.
const keyScript = `for f in "$@"; do [ -f "$f" ] && printf '%s %s\n' "$f" "$(sha256sum < "$f" | cut -d' ' -f1)"; done; printf 'commit %s\n' "$(git -c safe.directory='*' rev-parse HEAD 2>/dev/null)"; true`

// key hashes the dev container files and lockfiles of the checkout.
func (x *devRun) key() (key, commit string, err error) {
	files := keyFiles(x.r.Config, SetDevHashFiles.Get(x.d.Config, x.env.chain()))
	out, err := x.exec("", inner+keyScript, files, x.atRoot())
	if err != nil {
		return "", "", fmt.Errorf("could not hash the dev container files: %w", err)
	}
	key, commit = prebuildKey(out)
	return key, commit, nil
}

// keyFiles are the files a prebuild's key covers.
func keyFiles(dc *Devcontainer, hashFiles string) []string {
	var out []string
	if dc != nil {
		if dc.Path != "" {
			out = append(out, dc.Path)
		}
		if dc.Dockerfile != "" {
			out = append(out, dc.Dockerfile)
		}
		for _, f := range dc.Features {
			if local, ok := strings.CutPrefix(f.Ref, "./"); ok {
				out = append(out, local+"/devcontainer-feature.json", local+"/install.sh")
			}
		}
	}
	for _, f := range strings.Split(hashFiles, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// prebuildKey reads keyScript's output: the key is the hash of the file
// lines (sorted), the commit is reported apart (it does not make a prebuild stale).
func prebuildKey(out string) (key, commit string) {
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		if c, ok := strings.CutPrefix(l, "commit "); ok {
			commit = strings.TrimSpace(c)
			continue
		}
		if l != "" {
			lines = append(lines, l)
		}
	}
	sort.Strings(lines)
	h := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(h[:]), commit
}

// prune deletes the ready prebuilds of p's branch past devbox.prebuilds.keep.
func (d *Devboxes) prune(ctx context.Context, p *Prebuild) {
	list, err := d.listPrebuilds(ctx, []string{p.ProjectID})
	if err != nil {
		return
	}
	keep := SetDevPrebuildKeep.Get(d.Config, config.Instance)
	if env, err := d.envOf(ctx, p.ProjectID, p.EnvironmentID); err == nil {
		keep = SetDevPrebuildKeep.Get(d.Config, env.chain())
	}
	n, failed := 0, 0
	for _, o := range list { // newest first
		if !strings.EqualFold(o.Repository, p.Repository) || o.Branch != p.Branch {
			continue
		}
		if o.State == PrebuildFailed { // one older than a ready one, or than another failure, tells nothing more
			if failed++; failed > 1 || n >= 1 {
				d.dropPrebuild(ctx, o)
			}
			continue
		}
		if o.State != PrebuildReady {
			continue
		}
		if n++; n > keep {
			d.dropPrebuild(ctx, o)
		}
	}
}

// dropPrebuild deletes a prebuild with all it holds. While some of it cannot be
// deleted the prebuild stays, as failed, and Probe tries again.
func (d *Devboxes) dropPrebuild(ctx context.Context, p *Prebuild) {
	if !d.clear(ctx, p) {
		p.State, p.Message = PrebuildFailed, "It is not used any more, but its files could not be deleted yet. Kild tries again every devbox.idle.probe_interval; the server log says why."
		if err := d.savePrebuild(ctx, p); err != nil {
			d.Log.Warn("devbox: saving a prebuild", "prebuild", p.ID, "err", err)
		}
		return
	}
	err := d.Store.Tx(ctx, func(tx store.Tx) error {
		if err := tx.DeleteRecord(ctx, KindPrebuild, p.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return tx.Emit(store.NewEvent(ctx, domain.TopicProject(p.ProjectID), "devbox.prebuild.deleted", p.ID, map[string]string{"id": p.ID}))
	})
	if err != nil {
		d.Log.Warn("devbox: deleting a prebuild", "prebuild", p.ID, "err", err)
	}
}

// holds reports whether a prebuild has a sandbox, a volume or a snapshot of one.
func (p *Prebuild) holds() bool { return p.SandboxID != "" || p.SnapshotID != "" || p.VolumeID != "" }

// clear deletes what a prebuild holds and forgets what is gone. false: some of it stays.
func (d *Devboxes) clear(ctx context.Context, p *Prebuild) bool {
	gone := func(what, id string, err error) bool {
		if err == nil || isNotFound(err) || connect.CodeOf(err) == connect.CodeNotFound {
			return true
		}
		d.Log.Warn("devbox: deleting a prebuild's "+what, "prebuild", p.ID, "id", id, "err", err)
		return false
	}
	if p.SandboxID != "" && gone("sandbox", p.SandboxID, d.Boxes.Delete(ctx, p.SandboxID)) {
		p.SandboxID = ""
	}
	if p.SnapshotID != "" && gone("snapshot", p.SnapshotID, d.Boxes.DeleteSnapshot(ctx, p.SnapshotID)) {
		p.SnapshotID = ""
	}
	if p.VolumeID == "" || p.VolumeDriver == "" || p.SandboxID != "" { // a volume goes after the sandbox that has it
		return !p.holds()
	}
	v, err := d.Volumes(p.VolumeDriver)
	if err != nil {
		return gone("volume", p.VolumeID, err)
	}
	if p.VolumeSnapshot != "" {
		_, err := v.DeleteSnapshot(ctx, connect.NewRequest(&volumev1.DeleteSnapshotRequest{SnapshotId: p.VolumeSnapshot}))
		if !gone("volume snapshot", p.VolumeSnapshot, err) {
			return false
		}
		p.VolumeSnapshot = ""
	}
	if p.Config != nil {
		for _, m := range p.Config.Mounts {
			id := extraVolID(p.ID, m.Source)
			if !gone("volume", id, deleteVolume(ctx, v, id)) {
				return false
			}
		}
	}
	if gone("volume", p.VolumeID, deleteVolume(ctx, v, p.VolumeID)) {
		p.VolumeID = ""
	}
	return !p.holds()
}

// newestPrebuild is the newest ready prebuild a new dev box can start from:
// same environment, repository and branch.
func (d *Devboxes) newestPrebuild(ctx context.Context, env DevEnv, r *devRecord) *Prebuild {
	if r.Branch == "" || r.Node != "" { // prebuilds are saved on the server's own machine
		return nil
	}
	list, err := d.listPrebuilds(ctx, []string{env.ProjectID})
	if err != nil {
		return nil
	}
	for _, p := range list {
		if p.State == PrebuildReady && p.EnvironmentID == env.ID && strings.EqualFold(p.Repository, r.Repository) && p.Branch == r.Branch && p.Source == r.Source {
			return p
		}
	}
	return nil
}

// cloneVolume gives a new dev box, whose volume is named, a copy of the prebuild's.
func (d *Devboxes) cloneVolume(ctx context.Context, r *devRecord, pb *Prebuild) error {
	if pb.VolumeDriver == "" || pb.VolumeSnapshot == "" {
		return errors.New("the prebuild has no volume snapshot")
	}
	v, err := d.Volumes(pb.VolumeDriver)
	if err != nil {
		return err
	}
	id := volID(r.ID, "")
	if _, err := v.Clone(ctx, connect.NewRequest(&volumev1.CloneRequest{SnapshotId: pb.VolumeSnapshot, Spec: &volumev1.VolumeSpec{VolumeId: id,
		SizeBytes: uint64(max(r.DiskBytes, 0)), Labels: map[string]string{"kild.project": r.ProjectID, "kild.environment": r.EnvironmentID, "kild.devbox": r.ID}}})); err != nil { //nolint:gosec // positive
		return errors.New(connectMsg(err))
	}
	return nil
}

// fromPrebuild finishes a dev box that started from a prebuild: pull the
// branch, and check the prebuild's key still matches. false: it is stale.
func (x *devRun) fromPrebuild(pb *Prebuild) (bool, error) {
	r := x.r
	if err := x.step(DevSettingUp, "update", "Started from a prebuild; pulling "+firstNonEmpty(r.Branch, "the branch")+"."); err != nil {
		return false, err
	}
	cfg := *pb.Config
	r.Config = &cfg
	x.sizes()
	if cfg.GPU != "" {
		x.logf("Note: it has no GPU, since it started from a prebuild. Rebuild it to get one.")
	}
	cred, err := x.d.credential(x.ctx, r.Source, r.Repository)
	if err != nil {
		return false, err
	}
	pull := "git -c safe.directory='*'"
	if cred.Password != "" {
		pull += cloneAuth(cred)
	}
	pull += " pull --quiet --ff-only"
	if err := x.sh("", pull, nil); err != nil {
		x.logf("Note: could not pull the newest commits (%v); the dev box has the prebuild's.", err)
	}
	key, _, err := x.key()
	if err != nil {
		return false, err
	}
	if key != pb.Key {
		x.logf("The dev container files or a lockfile changed since the prebuild: setting up from scratch.")
		return false, nil
	}
	return true, x.own()
}
