package microvm

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	guestv1 "github.com/lu2000luk/kild/gen/kild/guest/v1"
)

// savedGuest answers as kild-init around a snapshot and keeps what it was told.
type savedGuest struct {
	vm *fakeVM

	mu    sync.Mutex
	told  []string // the kinds of messages, in order, without pings and clocks
	renew []*guestv1.Renew
	conf  []*guestv1.Configure
	warm  []*guestv1.WarmUp
	still bool

	deaf    int // connections that are taken and never answered, after a resume
	refuse  string
	warmed  *guestv1.WarmedUp
	outputs int
}

func (g *savedGuest) note(kind string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.told = append(g.told, kind)
}

func (g *savedGuest) heard() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return strings.Join(g.told, " ")
}

func (g *savedGuest) serve(p *peer, o *guestv1.Open) {
	if o.GetOutput() != nil {
		g.mu.Lock()
		still := g.still
		if !still {
			g.outputs++
		}
		g.mu.Unlock()
		if still {
			_ = p.send(fail(connect.CodeUnavailable, "try again in a moment"))
			return
		}
		p.opened(1)
		_, _ = io.Copy(io.Discard, p.r) // open until somebody cuts it
		return
	}
	g.mu.Lock()
	deaf := g.vm.resumed.Load() > 0 && g.deaf > 0
	if deaf {
		g.deaf--
	}
	g.mu.Unlock()
	if deaf {
		p.opened(1)
		_, _ = io.Copy(io.Discard, p.r)
		return
	}
	p.behave(g.vm, func(m *guestv1.ToGuest) bool {
		switch m := m.Msg.(type) {
		case *guestv1.ToGuest_Configure:
			g.note("configure")
			g.mu.Lock()
			g.conf = append(g.conf, m.Configure)
			g.mu.Unlock()
		case *guestv1.ToGuest_Prepare:
			g.note("prepare")
		case *guestv1.ToGuest_Start:
			g.note("start")
		case *guestv1.ToGuest_Quiesce:
			g.note("quiesce")
			g.mu.Lock()
			g.still = g.refuse == ""
			g.mu.Unlock()
			_ = p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_Quiesced{Quiesced: &guestv1.Quiesced{Error: g.refuse}}})
			return true
		case *guestv1.ToGuest_Renew:
			g.note("renew")
			g.mu.Lock()
			g.still = false
			g.renew = append(g.renew, m.Renew)
			g.mu.Unlock()
			_ = p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_Renewed{Renewed: &guestv1.Renewed{}}})
			return true
		case *guestv1.ToGuest_WarmUp:
			g.note("warmup")
			g.mu.Lock()
			g.warm = append(g.warm, m.WarmUp)
			w := g.warmed
			g.mu.Unlock()
			if w == nil {
				w = &guestv1.WarmedUp{}
			}
			_ = p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_WarmedUp{WarmedUp: w}})
			return true
		}
		return false
	})
}

func snapFile(t *testing.T) *vmFile {
	v := testVMFile(t)
	v.Volumes, v.SaveMs, v.HookMs, v.WarmupMs, v.SnapDir = nil, 5000, 5000, 5000, t.TempDir()
	return v
}

func (r *vmRun) save(exit bool) error {
	c := make(chan error, 1)
	r.s.requests <- request{Op: "save", Exit: exit, reply: c}
	return <-c
}

