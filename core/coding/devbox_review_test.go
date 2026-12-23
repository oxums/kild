package coding

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/sandbox"
)

// TestBadImageKeepsAWayIn: an image that does not start must not take the shell
// away, or nobody could correct the file or reach what is on the volume.
func TestBadImageKeepsAWayIn(t *testing.T) {
	w := newDevWorld(t)
	def := SetDevImage.Get(w.cfg, w.env.chain())
	w.config("web", `{"image": "typo"}`)
	w.boxes.badImage = "typo"
	b := w.create("usr_a", DevboxCreate{})
	for try := range 2 { // Rebuild ends the same way
		b = w.wait(b.ID, DevSetupFailed)
		sb, err := w.boxes.Get(w.ctx, b.SandboxID)
		if err != nil || sb.State != sandbox.StateRunning || b.Image != def || w.boxes.live() != 1 {
			t.Fatalf("try %d: no shell to correct it in: %+v %v", try, b, err)
		}
		if !strings.Contains(b.Message, "did not start on typo") || !strings.Contains(b.Message, "It runs on "+def) || !strings.Contains(b.Message, ".devcontainer/devcontainer.json") {
			t.Fatalf("try %d: %q", try, b.Message)
		}
		_, err = w.d.Rebuild(w.ctx, w.env, b.ID)
		must(t, err)
	}
	w.wait(b.ID, DevSetupFailed)
	w.config("web", `{"image": "good"}`)
	_, err := w.d.Rebuild(w.ctx, w.env, b.ID)
	must(t, err)
	if b = w.wait(b.ID, DevRunning); b.Image != "good" {
		t.Fatalf("corrected: %+v", b)
	}

	// The image it runs on is deleted from its registry, and the file names another by now.
	w.boxes.mu.Lock()
	w.boxes.badImage = "good"
	w.boxes.mu.Unlock()
	w.config("web", `{"image": "newer"}`)
	_, err = w.d.Rebuild(w.ctx, w.env, b.ID)
	must(t, err)
	if b = w.wait(b.ID, DevRunning); b.Image != "newer" || w.boxes.live() != 1 {
		t.Fatalf("its old image is gone: %+v", b)
	}
}

// TestCloneIsWholeOrNotThere: the clone goes to a folder of its own first, so one
// that a restart cut off is not taken for a checkout.
func TestCloneIsWholeOrNotThere(t *testing.T) {
	w := newDevWorld(t)
	w.wait(w.create("usr_a", DevboxCreate{}).ID, DevRunning)
	clone, move := -1, -1
	for i, s := range w.boxes.scripts() {
		if strings.Contains(s, " clone ") {
			clone = i
			if !strings.HasSuffix(strings.TrimSpace(s), "'/workspaces/.kild/clone'") || !strings.Contains(s, "rm -rf /workspaces/.kild/clone") {
				t.Fatalf("clones straight into the checkout: %q", s)
			}
		}
		if strings.Contains(s, "mv ") && strings.HasSuffix(s, " /workspaces/.kild/clone /workspaces/web") {
			move = i
		}
	}
	if clone < 0 || move != clone+1 {
		t.Fatalf("clone %d, move %d", clone, move)
	}
}

// TestNothingIsMadeUnnamed: what is about to be made is in a stored record
// first, so a restart at any point leaves nothing that Delete does not find.
func TestNothingIsMadeUnnamed(t *testing.T) {
	w := newDevWorld(t)
	w.config("web", `{"image": "x", "mounts": ["source=cache,target=/cache,type=volume"]}`)
	bad := ""
	w.boxes.createErr = func(req sandbox.SandboxCreate) error { // holds the fake's lock: only the store may be asked
		if id := req.Metadata[MetaDevbox]; strings.HasPrefix(id, "prebuild") {
			if p, err := w.d.loadPrebuild(w.ctx, id); err != nil || p.SandboxID != req.ID || p.VolumeID != volID(id, "") {
				bad += fmt.Sprintf("prebuild %+v %v; ", p, err)
			}
		} else if r, err := w.d.load(w.ctx, w.st, id); err != nil || r.SandboxID != req.ID || len(r.Volumes) != len(req.Mounts) {
			bad += fmt.Sprintf("dev box %+v %v; ", r, err)
		}
		return nil
	}
	b := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevRunning)
	w.waitPrebuild(w.prebuild("main").ID, PrebuildReady)
	if bad != "" {
		t.Fatal(bad)
	}
	if !w.vol.has(volID(b.ID, "cache")) || w.vol.sizes[volID(b.ID, "cache")] != uint64(b.DiskBytes) { //nolint:gosec // positive
		t.Fatalf("a mounts volume has the dev box's limit: %v", w.vol.sizes)
	}
}

