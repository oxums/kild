package gvisor

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"
)

func checkSetup() *setup {
	return &setup{runsc: "/opt/g visor/runsc", stateDir: "/var/lib/kild/c-gvisor", logDir: "/var/lib/kild/c-gvisor/runsc-logs", check: "/var/lib/kild/c-gvisor/bin/kild-gvisor-check",
		flags: []string{"--debug-log=/var/lib/kild/c-gvisor/runsc-logs/", "--debug-command=boot", "--platform=kvm", "--overlay2=root:self", "--network=sandbox", "--directfs=false"},
		lines: 30, stepTimeout: 20 * time.Second, memMiB: 512, pids: 4096, mode: "full"}
}

func TestCheckScript(t *testing.T) {
	s := checkSetup()
	got := checkScript(s, s.check)
	for _, want := range []string{
		"#!/bin/sh\n", "runsc='/opt/g visor/runsc'", "state='/var/lib/kild/c-gvisor'", "tmo=${KILD_CHECK_TIMEOUT:-20}", "steps=${*:-'boot rootfs network limits'}",
		// The first step is what `runsc do` can test; the others use this instance's own overlay and network.
		`'--platform=kvm' '--directfs=false' --network=none --debug --debug-log="$d/boot/logs/" do true`,
		`'--platform=kvm' '--directfs=false' '--overlay2=root:self' "$2" --debug --debug-log="$b/logs/" run --bundle "$b" "$id-$1"`,
		"nf='--network=sandbox'", "[ 'sandbox' = none ]", `\"memory\":{\"limit\":536870912,\"swap\":536870912},\"pids\":{\"limit\":4096}`,
		// Nothing outside the throwaway namespace is touched, and everything is removed.
		`ip -n "$id" link add eth0 type veth peer name kild-diag-peer`, `ip netns del "$id"`, `rm -rf "$d"`, "trap cleanup EXIT",
		"sudo sh /var/lib/kild/c-gvisor/bin/kild-gvisor-check [boot]",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("script lacks %q", want)
		}
	}
	if m := regexp.MustCompile(`@[A-Z]+@`).FindString(got); m != "" {
		t.Errorf("unfilled mark %s", m)
	}
	// The instance's own log flags are only shown (the flags line), never passed: the script keeps its own logs.
	if strings.Count(got, "--debug-command") != 1 || strings.Contains(got, "`") {
		t.Errorf("script passes the instance's log flags or holds a backtick:\n%s", got)
	}
	for _, bad := range []string{"iptables", "ip_forward", "ip link add kild"} { // what `runsc do --network=sandbox` would change on the host
		if strings.Contains(got, bad) {
			t.Errorf("script touches the host's network: %q", bad)
		}
	}
	// Defaults when the settings give none.
	if d := checkScript(&setup{runsc: "runsc", flags: []string{"--platform=systrap"}}, "x"); !strings.Contains(d, "'--overlay2=root:self'") || !strings.Contains(d, `\"limit\":67108864`) || !strings.Contains(d, `\"pids\":{\"limit\":16}`) {
		t.Error("defaults missing from a bare setup's script")
	}
}

// The script is only parsed here (sh -n), never run: running it needs root and runsc.
func TestCheckScriptParses(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh on this machine")
	}
	s := checkSetup()
	s.flags = append(s.flags, "--it's=quoted")
	p := writeCheck(s, t.TempDir())
	if p == "" {
		t.Fatal("the script was not written")
	}
	if out, err := exec.Command(sh, "-n", p).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v\n%s", err, out)
	}
}

func TestParseCheck(t *testing.T) {
	out := "== host ==\nrunsc version release-20261214.0\nLinux 7.0.0-48-generic x86_64\n== steps ==\n" +
		"KILD-CHECK boot PASS\r\nKILD-CHECK rootfs PASS\n" +
		"KILD-CHECK network FAIL runsc exit code 128\n" +
		"KILD-CHECK network LOG W1218 10:00:00.1   10 util.go:64] FATAL ERROR: creating loader: failed to mmap ring\n" +
		"KILD-CHECK network LOG starting container: urpc method failed\n" +
		"KILD-CHECK rootfs LOG a line for another step is dropped\n" +
		"KILD-CHECK limits SKIP the network step failed\nKILD-CHECK done FAIL network\nKILD-CHECK\nKILD-CHECK odd\nKILD-CHECK x WHAT y\n"
	steps := parseCheck(out)
	if len(steps) != 4 || steps[0].name != "boot" || steps[0].state != "PASS" || steps[0].note != "" || steps[2].name != "network" || steps[2].state != "FAIL" || steps[2].note != "runsc exit code 128" ||
		len(steps[2].log) != 2 || steps[3].state != "SKIP" || steps[3].note != "the network step failed" {
		t.Fatalf("steps = %+v", steps)
	}
	if parseCheck("no marks at all") != nil {
		t.Error("output without marks gave steps")
	}
}

