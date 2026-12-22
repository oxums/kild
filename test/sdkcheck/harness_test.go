// Package sdkcheck drives a small component written with each SDK through sdk/BEHAVIOUR.md, from outside:
// it starts the program the way the host does and talks to it over its socket.
//
//	just test-sdks                       every SDK this machine can run
//	KILD_SDK_CHECK=rust just test-sdks   only these (comma list), and a missing one fails instead of being skipped
package sdkcheck

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/gen/kild/buildcache/v1/buildcachev1connect"
	"github.com/lu2000luk/kild/gen/kild/component/v1/componentv1connect"
	egressv1 "github.com/lu2000luk/kild/gen/kild/egress/v1"
	"github.com/lu2000luk/kild/gen/kild/egress/v1/egressv1connect"
	"github.com/lu2000luk/kild/gen/kild/function/v1/functionv1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const token = "0123456789abcdef-the-token"

// target is one SDK's check component.
type target struct {
	name string
	args []string // the program and its arguments
	bidi bool     // client streaming and both ways
	unix bool     // listens on unix sockets on this system
	// blocking: a handler in blocking code blocks the whole component (one thread).
	blocking bool
}

var goBinary string

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == parentArg {
		parentMain(os.Args[2:])
		return
	}
	dir, err := os.MkdirTemp("", "sdkcheck-")
	if err != nil {
		panic(err)
	}
	goBinary = filepath.Join(dir, "check.exe")
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

var buildGo = sync.OnceValue(func() error {
	out, err := exec.Command("go", "build", "-o", goBinary, "./testdata/go").CombinedOutput()
	if err != nil {
		return fmt.Errorf("go build: %w\n%s", err, out)
	}
	return nil
})

// each runs f for every SDK that can run here.
func each(t *testing.T, f func(t *testing.T, s target)) {
	if testing.Short() {
		t.Skip("starts a component of every SDK")
	}
	root := filepath.Join("..", "..")
	posix := runtime.GOOS != "windows"
	exe := map[bool]string{true: "", false: ".exe"}[posix]
	first := func(paths ...string) string {
		for _, p := range paths {
			if p == "" {
				continue
			}
			if _, err := os.Stat(p); err == nil {
				abs, _ := filepath.Abs(p)
				return abs
			}
		}
		return ""
	}
	var only []string
	if v := os.Getenv("KILD_SDK_CHECK"); v != "" {
		only = strings.Split(v, ",")
	}
	for _, s := range []struct {
		target
		find func() ([]string, string) // the command, or what to do to get one
	}{
		{target{name: "go", bidi: true, unix: true}, func() ([]string, string) {
			if err := buildGo(); err != nil {
				return nil, err.Error()
			}
			return []string{goBinary}, ""
		}},
		{target{name: "ts", unix: posix, blocking: true}, func() ([]string, string) {
			node, err := exec.LookPath("node")
			if err != nil || first(filepath.Join(root, "sdk/ts/node_modules/@bufbuild/protobuf")) == "" {
				return nil, "install Node.js 22.18 or newer and run `bun install` in sdk/ts"
			}
			// Version managers put a small program in front of node: signals and kills must reach node itself.
			if real, err := exec.Command(node, "-p", "process.execPath").Output(); err == nil {
				node = strings.TrimSpace(string(real))
			}
			return []string{node, first(filepath.Join(root, "sdk/ts/example/check.ts"))}, ""
		}},
		{target{name: "rust", bidi: true, unix: posix}, func() ([]string, string) {
			bin := first(os.Getenv("KILD_SDK_RUST_CHECK"), filepath.Join(root, "sdk/rust/target/debug/examples/check"+exe))
			return []string{bin}, "run `cargo build --example check --all-features` in sdk/rust, or name the binary in KILD_SDK_RUST_CHECK"
		}},
		{target{name: "python", bidi: true, unix: posix}, func() ([]string, string) {
			py := first(os.Getenv("KILD_SDK_PYTHON"), filepath.Join(root, "sdk/python/.venv/bin/python"), filepath.Join(root, "sdk/python/.venv/Scripts/python.exe"))
			return []string{py, first(filepath.Join(root, "sdk/python/tests/check.py"))}, "run `uv sync` in sdk/python, or name an interpreter that has the SDK in KILD_SDK_PYTHON"
		}},
	} {
		if only != nil && !slices.Contains(only, s.name) {
			continue
		}
		t.Run(s.name, func(t *testing.T) {
			t.Parallel() // a run is mostly waiting: for a start, a grace time
			args, fix := s.find()
			if len(args) == 0 || slices.Contains(args, "") {
				if only != nil {
					t.Fatalf("no %s component: %s", s.name, fix)
				}
				t.Skipf("no %s component: %s", s.name, fix)
			}
			s.args = args
			f(t, s.target)
		})
	}
}

// tail collects what a component prints on one stream.
type tail struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *tail) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *tail) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// run is one started component.
type run struct {
	t      *testing.T
	target target
	cmd    *exec.Cmd
	stdin  io.Closer
	stdout *tail
	stderr *tail
	exited chan struct{}
	dir    string // its state directory
	socket string
	hs     sdk.Handshake
	http   connect.HTTPClient // with the token
}

type opts struct {
	env    []string // added last
	unset  string   // a variable to leave out
	socket string
	unix   string // transport; default auto
}

