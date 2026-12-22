package microvm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	guestv1 "github.com/lu2000luk/kild/gen/kild/guest/v1"
)

// The host's side of kild.guest.v1. Everything read here was written by a
// guest that may be hostile: a length is checked before anything is allocated
// for it, a text is only shown, and a connection that breaks a rule is closed.

// The versions of kild.guest.v1 this release speaks. A running VM keeps the
// kild-init it was started with, so a new release has to speak the last one's
// version too; a VM older than that is started again.
const (
	protoVersion = 1
	protoOldest  = 1
)

const (
	guestPort = uint32(guestv1.Limits_LIMITS_VSOCK_PORT)
	maxFrame  = int(guestv1.Limits_LIMITS_MAX_FRAME)
	chunkSize = int(guestv1.Limits_LIMITS_CHUNK)
	// What a guest may send in one message, by what it was asked. A message
	// takes many times its size here once it is read, and this process answers
	// for every VM of the machine.
	smallFrame = 64 << 10
	dataFrame  = chunkSize + 16<<10
	filesFrame = maxFrame * 3 / 4 // kild-init ends a listing at half a frame
	maxEntries = 20_000           // and at half as many entries
)

func writeMsg(w io.Writer, m proto.Message) error {
	b := make([]byte, 4, 4+proto.Size(m))
	b, err := proto.MarshalOptions{}.MarshalAppend(b, m)
	if err != nil {
		return err
	}
	n := len(b) - 4
	if n > maxFrame {
		return fmt.Errorf("a message of %d bytes is over the protocol's %d", n, maxFrame)
	}
	binary.LittleEndian.PutUint32(b, uint32(n)) //nolint:gosec // bounded above
	_, err = w.Write(b)
	return err
}

// readMsg reads a message of at most most bytes.
func readMsg(r io.Reader, m proto.Message, most int) error {
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return err
	}
	n := binary.LittleEndian.Uint32(head[:])
	if int64(n) > int64(most) {
		return fmt.Errorf("the guest sent a message of %d bytes, over the protocol's %d", n, most)
	}
	// Grows with what arrives: a guest that only claims a size costs nothing.
	var buf bytes.Buffer
	if _, err := io.CopyN(&buf, r, int64(n)); err != nil {
		return unexpected(err)
	}
	if most == filesFrame && listed(buf.Bytes()) > maxEntries {
		return fmt.Errorf("the guest listed more than %d files at once", maxEntries)
	}
	return proto.Unmarshal(buf.Bytes(), m)
}

// listed counts the entries of a listing before it is read: an empty one is two
// bytes long and hundreds in memory.
func listed(b []byte) (n int) {
	const files, entries = 26, 1 // FromGuest.files, FilesResponse.entries
	each := func(b []byte, field protowire.Number, f func([]byte)) {
		for len(b) > 0 {
			num, typ, k := protowire.ConsumeTag(b)
			if k < 0 {
				return // proto.Unmarshal says so
			}
			b = b[k:]
			if k = protowire.ConsumeFieldValue(num, typ, b); k < 0 {
				return
			}
			if num == field && typ == protowire.BytesType {
				v, _ := protowire.ConsumeBytes(b)
				f(v)
			}
			b = b[k:]
		}
	}
	each(b, files, func(b []byte) { each(b, entries, func([]byte) { n++ }) })
	return n
}

func unexpected(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// guestConn is one connection to a guest.
type guestConn struct {
	net.Conn
	r    *bufio.Reader
	wmu  sync.Mutex
	most int           // of a message from the guest
	idle time.Duration // for each message, either way; 0: no limit
}

// mostFor is the limit for what a guest answers to o.
func mostFor(o *guestv1.Open) int {
	switch o.What.(type) {
	case *guestv1.Open_Files:
		return filesFrame
	case *guestv1.Open_Output, *guestv1.Open_Exec, *guestv1.Open_Dial, *guestv1.Open_ReadFile:
		return dataFrame
	}
	return smallFrame
}

func (c *guestConn) send(m *guestv1.ToGuest) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.idle > 0 {
		_ = c.SetWriteDeadline(time.Now().Add(c.idle))
	}
	return writeMsg(c.Conn, m)
}

// sendData sends p in the protocol's pieces.
func (c *guestConn) sendData(p []byte) error {
	for len(p) > 0 {
		n := min(len(p), chunkSize)
		if err := c.send(&guestv1.ToGuest{Msg: &guestv1.ToGuest_Data{Data: p[:n]}}); err != nil {
			return err
		}
		p = p[n:]
	}
	return nil
}

