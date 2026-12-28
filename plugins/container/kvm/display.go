package kvm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/coder/websocket"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/sdk/go/portfwd"
)

// The screen of a machine (D396). QEMU offers it as SPICE on a socket, and
// Incus passes websockets on to that, byte for byte. A SPICE viewer opens a
// connection for each of its channels (main, display, inputs, cursor): in Incus
// all of them belong to one console operation, which ends with the last.
//
// Incus gives a machine's console to one operation at a time, be it for the
// picture or for the text. So while somebody has the screen open, the text
// console (console.go) waits and says so, and goes on by itself after that.
//
// Who may look, and that it is one person at a time, is decided in the server
// (core/vmdisplay).

// turnedOn answers whether the machine is there and on; what: what the caller wanted of it.
func (b *backend) turnedOn(ctx context.Context, cl *client, handle, what string) (*instance, error) {
	b.mu.Lock()
	mk := b.making[handle]
	making := mk != nil && !mk.failed()
	b.mu.Unlock()
	if making {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the machine is still being made. Its %s opens when it starts", what))
	}
	in, _, err := b.get(ctx, cl, handle)
	if err != nil {
		return nil, answer(err)
	}
	if !in.on() {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("the machine is off. Start it first"))
	}
	return in, nil
}

// PortForward connects to the machine's screen. Its ports are on its network.
func (b *backend) PortForward(ctx context.Context, stream *connect.BidiStream[containerv1.PortForwardRequest, containerv1.PortForwardResponse]) error {
	first, err := stream.Receive()
	if err != nil {
		return err
	}
	start := first.GetStart()
	if !start.GetDisplay() {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("c/kvm forwards the screen of a machine only (display). Its ports are reached over the environment's network"))
	}
	cl, err := b.conn()
	if err != nil {
		return err
	}
	if _, err := b.turnedOn(ctx, cl, start.Handle, "screen"); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	conn, leave, err := b.openScreen(ctx, cl, start.Handle)
	if err != nil {
		return answer(err)
	}
	defer leave()
	return portfwd.Pipe(ctx, conn, stream)
}

// screen is the console operation that the connections to a machine's screen share.
type screen struct {
	mu      sync.Mutex
	op      *operation
	control *websocket.Conn // the operation ends when it closes
	users   int             // under backend.mu
}

// screenPatience is for a console that is just being let go of. It has to end
// before the server's vm.display.open_timeout, or nobody reads why it failed.
const screenPatience = 5 * time.Second

func (s *screen) hangUp() {
	if s.control != nil {
		_ = s.control.CloseNow()
	}
	s.op, s.control = nil, nil
}

// openScreen is one connection to a machine's SPICE server. It ends with ctx; leave it after that.
func (b *backend) openScreen(ctx context.Context, cl *client, handle string) (net.Conn, func(), error) {
	b.mu.Lock()
	s := b.screens[handle]
	if s == nil {
		s = &screen{}
		b.screens[handle] = s
	}
	s.users++
	b.mu.Unlock()
	leave := func() {
		b.mu.Lock()
		s.users--
		last := s.users == 0
		if last {
			delete(b.screens, handle)
			maps.DeleteFunc(b.screenLeft, func(_ string, at time.Time) bool { return time.Since(at) > 2*b.firmwareWait() })
			b.screenLeft[handle] = time.Now()
		}
		b.mu.Unlock()
		if last {
			s.mu.Lock()
			s.hangUp()
			s.mu.Unlock()
		}
	}
	// The text console gives way, also when it is just about to connect. Not when
	// this one gave up meanwhile: nothing would be left of the wait.
	free := func() {
		b.mu.Lock()
		text := b.consoles[handle]
		b.mu.Unlock()
		if text != nil && text.attached() {
			if wait := b.firmware(ctx, cl, handle); wait > 0 && !sleep(ctx, wait) || ctx.Err() != nil {
				return
			}
			text.hangUp()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		old := s.op != nil
		err := s.connect(ctx, b.ctx, cl, handle, free, min(secs(b.cfg.Get().RequestTimeout), screenPatience))
		if err == nil {
			var ws *websocket.Conn
			if ws, err = cl.opSocket(ctx, s.op, "0"); err == nil {
				return websocket.NetConn(ctx, ws, websocket.MessageBinary), leave, nil
			}
			if ctx.Err() == nil {
				s.hangUp() // its operation ended: Incus or the machine restarted
			}
		}
		if !old || ctx.Err() != nil {
			go leave() // s.mu is held
			return nil, nil, err
		}
	}
}

// connect makes the operation, if there is none. free: has our own text console
// hang up. life: how long the operation may last.
func (s *screen) connect(ctx, life context.Context, cl *client, handle string, free func(), patience time.Duration) error {
	if s.op != nil {
		return nil
	}
	const pause = 100 * time.Millisecond
	for tries := 0; ; tries++ {
		if free(); ctx.Err() != nil {
			return ctx.Err()
		}
		// Not with ctx: an operation whose answer nobody read would hold the console.
		op, err := cl.call(life, http.MethodPost, cl.instanceURL(nil, handle, "console"), map[string]any{"type": "vga"}, nil)
		if isTaken(err) {
			// The text console, or a viewer that just left, hangs up at this moment.
			if time.Duration(tries)*pause < patience && sleep(ctx, pause) {
				continue
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("somebody holds this machine's console with Incus' own command (incus console), and it takes one connection only. Close that one, then open the screen again"))
		}
		if err != nil {
			return err
		}
		if op == nil {
			return errors.New("incus gave no screen")
		}
		control, err := cl.opSocket(life, op, "control")
		if err != nil {
			_, _ = cl.call(life, http.MethodDelete, cl.url(nil, "operations", op.ID), nil, nil)
			return err
		}
		s.op, s.control = op, control
		return nil
	}
}

func isTaken(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "already connected")
}

// screenOpen: somebody has the machine's screen open; left: when the last one closed it, if that was just now.
func (b *backend) screenOpen(handle string) (open bool, left time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.screens[handle] != nil, b.screenLeft[handle]
}

// maxScreenshot: no screen makes a PNG that is larger.
const maxScreenshot = 64 << 20

func (b *backend) VmScreenshot(ctx context.Context, req *connect.Request[containerv1.VmScreenshotRequest]) (*connect.Response[containerv1.VmScreenshotResponse], error) {
	cl, err := b.conn()
	if err != nil {
		return nil, err
	}
	if _, err := b.turnedOn(ctx, cl, req.Msg.Handle, "screen"); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, cl.timeout)
	defer cancel()
	res, err := cl.send(ctx, http.MethodGet, cl.instanceURL(url.Values{"type": {"vga"}}, req.Msg.Handle, "console"), nil, nil)
	if err != nil {
		return nil, answer(err)
	}
	defer func() { _ = res.Body.Close() }()
	png, err := io.ReadAll(io.LimitReader(res.Body, maxScreenshot+1))
	if err != nil {
		return nil, answer(&downError{cl.where, err})
	}
	if len(png) > maxScreenshot || http.DetectContentType(png) != "image/png" {
		return nil, connect.NewError(connect.CodeInternal, errors.New("incus gave something else than a picture of the screen. `sudo journalctl -u incus -n 50` may say why"))
	}
	return connect.NewResponse(&containerv1.VmScreenshotResponse{Png: png}), nil
}
