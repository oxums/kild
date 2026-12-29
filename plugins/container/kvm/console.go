package kvm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/coder/websocket"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/sdk/go/cutoff"
)

// The console of a machine is its serial port, and Incus gives it to one
// connection at a time. So there is one per machine, held here and shared:
// whoever comes sees the last lines and then what the others see, and everybody
// types into the same. It stays for consoleIdle after the last one left, to
// have those lines.

type console struct {
	mu      sync.Mutex
	ring    []byte
	size    int
	viewers map[*viewer]bool
	idle    *time.Timer
	ws      *websocket.Conn
	ended   bool
}

type viewer struct {
	behind []byte        // what it has not read yet; under console.mu
	more   chan struct{} // there is something
	end    chan error    // nil: the machine is off
}

func (c *console) add() (*viewer, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended {
		return nil, false
	}
	v := &viewer{more: make(chan struct{}, 1), end: make(chan error, 1)}
	v.add(c.ring)
	c.viewers[v] = true
	c.idle.Stop()
	return v, true
}

func (v *viewer) add(p []byte) {
	v.behind = append(v.behind, p...)
	select {
	case v.more <- struct{}{}:
	default:
	}
}

// take is what the viewer has not seen yet.
func (c *console) take(v *viewer) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := v.behind
	v.behind = nil
	return p
}

func (c *console) leave(v *viewer, idle time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.viewers, v)
	if len(c.viewers) == 0 && !c.ended {
		c.idle.Reset(idle)
	}
}

func (c *console) write(p []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ring = append(c.ring, p...)
	if over := len(c.ring) - c.size; over > 0 {
		c.ring = append([]byte(nil), c.ring[over:]...)
	}
	for v := range c.viewers {
		// A system that starts writes thousands of pieces of a few bytes, so bytes count, not pieces.
		if v.add(p); len(v.behind) > 4*c.size { // one that does not read must not hold up the others
			delete(c.viewers, v)
			v.end <- connect.NewError(connect.CodeResourceExhausted, errors.New("this connection was too slow for what the console writes. Open the console again; the machine and the others who look at it are not affected"))
		}
	}
}

func (c *console) finish(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ended = true
	c.idle.Stop()
	for v := range c.viewers {
		v.end <- err
	}
	clear(c.viewers)
}

// hangUp ends the connection to the machine; attend goes on from there.
func (c *console) hangUp() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ws != nil {
		_ = c.ws.CloseNow()
	}
}

func (c *console) attached() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ws != nil
}

func (b *backend) firmwareWait() time.Duration {
	if s := b.cfg.Get().FirmwareWait; s != nil {
		return secs(*s)
	}
	return 15 * time.Second // the schema's default
}

// firmware answers for how much longer the machine must be left alone. When a
// text console ends, Incus types ESC c on the serial port (doConsole in its
// instance_console.go). A firmware or a boot loader that reads this opens its
// menu, and the machine stays there. So the console is not let go of just after
// a start, and not taken when a screen is about to be opened again.
func (b *backend) firmware(ctx context.Context, cl *client, handle string) time.Duration {
	wait := b.firmwareWait()
	in, _, err := b.get(ctx, cl, handle)
	switch {
	case err != nil || in.on() && (in.State == nil || in.State.StartedAt.IsZero()):
		return 0 // nothing is known, and nothing may wait for ever
	case !in.on():
		return wait
	}
	return min(wait, wait-time.Since(in.State.StartedAt))
}

func (c *console) input(ctx context.Context, p []byte) {
	c.mu.Lock()
	ws := c.ws
	c.mu.Unlock()
	if ws != nil { // while the machine restarts nobody listens
		_ = ws.Write(ctx, websocket.MessageBinary, p)
	}
}

