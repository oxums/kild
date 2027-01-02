package coding

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/sandbox"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	"github.com/lu2000luk/kild/gen/kild/source/v1/sourcev1connect"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
)

// ---- a scripted sandbox backend ----

// fakeBoxes plays the sandbox manager: commands are answered from a few
// rules (the checkout, devcontainer.json, exit codes by substring).
type fakeBoxes struct {
	mu        sync.Mutex
	n         int
	boxes     map[string]*sandbox.Sandbox
	creates   []sandbox.SandboxCreate
	execs     []sandbox.SandboxExec
	deleted   []string
	keepAlive int
	attached  []string
	badImage  string // a sandbox on this image does not start
	createErr func(req sandbox.SandboxCreate) error
	failStart string // a started sandbox fails with this message
	resumeErr error
	noPause   bool              // what runs cannot be saved, as with a GPU
	files     map[string]string // cat: path → content
	cloned    bool              // the volume holds a checkout
	exit      map[string]int32  // a command containing the key exits with the code
	keyOut    string            // the prebuild key script's output
	procNet   string
	listening []sandbox.ListeningPort
	gate      map[string]chan struct{} // a command containing the key waits for the channel
	origin    string                   // git config --get remote.origin.url
}

func newFakeBoxes() *fakeBoxes {
	return &fakeBoxes{boxes: map[string]*sandbox.Sandbox{}, files: map[string]string{}, exit: map[string]int32{}, gate: map[string]chan struct{}{},
		keyOut: "go.sum 1111\ncommit abc123\n", origin: "https://github.com/acme/web.git\n"}
}

func notFound(id string) error {
	return &Problem{Status: 404, Code: "not_found", Title: "No such sandbox", Detail: id}
}

func (f *fakeBoxes) Create(_ context.Context, _ sandbox.Env, _ string, req sandbox.SandboxCreate, _ bool) (*sandbox.Sandbox, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates = append(f.creates, req)
	if f.createErr != nil {
		if err := f.createErr(req); err != nil {
			return nil, err
		}
	}
	img := req.Image
	if req.Snapshot != "" {
		img = "image-of-" + req.Snapshot
	}
	sb := &sandbox.Sandbox{ID: req.ID, Image: img, State: sandbox.StateRunning, CanCheckpoint: !f.noPause, Metadata: req.Metadata, FromSnapshot: req.Snapshot,
		Timer: &sandbox.Timer{State: sandbox.TimerTicking}, TimeoutAt: time.Now().Add(time.Hour)}
	if f.failStart != "" {
		sb.State, sb.Message = sandbox.StateFailed, f.failStart
	}
	if f.badImage != "" && img == f.badImage {
		sb.State, sb.Message = sandbox.StateFailed, "pull "+img+": not found"
	}
	f.boxes[sb.ID] = sb
	cp := *sb
	return &cp, nil
}

func (f *fakeBoxes) Get(_ context.Context, id string) (*sandbox.Sandbox, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sb := f.boxes[id]
	if sb == nil {
		return nil, notFound(id)
	}
	cp := *sb
	cp.Ports = append([]sandbox.SandboxPort(nil), sb.Ports...)
	if sb.Timer != nil {
		t := *sb.Timer
		cp.Timer = &t
	}
	return &cp, nil
}

func (f *fakeBoxes) set(id string, fn func(sb *sandbox.Sandbox)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f.boxes[id])
}

func (f *fakeBoxes) Pause(_ context.Context, id string) (*sandbox.Sandbox, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sb := f.boxes[id]
	if sb == nil {
		return nil, notFound(id)
	}
	if f.noPause {
		return nil, &Problem{Status: 409, Code: "unsupported", Title: "It cannot pause"}
	}
	sb.State = sandbox.StatePaused
	return sb, nil
}

func (f *fakeBoxes) Resume(_ context.Context, id string, _ int) (*sandbox.Sandbox, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sb := f.boxes[id]
	if sb == nil {
		return nil, notFound(id)
	}
	if f.resumeErr != nil {
		return nil, f.resumeErr
	}
	sb.State = sandbox.StateRunning
	return sb, nil
}

func (f *fakeBoxes) Delete(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.boxes[id] == nil {
		return notFound(id)
	}
	delete(f.boxes, id)
	f.deleted = append(f.deleted, id)
	return nil
}

func (f *fakeBoxes) Run(ctx context.Context, id string, req sandbox.SandboxExec) (*sandbox.SandboxExecResult, error) {
	f.mu.Lock()
	f.execs = append(f.execs, req)
	sb := f.boxes[id]
	if sb == nil || sb.State != sandbox.StateRunning {
		f.mu.Unlock()
		return nil, &Problem{Status: 409, Code: "not_running", Title: "Not running", Detail: id}
	}
	script := req.Env["KILD_SCRIPT"]
	all := script + " " + strings.Join(req.Args, " ")
	var wait chan struct{}
	for k, ch := range f.gate {
		if strings.Contains(all, k) {
			wait = ch
		}
	}
	f.mu.Unlock()
	if wait != nil {
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ok := func(out string) (*sandbox.SandboxExecResult, error) {
		return &sandbox.SandboxExecResult{Stdout: out}, nil
	}
	if len(req.Args) > 0 && req.Args[0] == "git" && slices.Contains(req.Args, "remote.origin.url") {
		if f.origin == "" {
			return &sandbox.SandboxExecResult{ExitCode: 1}, nil
		}
		return ok(f.origin)
	}
	if len(req.Args) >= 2 && req.Args[0] == "cat" {
		if req.Args[1] == "--" {
			if c, found := f.files[req.Args[2]]; found {
				return ok(c)
			}
			return &sandbox.SandboxExecResult{ExitCode: 1, Stderr: "cat: " + req.Args[2] + ": No such file or directory"}, nil
		}
		return ok(f.procNet)
	}
	for k, code := range f.exit {
		if strings.Contains(all, k) {
			return &sandbox.SandboxExecResult{ExitCode: code, Stderr: k + ": boom"}, nil
		}
	}
	switch {
	case strings.Contains(script, "echo present"):
		if f.cloned {
			return ok("present\n")
		}
	case strings.Contains(script, "for p in"):
		for _, p := range ConfigPaths {
			if _, found := f.files[req.Env["KILD_FOLDER"]+"/"+p]; found {
				return ok(p + "\n")
			}
		}
	case strings.Contains(script, " clone "):
		f.cloned = true
	case strings.Contains(script, "sha256sum"):
		return ok(f.keyOut)
	}
	return ok("")
}

func (f *fakeBoxes) Attach(id string) func() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attached = append(f.attached, id)
	return func() {}
}

