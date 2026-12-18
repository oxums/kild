package gvisor

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// What runsc reported on the owner's host: the first call to a sandbox that had already died.
const resetMsg = `OCI runtime start failed: starting container: setting up network: creating interfaces from net namespace "/proc/1394796/ns/net": creating links and routes: urpc method "containerManager.SetNetworkArgs" failed: connection reset by peer: the sandbox exited before the container started (see the sandbox logs)`

func writeLog(t *testing.T, dir, name string, mod time.Time, lines ...string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, mod, mod); err != nil {
		t.Fatal(err)
	}
}

func TestDebugFlags(t *testing.T) {
	got := debugFlags(Config{}, "/state/runsc-logs")
	if strings.Join(got, " ") != "--debug-log=/state/runsc-logs/ --debug-command="+defaultLogCommands {
		t.Errorf("default flags = %v", got)
	}
	off := false
	if debugFlags(Config{DebugLogs: &off}, "/x") != nil {
		t.Error("debugLogs off must pass no flags")
	}
	if got := debugFlags(Config{DebugLogCommands: " !state,events "}, "/x"); got[1] != "--debug-command=!state,events" {
		t.Errorf("custom commands = %v", got)
	}
}

func TestCommandLog(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	args := func(cmd, id string) string {
		return "I1218 10:00:00.000000   10 main.go:201] Args: [runsc --root=/run boot --bundle=/b " + cmd + " " + id + "]"
	}
	writeLog(t, dir, "runsc.log.20261218-090000.000001.boot.txt", now.Add(-time.Hour), args("x", "k-sb1"), "an earlier start of the same sandbox")
	writeLog(t, dir, "runsc.log.20261218-100000.000002.boot.txt", now, args("x", "k-sb1"), "one", "two", "three")
	writeLog(t, dir, "runsc.log.20261218-100000.000003.gofer.txt", now, args("x", "k-sb1"), "gofer line")
	writeLog(t, dir, "runsc.log.20261218-100001.000004.boot.txt", now, args("x", "k-other"), "another sandbox, newer")

	if got := commandLog(dir, "k-sb1", "boot", now.Add(-time.Minute), 2); strings.Join(got, "|") != "two|three" {
		t.Errorf("boot log = %q, want the last two lines of this start's own log", got)
	}
	if got := commandLog(dir, "k-sb1", "gofer", now.Add(-time.Minute), 30); len(got) != 2 || got[1] != "gofer line" {
		t.Errorf("gofer log = %q", got)
	}
	if got := commandLog(dir, "k-sb1", "boot", now.Add(time.Hour), 30); got != nil {
		t.Errorf("a log written before the start began was used: %q", got)
	}
	if got := commandLog(dir, "k-none", "boot", now.Add(-time.Minute), 30); got != nil {
		t.Errorf("another sandbox's log was used: %q", got)
	}
	if got := commandLog(dir, "k-none", "gofer", now.Add(-time.Minute), 30); len(got) != 2 {
		t.Errorf("the only log written since the start is this start's: %q", got)
	}
	if got := commandLog(filepath.Join(dir, "missing"), "k-sb1", "boot", now, 30); got != nil {
		t.Errorf("missing directory: %q", got)
	}

	// A log longer than what is read from its end: whole lines only.
	long := []string{args("x", "k-big")}
	for range 4000 {
		long = append(long, "I1218 10:00:00.000000   10 loader.go:1] "+strings.Repeat("x", 40))
	}
	writeLog(t, dir, "runsc.log.20261218-100002.000005.boot.txt", now, append(long, "last")...)
	got := commandLog(dir, "k-big", "boot", now.Add(-time.Minute), 500)
	if len(got) != 500 || got[499] != "last" || !strings.HasPrefix(got[0], "I1218 ") {
		t.Errorf("long log: %d lines, first %q, last %q", len(got), got[0], got[len(got)-1])
	}
}

func TestFatal(t *testing.T) {
	lines := []string{
		"I1218 10:00:00.000000   10 boot.go:300] Setting up sandbox chroot in \"/tmp\"",
		"W1218 10:00:00.100000   10 util.go:64] FATAL ERROR: error setting up chroot: pivot_root failed, make sure that the root mount has a parent: invalid argument",
		"panic: later noise",
	}
	if got := fatal(lines); got != "FATAL ERROR: error setting up chroot: pivot_root failed, make sure that the root mount has a parent: invalid argument" {
		t.Errorf("fatal = %q", got)
	}
	if got := fatal([]string{"x", "panic: runtime error: index out of range"}); got != "panic: runtime error: index out of range" {
		t.Errorf("panic = %q", got)
	}
	if fatal([]string{"I1218 10:00:00.000000   10 x.go:1] all fine"}) != "" || fatal(nil) != "" {
		t.Error("no fatal line must give no cause")
	}
}

