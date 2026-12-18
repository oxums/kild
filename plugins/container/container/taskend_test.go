package container

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/errdefs"
)

// What the runc shim answers when runsc refuses to signal a dead sandbox.
var errDeadSandbox = errors.New("unknown error after kill: runsc did not terminate successfully: exit status 128: sandbox is not running\n: unknown")

func TestTaskEnd(t *testing.T) {
	notFound := fmt.Errorf("task k-x: %w", errdefs.ErrNotFound)
	refused := errors.New("cannot delete a running process")
	st := func(s containerd.ProcessStatus) func() (containerd.Status, error) {
		return func() (containerd.Status, error) { return containerd.Status{Status: s}, nil }
	}
	cases := []struct {
		name    string
		kill    error
		shim    []error // one per call
		status  func() (containerd.Status, error)
		runtime error
		// want
		err, running bool
		calls        string
		says         string
	}{
		{name: "killed and deleted", calls: "kill"},
		{name: "already gone", kill: notFound, calls: "kill"},
		{name: "dead sandbox: the shim deletes it", kill: errDeadSandbox, shim: []error{nil}, calls: "kill shim"},
		{name: "gone between the two", kill: errDeadSandbox, shim: []error{notFound}, status: func() (containerd.Status, error) { return containerd.Status{}, notFound }, calls: "kill shim status"},
		{name: "still running: never forced", kill: errors.New("kill: permission denied"), shim: []error{refused}, status: st(containerd.Running),
			err: true, running: true, calls: "kill shim status", says: "still running"},
		{name: "paused: never forced", kill: errDeadSandbox, shim: []error{refused}, status: st(containerd.Paused),
			err: true, running: true, calls: "kill shim status"},
		{name: "state unreadable: never forced", kill: errDeadSandbox, shim: []error{refused}, status: func() (containerd.Status, error) { return containerd.Status{}, errors.New("ttrpc: closed") },
			err: true, calls: "kill shim status", says: "ttrpc: closed"},
		{name: "stopped, runtime delete failed in the shim: forced, then deleted", kill: errDeadSandbox, shim: []error{errors.New("failed to delete task: boom"), nil}, status: st(containerd.Stopped),
			calls: "kill shim status runtime shim"},
		{name: "created and dead: forced, then deleted", kill: errDeadSandbox, shim: []error{errors.New("failed to delete task: boom"), nil}, status: st(containerd.Created),
			calls: "kill shim status runtime shim"},
		{name: "nothing works: says all of it", kill: errDeadSandbox, shim: []error{errors.New("failed to delete task: boom"), errors.New("boom again")}, status: st(containerd.Stopped),
			runtime: errors.New("runsc delete --force: exit status 1"), err: true, calls: "kill shim status runtime shim status", says: "exit status 1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var calls []string
			shims := 0
			e := taskEnd{
				kill: func(context.Context) error { calls = append(calls, "kill"); return c.kill },
				shim: func(context.Context) error {
					calls = append(calls, "shim")
					shims++
					return c.shim[shims-1]
				},
				status:  func(context.Context) (containerd.Status, error) { calls = append(calls, "status"); return c.status() },
				runtime: func(context.Context) error { calls = append(calls, "runtime"); return c.runtime },
			}
			running, err := e.end(context.Background())
			if (err != nil) != c.err || running != c.running {
				t.Fatalf("end = running %v, err %v; want running %v, err %v", running, err, c.running, c.err)
			}
			if got := strings.Join(calls, " "); got != c.calls {
				t.Fatalf("calls = %q, want %q", got, c.calls)
			}
			if err != nil && (!strings.Contains(err.Error(), c.kill.Error()) || !strings.Contains(err.Error(), c.says)) {
				t.Fatalf("error %q should carry the kill's error and %q", err, c.says)
			}
		})
	}
}

// runsc reads an id as an abbreviation, so the forced delete only runs for an exact match.
func TestRuntimeState(t *testing.T) {
	root := t.TempDir()
	touch := func(parts ...string) {
		p := filepath.Join(append([]string{root}, parts...)...)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runsc := runtime.GOOS != "windows" // its file names have a ':'
	if runsc {
		touch("k-web-2_sandbox:k-web-2.state")
	}
	touch("k-api", "state.json") // runc
	for handle, want := range map[string]bool{"k-web-2": runsc, "k-web": false, "k-api": true, "k-ap": false, "k-gone": false} {
		if got := runtimeState(root, handle) != ""; got != want {
			t.Errorf("runtimeState(%s) found = %v, want %v", handle, got, want)
		}
	}
}

func TestRuntimeGone(t *testing.T) {
	if !runtimeGone(errDeadSandbox) || runtimeGone(nil) || runtimeGone(errors.New("permission denied")) {
		t.Fatal("only runsc's \"sandbox is not running\" means the runtime is gone")
	}
	if msg := taskLeft("k-x", "kild-gvisor", false, errDeadSandbox).Error(); !strings.Contains(msg, "`sudo ctr -n kild-gvisor tasks delete k-x`") || strings.Contains(msg, "--force") {
		t.Fatalf("a dead task's fix must not be the forced delete that fails the same way: %s", msg)
	}
	if msg := taskLeft("k-x", "kild-gvisor", true, errDeadSandbox).Error(); !strings.Contains(msg, "tasks kill --signal SIGKILL --all k-x") {
		t.Fatalf("a running task's fix is a kill: %s", msg)
	}
}