func (f *fakeBoxes) KeepAlive(_ context.Context, id string) (*sandbox.Sandbox, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keepAlive++
	return f.boxes[id], nil
}

func (f *fakeBoxes) Expose(_ context.Context, id, _ string, req sandbox.PortExpose) (*sandbox.SandboxPort, *sandbox.SandboxPortList, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sb := f.boxes[id]
	if sb == nil {
		return nil, nil, notFound(id)
	}
	if req.Public == nil || *req.Public {
		return nil, nil, errors.New("dev box ports must be private")
	}
	p := sandbox.SandboxPort{Port: req.Port, URL: fmt.Sprintf("https://p%d-%s.example", req.Port, id), State: sandbox.PortReady}
	sb.Ports = append(sb.Ports, p)
	return &p, nil, nil
}

func (f *fakeBoxes) Ports(_ context.Context, id string) (*sandbox.SandboxPortList, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.boxes[id] == nil {
		return nil, notFound(id)
	}
	return &sandbox.SandboxPortList{Items: f.boxes[id].Ports, AccessToken: "tok"}, nil
}

func (f *fakeBoxes) Listening(context.Context, string) ([]sandbox.ListeningPort, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listening, nil
}

func (f *fakeBoxes) TakeSnapshot(_ context.Context, id, _, _ string) (*sandbox.SandboxSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	return &sandbox.SandboxSnapshot{ID: fmt.Sprintf("sbsnap_%d", f.n), SandboxID: id}, nil
}

func (f *fakeBoxes) DeleteSnapshot(context.Context, string) error { return nil }

func (f *fakeBoxes) live() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.boxes)
}

// scripts are the shell scripts the dev box ran, in order.
func (f *fakeBoxes) scripts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, e := range f.execs {
		out = append(out, e.Env["KILD_SCRIPT"]+" "+strings.Join(e.Args[min(len(e.Args), 4):], " "))
	}
	return out
}

func (f *fakeBoxes) ran(sub string) bool {
	for _, s := range f.scripts() {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// ---- a volume driver that keeps names only ----

type fakeVol struct {
	volumev1connect.VolumeServiceClient
	mu     sync.Mutex
	vols   map[string]*volumev1.Lease // nil: not attached
	snaps  map[string]string
	gen    uint64
	noSnap bool
	sizes  map[string]uint64
}

func (v *fakeVol) Resize(_ context.Context, r *connect.Request[volumev1.ResizeRequest]) (*connect.Response[volumev1.ResizeResponse], error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sizes[r.Msg.VolumeId] = r.Msg.SizeBytes
	return connect.NewResponse(&volumev1.ResizeResponse{}), nil
}

func newFakeVol() *fakeVol {
	return &fakeVol{vols: map[string]*volumev1.Lease{}, snaps: map[string]string{}, sizes: map[string]uint64{}}
}

func (v *fakeVol) has(id string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	_, ok := v.vols[id]
	return ok
}

func (v *fakeVol) Create(_ context.Context, r *connect.Request[volumev1.CreateRequest]) (*connect.Response[volumev1.CreateResponse], error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, ok := v.vols[r.Msg.Spec.VolumeId]; !ok {
		v.vols[r.Msg.Spec.VolumeId] = nil
	}
	v.sizes[r.Msg.Spec.VolumeId] = r.Msg.Spec.SizeBytes
	return connect.NewResponse(&volumev1.CreateResponse{}), nil
}

func (v *fakeVol) Attach(_ context.Context, r *connect.Request[volumev1.AttachRequest]) (*connect.Response[volumev1.AttachResponse], error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, ok := v.vols[r.Msg.VolumeId]; !ok {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("no volume "+r.Msg.VolumeId))
	}
	v.gen++
	v.vols[r.Msg.VolumeId] = &volumev1.Lease{WorkloadId: r.Msg.WorkloadId, Generation: v.gen}
	return connect.NewResponse(&volumev1.AttachResponse{Lease: v.vols[r.Msg.VolumeId]}), nil
}

func (v *fakeVol) Get(_ context.Context, r *connect.Request[volumev1.GetRequest]) (*connect.Response[volumev1.GetResponse], error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	l, ok := v.vols[r.Msg.VolumeId]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("no volume "+r.Msg.VolumeId))
	}
	return connect.NewResponse(&volumev1.GetResponse{Volume: &volumev1.Volume{VolumeId: r.Msg.VolumeId, Lease: l}}), nil
}

// Detach and Delete behave like the real drivers: only the workload that holds
// a volume detaches it, and an attached volume is not deleted.
func (v *fakeVol) Detach(_ context.Context, r *connect.Request[volumev1.DetachRequest]) (*connect.Response[volumev1.DetachResponse], error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if l := v.vols[r.Msg.VolumeId]; l != nil && l.WorkloadId == r.Msg.WorkloadId {
		v.vols[r.Msg.VolumeId] = nil
	}
	return connect.NewResponse(&volumev1.DetachResponse{}), nil
}

func (v *fakeVol) Delete(_ context.Context, r *connect.Request[volumev1.DeleteRequest]) (*connect.Response[volumev1.DeleteResponse], error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if l := v.vols[r.Msg.VolumeId]; l != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("volume %s is attached to workload %s: stop and detach it first", r.Msg.VolumeId, l.WorkloadId))
	}
	delete(v.vols, r.Msg.VolumeId)
	return connect.NewResponse(&volumev1.DeleteResponse{}), nil
}

func (v *fakeVol) GetCapabilities(context.Context, *connect.Request[volumev1.GetCapabilitiesRequest]) (*connect.Response[volumev1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&volumev1.GetCapabilitiesResponse{Capabilities: &volumev1.Capabilities{Snapshots: !v.noSnap}}), nil
}

func (v *fakeVol) Snapshot(_ context.Context, r *connect.Request[volumev1.SnapshotRequest]) (*connect.Response[volumev1.SnapshotResponse], error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.snaps[r.Msg.SnapshotId] = r.Msg.VolumeId
	return connect.NewResponse(&volumev1.SnapshotResponse{SnapshotId: r.Msg.SnapshotId}), nil
}

func (v *fakeVol) Clone(_ context.Context, r *connect.Request[volumev1.CloneRequest]) (*connect.Response[volumev1.CloneResponse], error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, ok := v.snaps[r.Msg.SnapshotId]; !ok {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("no snapshot "+r.Msg.SnapshotId))
	}
	if _, ok := v.vols[r.Msg.Spec.VolumeId]; !ok {
		v.vols[r.Msg.Spec.VolumeId] = nil
	}
	return connect.NewResponse(&volumev1.CloneResponse{}), nil
}

