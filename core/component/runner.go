package component

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component/wasmhost"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/require"
)

// Definition says how to run a component.
type Definition struct {
	ID      string      `json:"id"` // "c/fake"
	Mode    Mode        `json:"mode"`
	Binary  string      `json:"binary,omitempty"` // process mode
	Args    []string    `json:"args,omitempty"`
	Factory sdk.Factory `json:"-"` // in-process mode
	// Requirements are what its package needs on the host before it can say so itself (a Python); GetInfo's come after them.
	Requirements []require.Requirement `json:"-"`
	// Package is the drop-in package it was loaded from (D99); nil for built-ins.
	Package *PackageRef `json:"package,omitempty"`
	// Permissions is what its package declares: enforced in mode wasm, and only there.
	Permissions []Permission `json:"permissions,omitempty" nullable:"false" doc:"What its package says it does outside its own folder. In mode wasm Kild holds it to that, in every other mode it is the publisher's word."`
}

// errDraining is returned for calls made to an instance that is stopping.
var errDraining = connect.NewError(connect.CodeUnavailable, errors.New("component is draining"))

// proc is one running component process (or in-process server).
type proc struct {
	mode     Mode
	pid      int
	client   *http.Client
	baseURL  string
	done     chan struct{} // closed on exit
	exitErr  error         // read after done
	stop     func()        // graceful
	kill     func()
	inflight atomic.Int64
	idle     chan struct{} // signalled when inflight drops to zero
	draining atomic.Bool
	cleanup  func()
}

func (p *proc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// exitReason describes how the process ended.
func (p *proc) exitReason() string {
	if p.exitErr == nil {
		return "exited"
	}
	return p.exitErr.Error()
}

type startSpec struct {
	def        Definition
	instanceID string
	stateDir   string
	token      string
	socket     string
	transport  string
	logLevel   string
	maxLine    int
	handshake  time.Duration
	sink       func(LogLine)
	wasm       wasmhost.Options // mode wasm, or why it cannot run
	wasmErr    error
	ended      func() error // in-process: called once nothing is served any more; an error is why it ended
}

func start(ctx context.Context, s startSpec) (*proc, error) {
	if s.def.Mode == ModeNative { // the kild-shim host is a process-mode component (D99)
		return startProcess(ctx, s)
	}
	switch s.def.Mode {
	case ModeInProc:
		return startInProc(s)
	case ModeProcess:
		return startProcess(ctx, s)
	case ModeWasm:
		return startWasm(ctx, s)
	}
	return nil, fmt.Errorf("mode %q is not supported yet", s.def.Mode)
}

// ---- process mode ----

func startProcess(ctx context.Context, s startSpec) (*proc, error) {
	cmd := exec.Command(s.def.Binary, s.def.Args...)
	cmd.Env = append(os.Environ(),
		sdk.EnvMagic+"="+sdk.MagicValue,
		sdk.EnvProtocol+"="+strconv.Itoa(sdk.ProtocolVersion),
		sdk.EnvSocket+"="+s.socket,
		sdk.EnvTransport+"="+s.transport,
		sdk.EnvToken+"="+s.token,
		sdk.EnvInstance+"="+s.instanceID,
		sdk.EnvStateDir+"="+s.stateDir,
		sdk.EnvLogLevel+"="+s.logLevel,
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	isolateTree(cmd) // a kill reaches what the component started (proctree_*.go)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("spawn %s: %w", s.def.Binary, err)
	}
	p := &proc{mode: ModeProcess, pid: cmd.Process.Pid, done: make(chan struct{}), idle: make(chan struct{}, 1)}
	p.stop = func() { _ = stdin.Close() }
	p.kill = func() { _ = cmd.Process.Kill() }
	var releaseTree func()
	p.kill, releaseTree = treeKill(cmd)
	go func() { <-p.done; releaseTree() }()

	hs := make(chan string, 1)
	var first atomic.Pointer[string] // the first line on stdout that is not the start line, for the error
	var last []string                // the last lines on stderr before the start line; read once done is closed
	var readers sync.WaitGroup
	readers.Add(2)
	go func() {
		defer readers.Done()
		scanLines(stderr, s.maxLine, func(line string) {
			if last = append(last, cutText(line, 500)); len(last) > 8 { // enough for the end of a stack trace
				last = last[1:]
			}
			s.sink(parseLog(line, "stderr"))
		})
	}()
	go func() {
		defer readers.Done()
		got := false
		scanLines(stdout, s.maxLine, func(line string) {
			if !got && strings.HasPrefix(line, "kild|") {
				got = true
				hs <- line
				return
			}
			if !got {
				first.CompareAndSwap(nil, &line)
			}
			s.sink(LogLine{Time: time.Now(), Level: "info", Msg: line, Stream: "stdout"})
		})
	}()
	go func() {
		readers.Wait() // Wait must follow every read from the pipes
		p.exitErr = cmd.Wait()
		close(p.done)
	}()

	fail := func(err error) (*proc, error) {
		p.kill()
		<-p.done
		return nil, err
	}
	timer := time.NewTimer(s.handshake)
	defer timer.Stop()
	var line string
	select {
	case line = <-hs:
	case <-p.done:
		why := missingStartLine(first.Load())
		if len(last) > 0 { // its own words say more
			why = "It ended with:\n" + strings.Join(last, "\n")
		}
		return nil, fmt.Errorf("exited before the handshake: %s. %s", p.exitReason(), why)
	case <-timer.C:
		return fail(fmt.Errorf("no handshake within %s (component.handshake.timeout). %s", s.handshake, missingStartLine(first.Load())))
	case <-ctx.Done():
		return fail(ctx.Err())
	}
	h, err := sdk.ParseHandshake(line)
	if err != nil {
		return fail(err)
	}
	if h.Protocol != sdk.ProtocolVersion {
		return fail(permanent(fmt.Errorf("component speaks handshake protocol %d, host speaks %d", h.Protocol, sdk.ProtocolVersion)))
	}
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, h.Network, h.Address)
	}
	p.client, p.baseURL = newClient(p, dial, s.token), "http://component"
	if h.Network == "unix" {
		p.cleanup = func() { _ = os.Remove(h.Address) }
	}
	return p, nil
}

