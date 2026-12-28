package agent

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/emulation"
)

func handlers(t *testing.T) string {
	t.Helper()
	list, err := os.ReadDir(emulation.Dir)
	ok(t, err)
	var names []string
	for _, f := range list {
		names = append(names, f.Name())
	}
	return strings.Join(names, " ")
}

// The button on a real kernel, with the pinned QEMU: on, a reboot, a handler of
// somebody else, off (scripts/test-emulation.sh, which gives it the rights of the agent's unit).
func TestEmulationReal(t *testing.T) {
	if os.Getenv("KILD_TEST_EMULATION") == "" {
		t.Skip("it changes the kernel's list of emulators: sh scripts/test-emulation.sh")
	}
	ctx, state := t.Context(), t.TempDir()
	start := func() *emulator {
		a := &Agent{cfg: config.NewResolver(nil, map[string]any{"agent.state.dir": state}), log: slog.New(slog.NewTextHandler(os.Stderr, nil))}
		a.emul = newEmulator(a)
		a.emul.allow = func(context.Context, string) error { return nil }
		a.emul.allowed = func(context.Context, string) bool { return true }
		return a.emul
	}
	e := start()
	if p := e.blocked(); p != nil {
		t.Fatalf("this machine cannot emulate: %s: %v", p.Code, p.Err)
	}
	was := handlers(t)
	for _, x := range emulation.Others() {
		t.Run(x, func(t *testing.T) {
			if h := e.look()[x]; h.Usable() {
				t.Fatalf("%s is registered already (%s), so this would prove nothing", x, h.Name)
			}
			if e.works(ctx, x) == nil {
				t.Fatal("the program runs without an emulator")
			}
			ok(t, e.set(ctx, x, true))
			t.Cleanup(func() { _ = emulation.Unregister(emulation.Dir, x) })
			s := e.state(ctx, x, nil)
			if !s.Ours || s.Handler != emulation.Name(x) || s.Version == "" || s.Problem != "" || e.works(ctx, x) != nil {
				t.Fatalf("%+v", s)
			}
			entry, err := os.ReadFile(filepath.Join(emulation.Dir, emulation.Name(x)))
			ok(t, err)
			t.Logf("%s runs with QEMU %s:\n%s", x, s.Version, entry)
			// A container has its own files, without the emulator among them: the flag F is what makes this work.
			if out, err := exec.CommandContext(ctx, "docker", "run", "--rm", "--platform", "linux/"+x, os.Getenv("KILD_TEST_EMULATION_IMAGE"), "uname", "-m").CombinedOutput(); err != nil || !strings.Contains(string(out), strings.TrimPrefix(emulation.Binary(x), "qemu-")) {
				t.Errorf("a container: %v: %s", err, out)
			}

			// The kernel forgets at a reboot. A new agent has it back before it starts anything.
			ok(t, emulation.Unregister(emulation.Dir, x))
			if e.works(ctx, x) == nil {
				t.Fatal("it was not forgotten")
			}
			e = start()
			e.keep(ctx, true)
			ok(t, e.works(ctx, x))

			// Somebody else's handler, with the emulator somewhere else.
			dir, err := os.MkdirTemp("", "theirs-")
			ok(t, err)
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			ok(t, os.Chmod(dir, 0o755)) //nolint:gosec // its version is asked as nobody
			theirs := filepath.Join(dir, "qemu-theirs")
			copyFile(t, e.path(x), theirs)
			ok(t, e.set(ctx, x, false))
			if e.works(ctx, x) == nil || strings.Contains(handlers(t), emulation.Name(x)) {
				t.Fatal("it is still on after it was turned off")
			}
			name := "theirs-" + x
			field := func(key string) (out string) {
				for l := range strings.Lines(string(entry)) {
					if v, found := strings.CutPrefix(strings.TrimSpace(l), key+" "); found {
						for i := 0; i < len(v); i += 2 {
							out += `\x` + v[i:i+2]
						}
					}
				}
				return out
			}
			ok(t, os.WriteFile(filepath.Join(emulation.Dir, "register"), fmt.Appendf(nil, ":%s:M:0:%s:%s:%s:CFP", name, field("magic"), field("mask"), theirs), 0))
			t.Cleanup(func() { _ = os.WriteFile(filepath.Join(emulation.Dir, name), []byte("-1"), 0) })
			before, err := os.ReadFile(filepath.Join(emulation.Dir, name))
			ok(t, err)
			ok(t, e.set(ctx, x, true))
			if s := e.state(ctx, x, nil); s.Ours || s.Handler != name || s.Version == "" {
				t.Fatalf("the one that is there is used: %+v", s)
			}
			ok(t, e.set(ctx, x, false))
			after, err := os.ReadFile(filepath.Join(emulation.Dir, name))
			if err != nil || string(after) != string(before) {
				t.Fatalf("somebody else's handler was changed: %v\n%s", err, after)
			}
			ok(t, e.works(ctx, x))
		})
	}
	if now := handlers(t); now != was {
		t.Errorf("handlers before: %s, after: %s", was, now)
	}
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	in, err := os.Open(from)
	ok(t, err)
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY, 0o755) //nolint:gosec // it is started
	ok(t, err)
	_, err = io.Copy(out, in)
	ok(t, err)
	ok(t, out.Close())
}
