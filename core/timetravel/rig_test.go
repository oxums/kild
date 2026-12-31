package timetravel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/kvs"
	"github.com/lu2000luk/kild/core/pitr"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// rig is a server with a project "shop": api (files), db (Postgres 16) and cache
// (keys) have data, web has none, and assets is a bucket that is marked. What
// runs, the volumes and the archives are played; the store is the real one.
type rig struct {
	t     *testing.T
	ctx   context.Context
	stop  context.CancelFunc
	st    store.Store
	cfg   *config.Resolver
	m     *Manager
	h     *host
	v     *driver
	kv    *stores
	bk    *backups
	arch  archive
	env   *domain.Environment
	proj  *domain.Project
	id    map[string]string // name → resource
	ahead atomic.Int64      // how far the server's clock is ahead of the store's
	mu    sync.Mutex
	said  []Notice
}

const theDriver = "v/a"

func newRig(t *testing.T) *rig {
	t.Helper()
	dir := t.TempDir()
	ctx := store.WithActor(context.Background(), "usr_test")
	master, _, _, err := secrets.LoadMasterKey(dir, func(string) string { return "" })
	must(t, err)
	keys, err := secrets.New(master)
	must(t, err)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "k.db"), Secrets: keys})
	must(t, err)
	t.Cleanup(func() { _ = st.Close() })
	r := &rig{t: t, ctx: ctx, st: st, cfg: config.NewResolver(st.ConfigStore(), nil), id: map[string]string{}, arch: archive{}}
	r.h = &host{r: r, fails: map[string]string{}, waits: map[string]int{}, stuck: map[string]bool{}, silent: map[string]int{}, images: map[string]Image{}}
	r.v = &driver{r: r, vols: map[string]string{}, born: map[string]int64{}, labels: map[string]map[string]string{}, groups: map[string]string{}, snaps: map[string]*snap{}, fail: map[string]error{}, dead: map[string]error{}, total: 100, free: 80}
	r.kv = &stores{r: r, keys: map[string]string{}}
	r.bk = &backups{r: r, data: map[string]string{}, broken: map[string]string{}}
	r.set("timetravel.poll_interval", 20)
	r.set("timetravel.parallel", 1)
	ws := &domain.Workspace{Name: "Team"}
	must(t, st.CreateWorkspace(ctx, ws, ""))
	r.proj = &domain.Project{WorkspaceID: ws.ID, Name: "shop", Icon: domain.Icon{Kind: domain.IconEmoji, Value: "🛒"}}
	must(t, st.CreateProject(ctx, r.proj))
	doc := domain.NewDocument()
	r.add(doc, domain.KindService, "api", "api:1", "files")
	r.add(doc, domain.KindDatabase, "db", "postgres:16.1", "pgdata")
	r.add(doc, domain.KindKV, "cache", "")
	r.add(doc, domain.KindService, "web", "web:1")
	r.mark(r.add(doc, domain.KindBucket, "assets", ""))
	must(t, doc.Validate())
	r.env = &domain.Environment{ProjectID: r.proj.ID, Name: "production"}
	must(t, st.CreateEnvironment(ctx, r.env, doc))
	r.restart()
	t.Cleanup(func() { r.stop(); r.m.wg.Wait() })
	r.deploy("db", "api", "web")
	r.kv.start(r.id["cache"])
	r.write("one")
	return r
}

// add puts a resource and its volumes into doc.
func (r *rig) add(doc *domain.Document, kind domain.ResourceKind, name, image string, volumes ...string) *domain.Resource {
	x := &domain.Resource{Kind: kind, Name: name, Icon: domain.Icon{Kind: domain.IconLucide, Value: "box"}}
	if image != "" {
		x.Spec = json.RawMessage(`{"source":{"image":"` + image + `"}}`)
	}
	for _, v := range volumes {
		id := domain.NewID(domain.PrefixResource)
		doc.Resources[id], r.id[v] = &domain.Resource{Kind: domain.KindVolume, Name: v, Icon: domain.Icon{Kind: domain.IconLucide, Value: "hard-drive"}}, id
		x.Volumes = append(x.Volumes, domain.VolumeAttachment{Volume: id, MountPath: "/" + v})
	}
	r.id[name] = domain.NewID(domain.PrefixResource)
	doc.Resources[r.id[name]] = x
	return x
}

func (r *rig) mark(x *domain.Resource) { x.Spec = json.RawMessage(`{"config":{"timeTravel":"stays"}}`) }

func (r *rig) set(key string, v any) {
	r.t.Helper()
	must(r.t, r.cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, ""))
}

func (r *rig) options() Options {
	return Options{Store: r.st, Config: r.cfg, Host: r.h, Backups: r.bk, Archive: r.arch, Stores: r.kv,
		Now: func() time.Time { return time.Now().Add(time.Duration(r.ahead.Load())) },
		Notify: func(_ context.Context, n Notice) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.said = append(r.said, n)
		}}
}

// restart is Kild starting again: everything it had in memory is gone.
func (r *rig) restart() {
	if r.stop != nil {
		r.stop()
		r.m.wg.Wait()
	}
	var ctx context.Context
	ctx, r.stop = context.WithCancel(store.WithActor(context.Background(), "usr_test"))
	r.ctx, r.m = ctx, New(r.options())
}

func (r *rig) doc() *domain.Document {
	r.t.Helper()
	rev, err := r.st.GetRevision(context.Background(), r.env.ID, 0)
	must(r.t, err)
	return rev.Document
}

// edit changes the settings, as a person does.
func (r *rig) edit(f func(doc *domain.Document)) {
	r.t.Helper()
	time.Sleep(3 * time.Millisecond) // moments are told apart by milliseconds
	must(r.t, r.h.Commit(r.ctx, Commit{EnvironmentID: r.env.ID, Message: "edit", Edit: func(now *domain.Revision) (*domain.Document, error) {
		doc := now.Document.Clone()
		f(doc)
		return doc, nil
	}}))
	time.Sleep(3 * time.Millisecond)
}