// outputIs waits until the output was asked for n times.
func (g *savedGuest) outputIs(t *testing.T, n int) {
	t.Helper()
	has := 0
	for range 500 {
		g.mu.Lock()
		has = g.outputs
		g.mu.Unlock()
		if has == n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the output was asked for %d times, not %d", has, n)
}

// TestSessionSave: a workload that is saved and runs on. Its first connection
// after that is one the VM forgets, as Firecracker's virtio reset does it.
func TestSessionSave(t *testing.T) {
	g := &savedGuest{vm: newFakeVM(), deaf: 1}
	r := started(t, snapFile(t), fakeGuest(t, g.serve), g.vm, nil)
	g.vm.save = func(_ context.Context, exit bool) error {
		if exit || !strings.HasSuffix(g.heard(), "quiesce") {
			t.Errorf("saved with exit=%v after %q", exit, g.heard())
		}
		return nil
	}
	g.outputIs(t, 1)
	if err := r.save(false); err != nil {
		t.Fatal(err)
	}
	if got := g.heard(); got != "configure prepare start quiesce renew" {
		t.Fatal(got)
	}
	if n := g.renew[0]; !n.SameVm || len(n.Entropy) < 32 || n.MachineId != "" || time.Since(time.Unix(0, n.UnixNs)).Abs() > time.Minute {
		t.Fatalf("renew: %v", n)
	}
	if err := r.ask("state", 0); err != nil {
		t.Fatal("it does not run on:", err)
	}
	g.outputIs(t, 2) // over a connection from after the snapshot
	if err := r.ask("kill", 15); err != nil {
		t.Fatal(err)
	}
	if e := r.ended(t); e.Code != 128+15 {
		t.Fatalf("%+v", e)
	}
}

func TestSessionPause(t *testing.T) {
	g := &savedGuest{vm: newFakeVM()}
	r := started(t, snapFile(t), fakeGuest(t, g.serve), g.vm, nil)
	if err := r.save(true); err != nil {
		t.Fatal(err)
	}
	if e := r.ended(t); e.Code != 128+sigkill || e.Message != "" {
		t.Fatalf("%+v", e)
	}
	if g.vm.resumed.Load() != 0 {
		t.Fatal("it was let go on after it was saved")
	}
}

// TestSessionSaveFails: whatever goes wrong with a save, the workload runs on.
func TestSessionSaveFails(t *testing.T) {
	g := &savedGuest{vm: newFakeVM(), refuse: "one of its processes waits for a disk"}
	r := started(t, snapFile(t), fakeGuest(t, g.serve), g.vm, nil)
	if err := r.save(true); err == nil || !strings.Contains(err.Error(), "waits for a disk") {
		t.Fatal(err)
	}
	g.mu.Lock()
	g.refuse = ""
	g.mu.Unlock()
	g.vm.save = func(context.Context, bool) error { return errors.New("the disk is full") }
	if err := r.save(true); err == nil || !strings.Contains(err.Error(), "the disk is full") {
		t.Fatal(err)
	}
	if err := r.ask("state", 0); err != nil {
		t.Fatal(err)
	}
	if g.vm.resumed.Load() != 1 {
		t.Fatal("it stands still")
	}
}

// TestSaveLimit: a save that whoever asked does not wait for any longer is given
// up, and the workload runs on: they take it for running.
func TestSaveLimit(t *testing.T) {
	g := &savedGuest{vm: newFakeVM()}
	r := started(t, snapFile(t), fakeGuest(t, g.serve), g.vm, nil)
	g.vm.save = func(ctx context.Context, _ bool) error { <-ctx.Done(); return ctx.Err() }
	c := make(chan error, 1)
	begun := time.Now()
	r.s.requests <- request{Op: "save", Exit: true, Limit: 200, reply: c}
	if err := <-c; err == nil || !strings.Contains(err.Error(), "within 200ms") || !strings.Contains(err.Error(), "sandbox.save_timeout") {
		t.Fatal(err)
	}
	if took := time.Since(begun); took > 4*time.Second {
		t.Fatalf("given up after %s", took)
	}
	if err := r.ask("state", 0); err != nil || g.vm.resumed.Load() != 1 {
		t.Fatal("it does not run on:", err)
	}
}

// TestResumeMark: from the moment a workload goes on with the disk of its
// snapshot, the snapshot says so. Before that its memory is still good.
func TestResumeMark(t *testing.T) {
	g := &savedGuest{vm: newFakeVM()}
	v := snapFile(t)
	v.Load = &load{Mark: filepath.Join(t.TempDir(), snapBegun)}
	s := newSession(v, fakeGuest(t, g.serve), g.vm, io.Discard, io.Discard)
	if _, err := s.boot(nil); err != nil {
		t.Fatal(err)
	}
	if exists(v.Load.Mark) || g.vm.resumed.Load() != 0 {
		t.Fatal("used before it went on")
	}
	r := &vmRun{s: s, end: make(chan endFile, 1)}
	go func() { r.end <- s.run() }()
	if err := r.ask("start", 0); err != nil || !exists(v.Load.Mark) {
		t.Fatal("it went on without a mark:", err)
	}
	// Without the mark nobody would know, so it does not go on.
	g = &savedGuest{vm: newFakeVM()}
	v.Load.Mark = filepath.Join(t.TempDir(), "gone", snapBegun)
	s = newSession(v, fakeGuest(t, g.serve), g.vm, io.Discard, io.Discard)
	if _, err := s.boot(nil); err != nil {
		t.Fatal(err)
	}
	r = &vmRun{s: s, end: make(chan endFile, 1)}
	go func() { r.end <- s.run() }()
	if err := r.ask("start", 0); err == nil || g.vm.resumed.Load() != 0 {
		t.Fatal("it went on:", err)
	}
}

func TestKillDuringSave(t *testing.T) {
	g := &savedGuest{vm: newFakeVM()}
	r := started(t, snapFile(t), fakeGuest(t, g.serve), g.vm, nil)
	saving := make(chan struct{})
	g.vm.save = func(context.Context, bool) error {
		close(saving)
		<-g.vm.gone
		return errors.New("firecracker is gone")
	}
	done := make(chan error, 1)
	go func() { done <- r.save(false) }()
	<-saving
	if err := r.save(false); err == nil || !strings.Contains(err.Error(), "right now") {
		t.Fatal("a second save:", err)
	}
	if err := r.ask("kill", sigkill); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("a save of a VM that was killed worked")
	}
	if e := r.ended(t); e.Code != 128+sigkill || e.Message != "" {
		t.Fatalf("%+v", e)
	}
}