func (v *fakeVol) DeleteSnapshot(_ context.Context, r *connect.Request[volumev1.DeleteSnapshotRequest]) (*connect.Response[volumev1.DeleteSnapshotResponse], error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.snaps, r.Msg.SnapshotId)
	return connect.NewResponse(&volumev1.DeleteSnapshotResponse{}), nil
}

// ---- a source provider ----

const testPassword = "ghs_SECRETtoken"

type fakeSource struct {
	sourcev1connect.SourceServiceClient
}

func (fakeSource) IssueCloneCredentials(context.Context, *connect.Request[sourcev1.IssueCloneCredentialsRequest]) (*connect.Response[sourcev1.IssueCloneCredentialsResponse], error) {
	return connect.NewResponse(&sourcev1.IssueCloneCredentialsResponse{CloneUrl: "https://github.com/acme/web.git", Username: "x-access-token", Password: testPassword,
		ExpiresAtMs: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()}), nil
}

type fakeSources struct{}

func (fakeSources) Source(string) (sourcev1connect.SourceServiceClient, error) {
	return fakeSource{}, nil
}
func (fakeSources) Instances(context.Context, string) ([]*domain.ComponentInstance, error) {
	return []*domain.ComponentInstance{{ID: "g/test", Kind: "g", Component: "g/github", Enabled: true, IsDefault: true}}, nil
}

// ---- the world ----

type devWorld struct {
	t       *testing.T
	ctx     context.Context
	st      *sqlite.Store
	cfg     *config.Resolver
	boxes   *fakeBoxes
	vol     *fakeVol
	d       *Devboxes
	env     DevEnv
	allowed map[string]bool // userID → still a member (absent: yes)
	cpu     float64
	vars    map[string]string
	mu      sync.Mutex
}

func newDevWorld(t *testing.T) *devWorld {
	t.Helper()
	ctx, cancel := context.WithCancel(store.WithActor(context.Background(), "usr_test"))
	dir := t.TempDir()
	master, _, _, err := secrets.LoadMasterKey(dir, func(string) string { return "" })
	must(t, err)
	keys, err := secrets.New(master)
	must(t, err)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "k.db"), Secrets: keys})
	must(t, err)
	cfg := config.NewResolver(st.ConfigStore(), nil)
	must(t, cfg.Set(config.Ref{Scope: config.ScopeInstance}, SetDevPoll.Key, 10, ""))
	ws := &domain.Workspace{Name: "Team"}
	must(t, st.CreateWorkspace(ctx, ws, ""))
	pr := &domain.Project{WorkspaceID: ws.ID, Name: "web", Icon: domain.Icon{Kind: domain.IconEmoji, Value: "💻"}}
	must(t, st.CreateProject(ctx, pr))
	e := &domain.Environment{ProjectID: pr.ID, Name: "production"}
	must(t, st.CreateEnvironment(ctx, e, domain.NewDocument()))
	w := &devWorld{t: t, ctx: ctx, st: st, cfg: cfg, boxes: newFakeBoxes(), vol: newFakeVol(), env: DevEnv{ID: e.ID, ProjectID: pr.ID, WorkspaceID: ws.ID},
		allowed: map[string]bool{}, cpu: -1}
	w.d = NewDevboxes(&Devboxes{Store: st, Config: cfg, Boxes: w.boxes, Sources: fakeSources{}, Log: slog.New(slog.DiscardHandler),
		Volumes:      func(string) (volumev1connect.VolumeServiceClient, error) { return w.vol, nil },
		VolumeDriver: func(context.Context, string) (string, error) { return "v/test", nil },
		Allowed: func(_ context.Context, user, _ string) (bool, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			ok, seen := w.allowed[user]
			return ok || !seen, nil
		},
		CPU: func(string) (float64, bool) {
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.cpu, w.cpu >= 0
		},
		Vars: func(context.Context, string, string) (map[string]string, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.vars, nil
		},
		KildURL: func() string { return "https://kild.example" },
		Fetch: func(_ context.Context, ref string, _ int64) ([]byte, error) {
			return featureTar(t, `{"id": "`+featureID(ref)+`", "version": "1.0.0", "options": {"version": {"type": "string", "default": "lts"}}, "containerEnv": {"TOOL_HOME": "/opt/tool"}}`), nil
		},
	})
	t.Cleanup(func() {
		w.d.Close()
		cancel()
		_ = st.Close()
	})
	return w
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func featureTar(t *testing.T, meta string) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for name, body := range map[string]string{"devcontainer-feature.json": meta, "install.sh": "#!/bin/sh\necho installed\n"} {
		must(t, tw.WriteHeader(&tar.Header{Name: "./" + name, Mode: 0o755, Size: int64(len(body))}))
		_, err := tw.Write([]byte(body))
		must(t, err)
	}
	must(t, tw.Close())
	return b.Bytes()
}

// config puts a devcontainer.json in the repository the dev boxes clone.
func (w *devWorld) config(folder, body string) {
	w.boxes.mu.Lock()
	defer w.boxes.mu.Unlock()
	w.boxes.files["/workspaces/"+folder+"/.devcontainer/devcontainer.json"] = body
}

func (w *devWorld) create(owner string, in DevboxCreate) *Devbox {
	w.t.Helper()
	if in.Repository == "" {
		in.Repository = "acme/web"
	}
	b, err := w.d.Create(w.ctx, w.env, owner, in)
	if err != nil {
		w.t.Fatalf("create: %v", err)
	}
	return b
}