func (r *rig) image(name, image string) {
	r.t.Helper()
	r.version(name, image)
	r.deploy(name)
}

// version changes an image in the settings, and deploys nothing.
func (r *rig) version(name, image string) {
	r.t.Helper()
	r.edit(func(doc *domain.Document) {
		doc.Resources[r.id[name]].Spec = json.RawMessage(`{"source":{"image":"` + image + `"}}`)
	})
}

// broken deploys a version that does not start, the way the engine does it. What ran before goes on.
func (r *rig) broken(name, image string) {
	r.t.Helper()
	r.version(name, image)
	r.crashes(name)
}

// mountOf is where doc mounts a volume. Empty: nowhere.
func mountOf(doc *domain.Document, volume string) mount {
	for id, x := range doc.Resources {
		for _, v := range x.Volumes {
			if v.Volume == volume {
				return mount{id, v.MountPath}
			}
		}
	}
	return mount{}
}

// crashes deploys a service that does not start.
func (r *rig) crashes(name string) {
	r.t.Helper()
	var id string
	must(r.t, r.h.Deploy(r.ctx, Deploy{EnvironmentID: r.env.ID, ResourceID: r.id[name], Title: "by hand"}, func(_ store.Tx, dep string) error { id = dep; return nil }))
	d, err := r.st.GetDeployment(r.ctx, id)
	must(r.t, err)
	must(r.t, r.m.BeforeDeploy(r.ctx, d))
	r.h.fails[name] = "It crashed."
	if err := r.h.Start(r.ctx, r.env.ID, r.id[name], id, false); !errors.Is(err, ErrNotStarted) {
		r.t.Fatalf("it started: %v", err)
	}
	delete(r.h.fails, name)
	time.Sleep(3 * time.Millisecond)
}

func (r *rig) deploy(names ...string) {
	r.t.Helper()
	for _, n := range names {
		var dep string
		must(r.t, r.h.Deploy(r.ctx, Deploy{EnvironmentID: r.env.ID, ResourceID: r.id[n], Title: "by hand"}, func(_ store.Tx, id string) error { dep = id; return nil }))
		must(r.t, r.h.Start(r.ctx, r.env.ID, r.id[n], dep, false))
	}
	time.Sleep(3 * time.Millisecond)
}

// write is what every service that runs and has data writes.
func (r *rig) write(what string) {
	r.t.Helper()
	doc := r.doc()
	for _, id := range sortedIDs(doc) {
		x := doc.Resources[id]
		if x.Kind == domain.KindKV {
			r.kv.write(id, what)
		} else if d := r.active(r.env.ID, id); d != nil {
			for _, v := range deploy.ReadSnapshot(d).Volumes {
				text := what
				if v.MountPath == "/old" { // somebody only looks into it
					text = "looked into"
				}
				r.v.write(deploy.VolumeKey(r.env.ID, v.VolumeID), text)
			}
		}
	}
	time.Sleep(3 * time.Millisecond)
}

func (r *rig) active(envID, resID string) *domain.Deployment {
	r.t.Helper()
	l, err := r.st.ListDeployments(context.Background(), store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID, Unfinished: true}, store.Page{Limit: 100})
	must(r.t, err)
	var out *domain.Deployment
	for _, d := range l.Items {
		switch d.State {
		case domain.DeployActive, domain.DeploySleeping:
			if out != nil {
				r.t.Fatalf("two deployments of %s run", resID)
			}
			out = d
		case domain.DeployPaused:
		default:
			r.t.Fatalf("a deployment of %s is %s", resID, d.State)
		}
	}
	return out
}

