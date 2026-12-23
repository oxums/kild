package wasm

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/plugins/function/internal/isolate"
	"github.com/lu2000luk/kild/sdk/go/fnstream"
)

// The control protocol: tools/f-wasm/README.md, src/config.rs and
// src/control.rs. Unknown and missing fields are errors there.

// engine is the part of the runner's Config that a process keeps for life:
// another value needs another process.
type engine struct {
	StateDir            string `json:"stateDir"`
	MaxAgeMs            uint32 `json:"maxAgeMs"`
	PoolSlots           uint32 `json:"poolSlots"`
	MemoryBytes         uint64 `json:"memoryBytes"`
	MaxMemoryTotal      uint64 `json:"maxMemoryTotal"`
	ProjectShare        uint32 `json:"projectShare"`
	TableElements       uint64 `json:"tableElements"`
	EpochTickMs         uint64 `json:"epochTickMs"`
	CompileJobs         int    `json:"compileJobs"`
	CacheBytes          uint64 `json:"cacheBytes"`
	LogLinesPerCall     uint64 `json:"logLinesPerCall"`
	LogLineBytes        int    `json:"logLineBytes"`
	OutboundConcurrency uint64 `json:"outboundConcurrency"`
	ConnectTimeoutMs    uint64 `json:"connectTimeoutMs"`
	DrainMs             int64  `json:"drainMs"`
	PoolWaitMs          uint32 `json:"poolWaitMs"`
	ReuseIdleMs         uint64 `json:"reuseIdleMs"`
	ReuseMaxRequests    uint32 `json:"reuseMaxRequests"`
	ReuseMemoryPercent  uint32 `json:"reuseMemoryPercent"`
	Wasi03              bool   `json:"wasi03"`
	Sandbox             string `json:"sandbox"`
	Gvisor              string `json:"-"` // ours: how the process is started
}

type hello struct {
	engine
	Key    string `json:"key"` // signs calls to this process and to no other
	Listen listen `json:"listen"`
	Node   node   `json:"node"`
}

type listen struct {
	Network string `json:"network"`
	Address string `json:"address"`
}

// spec is a function as the runner takes it (FunctionSpec).
type spec struct {
	ID           string            `json:"id"`
	Project      string            `json:"project"`
	Version      string            `json:"version"`
	Path         string            `json:"path"`
	Digest       string            `json:"digest"`
	Env          map[string]string `json:"env"`
	MemoryBytes  uint64            `json:"memoryBytes"`
	TimeoutMs    uint32            `json:"timeoutMs"`
	Concurrency  uint32            `json:"concurrency"`
	Fuel         uint64            `json:"fuel"`
	Reuse        bool              `json:"reuse"`
	Precompiled  bool              `json:"precompiled"` // an admin trusts this digest
	Compiled     *compiledSpec     `json:"compiled,omitempty"`
	TriggerToken string            `json:"triggerToken"`
	Egress       egress            `json:"egress"`
}

type egress struct {
	Allowlist bool     `json:"allowlist"`
	Cidrs     []string `json:"cidrs"`
	Domains   []string `json:"domains"`
	Device    string   `json:"device"`
	Net       []string `json:"net"` // null: no list of its own; []: nothing
}

type command struct {
	ID       uint64 `json:"id"`
	Op       string `json:"op"`
	Function any    `json:"function,omitempty"` // a spec, or an id
	Node     *node  `json:"node,omitempty"`
	// api: where the data API is, and what the functions it names have now
	door
	Functions map[string]access `json:"functions,omitzero"`
}

type event struct {
	Event string `json:"event"`
	// ready
	Network  string   `json:"network"`
	Address  string   `json:"address"`
	Version  string   `json:"version"`
	Warnings []string `json:"warnings"`
	Targets  []string `json:"targets"` // for compiled code: without and with fuel
	// reply, fatal
	ID      uint64   `json:"id"`
	Error   string   `json:"error"`
	Exports []string `json:"exports"`
	Unused  string   `json:"unused"` // why it did not use the compiled code it got
	// log, dropped
	Function   string `json:"function"`
	Level      string `json:"level"`
	Text       string `json:"text"`
	Time       int64  `json:"time"`
	Invocation string `json:"invocation"`
	Trace      string `json:"trace"`
	Span       string `json:"span"`
	// dropped
	Lines uint64 `json:"lines"`
}

// refused is what the runner says is wrong with a function.
type refused string

func (e refused) Error() string { return string(e) }

// errGone: the process ended before it answered.
var errGone = errors.New("the runner process stopped")

