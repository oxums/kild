package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
)

// fakeHost is an in-process container backend and volume driver: workloads
// "run" scripts by recognising the postgres engine's commands and tar, and
// volumes are maps of files. crashAt makes one operation do its work and
// then cancel the caller's context, like a server dying mid-step.
type fakeHost struct {
	mu        sync.Mutex
	vols      map[string]*fakeVol
	workloads map[string]*fakeWL  // by workload id
	applied   []map[string]string // labels of every workload applied
	scripts   []string            // every command run in one
	crashAt   string
	onCrash   func()
}

type fakeVol struct {
	files map[string][]byte
	lease string
}

type fakeWL struct {
	id, handle, volKey string
	labels             map[string]string
	state              containerv1.WorkloadState
}

func (f *fakeHost) crash(op string) bool {
	f.mu.Lock()
	hit := f.crashAt == op
	if hit {
		f.crashAt = ""
	}
	cb := f.onCrash
	f.mu.Unlock()
	if hit && cb != nil {
		cb()
	}
	return hit
}

var errCrash = connect.NewError(connect.CodeUnavailable, errors.New("server crashed"))

func (f volumeSide) Create(_ context.Context, req *connect.Request[volumev1.CreateRequest]) (*connect.Response[volumev1.CreateResponse], error) {
	f.mu.Lock()
	if f.vols[req.Msg.Spec.VolumeId] == nil {
		f.vols[req.Msg.Spec.VolumeId] = &fakeVol{files: map[string][]byte{}}
	}
	f.mu.Unlock()
	if f.crash("create") {
		return nil, errCrash
	}
	return connect.NewResponse(&volumev1.CreateResponse{Volume: &volumev1.Volume{VolumeId: req.Msg.Spec.VolumeId}}), nil
}

func (f volumeSide) Delete(_ context.Context, req *connect.Request[volumev1.DeleteRequest]) (*connect.Response[volumev1.DeleteResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.vols, req.Msg.VolumeId)
	return connect.NewResponse(&volumev1.DeleteResponse{}), nil
}

func (f volumeSide) Attach(_ context.Context, req *connect.Request[volumev1.AttachRequest]) (*connect.Response[volumev1.AttachResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v := f.vols[req.Msg.VolumeId]
	if v == nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("no volume"))
	}
	if v.lease != "" && v.lease != req.Msg.WorkloadId && !req.Msg.TakeOver {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("attached to "+v.lease))
	}
	v.lease = req.Msg.WorkloadId
	return connect.NewResponse(&volumev1.AttachResponse{Lease: &volumev1.Lease{Generation: 1}}), nil
}