// world is everything a person sees of an environment: what each service runs,
// in which state, on which data, and what else is in the settings.
func (r *rig) world(envID string) string {
	r.t.Helper()
	rev, err := r.st.GetRevision(context.Background(), envID, 0)
	must(r.t, err)
	doc := rev.Document
	serving := map[string]string{}
	for _, state := range []domain.DeploymentState{domain.DeployPaused, domain.DeploySleeping, domain.DeployActive} {
		l, err := r.st.ListDeployments(context.Background(), store.DeploymentFilter{EnvironmentID: envID, States: []domain.DeploymentState{state}}, store.Page{Limit: 100})
		must(r.t, err)
		for _, d := range l.Items {
			s := deploy.ReadSnapshot(d)
			text := fmt.Sprintf("%s runs %s", state, s.Image)
			for _, v := range s.Volumes {
				text += fmt.Sprintf(" %s=%s", v.MountPath, r.v.read(deploy.VolumeKey(envID, v.VolumeID)))
			}
			serving[d.ResourceID] = text
		}
	}
	var out []string
	for _, id := range sortedIDs(doc) {
		x := doc.Resources[id]
		line := x.Name + ": "
		switch {
		case x.Kind == domain.KindKV:
			line += r.kv.read(id)
		case x.Kind == domain.KindVolume:
			if !mounted(doc, id) {
				line += "beside"
			} else {
				continue
			}
		case x.Kind == domain.KindBucket:
			line += "bucket"
		case serving[id] == "":
			line += "stopped"
		default:
			line += serving[id]
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func (r *rig) same(what, got, want string) {
	r.t.Helper()
	if got != want {
		r.t.Fatalf("%s:\n%s\n\nwant:\n%s", what, got, want)
	}
}

func (r *rig) point() *Point {
	r.t.Helper()
	time.Sleep(3 * time.Millisecond)
	p, err := r.m.Take(r.ctx, r.env.ID, "usr_test", "", false)
	must(r.t, err)
	time.Sleep(3 * time.Millisecond)
	return p
}

func (r *rig) plan(at time.Time, what string) *Plan {
	r.t.Helper()
	p, err := r.m.Plan(r.ctx, Ask{EnvironmentID: r.env.ID, At: at, What: what})
	must(r.t, err)
	return p
}

func (p *Plan) row(name string) Row {
	for _, x := range p.Rows {
		if x.Name == name {
			return x
		}
	}
	return Row{Does: "not in the plan"}
}

// start begins a run to the point p that switches by itself.
func (r *rig) start(at time.Time, mode, what string) *Run {
	r.t.Helper()
	p := r.plan(at, what)
	x, err := r.m.Start(r.ctx, Request{Ask: Ask{EnvironmentID: r.env.ID, At: at, What: what}, Mode: mode, Token: p.Token, Auto: true, Name: "the copy", By: "usr_test"})
	if err != nil {
		raw, _ := json.MarshalIndent(p, "", " ")
		r.t.Fatalf("%v\n%s", err, raw)
	}
	return x
}

// drive lets the server work until the run id waits or is over. It stops early
// when the server died.
func (r *rig) drive(id string) *Run {
	r.t.Helper()
	for range 60 {
		must(r.t, ignore(r.m.pass(r.ctx), errCrash, context.Canceled))
		r.m.wg.Wait()
		x, err := get[run](context.Background(), r.st, KindRun, id)
		must(r.t, err)
		if x.State == Ready && !x.Auto || !x.open() || r.ctx.Err() != nil {
			if _, err := r.st.GetEnvironment(context.Background(), r.env.ID); err == nil && !x.open() && !x.Work.Held && r.h.wait() { // however it ended
				r.t.Error("the workflows stay paused")
			}
			return &x.Run
		}
	}
	x, _ := get[run](context.Background(), r.st, KindRun, id)
	raw, _ := json.MarshalIndent(x, "", " ")
	r.t.Fatalf("the run does not end: %s", raw)
	return nil
}

func ignore(err error, list ...error) error {
	for _, x := range list {
		if errors.Is(err, x) {
			return nil
		}
	}
	return err
}

// dieAt has the server die at the n-th step from now, and says where that was.
// 0: it doesn't, and all counts the steps.
func (r *rig) dieAt(n int) (where func() string, all *atomic.Int64) {
	var mu sync.Mutex
	at, calls := "", &atomic.Int64{}
	stop := r.stop
	r.m.crash = func(step string) error {
		mu.Lock()
		defer mu.Unlock()
		if at != "" {
			return errCrash
		}
		if int(calls.Add(1)) == n {
			at = step
			stop()
			return errCrash
		}
		return nil
	}
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return at
	}, calls
}

func (r *rig) problem(err error, code string, words ...string) {
	r.t.Helper()
	var p *Problem
	if !errors.As(err, &p) || p.Code != code {
		r.t.Fatalf("%v, want %s", err, code)
	}
	if p.What == "" || p.Why == "" || p.Fix == "" {
		r.t.Fatalf("a problem without what, why or how: %+v", p)
	}
	for _, w := range words {
		if !strings.Contains(p.What+" "+p.Why+" "+p.Fix, w) {
			r.t.Fatalf("%q is not in: %s", w, p.Error())
		}
	}
}

func (r *rig) in(v Verdict, code string, words ...string) {
	r.t.Helper()
	if v.OK || !slices.ContainsFunc(v.Problems, func(o Obstacle) bool {
		return o.Code == code && o.Fix != "" && !slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(o.Why+" "+o.Fix, w) })
	}) {
		r.t.Fatalf("%+v, want it refused with %s and %q", v, code, words)
	}
}

// ---- the volume driver ----

type snap struct {
	vol, data string
	labels    map[string]string
}

// driver keeps volumes as texts. It is as strict as ZFS: a volume with snapshots
// can't be deleted. And it tells on whoever deletes one that is used.
type driver struct {
	volumev1connect.VolumeServiceClient // what a run has no business to call panics

	r           *rig
	mu          sync.Mutex
	vols        map[string]string
	born        map[string]int64 // volume → when it was made
	labels      map[string]map[string]string
	groups      map[string]string // volume → its size group
	hidden      string            // a volume with a snapshot that no list has
	snaps       map[string]*snap
	fail        map[string]error // by call
	dead        map[string]error // volume → what its machine says: it is away, or was removed
	noGroup     bool             // an older agent
	noSnaps     bool             // folders on a plain disk
	late        error            // a group is taken, and the answer is this
	slow        time.Duration    // for one snapshot that is not part of a group
	total, free uint64
}

func (d *driver) lock(call string, volume ...string) (func(), error) {
	d.mu.Lock()
	for _, v := range volume {
		if err := d.dead[v]; err != nil {
			return d.mu.Unlock, err
		}
	}
	return d.mu.Unlock, d.fail[call]
}

// dies has the machine of a volume answer with err from now on. nil: it is back.
func (d *driver) dies(volume string, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dead[volume] = err
}

var (
	errAway    = connect.NewError(connect.CodeUnavailable, errors.New("machine b does not answer"))
	errRemoved = fmt.Errorf("component instance agent@nd_b:zfs: its node was removed from Kild: %w", component.ErrNotFound)
)

func (d *driver) group(volume string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.groups[volume]
}

func (d *driver) breaks(call string, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.fail[call] = err
}

func (d *driver) read(key string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s, ok := d.vols[key]; ok {
		return s
	}
	return "NO VOLUME"
}

func (d *driver) write(key, s string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.put(key, s)
}

// put is write for a caller that has the lock.
func (d *driver) put(key, s string) {
	if _, ok := d.vols[key]; !ok {
		d.born[key] = time.Now().UnixMilli()
	}
	d.vols[key] = s
}

func (d *driver) all() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Sorted(maps.Keys(d.vols))
}

func (d *driver) shots() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Sorted(maps.Keys(d.snaps))
}

func missing(what, id string) error {
	return connect.NewError(connect.CodeNotFound, fmt.Errorf("there is no %s %s", what, id))
}

func (d *driver) GetCapabilities(context.Context, *connect.Request[volumev1.GetCapabilitiesRequest]) (*connect.Response[volumev1.GetCapabilitiesResponse], error) {
	defer d.mu.Unlock()
	d.mu.Lock()
	return connect.NewResponse(&volumev1.GetCapabilitiesResponse{Capabilities: &volumev1.Capabilities{Snapshots: !d.noSnaps, SnapshotGroup: !d.noGroup, SnapshotAtomic: !d.noGroup}}), d.fail["capabilities"]
}

