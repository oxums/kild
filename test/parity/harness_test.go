// Package parity runs the Railway parity checklist (checklist.json, from
// docs/11-platform-core.md) as end-to-end tests against a real `kild dev
// --reset` with fake components, through the public API only.
//
//	KILD_PARITY=1 go test ./test/parity/...      (or: just parity-go)
//
// Without KILD_PARITY=1 only the checklist drift check runs; every other test
// skips and says how to run it. Tunables (environment):
//
//	KILD_PARITY_PORTS    port range to pick a free kild port from (default 20100-20149)
//	KILD_PARITY_BIN      a prebuilt kild binary (default: go build ./cmd/kild into a temp dir)
//	KILD_PARITY_TIMEOUT  how long one wait may take (default 60s)
//	KILD_PARITY_POLL     poll interval of waits (default 150ms)
//	KILD_PARITY_STARTUP  how long kild may take to print its setup link (default 90s)
//	KILD_PARITY_VERBOSE  1: echo kild's output
package parity

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	enabled = os.Getenv("KILD_PARITY") == "1"
	srv     *server // set by TestMain when enabled
	owner   *client
)

const runHint = "KILD_PARITY=1 go test ./test/parity/... (or: just parity-go)"

func TestMain(m *testing.M) {
	if !enabled {
		os.Exit(m.Run())
	}
	s, err := start()
	if err != nil {
		fmt.Fprintln(os.Stderr, "parity: "+err.Error())
		if s != nil {
			s.stop()
		}
		os.Exit(1)
	}
	srv = s
	code := m.Run()
	s.stop()
	os.Exit(code)
}

func envDur(name string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(os.Getenv(name)); err == nil && d > 0 {
		return d
	}
	return def
}

var (
	waitTimeout = envDur("KILD_PARITY_TIMEOUT", 60*time.Second)
	pollEvery   = envDur("KILD_PARITY_POLL", 150*time.Millisecond)
)

// ---- the server ----

type server struct {
	base string
	cmd  *exec.Cmd
	tmp  string // binary and data dir live here; removed on stop

	exited  chan struct{} // closed once the process has ended
	waitErr error         // its exit error, set before exited closes

	mu  sync.Mutex
	out bytes.Buffer // kild's output, shown when startup fails
}

func (s *server) output() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.out.String()
}

func repoRoot() (string, error) {
	dir, err := filepath.Abs("../..")
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(dir, "cmd", "kild")); err != nil {
		return "", fmt.Errorf("repository root not found at %s (run the tests from test/parity with go test)", dir)
	}
	return dir, nil
}

// freePort returns the first port of KILD_PARITY_PORTS that nothing listens on.
func freePort() (int, error) {
	spec := os.Getenv("KILD_PARITY_PORTS")
	if spec == "" {
		spec = "20100-20149"
	}
	lo, hi, ok := strings.Cut(spec, "-")
	from, err1 := strconv.Atoi(strings.TrimSpace(lo))
	to, err2 := strconv.Atoi(strings.TrimSpace(hi))
	if !ok || err1 != nil || err2 != nil || from > to {
		return 0, fmt.Errorf("KILD_PARITY_PORTS=%q is not a range like 20100-20149", spec)
	}
	for p := from; p <= to; p++ {
		l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p))
		if err == nil {
			_ = l.Close()
			return p, nil
		}
	}
	return 0, fmt.Errorf("every port in %s is in use: stop what holds them, or set KILD_PARITY_PORTS to another free range", spec)
}

var setupLink = regexp.MustCompile(`https?://\S+/setup\?token=(\S+)`)