// open joins a machine's console, and connects it first if nobody looks yet.
func (b *backend) open(cl *client, handle string) (*console, *viewer) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if c := b.consoles[handle]; c != nil {
		if v, ok := c.add(); ok {
			return c, v
		}
	}
	cfg := b.cfg.Get()
	ctx, stop := context.WithCancel(b.ctx)
	c := &console{size: cfg.ConsoleBuffer << 10, viewers: map[*viewer]bool{}, idle: time.AfterFunc(mins(cfg.ConsoleIdle), stop)}
	v, _ := c.add()
	b.consoles[handle] = c
	go func() {
		defer stop()
		err := b.attend(ctx, cl, handle, c)
		b.mu.Lock()
		if b.consoles[handle] == c {
			delete(b.consoles, handle)
		}
		b.mu.Unlock()
		c.finish(err)
	}()
	return c, v
}

// attend keeps a console connected as long as its machine runs: a restart ends
// Incus' connection, and the next lines are the interesting ones.
func (b *backend) attend(ctx context.Context, cl *client, handle string, c *console) error {
	seen := 0 // of Incus' log, which a new start empties
	catchUp := func() {
		if log, err := cl.consoleLog(ctx, handle); err == nil && len(log) != seen {
			if len(log) < seen {
				seen = 0
			}
			c.write(log[max(seen, len(log)-c.size):])
			seen = len(log)
		}
	}
	catchUp()
	patience := max(secs(b.cfg.Get().RequestTimeout), 3*time.Second)
	var off, failing time.Time // since when
	waits := false
	for {
		var err error
		open, left := b.screenOpen(handle)
		lately := waits || time.Since(left) < 2*b.firmwareWait() // it is likely to come back when the machine restarted
		if open || lately && b.firmware(ctx, cl, handle) > 0 {   // Incus gives one of the two at a time (display.go)
			if !waits {
				waits = true
				c.write([]byte("\r\n\x1b[2m[The machine's screen is open. This console goes on when it is closed.]\x1b[0m\r\n"))
			}
		} else {
			if waits {
				waits = false
				catchUp() // what it wrote meanwhile
				c.write([]byte("\r\n\x1b[2m[The console is back. Press Enter.]\x1b[0m\r\n"))
			}
			err = cl.attach(ctx, handle, c)
		}
		switch {
		case b.ctx.Err() != nil:
			return connect.NewError(connect.CodeUnavailable, errors.New("Kild's agent stops. Open the console again in a moment; the machine runs on")) //nolint:staticcheck // a name
		case ctx.Err() != nil:
			return nil // nobody looks
		case open:
			// The screen ends with the machine: nothing to ask Incus until then.
			sleep(ctx, 300*time.Millisecond)
			continue
		case isTaken(err) && b.screenLately(handle, patience):
			err = nil // the screen has it, or lets it go
		case isTaken(err):
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("somebody holds this machine's console with Incus' own command (incus console), and it takes one connection only. Close that one, then open this again"))
		}
		in, m, gerr := b.get(ctx, cl, handle)
		switch {
		case isMissing(gerr):
			return nil
		case gerr != nil:
			err = gerr
		case in.on():
			off = time.Time{}
		case m.Stop != "" || !off.IsZero() && time.Since(off) > 3*time.Second:
			return nil // off, and not for the moment that a restart takes
		case off.IsZero():
			off = time.Now()
		}
		switch {
		case err == nil || gerr == nil && !in.on():
			failing = time.Time{}
		case failing.IsZero():
			failing = time.Now()
		case time.Since(failing) > patience:
			return answer(err)
		}
		if !sleep(ctx, 300*time.Millisecond) {
			return nil
		}
	}
}

func (b *backend) screenLately(handle string, d time.Duration) bool {
	open, left := b.screenOpen(handle)
	return open || time.Since(left) < d
}