// missingStartLine says what came on stdout instead of the start line, and the exact line that is missing (sdk/BEHAVIOUR.md).
func missingStartLine(first *string) string {
	want := fmt.Sprintf("Once it listens it must print the line `kild|%d|unix|<the path in $%s>` or `kild|%d|tcp|127.0.0.1:<port>`; the SDKs do", sdk.ProtocolVersion, sdk.EnvSocket, sdk.ProtocolVersion)
	switch {
	case first == nil:
		return "It printed nothing on standard output. " + want
	case strings.Contains(*first, "kild|"):
		return fmt.Sprintf("Its start line came on the same line as other output: %q. End that output with a newline, or print it on standard error", cutText(*first, 200))
	}
	return fmt.Sprintf("The first line it printed on standard output was %q. %s", cutText(*first, 200), want)
}

func cutText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…"
}

// ---- in-process mode ----

func startInProc(s startSpec) (*proc, error) {
	if s.def.Factory == nil {
		return nil, permanent(fmt.Errorf("%s has no in-process factory", s.def.ID))
	}
	pr, pw := io.Pipe()
	logsDone := make(chan struct{})
	go func() { // before the factory runs: it may log, and the pipe blocks until read
		defer close(logsDone)
		scanLines(pr, s.maxLine, func(line string) { s.sink(parseLog(line, "stderr")) })
	}()
	env := &sdk.Env{InstanceID: s.instanceID, StateDir: s.stateDir, Logger: sdk.NewLogger(pw, s.logLevel)}
	srv, err := sdk.NewServer(s.def.Factory, env, s.token)
	if err != nil {
		_ = pw.Close()
		<-logsDone
		return nil, err
	}
	ln := newPipeListener()
	p := &proc{mode: ModeInProc, done: make(chan struct{}), idle: make(chan struct{}, 1)}
	p.stop = func() { go func() { _ = srv.Shutdown(context.Background()) }() }
	p.kill = srv.Kill
	go func() {
		p.exitErr = srv.Serve(ln)
		if s.ended != nil {
			if err := s.ended(); err != nil {
				p.exitErr = err
			}
		}
		_ = ln.Close()
		_ = pw.Close()
		<-logsDone
		close(p.done)
	}()
	p.client, p.baseURL = newClient(p, ln.dial, s.token), "http://component"
	return p, nil
}

