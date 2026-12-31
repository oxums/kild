package agent

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/fixes"
	"github.com/lu2000luk/kild/core/initsys"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
	"github.com/lu2000luk/kild/sdk/go/require"
)

// TestCheckProgram is the program the tests below run instead of the system's: this test binary, told what to be.
func TestCheckProgram(t *testing.T) {
	args := flag.Args()
	if len(args) == 0 {
		t.Skip("a program for the other tests")
	}
	switch args[0] {
	case "flood": // 100 MB in lines
		line := bytes.Repeat([]byte("x"), 1023)
		line = append(line, '\n')
		for range 100 << 10 {
			_, _ = os.Stdout.Write(line)
		}
		fmt.Println("the end")
	case "oneline": // 100 MB without a line break
		b := bytes.Repeat([]byte("y"), 1<<20)
		for range 100 {
			_, _ = os.Stdout.Write(b)
		}
	case "binary":
		_, _ = os.Stdout.Write([]byte{0, 1, 0xff, 0xfe, '\n', 'o', 'k'})
	case "env":
		for _, e := range os.Environ() {
			fmt.Println(e)
		}
	case "stdin": // ends at once: there is nobody to type
		b, _ := io.ReadAll(os.Stdin)
		fmt.Printf("%d bytes typed\n", len(b))
	case "sleep":
		fmt.Println("before")
		time.Sleep(time.Minute)
	case "child": // leaves a child that holds its output
		c := exec.Command(os.Args[0], "-test.run=^TestCheckProgram$", "--", "sleep")
		c.Stdout = os.Stdout
		_ = c.Start()
		fmt.Println(c.Process.Pid)
		_ = c.Wait()
	case "nothing": // grep, lsof and findmnt end with 1 when they found nothing
		os.Exit(1)
	case "fail":
		fmt.Println("out")
		fmt.Fprintln(os.Stderr, "it says why")
		os.Exit(3)
	case "say":
		for _, a := range args[1:] {
			fmt.Println(a)
		}
	}
	os.Exit(0)
}

func be(what ...string) fixes.Program {
	return fixes.Program{Argv: append([]string{"program", "-test.run=^TestCheckProgram$", "--"}, what...)}
}

func self(name string) string {
	if name == "missing" || name == "lsof" {
		return ""
	}
	return os.Args[0]
}

func run(t *testing.T, limit time.Duration, size int, ps ...fixes.Program) *agentv1.RunCheckResponse {
	t.Helper()
	ended := make(chan struct{})
	res := runPrograms(t.Context(), ps, limit, size, false, self, func() { close(ended) })
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the check still counts as running")
	}
	res.Output = caddyStart.ReplaceAll(res.Output, nil)
	return res
}

// Caddy is linked into this test binary, and on Windows it says at its start that %AppData% is not set.
var caddyStart = regexp.MustCompile(`(?m)^\{.*unable to determine directory for user configuration.*\n`)

func TestCheckOutput(t *testing.T) {
	t.Setenv("KILD_SECRET", "hunter2")
	t.Setenv("HTTPS_PROXY", "http://proxy:3128")
	const min = 20 * time.Second
	for name, c := range map[string]struct {
		p     fixes.Program
		size  int
		check func(r *agentv1.RunCheckResponse, out string) bool
	}{
		"100 MB are cut": {be("flood"), 4096, func(r *agentv1.RunCheckResponse, out string) bool {
			return len(out) <= 4096 && len(out) > 2000 && r.Truncated && r.ExitCode == 0
		}},
		"the end of 100 MB": {fixes.Program{Argv: be("flood").Argv, Tail: 2}, 4096, func(_ *agentv1.RunCheckResponse, out string) bool {
			return strings.HasSuffix(out, "the end\n") && strings.Count(out, "\n") == 2
		}},
		"one endless line":    {be("oneline"), 1 << 20, func(r *agentv1.RunCheckResponse, out string) bool { return len(out) == maxCheckLine+1 && r.Truncated }},
		"binary is passed on": {be("binary"), 4096, func(_ *agentv1.RunCheckResponse, out string) bool { return out == "\x00\x01\xff\xfe\nok\n" }},
		"nobody types":        {be("stdin"), 4096, func(_ *agentv1.RunCheckResponse, out string) bool { return out == "0 bytes typed\n" }},
		"no secrets around it": {be("env"), 4096, func(_ *agentv1.RunCheckResponse, out string) bool {
			return !strings.Contains(out, "hunter2") && !strings.Contains(out, "proxy") && strings.Contains(out, "LC_ALL=C")
		}},
		"what it says about its failure stays": {fixes.Program{Argv: be("fail").Argv, Keep: "nothing"}, 4096, func(r *agentv1.RunCheckResponse, out string) bool {
			return out == "it says why\n" && r.ExitCode == 3
		}},
		"only the lines that matter": {fixes.Program{Argv: be("say", "a EXT4 one", "b", "ext4 two", "ext4 three").Argv, Keep: "ext4", Tail: 2}, 4096, func(_ *agentv1.RunCheckResponse, out string) bool {
			return out == "ext4 two\next4 three\n"
		}},
		"the first lines": {fixes.Program{Argv: be("say", "1", "2", "3").Argv, Head: 2}, 4096, func(r *agentv1.RunCheckResponse, out string) bool { return out == "1\n2\n" && !r.Truncated }},
	} {
		if r := run(t, min, c.size, c.p); !c.check(r, string(r.Output)) {
			t.Errorf("%s: exit %d, truncated %v, %d bytes: %.200q", name, r.ExitCode, r.Truncated, len(r.Output), r.Output)
		}
	}
}