// TestPrebuildsLeaveNothing: failed prebuilds keep nothing but the newest
// message, deleting takes the mounts volumes too, and what could not be deleted
// is tried again.
func TestPrebuildsLeaveNothing(t *testing.T) {
	w := newDevWorld(t)
	l := w.lossy()
	w.config("web", `{"image": "x", "mounts": ["source=cache,target=/cache,type=volume"], "onCreateCommand": "npm ci"}`)
	ready := w.waitPrebuild(w.prebuild("main").ID, PrebuildReady)
	if !w.vol.has(extraVolID(ready.ID, "cache")) {
		t.Fatal("no mounts volume")
	}
	w.boxes.mu.Lock()
	w.boxes.exit["npm ci"] = 1
	w.boxes.mu.Unlock()
	var last *Prebuild
	for range 3 {
		last = w.waitPrebuild(w.prebuild("main").ID, PrebuildFailed)
	}
	w.d.wg.Wait()
	list, err := w.d.Prebuilds(w.ctx, w.env.ProjectID)
	must(t, err)
	if len(list) != 2 || list[0].ID != last.ID || list[1].ID != ready.ID || w.boxes.live() != 0 || len(w.vol.vols) != 2 {
		t.Fatalf("%d prebuilds, %d sandboxes, volumes %v", len(list), w.boxes.live(), w.vol.vols)
	}

	// Its sandbox cannot be deleted (as after a restart, before the backend is up).
	l.now(func() { l.del = errDelete })
	last = w.waitPrebuild(w.prebuild("main").ID, PrebuildFailed)
	w.d.wg.Wait()
	if last, err = w.d.GetPrebuild(w.ctx, last.ID); err != nil || last.SandboxID == "" {
		t.Fatalf("forgotten: %+v %v", last, err)
	}
	l.now(func() { l.del = nil })
	w.d.Probe(w.ctx)
	if last, err = w.d.GetPrebuild(w.ctx, last.ID); err != nil || last.holds() || w.boxes.live() != 0 {
		t.Fatalf("still there: %+v %v", last, err)
	}

	// The branch is not prebuilt any more: nothing would ever replace them.
	for _, targets := range [][]PrebuildTarget{{{Repository: "acme/web", Branch: "main"}}, {}} {
		_, err = w.d.SetPrebuildSettings(w.ctx, w.env, PrebuildConfig{Targets: targets})
		must(t, err)
	}
	w.d.wg.Wait()
	if list, _ = w.d.Prebuilds(w.ctx, w.env.ProjectID); len(list) != 0 || len(w.vol.vols) != 0 || len(w.vol.snaps) != 0 {
		t.Fatalf("%d prebuilds, volumes %v, snapshots %v", len(list), w.vol.vols, w.vol.snaps)
	}
	if _, err := w.d.RequestPrebuild(w.ctx, w.env, PrebuildTarget{Repository: "acme/web", Branch: "--upload-pack=x y"}, ""); problemCode(err) != "invalid" {
		t.Fatalf("a branch that is none: %v", err)
	}
}