func (f volumeSide) Detach(_ context.Context, req *connect.Request[volumev1.DetachRequest]) (*connect.Response[volumev1.DetachResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if v := f.vols[req.Msg.VolumeId]; v != nil && v.lease == req.Msg.WorkloadId {
		v.lease = ""
	}
	return connect.NewResponse(&volumev1.DetachResponse{}), nil
}

func (f volumeSide) Usage(context.Context, *connect.Request[volumev1.UsageRequest]) (*connect.Response[volumev1.UsageResponse], error) {
	return connect.NewResponse(&volumev1.UsageResponse{FreeBytes: 1 << 40}), nil
}

func (f volumeSide) GetCapabilities(context.Context, *connect.Request[volumev1.GetCapabilitiesRequest]) (*connect.Response[volumev1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&volumev1.GetCapabilitiesResponse{Capabilities: &volumev1.Capabilities{}}), nil
}

func (f containerSide) Apply(_ context.Context, req *connect.Request[containerv1.ApplyRequest]) (*connect.Response[containerv1.ApplyResponse], error) {
	sp := req.Msg.Spec
	f.mu.Lock()
	f.applied = append(f.applied, sp.Labels)
	w := f.workloads[sp.WorkloadId]
	if w == nil {
		w = &fakeWL{id: sp.WorkloadId, handle: "h-" + sp.WorkloadId, labels: sp.Labels, state: containerv1.WorkloadState_WORKLOAD_STATE_RUNNING}
		if len(sp.Mounts) > 0 {
			w.volKey = sp.Mounts[0].VolumeId
		}
		f.workloads[sp.WorkloadId] = w
	}
	f.mu.Unlock()
	if f.crash("apply") {
		return nil, errCrash
	}
	return connect.NewResponse(&containerv1.ApplyResponse{Workload: &containerv1.Workload{WorkloadId: w.id, Handle: w.handle}}), nil
}

func (f containerSide) List(_ context.Context, req *connect.Request[containerv1.ListRequest]) (*connect.Response[containerv1.ListResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &containerv1.ListResponse{}
	for _, w := range f.workloads {
		match := true
		for k, v := range req.Msg.Labels {
			match = match && w.labels[k] == v
		}
		if match {
			out.Workloads = append(out.Workloads, &containerv1.Workload{WorkloadId: w.id, Handle: w.handle, State: w.state, Spec: &containerv1.WorkloadSpec{Labels: w.labels}})
		}
	}
	return connect.NewResponse(out), nil
}

func (f containerSide) Stop(context.Context, *connect.Request[containerv1.StopRequest]) (*connect.Response[containerv1.StopResponse], error) {
	return connect.NewResponse(&containerv1.StopResponse{}), nil
}

func (f *fakeHost) delWorkload(handle string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, w := range f.workloads {
		if w.handle == handle {
			delete(f.workloads, id)
		}
	}
}

// ContainerService.Delete clashes with VolumeService.Delete on one type, so
// the container handler is a thin wrapper (containerSide).
type containerSide struct {
	containerv1connect.UnimplementedContainerServiceHandler
	*fakeHost
}

type volumeSide struct {
	volumev1connect.UnimplementedVolumeServiceHandler
	*fakeHost
}

func (c containerSide) Delete(_ context.Context, req *connect.Request[containerv1.DeleteRequest]) (*connect.Response[containerv1.DeleteResponse], error) {
	c.delWorkload(req.Msg.Handle)
	if c.crash("delete") {
		return nil, errCrash
	}
	return connect.NewResponse(&containerv1.DeleteResponse{}), nil
}

var createDB = regexp.MustCompile(`CREATE DATABASE (\w+);`)

func (f containerSide) Exec(_ context.Context, st *connect.BidiStream[containerv1.ExecRequest, containerv1.ExecResponse]) error {
	m, err := st.Receive()
	if err != nil {
		return err
	}
	start := m.GetStart()
	script := start.Command[2]
	f.mu.Lock()
	f.scripts = append(f.scripts, script)
	var vol *fakeVol
	for _, w := range f.workloads {
		if w.handle == start.Handle {
			vol = f.vols[w.volKey]
		}
	}
	f.mu.Unlock()
	if vol == nil {
		return connect.NewError(connect.CodeNotFound, errors.New("no such workload or volume"))
	}
	readIn := func() ([]byte, error) {
		var in bytes.Buffer
		for {
			m, err := st.Receive()
			if err != nil {
				if errors.Is(err, io.EOF) {
					return in.Bytes(), nil
				}
				return in.Bytes(), err
			}
			if m.GetCloseStdin() {
				return in.Bytes(), nil
			}
			in.Write(m.GetStdin())
		}
	}
	out := func(b []byte) error {
		return st.Send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_Stdout{Stdout: b}})
	}
	eng := &pgEngine // the commands as shipped: a test may break engines["postgres"] to simulate a bad image
	code := int32(0)
	switch script {
	case eng.Dump, tplDump:
		if f.crash("exec:dump") {
			return errCrash
		}
		f.mu.Lock()
		data := bytes.Clone(vol.files["pgdata"])
		f.mu.Unlock()
		if err := out(data); err != nil {
			return err
		}
	case eng.Restore, tplRestore:
		in, err := readIn()
		if err != nil {
			return err
		}
		f.mu.Lock()
		if f.crashAt == "exec:restore" { // half the data lands, then the server dies
			vol.files["pgdata"] = append(vol.files["pgdata"], in[:len(in)/2]...)
		} else {
			vol.files["pgdata"] = append(vol.files["pgdata"], in...)
		}
		f.mu.Unlock()
		if f.crash("exec:restore") {
			return errCrash
		}
	case eng.Facts:
		if f.crash("exec:facts") {
			return errCrash
		}
		f.mu.Lock()
		dbs := []string{"postgres"}
		for _, m := range createDB.FindAllStringSubmatch(string(vol.files["pgdata"]), -1) {
			dbs = append(dbs, m[1])
		}
		f.mu.Unlock()
		slices.Sort(dbs)
		if err := out([]byte(strings.Join(slices.Compact(dbs), ",") + "\n")); err != nil {
			return err
		}
	case eng.Version:
		if err := out([]byte("17.2\n")); err != nil {
			return err
		}
	case eng.Ready:
	case eng.Post: // needs no stdin: the real backend never delivers EOF on an exec's stdin
	case `cd "$KILD_DATA" && exec tar -cf - .`:
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		f.mu.Lock()
		names := make([]string, 0, len(vol.files))
		for n := range vol.files {
			names = append(names, n)
		}
		slices.Sort(names)
		for _, n := range names {
			_ = tw.WriteHeader(&tar.Header{Name: "./" + n, Mode: 0o644, Size: int64(len(vol.files[n]))})
			_, _ = tw.Write(vol.files[n])
		}
		f.mu.Unlock()
		_ = tw.Close()
		if err := out(buf.Bytes()); err != nil {
			return err
		}
	case `cd "$KILD_DATA" && exec tar -xpf -`:
		in, err := readIn()
		if err != nil {
			return err
		}
		tr := tar.NewReader(bytes.NewReader(in))
		for {
			h, err := tr.Next()
			if err != nil {
				break
			}
			b, _ := io.ReadAll(tr)
			f.mu.Lock()
			vol.files[strings.TrimPrefix(h.Name, "./")] = b
			f.mu.Unlock()
		}
	default:
		code = 127
		_ = st.Send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_Stderr{Stderr: []byte("sh: not found\n")}})
	}
	return st.Send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_ExitCode{ExitCode: code}})
}