// proc is one f-wasm process.
type proc struct {
	engine   engine
	bin      binary
	dns      []os.FileInfo
	log      *slog.Logger
	endpoint *functionv1.StreamEndpoint
	client   *fnstream.Client
	version  string
	targets  []string
	gvisor   bool // it runs inside gVisor

	cmd  *exec.Cmd
	out  chan []byte // lines for its stdin
	up   chan event  // ready or fatal, the first of them
	done chan struct{}
	// Set before done closes:
	exit string   // how it ended
	lost []string // the functions whose deploy it had not answered; none when it was told to end

	fatal string // why it gave up, from its stdout

	mu      sync.Mutex
	last    uint64
	waiting map[uint64]waiter
	exports map[string][]string // what each function answers
	unused  map[string]string   // until spoiled asks

	nodeMu   sync.Mutex // one change of the server's network rules at a time
	accessMu sync.Mutex // the same for the functions' tokens

	// Guarded by Runner.mu:
	gone     bool
	retired  bool
	loaded   map[string]string // function id → hash of the spec it runs
	failed   map[string]failure
	loadedAt time.Time     // when it had every function for the first time
	calls    int           // buffered calls on it
	idle     chan struct{} // once retired: closed when calls is 0
	// What it has of Runner.door and Runner.access.
	door   door
	access map[string]access
}

type waiter struct {
	function string // of a deploy
	reply    chan string
}

type failure struct{ hash, why string }

// processEnv is all the process gets of the server's environment: nothing
// secret, and where the system's certificates are if that was changed.
func processEnv() []string {
	env := isolate.BaseEnv()
	for _, k := range []string{"SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if v, ok := os.LookupEnv(k); ok {
			env[k] = v
		}
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	slices.Sort(out)
	return out
}

// maxSocketPath is what fits in sockaddr_un with its final zero.
const maxSocketPath = 107

// socketIn picks where a process listens: a socket of its own in dir, or in a
// short private directory when dir's path is too long for one.
func socketIn(dir, name string) (l listen, cleanup func(), err error) {
	if runtime.GOOS != "linux" {
		return listen{"tcp", "127.0.0.1:0"}, func() {}, nil
	}
	p := filepath.Join(dir, name)
	if len(p) <= maxSocketPath {
		return listen{"unix", p}, func() { _ = os.Remove(p) }, nil
	}
	for _, base := range []string{os.TempDir(), "/tmp"} {
		tmp, terr := os.MkdirTemp(base, "kild-fw-") // 0700
		if terr != nil {
			err = terr
			continue
		}
		if p = filepath.Join(tmp, "s"); len(p) <= maxSocketPath {
			return listen{"unix", p}, func() { _ = os.RemoveAll(tmp) }, nil
		}
		_ = os.RemoveAll(tmp)
	}
	return listen{}, nil, fmt.Errorf("no place for the runner's socket: %s is longer than the %d characters a socket path may have, and no private directory could be made in /tmp (%v). Make /tmp writable for Kild's user, or move Kild's data directory to a shorter path", p, maxSocketPath, err)
}

// spawn starts a process and waits until it serves or ctx ends. on gets its
// log events; ended is called once, before done closes. cmd is the program, or
// what runs it (gvisor.go).
func spawn(ctx context.Context, p *proc, cmd *exec.Cmd, h hello, cleanup func(), on func(event), ended func()) error {
	first, err := json.Marshal(h)
	if err != nil {
		cleanup()
		return err
	}
	cmd.Dir, cmd.Env = h.StateDir, processEnv()
	isolate.SetProcAttrs(cmd)
	stdin, err1 := cmd.StdinPipe()
	stdout, err2 := cmd.StdoutPipe()
	stderr, err3 := cmd.StderrPipe()
	if err := errors.Join(err1, err2, err3); err != nil {
		cleanup()
		return err
	}
	p.cmd, p.out, p.up, p.done, p.waiting, p.exports = cmd, make(chan []byte), make(chan event, 1), make(chan struct{}), map[uint64]waiter{}, map[string][]string{}
	p.unused = map[string]string{}

	started := make(chan error, 1)
	go func() {
		// On Linux the process dies with the thread that started it
		// (golang.org/issue/27505), so that thread stays for as long.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if err := cmd.Start(); err != nil {
			cleanup()
			started <- err
			return
		}
		isolate.TieToServer(cmd)
		started <- nil
		var tail string
		var readers sync.WaitGroup
		readers.Go(func() { p.read(stdout, h.LogLineBytes, on) })
		readers.Go(func() { tail = p.stderr(stderr) })
		readers.Wait()
		_ = cmd.Wait() // ProcessState says it better
		p.exit = cmd.ProcessState.String()
		if p.fatal != "" {
			p.exit += ": " + p.fatal
		}
		if tail != "" {
			p.exit += "; its last output: " + tail
		}
		told := toldToEnd(cmd.ProcessState)
		p.mu.Lock()
		for _, w := range p.waiting {
			if w.function != "" && !told {
				p.lost = append(p.lost, w.function)
			}
		}
		p.mu.Unlock()
		cleanup() // before done: whoever waits for the end finds nothing left
		ended()
		close(p.done)
	}()
	if err := <-started; err != nil {
		return fmt.Errorf("%s did not start: %w. Check that it is the build for this system and that Kild's user may run it", cmd.Path, err)
	}
	go func() {
		line := first
		for {
			if _, err := stdin.Write(append(line, '\n')); err != nil {
				return // it ended: done says so
			}
			select {
			case line = <-p.out:
			case <-p.done:
				return
			}
		}
	}()

	var up event
	select {
	case up = <-p.up:
	case <-p.done:
		select {
		case up = <-p.up:
		default:
			return fmt.Errorf("f-wasm stopped before it was ready (%s)", p.exit)
		}
	case <-ctx.Done():
		p.kill()
		return fmt.Errorf("f-wasm did not get ready in time (startTimeoutMs in the runner's settings): %w. Raise it if this server is slow", ctx.Err())
	}
	if up.Event == "fatal" {
		p.kill()
		return errors.New(up.Error)
	}
	key, err := hex.DecodeString(h.Key)
	if err != nil {
		p.kill()
		return err
	}
	p.version = "f-wasm " + up.Version
	if len(up.Targets) == 2 {
		p.targets = up.Targets
	}
	p.endpoint = &functionv1.StreamEndpoint{Network: up.Network, Address: up.Address, Key: key, MaxAgeMs: h.MaxAgeMs}
	p.client = fnstream.New(p.endpoint)
	for _, w := range up.Warnings {
		p.log.Warn(w)
	}
	return nil
}