func (d *driver) Get(_ context.Context, q *connect.Request[volumev1.GetRequest]) (*connect.Response[volumev1.GetResponse], error) {
	done, err := d.lock("get", q.Msg.VolumeId)
	defer done()
	if err != nil {
		return nil, err
	}
	if _, ok := d.vols[q.Msg.VolumeId]; !ok {
		return nil, missing("volume", q.Msg.VolumeId)
	}
	return connect.NewResponse(&volumev1.GetResponse{Volume: &volumev1.Volume{GroupId: d.groups[q.Msg.VolumeId], CreatedAtMs: d.born[q.Msg.VolumeId], Labels: d.labels[q.Msg.VolumeId]}}), nil
}

func (d *driver) SetVolumeGroup(_ context.Context, q *connect.Request[volumev1.SetVolumeGroupRequest]) (*connect.Response[volumev1.SetVolumeGroupResponse], error) {
	done, err := d.lock("set group", q.Msg.VolumeId)
	defer done()
	if err != nil {
		return nil, err
	}
	if d.groups[q.Msg.VolumeId] = q.Msg.GroupId; q.Msg.GroupId == "" && q.Msg.SizeBytes == 0 {
		d.r.t.Errorf("the volume %s left its size group without a size", q.Msg.VolumeId)
	}
	return connect.NewResponse(&volumev1.SetVolumeGroupResponse{}), nil
}

func (d *driver) Usage(_ context.Context, q *connect.Request[volumev1.UsageRequest]) (*connect.Response[volumev1.UsageResponse], error) {
	done, err := d.lock("usage")
	defer done()
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&volumev1.UsageResponse{TotalBytes: d.total, FreeBytes: d.free, UsedBytes: 1}), nil
}

func (d *driver) shoot(q *volumev1.SnapshotRequest) error {
	s, ok := d.vols[q.VolumeId]
	if !ok {
		return missing("volume", q.VolumeId)
	}
	if d.snaps[q.SnapshotId] == nil {
		d.snaps[q.SnapshotId] = &snap{q.VolumeId, s, q.Labels}
	}
	return nil
}

func (d *driver) Snapshot(_ context.Context, q *connect.Request[volumev1.SnapshotRequest]) (*connect.Response[volumev1.SnapshotResponse], error) {
	done, err := d.lock("snapshot")
	defer done()
	time.Sleep(d.slow)
	if err == nil {
		err = d.shoot(q.Msg)
	}
	return connect.NewResponse(&volumev1.SnapshotResponse{}), err
}

func (d *driver) SnapshotGroup(_ context.Context, q *connect.Request[volumev1.SnapshotGroupRequest]) (*connect.Response[volumev1.SnapshotGroupResponse], error) {
	done, err := d.lock("group")
	defer done()
	if d.noGroup {
		err = connect.NewError(connect.CodeUnimplemented, errors.New("not in this version"))
	}
	if err != nil {
		return nil, err
	}
	for _, x := range q.Msg.Snapshots {
		if _, ok := d.vols[x.VolumeId]; !ok {
			return nil, missing("volume", x.VolumeId)
		}
	}
	for _, x := range q.Msg.Snapshots {
		_ = d.shoot(x)
	}
	return connect.NewResponse(&volumev1.SnapshotGroupResponse{SpreadMs: 2}), d.late
}

func (d *driver) DeleteSnapshot(_ context.Context, q *connect.Request[volumev1.DeleteSnapshotRequest]) (*connect.Response[volumev1.DeleteSnapshotResponse], error) {
	done, err := d.lock("delete snapshot")
	defer done()
	if err != nil {
		return nil, err
	}
	s := d.snaps[q.Msg.SnapshotId]
	if s == nil {
		return nil, missing("snapshot", q.Msg.SnapshotId)
	}
	if err := d.dead[s.vol]; err != nil {
		return nil, err
	}
	delete(d.snaps, q.Msg.SnapshotId)
	return connect.NewResponse(&volumev1.DeleteSnapshotResponse{}), nil
}

func (d *driver) ListSnapshots(_ context.Context, q *connect.Request[volumev1.ListSnapshotsRequest]) (*connect.Response[volumev1.ListSnapshotsResponse], error) {
	done, err := d.lock("list snapshots", q.Msg.VolumeId)
	defer done()
	if err != nil {
		return nil, err
	}
	res := &volumev1.ListSnapshotsResponse{}
	for id, s := range d.snaps {
		fits := (q.Msg.VolumeId == "" || q.Msg.VolumeId == s.vol) && d.dead[s.vol] == nil
		for k, v := range q.Msg.Labels {
			fits = fits && s.labels[k] == v
		}
		if fits {
			res.Snapshots = append(res.Snapshots, &volumev1.VolumeSnapshot{SnapshotId: id, VolumeId: s.vol, Labels: s.labels, UsedBytes: 10})
		}
	}
	return connect.NewResponse(res), nil
}

func (d *driver) Clone(_ context.Context, q *connect.Request[volumev1.CloneRequest]) (*connect.Response[volumev1.CloneResponse], error) {
	done, err := d.lock("clone")
	defer done()
	if err != nil {
		return nil, err
	}
	s := d.snaps[q.Msg.SnapshotId]
	if s == nil {
		return nil, missing("snapshot", q.Msg.SnapshotId)
	}
	if _, ok := d.vols[q.Msg.Spec.VolumeId]; ok {
		return nil, connect.NewError(connect.CodeAlreadyExists, errors.New("that volume exists"))
	}
	d.put(q.Msg.Spec.VolumeId, s.data)
	d.labels[q.Msg.Spec.VolumeId] = q.Msg.Spec.Labels
	return connect.NewResponse(&volumev1.CloneResponse{}), nil
}

