package pgupgrade

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/backup"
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

// A machine in memory: volumes with leases, containers, and Postgres clusters
// that are only data. Every script of this package has its effect on them, so
// what a crash leaves behind is what a real one would. Rows are written only by
// a running database into the volume it mounts, and each one is counted: at the
// end the database that serves has to hold all of them.

const secret = "hunter2-pw"

// cluster is a data directory.
type cluster struct {
	Major   int
	DBs     []string
	Rows    map[string]int64  // db.table
	Ext     map[string]string // in app
	Role    string            // the stored password of role app
	Conf    map[string]string
	Changes int64
	Reset   string // since when changes are counted
	Slots   []string
	Prep    []string
	Clean   bool // it was shut down
}

func (c *cluster) clone() *cluster {
	raw, _ := json.Marshal(c)
	out := &cluster{}
	_ = json.Unmarshal(raw, out)
	return out
}

func newCluster(major int) *cluster {
	return &cluster{Major: major, DBs: []string{"template1", "postgres", "app"}, Rows: map[string]int64{"app.users": 3, "app.orders": 5}, Ext: map[string]string{}, Role: "SCRAM-SHA-256$4096:" + secret, Conf: map[string]string{"work_mem": "8MB"}, Reset: "monday", Clean: true}
}

type fakeVolume struct {
	id       string
	data     map[string]*cluster // by directory
	old, neu *cluster
	dumps    map[string]*cluster
	holder   string
	gen      uint64
	size     uint64
}

type fakeImage struct {
	major       int
	libc, libcv string
	ext         map[string]string
	missing     []string // settings it does not have
	pgdata      string
	broken      bool // its deployment never gets healthy
}

type fakeWL struct {
	id, handle string
	image      string
	labels     map[string]string
	mounts     []*containerv1.Mount
	srv        *cluster // a private server, or the database
	db         bool
	dir        string // db: its data directory
}

type fakeMachine struct {
	t         *testing.T
	mu        sync.Mutex
	vols      map[string]*fakeVolume
	wls       map[string]*fakeWL
	images    map[string]*fakeImage
	free      uint64
	quota     bool
	resizable bool
	acked     int64         // rows people were told are written
	took      map[int]int64 // the same, by the version that took them
	ran       []string
	seen      bytes.Buffer // every command line and environment
	// hook runs before a script, unlocked. An error is a broken connection.
	hook func(name string, w *fakeWL) error
	// say makes a script fail: exit code and stderr.
	say       func(name, in string) (int32, string)
	restoring func(c *cluster) // what goes wrong while the new version is filled
	deleted   []string
	stuck     bool // no volume can be deleted
	reindexed bool
	roots     bool
}

var scriptNames = map[string]string{scriptLive: "live", scriptLiveFiles: "files", scriptBase: "base", scriptUnpack: "unpack", scriptCopy: "copy", scriptKeep: "keep", scriptStart: "start", scriptStop: "stop", scriptSQL: "sql",
	scriptGlobals: "globals", scriptDump: "dump", scriptDropOld: "dropold", scriptBundle: "bundle", scriptInit: "init", scriptConf: "conf", scriptRoles: "roles", scriptRestore: "restore", scriptUpgrade: "pg_upgrade",
	scriptExtensions: "extensions", scriptAnalyze: "analyze", scriptFinish: "finish", scriptProbe: "probe", scriptHas: "has"}

type containerSide struct {
	containerv1connect.UnimplementedContainerServiceHandler
	*fakeMachine
}
type volumeSide struct {
	volumev1connect.UnimplementedVolumeServiceHandler
	*fakeMachine
}

func (f containerSide) List(_ context.Context, req *connect.Request[containerv1.ListRequest]) (*connect.Response[containerv1.ListResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &containerv1.ListResponse{}
	for _, id := range slices.Sorted(maps.Keys(f.wls)) {
		w := f.wls[id]
		match := true
		for k, v := range req.Msg.Labels {
			match = match && w.labels[k] == v
		}
		if match {
			out.Workloads = append(out.Workloads, &containerv1.Workload{WorkloadId: w.id, Handle: w.handle, State: containerv1.WorkloadState_WORKLOAD_STATE_RUNNING, Spec: &containerv1.WorkloadSpec{Labels: w.labels, Mounts: w.mounts}})
		}
	}
	return connect.NewResponse(out), nil
}

func (f containerSide) Apply(_ context.Context, req *connect.Request[containerv1.ApplyRequest]) (*connect.Response[containerv1.ApplyResponse], error) {
	sp := req.Msg.Spec
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.images[sp.Image.Ref] == nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("no such image "+sp.Image.Ref))
	}
	w := &fakeWL{id: sp.WorkloadId, handle: "h-" + sp.WorkloadId, labels: sp.Labels, image: sp.Image.Ref, mounts: sp.Mounts}
	f.wls[w.id] = w
	return connect.NewResponse(&containerv1.ApplyResponse{Workload: &containerv1.Workload{WorkloadId: w.id, Handle: w.handle}}), nil
}