func TestCheckSeveralPrograms(t *testing.T) {
	missing := fixes.Program{Argv: []string{"lsof", "x"}}
	aside := missing
	aside.Aside = true
	r := run(t, 20*time.Second, 4096, aside, be("say", "here"))
	if r.ExitCode != 0 || r.Missing != "" || !strings.Contains(string(r.Output), "$ lsof x\nlsof: not installed\n\n$ program") || !strings.HasSuffix(string(r.Output), "\nhere\n") {
		t.Errorf("what is not needed does not fail the check: %d %q %q", r.ExitCode, r.Missing, r.Output)
	}
	r = run(t, 20*time.Second, 4096, missing, be("say", "here"))
	if r.ExitCode != 127 || !strings.HasPrefix(r.Missing, "lsof is not installed on this machine. Install") || !strings.HasSuffix(string(r.Output), "here\n") {
		t.Errorf("the rest runs, and it says what to install: %d %q %q", r.ExitCode, r.Missing, r.Output)
	}
	nothing := be("nothing")
	if r = run(t, 20*time.Second, 4096, nothing); r.ExitCode != 1 {
		t.Errorf("a failure: %d", r.ExitCode)
	}
	nothing.Finds = true
	if r = run(t, 20*time.Second, 4096, nothing); r.ExitCode != 0 || len(r.Output) != 0 {
		t.Errorf("it found nothing, which is an answer: %d %q", r.ExitCode, r.Output)
	}
	fails := be("fail")
	fails.Finds = true
	if r = run(t, 20*time.Second, 4096, fails); r.ExitCode != 3 {
		t.Errorf("it failed: %d", r.ExitCode)
	}
	r = run(t, 20*time.Second, 4096, be("fail"), be("say", "here"))
	if r.ExitCode != 3 || !strings.HasSuffix(string(r.Output), "here\n") {
		t.Errorf("the first exit code that is not 0: %d %q", r.ExitCode, r.Output)
	}
}

func TestCheckTimeLimit(t *testing.T) {
	start := time.Now()
	r := run(t, 4*time.Second, 4096, be("sleep"), be("say", "never")) // a busy machine takes over a second until the program says something
	if !r.TimedOut || r.ExitCode != -1 || string(r.Output[bytes.LastIndexByte(r.Output[:len(r.Output)-1], '\n')+1:]) != "before\n" {
		t.Errorf("timed out %v, exit %d, %q", r.TimedOut, r.ExitCode, r.Output)
	}
	// Its child holds the output open, and ends with it (its process group; without groups the pipes are closed after a moment).
	r = run(t, time.Second, 4096, be("child"))
	if !r.TimedOut {
		t.Errorf("exit %d, %q", r.ExitCode, r.Output)
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Errorf("it took %s", d)
	}
}

func TestCheckCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(500*time.Millisecond, cancel)
	start := time.Now()
	ended := make(chan struct{})
	r := runPrograms(ctx, []fixes.Program{be("sleep")}, 30*time.Second, 4096, false, self, func() { close(ended) })
	<-ended
	if r.TimedOut || time.Since(start) > 10*time.Second {
		t.Errorf("who asked is gone, so it ends: %s, timed out %v", time.Since(start), r.TimedOut)
	}
}