func (d *driver) Delete(_ context.Context, q *connect.Request[volumev1.DeleteRequest]) (*connect.Response[volumev1.DeleteResponse], error) {
	if who := d.r.h.uses(q.Msg.VolumeId, domain.DeployActive, domain.DeploySleeping, domain.DeployPaused); who != "" {
		d.r.t.Errorf("the volume %s was deleted while %s has it", q.Msg.VolumeId, who)
	}
	done, err := d.lock("delete", q.Msg.VolumeId)
	defer done()
	if err != nil {
		return nil, err
	}
	if _, ok := d.vols[q.Msg.VolumeId]; !ok {
		return nil, missing("volume", q.Msg.VolumeId)
	}
	if !q.Msg.KeepSnapshots {
		d.r.t.Errorf("the volume %s was deleted, and its snapshots may go with it", q.Msg.VolumeId)
	}
	for id, s := range d.snaps {
		if s.vol == q.Msg.VolumeId {
			d.r.t.Errorf("the volume %s was deleted, and its snapshot %s with it", q.Msg.VolumeId, id)
		}
	}
	if q.Msg.VolumeId == d.hidden {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("it has a snapshot"))
	}
	delete(d.vols, q.Msg.VolumeId)
	return connect.NewResponse(&volumev1.DeleteResponse{}), nil
}

// ---- key-value stores ----

type stores struct {
	r    *rig
	mu   sync.Mutex
	keys map[string]string // by store
	fail error             // the next copy
	bad  string            // a store that can't be read
	told int               // changes that were made known
}

const kindKeys = "test.kv"

func (s *stores) start(resID string) {
	must(s.r.t, put(s.r.ctx, s.r.st, kindKeys, resID, s.r.env.ID, kvs.Record{ResourceID: resID, EnvironmentID: s.r.env.ID, ProjectID: s.r.proj.ID, Name: "cache"}))
}

func (s *stores) write(resID, what string) {
	rec, err := s.Record(context.Background(), resID)
	must(s.r.t, err)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys[rec.StoreID()] = what
}

func (s *stores) read(resID string) string {
	rec, err := s.Record(context.Background(), resID)
	if err != nil {
		return "no keys"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if k, ok := s.keys[rec.StoreID()]; ok {
		return "keys " + k
	}
	return "NO STORE"
}

func (s *stores) BuiltInFor(_, _ string, _ *domain.Document, r *domain.Resource) (string, bool) {
	return r.Bindings["kv"], r.Bindings["kv"] == ""
}

func (s *stores) Record(ctx context.Context, resID string) (*kvs.Record, error) {
	return get[kvs.Record](ctx, s.r.st, kindKeys, resID)
}

func (s *stores) Lock(string) func() { return func() {} }

func (s *stores) CopyStore(_ context.Context, _, from, to string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return 0, s.fail
	}
	x, ok := s.keys[from]
	if !ok {
		return 0, fmt.Errorf("there is no store %s", from)
	}
	s.keys[to] = x
	return 1, nil
}

func (s *stores) CheckStore(_ context.Context, _, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.keys[id]; !ok || s.bad == id {
		return fmt.Errorf("the store %s can't be read", id)
	}
	return nil
}

func (s *stores) DropStore(ctx context.Context, _, id string) error {
	recs, err := all[kvs.Record](ctx, s.r.st, kindKeys)
	if err != nil {
		return err
	}
	for _, x := range recs {
		if x.StoreID() == id {
			return fmt.Errorf("%w: a resource uses it", store.ErrConflict)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.keys, id)
	return nil
}

func (s *stores) Exchange(ctx context.Context, tx store.Ops, next kvs.Record) (*kvs.Record, error) {
	before, err := get[kvs.Record](ctx, tx, kindKeys, next.ResourceID)
	if errors.Is(err, store.ErrNotFound) {
		before, err = nil, nil
	}
	if err != nil {
		return nil, err
	}
	return before, put(ctx, tx, kindKeys, next.ResourceID, next.EnvironmentID, next)
}

func (s *stores) Exchanged(*kvs.Record, kvs.Record) { s.told++ }

// ---- backups and archives ----

type archive map[string]*pitr.Timeline

func (a archive) Timelines(context.Context, string) (map[string]*pitr.Timeline, error) { return a, nil }

type backups struct {
	r       *rig
	mu      sync.Mutex
	data    map[string]string // by backup or chain
	broken  map[string]string // resource → why its copy can't be read
	checked []backup.CopyCheck
}

func (b *backups) StartTravel(ctx context.Context, q backup.Travel) (*store.Restore, error) {
	if x, err := b.r.st.GetRestore(ctx, q.ID); err == nil {
		return x, nil
	}
	b.mu.Lock()
	data := b.data[first(q.BackupID, q.ChainID)]
	b.mu.Unlock()
	if q.At != nil && data != "" {
		data += " as of " + q.At.UTC().Format(time.RFC3339Nano)
	}
	x := &store.Restore{ID: q.ID, Purpose: backup.PurposeTravel, BackupID: first(q.BackupID, "bkp_base"), SourceEnvironmentID: q.EnvironmentID, SourceResourceID: q.ResourceID,
		TargetEnvironmentID: q.IntoEnvironmentID, TargetResourceID: q.IntoResourceID, StagedVolumeID: q.IntoVolumeID, State: store.RestoreReady}
	if data == "" {
		x.State, x.Error = store.RestoreFailed, &store.BackupError{Code: "broken", What: "The restore failed", Why: "The backup is broken.", Fix: "Resume it."}
	} else {
		b.r.v.write(deploy.VolumeKey(q.IntoEnvironmentID, q.IntoVolumeID), data)
	}
	return x, b.r.st.CreateRestore(ctx, x)
}

func (b *backups) EndTravel(ctx context.Context, id string, keep bool) error {
	x, err := b.r.st.GetRestore(ctx, id)
	if err != nil {
		return err
	}
	if x.State == store.RestoreDone {
		return nil
	}
	if x.State = store.RestoreAborted; keep {
		x.State = store.RestoreDone
	} else {
		b.r.v.mu.Lock()
		delete(b.r.v.vols, deploy.VolumeKey(x.TargetEnvironmentID, x.StagedVolumeID))
		b.r.v.mu.Unlock()
	}
	return b.r.st.UpdateRestore(ctx, x)
}

func (b *backups) CheckCopy(_ context.Context, q backup.CopyCheck) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.checked = append(b.checked, q)
	for _, key := range q.Volumes {
		if s := b.r.v.read(key); s == "NO VOLUME" {
			return "", fmt.Errorf("there is no copy %s", key)
		}
	}
	if why := b.broken[q.ResourceID]; why != "" {
		return "", problem("copy_unreadable", "The copy can't be read", why, "Pick another moment.", nil)
	}
	return "2 databases", nil
}