// Stop ends a container at once: List does not show it any more, as after Delete.
func (f containerSide) Stop(_ context.Context, req *connect.Request[containerv1.StopRequest]) (*connect.Response[containerv1.StopResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, w := range f.wls {
		if w.handle == req.Msg.Handle {
			f.end(id)
		}
	}
	return connect.NewResponse(&containerv1.StopResponse{}), nil
}

func (f *fakeMachine) end(id string) {
	w := f.wls[id]
	if w.db && w.srv != nil {
		w.srv.Clean = true
	}
	delete(f.wls, id)
	if !w.db {
		return // a helper keeps its volumes until they are let go of
	}
	for _, m := range w.mounts {
		if v := f.vols[m.VolumeId]; v != nil && v.holder == id {
			v.holder = ""
		}
	}
}

func (f containerSide) Delete(context.Context, *connect.Request[containerv1.DeleteRequest]) (*connect.Response[containerv1.DeleteResponse], error) {
	return connect.NewResponse(&containerv1.DeleteResponse{}), nil
}

func (f volumeSide) Create(_ context.Context, req *connect.Request[volumev1.CreateRequest]) (*connect.Response[volumev1.CreateResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := req.Msg.Spec.VolumeId
	if f.vols[id] == nil {
		f.vols[id] = &fakeVolume{id: id, data: map[string]*cluster{}, dumps: map[string]*cluster{}, size: req.Msg.Spec.SizeBytes}
	}
	return connect.NewResponse(&volumev1.CreateResponse{Volume: &volumev1.Volume{VolumeId: id}}), nil
}

func (f volumeSide) Delete(_ context.Context, req *connect.Request[volumev1.DeleteRequest]) (*connect.Response[volumev1.DeleteResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v := f.vols[req.Msg.VolumeId]
	if v == nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("no such volume"))
	}
	if v.holder != "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("attached to "+v.holder))
	}
	if f.stuck {
		return nil, connect.NewError(connect.CodeInternal, errors.New("device or resource busy"))
	}
	delete(f.vols, v.id)
	f.deleted = append(f.deleted, v.id)
	return connect.NewResponse(&volumev1.DeleteResponse{}), nil
}

func (f *fakeMachine) attach(vol, id string, take bool) (uint64, error) {
	v := f.vols[vol]
	if v == nil {
		return 0, connect.NewError(connect.CodeNotFound, errors.New("no volume "+vol))
	}
	if v.holder == id {
		return v.gen, nil
	}
	if v.holder != "" && !take {
		return 0, connect.NewError(connect.CodeFailedPrecondition, errors.New("attached to "+v.holder))
	}
	v.holder = id
	v.gen++
	return v.gen, nil
}

func (f volumeSide) Attach(_ context.Context, req *connect.Request[volumev1.AttachRequest]) (*connect.Response[volumev1.AttachResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, err := f.attach(req.Msg.VolumeId, req.Msg.WorkloadId, req.Msg.TakeOver)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&volumev1.AttachResponse{Lease: &volumev1.Lease{WorkloadId: req.Msg.WorkloadId, Generation: n}}), nil
}

func (f volumeSide) Detach(_ context.Context, req *connect.Request[volumev1.DetachRequest]) (*connect.Response[volumev1.DetachResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if v := f.vols[req.Msg.VolumeId]; v != nil && v.holder == req.Msg.WorkloadId {
		v.holder = ""
	}
	return connect.NewResponse(&volumev1.DetachResponse{}), nil
}

func (f volumeSide) Get(_ context.Context, req *connect.Request[volumev1.GetRequest]) (*connect.Response[volumev1.GetResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v := f.vols[req.Msg.VolumeId]
	if v == nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("no such volume"))
	}
	out := &volumev1.Volume{VolumeId: v.id, Generation: v.gen}
	if v.holder != "" {
		out.Lease = &volumev1.Lease{WorkloadId: v.holder, Generation: v.gen}
	}
	return connect.NewResponse(&volumev1.GetResponse{Volume: out}), nil
}

func (f volumeSide) Usage(context.Context, *connect.Request[volumev1.UsageRequest]) (*connect.Response[volumev1.UsageResponse], error) {
	return connect.NewResponse(&volumev1.UsageResponse{UsedBytes: 100 << 20, FreeBytes: f.free}), nil
}

func (f volumeSide) Resize(_ context.Context, req *connect.Request[volumev1.ResizeRequest]) (*connect.Response[volumev1.ResizeResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.vols[req.Msg.VolumeId].size = req.Msg.SizeBytes
	return connect.NewResponse(&volumev1.ResizeResponse{}), nil
}

func (f volumeSide) GetCapabilities(context.Context, *connect.Request[volumev1.GetCapabilitiesRequest]) (*connect.Response[volumev1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&volumev1.GetCapabilitiesResponse{Capabilities: &volumev1.Capabilities{Quota: f.quota, Resize: f.resizable}}), nil
}

// write is a client's INSERT: acknowledged only by a database that runs and can write.
func (f *fakeMachine) write() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, w := range f.wls {
		if w.db && w.srv != nil {
			w.srv.Rows["app.orders"]++
			w.srv.Changes++
			f.acked++
			if f.took == nil {
				f.took = map[int]int64{}
			}
			f.took[w.srv.Major]++
			return true
		}
	}
	return false
}