// wait waits until the dev box is in one of states.
func (w *devWorld) wait(id string, states ...string) *Devbox {
	w.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		b, log, err := w.d.Get(w.ctx, id)
		if err == nil {
			for _, s := range states {
				if b.State == s {
					return b
				}
			}
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("dev box %s never reached %v: %+v %v\nlog:\n%s", id, states, b, err, strings.Join(log, "\n"))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (w *devWorld) set(key string, v any) {
	w.t.Helper()
	must(w.t, w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, ""))
}

func problemCode(err error) string {
	var p *Problem
	if errors.As(err, &p) {
		return p.Code
	}
	return ""
}

// ---- tests ----

// TestDevboxSetup is the exit check on the fake backend: a repository with a
// devcontainer.json is cloned onto the volume, its create command runs and
// its port is forwarded, privately. Without a devcontainer.json the default
// image is used (edge case 1).
func TestDevboxSetup(t *testing.T) {
	w := newDevWorld(t)
	w.config("web", `{"image": "mcr.microsoft.com/devcontainers/go:2", "forwardPorts": [3000], "postCreateCommand": "make setup", "postStartCommand": "make dev"}`)
	w.boxes.listening = []sandbox.ListeningPort{{Port: 13337}, {Port: 3000}} // the editor and the app listen
	b := w.create("usr_a", DevboxCreate{Branch: "main"})
	if b.State != DevCreating || b.SandboxID == "" {
		t.Fatalf("create answers at once with its sandbox: %+v", b)
	}
	b = w.wait(b.ID, DevRunning)
	if !w.boxes.ran("make setup") || !w.boxes.ran("make dev") || !w.boxes.ran(" clone ") {
		t.Fatalf("clone and lifecycle commands: %q", w.boxes.scripts())
	}
	var ports []int
	for _, p := range b.Ports {
		ports = append(ports, p.Port)
		if p.URL == "" || p.State != sandbox.PortReady {
			t.Fatalf("port not forwarded: %+v", p)
		}
	}
	if fmt.Sprint(ports) != "[13337 3000]" {
		t.Fatalf("editor and forwardPorts: %v", ports)
	}
	if b.Image != "mcr.microsoft.com/devcontainers/go:2" || b.Config.Path != ".devcontainer/devcontainer.json" {
		t.Fatalf("the configuration's image: %+v", b)
	}
	last := w.boxes.creates[len(w.boxes.creates)-1]
	if len(last.Mounts) != 1 || last.Mounts[0].Path != DevVolumePath || !w.vol.has(last.Mounts[0].VolumeID) || !last.PauseOnTimeout ||
		last.Metadata[MetaDevboxOwner] != "usr_a" {
		t.Fatalf("its sandbox: %+v", last)
	}

	t.Run("no devcontainer.json: the default image", func(t *testing.T) {
		b := w.create("usr_a", DevboxCreate{Repository: "acme/api"})
		b = w.wait(b.ID, DevRunning)
		if b.Image != SetDevImage.Get(w.cfg, w.env.chain()) || b.Config == nil || b.Config.Path != "" {
			t.Fatalf("%+v %+v", b, b.Config)
		}
	})
}

// TestCreateCommandFails is edge case 2: a failing create command leaves the
// dev box in setup failed with its log and the way out; Rebuild retries.
func TestCreateCommandFails(t *testing.T) {
	w := newDevWorld(t)
	w.config("web", `{"image": "x", "onCreateCommand": "npm ci"}`)
	w.boxes.exit["npm ci"] = 1
	b := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevSetupFailed)
	_, log, _ := w.d.Get(w.ctx, b.ID)
	if !strings.Contains(b.Message, "onCreateCommand failed") || !strings.Contains(b.Message, "Rebuild") || !strings.Contains(strings.Join(log, "\n"), "npm ci: boom") {
		t.Fatalf("message %q, log %q", b.Message, log)
	}
	if w.boxes.live() != 1 {
		t.Fatalf("its sandbox stays to look around in: %d", w.boxes.live())
	}
	delete(w.boxes.exit, "npm ci")
	if _, err := w.d.Rebuild(w.ctx, w.env, b.ID); err != nil {
		t.Fatal(err)
	}
	w.wait(b.ID, DevRunning)
	if w.boxes.live() != 1 {
		t.Fatalf("rebuild replaces the sandbox: %d", w.boxes.live())
	}
}

// TestFeatureAllowList is edge case 3: features outside devbox.features.allow
// and privileged ones are refused with the fix; allowed ones install as root
// with their options and containerEnv.
func TestFeatureAllowList(t *testing.T) {
	if !allowed("ghcr.io/devcontainers/features/node:1", []string{"ghcr.io/devcontainers/features/*"}) || allowed("ghcr.io/evil/miner:1", []string{"ghcr.io/devcontainers/features/*"}) ||
		!allowed("ghcr.io/acme/tool@sha256:abc", []string{" ghcr.io/acme/tool "}) {
		t.Fatal("allowed")
	}
	w := newDevWorld(t)
	w.config("web", `{"image": "x", "features": {"ghcr.io/evil/features/miner:1": {}}}`)
	b := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevSetupFailed)
	if !strings.Contains(b.Message, "devbox.features.allow") {
		t.Fatalf("%q", b.Message)
	}

	w2 := newDevWorld(t)
	w2.config("web", `{"image": "x", "remoteUser": "vscode", "features": {"ghcr.io/devcontainers/features/node:1": "20"}}`)
	w2.wait(w2.create("usr_a", DevboxCreate{}).ID, DevRunning)
	var install *sandbox.SandboxExec
	for _, e := range w2.boxes.execs {
		if strings.Contains(e.Env["KILD_SCRIPT"], "install.sh") {
			install = &e
		}
	}
	if install == nil || install.Env["VERSION"] != "20" || install.Env["_REMOTE_USER"] != "vscode" || install.Env["KILD_USER"] != "" {
		t.Fatalf("install as root with options: %+v", install)
	}
	profile := ""
	for _, e := range w2.boxes.execs {
		profile += e.Env["KILD_PROFILE"]
	}
	if !strings.Contains(profile, `export TOOL_HOME="/opt/tool"`) {
		t.Fatalf("containerEnv goes into the profile: %q", profile)
	}

	w3 := newDevWorld(t)
	w3.d.Fetch = func(context.Context, string, int64) ([]byte, error) {
		return featureTar(t, `{"id": "docker-in-docker", "privileged": true}`), nil
	}
	w3.config("web", `{"image": "x", "features": {"ghcr.io/devcontainers/features/docker-in-docker:2": {}}}`)
	b = w3.wait(w3.create("usr_a", DevboxCreate{}).ID, DevSetupFailed)
	if !strings.Contains(b.Message, "privileged") || !strings.Contains(b.Message, "never grant") {
		t.Fatalf("%q", b.Message)
	}
}

func (w *devWorld) prebuild(branch string) *Prebuild {
	w.t.Helper()
	p, err := w.d.RequestPrebuild(w.ctx, w.env, PrebuildTarget{Repository: "acme/web", Branch: branch}, "")
	must(w.t, err)
	return p
}