// TestNoVolumeLosesNothing: without a volume driver the sandbox has the only copy
// of the files, so nothing but Rebuild and Delete may delete it.
func TestNoVolumeLosesNothing(t *testing.T) {
	w := newDevWorld(t)
	w.d.VolumeDriver = func(context.Context, string) (string, error) { return "", nil }
	l := w.lossy()
	b := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevRunning)
	if !w.boxes.creates[0].OnlyCopy || b.VolumeDriver != "" {
		t.Fatalf("%+v", w.boxes.creates[0])
	}
	w.boxes.set(b.SandboxID, func(sb *sandbox.Sandbox) { sb.CanCheckpoint = false })
	l.now(func() { l.pause = fails(sandbox.StateRunning, errCannot) })
	if _, err := w.d.Stop(w.ctx, w.env, b.ID); problemCode(err) != "only_copy" || !strings.Contains(err.Error(), "Push your work") {
		t.Fatalf("stop: %v", err)
	}
	if got := w.wait(b.ID, DevRunning); got.SandboxID != b.SandboxID || w.boxes.live() != 1 {
		t.Fatalf("stopping deleted its files: %+v", got)
	}
	l.now(func() { l.pause, l.resume = nil, fails(sandbox.StatePaused, errNo) })
	_, err := w.d.Stop(w.ctx, w.env, b.ID)
	must(t, err)
	_, err = w.d.Start(w.ctx, w.env, b.ID)
	must(t, err)
	if got := w.wait(b.ID, DevStopped, DevRunning); got.SandboxID != b.SandboxID || !strings.Contains(got.Message, "Rebuild sets it up from the repository, without your changes") {
		t.Fatalf("a start that failed deleted its files: %+v", got)
	}
	must(t, w.boxes.Delete(w.ctx, b.SandboxID)) // gone for good
	w.boxes.mu.Lock()
	w.boxes.cloned = false
	w.boxes.mu.Unlock()
	_, err = w.d.Start(w.ctx, w.env, b.ID)
	must(t, err)
	if got := w.wait(b.ID, DevRunning); !strings.Contains(got.Notice, "not pushed are lost") {
		t.Fatalf("notice: %q", got.Notice)
	}
}

// TestSetupIsNotIdle: a command that runs for long keeps its sandbox up, and
// one that prints without end is not kept in memory.
func TestSetupIsNotIdle(t *testing.T) {
	w := newDevWorld(t)
	w.config("web", `{"image": "x", "postCreateCommand": "make"}`)
	b := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevRunning)
	if n := len(w.boxes.attached); n == 0 || w.boxes.attached[n-1] != b.SandboxID {
		t.Fatalf("attached: %v", w.boxes.attached)
	}
	w.set(SetDevLogLines.Key, 100)
	r, err := w.d.load(w.ctx, w.st, b.ID)
	must(t, err)
	r.Log = nil
	x := &devRun{d: w.d, ctx: w.ctx, env: w.env, gen: r.Gen, r: r, flushed: time.Now()}
	x.output("stdout", []byte("half a "))
	x.output("stdout", []byte("line\nnext\n"))
	x.output("stdout", []byte("end"))
	x.logf("own")
	if got := strings.Join(x.r.Log, "|"); got != "half a line|next|end|own" {
		t.Fatalf("lines cut by the chunks they came in: %q", got)
	}
	for range 100 {
		x.output("stdout", []byte(strings.Repeat("y\n", 50)))
		x.output("stderr", []byte(strings.Repeat("é", 5000)))
	}
	if len(x.r.Log) > 250 || cap(x.r.Log) > 1000 {
		t.Fatalf("%d lines held, room for %d", len(x.r.Log), cap(x.r.Log))
	}
	for _, s := range x.r.Log {
		if len(s) > maxLogLine {
			t.Fatalf("a line of %d", len(s))
		}
	}
}

// TestWorkspaceFolder: a folder inside the repository is opened without taking
// it for the repository, and one off the volume is refused.
func TestWorkspaceFolder(t *testing.T) {
	w := newDevWorld(t)
	w.config("web", `{"image": "x", "workspaceFolder": "/workspaces/${localWorkspaceFolderBasename}/apps/site/", "postCreateCommand": "make ${containerWorkspaceFolder}", "features": {"./tool": {}}}`)
	w.boxes.files["/workspaces/web/.devcontainer/tool/devcontainer-feature.json"] = `{"id": "tool"}`
	b := w.create("usr_a", DevboxCreate{Branch: "main"})
	for range 2 { // and after a rebuild
		if b = w.wait(b.ID, DevRunning); b.Folder != "/workspaces/web/apps/site" || b.Config.Path == "" {
			t.Fatalf("%+v", b)
		}
		_, err := w.d.Rebuild(w.ctx, w.env, b.ID)
		must(t, err)
	}
	w.wait(b.ID, DevRunning)
	if !w.boxes.ran("make /workspaces/web/apps/site") {
		t.Fatal("containerWorkspaceFolder is workspaceFolder")
	}
	w.waitPrebuild(w.prebuild("main").ID, PrebuildReady)
	if b = w.wait(w.create("usr_b", DevboxCreate{Branch: "main"}).ID, DevRunning); b.Prebuild == "" || b.Folder != "/workspaces/web/apps/site" {
		t.Fatalf("from a prebuild: %+v", b)
	}
	for _, bad := range []string{"/workspaces/../etc", "/workspaces", "/workspaces/.kild/x", "/srv/app"} {
		w2 := newDevWorld(t)
		w2.config("web", `{"image": "x", "workspaceFolder": "`+bad+`"}`)
		if b := w2.wait(w2.create("usr_a", DevboxCreate{}).ID, DevSetupFailed, DevRunning); !strings.Contains(b.Message, "workspaceFolder") || b.Folder != "/workspaces/web" {
			t.Errorf("%s: %+v", bad, b)
		}
	}
}