func (f *fakeMachine) serving() *cluster {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, w := range f.wls {
		if w.db {
			return w.srv
		}
	}
	return nil
}

func (f containerSide) Exec(_ context.Context, st *connect.BidiStream[containerv1.ExecRequest, containerv1.ExecResponse]) error {
	m, err := st.Receive()
	if err != nil {
		return err
	}
	start := m.GetStart()
	script, env := start.Command[2], start.Env
	name := scriptNames[script]
	f.mu.Lock()
	w := f.byHandle(start.Handle)
	f.ran = append(f.ran, name)
	_, _ = fmt.Fprintln(&f.seen, script, env)
	hook, say := f.hook, f.say
	f.mu.Unlock()
	if w == nil {
		return connect.NewError(connect.CodeNotFound, errors.New("no such container"))
	}
	if hook != nil {
		if err := hook(name, w); err != nil {
			return connect.NewError(connect.CodeUnavailable, err)
		}
	}
	var in bytes.Buffer
	for {
		m, err := st.Receive()
		if errors.Is(err, io.EOF) || err == nil && m.GetCloseStdin() {
			break
		}
		if err != nil {
			return err
		}
		in.Write(m.GetStdin())
	}
	end := func(code int32, out, stderr string) error {
		if out != "" {
			_ = st.Send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_Stdout{Stdout: []byte(out)}})
		}
		if stderr != "" {
			_ = st.Send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_Stderr{Stderr: []byte(stderr + "\n")}})
		}
		return st.Send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_ExitCode{ExitCode: code}})
	}
	if say != nil {
		if code, text := say(name, in.String()); code != 0 {
			return end(code, "", text)
		}
	}
	f.mu.Lock()
	if f.wls[w.id] != w { // removed meanwhile, which ends what runs in it
		f.mu.Unlock()
		return connect.NewError(connect.CodeUnavailable, errors.New("the container is gone"))
	}
	out, err := f.run(w, name, env, in.String())
	f.mu.Unlock()
	if err != nil {
		return end(1, "", err.Error())
	}
	return end(0, out, "")
}

func (f *fakeMachine) byHandle(h string) *fakeWL {
	for _, w := range f.wls {
		if w.handle == h {
			return w
		}
	}
	return nil
}

func (f *fakeMachine) mounted(w *fakeWL, path string) (*fakeVolume, bool) {
	for _, m := range w.mounts {
		if m.Path == path {
			return f.vols[m.VolumeId], m.ReadOnly
		}
	}
	return nil, false
}

func answer(rows ...[]string) string {
	var b strings.Builder
	for _, r := range rows {
		raw, _ := json.Marshal(r)
		b.Write(append(raw, '\n'))
	}
	return b.String()
}

// run is what each script does to the machine.
func (f *fakeMachine) run(w *fakeWL, name string, env map[string]string, in string) (string, error) {
	img := f.images[w.image]
	v, _ := f.mounted(w, newMount)
	switch name {
	case "live", "sql":
		if w.srv == nil {
			return "", errors.New("psql: error: connection to server failed")
		}
		return f.sql(w, img, env["KILD_DB"], in)
	case "files":
		return "libc " + img.libc + " " + img.libcv + "\nuid 999\n", nil
	case "base":
		raw, _ := json.Marshal(w.srv)
		return string(raw), nil
	case "unpack":
		v.old, v.neu, v.dumps = &cluster{}, nil, map[string]*cluster{}
		return "", json.Unmarshal([]byte(in), v.old)
	case "copy":
		live, ro := f.mounted(w, oldMount)
		if !ro {
			return "", errors.New("the live volume is not mounted read-only")
		}
		for _, x := range f.wls {
			for _, m := range x.mounts {
				if x.db && m.VolumeId == live.id {
					f.t.Errorf("the final copy runs next to the live database %s", x.id)
				}
			}
		}
		c := live.data[env["KILD_REL"]]
		if c == nil {
			return "", errors.New("there is no database in " + env["KILD_REL"])
		}
		v.old, v.neu, v.dumps = c.clone(), nil, map[string]*cluster{}
	case "keep":
		return strconv.Itoa(v.old.Major) + "\n", nil
	case "start":
		var c *cluster
		switch env["KILD_DIR"] {
		case workDir + "/old":
			c = v.old
		case workDir + "/new":
			c = v.neu
		default:
			c = newCluster(img.major)
		}
		if c.Major != img.major {
			return "", errors.New("postgres: FATAL:  database files are incompatible with server")
		}
		if env["KILD_HBA"] != "" {
			for n := range c.Conf {
				if slices.Contains(img.missing, n) {
					return "", errors.New(`postgres: FATAL:  unrecognized configuration parameter "` + n + `"`)
				}
			}
		}
		w.srv, c.Clean = c, false
	case "stop":
		w.srv.Clean, w.srv = true, nil
	case "globals":
		v.dumps["globals"] = w.srv.clone()
	case "dump":
		f.roots = env["KILD_ROOTS"] != ""
		v.dumps[env["KILD_N"]] = w.srv.clone()
		v.dumps[env["KILD_N"]].DBs = []string{env["KILD_DB"]}
	case "dropold":
		v.old = nil
	case "init":
		v.neu = &cluster{Major: img.major, DBs: []string{"template1", "postgres"}, Rows: map[string]int64{}, Ext: map[string]string{}, Conf: map[string]string{}, Reset: "today", Clean: true}
	case "roles":
		w.srv.Role = v.dumps["globals"].Role
	case "restore":
		if env["KILD_DROP"] != "" {
			w.srv.DBs = slices.DeleteFunc(w.srv.DBs, func(d string) bool { return d == env["KILD_DB"] })
		}
		if env["KILD_N"] == "" {
			break
		}
		d := v.dumps[env["KILD_N"]]
		if d == nil {
			return "", errors.New("pg_restore: error: no such dump")
		}
		if slices.Contains(w.srv.DBs, d.DBs[0]) {
			return "", errors.New("pg_restore: error: database exists")
		}
		w.srv.DBs = append(w.srv.DBs, d.DBs[0])
		for k, n := range d.Rows {
			if strings.HasPrefix(k, d.DBs[0]+".") {
				w.srv.Rows[k] = n
				w.srv.Changes += n
			}
		}
		if d.DBs[0] == "app" {
			maps.Copy(w.srv.Ext, d.Ext)
			if f.restoring != nil {
				f.restoring(w.srv)
			}
		}
	case "pg_upgrade":
		if !v.old.Clean {
			return "", errors.New("The source cluster was not shut down cleanly.")
		}
		c := v.old.clone()
		c.Major, c.Conf, c.Reset, c.Changes = img.major, map[string]string{}, "today", 0
		v.neu, v.old = c, nil // --link: the old one can't be used any more
		if f.restoring != nil {
			f.restoring(v.neu)
		}
	case "conf":
		for l := range strings.Lines(in) {
			if n, val, ok := strings.Cut(strings.TrimSpace(l), " = "); ok {
				v.neu.Conf[n] = strings.Trim(val, "'")
			}
		}
	case "finish":
		if !v.neu.Clean {
			return "", errors.New("the server did not shut down cleanly")
		}
		v.data[env["KILD_REL"]] = v.neu
		v.neu, v.old, v.dumps = nil, nil, map[string]*cluster{}
		return strconv.Itoa(v.data[env["KILD_REL"]].Major) + "\n", nil
	case "probe":
		return "pgdata " + img.pgdata + "\nlibc " + img.libc + " " + img.libcv + "\n", nil
	case "has", "extensions", "analyze", "bundle":
	default:
		return "", fmt.Errorf("the fake does not know this script: %.80s", in)
	}
	return "", nil
}