func (w *devWorld) waitPrebuild(id string, states ...string) *Prebuild {
	w.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		p, err := w.d.GetPrebuild(w.ctx, id)
		if err == nil {
			for _, s := range states {
				if p.State == s {
					return p
				}
			}
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("prebuild %s never reached %v: %+v %v", id, states, p, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A prebuild waits while the server is short of memory, without that taking
// anything of its time, and a newer push still ends it.
func TestPrebuildWaitsForMemory(t *testing.T) {
	w := newDevWorld(t)
	w.config("web", `{"image": "x"}`)
	room := make(chan struct{})
	w.d.WaitForMemory = func(ctx context.Context, say func(string)) {
		say("Waiting for memory")
		if _, limited := ctx.Deadline(); limited {
			t.Error("its time runs already")
		}
		select {
		case <-room:
		case <-ctx.Done():
		}
	}
	first := w.prebuild("main")
	second := w.prebuild("main")
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := w.d.GetPrebuild(w.ctx, first.ID); isNotFound(err) {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the older push still waits")
		}
	}
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		p, err := w.d.GetPrebuild(w.ctx, second.ID)
		if err != nil || p.State != PrebuildBuilding || time.Now().After(end) {
			t.Fatalf("it does not wait, or does not say so: %+v %v", p, err)
		}
		if p.Message == "Waiting for memory" {
			break
		}
	}
	close(room)
	w.waitPrebuild(second.ID, PrebuildReady)
}

// TestPrebuildNewestWins is edge case 4: a push while the previous push's
// prebuild still runs cancels it (and deletes what it made); a new dev box
// starts from the newest ready one.
func TestPrebuildNewestWins(t *testing.T) {
	w := newDevWorld(t)
	w.config("web", `{"image": "x", "onCreateCommand": "SLOW"}`)
	gate := make(chan struct{})
	w.boxes.gate["SLOW"] = gate
	first := w.prebuild("main")
	deadline := time.Now().Add(5 * time.Second)
	for !w.boxes.ran("SLOW") {
		if time.Now().After(deadline) {
			t.Fatal("the first prebuild never reached its create command")
		}
		time.Sleep(5 * time.Millisecond)
	}
	second := w.prebuild("main")
	close(gate)
	w.waitPrebuild(second.ID, PrebuildReady)
	if _, err := w.d.GetPrebuild(w.ctx, first.ID); !isNotFound(err) {
		t.Fatalf("the superseded prebuild is forgotten: %v", err)
	}
	third := w.waitPrebuild(w.prebuild("main").ID, PrebuildReady)
	b := w.create("usr_a", DevboxCreate{Branch: "main"})
	if b.Prebuild != third.ID {
		t.Fatalf("starts from the newest: %q, want %q", b.Prebuild, third.ID)
	}
	b = w.wait(b.ID, DevRunning)
	if b.Notice != "" || !w.boxes.ran("pull --quiet --ff-only") {
		t.Fatalf("fresh prebuild: pulled, no notice: %+v", b)
	}
}

// TestPrebuildKey is edge case 5: the key covers devcontainer.json, its
// Dockerfile, local features and lockfiles, not the commit; when the pulled
// checkout's key differs the dev box sets itself up from scratch and says so.
func TestPrebuildKey(t *testing.T) {
	dc := &Devcontainer{Path: ".devcontainer/devcontainer.json", Dockerfile: ".devcontainer/Dockerfile", Features: []DevFeature{{Ref: "./.devcontainer/tool"}, {Ref: "ghcr.io/x/y:1"}}}
	files := keyFiles(dc, "go.sum, package-lock.json,")
	if strings.Join(files, " ") != ".devcontainer/devcontainer.json .devcontainer/Dockerfile .devcontainer/tool/devcontainer-feature.json .devcontainer/tool/install.sh go.sum package-lock.json" {
		t.Fatalf("%q", files)
	}
	k1, c1 := prebuildKey("go.sum aaa\n.devcontainer/devcontainer.json bbb\ncommit c1\n")
	k2, c2 := prebuildKey(".devcontainer/devcontainer.json bbb\ngo.sum aaa\ncommit c2\n")
	k3, _ := prebuildKey(".devcontainer/devcontainer.json bbb\ngo.sum CHANGED\ncommit c2\n")
	if k1 != k2 || c1 != "c1" || c2 != "c2" || k1 == k3 {
		t.Fatalf("order and commit do not matter, content does: %s %s %s", k1, k2, k3)
	}

	w := newDevWorld(t)
	w.config("web", `{"image": "x", "onCreateCommand": "make deps"}`)
	w.waitPrebuild(w.prebuild("main").ID, PrebuildReady)
	w.boxes.keyOut = "go.sum 2222\ncommit def456\n" // a lockfile changed after the prebuild
	before := len(w.boxes.scripts())
	b := w.wait(w.create("usr_a", DevboxCreate{Branch: "main"}).ID, DevRunning)
	if !strings.Contains(b.Notice, "set up from scratch") {
		t.Fatalf("notice: %q", b.Notice)
	}
	again := false
	for _, s := range w.boxes.scripts()[before:] {
		again = again || strings.Contains(s, "make deps")
	}
	if !again {
		t.Fatal("a stale prebuild runs the create commands again")
	}
}

// TestIdleSignals is edge case 6: an attached shell, an open connection to
// the editor or a forwarded port, or busy CPU keep a dev box up; nothing does
// not; a sandbox the idle timer paused shows as stopped (and stops counting).
func TestIdleSignals(t *testing.T) {
	w := newDevWorld(t)
	w.config("web", `{"image": "x", "forwardPorts": [3000]}`)
	b := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevRunning)
	probe := func() int {
		w.boxes.mu.Lock()
		n := w.boxes.keepAlive
		w.boxes.mu.Unlock()
		w.d.Probe(w.ctx)
		w.boxes.mu.Lock()
		defer w.boxes.mu.Unlock()
		return w.boxes.keepAlive - n
	}
	if probe() != 0 {
		t.Fatal("idle: nothing keeps it up")
	}
	w.boxes.set(b.SandboxID, func(sb *sandbox.Sandbox) { sb.Timer.State = sandbox.TimerTerminal })
	w.boxes.procNet = "  0: 0100007F:0BB8 0100007F:C2D6 01 00000000:00000000\n" // even with a port in use
	if probe() != 0 {
		t.Fatal("a shell already freezes the timer: no probe needed")
	}
	w.boxes.set(b.SandboxID, func(sb *sandbox.Sandbox) { sb.Timer.State = sandbox.TimerTicking })
	if probe() != 1 {
		t.Fatal("a connection on forwarded port 3000 (0x0BB8) keeps it up")
	}
	w.boxes.procNet = "  0: 00000000:3419 00000000:0000 0A 00000000:00000000\n" // the editor (13337 = 0x3419) listening, no one connected
	if probe() != 0 {
		t.Fatal("a listening socket is not activity")
	}
	w.boxes.procNet = "  1: 0100007F:3419 0100007F:C2D6 01 0\n"
	if probe() != 1 {
		t.Fatal("an open editor keeps it up")
	}
	w.boxes.procNet = ""
	w.mu.Lock()
	w.cpu = 1.5
	w.mu.Unlock()
	if probe() != 1 {
		t.Fatal("busy CPU keeps it up")
	}
	w.set(SetDevPortsActive.Key, false)
	w.set(SetDevCPUActive.Key, 0.0)
	w.boxes.procNet = "  1: 0100007F:3419 0100007F:C2D6 01 0\n"
	if probe() != 0 {
		t.Fatal("both signals can be turned off")
	}
	w.boxes.set(b.SandboxID, func(sb *sandbox.Sandbox) { sb.State = sandbox.StatePaused })
	w.d.Probe(w.ctx)
	r, err := w.d.load(w.ctx, w.st, b.ID)
	must(t, err)
	if r.State != DevStopped || r.StoppedAt == nil || !strings.Contains(r.Message, "idle") {
		t.Fatalf("the idle timer's pause is recorded: %+v", r.Devbox)
	}
}

