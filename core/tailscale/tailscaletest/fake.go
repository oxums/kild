// Package tailscaletest is a fake tailscale CLI for tests, so no test ever
// talks to a real tailscaled. A test binary becomes the CLI: its TestMain
// calls Main first, and a Fake points components at os.Args[0] with
// KILD_FAKE_TAILSCALE naming the state file. The fake keeps tailscaled's
// state in that JSON file and answers status --json, serve status --json,
// debug prefs, serve, funnel and set like the real CLI (messages included).
//
// The faketailscale command is the same fake as a program of its own, for
// tests that run a separate kild (test/parity): it reads <program>.json.
package tailscaletest

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/tailscale"
)

// Env names the state file a test binary acting as the CLI reads.
const Env = "KILD_FAKE_TAILSCALE"

// program is the setting doctor.tailscale.cli, by which Kild and its agent find the CLI.
const program = "KILD_DOCTOR_TAILSCALE_CLI"

// State is tailscaled as the fake sees it.
type State struct {
	Down     bool                  // tailscaled is not running
	Deny     bool                  // writes refused: Kild's user is not the operator
	Operator string                // OperatorUser in debug prefs
	Shields  bool                  // ShieldsUp there
	Control  string                // ControlURL there
	Status   tailscale.Status      // what status --json prints
	Serve    tailscale.ServeConfig // what serve status --json prints
	Set      map[string]string     // tailscale set flags last given
	Calls    []string              // every command line, without --socket
}

// Running is a logged-in machine "kild-host" on tail1234.ts.net with HTTPS
// certificates and Funnel, tagged, with an exit node peer "exit" (100.64.0.9).
func Running() State {
	return State{Operator: "kild", Status: tailscale.Status{
		Version: "1.90.0", TUN: true, BackendState: "Running", MagicDNSSuffix: "tail1234.ts.net",
		CurrentTailnet: &tailscale.Tailnet{Name: "example.com", MagicDNSSuffix: "tail1234.ts.net", MagicDNSEnabled: true},
		CertDomains:    []string{"kild-host.tail1234.ts.net"},
		Self: &tailscale.Peer{ID: "self", HostName: "kild-host", DNSName: "kild-host.tail1234.ts.net.", TailscaleIPs: []string{"100.64.0.2"},
			Tags: []string{"tag:kild"}, Online: true, CapMap: map[string]json.RawMessage{"https": nil, "funnel": nil}},
		Peer: map[string]*tailscale.Peer{"nodekey:exit": {ID: "exit", HostName: "exit", DNSName: "exit.tail1234.ts.net.",
			TailscaleIPs: []string{"100.64.0.9"}, Online: true, ExitNodeOption: true}},
	}}
}

// Fake is one fake tailscaled for a test.
type Fake struct {
	Path string // the state file
	CLI  string // the program to run as tailscale
	mu   sync.Mutex
}

// New writes st and points the test binary's children at it.
func New(t testing.TB, st State) *Fake {
	t.Helper()
	// Not t.TempDir: a CLI process a component started just before the test
	// ended may still write here, which makes TempDir's cleanup fail.
	dir, err := os.MkdirTemp("", "kild-fake-tailscale-")
	if err != nil {
		t.Fatal(err)
	}
	f := &Fake{Path: dir + "/tailscaled.json", CLI: os.Args[0]}
	t.Cleanup(func() {
		if unlock, err := lock(f.Path); err == nil { // the CLI process still running, if any, is done
			unlock()
		}
		_ = os.RemoveAll(dir) // a later CLI process finds no state and fails
	})
	f.Put(t, st)
	t.Setenv(Env, f.Path)
	t.Setenv(program, f.CLI)
	return f
}

// Get reads the current state.
func (f *Fake) Get(t testing.TB) (st State) {
	t.Helper()
	f.Edit(t, func(s *State) { st = *s })
	return st
}

// Put replaces the state.
func (f *Fake) Put(t testing.TB, st State) {
	t.Helper()
	f.Edit(t, func(s *State) { *s = st })
}

