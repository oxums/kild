package agent

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/emulation"
	"github.com/lu2000luk/kild/core/helpers"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// fakeKernel is a machine's list of handlers, which a reboot empties.
type fakeKernel struct {
	list    map[string]emulation.Handler
	broken  bool   // programs do not run, whatever is registered
	fails   string // nor with an emulator that has this in its path
	blocked *emulation.Problem
	added   int
	allowed []string
}

// emulatorOn is the emulator of a machine whose kernel is k and whose downloads come from dir.
func emulatorOn(t *testing.T, k *fakeKernel, state, dir, version string) *emulator {
	t.Helper()
	a := &Agent{cfg: config.NewResolver(nil, map[string]any{"agent.state.dir": state, "node.emulation.mirror": dir, "helpers.retries": 0}), log: slog.New(slog.DiscardHandler)}
	e := newEmulator(a)
	a.emul = e
	files, archive := []string{}, bytes.Buffer{}
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	for _, x := range emulation.Others() {
		files = append(files, emulation.Binary(x))
		ok(t, tw.WriteHeader(&tar.Header{Name: emulation.Binary(x), Mode: 0o755, Size: int64(len(version)), Typeflag: tar.TypeReg}))
		_, err := tw.Write([]byte(version))
		ok(t, err)
	}
	ok(t, tw.Close())
	ok(t, gz.Close())
	sum := sha256.Sum256(archive.Bytes())
	name := "qemu-" + version + ".tar.gz"
	ok(t, os.MkdirAll(filepath.Join(dir, "example.com"), 0o755))
	ok(t, os.WriteFile(filepath.Join(dir, "example.com", name), archive.Bytes(), 0o600))
	e.helpers = helpers.New(helpers.Options{Config: a.cfg, Dir: filepath.Join(state, "emulation"), OS: "linux", Arch: runtime.GOARCH,
		Mirror: func() string { return setEmulationMirror.Get(a.cfg, config.Instance) },
		Manifest: &helpers.Manifest{Schema: 1, Helpers: []helpers.Helper{{Name: emulation.Helper, Version: version, Platforms: map[string]helpers.Artifact{
			"linux/" + runtime.GOARCH: {URL: "https://example.com/" + name, SHA256: hex.EncodeToString(sum[:]), Size: int64(archive.Len()), Unpacked: 64, Archive: "tar.gz", Files: files}}}}}})
	e.look = func() map[string]emulation.Handler { return k.list }
	e.blocked = func() *emulation.Problem { return k.blocked }
	e.register = func(arch, path string) error {
		if _, err := os.Stat(path); err != nil {
			return err // the kernel opens it now
		}
		k.added++
		k.list[arch] = emulation.Handler{Name: emulation.Name(arch), Interpreter: path, Enabled: true, Fix: true}
		return nil
	}
	e.unregister = func(arch string) error {
		if k.list[arch].Ours() {
			delete(k.list, arch)
		}
		return nil
	}
	e.works = func(_ context.Context, arch string) error {
		if k.broken || !k.list[arch].Usable() || k.fails != "" && strings.Contains(k.list[arch].Interpreter, k.fails) {
			return &emulation.Problem{Code: emulation.Proof, Err: errors.New("exec format error")}
		}
		return nil
	}
	e.version = func(context.Context, string) string { return "8.2.2" }
	e.allow = func(_ context.Context, arch string) error { k.allowed = append(k.allowed, arch); return nil }
	e.allowed = func(context.Context, string) bool { return true }
	return e
}

func code(err error) string {
	var p *emulation.Problem
	if errors.As(err, &p) {
		return p.Code
	}
	return ""
}