// TestResumeFallback is edge case 7 and "stop and resume keep the home
// volume": a stopped dev box resumes its sandbox; when that fails it starts
// cold on the same volume and says so.
func TestResumeFallback(t *testing.T) {
	w := newDevWorld(t)
	w.config("web", `{"image": "x", "postStartCommand": "make dev"}`)
	b := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevRunning)
	vol := w.boxes.creates[len(w.boxes.creates)-1].Mounts[0].VolumeID
	if b, err := w.d.Stop(w.ctx, w.env, b.ID); err != nil || b.State != DevStopped {
		t.Fatalf("stop: %+v %v", b, err)
	}
	sb, _ := w.boxes.Get(w.ctx, b.SandboxID)
	if sb.State != sandbox.StatePaused || !w.vol.has(vol) {
		t.Fatalf("stop pauses and keeps the volume: %s %v", sb.State, w.vol.has(vol))
	}
	_, err := w.d.Start(w.ctx, w.env, b.ID)
	must(t, err)
	again := w.wait(b.ID, DevRunning)
	if again.SandboxID != b.SandboxID || again.Notice != "" {
		t.Fatalf("a resume keeps its sandbox: %+v", again)
	}

	_, err = w.d.Stop(w.ctx, w.env, b.ID)
	must(t, err)
	w.boxes.resumeErr = errors.New("checkpoint does not match this kernel")
	creates := len(w.boxes.creates)
	_, err = w.d.Start(w.ctx, w.env, b.ID)
	must(t, err)
	cold := w.wait(b.ID, DevRunning)
	if !strings.Contains(cold.Notice, "started fresh") || !strings.Contains(cold.Notice, "checkpoint does not match") || cold.SandboxID == b.SandboxID {
		t.Fatalf("cold start: %+v", cold)
	}
	next := w.boxes.creates[creates]
	if len(next.Mounts) != 1 || next.Mounts[0].VolumeID != vol {
		t.Fatalf("the cold start mounts the same volume: %+v", next.Mounts)
	}
	if strings.Count(strings.Join(w.boxes.scripts(), "\n"), " clone ") != 1 {
		t.Fatal("the checkout on the volume is kept, not cloned again")
	}
}

// TestStartAfterFailedSetup: a dev box stopped after its setup failed does
// not claim to run when started: the setup runs again in its sandbox.
func TestStartAfterFailedSetup(t *testing.T) {
	w := newDevWorld(t)
	w.config("web", `{"image": "x", "onCreateCommand": "npm ci"}`)
	w.boxes.exit["npm ci"] = 1
	b := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevSetupFailed)
	_, err := w.d.Stop(w.ctx, w.env, b.ID)
	must(t, err)
	_, err = w.d.Start(w.ctx, w.env, b.ID)
	must(t, err)
	if got := w.wait(b.ID, DevSetupFailed, DevRunning); got.State != DevSetupFailed {
		t.Fatalf("still failing, it must not claim to run: %+v", got)
	}
	delete(w.boxes.exit, "npm ci")
	_, err = w.d.Stop(w.ctx, w.env, b.ID)
	must(t, err)
	_, err = w.d.Start(w.ctx, w.env, b.ID)
	must(t, err)
	w.wait(b.ID, DevRunning)
}

// TestQuota is edge case 8: per person and per project, running and total,
// and disk, each refused with what, why and the fix.
func TestQuota(t *testing.T) {
	w := newDevWorld(t)
	w.set(SetDevMaxRunning.Key, 1)
	w.set(SetDevMaxTotal.Key, 2)
	a := w.wait(w.create("usr_a", DevboxCreate{Name: "first"}).ID, DevRunning)
	_, err := w.d.Create(w.ctx, w.env, "usr_a", DevboxCreate{Repository: "acme/web"})
	var p *Problem
	if !errors.As(err, &p) || p.Code != "quota_running" || !strings.Contains(p.Detail, "first") || !strings.Contains(p.Detail, "devbox.user.max_running") || !strings.Contains(p.Detail, "Stop one") {
		t.Fatalf("running: %v", err)
	}
	w.create("usr_b", DevboxCreate{}) // someone else's count is theirs
	_, err = w.d.Stop(w.ctx, w.env, a.ID)
	must(t, err)
	second := w.create("usr_a", DevboxCreate{Name: "second"})
	if _, err := w.d.Start(w.ctx, w.env, a.ID); problemCode(err) != "quota_running" {
		t.Fatalf("start counts too: %v", err)
	}
	if _, err := w.d.Create(w.ctx, w.env, "usr_a", DevboxCreate{Repository: "acme/web"}); problemCode(err) != "quota_running" {
		t.Fatalf("%v", err)
	}
	_, err = w.d.Stop(w.ctx, w.env, second.ID)
	must(t, err)
	if _, err := w.d.Create(w.ctx, w.env, "usr_a", DevboxCreate{Repository: "acme/web"}); problemCode(err) != "quota_total" || !strings.Contains(err.Error(), "Delete one") {
		t.Fatalf("total: %v", err)
	}
	w.set(SetDevMaxTotal.Key, 10)
	w.set(SetDevUserDisk.Key, 25<<30)
	if _, err := w.d.Create(w.ctx, w.env, "usr_a", DevboxCreate{Repository: "acme/web", DiskBytes: 10 << 30}); problemCode(err) != "quota_disk" || !strings.Contains(err.Error(), "devbox.user.max_disk") {
		t.Fatalf("disk: %v", err)
	}
	if _, err := w.d.Create(w.ctx, w.env, "usr_a", DevboxCreate{Repository: "acme/web", DiskBytes: 30 << 30}); problemCode(err) != "too_large" {
		t.Fatalf("disk max: %v", err)
	}
	w.set(SetDevProjectRunning.Key, 1)
	if _, err := w.d.Create(w.ctx, w.env, "usr_c", DevboxCreate{Repository: "acme/web"}); problemCode(err) != "quota_project_running" || !strings.Contains(err.Error(), "devbox.project.max_running") {
		t.Fatalf("project: %v", err)
	}
}

