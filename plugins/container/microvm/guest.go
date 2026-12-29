package microvm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"connectrpc.com/connect"

	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
	guestv1 "github.com/lu2000luk/kild/gen/kild/guest/v1"
	"github.com/lu2000luk/kild/plugins/container/container"
)

// Requests to a running VM: one connection each, from this component straight
// to the guest. sock is the VM's vsock socket (paths.vsock).

// closeOn closes c when ctx ends; the returned func ends that.
func closeOn(ctx context.Context, c io.Closer) func() bool {
	return context.AfterFunc(ctx, func() { _ = c.Close() })
}

// gone explains a connection that broke in the middle of a request.
func gone(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return err
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return connect.NewError(connect.CodeDeadlineExceeded, errors.New("the VM stopped answering in the middle of it. It may be very busy, or its disk slow: try again, or raise "+requestTimeout+" in "+settingsAt))
	}
	return connect.NewError(connect.CodeUnavailable, fmt.Errorf("the connection to the VM ended (%w): the workload was paused or ended meanwhile, or its kernel stopped. A command in a paused workload goes on when that resumes. Otherwise look at the service's log", err))
}

// The settings that bound how long a guest may take to answer.
const (
	requestTimeout = "Request timeout (requestTimeoutMs)"
	statsTimeout   = "Metrics timeout (statsTimeoutMs)"
)

// openIn is open with wait, which comes from setting, for the first answer.
func openIn(ctx context.Context, sock string, wait time.Duration, setting string, o *guestv1.Open) (*guestConn, *guestv1.FromGuest, error) {
	octx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	c, m, err := open(octx, sock, o)
	if err != nil && ctx.Err() == nil && octx.Err() != nil {
		err = connect.NewError(connect.CodeDeadlineExceeded, fmt.Errorf("the VM did not answer within %s. It may be very busy, or this takes longer: deleting a large folder, for example, goes on inside the VM, so look again in a moment. Otherwise try again, or raise %s in %s", wait.Round(time.Millisecond), setting, settingsAt))
	}
	return c, m, err
}

var errSurprise = errors.New("the guest answered something else than was asked")

func guestExec(ctx context.Context, sock string, wait time.Duration, x container.VMExec) (int32, error) {
	for k := range x.Env {
		if k == "" || strings.ContainsAny(k, "=\x00") {
			return -1, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("bad variable name %q", k))
		}
	}
	c, _, err := openIn(ctx, sock, wait, requestTimeout, &guestv1.Open{What: &guestv1.Open_Exec{Exec: &guestv1.Exec{Args: x.Args, Env: x.Env, Tty: x.TTY, Cols: x.Cols, Rows: x.Rows}}})
	if err != nil {
		return -1, err
	}
	defer func() { _ = c.Close() }()
	defer closeOn(ctx, c)()
	if x.Started != nil {
		x.Started(resizing{c})
	}
	go func() {
		if x.Stdin != nil {
			buf := make([]byte, chunkSize)
			for {
				n, err := x.Stdin.Read(buf)
				if n > 0 && c.sendData(buf[:n]) != nil {
					return
				}
				if errors.Is(err, io.EOF) {
					break
				} else if err != nil { // it broke off, and this is no end of it
					return
				}
			}
		}
		_ = c.sendEnd()
	}()
	for {
		m, err := c.recv()
		if err != nil {
			return -1, gone(ctx, err)
		}
		switch m := m.Msg.(type) {
		case *guestv1.FromGuest_Stdout:
			if x.Stdout != nil {
				_, err = x.Stdout.Write(m.Stdout)
			}
		case *guestv1.FromGuest_Stderr:
			if x.Stderr != nil {
				_, err = x.Stderr.Write(m.Stderr)
			}
		case *guestv1.FromGuest_ExecExit:
			return m.ExecExit.Code, nil
		default:
			err = errSurprise
		}
		if err != nil {
			return -1, gone(ctx, err)
		}
	}
}

type resizing struct{ c *guestConn }

func (r resizing) Resize(_ context.Context, cols, rows uint32) error {
	return r.c.send(&guestv1.ToGuest{Msg: &guestv1.ToGuest_Resize{Resize: &guestv1.Resize{Cols: cols, Rows: rows}}})
}

func guestDial(ctx context.Context, sock string, wait time.Duration, host string, port uint32) (net.Conn, error) {
	if ip := net.ParseIP(host); ip != nil && ip.Equal(net.IPv4(169, 254, 169, 254)) {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("the cloud metadata address is never forwarded"))
	}
	if d, ok := ctx.Deadline(); ok {
		wait = min(wait, time.Until(d))
	}
	// The guest answers first, with a reason.
	c, _, err := openIn(ctx, sock, wait+time.Second, requestTimeout, &guestv1.Open{What: &guestv1.Open_Dial{Dial: &guestv1.Dial{Host: host, Port: port, TimeoutMs: uint32(max(1, wait.Milliseconds()))}}}) //nolint:gosec // bounded by the settings
	if err != nil {
		return nil, err
	}
	return &dialled{guestConn: c}, nil
}