// TestHostRequirements: they size a dev box whose owner asked for nothing, as
// far as the limits allow, and never over what its owner asked for.
func TestHostRequirements(t *testing.T) {
	w := newDevWorld(t)
	w.config("web", `{"image": "x", "containerEnv": {"MODE": "dev"}, "hostRequirements": {"cpus": 64, "memory": "6gb", "storage": "100gb"}}`)
	b := w.wait(w.create("usr_a", DevboxCreate{Branch: "main"}).ID, DevRunning)
	cpu, _ := sandbox.Largest(w.cfg, w.env.chain())
	if b.CPU != cpu || b.MemoryBytes != 6<<30 || b.DiskBytes != 20<<30 || w.vol.sizes[volID(b.ID, "")] != 20<<30 {
		t.Fatalf("%g CPUs, %s, disk %s, volume %d", b.CPU, gibs(b.MemoryBytes), gibs(b.DiskBytes), w.vol.sizes[volID(b.ID, "")])
	}
	_, log, _ := w.d.Get(w.ctx, b.ID)
	if all := strings.Join(log, "\n"); !strings.Contains(all, "sandbox.cpu.max") || !strings.Contains(all, "devbox.disk.max") {
		t.Fatalf("log: %s", all)
	}
	w.set(SetDevUserDisk.Key, 35<<30)
	if b2 := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevRunning); b2.DiskBytes != 15<<30 {
		t.Fatalf("over the person's disk: %s", gibs(b2.DiskBytes))
	}
	asked := w.wait(w.create("usr_b", DevboxCreate{CPU: 1, MemoryBytes: 1 << 30, DiskBytes: 2 << 30}).ID, DevRunning)
	if asked.CPU != 1 || asked.MemoryBytes != 1<<30 || asked.DiskBytes != 2<<30 {
		t.Fatalf("what its owner asked for: %+v", asked)
	}

	// A prebuild's configuration counts from the first start.
	w.waitPrebuild(w.prebuild("main").ID, PrebuildReady)
	n := len(w.boxes.creates)
	w.wait(w.create("usr_c", DevboxCreate{Branch: "main"}).ID, DevRunning)
	if c := w.boxes.creates[n]; c.Snapshot == "" || c.Env["MODE"] != "dev" || c.MemoryBytes != 6<<30 {
		t.Fatalf("from a prebuild: %+v", c)
	}
}

// TestFailedSetupCounts: a dev box whose setup failed has a sandbox with shells,
// so it takes one of the slots until it is stopped.
func TestFailedSetupCounts(t *testing.T) {
	w := newDevWorld(t)
	w.set(SetDevMaxRunning.Key, 1)
	w.config("web", `{"image": "x", "onCreateCommand": "npm ci"}`)
	w.boxes.exit["npm ci"] = 1
	b := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevSetupFailed)
	if _, err := w.d.Create(w.ctx, w.env, "usr_a", DevboxCreate{Repository: "acme/web"}); problemCode(err) != "quota_running" {
		t.Fatalf("%v", err)
	}
	_, err := w.d.Stop(w.ctx, w.env, b.ID)
	must(t, err)
	w.create("usr_a", DevboxCreate{})
}