// backup is a finished backup of a resource with what it has now.
func (r *rig) backup(name, data string) *store.Backup {
	r.t.Helper()
	time.Sleep(3 * time.Millisecond)
	now, of := time.Now().UTC().Truncate(time.Millisecond), r.id[name]
	b := &store.Backup{ProjectID: r.proj.ID, EnvironmentID: r.env.ID, ResourceID: of, ResourceName: name, Method: "archive", State: store.BackupSucceeded, Trigger: "manual", FinishedAt: &now, StartedAt: &now}
	if x := r.doc().Resources[of]; x.Kind == domain.KindDatabase {
		b.Method, b.Engine, of = "dump", "postgres", x.Volumes[0].Volume
	}
	b.Meta = map[string]string{backup.MetaVolume: deploy.VolumeKey(r.env.ID, of)}
	must(r.t, r.st.CreateBackup(r.ctx, b))
	r.bk.data[b.ID] = data
	time.Sleep(3 * time.Millisecond)
	return b
}

// ---- the host ----

// host runs deployments: it makes their volumes if they are missing, as the
// engine does, and never two of them on one volume.
type host struct {
	r      *rig
	fails  map[string]string // resource name → why what is deployed of it doesn't start
	waits  map[string]int    // resource name → how often it says that it still waits
	stuck  map[string]bool   // resource name → it never stops
	silent map[string]int    // resource name → how often its machine does not answer
	images map[string]Image  // by deployment
	lost   string            // why the machine does not answer
	busy   error
	misfit error
	named  bool
	tight  bool              // what has no room in its size group does not start, and that is no mistake
	copies bool              // fails count in the environment of a copy too
	back   map[string]string // resource name → why what ran before does not start again
	commit func(c Commit) error
	lies   bool // a commit goes through, and its answer is lost
	log    []string
	empty  []string         // volumes that were made because they were missing
	flows  map[string]error // "pause", "resume", "hold" → why that does not work
	active map[string]int   // workflow runs in progress, by service
	forgot []string         // names of the resources whose analytics and runs are gone
	stays  error            // why nothing is forgotten
}

func (h *host) PauseRuns(context.Context, string) error  { return h.tell("pause") }
func (h *host) ResumeRuns(context.Context, string) error { return h.tell("resume") }
func (h *host) HoldRuns(_ context.Context, envID string) error {
	return h.tell("hold " + envID)
}

// tell notes what the workflows are told, unless that does not work.
func (h *host) tell(what string) error {
	h.r.mu.Lock()
	defer h.r.mu.Unlock()
	verb, _, _ := strings.Cut(what, " ")
	if err := h.flows[verb]; err != nil {
		return err
	}
	h.log = append(h.log, what)
	return nil
}

// wait says that the workflow runs were told to wait, and not to go on since.
func (h *host) wait() bool {
	h.r.mu.Lock()
	defer h.r.mu.Unlock()
	for _, s := range slices.Backward(h.log) {
		if s == "pause" || s == "resume" {
			return s == "pause"
		}
	}
	return false
}

func (h *host) ActiveRuns(context.Context, string) (map[string]int, error) { return h.active, nil }

func (h *host) Forget(_ context.Context, _ string, services []string) error {
	h.r.mu.Lock()
	defer h.r.mu.Unlock()
	if h.stays != nil {
		return h.stays
	}
	for _, id := range services {
		h.forgot = append(h.forgot, h.r.name(id))
	}
	return nil
}

func (h *host) note(f string, args ...any) {
	h.r.mu.Lock()
	defer h.r.mu.Unlock()
	h.log = append(h.log, fmt.Sprintf(f, args...))
}

// uses names a deployment in one of the states that has a volume.
func (h *host) uses(key string, states ...domain.DeploymentState) string {
	for _, state := range states {
		l, _ := h.r.st.ListDeployments(context.Background(), store.DeploymentFilter{States: []domain.DeploymentState{state}}, store.Page{Limit: 1000})
		for _, d := range l.Items {
			for _, v := range deploy.ReadSnapshot(d).Volumes {
				if deploy.VolumeKey(d.EnvironmentID, v.VolumeID) == key {
					return deploy.ReadSnapshot(d).Resource.Name + " (" + d.ID + ", " + string(state) + ")"
				}
			}
		}
	}
	return ""
}

func (h *host) place(id string) Place {
	id = first(id, theDriver)
	return Place{Driver: id, ID: id, Name: id, Lost: h.lost, Named: h.named}
}

func (h *host) Where(_ context.Context, _ *domain.Environment, doc *domain.Document, resID string) (Place, error) {
	return h.place(doc.Resources[resID].Bindings["volume"]), nil
}

func (h *host) Ran(_ context.Context, d *domain.Deployment) (Place, error) {
	return h.place(deploy.ReadSnapshot(d).Bindings["volume"]), nil
}

// AsRan: only a name takes effect without a deployment here.
func (h *host) AsRan(now, ran *domain.Document, id string, _ bool) *domain.Resource {
	if ran.Resources[id] == nil {
		return nil
	}
	x := clone(ran.Resources[id])
	if x.Name = now.Resources[id].Name; sameJSON(x, now.Resources[id]) {
		return nil
	}
	return x
}