// TestSessionTemplate: a copy of a template is somebody of its own before it
// gets its workload, and two copies never the same one.
func TestSessionTemplate(t *testing.T) {
	seen := map[string]bool{}
	for range 2 {
		g := &savedGuest{vm: newFakeVM()}
		v := snapFile(t)
		v.Load = &load{Template: true, Machine: newID(), BootID: newUUID()}
		v.Hook = []string{"/hook"}
		started(t, v, fakeGuest(t, g.serve), g.vm, nil)
		if got := g.heard(); got != "renew configure prepare warmup start" {
			t.Fatal(got)
		}
		n := g.renew[0]
		if !n.Template || n.SameVm || n.MachineId != v.Load.Machine || n.BootId != v.Load.BootID || g.warm[0].Args[0] != "/hook" {
			t.Fatalf("%v", n)
		}
		for _, s := range []string{string(n.Entropy), n.MachineId, n.BootId} {
			if len(s) < 32 || seen[s] {
				t.Fatalf("%q was used before", s)
			}
			seen[s] = true
		}
	}
}

func TestHookFails(t *testing.T) {
	g := &savedGuest{vm: newFakeVM(), warmed: &guestv1.WarmedUp{Code: 3, Output: "no license\n"}}
	v := snapFile(t)
	v.Load, v.Hook = &load{Template: true}, []string{"/hook", "x"}
	s := newSession(v, fakeGuest(t, g.serve), g.vm, io.Discard, io.Discard)
	if _, err := s.boot(nil); err != nil {
		t.Fatal(err)
	}
	r := &vmRun{s: s, end: make(chan endFile, 1)}
	go func() { r.end <- s.run() }()
	if err := r.ask("start", 0); err == nil || err.Error() != "the resume hook `/hook x` ended with exit code 3. It wrote: no license" {
		t.Fatal(err)
	}
	if e := r.ended(t); e.Code == 0 || strings.Contains(g.heard(), "start") {
		t.Fatalf("%+v after %s", e, g.heard())
	}
}