// start builds kild, runs `kild dev --reset` on a free port with its own
// data directory, and signs the owner up through the setup link it prints.
func start() (*server, error) {
	root, err := repoRoot()
	if err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp("", "kild-parity-")
	if err != nil {
		return nil, fmt.Errorf("creating a temp dir: %w (is the disk full? TMPDIR/TEMP must be writable)", err)
	}
	s := &server{tmp: tmp}
	bin := os.Getenv("KILD_PARITY_BIN")
	if bin == "" {
		exe := ""
		if runtime.GOOS == "windows" {
			exe = ".exe"
		}
		bin = filepath.Join(tmp, "kild-parity"+exe)
		build := exec.Command("go", "build", "-o", bin, "./cmd/kild")
		build.Dir = root
		build.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := build.CombinedOutput(); err != nil {
			return s, fmt.Errorf("go build ./cmd/kild failed (fix the build, or point KILD_PARITY_BIN at a binary):\n%s", out)
		}
	}
	port, err := freePort()
	if err != nil {
		return s, err
	}
	s.base = "http://127.0.0.1:" + strconv.Itoa(port)
	data := filepath.Join(tmp, "data-dev") // --reset wants "dev" in the name
	s.cmd = exec.Command(bin, "dev", "--reset", "--data", data, "--listen", "127.0.0.1:"+strconv.Itoa(port),
		"--web-url", s.base, "--log-level", "warn")
	s.cmd.Dir = root
	// Gateways listen inside the parity range, not on their defaults (:2222, :7690), which a
	// running dev instance may hold: the test would then talk to that server instead.
	s.cmd.Env = os.Environ()
	held := []net.Listener{}
	if l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port)); err == nil { // keep the dashboard's port taken while picking
		held = append(held, l)
	}
	for _, env := range []string{"KILD_SSHGW_LISTEN", "KILD_S3_GATEWAY_LISTEN"} {
		if os.Getenv(env) != "" {
			continue
		}
		p, err := freePort()
		if err != nil {
			return s, err
		}
		if l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p)); err == nil {
			held = append(held, l)
		}
		s.cmd.Env = append(s.cmd.Env, env+"=127.0.0.1:"+strconv.Itoa(p))
	}
	for _, l := range held {
		_ = l.Close()
	}
	pr, pw := io.Pipe()
	s.cmd.Stdout, s.cmd.Stderr = pw, pw
	if err := s.cmd.Start(); err != nil {
		return s, fmt.Errorf("starting %s: %w", bin, err)
	}
	tokens := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			s.mu.Lock()
			s.out.WriteString(line + "\n")
			s.mu.Unlock()
			if os.Getenv("KILD_PARITY_VERBOSE") == "1" {
				fmt.Fprintln(os.Stderr, "kild: "+line)
			}
			if m := setupLink.FindStringSubmatch(line); m != nil {
				select {
				case tokens <- m[1]:
				default:
				}
			}
		}
	}()
	s.exited = make(chan struct{})
	go func() { s.waitErr = s.cmd.Wait(); _ = pw.Close(); close(s.exited) }()

	var token string
	select {
	case token = <-tokens:
	case <-s.exited:
		s.cmd = nil
		return s, fmt.Errorf("kild exited before it was ready (%v). Its output:\n%s", s.waitErr, s.output())
	case <-time.After(envDur("KILD_PARITY_STARTUP", 90*time.Second)):
		return s, fmt.Errorf("kild printed no setup link within KILD_PARITY_STARTUP (%s). Its output:\n%s", envDur("KILD_PARITY_STARTUP", 90*time.Second), s.output())
	}

	c := newClient(s.base)
	if err := c.waitHealthy(); err != nil {
		return s, err
	}
	var sess struct {
		User struct{ Role string }
	}
	if err := c.call("POST", "/v1/setup", map[string]string{"token": token, "name": "Parity Owner", "email": "owner@parity.test",
		"password": "correct horse battery staple"}, &sess); err != nil {
		return s, fmt.Errorf("first-run setup: %w", err)
	}
	if err := c.call("POST", "/v1/setup/recovery-key/saved", nil, nil); err != nil {
		return s, fmt.Errorf("confirming the recovery key: %w", err)
	}
	owner = c
	return s, nil
}