func TestOneCheckAtATime(t *testing.T) {
	var r running
	end, ok := r.start("cpu")
	if !ok {
		t.Fatal("nothing runs yet")
	}
	if _, ok := r.start("cpu"); ok {
		t.Fatal("twice at once")
	}
	if _, ok := r.start("clock"); !ok {
		t.Fatal("another one may run")
	}
	end()
	if _, ok := r.start("cpu"); !ok {
		t.Fatal("it ended")
	}
}

// The agent has limits of its own: a server asks, and may be somebody else's by now.
func TestCheckLimits(t *testing.T) {
	for _, c := range []struct {
		ms, bytes int64
		limit     time.Duration
		size      int
	}{
		{15_000, 65_536, 15 * time.Second, 65_536}, {0, 0, maxCheckTime, maxCheckOutput}, {-1, -1, maxCheckTime, maxCheckOutput},
		{math.MaxInt64, math.MaxInt64, maxCheckTime, maxCheckOutput}, {math.MaxInt64/1_000_000 + 2, 1 << 40, maxCheckTime, maxCheckOutput},
	} {
		if limit, size := checkLimits(&agentv1.RunCheckRequest{TimeoutMs: c.ms, MaxOutputBytes: c.bytes}); limit != c.limit || size != c.size {
			t.Errorf("%d ms, %d bytes: %s, %d", c.ms, c.bytes, limit, size)
		}
	}
}

// Its programs come from the system's own folders, whatever the PATH of this process says.
func TestFindProgram(t *testing.T) {
	dir, name := t.TempDir(), "kild-check-test"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	if _, err := exec.LookPath("kild-check-test"); err != nil {
		t.Fatal("the test wants it to be found on the PATH: ", err)
	}
	if p := findProgram("kild-check-test"); p != "" {
		t.Errorf("found %s", p)
	}
}

func TestRunCheckRefusals(t *testing.T) {
	cfg := config.NewResolver(nil, nil)
	s := &service{a: &Agent{cfg: cfg}}
	ask := func(id string, port uint32) connect.Code {
		_, err := s.RunCheck(t.Context(), connect.NewRequest(&agentv1.RunCheckRequest{Id: id, Port: port}))
		return connect.CodeOf(err)
	}
	if c := ask("rm -rf /", 0); c != connect.CodeUnimplemented {
		t.Errorf("only ids of the list: %v", c)
	}
	if c := ask("listeners-port", 0); c != connect.CodeInvalidArgument {
		t.Errorf("a port is needed: %v", c)
	}
	if c := ask("listeners-port", 70000); c != connect.CodeInvalidArgument {
		t.Errorf("a port of 70000: %v", c)
	}
	if !isRoot() {
		if c := ask("listeners", 0); c != connect.CodeFailedPrecondition {
			t.Errorf("it needs root: %v", c)
		}
	}
	end, _ := s.a.checks.start("cpu")
	if c := ask("cpu", 0); c != connect.CodeAborted {
		t.Errorf("it runs already: %v", c)
	}
	end()
	t.Setenv("KILD_AGENT_CHECKS_ENABLED", "false")
	s.a.cfg = config.NewResolver(nil, nil)
	if c := ask("cpu", 0); c != connect.CodeFailedPrecondition {
		t.Errorf("turned off: %v", c)
	}
}

// Every program a check starts names the package that installs it, on each kind of system.
func TestCheckTools(t *testing.T) {
	var all []require.Requirement
	for _, c := range fixes.Checks() {
		for _, init := range []initsys.Kind{initsys.Systemd, initsys.OpenRC} {
			ps, err := c.Programs(init, "80")
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range ps {
				r, ok := checkTools[p.Argv[0]]
				if !ok {
					t.Errorf("%s starts %s, which has no package in checkTools", c.ID, p.Argv[0])
				}
				if !slices.ContainsFunc(all, func(x require.Requirement) bool { return x.Name == r.Name }) {
					all = append(all, r)
				}
			}
		}
	}
	if len(all) != len(checkTools) {
		t.Errorf("checkTools has %d programs, the checks use %d", len(checkTools), len(all))
	}
	for _, p := range require.Lint(all) {
		t.Error(p)
	}
	fix := checkTools["ss"].FixFor(require.HostFacts{GOOS: "linux", OSID: "fedora", Managers: []string{"dnf"}})
	if !strings.Contains(fix, "sudo dnf install -y iproute") {
		t.Error(fix)
	}
}