var pgEngine = *engines["postgres"]

type fakeComps struct {
	deploy.Components // only Container and Volume are used
	c                 containerv1connect.ContainerServiceClient
	v                 volumev1connect.VolumeServiceClient
}

func (f *fakeComps) Container(string) (containerv1connect.ContainerServiceClient, error) {
	return f.c, nil
}
func (f *fakeComps) Volume(string) (volumev1connect.VolumeServiceClient, error) { return f.v, nil }

type rig struct {
	t        *testing.T
	ctx      context.Context
	st       *sqlite.Store
	svc      *Service
	host     *fakeHost
	prod     *domain.Environment
	staging  *domain.Environment
	dbID     string // the postgres resource (same id in both environments)
	volID    string // its data volume
	sourceDB []byte
}

func newRig(t *testing.T) *rig {
	t.Helper()
	ctx := store.WithActor(context.Background(), "usr_test")
	dir := t.TempDir()
	master, _, _, err := secrets.LoadMasterKey(dir, func(string) string { return "" })
	must(t, err)
	keys, err := secrets.New(master)
	must(t, err)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "k.db"), Secrets: keys})
	must(t, err)
	t.Cleanup(func() { _ = st.Close() })
	cfg := config.NewResolver(st.ConfigStore(), nil)
	must(t, cfg.Set(config.Ref{Scope: config.ScopeInstance}, "backup.poll.interval", 100, ""))

	h := &fakeHost{vols: map[string]*fakeVol{}, workloads: map[string]*fakeWL{}}
	mux := http.NewServeMux()
	mux.Handle(containerv1connect.NewContainerServiceHandler(containerSide{fakeHost: h}))
	mux.Handle(volumev1connect.NewVolumeServiceHandler(volumeSide{fakeHost: h}))
	srv := httptest.NewUnstartedServer(mux)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	comps := &fakeComps{c: containerv1connect.NewContainerServiceClient(srv.Client(), srv.URL), v: volumev1connect.NewVolumeServiceClient(srv.Client(), srv.URL)}

	r := &rig{t: t, ctx: ctx, st: st, host: h, dbID: domain.NewID(domain.PrefixResource), volID: domain.NewID(domain.PrefixResource),
		sourceDB: []byte("CREATE DATABASE app;\nINSERT INTO orders VALUES (1, 'kept');\n")}
	r.svc = New(Options{Store: st, Config: cfg, Components: comps, Keys: StaticKeys(bytes.Repeat([]byte{7}, 32)), DataDir: dir,
		Bindings: func(context.Context, *domain.Environment, *domain.Document, string) (map[string]string, error) {
			return map[string]string{"c": "c1", "v": "v1"}, nil
		}})

	ws := &domain.Workspace{Name: "Team"}
	must(t, st.CreateWorkspace(ctx, ws, ""))
	proj := &domain.Project{WorkspaceID: ws.ID, Name: "shop", Icon: domain.Icon{Kind: domain.IconEmoji, Value: "🛒"}}
	must(t, st.CreateProject(ctx, proj))
	doc := domain.NewDocument()
	doc.Resources[r.volID] = &domain.Resource{Kind: domain.KindVolume, Name: "pgdata", Icon: domain.Icon{Kind: domain.IconLucide, Value: "hard-drive"}}
	doc.Resources[r.dbID] = &domain.Resource{Kind: domain.KindService, Name: "db", Icon: domain.Icon{Kind: domain.IconLucide, Value: "database"},
		Volumes: []domain.VolumeAttachment{{Volume: r.volID, MountPath: "/var/lib/postgresql/data"}},
		Spec:    json.RawMessage(`{"source":{"image":"postgres:17"}}`)}
	for _, x := range []struct {
		env  **domain.Environment
		name string
		data []byte
	}{{&r.prod, "production", r.sourceDB}, {&r.staging, "staging", []byte("CREATE DATABASE other;\n")}} {
		e := &domain.Environment{ProjectID: proj.ID, Name: x.name}
		must(t, st.CreateEnvironment(ctx, e, doc))
		*x.env = e
		snap, _ := json.Marshal(deploy.Snapshot{Image: "postgres:17", Bindings: map[string]string{"c": "c1", "v": "v1"}, Env: map[string]string{"POSTGRES_PASSWORD": "pw-" + x.name},
			Volumes: []deploy.Mount{{VolumeID: r.volID, Name: "pgdata", MountPath: "/var/lib/postgresql/data"}}})
		d := &domain.Deployment{EnvironmentID: e.ID, ResourceID: r.dbID, Revision: 1, State: domain.DeployActive, Snapshot: snap}
		must(t, st.CreateDeployment(ctx, d))
		key := deploy.VolumeKey(e.ID, r.volID)
		h.vols[key] = &fakeVol{files: map[string][]byte{"pgdata": x.data}, lease: "w-" + x.name}
		h.workloads["w-"+x.name] = &fakeWL{id: "w-" + x.name, handle: "h-" + x.name, volKey: key, state: containerv1.WorkloadState_WORKLOAD_STATE_RUNNING,
			labels: map[string]string{deploy.LabelDeployment: d.ID}}
	}
	return r
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (r *rig) backup() *store.Backup {
	r.t.Helper()
	b, created, err := r.svc.BackupNow(r.ctx, Request{EnvironmentID: r.prod.ID, ResourceID: r.dbID, Note: "test"})
	must(r.t, err)
	if !created || b.State != store.BackupQueued {
		r.t.Fatalf("BackupNow: created=%v state=%s", created, b.State)
	}
	must(r.t, r.svc.Run(r.ctx, b))
	b, err = r.st.GetBackup(r.ctx, b.ID)
	must(r.t, err)
	if b.State != store.BackupSucceeded {
		r.t.Fatalf("backup %s: %+v", b.State, b.Error)
	}
	return b
}

