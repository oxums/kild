// Package isolate is the adapter both isolate runners share (D13): f/workerd
// and f/deno differ only in a Runtime (how to find, check and start the
// binary); bundling, the bootstrap, processes, invocation, logs and restart
// survival are here, so a function behaves the same on both.
//
// Each deployed function gets its own runtime process on a loopback port
// (Deno's permission flags are per process, so per-function flags need
// one; workerd follows for parity). The process is started at deploy and
// kept warm; one that died is started again on its next call.
package isolate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/sdk/go/require"
)

// Config is a runner instance's config (its JSON Schema lives with each runner).
type Config struct {
	Binary             string   `json:"binary"`             // path, or a name looked up on PATH
	StartTimeoutMs     int      `json:"startTimeoutMs"`     // how long a process may take to listen
	DefaultTimeoutMs   int      `json:"defaultTimeoutMs"`   // per call, when the function sets none
	MaxTimeoutMs       int      `json:"maxTimeoutMs"`       // upper bound of a function's own timeout
	MaxBundleBytes     int      `json:"maxBundleBytes"`     // source files, summed
	MaxResponseBytes   int      `json:"maxResponseBytes"`   // a larger response body is an error
	LogLines           int      `json:"logLines"`           // kept per function
	DefaultConcurrency int      `json:"defaultConcurrency"` // calls at once per function, when it sets none
	EgressDefault      []string `json:"egressDefault"`      // hosts a function reaches when it and its project set none; "*" = the internet
	LogSettleMs        *int     `json:"logSettleMs"`        // wait after the answer for its last log lines; nil: 1, 0: none
	// workerd
	CompatibilityDate  string   `json:"compatibilityDate"`
	CompatibilityFlags []string `json:"compatibilityFlags"`
	// deno
	DenyNet    []string `json:"denyNet"`
	ExtraFlags []string `json:"extraFlags"`
	CacheDir   string   `json:"cacheDir"` // DENO_DIR; empty: in the instance's state directory
}

func (c *Config) defaults() {
	if c.StartTimeoutMs <= 0 {
		c.StartTimeoutMs = 15_000
	}
	if c.DefaultTimeoutMs <= 0 {
		c.DefaultTimeoutMs = 30_000
	}
	if c.MaxTimeoutMs <= 0 {
		c.MaxTimeoutMs = 300_000
	}
	if c.MaxResponseBytes <= 0 {
		c.MaxResponseBytes = 10 << 20
	}
	if c.LogLines <= 0 {
		c.LogLines = 1000
	}
	if c.DefaultConcurrency <= 0 {
		c.DefaultConcurrency = 64
	}
}

// Launch is how a Runtime starts one function.
type Launch struct {
	Args []string          // after the binary
	Env  map[string]string // the process's whole environment (nothing is inherited)
}

// Runtime is what differs between f/workerd and f/deno.
type Runtime struct {
	ID       string // "f/deno"
	Name     string // "deno"
	Language []string
	// Requirement declares the binary and how to install it (D114): shown in errors and the add form.
	Requirement require.Requirement
	Permissions bool
	// VersionArgs prints the version (first line, e.g. "deno 2.6.8 (stable…)").
	VersionArgs []string
	// Prepare writes what the process needs into dir (the bundle is dir/worker.js) and says how to start it.
	Prepare func(cfg *Config, dir string, port int, m *functionv1.Manifest, env map[string]string) (Launch, error)
	// Check adds runtime-specific diagnostics (imports it cannot load, permissions).
	Check func(cfg *Config, m *functionv1.Manifest, b *Bundle) (errs, warns []string)
	// Assets is how imports of binary files reach the code (bundle.go).
	Assets Assets
}

// Adapter hosts functions for one runner instance.
type Adapter struct {
	rt       *Runtime
	stateDir string
	log      *slog.Logger
	cfg      func() *Config

	mu  sync.Mutex
	fns map[string]*fn

	binMu      sync.Mutex
	binPath    string
	binVersion string
	binErr     error
	binFor     string
}

type fn struct {
	m       *functionv1.Manifest
	dir     string
	port    int
	cmd     *exec.Cmd
	done    chan struct{}
	state   string
	message string
	at      time.Time
	sem     chan struct{}
	logs    *ring
	mu      sync.Mutex // start/stop of this function's process
	smu     sync.Mutex
	socks   map[*sock]struct{} // open WebSocket sessions (socket.go)
}

