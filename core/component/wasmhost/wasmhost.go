// Package wasmhost runs a component written as WebAssembly (docs/04,
// "WebAssembly"): one `f-wasm component` process for each instance, which
// compiles the component, holds it behind its walls and limits, and is the only
// one that ever touches the file. The component itself is a nativeshim.Library,
// so the rest of Kild sees an ordinary component.
//
// The two talk in frames over stdin and stdout: a length (4 bytes, big endian)
// and so many bytes, described at the top of tools/f-wasm/src/component.rs. A
// component that broke out of WebAssembly could write anything there, so
// nothing the process sends is taken at its word: lengths are capped before
// anything is allocated, an answer must belong to the call that waits, and a
// process that says nothing is stopped.
package wasmhost

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/lu2000luk/kild/core/component/nativeshim"
)

// Settings is the first frame, `Settings` in tools/f-wasm/src/component.rs.
type Settings struct {
	File              string `json:"file"` // the component
	Instance          string `json:"instance"`
	LogLevel          string `json:"logLevel"`
	MemoryBytes       int    `json:"memoryBytes"`
	RunnerMemoryBytes int    `json:"runnerMemoryBytes"`
	CompileThreads    int    `json:"compileThreads"`
	StartTimeoutMs    int64  `json:"startTimeoutMs"`
	CallTimeoutMs     int64  `json:"callTimeoutMs"`
	MaxMessageBytes   int    `json:"maxMessageBytes"`
	LogLines          int    `json:"logLines"`
	LogLineBytes      int    `json:"logLineBytes"`
	TableElements     int    `json:"tableElements"`
	Instances         int    `json:"instances"`
	Handles           int    `json:"handles"`
	Requests          int    `json:"requests"`
	ConnectTimeoutMs  int64  `json:"connectTimeoutMs"`
	// Internet is the hosts it may reach: null for none, an empty list for any public one.
	Internet []string `json:"internet"`
	Node     Node     `json:"node"`
	Sandbox  string   `json:"sandbox"` // strict | best-effort
}

// Node is the server's own network rules: what no component reaches.
type Node struct {
	Deny  []string `json:"deny"`
	Allow []string `json:"allow"` // the admin's exceptions
	Host  []string `json:"host"`  // this server's own addresses and networks
}

// Options start one component.
type Options struct {
	Binary   string   // f-wasm
	Env      []string // everything it finds in its environment
	Settings Settings
	Log      func(line string) // its log, one line at a time
	// Grace is what the process gets on top of its own limits before it is stopped from outside. 0: 5 seconds.
	Grace time.Duration
}

const (
	defaultGrace = 5 * time.Second
	// leave is how long the process may take to end once its stdin did (LEAVE in component.rs) before it is killed.
	leave = 2 * time.Second
	// maxReason bounds an error's text beside the message limit, which may be set smaller.
	maxReason = 64 << 10
	maxLog    = 1 << 20 // one line
)

// ended is why the process ended.
type ended struct {
	code connect.Code
	why  string
}

func (e *ended) Error() string { return e.why }

// Refused reports whether err says that this file can never run here, so that another try is of no use.
func Refused(err error) bool {
	var e *ended
	return errors.As(err, &e) && e.code == connect.CodeFailedPrecondition
}

type answer struct {
	id   uint64
	code uint32
	body []byte
}

// Child is a component that runs. It is a nativeshim.Library.
type Child struct {
	o     Options
	cmd   *exec.Cmd
	stdin io.WriteCloser
	ready chan struct{}
	turn  chan struct{} // held by the call the component has
	id    uint64        // of the last call; under turn
	got   chan answer   // to the call that waits
	done  chan struct{}

	mu      sync.Mutex
	waiting uint64 // the call that waits for its answer; 0: none
	started bool
	closing bool
	why     *ended
	tail    []string // the last lines of the log that are no JSON: the process's own words
}