// TestConcurrentQuota: two creates racing for the last slot never both pass.
func TestConcurrentQuota(t *testing.T) {
	w := newDevWorld(t)
	w.set(SetDevMaxRunning.Key, 1)
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = w.d.Create(w.ctx, w.env, "usr_a", DevboxCreate{Repository: "acme/web"})
		}()
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
		} else if problemCode(err) != "quota_running" {
			t.Fatal(err)
		}
	}
	if ok != 1 {
		t.Fatalf("%d creates passed the last slot", ok)
	}
}

// TestConcurrentStartStop: starts and stops racing end in a consistent
// state with at most one sandbox and its volume kept.
func TestConcurrentStartStop(t *testing.T) {
	w := newDevWorld(t)
	b := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevRunning)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				_, _ = w.d.Stop(w.ctx, w.env, b.ID)
			} else {
				_, _ = w.d.Start(w.ctx, w.env, b.ID)
			}
		}()
	}
	wg.Wait()
	_, err := w.d.Stop(w.ctx, w.env, b.ID)
	must(t, err)
	got := w.wait(b.ID, DevStopped)
	if w.boxes.live() > 1 || !w.vol.has(volID(b.ID, "")) {
		t.Fatalf("%d sandboxes, volume kept %v, %+v", w.boxes.live(), w.vol.has(volID(b.ID, "")), got)
	}
	_, err = w.d.Start(w.ctx, w.env, b.ID)
	must(t, err)
	w.wait(b.ID, DevRunning)
}

// TestMemberRemoved is edge case 9: an owner who leaves the project has
// their dev boxes stopped at once and deleted after devbox.member_grace; if
// they come back first, nothing is lost.
func TestMemberRemoved(t *testing.T) {
	w := newDevWorld(t)
	b := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevRunning)
	w.mu.Lock()
	w.allowed["usr_a"] = false
	w.mu.Unlock()
	w.d.Probe(w.ctx)
	got := w.wait(b.ID, DevStopped)
	if got.RemovedAt == nil || !strings.Contains(got.Message, "no longer has access") {
		t.Fatalf("%+v", got)
	}
	if _, err := w.d.GitCredential(w.ctx, "kdbx_"+b.ID+".x", "", ""); !errors.Is(err, ErrBadDevToken) {
		t.Fatalf("its token stops working: %v", err)
	}
	w.mu.Lock()
	w.allowed["usr_a"] = true
	w.mu.Unlock()
	w.d.Probe(w.ctx)
	if got = w.wait(b.ID, DevStopped); got.RemovedAt != nil {
		t.Fatal("back in the project: kept")
	}
	w.mu.Lock()
	w.allowed["usr_a"] = false
	w.mu.Unlock()
	w.set(SetDevMemberGrace.Key, 0)
	w.d.Probe(w.ctx)
	if _, _, err := w.d.Get(w.ctx, b.ID); !isNotFound(err) || w.vol.has(volID(b.ID, "")) {
		t.Fatalf("after the grace it is deleted with its volume: %v", err)
	}
}

// TestPortStates is edge case 10: a served port nothing listens on, or one
// listening on 127.0.0.1 only, says so and how to fix it.
func TestPortStates(t *testing.T) {
	w := newDevWorld(t)
	w.config("web", `{"image": "x", "forwardPorts": [3000, 8080]}`)
	b := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevRunning)
	w.boxes.listening = []sandbox.ListeningPort{{Port: 13337}, {Port: 8080, Loopback: true}}
	b, _, err := w.d.Get(w.ctx, b.ID)
	must(t, err)
	states := map[int]DevboxPort{}
	for _, p := range b.Ports {
		states[p.Port] = p
	}
	if states[13337].State != sandbox.PortReady || states[3000].State != PortNotListening || !strings.Contains(states[3000].Message, "Nothing") ||
		states[8080].State != PortNotListening || !strings.Contains(states[8080].Message, "0.0.0.0") {
		t.Fatalf("%+v", states)
	}
}

// TestArchitecture is edge case 14: an image without a build for this
// server's architecture fails its start with the reason and the fix (no emulation).
func TestArchitecture(t *testing.T) {
	w := newDevWorld(t)
	w.boxes.failStart = "pull x: no match for platform in manifest: not found"
	b := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevSetupFailed)
	if !strings.Contains(b.Message, "never run emulated") || !strings.Contains(b.Message, "multi-architecture") {
		t.Fatalf("%q", b.Message)
	}
}

// TestGitCredentialHelper is edge case 13: the helper's token is only on the
// volume (its hash in Kild); it gets a fresh credential for its own
// repository only; a rebuild replaces it.
func TestGitCredentialHelper(t *testing.T) {
	w := newDevWorld(t)
	b := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevRunning)
	token := ""
	for _, e := range w.boxes.execs {
		if tok := e.Env["KILD_TOKEN"]; tok != "" {
			token = tok
		}
	}
	if !strings.HasPrefix(token, "kdbx_"+b.ID+".") {
		t.Fatalf("token %q", token)
	}
	r, err := w.d.load(w.ctx, w.st, b.ID)
	must(t, err)
	raw, _ := json.Marshal(r)
	if strings.Contains(string(raw), token) || r.TokenHash != tokenHash(token) {
		t.Fatal("only the hash is stored")
	}
	out, err := w.d.GitCredential(w.ctx, token, "get", "protocol=https\nhost=github.com\npath=acme/web.git\n")
	if err != nil || !strings.Contains(out, "username=x-access-token\npassword="+testPassword+"\n") || !strings.Contains(out, "password_expiry_utc=1798761600") {
		t.Fatalf("%q %v", out, err)
	}
	for _, in := range []string{"protocol=https\nhost=github.com\npath=acme/other.git\n", "protocol=https\nhost=evil.example\n", "protocol=http\nhost=github.com\n"} {
		if out, err := w.d.GitCredential(w.ctx, token, "", in); err != nil || out != "" {
			t.Fatalf("%q: another repository or host gets nothing: %q %v", in, out, err)
		}
	}
	if out, _ := w.d.GitCredential(w.ctx, token, "", "protocol=https\nhost=GitHub.com\n"); out == "" {
		t.Fatal("without a path (useHttpPath off) the host decides")
	}
	for _, bad := range []string{"", "kdbx_", token + "x", "kdbx_devbox_nope.abc", strings.Replace(token, "kdbx_", "kdbx", 1)} {
		if _, err := w.d.GitCredential(w.ctx, bad, "", ""); !errors.Is(err, ErrBadDevToken) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	_, err = w.d.Rebuild(w.ctx, w.env, b.ID)
	must(t, err)
	w.wait(b.ID, DevRunning)
	if _, err := w.d.GitCredential(w.ctx, token, "", ""); !errors.Is(err, ErrBadDevToken) {
		t.Fatal("a rebuild replaces the token")
	}
	if strings.Contains(strings.Join(w.boxes.scripts(), "\n"), "credential.helper store") {
		t.Fatal("git never stores credentials")
	}
}