func TestExplain(t *testing.T) {
	s := &setup{runsc: "/usr/local/bin/runsc", flags: []string{"--debug-log=/state/runsc-logs/", "--platform=systrap", "--network=sandbox"}, logDir: "/state/runsc-logs", lines: 30, stateDir: "/state", check: "/state/bin/kild-gvisor-check"}
	reset := errors.New(resetMsg)

	// The sandbox's own log names the cause.
	boot := []string{"I1218 10:00:00.000000   10 boot.go:300] booting", "W1218 10:00:00.100000   10 util.go:64] FATAL ERROR: error setting up chroot: pivot_root failed, make sure that the root mount has a parent: invalid argument"}
	lines, err := explain(reset, boot, nil, s, nil)
	if len(lines) != 3 || !strings.Contains(lines[0], "/state/runsc-logs") || lines[2] != boot[1] {
		t.Errorf("log lines = %q", lines)
	}
	for _, want := range []string{"died while it booted", "initial ramdisk", "c/container", "run `sudo sh /state/bin/kild-gvisor-check` (", "runsc said: OCI runtime start failed"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("pivot_root error lacks %q:\n%v", want, err)
		}
	}
	if !errors.Is(err, reset) {
		t.Error("the runtime's error must stay wrapped")
	}

	// Another cause in the log: quoted, with the usual fixes.
	_, err = explain(reset, []string{"W1218 10:00:00.1   10 util.go:64] FATAL ERROR: loading platform: operation not permitted"}, nil, s, nil)
	if !strings.Contains(err.Error(), "Its own log says: FATAL ERROR: loading platform: operation not permitted") || !strings.Contains(err.Error(), "platform to ptrace") {
		t.Errorf("other cause: %v", err)
	}

	// The gofer's fatal line counts when the sandbox's log has none.
	lines, err = explain(reset, nil, []string{"W1218 10:00:00.1   11 util.go:64] FATAL ERROR: gofer: mount failed"}, s, nil)
	if len(lines) != 1 || !strings.Contains(err.Error(), "gofer: mount failed") {
		t.Errorf("gofer cause: %q, %v", lines, err)
	}

	// No log at all, and logs that are off: say so, with how to turn them on.
	if _, err = explain(reset, nil, nil, s, nil); !strings.Contains(err.Error(), "It left no log in /state/runsc-logs") {
		t.Errorf("no log: %v", err)
	}
	if _, err = explain(reset, nil, nil, &setup{runsc: "runsc"}, nil); !strings.Contains(err.Error(), "debugLogs is off") {
		t.Errorf("logs off: %v", err)
	}
	if _, err = explain(reset, nil, nil, &setup{runsc: "runsc", noLogs: "this runsc does not take --debug-log"}, nil); !strings.Contains(err.Error(), "this runsc does not take --debug-log") {
		t.Errorf("logs refused: %v", err)
	}

	// The boot check's verdict replaces the general advice: where this host stops, or that the host is fine.
	failed := verdict(parseCheck("KILD-CHECK boot PASS\nKILD-CHECK rootfs PASS\nKILD-CHECK network FAIL runsc exit code 128\nKILD-CHECK network LOG W1218 10:00:00.1   10 util.go:64] FATAL ERROR: creating loader: bad link\n"), nil, s)
	_, err = explain(reset, nil, nil, s, func() *checkResult { return failed })
	for _, want := range []string{"Kild's boot check on this host stops", "does not boot with a network interface", "FATAL ERROR: creating loader: bad link", "--gso=false"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("failed boot check: error lacks %q:\n%v", want, err)
		}
	}
	if strings.Contains(err.Error(), "LXC") {
		t.Errorf("the general advice stayed beside the boot check's: %v", err)
	}
	passed := verdict(parseCheck("KILD-CHECK boot PASS\nKILD-CHECK rootfs PASS\n"), nil, s)
	if _, err = explain(reset, nil, nil, s, func() *checkResult { return passed }); !strings.Contains(err.Error(), "the cause is in this workload and not in the host") || strings.Contains(err.Error(), "LXC") {
		t.Errorf("passing boot check: %v", err)
	}

	// Failures that explain themselves pass through, so core still recognises them.
	for _, msg := range []string{
		`OCI runtime create failed: exec: "nope": executable file not found in $PATH`,
		`restore spec validation failed: "Args" does not match: checkpoint ["/bin/sh"], restore ["zsh"]`,
	} {
		in := errors.New(msg)
		if lines, out := explain(in, []string{"I1218 10:00:00.0   10 x.go:1] fine"}, nil, s, func() *checkResult { t.Error("the boot check ran for a failure that explains itself"); return nil }); out != in || lines != nil {
			t.Errorf("%q was rewritten: %v", msg, out)
		}
	}
}

func TestStartingPrunesOldLogs(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"runsc.log.20261218-100000.000001.boot.txt", "runsc.log.20261218-100001.000002.gofer.txt", "runsc.log.20261218-100002.000003.boot.txt", "runsc.log.20261218-100003.000004.start.txt", "keep.me"} {
		writeLog(t, dir, n, time.Now(), "x")
	}
	h := &hooks{}
	h.starting("k-sb1", "") // nothing configured yet: nothing happens
	h.s.Store(&setup{logDir: dir, keep: 2})
	if lines := h.starting("k-sb1", ""); lines != nil {
		t.Errorf("a workload without a network namespace got log lines: %q", lines)
	}
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if strings.Join(names, " ") != "keep.me runsc.log.20261218-100002.000003.boot.txt runsc.log.20261218-100003.000004.start.txt" {
		t.Errorf("left: %v", names)
	}
}

func TestStartFailedReadsTheSandboxLog(t *testing.T) {
	dir := t.TempDir()
	h := &hooks{}
	in := errors.New(resetMsg)
	if lines, out := h.startFailed("k-sb1", time.Now(), in, nil); out != in || lines != nil {
		t.Errorf("before the runtime is set up: %v", out)
	}
	h.s.Store(&setup{runsc: "runsc", logDir: dir, lines: 30})
	writeLog(t, dir, "runsc.log.20261218-100000.000002.boot.txt", time.Now(), "I1218 10:00:00.0   10 main.go:201] Args: [runsc boot k-sb1]",
		"W1218 10:00:00.1   10 util.go:64] FATAL ERROR: error setting up chroot: pivot_root failed, make sure that the root mount has a parent: invalid argument")
	lines, out := h.startFailed("k-sb1", time.Now().Add(-time.Second), in, nil)
	if len(lines) != 3 || !strings.Contains(out.Error(), "initial ramdisk") {
		t.Errorf("lines %q, error %v", lines, out)
	}
}