// dialled is a TCP connection the guest made, as a net.Conn.
type dialled struct {
	*guestConn
	rest []byte
	eof  bool
}

func (d *dialled) Read(p []byte) (int, error) {
	for len(d.rest) == 0 {
		if d.eof {
			return 0, io.EOF
		}
		m, err := d.recv()
		if err != nil {
			return 0, err
		}
		switch m := m.Msg.(type) {
		case *guestv1.FromGuest_Data:
			d.rest = m.Data
		case *guestv1.FromGuest_End:
			d.eof = true
		default:
			return 0, errSurprise
		}
	}
	n := copy(p, d.rest)
	d.rest = d.rest[n:]
	return n, nil
}

func (d *dialled) Write(p []byte) (int, error) {
	if err := d.sendData(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// CloseWrite tells the other end that no more comes.
func (d *dialled) CloseWrite() error { return d.sendEnd() }

// ask sends one request and returns its first answer.
func ask(ctx context.Context, sock string, wait time.Duration, setting string, o *guestv1.Open) (*guestv1.FromGuest, error) {
	c, m, err := openIn(ctx, sock, wait, setting, o)
	if err != nil {
		return nil, err
	}
	_ = c.Close()
	return m, nil
}

func guestFiles(ctx context.Context, sock string, wait time.Duration, req *filesv1.FilesRequest) (*filesv1.FilesResponse, error) {
	m, err := ask(ctx, sock, wait, requestTimeout, &guestv1.Open{What: &guestv1.Open_Files{Files: req}})
	if err != nil {
		return nil, err
	}
	if m.GetFiles() == nil {
		return nil, gone(ctx, errSurprise)
	}
	return m.GetFiles(), nil
}

func guestReadFile(ctx context.Context, sock string, wait time.Duration, req *filesv1.ReadFileRequest, send func(*filesv1.ReadFileResponse) error) error {
	c, m, err := openIn(ctx, sock, wait, requestTimeout, &guestv1.Open{What: &guestv1.Open_ReadFile{ReadFile: req}})
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	defer closeOn(ctx, c)()
	c.idle = wait
	for {
		switch {
		case m.GetReadFile() != nil:
			if err := send(m.GetReadFile()); err != nil {
				return err
			}
		case m.GetDone() != nil:
			return nil
		case m.GetOpened() != nil:
		default:
			return gone(ctx, errSurprise)
		}
		if m, err = c.recv(); err != nil {
			return gone(ctx, err)
		}
	}
}

// upload sends content after an Open and returns the guest's last answer.
func upload(ctx context.Context, sock string, wait time.Duration, o *guestv1.Open, next func() ([]byte, error)) (*guestv1.FromGuest, error) {
	c, _, err := openIn(ctx, sock, wait, requestTimeout, o)
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Close() }()
	defer closeOn(ctx, c)()
	c.idle = wait
	for {
		data, rerr := next()
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return nil, rerr
		}
		werr := c.sendData(data)
		if werr == nil && rerr != nil {
			werr = c.sendEnd()
		}
		if werr != nil || rerr != nil { // the end, or the guest stopped listening and has said why
			break
		}
	}
	m, err := c.recv()
	if err != nil {
		return nil, gone(ctx, err)
	}
	return m, nil
}

func guestWriteFile(ctx context.Context, sock string, wait time.Duration, start *filesv1.WriteStart, next func() ([]byte, error)) (*filesv1.WriteFileResponse, error) {
	m, err := upload(ctx, sock, wait, &guestv1.Open{What: &guestv1.Open_WriteFile{WriteFile: start}}, next)
	if err != nil {
		return nil, err
	}
	if m.GetWriteFile() == nil {
		return nil, gone(ctx, errSurprise)
	}
	return m.GetWriteFile(), nil
}

func guestReload(ctx context.Context, sock string, wait time.Duration, path string, content []byte) error {
	m, err := upload(ctx, sock, wait, &guestv1.Open{What: &guestv1.Open_ReloadFile{ReloadFile: &guestv1.ReloadFile{Path: path}}},
		func() ([]byte, error) { return content, io.EOF })
	if err == nil && m.GetDone() == nil {
		err = gone(ctx, errSurprise)
	}
	return err
}

func guestStats(ctx context.Context, sock string, wait time.Duration) (*guestv1.StatsReply, error) {
	m, err := ask(ctx, sock, wait, statsTimeout, &guestv1.Open{What: &guestv1.Open_Stats{Stats: &guestv1.Stats{}}})
	if err != nil {
		return nil, err
	}
	if m.GetStats() == nil {
		return nil, gone(ctx, errSurprise)
	}
	return m.GetStats(), nil
}