// TestPrebuildNoSecrets: a prebuild has no service variables, no git helper
// token and no stored credential, so none is in its snapshot; the service's
// variables come with a dev box made from it.
func TestPrebuildNoSecrets(t *testing.T) {
	w := newDevWorld(t)
	w.vars = map[string]string{"DATABASE_URL": "postgres://secret"}
	w.config("web", `{"image": "x", "containerEnv": {"MODE": "dev"}}`)
	p := w.waitPrebuild(w.prebuild("main").ID, PrebuildReady)
	for _, c := range w.boxes.creates {
		if _, leak := c.Env["DATABASE_URL"]; leak {
			t.Fatal("service variables in a prebuild's sandbox")
		}
	}
	for _, e := range w.boxes.execs {
		if e.Env["KILD_TOKEN"] != "" {
			t.Fatal("a git helper token in a prebuild")
		}
		s := e.Env["KILD_SCRIPT"] + strings.Join(e.Args, " ")
		if strings.Contains(s, base64.StdEncoding.EncodeToString([]byte("x-access-token:"+testPassword))) && !strings.Contains(s, "http.https://github.com/.extraHeader=Authorization: Basic") {
			t.Fatalf("a credential outside a one-shot header: %q", s)
		}
		if strings.Contains(s, testPassword) || strings.Contains(s, "git config") && strings.Contains(s, "extraHeader") {
			t.Fatalf("a credential written down: %q", s)
		}
	}
	raw, _ := json.Marshal(p)
	if strings.Contains(string(raw), testPassword) || strings.Contains(string(raw), base64.StdEncoding.EncodeToString([]byte("x-access-token:"+testPassword))) || strings.Contains(string(raw), "postgres://secret") {
		t.Fatal("a secret in the prebuild record")
	}
	n := len(w.boxes.creates)
	_, err := w.d.Create(w.ctx, w.env, "usr_a", DevboxCreate{Repository: "acme/web", Branch: "main", Attach: true, Service: "res_db"})
	must(t, err)
	if c := w.boxes.creates[n]; c.Env["DATABASE_URL"] != "postgres://secret" || c.Snapshot != p.SnapshotID {
		t.Fatalf("the dev box from the prebuild gets the variables: %+v", c)
	}
}

// TestPrebuildCrash: setups and prebuilds a restart interrupted are failed
// and cleaned up, never left building.
func TestPrebuildCrash(t *testing.T) {
	w := newDevWorld(t)
	w.config("web", `{"image": "x", "onCreateCommand": "SLOW"}`)
	w.boxes.gate["SLOW"] = make(chan struct{}) // never opens: the "crash" comes first
	p := w.prebuild("main")
	b := w.create("usr_a", DevboxCreate{})
	deadline := time.Now().Add(5 * time.Second)
	for strings.Count(strings.Join(w.boxes.scripts(), "\n"), "SLOW") < 2 {
		if time.Now().After(deadline) {
			t.Fatal("never reached the create commands")
		}
		time.Sleep(5 * time.Millisecond)
	}
	mid, err := w.d.GetPrebuild(w.ctx, p.ID)
	must(t, err)
	if mid.SandboxID == "" || mid.VolumeID == "" {
		t.Fatalf("the prebuild records what it holds as it goes: %+v", mid)
	}
	// A new process on the same database: the old one's goroutines are gone.
	d2 := NewDevboxes(&Devboxes{Store: w.st, Config: w.cfg, Boxes: w.boxes, Sources: fakeSources{}, Log: slog.New(slog.DiscardHandler),
		Volumes: w.d.Volumes, VolumeDriver: w.d.VolumeDriver})
	d2.recover(w.ctx)
	got, err := d2.GetPrebuild(w.ctx, p.ID)
	must(t, err)
	if got.State != PrebuildFailed || !strings.Contains(got.Message, "restarted") || got.SandboxID != "" {
		t.Fatalf("%+v", got)
	}
	if _, err := w.boxes.Get(w.ctx, mid.SandboxID); !isNotFound(err) || w.vol.has(mid.VolumeID) {
		t.Fatal("its half-made sandbox and volume are deleted")
	}
	r, err := d2.load(w.ctx, w.st, b.ID)
	must(t, err)
	if r.State != DevSetupFailed || !strings.Contains(r.Message, "Rebuild") {
		t.Fatalf("%+v", r.Devbox)
	}
}

// TestPrebuildNeedsSnapshots: a volume driver that cannot snapshot fails the
// prebuild with the fix instead of keeping a prebuild without files.
func TestPrebuildNeedsSnapshots(t *testing.T) {
	w := newDevWorld(t)
	w.vol.noSnap = true
	p := w.waitPrebuild(w.prebuild("main").ID, PrebuildFailed)
	if !strings.Contains(p.Message, "cannot snapshot") {
		t.Fatalf("%q", p.Message)
	}
}

// TestNeedsSandboxBackend is edge case 11: without a sandbox backend the
// create answers at once with the fix, and leaves nothing behind.
func TestNeedsSandboxBackend(t *testing.T) {
	w := newDevWorld(t)
	w.boxes.createErr = func(sandbox.SandboxCreate) error {
		return &Problem{Status: 409, Code: "no_backend", Title: "No sandbox backend", Detail: "Add c/gvisor in Settings → Components."}
	}
	_, err := w.d.Create(w.ctx, w.env, "usr_a", DevboxCreate{Repository: "acme/web"})
	if problemCode(err) != "no_backend" {
		t.Fatalf("%v", err)
	}
	list, err := w.d.List(w.ctx, w.env.ProjectID, "")
	must(t, err)
	if len(list) != 0 || len(w.vol.vols) != 0 {
		t.Fatalf("left behind: %d dev boxes, %d volumes", len(list), len(w.vol.vols))
	}
}

// TestDevboxesOff: devbox.enabled off refuses with where to turn it on.
func TestDevboxesOff(t *testing.T) {
	w := newDevWorld(t)
	w.set(SetDevEnabled.Key, false)
	if _, err := w.d.Create(w.ctx, w.env, "usr_a", DevboxCreate{Repository: "acme/web"}); problemCode(err) != "devboxes_disabled" {
		t.Fatalf("%v", err)
	}
}