// pipeListener is an in-memory net.Listener: Dial hands one end of a net.Pipe to Accept.
type pipeListener struct {
	ch   chan net.Conn
	done chan struct{}
	once sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{ch: make(chan net.Conn), done: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	a, b := net.Pipe()
	select {
	case l.ch <- b:
		return a, nil
	case <-l.done:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "inproc" }

// ---- client ----

func newClient(p *proc, dial func(context.Context, string, string) (net.Conn, error), token string) *http.Client {
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true) // h2c with prior knowledge: bidi streams work
	tr := &http.Transport{DialContext: dial, Protocols: &protocols, MaxIdleConnsPerHost: 4, IdleConnTimeout: time.Minute}
	return &http.Client{Transport: &countingTransport{p: p, next: tr, auth: "Bearer " + token}}
}

// countingTransport adds the token and tracks in-flight calls so Draining can wait for them.
type countingTransport struct {
	p    *proc
	next http.RoundTripper
	auth string
}

func (t *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.p.draining.Load() {
		return nil, errDraining
	}
	r = whole(r.Clone(r.Context()))
	r.Header.Set("Authorization", t.auth)
	t.p.inflight.Add(1)
	resp, err := t.next.RoundTrip(r)
	if err != nil {
		t.p.release()
		return nil, err
	}
	resp.Body = &countedBody{ReadCloser: resp.Body, done: t.p.release}
	return resp, nil
}

func (p *proc) release() {
	if p.inflight.Add(-1) == 0 {
		select {
		case p.idle <- struct{}{}:
		default:
		}
	}
}

type countedBody struct {
	io.ReadCloser
	once sync.Once
	done func()
}

func (b *countedBody) Close() error {
	b.once.Do(b.done)
	return b.ReadCloser.Close()
}

// ---- logs ----

// scanLines calls f for every line of r that is not empty. A line over max is cut; the ones after it still come.
func scanLines(r io.Reader, max int, f func(string)) {
	br := bufio.NewReaderSize(r, max)
	for {
		b, more, err := br.ReadLine()
		if line := strings.TrimRight(string(b), "\r"); line != "" {
			f(line)
		}
		for more && err == nil {
			_, more, err = br.ReadLine()
		}
		if err != nil {
			return
		}
	}
}

// parseLog reads one slog JSON line; anything else is kept as plain text.
func parseLog(line, stream string) LogLine {
	out := LogLine{Time: time.Now(), Level: "info", Msg: line, Stream: stream}
	if !strings.HasPrefix(line, "{") {
		return out
	}
	var m map[string]any
	if json.Unmarshal([]byte(line), &m) != nil {
		return out
	}
	if t, ok := m["time"].(string); ok {
		if ts, err := time.Parse(time.RFC3339Nano, t); err == nil {
			out.Time = ts
		}
	}
	if l, ok := m["level"].(string); ok {
		out.Level = strings.ToLower(l)
	}
	if msg, ok := m["msg"].(string); ok {
		out.Msg = msg
	}
	delete(m, "time")
	delete(m, "level")
	delete(m, "msg")
	if len(m) > 0 {
		out.Attrs = m
	}
	return out
}

// permanentError marks failures a restart cannot fix (no shared contract
// version, wrong component id). The supervisor goes straight to Degraded.
type permanentError struct{ error }

func (e permanentError) Unwrap() error { return e.error }

func permanent(err error) error { return permanentError{err} }

// unfitError is a host that misses something a component needs, such as a
// program that is not installed yet. A quick restart does not bring it, so the
// supervisor goes straight to Degraded, and looks again slowly: it may come.
type unfitError struct{ error }

func (e unfitError) Unwrap() error { return e.error }

// waitError is something a component needs that is not up yet, such as Docker
// while the server starts. It may come any moment, so the supervisor keeps
// asking at the backoff's pace, however often it was told to wait.
type waitError struct{ error }

func (e waitError) Unwrap() error { return e.error }

func isPermanent(err error) bool {
	var p permanentError
	return errors.As(err, &p)
}