// TestRebuildThatFailedIsNotRunning: stopping and starting a dev box whose
// rebuild failed goes on with the setup, it does not call it ready.
func TestRebuildThatFailedIsNotRunning(t *testing.T) {
	w := newDevWorld(t)
	w.config("web", `{"image": "x", "onCreateCommand": "npm ci"}`)
	b := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevRunning)
	w.boxes.mu.Lock()
	w.boxes.exit["npm ci"] = 1
	w.boxes.mu.Unlock()
	_, err := w.d.Rebuild(w.ctx, w.env, b.ID)
	must(t, err)
	w.wait(b.ID, DevSetupFailed)
	_, err = w.d.Stop(w.ctx, w.env, b.ID)
	must(t, err)
	_, err = w.d.Start(w.ctx, w.env, b.ID)
	must(t, err)
	if got := w.wait(b.ID, DevSetupFailed, DevRunning); got.State != DevSetupFailed {
		t.Fatalf("%+v", got)
	}
}

// TestEditorKey: the editor asks for a key of its own, since a dev box on an
// environment's network is in reach of everything there; and a failing
// command's output stays out of the message when it may hold a service's secrets.
func TestEditorKey(t *testing.T) {
	w := newDevWorld(t)
	b := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevRunning)
	key := ""
	for _, e := range w.boxes.execs {
		key += e.Env["KILD_IDE_TOKEN"]
	}
	got, _, err := w.d.Get(w.ctx, b.ID)
	must(t, err)
	if len(key) != 48 || got.EditorKey != key || !strings.Contains(SetDevIDECommand.Get(w.cfg, w.env.chain()), `--connection-token "$KILD_IDE_TOKEN"`) {
		t.Fatalf("key %q, shown %q", key, got.EditorKey)
	}

	w.vars = map[string]string{"DATABASE_URL": "postgres://secret"}
	w.config("web", `{"image": "x", "postCreateCommand": "printenv"}`)
	w.boxes.mu.Lock()
	w.boxes.exit["printenv"] = 1
	w.boxes.mu.Unlock()
	b = w.wait(w.create("usr_a", DevboxCreate{Attach: true, Service: "res_db"}).ID, DevSetupFailed)
	if strings.Contains(b.Message, "boom") || !strings.Contains(b.Message, "the setup log has its output") {
		t.Fatalf("%q", b.Message)
	}
}

// TestHostileReferences: what a repository names is what is checked.
func TestHostileReferences(t *testing.T) {
	allow := []string{"ghcr.io/devcontainers/features/*"}
	for _, ref := range []string{"ghcr.io/devcontainers/features/../../evil/x:1", "ghcr.io/devcontainers/features/%2e%2e/%2e%2e/evil/x:1", "ghcr.io/devcontainers/features/x?y=1", "ghcr.io/devcontainers/features/x#1"} {
		if allowed(ref, allow) {
			t.Errorf("%s gets around devbox.features.allow", ref)
		}
	}
	for _, body := range []string{`{"dockerFile": "../../x/Dockerfile"}`, `{"dockerFile": "Dockerfile", "context": "../.."}`, `{"build": {"dockerfile": "Dockerfile", "context": "../.."}}`} {
		if _, err := ParseDevcontainer(".devcontainer/devcontainer.json", []byte(body), DevVars{}); err == nil || !strings.Contains(err.Error(), "inside the repository") {
			t.Errorf("%s: %v", body, err)
		}
	}
	if id := extraVolID("devbox_1", "___"); id == volID("devbox_1", "") {
		t.Error("a mounts entry gets the volume with the checkout")
	}
}

// TestCreateSaysWhenItStays: a dev box that could neither start nor be deleted
// is not left as one that still starts.
func TestCreateSaysWhenItStays(t *testing.T) {
	w := newDevWorld(t)
	l := w.lossy()
	l.now(func() { l.vol = connect.NewError(connect.CodeUnavailable, errors.New("busy")) })
	w.boxes.createErr = func(sandbox.SandboxCreate) error {
		return problem(409, "no_backend", "No sandbox backend", "Add c/gvisor.")
	}
	if _, err := w.d.Create(w.ctx, w.env, "usr_a", DevboxCreate{Repository: "acme/web"}); problemCode(err) != "no_backend" {
		t.Fatalf("%v", err)
	}
	list, err := w.d.List(w.ctx, w.env.ProjectID, "")
	must(t, err)
	for _, b := range list {
		if b.State == DevCreating {
			t.Fatalf("%+v", b)
		}
	}
}