func (f *fakeMachine) sql(w *fakeWL, img *fakeImage, db, sql string) (string, error) {
	c := w.srv
	version := []string{"version", strconv.Itoa(c.Major * 10000), strconv.Itoa(c.Major) + ".1"}
	switch {
	case sql == liveCluster:
		rows := [][]string{version, {"super", "postgres", "postgres", "on"}, {"recovery", "false"}, {"icu", "153"},
			{"conf", "data_directory", f.dirOf(w), "default", ""}, {"conf", "data_checksums", "off", "default", ""}, {"conf", "wal_segment_size", "16777216", "default", ""}}
		for n, v := range c.Conf {
			rows = append(rows, []string{"conf", n, v, "configuration file", f.dirOf(w) + "/postgresql.auto.conf"})
		}
		for _, d := range append([]string{"template0"}, c.DBs...) {
			rows = append(rows, []string{"db", d, "UTF8", "en_US.utf8", "en_US.utf8", "c", "", strconv.FormatBool(d != "template0"), strconv.FormatBool(strings.HasPrefix(d, "template")), "-1", "8000000", d})
		}
		for _, s := range c.Slots {
			rows = append(rows, []string{"slot", s, "logical", "app", "true"})
		}
		for _, s := range c.Prep {
			rows = append(rows, []string{"prepared", s, "app"})
		}
		return answer(rows...), nil
	case sql == liveDatabase:
		rows := [][]string{{"type", "text", "users.name"}, {"textindex", "2", "1000000"}}
		if db == "app" {
			for n, v := range c.Ext {
				rows = append(rows, []string{"ext", n, v})
			}
		}
		return answer(rows...), nil
	case sql == probeSQL:
		rows := [][]string{version, {"path", "PKGLIBDIR", "/usr/lib/postgresql/lib"}, {"type", "text"}, {"icu", "153"}}
		for _, n := range []string{"work_mem", "shared_buffers", "old_snapshot_threshold", "data_directory", "data_checksums", "wal_segment_size"} {
			if !slices.Contains(img.missing, n) {
				rows = append(rows, []string{"setting", n})
			}
		}
		for n, v := range img.ext {
			rows = append(rows, []string{"ext", n, v})
		}
		return answer(rows...), nil
	case sql == clusterFacts:
		rows := [][]string{{"role", "app", "f t f f t " + c.Role}}
		for _, d := range c.DBs {
			rows = append(rows, []string{"database", d, "postgres UTF8"})
		}
		return answer(rows...), nil
	case sql == databaseFacts:
		rows := [][]string{{"schema", "public", "postgres UC"}}
		if db == "app" {
			for n := range c.Ext {
				rows = append(rows, []string{"extension", n, "public"})
			}
		}
		return answer(rows...), nil
	case strings.Contains(sql, "(''rows'', "):
		var rows [][]string
		for k, n := range c.Rows {
			if d, t, _ := strings.Cut(k, "."); d == db {
				rows = append(rows, []string{"rows", "public." + t, strconv.FormatInt(n, 10), strconv.FormatInt(n*7919, 10)})
			}
		}
		return answer(rows...), nil
	case sql == changesSQL:
		n := int64(0)
		if db == "app" {
			n = c.Changes
		}
		return answer([]string{"changes", db, strconv.FormatInt(n, 10), c.Reset}), nil
	case sql == confRows:
		var rows [][]string
		for n, v := range c.Conf {
			rows = append(rows, []string{"conf", workDir + "/old/postgresql.auto.conf", n, v})
		}
		return answer(rows...), nil
	case sql == publicSQL:
		return answer([]string{"public", "ALTER SCHEMA public OWNER TO postgres;"}), nil
	case strings.HasPrefix(sql, "SELECT json_build_array('db', datname)"):
		var rows [][]string
		for _, d := range c.DBs {
			rows = append(rows, []string{"db", d})
		}
		return answer(rows...), nil
	case strings.Contains(sql, collationSQL):
		f.reindexed = f.reindexed || strings.Contains(sql, reindexSQL)
		return "", nil
	case sql == "CHECKPOINT;", sql == loadLibraries, sql == extensionChecks, strings.HasPrefix(sql, "CREATE DATABASE kild_locale"), strings.Contains(sql, "FROM pg_config"):
		return "", nil
	}
	return "", fmt.Errorf("the fake does not know: %.80s", sql)
}

