package main

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// The output is what a pipe gets; the line that matters, and what went wrong, stand beside it.
func TestFixesCommand(t *testing.T) {
	list := obj{"machine": obj{"node": "server", "name": "This server", "canRun": true}, "checks": []obj{
		{"id": "cpu", "title": "Processor", "commands": []string{"lscpu"}},
		{"id": "listeners-port", "title": "Who uses the port", "root": true, "port": true, "commands": []string{"ss -ltnup 'sport = :{1}'"}},
	}}
	cpu := obj{"check": "cpu", "commands": []string{"lscpu"}, "line": "x86-64-v2, no AVX2", "output": "Architecture: x86_64\nModel name: Xeon", "node": "nd_1", "nodeName": "berlin-1", "at": "2026-12-27T10:00:00Z"}
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/fixes/checks":          func(w http.ResponseWriter, r *http.Request) { reply(list)(w, r) },
		"POST /v1/fixes/checks/cpu/run": func(w http.ResponseWriter, r *http.Request) { reply(cpu)(w, r) },
		"POST /v1/fixes/checks/dns/run": reply(obj{"check": "dns", "commands": []string{"getent hosts registry-1.docker.io"}, "line": "", "output": "", "exitCode": 2, "nodeName": "This server"}),
	})
	run := func(json bool, args ...string) (out, errs string, err error) {
		t.Helper()
		return runPlacement(t.Context(), t, f, json, false, fixesCommand(), args...)
	}

	out, errs, err := run(false, "checks")
	if err != nil || !strings.Contains(out, "lscpu") || !strings.Contains(out, "ss -ltnup 'sport = :<port>'") || errs != "" {
		t.Errorf("checks: %v", err)
	}
	list["machine"] = obj{"name": "berlin-1", "canRun": false, "code": "node_unreachable", "why": "berlin-1 has not answered for 4 minutes."}
	list["checks"] = []obj{{"id": "clock", "title": "Clock", "oneOf": true, "commands": []string{"timedatectl status", "date -u"}}}
	if out, errs, err := run(false, "checks", "--node", "berlin-1"); err != nil || !strings.Contains(errs, "4 minutes") || !strings.Contains(out, "timedatectl status or date -u") {
		t.Errorf("a machine that is away: %v", err)
	}

	out, errs, err = run(false, "check", "cpu", "--node", "berlin-1", "--port", "80")
	if err != nil || out != "Architecture: x86_64\nModel name: Xeon\n" || !strings.Contains(errs, "x86-64-v2, no AVX2") || !strings.Contains(errs, "On berlin-1: lscpu") {
		t.Errorf("check: %v", err)
	}
	if b := f.body(t, "POST /v1/fixes/checks/cpu/run"); b["node"] != "berlin-1" || b["port"] != 80.0 || b["deployment"] != nil {
		t.Errorf("it asked for %v", b)
	}
	if out, errs, err := run(false, "check", "dns"); err != nil || out != "" || !strings.Contains(errs, "exit code 2") {
		t.Errorf("one that failed: %v", err)
	}
	if out, _, err := run(true, "check", "cpu"); err != nil || !strings.Contains(out, `"line": "x86-64-v2, no AVX2"`) {
		t.Errorf("as JSON: %v", err)
	}

	// What a machine printed does not drive the terminal it is shown in.
	cpu["output"], cpu["line"], cpu["nodeName"] = "a\x1b]0;title\x07\x1b[2J\nb", "\x1b[31mred", "x\x1b[1m"
	if out, errs, err := run(false, "check", "cpu"); err != nil || out != "a\nb\n" || strings.Contains(out+errs, "\x1b[2J") || strings.Contains(errs, "\x1b[31m") {
		t.Errorf("escape sequences: %v, %q", err, out)
	}

	// A script sees that there is no answer. (The whole command would end the test's process with its exit code.)
	show := func(json bool, r checkRun) (out, errs string, err error) {
		t.Helper()
		return runPlacement(t.Context(), t, f, json, false, &cobra.Command{Use: "print", RunE: func(*cobra.Command, []string) error { return r.print() }})
	}
	missing := checkRun{Missing: "lscpu is not installed on this machine. Install it: sudo apt install util-linux"}
	if out, errs, err := show(false, missing); err != exitCode(1) || out != "" || !strings.Contains(errs, "sudo apt install util-linux") {
		t.Errorf("not installed: %v", err)
	}
	if out, _, err := show(true, missing); err != exitCode(1) || !strings.Contains(out, `"missing"`) {
		t.Errorf("not installed, as JSON: %v", err)
	}
	if out, errs, err := show(false, checkRun{TimedOut: true, Truncated: true, Output: "before"}); err != exitCode(1) || out != "before\n" || !strings.Contains(errs, "fixes.checks.timeout") || !strings.Contains(errs, "max_output_bytes") {
		t.Errorf("too slow: %v", err)
	}
	var ce *cliError
	if _, _, err := run(false, "check"); !errors.As(err, &ce) || ce.Code != "usage" {
		t.Errorf("without a check: %v", err)
	}
	if _, _, err := run(false, "check", "cpu", "--node", "a", "--deployment", "dep_1"); err == nil {
		t.Error("two places at once")
	}
}