// Edit changes the state in place, under the lock the fake CLI's processes
// take too, so a component's background refresh never loses the change.
func (f *Fake) Edit(t testing.TB, fn func(*State)) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	unlock, err := lock(f.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	st, err := load(f.Path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	fn(&st)
	if err := save(f.Path, st); err != nil {
		t.Fatal(err)
	}
}

// lock serialises the read-change-write of the state file across processes
// (the CLI runs as many processes at once): a lock file made with O_EXCL.
func lock(path string) (func(), error) {
	deadline := time.Now().Add(10 * time.Second)
	for {
		f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = f.Close()
			return func() { _ = os.Remove(path + ".lock") }, nil
		}
		// Windows answers "Access is denied" while another process's delete of the lock is pending: busy too.
		if !os.IsExist(err) && !os.IsPermission(err) { // the state's directory is gone: the test ended
			return nil, err
		}
		// A CLI process killed by its caller's timeout leaves the lock behind; holders
		// take milliseconds, so an old lock is stale and would block every later call.
		if fi, serr := os.Stat(path + ".lock"); serr == nil && time.Since(fi.ModTime()) > 3*time.Second {
			_ = os.Remove(path + ".lock")
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("state file %s stayed locked for 10s: %w", path, err)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// Main turns this process into the fake CLI when KILD_FAKE_TAILSCALE is set,
// and exits. Call it first in TestMain. In the tests themselves no code finds the
// Tailscale of the machine they run on by the setting: without a Fake there is none.
func Main() {
	if p := os.Getenv(Env); p != "" && len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-test.") {
		os.Exit(Run(p, os.Args[1:]))
	}
	_ = os.Setenv(program, "no-tailscale-in-tests")
}

func load(path string) (State, error) {
	var st State
	b, err := os.ReadFile(path)
	if err != nil {
		return st, err
	}
	return st, json.Unmarshal(b, &st)
}

func save(path string, st State) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

// Run is the CLI: it answers args against the state file at path and
// returns the exit code.
func Run(path string, args []string) int {
	unlock, err := lock(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake tailscale:", err)
		return 2
	}
	defer unlock()
	st, err := load(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake tailscale:", err)
		return 2
	}
	if len(args) > 0 && strings.HasPrefix(args[0], "--socket=") {
		args = args[1:]
	}
	st.Calls = append(st.Calls, strings.Join(args, " "))
	defer func() { _ = save(path, st) }()
	if st.Down {
		fmt.Fprintln(os.Stderr, "failed to connect to local tailscaled; it doesn't appear to be running (sudo systemctl start tailscaled ?)")
		return 1
	}
	write := func() bool {
		if st.Deny {
			fmt.Fprintf(os.Stderr, "Access denied: serve config denied\n\nUse 'sudo tailscale %s'.\nTo not require root, use 'sudo tailscale set --operator=$USER' once.\n", strings.Join(args, " "))
		}
		return !st.Deny
	}
	out := func(v any) int {
		b, _ := json.MarshalIndent(v, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	switch {
	case len(args) >= 2 && args[0] == "status" && args[1] == "--json":
		return out(st.Status)
	case len(args) >= 2 && args[0] == "debug" && args[1] == "prefs":
		return out(tailscale.Prefs{OperatorUser: st.Operator, ShieldsUp: st.Shields, ControlURL: st.Control})
	case len(args) >= 3 && args[0] == "serve" && args[1] == "status" && args[2] == "--json":
		return out(st.Serve)
	case len(args) >= 1 && args[0] == "set":
		if !write() {
			return 1
		}
		if st.Set == nil {
			st.Set = map[string]string{}
		}
		for _, a := range args[1:] {
			k, v, _ := strings.Cut(strings.TrimPrefix(a, "--"), "=")
			st.Set[k] = v
			if k == "exit-node" {
				for _, p := range st.Status.Peer {
					p.ExitNode = v != "" && (p.HostName == v || slices.Contains(p.TailscaleIPs, v))
				}
			}
		}
		return 0
	case len(args) >= 3 && args[0] == "serve" && args[1] == "clear":
		if !write() {
			return 1
		}
		delete(st.Serve.Services, args[2])
		return 0
	case len(args) >= 1 && (args[0] == "serve" || args[0] == "funnel"):
		if !write() {
			return 1
		}
		return serve(&st, args[0] == "funnel", args[1:])
	}
	fmt.Fprintf(os.Stderr, "fake tailscale: unknown command %q\n", strings.Join(args, " "))
	return 2
}

// serve applies `serve|funnel [--bg] [--yes] [--service=svc:x] --https=443 [--set-path=/] <target>|off`.
func serve(st *State, funnel bool, args []string) int {
	port, service, target := "443", "", ""
	for _, a := range args {
		switch {
		case strings.HasPrefix(a, "--https="):
			port = strings.TrimPrefix(a, "--https=")
		case strings.HasPrefix(a, "--service="):
			service = strings.TrimPrefix(a, "--service=")
		case strings.HasPrefix(a, "--"):
		default:
			target = a
		}
	}
	self := strings.TrimSuffix(st.Status.Self.DNSName, ".")
	if service != "" {
		if funnel {
			fmt.Fprintln(os.Stderr, "Error: --service flag is not supported with funnel")
			return 1
		}
		if len(st.Status.Self.Tags) == 0 && target != "off" {
			fmt.Fprintln(os.Stderr, "service hosts must be tagged nodes")
			return 1
		}
		if st.Serve.Services == nil {
			st.Serve.Services = map[string]*tailscale.ServiceConfig{}
		}
		name := strings.TrimPrefix(service, "svc:") + "." + st.Status.CurrentTailnet.MagicDNSSuffix + ":" + port
		if target == "off" {
			delete(st.Serve.Services, service)
			return 0
		}
		st.Serve.Services[service] = &tailscale.ServiceConfig{Web: map[string]*tailscale.WebServer{name: {Handlers: map[string]*tailscale.Handler{"/": {Proxy: target}}}}}
		return 0
	}
	hp := self + ":" + port
	if funnel && !st.Status.Has("funnel") {
		fmt.Fprintln(os.Stderr, "Funnel not available; \"funnel\" node attribute not set.")
		return 1
	}
	if target == "off" {
		delete(st.Serve.Web, hp)
		delete(st.Serve.AllowFunnel, hp)
		delete(st.Serve.TCP, port)
		return 0
	}
	if st.Serve.Web == nil {
		st.Serve.Web, st.Serve.TCP, st.Serve.AllowFunnel = map[string]*tailscale.WebServer{}, map[string]*tailscale.TCPHandler{}, map[string]bool{}
	}
	st.Serve.TCP[port] = &tailscale.TCPHandler{HTTPS: true}
	st.Serve.Web[hp] = &tailscale.WebServer{Handlers: map[string]*tailscale.Handler{"/": {Proxy: target}}}
	if funnel {
		st.Serve.AllowFunnel[hp] = true
	} else {
		delete(st.Serve.AllowFunnel, hp)
	}
	return 0
}