// Start starts the component and waits until it asks for its first call. An error says what is wrong with it.
func Start(ctx context.Context, o Options) (*Child, error) {
	if o.Grace == 0 {
		o.Grace = defaultGrace
	}
	first, err := json.Marshal(o.Settings)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(o.Binary, "component") //nolint:gosec // f-wasm, where the server found it
	cmd.Env = append([]string{}, o.Env...)     // never nil, which would be all of the server's own
	c := &Child{o: o, cmd: cmd, ready: make(chan struct{}), turn: make(chan struct{}, 1), got: make(chan answer, 1), done: make(chan struct{})}
	if c.stdin, err = cmd.StdinPipe(); err != nil {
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
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("f-wasm, the program that runs components in WebAssembly, did not start: %w. Check that %s is built for this system and that Kild's user may run it", err, o.Binary)
	}
	var readers sync.WaitGroup
	readers.Go(func() { c.readLog(stderr) })
	readers.Go(func() {
		c.readAnswers(stdout)
		time.AfterFunc(leave, func() { _ = cmd.Process.Kill() }) // without its output it is of no use
	})
	go func() {
		readers.Wait() // Wait must follow every read from the pipes
		c.finish(cmd.Wait())
	}()

	// The write waits for the process to read, so it has the same limit.
	limit := time.Duration(o.Settings.StartTimeoutMs)*time.Millisecond + o.Grace
	timer := time.AfterFunc(limit, func() {
		c.end(connect.CodeDeadlineExceeded, fmt.Sprintf("the component was not ready within %s, and f-wasm did not stop it: the server may be short of processor time or memory. Try again, or raise component.wasm.start_timeout", limit))
	})
	defer timer.Stop()
	go func() { _ = c.write(first) }()
	select {
	case <-c.ready:
		return c, nil
	case <-c.done:
		return nil, c.Err()
	case <-ctx.Done():
		c.Kill()
		return nil, fmt.Errorf("the component was not ready in time: %w", ctx.Err())
	}
}

// PID is its process.
func (c *Child) PID() int { return c.cmd.Process.Pid }

// Done is closed once the process is gone.
func (c *Child) Done() <-chan struct{} { return c.done }

// Err is why it ended; nil when Kild stopped it. Read it after Done.
func (c *Child) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.why == nil {
		return nil
	}
	return c.why
}

// Kill stops it at once.
func (c *Child) Kill() {
	c.mu.Lock()
	c.closing = true
	c.mu.Unlock()
	_ = c.cmd.Process.Kill()
	<-c.done
}

// Close asks it to stop, and kills it when it does not.
func (c *Child) Close() {
	c.mu.Lock()
	c.closing = true
	c.mu.Unlock()
	_ = c.stdin.Close()
	select {
	case <-c.done:
	case <-time.After(leave):
		c.Kill()
	}
}

// Call hands the component one call and waits for the answer. Calls run one after another.
//
// shortcut: a call that is given up runs on until it is done or over its limit, and the next one waits for it. When that
// is too slow for some component, f-wasm needs a frame that ends a call, which ends the component too.
func (c *Child) Call(ctx context.Context, method string, req []byte) ([]byte, error) {
	if method == nativeshim.HealthMethod {
		return nil, c.health(ctx)
	}
	select {
	case c.turn <- struct{}{}:
	case <-c.done:
		return nil, c.gone()
	case <-ctx.Done():
		return nil, connect.NewError(codeOf(ctx.Err()), fmt.Errorf("%s waited for the call before it, because a component in WebAssembly does one at a time: %w", method, ctx.Err()))
	}
	return c.run(ctx, method, req)
}

// run needs the turn, and gives it back once the component is free again.
func (c *Child) run(ctx context.Context, method string, req []byte) ([]byte, error) {
	type result struct {
		body []byte
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		body, err := c.exchange(method, req)
		<-c.turn
		ch <- result{body, err}
	}()
	select {
	case r := <-ch:
		return r.body, r.err
	case <-ctx.Done():
		return nil, connect.NewError(codeOf(ctx.Err()), fmt.Errorf("%s was given up before the component answered: %w", method, ctx.Err()))
	}
}

func (c *Child) exchange(method string, req []byte) ([]byte, error) {
	if limit := c.o.Settings.MaxMessageBytes; len(req) > limit {
		return nil, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("the request to %s has %d bytes and a component in WebAssembly takes %d: raise component.wasm.max_message", method, len(req), limit))
	}
	c.id++
	c.mu.Lock()
	c.waiting = c.id
	c.mu.Unlock()
	limit := time.Duration(c.o.Settings.CallTimeoutMs)*time.Millisecond + c.o.Grace
	timer := time.AfterFunc(limit, func() {
		c.end(connect.CodeDeadlineExceeded, fmt.Sprintf("the component's call %s got no answer within %s and f-wasm did not stop it, so Kild stopped both: raise component.wasm.call_timeout if the server is only slow", method, limit))
	})
	defer timer.Stop()
	frame := make([]byte, 0, 10+len(method)+len(req))
	frame = binary.BigEndian.AppendUint64(frame, c.id)
	frame = binary.BigEndian.AppendUint16(frame, uint16(len(method))) //nolint:gosec // an HTTP path, which net/http bounds far below
	frame = append(append(frame, method...), req...)
	if err := c.write(frame); err != nil { // it does not read any more: it ends, and says why
		<-c.done
	}
	select {
	case a := <-c.got:
		return result(a)
	case <-c.done:
		select {
		case a := <-c.got: // the last thing it did
			return result(a)
		default:
			return nil, c.gone()
		}
	}
}

func codeOf(err error) connect.Code {
	if errors.Is(err, context.DeadlineExceeded) {
		return connect.CodeDeadlineExceeded
	}
	return connect.CodeCanceled
}