// TestSessionResume: a workload goes on from its memory, with the network it has now.
func TestSessionResume(t *testing.T) {
	g := &savedGuest{vm: newFakeVM(), deaf: 2}
	v := snapFile(t)
	b, err := proto.Marshal(&guestv1.Configure{Hostname: "box", Env: []string{"A=1"}, Args: []string{"/app"}})
	if err != nil {
		t.Fatal(err)
	}
	v.Configure, v.Hook = b, []string{"/hook"}
	v.Load = &load{Boot: bootFile{UID: 7, Kernel: "6.18.70"}}
	s := newSession(v, fakeGuest(t, g.serve), g.vm, io.Discard, io.Discard)
	boot, err := s.boot(&guestNet{Dev: "eth0", MAC: "02:00:00:00:00:07", MTU: 1420})
	if err != nil || boot.UID != 7 {
		t.Fatal(boot, err)
	}
	if g.vm.resumed.Load() != 0 {
		t.Fatal("it runs before it was started")
	}
	r := &vmRun{s: s, end: make(chan endFile, 1)}
	go func() { r.end <- s.run() }()
	t.Cleanup(g.vm.Kill)
	if err := r.ask("start", 0); err != nil {
		t.Fatal(err)
	}
	if got := g.heard(); got != "renew" {
		t.Fatal(got)
	}
	if n := g.renew[0]; n.Template || n.SameVm || n.Hostname != "box" || n.Network.GetMac() != "02:00:00:00:00:07" || n.Env[0] != "A=1" || n.Hook[0] != "/hook" || n.MachineId != "" {
		t.Fatalf("%v", n)
	}
	if err := r.ask("state", 0); err != nil {
		t.Fatal(err)
	}
}

// TestSessionHold: a VM waits, and gets its workload later.
func TestSessionHold(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"booted", "configure prepare warmup quiesce renew configure prepare start"},
		{"from a template", "renew configure prepare start"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &savedGuest{vm: newFakeVM()}
			v := snapFile(t)
			v.Hold, v.Warmup = true, []string{"/warm"}
			if tc.name != "booted" {
				v.Load = &load{Template: true, Machine: newID(), BootID: newUUID(), Boot: bootFile{Kernel: "x"}}
			}
			later := *v
			config := filepath.Join(t.TempDir(), "vm.json")
			var err error
			if later.Configure, err = proto.Marshal(&guestv1.Configure{Args: []string{"/app"}, Env: []string{"KEY=secret"}}); err != nil {
				t.Fatal(err)
			}
			r := started(t, v, fakeGuest(t, g.serve), g.vm, func(s *session) { s.config = config })
			if err := r.ask("state", 0); err != nil {
				t.Fatal("it does not wait:", err)
			}
			if err := writeJSON(config, later); err != nil {
				t.Fatal(err)
			}
			if err := r.ask("claim", 0); err != nil {
				t.Fatal(err)
			}
			if got := g.heard(); got != tc.want {
				t.Fatal(got)
			}
			if c := g.conf[len(g.conf)-1]; c.Env[0] != "KEY=secret" {
				t.Fatalf("%v", c)
			}
			if tc.name == "booted" && len(g.conf[0].Env) > 0 {
				t.Fatal("it had the workload's variables before it was the workload's")
			}
			if err := r.ask("claim", 0); err == nil {
				t.Fatal("claimed twice")
			}
		})
	}
	t.Run("nobody wants it", func(t *testing.T) {
		g := &savedGuest{vm: newFakeVM()}
		v := snapFile(t)
		v.Hold = true
		r := started(t, v, fakeGuest(t, g.serve), g.vm, nil)
		if err := r.ask("kill", 15); err != nil {
			t.Fatal(err)
		}
		if e := r.ended(t); e.Message != "" {
			t.Fatalf("%+v", e)
		}
	})
}

func TestWarmupTimeout(t *testing.T) {
	g := &savedGuest{vm: newFakeVM(), warmed: &guestv1.WarmedUp{TimedOut: true, Code: 137}}
	v := snapFile(t)
	v.Hold, v.Warmup, v.WarmupMs = true, []string{"npm", "ci"}, 1500
	s := newSession(v, fakeGuest(t, g.serve), g.vm, io.Discard, io.Discard)
	if _, err := s.boot(nil); err == nil || err.Error() != "the warm-up `npm ci` did not end within 1.5s and was stopped. It wrote nothing" {
		t.Fatal(err)
	}
}