func (r *rig) leftovers() []string {
	r.host.mu.Lock()
	defer r.host.mu.Unlock()
	var out []string
	for id, w := range r.host.workloads {
		if w.labels[LabelBackup] != "" {
			out = append(out, id)
		}
	}
	return out
}

func TestBackupRunDump(t *testing.T) {
	r := newRig(t)
	b := r.backup()
	if b.Method != "dump" || b.Engine != "postgres" || b.EngineVersion != "17.2" || b.Meta["facts"] != "app,postgres" || b.Meta[MetaVolume] != deploy.VolumeKey(r.prod.ID, r.volID) {
		t.Fatalf("backup facts: %+v", b)
	}
	if b.SizeBytes != int64(len(r.sourceDB)) || b.StoredBytes == 0 || b.SHA256 == "" || b.KeyID == "" {
		t.Fatalf("sizes: %+v", b)
	}
	// The object decrypts back to the dump with only the destination and the key.
	dst, _, err := r.svc.OpenDestination(r.ctx, b.DestinationID)
	must(t, err)
	src, err := r.svc.Open(r.ctx, dst, b.ObjectKey)
	must(t, err)
	got, err := io.ReadAll(src)
	must(t, err)
	_ = src.Close()
	if !bytes.Equal(got, r.sourceDB) {
		t.Fatalf("round trip: %q", got)
	}
	if _, err := dst.Stat(r.ctx, b.ObjectKey+".json"); err != nil {
		t.Fatalf("manifest: %v", err)
	}
	// A second request while one is queued returns the queued one.
	q, created, err := r.svc.BackupNow(r.ctx, Request{EnvironmentID: r.prod.ID, ResourceID: r.dbID})
	must(t, err)
	q2, created2, err := r.svc.BackupNow(r.ctx, Request{EnvironmentID: r.prod.ID, ResourceID: r.dbID})
	must(t, err)
	if !created || created2 || q.ID != q2.ID {
		t.Fatalf("dedupe: %v %v %s %s", created, created2, q.ID, q2.ID)
	}
	// A missing dump tool fails with what/why/fix and leaves nothing behind.
	engines["postgres"].Dump += " #broken"
	defer func() { engines["postgres"].Dump = strings.TrimSuffix(engines["postgres"].Dump, " #broken") }()
	must(t, r.svc.Run(r.ctx, q))
	q, _ = r.st.GetBackup(r.ctx, q.ID)
	if q.State != store.BackupFailed || q.Error == nil || q.Error.Code != "missing_tools" || q.Error.Fix == "" || q.ObjectKey != "" {
		t.Fatalf("failed backup: %+v %+v", q, q.Error)
	}
}