// consoleLog is what the console wrote since the machine started, without what somebody was connected for.
func (c *client) consoleLog(ctx context.Context, handle string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	res, err := c.send(ctx, http.MethodGet, c.instanceURL(nil, handle, "console"), nil, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	return io.ReadAll(io.LimitReader(res.Body, 16<<20))
}

// attach connects the console once, and returns when that ended.
func (c *client) attach(ctx context.Context, handle string, con *console) error {
	op, err := c.call(ctx, http.MethodPost, c.instanceURL(nil, handle, "console"), map[string]any{"type": "console", "width": 80, "height": 24}, nil)
	if err != nil {
		return err
	}
	if op == nil {
		return errors.New("incus gave no console")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	control, err := c.opSocket(ctx, op, "control")
	if err != nil {
		return err
	}
	defer func() { _ = control.CloseNow() }()
	ws, err := c.opSocket(ctx, op, "0")
	if err != nil {
		return err
	}
	defer func() { _ = ws.CloseNow() }()
	go func() { // the operation ends with the console, also when its sockets do not
		_, _ = c.wait(ctx, op.ID, nil)
		cancel()
	}()
	con.mu.Lock()
	con.ws = ws
	con.mu.Unlock()
	defer func() {
		con.mu.Lock()
		con.ws = nil
		con.mu.Unlock()
	}()
	for {
		kind, p, err := ws.Read(ctx)
		if err != nil {
			return nil //nolint:nilerr // that is how it ends
		}
		if kind == websocket.MessageBinary && len(p) > 0 {
			con.write(p)
		}
	}
}

// ---- commands ----

type execBody struct {
	Command     []string          `json:"command"`
	Environment map[string]string `json:"environment,omitempty"`
	Interactive bool              `json:"interactive"`
	WaitForWS   bool              `json:"wait-for-websocket"`
	Width       int               `json:"width,omitempty"`
	Height      int               `json:"height,omitempty"`
}

// session is a command that runs in a machine.
type session struct {
	c                      *client
	op                     *operation
	in, out, errs, control *websocket.Conn // interactive: in is out, and errs is nil
	mu                     sync.Mutex
}

// exec starts a command through the guest agent.
func (c *client) exec(ctx context.Context, handle string, body execBody) (*session, error) {
	body.WaitForWS = true
	op, err := c.call(ctx, http.MethodPost, c.instanceURL(nil, handle, "exec"), body, nil)
	if err == nil && op == nil {
		err = errors.New("incus started no command")
	}
	if err != nil {
		if isNoAgent(err) {
			err = noAgent()
		}
		return nil, err
	}
	s := &session{c: c, op: op}
	open := []struct {
		fd string
		to **websocket.Conn
	}{{"control", &s.control}, {"0", &s.in}, {"1", &s.out}, {"2", &s.errs}}
	if body.Interactive {
		open = open[:2]
	}
	for _, o := range open {
		if *o.to, err = c.opSocket(ctx, op, o.fd); err != nil {
			s.close()
			// The agent is asked only now, so its absence is the operation's error.
			if _, werr := c.wait(ctx, op.ID, nil); isNoAgent(werr) {
				err = noAgent()
			}
			return nil, err
		}
	}
	if body.Interactive {
		s.out = s.in
	}
	return s, nil
}

// close ends the command if it still runs: Incus kills it when control goes.
func (s *session) close() {
	for _, ws := range []*websocket.Conn{s.control, s.in, s.errs, s.out} {
		if ws != nil {
			_ = ws.CloseNow()
		}
	}
}

func (s *session) write(ctx context.Context, p []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.in.Write(ctx, websocket.MessageBinary, p)
}

// closeInput ends the command's input; an empty text message is Incus' sign for that.
func (s *session) closeInput(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.in.Write(ctx, websocket.MessageText, nil)
}

func (s *session) resize(ctx context.Context, cols, rows uint32) {
	if cols == 0 || rows == 0 {
		return
	}
	b, _ := json.Marshal(map[string]any{"command": "window-resize", "args": map[string]string{
		"width": strconv.Itoa(int(cols)), "height": strconv.Itoa(int(rows))}})
	_ = s.control.Write(ctx, websocket.MessageText, b)
}

// read passes on what comes on a connection until its end.
func (s *session) read(ctx context.Context, ws *websocket.Conn, take func([]byte) error) error {
	for {
		kind, p, err := ws.Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return nil //nolint:nilerr // closed: the operation says how it went
		}
		if kind == websocket.MessageText {
			return nil
		}
		if err := take(p); err != nil {
			return err
		}
	}
}

// wait answers the command's exit code.
func (s *session) wait(ctx context.Context) (int, error) {
	op, err := s.c.wait(ctx, s.op.ID, nil)
	if op != nil {
		if code, ok := op.Metadata["return"].(float64); ok {
			return int(code), nil
		}
	}
	if err == nil {
		err = errors.New("incus did not say how the command ended")
	}
	return 0, err
}

// Exec without a command is the console; with one it runs through the guest agent.
func (b *backend) Exec(ctx context.Context, stream *connect.BidiStream[containerv1.ExecRequest, containerv1.ExecResponse]) error {
	first, err := stream.Receive()
	if err != nil {
		return err
	}
	start := first.GetStart()
	if start == nil {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("the first Exec message must be start"))
	}
	cl, err := b.conn()
	if err != nil {
		return err
	}
	in, err := b.turnedOn(ctx, cl, start.Handle, "console")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if len(start.Command) == 0 {
		return b.watchConsole(ctx, cl, start.Handle, stream)
	}
	if in.State != nil && in.State.Processes < 0 {
		return noAgent()
	}
	for k := range start.Env {
		if k == "" || strings.ContainsAny(k, "=\x00") {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("a variable's name is empty or has a '=' in it"))
		}
	}
	env, mark := cutoff.Mark(start.Env, start.Tty)
	body := execBody{Command: start.Command, Environment: map[string]string{}, Interactive: start.Tty, Width: int(start.Cols), Height: int(start.Rows)}
	for k, v := range env {
		body.Environment[k] = v
	}
	if start.Tty && body.Environment["TERM"] == "" {
		body.Environment["TERM"] = "xterm-256color"
	}
	s, err := cl.exec(ctx, start.Handle, body)
	if err != nil {
		return answer(err)
	}
	// Incus kills the command when its connection goes, but not what that started.
	cmd := cutoff.Guard(ctx, mark, secs(b.cfg.Get().GuestTimeout), func(ctx context.Context, line string) { _, _, _ = cl.guest(ctx, start.Handle, line) })
	defer func() { cmd.End(); s.close() }()
	ctx = cmd.Context
	go cmd.Feed(stream, func(p []byte) error { return s.write(ctx, p) }, func() { _ = s.closeInput(ctx) }, func(cols, rows uint32) {
		if start.Tty {
			s.resize(ctx, cols, rows)
		}
	})
	var mu sync.Mutex
	send := func(m *containerv1.ExecResponse) error {
		mu.Lock()
		defer mu.Unlock()
		return stream.Send(m)
	}
	errs := make(chan error, 1)
	if s.errs != nil {
		go func() {
			errs <- s.read(ctx, s.errs, func(p []byte) error {
				return send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_Stderr{Stderr: p}})
			})
		}()
	} else {
		errs <- nil
	}
	err = s.read(ctx, s.out, func(p []byte) error {
		return send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_Stdout{Stdout: p}})
	})
	if err = errors.Join(err, <-errs); err != nil {
		return err
	}
	if start.Tty { // Incus waits for this end to close before it gives the exit code
		_ = s.out.Close(websocket.StatusNormalClosure, "")
	}
	code, err := s.wait(ctx)
	if err != nil {
		if isNoAgent(err) {
			return noAgent()
		}
		return answer(err)
	}
	cmd.Ended()
	return send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_ExitCode{ExitCode: int32(code)}}) //nolint:gosec // exit codes fit
}

func (b *backend) watchConsole(ctx context.Context, cl *client, handle string, stream *connect.BidiStream[containerv1.ExecRequest, containerv1.ExecResponse]) error {
	c, v := b.open(cl, handle)
	defer c.leave(v, mins(b.cfg.Get().ConsoleIdle))
	left := make(chan struct{})
	go func() {
		defer close(left)
		for {
			req, err := stream.Receive()
			if err != nil || req.GetCloseStdin() {
				return
			}
			if p := req.GetStdin(); len(p) > 0 { // a serial line has no size to change
				c.input(ctx, p)
			}
		}
	}()
	out := func(p []byte) error {
		return stream.Send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_Stdout{Stdout: p}})
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-left:
			return nil
		case <-v.more:
			if err := out(c.take(v)); err != nil {
				return err
			}
		case err := <-v.end:
			if err := out(c.take(v)); err != nil {
				return err
			}
			if err != nil {
				return err
			}
			return stream.Send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_ExitCode{ExitCode: 0}})
		}
	}
}