func (f *fakeMachine) dirOf(w *fakeWL) string {
	if w.db {
		return w.dir
	}
	return workDir + "/old"
}

const (
	mountPath = "/var/lib/postgresql/data"
	dataDir   = mountPath + "/pgdata"
)

type fakeComps struct {
	deploy.Components
	c containerv1connect.ContainerServiceClient
	v volumev1connect.VolumeServiceClient
}

func (f *fakeComps) Container(string) (containerv1connect.ContainerServiceClient, error) {
	return f.c, nil
}
func (f *fakeComps) Volume(string) (volumev1connect.VolumeServiceClient, error) { return f.v, nil }

// rig is a server with one running database.
type rig struct {
	t     *testing.T
	ctx   context.Context
	st    *sqlite.Store
	cfg   *config.Resolver
	bk    *backup.Service
	m     *Manager
	f     *fakeMachine
	env   *domain.Environment
	db    string
	vol   string
	dir   string
	dep   string // the first deployment
	host  Host
	comps *fakeComps
	said  []backup.Notice

	group    *Group
	flushed  int
	switches int
	last     Switch
	// between pausing a deployment and stopping its container
	stopping func() error
	// before a deployment starts
	starting func() error
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// newRig has a database whose PGDATA is dir ("": the image decides) on a volume mounted at mount.
func newRig(t *testing.T, from int, image string) *rig {
	t.Helper()
	return newRigAt(t, from, image, mountPath, dataDir)
}

func newRigAt(t *testing.T, from int, image, mount, dir0 string) *rig {
	t.Helper()
	f := &fakeMachine{t: t, vols: map[string]*fakeVolume{}, wls: map[string]*fakeWL{}, free: 1 << 40, images: map[string]*fakeImage{}}
	for v := 12; v <= 19; v++ {
		pgdata := mountPath
		if v >= 18 {
			pgdata = fmt.Sprintf("/var/lib/postgresql/%d/docker", v)
		}
		ext := map[string]string{"plpgsql": "1.0", "pg_trgm": "1.6"}
		f.images[fmt.Sprintf("postgres:%d", v)] = &fakeImage{major: v, libc: "glibc", libcv: "2.41", ext: ext, pgdata: pgdata}
		f.images[fmt.Sprintf("postgres:%d-bullseye", v)] = &fakeImage{major: v, libc: "glibc", libcv: "2.31", ext: ext, pgdata: pgdata}
		f.images[fmt.Sprintf("postgres:%d-alpine", v)] = &fakeImage{major: v, libc: "musl", libcv: "1.2.5", ext: ext, pgdata: pgdata}
		f.images[fmt.Sprintf("pgvector/pgvector:pg%d", v)] = &fakeImage{major: v, libc: "glibc", libcv: "2.41", ext: map[string]string{"plpgsql": "1.0", "vector": "0.8.1"}, pgdata: pgdata}
	}
	r := openRig(t, f, func(mux *http.ServeMux) {
		mux.Handle(containerv1connect.NewContainerServiceHandler(containerSide{fakeMachine: f}))
		mux.Handle(volumev1connect.NewVolumeServiceHandler(volumeSide{fakeMachine: f}))
	})
	r.project(image, mount, dir0)
	rel := ""
	if dir0 != "" {
		rel, _, _, _ = where(dir0, mount, "", "")
	} else {
		var err error
		rel, _, _, err = where(f.images[image].pgdata, mount, "", "")
		must(t, err)
	}
	f.vols[r.key(r.vol)] = &fakeVolume{id: r.key(r.vol), data: map[string]*cluster{rel: newCluster(from)}, dumps: map[string]*cluster{}}
	f.acked = f.vols[r.key(r.vol)].data[rel].Rows["app.orders"]
	must(t, r.host.Start(r.ctx, r.env.ID, r.db, r.dep))
	return r
}

// openRig is a server with a store, and the components mounts serves.
func openRig(t *testing.T, f *fakeMachine, mounts func(*http.ServeMux)) *rig {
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
	r := &rig{t: t, ctx: ctx, st: st, cfg: config.NewResolver(st.ConfigStore(), nil), f: f, db: domain.NewID(domain.PrefixResource), vol: domain.NewID(domain.PrefixResource), dir: dir}
	mux := http.NewServeMux()
	mounts(mux)
	srv := httptest.NewUnstartedServer(mux)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	t.Cleanup(srv.CloseClientConnections)
	r.comps = &fakeComps{c: containerv1connect.NewContainerServiceClient(srv.Client(), srv.URL), v: volumev1connect.NewVolumeServiceClient(srv.Client(), srv.URL)}
	r.bk = backup.New(backup.Options{Store: st, Config: r.cfg, DataDir: dir, Components: r.comps})
	r.host = fakeServer{r}
	return r
}

// project makes the database and its first deployment, which does not run yet.
func (r *rig) project(image, mount, dir string) {
	t, ctx, st := r.t, r.ctx, r.st
	t.Helper()
	ws := &domain.Workspace{Name: "Team"}
	must(t, st.CreateWorkspace(ctx, ws, ""))
	proj := &domain.Project{WorkspaceID: ws.ID, Name: "shop", Icon: domain.Icon{Kind: domain.IconEmoji, Value: "🛒"}}
	must(t, st.CreateProject(ctx, proj))
	doc := domain.NewDocument()
	doc.Resources[r.vol] = &domain.Resource{Kind: domain.KindVolume, Name: "pgdata", Icon: domain.Icon{Kind: domain.IconLucide, Value: "hard-drive"}}
	doc.Resources[r.db] = &domain.Resource{Kind: domain.KindDatabase, Name: "db", Icon: domain.Icon{Kind: domain.IconLucide, Value: "database"},
		Volumes: []domain.VolumeAttachment{{Volume: r.vol, MountPath: mount}}, Spec: json.RawMessage(`{"source":{"image":"` + image + `"}}`)}
	if dir != "" {
		doc.Resources[r.db].Variables = map[string]domain.Variable{"PGDATA": {Value: dir}}
	}
	r.env = &domain.Environment{ProjectID: proj.ID, Name: "production"}
	must(t, st.CreateEnvironment(ctx, r.env, doc))
	r.restart()
	must(t, st.Tx(ctx, func(tx store.Tx) error {
		d, err := r.deployment(tx, doc, 1)
		if err == nil {
			r.dep = d.ID
		}
		return err
	}))
}

func (r *rig) key(vol string) string { return deploy.VolumeKey(r.env.ID, vol) }

// restart is Kild starting again: everything it had in memory is gone.
func (r *rig) restart() {
	r.m = New(Options{Store: r.st, Config: r.cfg, Backups: r.bk, Host: r.host,
		Notify: func(_ context.Context, n backup.Notice) { r.said = append(r.said, n) },
		Flush:  func(context.Context, string, string, time.Time) { r.flushed++ },
		Group:  func(context.Context, string, string) (*Group, error) { return r.group, nil }})
}

func (r *rig) set(key string, v any) {
	r.t.Helper()
	must(r.t, r.cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, ""))
}