// TestRestoreResume crashes the server in every step of a cross-environment
// restore and checks the resumed restore ends ready with exactly the source
// data in a new volume, the target's live data untouched, and no throwaway
// workload left behind.
func TestRestoreResume(t *testing.T) {
	r := newRig(t)
	b := r.backup()
	targetKey := deploy.VolumeKey(r.staging.ID, r.volID)
	for _, op := range []string{"", "exec:dump", "create", "apply", "exec:restore", "exec:facts", "delete"} {
		t.Run(firstOf(op, "no crash"), func(t *testing.T) {
			rs, err := r.svc.StartRestore(r.ctx, RestoreRequest{BackupID: b.ID, TargetEnvironmentID: r.staging.ID})
			must(t, err)
			if rs.TargetResourceID != r.dbID || rs.State != store.RestorePreparing {
				t.Fatalf("start: %+v", rs)
			}
			if op != "" {
				ctx, cancel := context.WithCancel(r.ctx)
				r.host.mu.Lock()
				r.host.crashAt, r.host.onCrash = op, cancel
				r.host.mu.Unlock()
				if err := r.svc.RunRestore(ctx, rs); err == nil {
					t.Fatalf("crash at %s: RunRestore returned nil", op)
				}
				cancel()
				if r.host.crashAt != "" {
					t.Fatalf("crash point %s never reached", op)
				}
				rs, err = r.st.GetRestore(r.ctx, rs.ID)
				must(t, err)
				if rs.Terminal() || rs.State == store.RestoreFailed || rs.State == store.RestoreReady {
					t.Fatalf("after crash at %s the restore is %s", op, rs.State)
				}
			}
			must(t, r.svc.RunRestore(r.ctx, rs))
			rs, err = r.st.GetRestore(r.ctx, rs.ID)
			must(t, err)
			if rs.State != store.RestoreReady || rs.Error != nil {
				t.Fatalf("resumed restore: %s %+v %+v", rs.State, rs.Error, rs.Steps)
			}
			for _, st := range rs.Steps {
				if st.State != store.StepDone {
					t.Fatalf("step %s is %s", st.Name, st.State)
				}
			}
			var w restoreWork
			must(t, json.Unmarshal(rs.Work, &w))
			r.host.mu.Lock()
			staged, live := r.host.vols[w.VolKey], r.host.vols[targetKey]
			r.host.mu.Unlock()
			if staged == nil || !bytes.Equal(staged.files["pgdata"], r.sourceDB) {
				t.Fatalf("staged volume holds %q", staged.files["pgdata"])
			}
			if string(live.files["pgdata"]) != "CREATE DATABASE other;\n" {
				t.Fatalf("live data changed: %q", live.files["pgdata"])
			}
			if l := r.leftovers(); len(l) > 0 {
				t.Fatalf("throwaway workloads left: %v", l)
			}
			pb, err := r.st.GetBackup(r.ctx, rs.PreRestoreBackupID)
			must(t, err)
			if pb.State != store.BackupSucceeded || pb.Trigger != TriggerPreRestore || pb.EnvironmentID != r.staging.ID {
				t.Fatalf("pre-restore backup: %+v", pb)
			}
			// One open restore per target.
			if _, err := r.svc.StartRestore(r.ctx, RestoreRequest{BackupID: b.ID, TargetEnvironmentID: r.staging.ID}); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("second restore: %v", err)
			}
			if op != "delete" {
				ab, err := r.svc.Abort(r.ctx, rs.ID)
				must(t, err)
				r.host.mu.Lock()
				_, still := r.host.vols[w.VolKey]
				r.host.mu.Unlock()
				if ab.State != store.RestoreAborted || still {
					t.Fatalf("abort: %s, staged volume kept=%v", ab.State, still)
				}
				return
			}
			// The last one is swapped in: wrong confirmation refused, then a staged changeset.
			if _, err := r.svc.Swap(r.ctx, rs.ID, "nope", "usr_test"); err == nil {
				t.Fatal("swap without the right confirmation")
			}
			sw, err := r.svc.Swap(r.ctx, rs.ID, "db", "usr_test")
			must(t, err)
			cs, err := r.st.GetChangeset(r.ctx, sw.ChangesetID)
			must(t, err)
			if sw.State != store.RestoreSwapped || len(cs.Patches) != 2 {
				t.Fatalf("swap: %s %+v", sw.State, cs.Patches)
			}
			var res domain.Resource
			for _, p := range cs.Patches {
				if p.ResourceID == r.dbID {
					must(t, json.Unmarshal(p.Value, &res))
				}
			}
			if len(res.Volumes) != 1 || res.Volumes[0].Volume != w.VolResID || res.Volumes[0].MountPath != "/var/lib/postgresql/data" {
				t.Fatalf("db patch: %+v", res.Volumes)
			}
		})
	}
}