func TestVerdict(t *testing.T) {
	s := checkSetup()
	step := func(name, state, note string, log ...string) checkStep {
		return checkStep{name: name, state: state, note: note, log: log}
	}
	ok := verdict([]checkStep{step("boot", "PASS", ""), step("rootfs", "PASS", ""), step("network", "SKIP", "the ip command is not installed: apt-get install iproute2"), step("limits", "PASS", "")}, nil, s)
	if ok.Status != "ok" || ok.Value != "boots a sandbox (boot, rootfs, limits)" || !strings.Contains(ok.Detail, "network (the ip command is not installed") || ok.Step != "" {
		t.Errorf("passing check: %+v", ok)
	}
	if ok.Command != "sudo sh /var/lib/kild/c-gvisor/bin/kild-gvisor-check" {
		t.Errorf("command = %q", ok.Command)
	}
	// Each step adds one thing, so the first that fails names the setting to change.
	for _, c := range []struct {
		step, cause string
		what, inWhy string
		fixes       []string
		logs        []string
	}{
		{step: "setup", cause: "this needs root: run it as sudo sh x", what: "could not start", inWhy: "this needs root", fixes: []string{"as root"}},
		{step: "boot", cause: "runsc exit code 1", what: "cannot boot a sandbox on this host", inWhy: "FATAL ERROR: loading platform: operation not permitted", fixes: []string{"platform to ptrace", "LXC"},
			logs: []string{"W1218 10:00:00.1   10 util.go:64] FATAL ERROR: loading platform: operation not permitted"}},
		{step: "rootfs", cause: "runsc exit code 128", what: "root filesystem overlay", inWhy: "overlay root:self", fixes: []string{"root:memory"}, logs: []string{"panic: bad filestore"}},
		{step: "network", cause: "no answer within 20s", what: "with a network interface", inWhy: "no answer within 20s; its last line: Setting up network", fixes: []string{"--gso=false", "--software-gso=false", "network to host"},
			logs: []string{"I1218 10:00:00.1   10 network.go:66] Setting up network"}},
		{step: "limits", cause: "runsc exit code 128", what: "inside a cgroup with limits", inWhy: "512 MiB of memory and 4096 processes", fixes: []string{"cgroup.controllers", "defaultPids"}},
	} {
		r := verdict([]checkStep{step("boot", "PASS", ""), step(c.step, "FAIL", c.cause, c.logs...), step("later", "SKIP", "x")}, nil, s)
		if r.Status != "warn" || r.Step != c.step || !strings.Contains(r.Value, c.what) || !strings.Contains(r.Detail, c.inWhy) {
			t.Errorf("%s: %+v", c.step, r)
		}
		for _, f := range c.fixes {
			if !strings.Contains(r.Fix, f) {
				t.Errorf("%s: fix lacks %q: %s", c.step, f, r.Fix)
			}
		}
	}
	// The script did not run at all.
	if r := verdict(nil, errors.New(`exec: "sh": executable file not found in $PATH`), s); r.Status != "warn" || !strings.Contains(r.Detail, "executable file not found") || r.Fix == "" {
		t.Errorf("no result: %+v", r)
	}
	// What the Doctor reads.
	var doc map[string]string
	data, _ := json.Marshal(ok)
	if json.Unmarshal(data, &doc) != nil || doc["status"] != "ok" || doc["command"] == "" || doc["value"] == "" {
		t.Errorf("fingerprint attribute: %s", data)
	}
}

func TestBootCheckSkipsAndCaches(t *testing.T) {
	g := &gv{}
	if r := g.bootCheck(context.Background(), true); r.Status != "skip" {
		t.Errorf("before the runtime is set up: %+v", r)
	}
	g.s.Store(&setup{mode: "off", check: "x"})
	if r := g.bootCheck(context.Background(), true); r.Status != "skip" || !strings.Contains(r.Detail, "bootCheck is off") {
		t.Errorf("off: %+v", r)
	}
	g.s.Store(&setup{mode: "full"}) // the script could not be written
	if r := g.bootCheck(context.Background(), true); r.Status != "skip" {
		t.Errorf("no script: %+v", r)
	}
	attrs := map[string]string{}
	g.fingerprint(context.Background(), attrs)
	if !strings.Contains(attrs[selfTestAttr], `"status":"skip"`) {
		t.Errorf("fingerprint attribute = %q", attrs[selfTestAttr])
	}
}