func (r *rig) doc() *domain.Document {
	r.t.Helper()
	rev, err := r.st.GetRevision(r.ctx, r.env.ID, 0)
	must(r.t, err)
	return rev.Document
}

func (r *rig) deployment(tx store.Tx, doc *domain.Document, rev int64) (*domain.Deployment, error) {
	res := doc.Resources[r.db]
	var spec struct{ Source struct{ Image string } }
	_ = json.Unmarshal(res.Spec, &spec)
	snap := deploy.Snapshot{Resource: res, Image: spec.Source.Image, Bindings: map[string]string{"c": "c1", "v": "v1"}, Env: map[string]string{"POSTGRES_PASSWORD": secret, "PGDATA": res.Variables["PGDATA"].Value}}
	if snap.Env["PGDATA"] == "" {
		delete(snap.Env, "PGDATA")
	}
	for _, v := range res.Volumes {
		snap.Volumes = append(snap.Volumes, deploy.Mount{VolumeID: v.Volume, MountPath: v.MountPath})
	}
	raw, _ := json.Marshal(snap)
	d := &domain.Deployment{EnvironmentID: r.env.ID, ResourceID: r.db, Revision: rev, State: domain.DeployQueued, Snapshot: raw}
	return d, tx.CreateDeployment(r.ctx, d)
}

// fakeServer is the deploy engine and the project, as core/api gives them to a Manager.
type fakeServer struct{ r *rig }

func (h fakeServer) move(ctx context.Context, d *domain.Deployment, to domain.DeploymentState) error {
	return h.r.st.Tx(ctx, func(tx store.Tx) error { return h.moveTx(ctx, tx, d, to) })
}