// The dashboard offers to resume without the memory when a refusal says so.
func TestFilesKeptIsWhatTheWebLooksFor(t *testing.T) {
	web, err := os.ReadFile("../../../web/src/sandboxes/logic.ts")
	if err != nil {
		t.Fatal(err)
	}
	const words = "from its files instead"
	if !strings.Contains(string(web), words) || !strings.Contains(filesKept, words) {
		t.Errorf("%q is not in both: %q", words, filesKept)
	}
}

// TestSnapshotHostKeyChange: what saved memory needs is all in the key, and nothing that changes by itself is.
func TestSnapshotHostKeyChange(t *testing.T) {
	const cpu = "processor\t: 0\nvendor_id\t: GenuineIntel\ncpu family\t: 6\nmodel\t\t: 143\nmodel name\t: Intel(R) Xeon(R) Gold 6430\nstepping\t: 8\nmicrocode\t: 0x2b\ncpu MHz\t\t: 2100.000\nflags\t\t: fpu vme avx512f\n\nprocessor\t: 1\nvendor_id\t: GenuineIntel\n"
	const kernel = "6.12.30 #1 SMP Debian"
	key := hostKey(cpu, kernel, "firecracker-v1.19.0", "")
	if !strings.HasPrefix(key, "Intel(R) Xeon(R) Gold 6430, Linux 6.12.30, firecracker-v1.19.0, ") {
		t.Fatal(key)
	}
	if same := hostKey(strings.Replace(cpu, "2100.000", "3400.123", 1), kernel, "firecracker-v1.19.0", ""); same != key {
		t.Fatal("the processor's speed is in the key")
	}
	for name, other := range map[string]string{
		"model":       hostKey(strings.Replace(cpu, "143", "207", 1), kernel, "firecracker-v1.19.0", ""),
		"flags":       hostKey(strings.Replace(cpu, " avx512f", "", 1), kernel, "firecracker-v1.19.0", ""),
		"kernel":      hostKey(cpu, "6.12.31 #1 SMP Debian", "firecracker-v1.19.0", ""),
		"its build":   hostKey(cpu, "6.12.30 #2 SMP Debian", "firecracker-v1.19.0", ""),
		"firecracker": hostKey(cpu, kernel, "firecracker-v1.20.0", ""),
		"template":    hostKey(cpu, kernel, "firecracker-v1.19.0", "T2"),
	} {
		if other == key {
			t.Errorf("another %s has the same key", name)
		}
	}
	arm := hostKey("processor\t: 0\nBogoMIPS\t: 50.00\nFeatures\t: fp asimd\nCPU implementer\t: 0x41\nCPU part\t: 0xd0c\n", kernel, "firecracker-v1.19.0", "")
	if !strings.HasPrefix(arm, "0xd0c, ") {
		t.Fatal(arm)
	}
}

func TestIdentities(t *testing.T) {
	if id := newID(); len(id) != 32 || strings.Trim(id, "0123456789abcdef") != "" {
		t.Fatal(id)
	}
	id := newUUID()
	if len(id) != 36 || id[14] != '4' || strings.Count(id, "-") != 4 || id == newUUID() {
		t.Fatal(id)
	}
}

// TestSnapshotFormat: a snapshot that is not there, is cut short or is of another release is no reason to fail badly.
func TestSnapshotFormat(t *testing.T) {
	dir := t.TempDir()
	if _, err := readSnapshot(dir); err == nil || !strings.Contains(err.Error(), "not on this machine any more") {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, snapMetaF), bytes.Repeat([]byte("{"), 9), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readSnapshot(dir); !errors.Is(err, errDamaged) {
		t.Fatal(err)
	}
	if err := writeJSON(filepath.Join(dir, snapMetaF), snapMeta{Format: 99}); err != nil {
		t.Fatal(err)
	}
	if _, err := readSnapshot(dir); err == nil || !strings.Contains(err.Error(), "another release") {
		t.Fatal(err)
	}
}