// One click, a reboot, an update of Kild, and off again.
func TestEmulationOnAndOff(t *testing.T) {
	ctx, state, mirror := t.Context(), t.TempDir(), t.TempDir()
	k := &fakeKernel{list: map[string]emulation.Handler{}}
	x := emulation.Others()[0]
	e := emulatorOn(t, k, state, mirror, "1.0")
	ok(t, e.set(ctx, x, true))
	if s := e.state(ctx, x, nil); !s.On || !s.Ours || !s.Wanted || s.Version != "1.0" || s.Problem != "" || !slices.Equal(k.allowed, []string{x}) {
		t.Fatalf("%+v, allowed %v", s, k.allowed)
	}

	// The kernel forgot it. The agent's start needs no network for it.
	clear(k.list)
	ok(t, os.RemoveAll(mirror))
	e = emulatorOn(t, k, state, t.TempDir(), "1.0")
	e.keep(ctx, true)
	if !k.list[x].Ours() {
		t.Fatal("after a reboot it is not back")
	}
	n := k.added
	e.keep(ctx, false)
	if k.added != n {
		t.Error("it was registered again although it was there")
	}

	// An update of Kild pins another QEMU: the start does not wait for it, also after a reboot, and the old one goes on until the new one is there.
	mirror = t.TempDir()
	e = emulatorOn(t, k, state, mirror, "2.0")
	log := &bytes.Buffer{}
	e.a.log = slog.New(slog.NewTextHandler(log, nil))
	clear(k.list)
	e.keep(ctx, true)
	if s := e.state(ctx, x, nil); !strings.Contains(k.list[x].Interpreter, "1.0") || !s.On || s.Version != "1.0" {
		t.Fatalf("the start did not use what is there: %+v, %+v", k.list[x], s)
	}
	archive := filepath.Join(mirror, "example.com", "qemu-2.0.tar.gz")
	ok(t, os.Rename(archive, archive+".away")) // no network
	n = k.added
	for range 3 {
		e.keep(ctx, false)
	}
	if s := e.state(ctx, x, nil); k.added != n || !s.On || s.Problem != "" || strings.Count(log.String(), "level=WARN") != 1 || strings.Contains(log.String(), "helpers fetch") {
		t.Fatalf("without the new one: registered %d times, %+v, log:\n%s", k.added-n, s, log)
	}
	clear(k.list) // and the kernel forgets it again, long before the next try
	e.keep(ctx, false)
	if !k.list[x].Usable() {
		t.Fatal("it waits for the network")
	}
	ok(t, e.set(ctx, x, true)) // the old one works, so this is no failure
	ok(t, os.Rename(archive+".away", archive))
	e.fine(x) // the time to wait is over
	k.fails = "2.0"
	e.keep(ctx, false)
	if !strings.Contains(k.list[x].Interpreter, "1.0") || e.troubled(x).err == nil {
		t.Fatalf("a new one that does not work: %+v", k.list[x])
	}
	k.fails = ""
	e.fine(x)
	e.keep(ctx, false)
	if !strings.Contains(k.list[x].Interpreter, "2.0") || e.troubled(x).err != nil || len(e.helpers.Installed(emulation.Helper)) != 1 {
		t.Fatalf("still the old one: %+v", k.list[x])
	}

	ok(t, e.set(ctx, x, false))
	if len(k.list) != 0 || len(e.wanted()) != 0 {
		t.Fatalf("after turning off: %v, wanted %v", k.list, e.wanted())
	}
	if _, err := os.Stat(e.path(x)); !os.IsNotExist(err) {
		t.Errorf("the download stays: %v", err)
	}
	e.keep(ctx, false)
	if len(k.list) != 0 {
		t.Error("it came back after it was turned off")
	}
}

// A handler that somebody else registered is used, and never changed or removed.
func TestEmulationOfSomebodyElse(t *testing.T) {
	ctx := t.Context()
	x := emulation.Others()[0]
	theirs := emulation.Handler{Name: "qemu-theirs", Interpreter: "/usr/bin/qemu-theirs", Enabled: true, Fix: true}
	k := &fakeKernel{list: map[string]emulation.Handler{x: theirs}}
	e := emulatorOn(t, k, t.TempDir(), filepath.Join(t.TempDir(), "nothing"), "1.0")
	ok(t, e.set(ctx, x, true))
	if s := e.state(ctx, x, nil); !s.On || s.Ours || s.Handler != "qemu-theirs" || s.Version != "8.2.2" || k.added != 0 {
		t.Fatalf("%+v, %d registered", s, k.added)
	}
	ok(t, e.set(ctx, x, false))
	if k.list[x] != theirs {
		t.Fatalf("it was changed: %+v", k.list[x])
	}
	// Without the flag F containers do not find it, so Kild registers its own beside it.
	theirs.Fix = false
	k.list[x] = theirs
	if s := e.state(ctx, x, nil); s.On {
		t.Fatalf("a handler that containers cannot use: %+v", s)
	}
	e = emulatorOn(t, k, t.TempDir(), t.TempDir(), "1.0")
	ok(t, e.set(ctx, x, true))
	if !k.list[x].Ours() {
		t.Fatalf("%+v", k.list[x])
	}
}