func (h *host) Volumes(id string) (volumev1connect.VolumeServiceClient, error) {
	if id != theDriver {
		return nil, fmt.Errorf("there is no driver %s", id)
	}
	return h.r.v, nil
}

func (h *host) Primary(_ context.Context, _ *domain.Document, resID string) string { return resID }

func (h *host) Fits(context.Context, store.Ops, *domain.Environment, *domain.Document, *domain.Document) error {
	return h.misfit
}

func (h *host) Busy(ctx context.Context, st store.Ops, envID string) error {
	if h.busy != nil {
		return h.busy
	}
	l, err := st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, Unfinished: true}, store.Page{Limit: 1000})
	for _, d := range l.Items {
		if d.State != domain.DeployActive && d.State != domain.DeploySleeping && d.State != domain.DeployPaused {
			return problem("deploying", "Something is being deployed", "It is "+string(d.State)+".", "Wait until it is done.", store.ErrConflict)
		}
	}
	return err
}

func (h *host) Image(_ context.Context, d *domain.Deployment) (Image, error) {
	return h.images[d.ID], nil
}

func (h *host) Vars(_ context.Context, d *domain.Deployment) (map[string]string, error) {
	return deploy.ReadSnapshot(d).Env, nil
}

func (h *host) end(ctx context.Context, tx store.Tx, envID, resID, but string) error {
	l, err := tx.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID, Unfinished: true}, store.Page{Limit: 1000})
	if err != nil {
		return err
	}
	for _, d := range l.Items {
		if d.ID == but {
			continue
		}
		to := domain.DeployCancelled
		if d.State == domain.DeployActive || d.State == domain.DeploySleeping || d.State == domain.DeployPaused {
			if _, err := tx.TransitionDeployment(ctx, d.ID, d.State, domain.DeployDraining, "", ""); err != nil {
				return err
			}
			d.State, to = domain.DeployDraining, domain.DeployRemoved
		}
		if _, err := tx.TransitionDeployment(ctx, d.ID, d.State, to, "", ""); err != nil {
			return err
		}
	}
	return nil
}

func (h *host) Commit(ctx context.Context, c Commit) error {
	if h.commit != nil {
		if err := h.commit(c); err != nil {
			return err
		}
	}
	err := h.r.st.Tx(ctx, func(tx store.Tx) error {
		if _, err := tx.GetEnvironment(ctx, c.EnvironmentID); err != nil {
			return err
		}
		now, err := tx.GetRevision(ctx, c.EnvironmentID, 0)
		if err != nil {
			return err
		}
		doc, err := c.Edit(now)
		if err != nil {
			return err
		}
		rev, err := tx.AppendRevision(ctx, c.EnvironmentID, now.Number, doc, c.Message)
		if err != nil {
			return err
		}
		for id := range now.Document.Resources {
			if doc.Resources[id] == nil {
				if err := h.end(ctx, tx, c.EnvironmentID, id, ""); err != nil {
					return err
				}
			}
		}
		if c.After != nil {
			return c.After(tx, rev.Number)
		}
		return nil
	})
	if err == nil && h.lies {
		err = errors.New("the connection broke off")
	}
	return err
}

func (h *host) Open(ctx context.Context, e *domain.Environment, doc *domain.Document, _ map[string]string, _, _ string, after func(tx store.Tx) error) error {
	err := h.r.st.Tx(ctx, func(tx store.Tx) error {
		if err := tx.CreateEnvironment(ctx, e, doc); err != nil {
			return err
		}
		for id, x := range doc.Resources {
			if x.Kind == domain.KindKV {
				if err := put(ctx, tx, kindKeys, id, e.ID, kvs.Record{ResourceID: id, EnvironmentID: e.ID, ProjectID: e.ProjectID, Name: x.Name}); err != nil {
					return err
				}
			}
		}
		return after(tx)
	})
	if err == nil && h.lies {
		err = errors.New("the connection broke off")
	}
	return err
}

func (h *host) Deploy(ctx context.Context, q Deploy, after func(tx store.Tx, id string) error) error {
	return h.r.st.Tx(ctx, func(tx store.Tx) error {
		rev, err := tx.GetRevision(ctx, q.EnvironmentID, 0)
		if err != nil {
			return err
		}
		d := &domain.Deployment{EnvironmentID: q.EnvironmentID, ResourceID: q.ResourceID, Revision: rev.Number, State: domain.DeployQueued}
		var s deploy.Snapshot
		if q.Again != nil {
			s, d.RollbackOf, d.Revision = deploy.ReadSnapshot(q.Again), q.Again.ID, q.Again.Revision
		} else {
			x := rev.Document.Resources[q.ResourceID]
			s = deploy.Snapshot{Resource: x, ProjectID: h.r.proj.ID, Bindings: x.Bindings, Env: map[string]string{}}
			for k, v := range x.Variables {
				s.Env[k] = v.Value
			}
			var spec struct {
				Source struct {
					Image string `json:"image"`
				} `json:"source"`
			}
			_ = json.Unmarshal(x.Spec, &spec)
			s.Image = spec.Source.Image
			if q.Reuse != nil {
				s.Image = deploy.ReadSnapshot(q.Reuse).Image
			}
			if q.Build != nil {
				s.Image = "built " + deploy.ReadSnapshot(q.Build).CommitSha
			}
			for _, v := range x.Volumes {
				s.Volumes = append(s.Volumes, deploy.Mount{VolumeID: v.Volume, Name: rev.Document.Resources[v.Volume].Name, MountPath: v.MountPath, GroupID: rev.Document.Resources[v.Volume].VolumeGroup})
			}
		}
		s.Title, s.Hold = q.Title, q.Hold
		if q.Title != "by hand" && q.Let != (q.EnvironmentID == h.r.env.ID) {
			h.r.t.Errorf("%s: approvals are passed by: %t", s.Resource.Name, q.Let)
		}
		d.Snapshot, _ = json.Marshal(s)
		if err := tx.CreateDeployment(ctx, d); err != nil {
			return err
		}
		return after(tx, d.ID)
	})
}