// environ is the environment the host gives a component (core/component/runner.go).
func environ(dir, socket, transport string) []string {
	return append(os.Environ(),
		sdk.EnvMagic+"="+sdk.MagicValue, sdk.EnvProtocol+"=1", sdk.EnvSocket+"="+socket, sdk.EnvTransport+"="+transport,
		sdk.EnvToken+"="+token, sdk.EnvInstance+"=inst_check", sdk.EnvStateDir+"="+dir, sdk.EnvLogLevel+"=info")
}

// shortDir is a directory with a path short enough for a socket on every system.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "k")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// spawn starts the program without waiting for anything.
func spawn(t *testing.T, s target, o opts) *run {
	t.Helper()
	r := &run{t: t, target: s, stdout: &tail{}, stderr: &tail{}, exited: make(chan struct{}), dir: shortDir(t), socket: o.socket}
	if r.socket == "" {
		r.socket = filepath.Join(r.dir, "c.sock")
	}
	if o.unix == "" {
		o.unix = "auto"
	}
	r.cmd = exec.Command(s.args[0], s.args[1:]...)
	r.cmd.Env = append(environ(r.dir, r.socket, o.unix), o.env...)
	if o.unset != "" {
		r.cmd.Env = slices.DeleteFunc(r.cmd.Env, func(e string) bool { return strings.HasPrefix(e, o.unset+"=") })
	}
	r.cmd.Stdout, r.cmd.Stderr = r.stdout, r.stderr
	r.cmd.WaitDelay = 2 * time.Second // a program it left behind may hold the pipes
	in, err := r.cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	r.stdin = in
	if err := r.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = r.cmd.Wait(); close(r.exited) }()
	t.Cleanup(func() {
		_ = r.cmd.Process.Kill()
		<-r.exited
		if t.Failed() {
			t.Logf("stdout:\n%s\nstderr:\n%s", r.stdout, r.stderr)
		}
	})
	return r
}

// start waits for the start line and connects.
func start(t *testing.T, s target, o opts) *run {
	t.Helper()
	r := spawn(t, s, o)
	eventually(t, 15*time.Second, "a start line", func() bool {
		if r.done() {
			t.Fatalf("it exited with %d before the start line", r.cmd.ProcessState.ExitCode())
		}
		for line := range strings.Lines(r.stdout.String()) {
			if strings.HasPrefix(line, "kild|") && strings.HasSuffix(line, "\n") {
				hs, err := sdk.ParseHandshake(line)
				if err != nil {
					t.Fatal(err)
				}
				r.hs = hs
				return true
			}
		}
		return false
	})
	c := client(r.hs, "Bearer "+token)
	r.http = c
	t.Cleanup(c.CloseIdleConnections)
	return r
}

func (r *run) done() bool {
	select {
	case <-r.exited:
		return true
	default:
		return false
	}
}

// exit waits for the end of the process and returns its code.
func (r *run) exit(within time.Duration) int {
	r.t.Helper()
	select {
	case <-r.exited:
	case <-time.After(within):
		r.t.Fatalf("it was still running after %s", within)
	}
	return r.cmd.ProcessState.ExitCode()
}

const base = "http://component"

func (r *run) component() componentv1connect.ComponentServiceClient {
	return componentv1connect.NewComponentServiceClient(r.http, base)
}

func (r *run) egress() egressv1connect.EgressServiceClient {
	return egressv1connect.NewEgressServiceClient(r.http, base)
}

func (r *run) cache() buildcachev1connect.BuildCacheServiceClient {
	return buildcachev1connect.NewBuildCacheServiceClient(r.http, base)
}

func (r *run) function() functionv1connect.FunctionServiceClient {
	return functionv1connect.NewFunctionServiceClient(r.http, base)
}

// ensure calls the check component's one method and returns its answer.
func (r *run) ensure(ctx context.Context, project string) (string, error) {
	res, err := r.egress().Ensure(ctx, connect.NewRequest(&egressv1.EnsureRequest{ProjectId: project}))
	if err != nil {
		return "", err
	}
	return res.Msg.PublicAddress, nil
}

type withAuth struct {
	next http.RoundTripper
	auth string
}

func (a withAuth) RoundTrip(q *http.Request) (*http.Response, error) {
	q = q.Clone(q.Context())
	if a.auth != "" {
		q.Header.Set("Authorization", a.auth)
	}
	return a.next.RoundTrip(q)
}

func (a withAuth) CloseIdleConnections() { a.next.(*http.Transport).CloseIdleConnections() }

// client speaks HTTP/2 without TLS to the component, as the host does.
func client(hs sdk.Handshake, auth string) *http.Client {
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	return &http.Client{Transport: withAuth{auth: auth, next: &http.Transport{Protocols: &p, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, hs.Network, hs.Address)
	}}}}
}

func eventually(t *testing.T, within time.Duration, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(within); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("no %s within %s", what, within)
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	return c
}

func wantCode(t *testing.T, err error, code connect.Code, text string) {
	t.Helper()
	var ce *connect.Error
	if !errors.As(err, &ce) || ce.Code() != code || !strings.Contains(ce.Message(), text) {
		t.Errorf("got %v, want %s with %q", err, code, text)
	}
}