func TestRestoreTestAndRefusals(t *testing.T) {
	r := newRig(t)
	b := r.backup()
	rs, err := r.svc.StartRestore(r.ctx, RestoreRequest{BackupID: b.ID, Purpose: PurposeTest})
	must(t, err)
	must(t, r.svc.RunRestore(r.ctx, rs))
	rs, _ = r.st.GetRestore(r.ctx, rs.ID)
	b, _ = r.st.GetBackup(r.ctx, b.ID)
	if rs.State != store.RestoreDone || b.RestoreTest == nil || b.RestoreTest.State != "passed" {
		t.Fatalf("restore test: %s %+v", rs.State, b.RestoreTest)
	}
	var w restoreWork
	_ = json.Unmarshal(rs.Work, &w)
	r.host.mu.Lock()
	_, kept := r.host.vols[w.VolKey]
	r.host.mu.Unlock()
	if kept || len(r.leftovers()) > 0 {
		t.Fatal("restore test left its scratch volume or workload")
	}
	// The throwaway workload runs as its resource (the backend keys user
	// namespace ranges on kild.resource): no new ID range, no image remap.
	r.host.mu.Lock()
	applied := slices.Clone(r.host.applied)
	r.host.mu.Unlock()
	if len(applied) == 0 {
		t.Fatal("no workload applied")
	}
	for _, l := range applied {
		if l[deploy.LabelResource] != r.dbID {
			t.Fatalf("throwaway workload labels %v: want %s=%s", l, deploy.LabelResource, r.dbID)
		}
	}

	// A test whose data does not match fails, is recorded on the backup, and cleans up.
	b.Meta["facts"] = "app,missing,postgres"
	must(t, r.st.UpdateBackup(r.ctx, b))
	rs, err = r.svc.StartRestore(r.ctx, RestoreRequest{BackupID: b.ID, Purpose: PurposeTest})
	must(t, err)
	must(t, r.svc.RunRestore(r.ctx, rs))
	b, _ = r.st.GetBackup(r.ctx, b.ID)
	if b.RestoreTest == nil || b.RestoreTest.State != "failed" || !strings.Contains(b.RestoreTest.Message, "missing") || len(r.leftovers()) > 0 {
		t.Fatalf("failed restore test: %+v", b.RestoreTest)
	}

	// Engine mismatch is refused up front with what/why/fix.
	head, _ := r.st.GetRevision(r.ctx, r.staging.ID, 0)
	doc := head.Document
	doc.Resources[r.dbID].Spec = json.RawMessage(`{"source":{"image":"mysql:8"}}`)
	_, err = r.st.AppendRevision(r.ctx, r.staging.ID, head.Number, doc, "switch engine")
	must(t, err)
	serving, _ := r.st.ServingDeployments(r.ctx, r.staging.ID)
	d := serving[r.dbID]
	snap := deploy.ReadSnapshot(d)
	snap.Image = "mysql:8"
	raw, _ := json.Marshal(snap)
	must(t, r.st.CreateDeployment(r.ctx, &domain.Deployment{EnvironmentID: r.staging.ID, ResourceID: r.dbID, Revision: 2, State: domain.DeployActive, Snapshot: raw}))
	_, err = r.svc.StartRestore(r.ctx, RestoreRequest{BackupID: b.ID, TargetEnvironmentID: r.staging.ID})
	var p *Problem
	if !errors.As(err, &p) || p.Code != "engine_mismatch" || p.Fix == "" {
		t.Fatalf("engine mismatch: %v", err)
	}
}