// New makes an adapter keeping its files under stateDir.
func New(rt *Runtime, stateDir string, log *slog.Logger, cfg func() *Config) *Adapter {
	return &Adapter{rt: rt, stateDir: stateDir, log: log, cfg: cfg, fns: map[string]*fn{}}
}

func (a *Adapter) conf() *Config {
	c := *a.cfg()
	c.defaults()
	return &c
}

// Binary finds the runtime binary and its version, cached per configured path.
func (a *Adapter) Binary() (string, string, error) {
	cfg := a.conf()
	a.binMu.Lock()
	defer a.binMu.Unlock()
	if a.binFor == cfg.Binary && (a.binPath != "" || a.binErr != nil) {
		return a.binPath, a.binVersion, a.binErr
	}
	a.binFor, a.binPath, a.binVersion, a.binErr = cfg.Binary, "", "", nil
	name := cfg.Binary
	if name == "" {
		name = a.rt.Name
	}
	p, err := exec.LookPath(name)
	if err != nil && name == a.rt.Name && len(a.rt.Requirement.Binaries) > 0 {
		p, err = a.rt.Requirement.Find() // the default also where the no-root installs put it
	}
	if err != nil {
		a.binErr = fmt.Errorf("%s was not found (looked for %q%s). %s. Then restart this runner, or set its binary path in Settings → Components → %s",
			a.rt.Name, name, onPath(name), a.rt.Requirement.FixFor(require.LocalFacts()), a.rt.ID)
		return "", "", a.binErr
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, p, a.rt.VersionArgs...).Output()
	if err != nil {
		a.binErr = fmt.Errorf("%s at %s does not run (%v): it may be for another OS or CPU architecture. Reinstall it for this host. %s", a.rt.Name, p, err, a.rt.Requirement.Fix())
		return "", "", a.binErr
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	a.binPath, a.binVersion = p, strings.TrimSpace(line)
	return a.binPath, a.binVersion, nil
}

func onPath(name string) string {
	if strings.ContainsAny(name, `/\`) {
		return ""
	}
	return " on PATH"
}

// ResetBinary forgets the cached lookup (after a config change or an install).
func (a *Adapter) ResetBinary() {
	a.binMu.Lock()
	a.binFor, a.binPath, a.binErr = "\x00", "", nil
	a.binMu.Unlock()
}

func (a *Adapter) dirOf(fid string) string { return filepath.Join(a.stateDir, "functions", safe(fid)) }

func safe(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, s)
}

// Deploy bundles m and starts it, replacing the version running now only
// once the new one listens. Idempotent on m.Version.
func (a *Adapter) Deploy(ctx context.Context, m *functionv1.Manifest) (*functionv1.Deployment, error) {
	bin, version, err := a.Binary()
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	a.mu.Lock()
	old := a.fns[m.FunctionId]
	a.mu.Unlock()
	if old != nil && old.m.Version == m.Version && m.Version != "" && old.alive() {
		return old.view(version), nil
	}
	cfg := a.conf()
	b, err := BuildWith(m.Files, m.Entry, sortedKeys(m.Env), a.rt.Assets)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	dir := filepath.Join(a.dirOf(m.FunctionId), safe(m.Version)+"-"+strconv.FormatInt(time.Now().UnixNano(), 36))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("create %s: %w (is the runner's state directory writable?)", dir, err))
	}
	if err := os.WriteFile(filepath.Join(dir, "worker.js"), b.Code, 0o600); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if err := WriteAssets(dir, m.Files); err != nil { // binary files next to the bundle (D121)
		_ = os.RemoveAll(dir)
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	f := &fn{m: m, dir: dir, logs: newRing(cfg.LogLines), sem: make(chan struct{}, concurrency(m, cfg)), at: time.Now()}
	if err := a.start(ctx, f, bin, cfg); err != nil {
		_ = os.RemoveAll(dir)
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	a.mu.Lock()
	old = a.fns[m.FunctionId]
	a.fns[m.FunctionId] = f
	a.mu.Unlock()
	if old != nil {
		retire := func() { old.stop(); _ = os.RemoveAll(old.dir) }
		if old.sockets() == 0 && len(old.sem) == 0 {
			retire()
		} else {
			go func() {
				old.drain() // its WebSocket sessions get their grace, then 1012
				// Its calls end too, each within its own time limit, and no other begins.
				for range cap(old.sem) {
					old.sem <- struct{}{}
				}
				retire()
			}()
		}
	}
	if err := a.persist(f); err != nil {
		a.log.Warn("could not save the function for restarts", "function", m.FunctionId, "err", err)
	}
	return f.view(version), nil
}

func concurrency(m *functionv1.Manifest, cfg *Config) int {
	if n := int(m.GetLimits().GetConcurrency()); n > 0 {
		return n
	}
	return cfg.DefaultConcurrency
}

// start launches f's process and waits until it listens.
func (a *Adapter) start(ctx context.Context, f *fn, bin string, cfg *Config) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	port, err := freePort()
	if err != nil {
		return fmt.Errorf("no free loopback port for the function: %w", err)
	}
	l, err := a.rt.Prepare(cfg, f.dir, port, f.m, envWith(f.m))
	if err != nil {
		return err
	}
	cmd := exec.Command(bin, l.Args...) //nolint:gosec // the configured runtime binary
	cmd.Dir = f.dir
	cmd.Env = flatten(l.Env)
	SetProcAttrs(cmd)
	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", a.rt.Name, err)
	}
	TieToServer(cmd)
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); f.logs.read(stdout, "info", f.m.FunctionId) }()
	go func() { defer wg.Done(); f.logs.read(stderr, "error", f.m.FunctionId) }()
	go func() { wg.Wait(); _ = cmd.Wait(); close(done) }()
	f.cmd, f.done, f.port, f.state, f.message = cmd, done, port, "starting", ""
	deadline := time.Now().Add(time.Duration(cfg.StartTimeoutMs) * time.Millisecond)
	for {
		select {
		case <-done:
			f.state = "failed"
			f.message = fmt.Sprintf("%s exited before it listened (exit status %d). Its last output: %s", a.rt.Name, cmd.ProcessState.ExitCode(), f.logs.tail(8))
			return errors.New(f.message)
		case <-ctx.Done():
			f.kill()
			return ctx.Err()
		default:
		}
		if c, err := net.DialTimeout("tcp", addr(port), 200*time.Millisecond); err == nil {
			_ = c.Close()
			f.state = "running"
			return nil
		}
		if time.Now().After(deadline) {
			f.kill()
			f.state = "failed"
			f.message = fmt.Sprintf("%s did not listen within %s (startTimeoutMs). Its last output: %s. Raise startTimeoutMs if the host is slow.",
				a.rt.Name, time.Duration(cfg.StartTimeoutMs)*time.Millisecond, f.logs.tail(8))
			return errors.New(f.message)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func envWith(m *functionv1.Manifest) map[string]string {
	env := make(map[string]string, len(m.Env)+1)
	for k, v := range m.Env {
		env[k] = v
	}
	if m.TriggerToken != "" {
		env["KILD_TRIGGER_TOKEN"] = m.TriggerToken
	}
	return env
}

func flatten(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

// BaseEnv is what a runtime process needs from the host (never the server's own variables, which hold secrets).
func BaseEnv() map[string]string {
	out := map[string]string{}
	for _, k := range []string{"PATH", "HOME", "TMPDIR", "TEMP", "TMP", "SystemRoot", "SYSTEMROOT", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "TZ", "LANG"} {
		if v, ok := os.LookupEnv(k); ok {
			out[k] = v
		}
	}
	return out
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func addr(port int) string { return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) }

func (f *fn) alive() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.done == nil {
		return false
	}
	select {
	case <-f.done:
		return false
	default:
		return f.state == "running"
	}
}

func (f *fn) kill() {
	if f.cmd != nil && f.cmd.Process != nil {
		_ = f.cmd.Process.Kill()
	}
	if f.done != nil {
		select {
		case <-f.done:
		case <-time.After(5 * time.Second):
		}
	}
}

func (f *fn) stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.kill()
	f.state = "stopped"
}

func (f *fn) view(runtime string) *functionv1.Deployment {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &functionv1.Deployment{FunctionId: f.m.FunctionId, Version: f.m.Version, State: f.state, Message: f.message, DeployedAtMs: f.at.UnixMilli(), Runtime: runtime}
}

// ready is the deployed function fid with its process running (started again if it had stopped).
func (a *Adapter) ready(ctx context.Context, fid string) (*fn, *Config, error) {
	a.mu.Lock()
	f := a.fns[fid]
	a.mu.Unlock()
	if f == nil {
		return nil, nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("function %s is not deployed on this runner: deploy it first", fid))
	}
	cfg := a.conf()
	if !f.alive() {
		bin, _, err := a.Binary()
		if err != nil {
			return nil, nil, connect.NewError(connect.CodeFailedPrecondition, err)
		}
		f.logs.add("warn", "the runtime process had stopped: starting it again (cold start)", f.m.FunctionId)
		if err := a.start(ctx, f, bin, cfg); err != nil {
			return nil, nil, connect.NewError(connect.CodeUnavailable, err)
		}
	}
	return f, cfg, nil
}

// timeoutOf is one call's limit: the request's, the function's, else the runner default, up to maxTimeoutMs.
func timeoutOf(req *functionv1.InvokeRequest, f *fn, cfg *Config) time.Duration {
	t := time.Duration(firstNonZero(req.GetTimeoutMs(), f.m.GetLimits().GetTimeoutMs(), uint32(cfg.DefaultTimeoutMs))) * time.Millisecond //nolint:gosec // config range
	return min(t, time.Duration(cfg.MaxTimeoutMs)*time.Millisecond)
}

// Invoke calls a deployed function over HTTP on its loopback port.
func (a *Adapter) Invoke(ctx context.Context, req *functionv1.InvokeRequest) (*functionv1.InvokeResponse, error) {
	came := time.Now()
	f, cfg, err := a.ready(ctx, req.FunctionId)
	if err != nil {
		return nil, err
	}
	timeout := timeoutOf(req, f, cfg)
	wait, end := timeout, time.Now().Add(timeout) // the wait for a slot is part of its time
	if req.WaitMs > 0 {
		wait = time.Duration(req.WaitMs) * time.Millisecond
		end = came.Add(wait)
	}
	slot, stop := context.WithDeadline(ctx, end)
	defer stop()
	busy := fmt.Sprintf("all %d concurrent slots of this function stayed busy for %s: raise its concurrency limit or make calls faster", cap(f.sem), wait)
	select {
	case f.sem <- struct{}{}:
		defer func() { <-f.sem }()
		busy = fmt.Sprintf("the function took longer than %s to start: try again", wait)
	case <-slot.Done():
	}
	if slot.Err() != nil { // also with a slot: whoever asked may count on it that it does not begin any more
		return &functionv1.InvokeResponse{Status: 429, Error: busy}, nil
	}
	if req.WaitMs > 0 {
		end = time.Now().Add(timeout)
	}
	ctx, cancel := context.WithDeadline(ctx, end)
	defer cancel()
	hr := req.GetRequest()
	method := hr.GetMethod()
	if method == "" {
		method = http.MethodGet
	}
	p := hr.GetPath()
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	u := "http://" + addr(f.port) + p
	if hr.GetQuery() != "" {
		u += "?" + hr.GetQuery()
	}
	r, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(hr.GetBody()))
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	for _, h := range hr.GetHeaders() {
		if strings.EqualFold(h.Name, "host") { // the name the function was called at, not the runtime's local address
			r.Host = h.Value
			continue
		}
		r.Header.Add(h.Name, h.Value)
	}
	if req.Traceparent != "" {
		r.Header.Set("traceparent", req.Traceparent)
	}
	from := f.logs.seq()
	start := time.Now()
	res, err := http.DefaultTransport.RoundTrip(r)
	out := &functionv1.InvokeResponse{}
	if err != nil {
		out.Status = http.StatusBadGateway
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			out.Status, out.Error = http.StatusGatewayTimeout, fmt.Sprintf("the function did not answer within %s: make it faster or raise its timeout (limits.timeoutMs, up to the runner's maxTimeoutMs)", timeout)
		} else {
			out.Error = fmt.Sprintf("the runtime process did not answer: %v. Its last output: %s", err, f.logs.tail(5))
		}
	} else {
		body, rerr := io.ReadAll(io.LimitReader(res.Body, int64(cfg.MaxResponseBytes)+1))
		_ = res.Body.Close()
		switch {
		case rerr != nil:
			out.Status, out.Error = http.StatusBadGateway, "reading the response: "+rerr.Error()
		case len(body) > cfg.MaxResponseBytes:
			out.Status, out.Error = http.StatusBadGateway, fmt.Sprintf("the response is over %d bytes (maxResponseBytes): stream big results to a bucket instead", cfg.MaxResponseBytes)
		default:
			out.Status, out.Body = uint32(res.StatusCode), body //nolint:gosec // HTTP status codes fit
			for k, vs := range res.Header {
				for _, v := range vs {
					out.Headers = append(out.Headers, &functionv1.Header{Name: strings.ToLower(k), Value: v})
				}
			}
		}
	}
	out.DurationMs = uint32(min(time.Since(start).Milliseconds(), 1<<31)) //nolint:gosec // bounded
	if settle := logSettle(cfg); settle > 0 {
		time.Sleep(settle) // let lines printed just before the answer reach the pipe readers; later ones still reach the logs
	}
	out.Logs = f.logs.since(from, 200)
	return out, nil
}

// logSettle is how long Invoke waits for the answer's last log lines (logSettleMs, default 1 ms).
func logSettle(cfg *Config) time.Duration {
	if cfg.LogSettleMs == nil {
		return time.Millisecond
	}
	return time.Duration(max(0, *cfg.LogSettleMs)) * time.Millisecond
}

func firstNonZero(vs ...uint32) uint32 {
	for _, v := range vs {
		if v > 0 {
			return v
		}
	}
	return 0
}

// Remove stops a function and deletes its files.
func (a *Adapter) Remove(fid string) {
	a.mu.Lock()
	f := a.fns[fid]
	delete(a.fns, fid)
	a.mu.Unlock()
	if f != nil {
		f.stop()
	}
	_ = os.RemoveAll(a.dirOf(fid))
}

// List reports every hosted function.
func (a *Adapter) List() []*functionv1.Deployment {
	_, version, _ := a.Binary()
	a.mu.Lock()
	fs := make([]*fn, 0, len(a.fns))
	for _, f := range a.fns {
		fs = append(fs, f)
	}
	a.mu.Unlock()
	out := make([]*functionv1.Deployment, 0, len(fs))
	for _, f := range fs {
		d := f.view(version)
		if d.State == "running" && !f.alive() {
			d.State, d.Message = "stopped", "the runtime process exited; the next call starts it again"
		}
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].FunctionId < out[j].FunctionId })
	return out
}

// Logs returns a function's buffered output after seq.
func (a *Adapter) Logs(fid string, after uint64, limit int) ([]*functionv1.LogLine, uint64, error) {
	a.mu.Lock()
	f := a.fns[fid]
	a.mu.Unlock()
	if f == nil {
		return nil, after, connect.NewError(connect.CodeNotFound, fmt.Errorf("function %s is not deployed on this runner", fid))
	}
	if limit <= 0 {
		limit = 500
	}
	lines := f.logs.since(after, limit)
	next := after
	if len(lines) > 0 {
		next = lines[len(lines)-1].Seq
	}
	return lines, next, nil
}

// Close stops every process (the functions are started again from disk by the next instance).
func (a *Adapter) Close() {
	a.mu.Lock()
	fs := a.fns
	a.fns = map[string]*fn{}
	a.mu.Unlock()
	for _, f := range fs {
		f.stop()
	}
}

// ---- restart survival ----

type saved struct {
	Manifest json.RawMessage `json:"manifest"`
	Dir      string          `json:"dir"`
}

func (a *Adapter) persist(f *fn) error {
	if a.stateDir == "" {
		return nil
	}
	m, err := protoJSON(f.m)
	if err != nil {
		return err
	}
	data, _ := json.Marshal(saved{Manifest: m, Dir: filepath.Base(f.dir)})
	p := filepath.Join(a.dirOf(f.m.FunctionId), "deployed.json")
	if err := os.WriteFile(p+".tmp", data, 0o600); err != nil {
		return err
	}
	return os.Rename(p+".tmp", p)
}

// Restore loads the functions deployed before a restart; their processes
// start on first call (or now, when eager). Unreadable entries are skipped.
func (a *Adapter) Restore(ctx context.Context, eager bool) {
	if a.stateDir == "" {
		return
	}
	entries, _ := os.ReadDir(filepath.Join(a.stateDir, "functions"))
	cfg := a.conf()
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(a.stateDir, "functions", e.Name(), "deployed.json"))
		if err != nil {
			continue
		}
		var s saved
		m := &functionv1.Manifest{}
		if json.Unmarshal(data, &s) != nil || protoUnJSON(s.Manifest, m) != nil {
			continue
		}
		f := &fn{m: m, dir: filepath.Join(a.dirOf(m.FunctionId), s.Dir), logs: newRing(cfg.LogLines), sem: make(chan struct{}, concurrency(m, cfg)), state: "stopped", at: time.Now()}
		a.mu.Lock()
		if a.fns[m.FunctionId] == nil {
			a.fns[m.FunctionId] = f
		}
		a.mu.Unlock()
		if eager {
			if bin, _, err := a.Binary(); err == nil {
				if err := a.start(ctx, f, bin, cfg); err != nil {
					a.log.Warn("could not restart a function", "function", m.FunctionId, "err", err)
				}
			}
		}
	}
}