func (h fakeServer) moveTx(ctx context.Context, tx store.Tx, d *domain.Deployment, to domain.DeploymentState) error {
	_, err := tx.TransitionDeployment(ctx, d.ID, d.State, to, "", "")
	d.State = to
	return err
}

func (h fakeServer) list(ctx context.Context) []*domain.Deployment {
	ds, err := h.r.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: h.r.env.ID, ResourceID: h.r.db, Unfinished: true}, store.Page{Limit: 100})
	must(h.r.t, err)
	return ds.Items
}

func (h fakeServer) kill(depID string) {
	h.r.f.mu.Lock()
	defer h.r.f.mu.Unlock()
	if h.r.f.wls["w-"+depID] != nil {
		h.r.f.end("w-" + depID)
	}
}

func (h fakeServer) Stop(ctx context.Context, _, _ string) error {
	for _, d := range h.list(ctx) {
		switch d.State {
		case domain.DeployPaused:
			return nil
		case domain.DeployActive:
			if err := h.move(ctx, d, domain.DeployPaused); err != nil {
				return err
			}
			if h.r.stopping != nil {
				if err := h.r.stopping(); err != nil {
					return err
				}
			}
			h.kill(d.ID)
			return nil
		}
	}
	return errors.New("nothing runs")
}

// crash ends a deployment as a container that exits does.
func (h fakeServer) crash(depID string) {
	h.kill(depID)
	d, err := h.r.st.GetDeployment(h.r.ctx, depID)
	must(h.r.t, err)
	must(h.r.t, h.move(h.r.ctx, d, domain.DeployCrashed))
}

func (h fakeServer) Start(ctx context.Context, _, _, depID string) error {
	r := h.r
	if r.starting != nil {
		if err := r.starting(); err != nil {
			return err
		}
	}
	ds := h.list(ctx)
	if depID == "" {
		for _, d := range ds {
			if d.State == domain.DeployPaused || d.State == domain.DeployActive {
				depID = d.ID
			}
		}
	}
	d, err := r.st.GetDeployment(ctx, depID)
	if err != nil {
		return err
	}
	if d.State == domain.DeployActive {
		return nil
	}
	if d.State.Terminal() {
		return fmt.Errorf("%w: %s", ErrNotStarted, d.State)
	}
	for _, o := range ds { // as in core/deploy: a new deployment of a paused service takes its place first
		if o.ID != d.ID && o.State == domain.DeployPaused {
			must(r.t, h.move(ctx, o, domain.DeployDraining))
			must(r.t, h.move(ctx, o, domain.DeployRemoved))
		}
	}
	if d.State == domain.DeployQueued {
		must(r.t, h.move(ctx, d, domain.DeployBuilding))
		must(r.t, h.move(ctx, d, domain.DeployDeploying))
	}
	snap := deploy.ReadSnapshot(d)
	r.f.mu.Lock()
	id, key := "w-"+d.ID, r.key(snap.Volumes[0].VolumeID)
	img := r.f.images[snap.Image]
	_, err = r.f.attach(key, id, true)
	var c *cluster
	dir := snap.Env["PGDATA"]
	if dir == "" && img != nil {
		dir = img.pgdata
	}
	if rel, _, _, werr := where(dir, snap.Volumes[0].MountPath, "", ""); err == nil && werr == nil { // else: an empty database in the container's own files
		c = r.f.vols[key].data[rel]
	}
	ok := err == nil && img != nil && !img.broken && c != nil && c.Major == img.major
	if ok {
		r.f.wls[id] = &fakeWL{id: id, handle: "h-" + id, image: snap.Image, db: true, dir: dir, srv: c, labels: map[string]string{deploy.LabelDeployment: d.ID}, mounts: []*containerv1.Mount{{VolumeId: key, Path: snap.Volumes[0].MountPath}}}
	} else if v := r.f.vols[key]; v != nil && v.holder == id {
		v.holder = ""
	}
	r.f.mu.Unlock()
	if !ok {
		must(r.t, h.move(ctx, d, domain.DeployFailed))
		return fmt.Errorf("%w: %s", ErrNotStarted, "it does not get healthy")
	}
	return h.move(ctx, d, domain.DeployActive)
}

func (h fakeServer) Switch(ctx context.Context, sw Switch, onTx func(store.Tx, int64, string) error) error {
	r := h.r
	err := r.st.Tx(ctx, func(tx store.Tx) error {
		head, err := tx.GetRevision(ctx, r.env.ID, 0)
		if err != nil {
			return err
		}
		doc := head.Document.Clone()
		res := doc.Resources[r.db]
		if res == nil || !strings.Contains(string(res.Spec), `"`+sw.FromImage+`"`) || res.Volumes[0].Volume != sw.FromVolume {
			return ErrChanged
		}
		if sw.Suffix != "" {
			v := *doc.Resources[sw.FromVolume]
			v.Name += " (" + sw.Suffix + ", " + sw.ToVolume + ")" // the real names: TestSwitchNamesTheVolume in core/api
			doc.Resources[sw.ToVolume] = &v
		} else if doc.Resources[sw.ToVolume] == nil {
			return ErrChanged
		}
		res.Volumes[0].Volume = sw.ToVolume
		if sw.SetPGData != "" {
			res.Variables = map[string]domain.Variable{"PGDATA": {Value: sw.SetPGData}}
		} else if sw.UnsetPGData != "" {
			res.Variables = nil
		}
		res.Spec = json.RawMessage(`{"source":{"image":"` + sw.ToImage + `"}}`)
		rev, err := tx.AppendRevision(ctx, r.env.ID, head.Number, doc, sw.Message)
		if err != nil {
			return err
		}
		d, err := r.deployment(tx, doc, rev.Number)
		if err != nil {
			return err
		}
		return onTx(tx, rev.Number, d.ID)
	})
	if err == nil {
		r.last = sw
		r.switches++
	}
	return err
}