// A database template's own backup commands (the Postgres template dumps
// with pg_dump --format=custom) must be restored with its own restore
// command, not the engine's psql: psql refused the custom-format dump.
var (
	tplSpec    = `{"source":{"image":"postgres:17"},"backup":{"dump":["sh","-c","pg_dump -Fc app"],"restore":["sh","-c","pg_restore -d app"]}}`
	tplDump    = pgLocal + shellJoin([]string{"sh", "-c", "pg_dump -Fc app"})
	tplRestore = pgLocal + shellJoin([]string{"sh", "-c", "pg_restore -d app"})
)

func TestTemplateCommandsRoundTrip(t *testing.T) {
	r := newRig(t)
	for _, e := range []*domain.Environment{r.prod, r.staging} {
		head, _ := r.st.GetRevision(r.ctx, e.ID, 0)
		head.Document.Resources[r.dbID].Spec = json.RawMessage(tplSpec)
		_, err := r.st.AppendRevision(r.ctx, e.ID, head.Number, head.Document, "from the template")
		must(t, err)
	}
	b := r.backup()
	if b.Meta["restore"] != tplRestore {
		t.Fatalf("backup meta restore = %q, want the template's %q", b.Meta["restore"], tplRestore)
	}
	rs, err := r.svc.StartRestore(r.ctx, RestoreRequest{BackupID: b.ID, TargetEnvironmentID: r.staging.ID})
	must(t, err)
	must(t, r.svc.RunRestore(r.ctx, rs))
	rs, _ = r.st.GetRestore(r.ctx, rs.ID)
	if rs.State != store.RestoreReady {
		t.Fatalf("restore: %s %+v", rs.State, rs.Error)
	}
	var w restoreWork
	must(t, json.Unmarshal(rs.Work, &w))
	r.host.mu.Lock()
	staged := r.host.vols[w.VolKey]
	r.host.mu.Unlock()
	if staged == nil || !bytes.Equal(staged.files["pgdata"], r.sourceDB) {
		t.Fatalf("staged volume holds %q", staged.files["pgdata"])
	}
}