// stop ends the kild this harness started (by its own handle, never by name) and removes the temp dir.
func (s *server) stop() {
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
		if s.exited != nil {
			select {
			case <-s.exited: // killed: its exit error is expected
			case <-time.After(15 * time.Second):
				fmt.Fprintf(os.Stderr, "parity: kild (pid %d) did not exit; stop it by hand\n", s.cmd.Process.Pid)
			}
		}
	}
	for i := 0; i < 20; i++ { // Windows keeps files locked for a moment after the process ends
		if err := os.RemoveAll(s.tmp); err == nil {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	fmt.Fprintf(os.Stderr, "parity: could not remove %s; delete it by hand\n", s.tmp)
}

// ---- the client ----

type client struct {
	base  string
	hc    *http.Client
	token string // Bearer token instead of the cookie, when set
}

func newClient(base string) *client {
	jar, _ := cookiejar.New(nil)
	return &client{base: base, hc: &http.Client{Jar: jar, Timeout: 30 * time.Second}}
}

// withToken is a client that authenticates with a Bearer token and no cookie.
func (c *client) withToken(tok string) *client {
	return &client{base: c.base, hc: &http.Client{Timeout: c.hc.Timeout}, token: tok}
}

// problem is an RFC 9457 answer.
type problem struct {
	Status int    `json:"status"`
	Code   string `json:"code"`
	Title  string `json:"title"`
	Detail string `json:"detail"`
}

type apiError struct {
	Method, Path string
	problem
	Raw string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("%s %s: %d %s", e.Method, e.Path, e.Status, e.Raw)
}

// raw sends a request and returns the status and body.
func (c *client) raw(method, path string, body any, headers ...string) (int, http.Header, []byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.base+path, rd)
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	for _, h := range headers {
		k, v, _ := strings.Cut(h, ":")
		req.Header.Set(strings.TrimSpace(k), strings.TrimSpace(v))
	}
	res, err := c.hc.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	return res.StatusCode, res.Header, b, err
}

// call sends a JSON request and decodes a 2xx answer into out; any other status is an *apiError.
func (c *client) call(method, path string, body, out any, headers ...string) error {
	code, _, b, err := c.raw(method, path, body, headers...)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	if code >= 300 {
		e := &apiError{Method: method, Path: path, Raw: string(b)}
		_ = json.Unmarshal(b, &e.problem)
		e.Status = code
		return e
	}
	if out != nil && len(b) > 0 {
		if err := json.Unmarshal(b, out); err != nil {
			return fmt.Errorf("%s %s: decoding %s: %w", method, path, b, err)
		}
	}
	return nil
}

func (c *client) waitHealthy() error {
	deadline := time.Now().Add(waitTimeout)
	for {
		var h struct{ Status string }
		err := c.call("GET", "/v1/health", nil, &h)
		if err == nil && h.Status == "ok" {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("GET /v1/health never answered ok within KILD_PARITY_TIMEOUT (%s): %v", waitTimeout, err)
		}
		time.Sleep(pollEvery)
	}
}

// ok is call that fails the test on error.
func (c *client) ok(t *testing.T, method, path string, body, out any, headers ...string) {
	t.Helper()
	if err := c.call(method, path, body, out, headers...); err != nil {
		t.Fatal(err)
	}
}

// fails asserts an error answer with this status (and code, when not empty) and returns it.
func (c *client) fails(t *testing.T, status int, code, method, path string, body any) problem {
	t.Helper()
	err := c.call(method, path, body, nil)
	e, isAPI := err.(*apiError)
	if !isAPI || e.Status != status || (code != "" && e.Code != code) {
		t.Fatalf("%s %s: want %d %s, got %v", method, path, status, code, err)
	}
	return e.problem
}

// ---- waits ----

// eventually polls fn until it returns true, failing with what() after waitTimeout.
func eventually(t *testing.T, what func() string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(waitTimeout)
	for !fn() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s (KILD_PARITY_TIMEOUT): %s", waitTimeout, what())
		}
		time.Sleep(pollEvery)
	}
}