func (c *guestConn) sendEnd() error {
	return c.send(&guestv1.ToGuest{Msg: &guestv1.ToGuest_End{End: &guestv1.End{}}})
}

// recv reads the next message; a Failure comes back as an error.
func (c *guestConn) recv() (*guestv1.FromGuest, error) {
	if c.idle > 0 {
		_ = c.SetReadDeadline(time.Now().Add(c.idle))
	}
	m := &guestv1.FromGuest{}
	if err := readMsg(c.r, m, c.most); err != nil {
		return nil, err
	}
	if f := m.GetFailure(); f != nil {
		return nil, failure(f)
	}
	return m, nil
}

// guestError is what a guest answered instead of doing something.
type guestError struct{ msg string }

func (e guestError) Error() string { return e.msg }

func failure(f *guestv1.Failure) error {
	code := connect.Code(f.Code)
	if code < connect.CodeCanceled || code > connect.CodeUnauthenticated {
		code = connect.CodeUnknown
	}
	return connect.NewError(code, guestError{printable(f.Message, 2000)})
}

// printable makes a guest's text fit for a log line or an error: one line, no
// control characters (a terminal would obey them), and bounded.
func printable(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t' || r == '\r':
			return ' '
		case r < ' ' || r >= 0x7f && r < 0xa0 || r == '\u2028' || r == '\u2029' || r == 0xfffd:
			return -1
		}
		return r
	}, s)
	if len(s) > limit {
		s = strings.ToValidUTF8(s[:limit], "") + "…"
	}
	return strings.TrimSpace(s)
}

// dialGuest connects to kild-init through Firecracker's vsock socket at path.
// Nothing answers before the guest listens: that is errNotListening.
func dialGuest(ctx context.Context, path string) (*guestConn, error) {
	nc, err := dialUnix(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errNotListening, err)
	}
	stop := context.AfterFunc(ctx, func() { _ = nc.SetDeadline(time.Unix(1, 0)) })
	c := &guestConn{Conn: nc, r: bufio.NewReaderSize(nc, 64<<10)}
	if _, err = fmt.Fprintf(nc, "CONNECT %d\n", guestPort); err == nil {
		var line string
		if line, err = shortLine(c.r); err == nil && !strings.HasPrefix(line, "OK ") {
			err = fmt.Errorf("firecracker answered %q", printable(line, 40))
		}
	}
	if !stop() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		_ = nc.Close()
		return nil, fmt.Errorf("%w: %w", errNotListening, err)
	}
	return c, nil
}

var errNotListening = errors.New("the VM does not answer: its workload has just ended, or its kernel stopped. The service's log says which")

func shortLine(r *bufio.Reader) (string, error) {
	var b []byte
	for len(b) < 64 {
		c, err := r.ReadByte()
		if err != nil {
			return "", unexpected(err)
		}
		if c == '\n' {
			return string(b), nil
		}
		b = append(b, c)
	}
	return "", errors.New("the answer has no end")
}

// dialUnix dials a unix socket whose path may be longer than the 107 bytes a
// socket address holds.
func dialUnix(ctx context.Context, path string) (net.Conn, error) {
	var d net.Dialer
	if len(path) <= 100 {
		return d.DialContext(ctx, "unix", path)
	}
	f, err := os.Open(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return d.DialContext(ctx, "unix", fmt.Sprintf("/proc/self/fd/%d/%s", f.Fd(), filepath.Base(path)))
}

// open starts a conversation: it connects, says what for and reads the first
// answer. ctx covers only that; until says how long the connection itself may
// live (nil: until it is closed).
func open(ctx context.Context, path string, o *guestv1.Open) (*guestConn, *guestv1.FromGuest, error) {
	c, err := dialGuest(ctx, path)
	if err != nil {
		return nil, nil, connect.NewError(connect.CodeUnavailable, err)
	}
	o.Version, o.Oldest = protoVersion, protoOldest
	c.most = mostFor(o)
	stop := context.AfterFunc(ctx, func() { _ = c.SetDeadline(time.Unix(1, 0)) })
	var first *guestv1.FromGuest
	if err = writeMsg(c.Conn, o); err == nil {
		first, err = c.recv()
	}
	if v := first.GetOpened(); err == nil && v != nil && (v.Version < protoOldest || v.Version > protoVersion) {
		err = connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("this VM speaks version %d of the guest protocol and this Kild %d to %d: restart the service, which starts it with this release's kild-init", v.Version, protoOldest, protoVersion))
	}
	if !stop() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		_ = c.Close()
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, nil, err
	}
	return c, first, nil
}