// What stands in the way is said with a code before anybody clicks, and nothing half done stays.
func TestEmulationTrouble(t *testing.T) {
	ctx, mirror := t.Context(), t.TempDir()
	x := emulation.Others()[0]
	k := &fakeKernel{list: map[string]emulation.Handler{}, blocked: &emulation.Problem{Code: emulation.Container}}
	e := emulatorOn(t, k, t.TempDir(), mirror, "1.0")
	if s := e.state(ctx, x, nil); s.On || s.Problem != emulation.Container {
		t.Errorf("in a container: %+v", s)
	}
	if c := code(e.set(ctx, x, true)); c != emulation.Container {
		t.Errorf("in a container: %q", c)
	}

	k.blocked, k.broken = nil, true
	if c := code(e.set(ctx, x, true)); c != emulation.Proof || len(k.list) != 0 || len(e.wanted()) != 0 || len(k.allowed) != 0 {
		t.Errorf("a program that does not run: %q, left %v, wanted %v, allowed %v", c, k.list, e.wanted(), k.allowed)
	}

	k.broken = false
	ok(t, os.WriteFile(filepath.Join(mirror, "example.com", "qemu-1.0.tar.gz"), []byte("something else"), 0o600))
	_, err := e.helpers.Remove(emulation.Helper)
	ok(t, err)
	if c := code(e.set(ctx, x, true)); c != emulation.Download || len(k.list) != 0 {
		t.Errorf("a download with another checksum: %q, %v", c, k.list)
	}

	// It was on, and nothing of it is left after a reboot without a network: the page says why, and it can be turned off.
	ok(t, e.want(x, true))
	e.keep(ctx, false)
	if s := e.state(ctx, x, nil); s.On || !s.Wanted || s.Problem != emulation.Download || strings.Contains(s.Detail, "helpers fetch") {
		t.Errorf("it cannot come back: %+v", s)
	}
	ok(t, e.set(ctx, x, false))
	if s := e.state(ctx, x, nil); s.Wanted || s.Problem != "" {
		t.Errorf("off: %+v", s)
	}

	// The list is a file: a broken one, or one with something else in it, turns nothing on.
	for _, text := range []string{"{", `["../../etc", "` + runtime.GOARCH + `", "amd65"]`} {
		ok(t, os.WriteFile(e.wantedPath(), []byte(text), 0o600))
		if w := e.wanted(); len(w) != 0 {
			t.Errorf("%s: %v", text, w)
		}
	}
}

// The call takes a processor from the list and nothing else.
func TestEmulationTakesOnlyAProcessor(t *testing.T) {
	k := &fakeKernel{list: map[string]emulation.Handler{}}
	s := &service{emulatorOn(t, k, t.TempDir(), t.TempDir(), "1.0").a}
	for _, a := range []containerv1.Architecture{0, 99, arch(runtime.GOARCH)} {
		if _, err := s.SetEmulation(t.Context(), connect.NewRequest(&agentv1.SetEmulationRequest{Architecture: a, On: true})); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%v: %v", a, err)
		}
	}
	res, err := s.GetEmulation(t.Context(), connect.NewRequest(&agentv1.GetEmulationRequest{}))
	if err != nil || len(res.Msg.Emulators) != 2 || k.added != 0 {
		t.Errorf("%v %v, %d registered", res, err, k.added)
	}
}