// toldToEnd reports whether a process ended because somebody wanted it to, so
// that no function it was loading is to blame: it was drained, or it got the
// SIGTERM that systemd sends to every process of a service (143 is what runsc
// makes of that).
func toldToEnd(s *os.ProcessState) bool {
	return s.Success() || s.ExitCode() == 143 || s.String() == "signal: terminated"
}

// read handles the process's events until its stdout ends.
func (p *proc) read(r io.Reader, lineBytes int, on func(event)) {
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 6*lineBytes+1<<20) // JSON may write one byte as six
	for sc.Scan() {
		var e event
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			p.log.Warn("f-wasm wrote something that is not an event", "line", sc.Text())
			continue
		}
		switch e.Event {
		case "ready", "fatal":
			p.fatal = e.Error
			select {
			case p.up <- e:
			default:
			}
		case "reply":
			p.mu.Lock()
			w, ok := p.waiting[e.ID]
			delete(p.waiting, e.ID)
			if ok && w.function != "" && e.Error == "" {
				p.exports[w.function], p.unused[w.function] = e.Exports, e.Unused
			}
			p.mu.Unlock()
			if ok {
				w.reply <- e.Error
			}
		default:
			on(e)
		}
	}
	if err := sc.Err(); err != nil {
		p.log.Error("f-wasm's output cannot be read: stopping it", "err", err)
		_ = p.cmd.Process.Kill()
		_, _ = io.Copy(io.Discard, r)
	}
}

// stderr passes the process's messages to the component's log and returns the last ones.
func (p *proc) stderr(r io.Reader) string {
	var last []string
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		p.log.Warn("f-wasm: " + sc.Text())
		if last = append(last, sc.Text()); len(last) > 5 {
			last = last[1:]
		}
	}
	_, _ = io.Copy(io.Discard, r)
	return strings.Join(last, " | ")
}

func (p *proc) kill() {
	_ = p.cmd.Process.Kill()
	<-p.done
}

// call sends a command and waits for the answer: nil, a refused, errGone, or
// ctx's error. function is set for a deploy.
func (p *proc) call(ctx context.Context, c command, function string) error {
	w := waiter{function, make(chan string, 1)}
	p.mu.Lock()
	p.last++
	c.ID = p.last
	p.waiting[c.ID] = w
	p.mu.Unlock()
	err := p.send(ctx, c)
	if err == nil {
		select {
		case why := <-w.reply:
			return answer(why)
		case <-p.done:
			err = errGone
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	select { // it answered and then stopped
	case why := <-w.reply:
		return answer(why)
	default:
	}
	p.mu.Lock()
	delete(p.waiting, c.ID)
	p.mu.Unlock()
	return err
}

func answer(why string) error {
	if why != "" {
		return refused(why)
	}
	return nil
}

func (p *proc) send(ctx context.Context, c command) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	select {
	case p.out <- b:
		return nil
	case <-p.done:
		return errGone
	case <-ctx.Done():
		return ctx.Err()
	}
}

// stop lets running calls finish for up to limit, then ends the process.
func (p *proc) stop(limit time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	_ = p.send(ctx, command{Op: "drain"})
	select {
	case <-p.done:
	case <-ctx.Done():
		p.kill()
	}
}