func TestArchiveRoundTrip(t *testing.T) {
	r := newRig(t)
	// The volume of a running postgres is refused: a file copy of a live database is corrupt.
	b, _, err := r.svc.BackupNow(r.ctx, Request{EnvironmentID: r.prod.ID, ResourceID: r.volID})
	must(t, err)
	must(t, r.svc.Run(r.ctx, b))
	b, _ = r.st.GetBackup(r.ctx, b.ID)
	if b.State != store.BackupFailed || b.Error.Code != "live_database_archive" {
		t.Fatalf("live database archive: %s %+v", b.State, b.Error)
	}
	// Once the service on it is not a database, the volume is archived
	// through its running workload and restored through a helper.
	for _, e := range []*domain.Environment{r.prod, r.staging} {
		head, _ := r.st.GetRevision(r.ctx, e.ID, 0)
		head.Document.Resources[r.dbID].Spec = json.RawMessage(`{"source":{"image":"nginx:1"}}`)
		_, err := r.st.AppendRevision(r.ctx, e.ID, head.Number, head.Document, "not a database")
		must(t, err)
		d := mustServing(t, r, e.ID)
		snap := deploy.ReadSnapshot(d)
		snap.Image = "nginx:1"
		raw, _ := json.Marshal(snap)
		must(t, r.st.CreateDeployment(r.ctx, &domain.Deployment{EnvironmentID: e.ID, ResourceID: r.dbID, Revision: 2, State: domain.DeployActive, Snapshot: raw}))
		r.host.mu.Lock()
		for _, w := range r.host.workloads {
			if w.labels[deploy.LabelDeployment] == d.ID {
				w.labels = map[string]string{deploy.LabelDeployment: mustServing(t, r, e.ID).ID}
			}
		}
		r.host.mu.Unlock()
	}
	b, _, err = r.svc.BackupNow(r.ctx, Request{EnvironmentID: r.prod.ID, ResourceID: r.volID})
	must(t, err)
	must(t, r.svc.Run(r.ctx, b))
	b, _ = r.st.GetBackup(r.ctx, b.ID)
	if b.State != store.BackupSucceeded || b.Method != "archive" || b.Meta["entries"] != "1" || b.Meta[MetaVolume] != deploy.VolumeKey(r.prod.ID, r.volID) {
		t.Fatalf("archive backup: %s %s %+v %+v", b.State, b.Method, b.Meta, b.Error)
	}
	rs, err := r.svc.StartRestore(r.ctx, RestoreRequest{BackupID: b.ID, TargetEnvironmentID: r.staging.ID})
	must(t, err)
	must(t, r.svc.RunRestore(r.ctx, rs))
	rs, _ = r.st.GetRestore(r.ctx, rs.ID)
	if rs.State != store.RestoreReady {
		t.Fatalf("archive restore: %s %+v", rs.State, rs.Error)
	}
	var w restoreWork
	_ = json.Unmarshal(rs.Work, &w)
	r.host.mu.Lock()
	got := r.host.vols[w.VolKey].files["pgdata"]
	r.host.mu.Unlock()
	if !bytes.Equal(got, r.sourceDB) {
		t.Fatalf("archive restored %q", got)
	}
	if len(r.leftovers()) > 0 {
		t.Fatal("helper workload left behind")
	}
}

func mustServing(t *testing.T, r *rig, envID string) *domain.Deployment {
	t.Helper()
	serving, err := r.st.ServingDeployments(r.ctx, envID)
	must(t, err)
	return serving[r.dbID]
}

// A restore that began before the target got another major version holds files
// the new one does not start with, however long ago it became ready.
func TestSwapAfterUpgrade(t *testing.T) {
	r := newRig(t)
	b := r.backup()
	up := func(state string, at time.Time) *store.Restore {
		return &store.Restore{ID: domain.NewID("rst"), Purpose: PurposeUpgrade, SourceEnvironmentID: r.staging.ID, SourceResourceID: r.dbID, TargetEnvironmentID: r.staging.ID, TargetResourceID: r.dbID,
			TargetResourceName: "db", State: state, Steps: []store.RestoreStep{{Name: "switch", State: store.StepDone, FinishedAt: &at}}}
	}
	must(t, r.st.Tx(r.ctx, func(tx store.Tx) error {
		return tx.CreateRestore(r.ctx, up(store.RestoreSwapped, time.Now().Add(-time.Minute)))
	}))
	rs, err := r.svc.StartRestore(r.ctx, RestoreRequest{BackupID: b.ID, TargetEnvironmentID: r.staging.ID})
	must(t, err)
	must(t, r.svc.RunRestore(r.ctx, rs))
	late, failed := up(store.RestoreSwapped, time.Now().Add(time.Second)), up(store.RestoreFailed, time.Now().Add(time.Second))
	must(t, r.st.Tx(r.ctx, func(tx store.Tx) error {
		return errors.Join(tx.CreateRestore(r.ctx, failed), tx.CreateRestore(r.ctx, late))
	}))
	var p *Problem
	if _, err := r.svc.Swap(r.ctx, rs.ID, "db", "usr_test"); !errors.As(err, &p) || p.Code != "upgraded_meanwhile" {
		t.Fatalf("it is swapped in all the same: %v", err)
	}
	late.State = store.RestoreFailed
	must(t, r.st.Tx(r.ctx, func(tx store.Tx) error { return tx.UpdateRestore(r.ctx, late) }))
	_, err = r.svc.Swap(r.ctx, rs.ID, "db", "usr_test")
	must(t, err)
}