func (h *host) Start(ctx context.Context, envID, resID, depID string, hold bool) error {
	d, err := h.r.st.GetDeployment(ctx, depID)
	if err != nil {
		return err
	}
	s := deploy.ReadSnapshot(d)
	switch d.State {
	case domain.DeployActive, domain.DeploySleeping:
		return nil
	case domain.DeployPaused:
		if hold {
			return nil
		}
	case domain.DeployQueued:
	default:
		return fmt.Errorf("%w: it is %s", ErrNotStarted, d.State)
	}
	h.r.mu.Lock()
	if why := h.back[s.Resource.Name]; why != "" && (d.State == domain.DeployPaused || d.RollbackOf != "") {
		h.r.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrNotStarted, why)
	}
	why, waits := h.fails[s.Resource.Name], h.waits[s.Resource.Name] > 0
	if waits {
		h.waits[s.Resource.Name]--
	}
	h.r.mu.Unlock()
	if waits {
		return fmt.Errorf("%w: no machine has room", ErrWaiting)
	}
	h.note("start %s %s", s.Resource.Name, s.Image)
	if why != "" && (envID == h.r.env.ID && d.RollbackOf == "" && d.State == domain.DeployQueued || h.copies) {
		if _, err := h.r.st.TransitionDeployment(ctx, d.ID, d.State, domain.DeployFailed, "", why); err != nil {
			return err
		}
		return fmt.Errorf("%w: %s", ErrNotStarted, why)
	}
	if hold { // the engine builds it and leaves it there, in the place of what was paused
		return h.r.st.Tx(ctx, func(tx store.Tx) error {
			if err := h.end(ctx, tx, envID, resID, depID); err != nil {
				return err
			}
			for _, to := range [][2]domain.DeploymentState{{domain.DeployQueued, domain.DeployDeploying}, {domain.DeployDeploying, domain.DeployPaused}} {
				if _, err := tx.TransitionDeployment(ctx, d.ID, to[0], to[1], "", ""); err != nil {
					return err
				}
			}
			return nil
		})
	}
	for _, v := range s.Volumes {
		key := deploy.VolumeKey(envID, v.VolumeID)
		if who := h.uses(key, domain.DeployActive, domain.DeploySleeping); who != "" && !strings.Contains(who, resNames(s)) {
			h.r.t.Errorf("%s starts on a volume %s has", s.Resource.Name, who)
		}
		if who := h.fills(envID, key, v.GroupID); who != "" && h.tight {
			return fmt.Errorf("%w: its size group is full", ErrNotStarted)
		} else if who != "" { // the driver has the group full with what the settings took out of it
			h.r.t.Errorf("%s starts while %s still fills its size group", s.Resource.Name, who)
		}
		h.r.v.mu.Lock()
		if _, ok := h.r.v.vols[key]; !ok {
			h.r.v.put(key, "empty")
			h.empty = append(h.empty, v.Name)
		}
		h.r.v.groups[key] = v.GroupID
		h.r.v.mu.Unlock()
	}
	return h.r.st.Tx(ctx, func(tx store.Tx) error {
		if err := h.end(ctx, tx, envID, resID, depID); err != nil {
			return err
		}
		if d.State == domain.DeployQueued {
			if _, err := tx.TransitionDeployment(ctx, d.ID, d.State, domain.DeployDeploying, "", ""); err != nil {
				return err
			}
			d.State = domain.DeployDeploying
		}
		_, err := tx.TransitionDeployment(ctx, d.ID, d.State, domain.DeployActive, "", "")
		return err
	})
}

// fills names what is in a size group at the driver and not in the settings,
// when the volume key is about to join it. Another machine's part of the group is its own.
func (h *host) fills(envID, key, group string) string {
	h.r.v.mu.Lock()
	defer h.r.v.mu.Unlock()
	for other, g := range h.r.v.groups {
		if group != "" && h.r.v.groups[key] != group && g == group && h.r.v.dead[other] == nil && h.grouped(envID, other) != g {
			return other
		}
	}
	return ""
}

// grouped is the size group the settings have a volume in.
func (h *host) grouped(envID, key string) string {
	rev, err := h.r.st.GetRevision(context.Background(), envID, 0)
	must(h.r.t, err)
	for id, x := range rev.Document.Resources {
		if deploy.VolumeKey(envID, id) == key {
			return x.VolumeGroup
		}
	}
	return ""
}

func resNames(s deploy.Snapshot) string { return s.Resource.Name + " (" }

func (h *host) Stop(ctx context.Context, envID, resID string, forGood bool) error {
	if h.lost != "" {
		return errors.New(h.lost)
	}
	if h.stuck[h.r.name(resID)] {
		<-ctx.Done()
		return ctx.Err()
	}
	h.note("stop %s", h.r.name(resID))
	h.r.mu.Lock()
	silent := h.silent[h.r.name(resID)] > 0
	if silent {
		h.silent[h.r.name(resID)]--
	}
	h.r.mu.Unlock()
	if err := h.r.st.Tx(ctx, func(tx store.Tx) error {
		l, err := tx.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID, Unfinished: true}, store.Page{Limit: 100})
		if err != nil {
			return err
		}
		for _, d := range l.Items {
			switch d.State {
			case domain.DeployPaused:
			case domain.DeployActive, domain.DeploySleeping:
				if _, err := tx.TransitionDeployment(ctx, d.ID, d.State, domain.DeployPaused, "", ""); err != nil {
					return err
				}
			default:
				if _, err := tx.TransitionDeployment(ctx, d.ID, d.State, domain.DeployCancelled, "", ""); err != nil {
					return err
				}
			}
		}
		if forGood {
			return h.end(ctx, tx, envID, resID, "")
		}
		return nil
	}); err != nil || !silent || forGood {
		return err
	}
	return fmt.Errorf("%w: machine b does not answer", ErrSilent)
}

func (r *rig) name(resID string) string {
	for n, id := range r.id {
		if id == resID {
			return n
		}
	}
	return resID
}