func (h fakeServer) DropVolume(ctx context.Context, _, vol string) error {
	return h.r.st.Tx(ctx, func(tx store.Tx) error {
		head, err := tx.GetRevision(ctx, h.r.env.ID, 0)
		if err != nil {
			return err
		}
		doc := head.Document.Clone()
		if doc.Resources[h.r.db].Volumes[0].Volume == vol {
			return ErrInUse
		}
		delete(doc.Resources, vol)
		_, err = tx.AppendRevision(ctx, h.r.env.ID, head.Number, doc, "drop")
		return err
	})
}

func (h fakeServer) ImagesFor(ext string, major int) []string {
	if ext == "vector" {
		return []string{fmt.Sprintf("pgvector/pgvector:pg%d", major)}
	}
	return nil
}

// ---- what tests do ----

func (r *rig) act(action string, more ...func(*Request)) (*store.Restore, error) {
	q := Request{EnvironmentID: r.env.ID, ResourceID: r.db, Action: action, By: "usr_test"}
	for _, f := range more {
		f(&q)
	}
	return r.m.Act(r.ctx, q)
}

func image(s string) func(*Request)  { return func(q *Request) { q.Image = s } }
func method(s string) func(*Request) { return func(q *Request) { q.Method = s } }
func sure(q *Request)                { q.Confirm = "db" }

// finish runs a record's job until it is over, as the job runner would.
func (r *rig) finish(id string) *store.Restore {
	r.t.Helper()
	for range 40 {
		err := r.m.RunUpgrade(r.ctx, id)
		x := r.get(id)
		if !open(x) {
			return x
		}
		if errors.Is(err, errCrash) {
			r.restart()
		} else if err != nil {
			r.t.Logf("again after: %v", err)
		}
	}
	r.t.Fatalf("%s never ends: %+v\n%s", id, r.get(id), r.log(id))
	return nil
}

func (r *rig) get(id string) *store.Restore {
	r.t.Helper()
	x, err := r.st.GetRestore(r.ctx, id)
	must(r.t, err)
	return x
}

func (r *rig) log(id string) string {
	var b bytes.Buffer
	_ = r.bk.StreamLog(r.ctx, id, false, func() bool { return false }, &b)
	return b.String()
}

func (r *rig) state() *State {
	r.t.Helper()
	s, err := r.m.State(r.ctx, r.env.ID, r.db, true)
	must(r.t, err)
	return s
}

// rehearsed does a rehearsal that has to work.
func (r *rig) rehearsed(img string, more ...func(*Request)) *store.Restore {
	r.t.Helper()
	x, err := r.act(ActRehearse, append(more, image(img))...)
	must(r.t, err)
	if x = r.finish(x.ID); x.State != store.RestoreDone {
		r.t.Fatalf("the rehearsal: %s %+v\n%s", x.State, x.Error, r.log(x.ID))
	}
	return x
}

func (r *rig) started() *store.Restore {
	r.t.Helper()
	x, err := r.act(ActRun, sure)
	must(r.t, err)
	return x
}

func (r *rig) upgraded(img string, more ...func(*Request)) *store.Restore {
	r.t.Helper()
	r.rehearsed(img, more...)
	x := r.finish(r.started().ID)
	if x.State != store.RestoreSwapped {
		r.t.Fatalf("the upgrade: %s %+v\n%s", x.State, x.Error, r.log(x.ID))
	}
	return x
}

// whole checks what always has to hold: one database runs, of that version,
// with every row anybody was told is written, and no helper is left.
func (r *rig) whole(major int) {
	r.t.Helper()
	c := r.f.serving()
	if c == nil {
		r.t.Fatal("no database runs")
	}
	if c.Major != major {
		r.t.Fatalf("Postgres %d serves, not %d", c.Major, major)
	}
	if c.Rows["app.orders"] != r.f.acked || c.Rows["app.users"] != 3 {
		r.t.Fatalf("%d orders and %d users are left, of %d and 3", c.Rows["app.orders"], c.Rows["app.users"], r.f.acked)
	}
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	if len(r.f.wls) != 1 {
		r.t.Fatalf("containers are left: %v", slices.Collect(maps.Keys(r.f.wls)))
	}
	if n := len(slices.DeleteFunc(fakeServer{r}.list(r.ctx), func(d *domain.Deployment) bool { return d.State != domain.DeployActive })); n != 1 {
		r.t.Fatalf("%d deployments are active", n)
	}
}

func problemCode(err error) string {
	var p *backup.Problem
	if errors.As(err, &p) {
		return p.Code
	}
	return fmt.Sprint(err)
}