func result(a answer) ([]byte, error) {
	if a.code != 0 {
		return nil, nativeshim.StatusError(int32(min(a.code, 17)), a.body) //nolint:gosec // bounded; over 16 is no code
	}
	return a.body, nil
}

func (c *Child) gone() error {
	why := "the component was stopped"
	if err := c.Err(); err != nil {
		why = err.Error()
	}
	return connect.NewError(connect.CodeUnavailable, errors.New(why))
}

// health asks the component's own health check. One that works on a call is healthy: the call has a limit of its own.
func (c *Child) health(ctx context.Context) error {
	select {
	case <-c.done:
		return c.gone()
	default:
	}
	select {
	case c.turn <- struct{}{}:
	default:
		return nil
	}
	body, err := c.run(ctx, "/grpc.health.v1.Health/Check", nil)
	if err != nil {
		return err
	}
	// grpc.health.v1's answer is one enum: on the wire that is this type.
	status := &wrapperspb.Int32Value{}
	if err := proto.Unmarshal(body, status); err != nil {
		return fmt.Errorf("the component's health answer cannot be read: %w", err)
	}
	if status.Value != 1 {
		return errors.New("the component says it is not healthy: its log says why")
	}
	return nil
}

func (c *Child) write(frame []byte) error {
	head := binary.BigEndian.AppendUint32(nil, uint32(len(frame))) //nolint:gosec // bounded by the message limit
	_, err := c.stdin.Write(append(head, frame...))
	return err
}

// end stops the process for a reason of its own. The first reason counts.
func (c *Child) end(code connect.Code, why string) {
	c.because(code, why)
	_ = c.cmd.Process.Kill()
}

func (c *Child) because(code connect.Code, why string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.why == nil {
		c.why = &ended{code, why}
	}
}

func (c *Child) readAnswers(r io.Reader) {
	limit := uint32(12 + max(c.o.Settings.MaxMessageBytes, maxReason)) //nolint:gosec // the setting's range fits
	nonsense := func(format string, a ...any) {
		c.end(connect.CodeInternal, "f-wasm "+fmt.Sprintf(format, a...)+", which the real one never does: the component may have broken out of its sandbox, so Kild stopped it. Remove its package if you do not trust its publisher, and update Kild")
	}
	br := bufio.NewReader(r)
	for {
		var head [4]byte
		if _, err := io.ReadFull(br, head[:]); err != nil {
			return
		}
		n := binary.BigEndian.Uint32(head[:])
		if n < 12 || n > limit {
			nonsense("sent a message of %d bytes (12 to %d are possible)", n, limit)
			return
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(br, b); err != nil {
			return
		}
		a := answer{binary.BigEndian.Uint64(b), binary.BigEndian.Uint32(b[8:]), b[12:]}
		c.mu.Lock()
		first := a.id == 0 && a.code == 0 && !c.started
		c.started = c.started || first
		fits := a.id != 0 && a.id == c.waiting
		if fits {
			c.waiting = 0
		}
		c.mu.Unlock()
		switch {
		case first:
			close(c.ready)
		case fits:
			c.got <- a
		case a.id == 0 && a.code != 0:
			c.because(connect.Code(min(a.code, 16)), strings.ToValidUTF8(string(a.body[:min(len(a.body), maxReason)]), "?"))
			return // it ends now
		default:
			nonsense("answered call %d, which it was not asked", a.id)
			return
		}
	}
}

// readLog passes the log on. A line over maxLog is cut; the ones after it still come.
func (c *Child) readLog(r io.Reader) {
	br := bufio.NewReader(r)
	for {
		var line []byte
		for {
			part, err := br.ReadSlice('\n')
			line = append(line, part[:min(len(part), maxLog-len(line))]...)
			if err == bufio.ErrBufferFull {
				continue
			}
			if text := strings.TrimRight(string(line), "\r\n"); text != "" {
				if !strings.HasPrefix(text, "{") {
					c.mu.Lock()
					if c.tail = append(c.tail, text[:min(len(text), 300)]); len(c.tail) > 4 {
						c.tail = slices.Delete(c.tail, 0, 1)
					}
					c.mu.Unlock()
				}
				c.o.Log(text)
			}
			if err != nil {
				return
			}
			break
		}
	}
}

// finish notes how the process ended.
func (c *Child) finish(err error) {
	c.mu.Lock()
	if c.why == nil && !c.closing {
		how := "with exit code 0"
		if err != nil {
			how = "with " + err.Error()
		}
		if len(c.tail) > 0 {
			how += ": " + strings.ToValidUTF8(strings.Join(c.tail, " "), "?")
		}
		c.why = &ended{connect.CodeUnavailable, "f-wasm ended " + how + ". If this comes back and the server has memory left, raise component.wasm.runner_memory, which is what it may use to compile the component"}
	}
	c.mu.Unlock()
	close(c.done)
}
