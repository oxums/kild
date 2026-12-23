package microvm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
	guestv1 "github.com/lu2000luk/kild/gen/kild/guest/v1"
	"github.com/lu2000luk/kild/plugins/container/container"
)

// peer is a guest's end of one connection.
type peer struct {
	net.Conn
	r *bufio.Reader
}

func (p *peer) recv() (*guestv1.ToGuest, error) {
	m := &guestv1.ToGuest{}
	return m, readMsg(p.r, m, maxFrame)
}

func (p *peer) send(m *guestv1.FromGuest) error { return writeMsg(p.Conn, m) }

func (p *peer) opened(version uint32) {
	_ = p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_Opened{Opened: &guestv1.Opened{Version: version, InitVersion: "test", Kernel: "6.18.70"}}})
}

func fail(code connect.Code, msg string) *guestv1.FromGuest {
	return &guestv1.FromGuest{Msg: &guestv1.FromGuest_Failure{Failure: &guestv1.Failure{Code: uint32(code), Message: msg}}}
}

// fakeGuest answers on a run directory's vsock socket as Firecracker and
// kild-init do. serve gets every connection after its Open.
func fakeGuest(t *testing.T, serve func(p *peer, o *guestv1.Open)) runDir {
	t.Helper()
	d, err := os.MkdirTemp("", "vm") // short: a socket's path has a small limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	dir := runDir(d)
	if err := os.Mkdir(dir.shared(), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", dir.vsock())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				p := &peer{c, bufio.NewReader(c)}
				if line, err := p.r.ReadString('\n'); err != nil || line != "CONNECT 1024\n" {
					return
				}
				_, _ = io.WriteString(c, "OK 1073741824\n")
				o := &guestv1.Open{}
				if readMsg(p.r, o, maxFrame) == nil {
					serve(p, o)
				}
			}()
		}
	}()
	return dir
}

// TestGoldenWire: the bytes both sides agree on (tools/kild-init tests the same file).
func TestGoldenWire(t *testing.T) {
	raw, err := os.ReadFile("../../../tools/kild-init/testdata/golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct{ Name, Hex string }
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("no golden messages")
	}
	for _, c := range cases {
		b, err := hex.DecodeString(c.Hex)
		if err != nil {
			t.Fatal(c.Name, err)
		}
		var m proto.Message
		switch {
		case strings.HasPrefix(c.Name, "open_"):
			m = &guestv1.Open{}
		case strings.HasPrefix(c.Name, "to_guest_"):
			m = &guestv1.ToGuest{}
		case strings.HasPrefix(c.Name, "from_guest_"):
			m = &guestv1.FromGuest{}
		default:
			t.Fatalf("golden.json: %q is of no known kind", c.Name)
		}
		if err := proto.Unmarshal(b, m); err != nil {
			t.Fatalf("%s: %v", c.Name, err)
		}
		if n := len(m.ProtoReflect().GetUnknown()); n > 0 {
			t.Errorf("%s: %d bytes this side does not know", c.Name, n)
		}
		back, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
		if err != nil || !bytes.Equal(back, b) {
			t.Errorf("%s: written again it differs: %x, want %x (%s)", c.Name, back, b, protojson.Format(m))
		}
	}
}

// TestHostileGuestWire: threat model, hostile guest kernel. Whatever a guest
// sends, a length allocates nothing, a connection that breaks a rule ends, and
// a text cannot drive a terminal or forge a log line.
func TestHostileGuestWire(t *testing.T) {
	t.Run("a frame over the limit", func(t *testing.T) {
		err := readMsg(strings.NewReader("\xff\xff\xff\xff"), &guestv1.FromGuest{}, maxFrame)
		if err == nil || !strings.Contains(err.Error(), "over the protocol's") {
			t.Fatal(err)
		}
	})
	t.Run("a size without its bytes", func(t *testing.T) {
		if err := readMsg(strings.NewReader("\x00\x00\x40\x00abc"), &guestv1.FromGuest{}, maxFrame); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatal(err)
		}
	})
	t.Run("more than it was asked for", func(t *testing.T) { // every message costs a multiple of its size here
		dir := fakeGuest(t, func(p *peer, _ *guestv1.Open) {
			_ = p.send(fail(connect.CodeInternal, strings.Repeat("x", 2*smallFrame)))
		})
		if _, err := guestStats(t.Context(), dir.vsock(), 5*time.Second); err == nil || !strings.Contains(err.Error(), "over the protocol's") {
			t.Fatal(err)
		}
	})
	t.Run("a listing of nothing, a million times", func(t *testing.T) {
		listing := func(n int) *guestv1.FromGuest {
			r := &filesv1.FilesResponse{}
			for range n {
				r.Entries = append(r.Entries, &filesv1.FileInfo{})
			}
			return &guestv1.FromGuest{Msg: &guestv1.FromGuest_Files{Files: r}}
		}
		n := maxEntries / 2 // kild-init's own limit
		dir := fakeGuest(t, func(p *peer, _ *guestv1.Open) { _ = p.send(listing(n)) })
		if r, err := guestFiles(t.Context(), dir.vsock(), 5*time.Second, &filesv1.FilesRequest{}); err != nil || len(r.Entries) != n {
			t.Fatal(len(r.GetEntries()), err)
		}
		n = 500_000 // a megabyte, and a hundred in memory
		if _, err := guestFiles(t.Context(), dir.vsock(), 20*time.Second, &filesv1.FilesRequest{}); err == nil || !strings.Contains(err.Error(), "more than 20000 files") {
			t.Fatal(err)
		}
	})
	t.Run("a greeting without an end", func(t *testing.T) {
		if _, err := shortLine(bufio.NewReader(strings.NewReader(strings.Repeat("x", 1<<20)))); err == nil {
			t.Fatal("it was read")
		}
	})
	t.Run("control characters", func(t *testing.T) {
		got := printable("\x1b[2J\x1b]0;owned\x07line\nnext\r\u009b31m\u2028end\xff", 100)
		if got != "[2J]0;ownedline next 31mend" {
			t.Fatalf("%q", got)
		}
		if got := printable(strings.Repeat("é", 100), 51); len(got) > 60 || strings.ContainsRune(got, 0xfffd) {
			t.Fatalf("%q", got)
		}
	})
	t.Run("a failure with a made up code", func(t *testing.T) {
		if c := connect.CodeOf(failure(&guestv1.Failure{Code: 4_000_000, Message: "x"})); c != connect.CodeUnknown {
			t.Fatal(c)
		}
	})
	t.Run("another answer than asked for", func(t *testing.T) {
		dir := fakeGuest(t, func(p *peer, _ *guestv1.Open) { p.opened(1) })
		_, err := guestStats(t.Context(), dir.vsock(), 5*time.Second)
		if err == nil || !strings.Contains(err.Error(), errSurprise.Error()) {
			t.Fatal(err)
		}
		if _, err := guestFiles(t.Context(), dir.vsock(), 5*time.Second, &filesv1.FilesRequest{}); err == nil {
			t.Fatal("files answered by an Opened")
		}
	})
	t.Run("silence in the middle of a file", func(t *testing.T) { // nobody waits for a guest without end
		dir := fakeGuest(t, func(p *peer, _ *guestv1.Open) {
			p.opened(1)
			_, _ = p.recv()
			<-t.Context().Done()
		})
		endless := func() ([]byte, error) { return make([]byte, 1<<20), nil }
		for name, f := range map[string]func() error{
			"read": func() error {
				return guestReadFile(t.Context(), dir.vsock(), 200*time.Millisecond, &filesv1.ReadFileRequest{}, func(*filesv1.ReadFileResponse) error { return nil })
			},
			"write": func() error {
				_, err := guestWriteFile(t.Context(), dir.vsock(), 200*time.Millisecond, &filesv1.WriteStart{Path: "/x"}, endless)
				return err
			},
		} {
			begun := time.Now()
			if err := f(); connect.CodeOf(err) != connect.CodeDeadlineExceeded || !strings.Contains(err.Error(), "requestTimeoutMs") || time.Since(begun) > 10*time.Second {
				t.Errorf("%s, after %s: %v", name, time.Since(begun), err)
			}
		}
	})
	t.Run("silence", func(t *testing.T) {
		dir := fakeGuest(t, func(p *peer, _ *guestv1.Open) { _, _ = p.recv() })
		begun := time.Now()
		if _, err := guestStats(t.Context(), dir.vsock(), 100*time.Millisecond); err == nil || time.Since(begun) > 5*time.Second {
			t.Fatalf("after %s: %v", time.Since(begun), err)
		}
	})
}

// TestGuestProtocolSkew: a VM keeps its kild-init while Kild is updated. One
// version apart they talk; further apart the VM is made anew at the next start.
func TestGuestProtocolSkew(t *testing.T) {
	var asked atomic.Pointer[guestv1.Open]
	version := uint32(protoVersion)
	dir := fakeGuest(t, func(p *peer, o *guestv1.Open) {
		asked.Store(o)
		if version == 0 {
			_ = p.send(fail(connect.CodeFailedPrecondition, "this VM's kild-init speaks version 9"))
			return
		}
		p.opened(version)
		_, _ = p.recv()
	})
	try := func() error {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		c, _, err := open(ctx, dir.vsock(), &guestv1.Open{What: &guestv1.Open_Control{Control: &guestv1.Control{}}})
		if err == nil {
			_ = c.Close()
		}
		return err
	}
	if err := try(); err != nil {
		t.Fatalf("the same version: %v", err)
	}
	if o := asked.Load(); o.Version != protoVersion || o.Oldest != protoOldest || protoVersion-protoOldest > 1 {
		t.Fatalf("the host has to say both ends of what it speaks: %v", o)
	}
	version = protoOldest
	if err := try(); err != nil {
		t.Fatalf("the oldest version: %v", err)
	}
	version = protoVersion + 1
	if err := try(); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "restart the service") {
		t.Fatalf("a version this side does not know: %v", err)
	}
	version = 0
	if err := try(); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "speaks version 9") {
		t.Fatalf("the guest says no: %v", err)
	}
}

func TestGuestExec(t *testing.T) {
	dir := fakeGuest(t, func(p *peer, o *guestv1.Open) {
		x := o.GetExec()
		if x == nil || x.Args[0] != "cat" {
			_ = p.send(fail(connect.CodeNotFound, x.GetArgs()[0]+" is not in the image"))
			return
		}
		p.opened(1)
		for {
			m, err := p.recv()
			switch {
			case err != nil:
				return
			case m.GetEnd() != nil:
				_ = p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_ExecExit{ExecExit: &guestv1.ExecExit{Code: 3}}})
				return
			case m.GetResize() != nil:
				_ = p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_Stderr{Stderr: []byte("resized")}})
			default:
				_ = p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_Stdout{Stdout: m.GetData()}})
			}
		}
	})
	in := strings.Repeat("0123456789", 20_000) // more than one piece
	var out, errOut bytes.Buffer
	code, err := guestExec(t.Context(), dir.vsock(), 5*time.Second, container.VMExec{Args: []string{"cat"}, Stdin: strings.NewReader(in), Stdout: &out, Stderr: &errOut})
	if err != nil || code != 3 || out.String() != in {
		t.Fatalf("code %d, %d bytes of %d, %v", code, out.Len(), len(in), err)
	}
	if _, err := guestExec(t.Context(), dir.vsock(), 5*time.Second, container.VMExec{Args: []string{"bash"}}); connect.CodeOf(err) != connect.CodeNotFound || !strings.Contains(err.Error(), "bash is not in the image") {
		t.Fatal(err)
	}
	if _, err := guestExec(t.Context(), dir.vsock(), 5*time.Second, container.VMExec{Args: []string{"cat"}, Env: map[string]string{"A=B": "c"}}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatal(err)
	}
}

func TestGuestDial(t *testing.T) {
	dir := fakeGuest(t, func(p *peer, o *guestv1.Open) {
		if o.GetDial().GetPort() != 80 {
			_ = p.send(fail(connect.CodeUnavailable, "nothing listens on port 81"))
			return
		}
		p.opened(1)
		for {
			m, err := p.recv()
			if err != nil {
				return
			}
			if m.GetEnd() != nil {
				_ = p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_End{End: &guestv1.End{}}})
				return
			}
			_ = p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_Data{Data: bytes.ToUpper(m.GetData())}})
		}
	})
	c, err := guestDial(t.Context(), dir.vsock(), 5*time.Second, "localhost", 80)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if _, err := c.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := c.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(c); err != nil || string(b) != "HELLO" {
		t.Fatalf("%q %v", b, err)
	}
	if _, err := guestDial(t.Context(), dir.vsock(), 5*time.Second, "", 81); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatal(err)
	}
	if _, err := guestDial(t.Context(), dir.vsock(), 5*time.Second, "169.254.169.254", 80); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("the cloud's metadata address was forwarded:", err)
	}
}

func TestGuestWriteFile(t *testing.T) {
	dir := fakeGuest(t, func(p *peer, o *guestv1.Open) {
		if o.GetWriteFile().GetPath() == "/full" {
			p.opened(1)
			_, _ = p.recv()
			_ = p.send(fail(connect.CodeResourceExhausted, "the disk is full"))
			_, _ = io.Copy(io.Discard, p.r)
			return
		}
		p.opened(1)
		n := 0
		for {
			m, err := p.recv()
			if err != nil {
				return
			}
			if m.GetEnd() != nil {
				_ = p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_WriteFile{WriteFile: &filesv1.WriteFileResponse{Info: &filesv1.FileInfo{Size: uint64(n)}}}})
				return
			}
			n += len(m.GetData())
		}
	})
	pieces := func(n int) func() ([]byte, error) {
		return func() ([]byte, error) {
			if n--; n < 0 {
				return nil, io.EOF
			}
			return make([]byte, 100_000), nil
		}
	}
	res, err := guestWriteFile(t.Context(), dir.vsock(), 5*time.Second, &filesv1.WriteStart{Path: "/ok"}, pieces(5))
	if err != nil || res.GetInfo().GetSize() != 500_000 {
		t.Fatalf("%v %v", res, err)
	}
	// The guest's reason, and not the broken pipe it leaves.
	if _, err := guestWriteFile(t.Context(), dir.vsock(), 5*time.Second, &filesv1.WriteStart{Path: "/full"}, pieces(3)); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatal(err)
	}
}

// fakeVM is a Firecracker process.
type fakeVM struct {
	gone  chan struct{}
	once  sync.Once
	lines []string
	why   string
	grown atomic.Int32

	resumed atomic.Int32
	save    func(ctx context.Context, exit bool) error // nil: it works
}

func newFakeVM() *fakeVM                              { return &fakeVM{gone: make(chan struct{})} }
func (f *fakeVM) Gone() <-chan struct{}               { return f.gone }
func (f *fakeVM) Kill()                               { f.once.Do(func() { close(f.gone) }) }
func (f *fakeVM) Grow(_ context.Context, _ int) error { f.grown.Add(1); return nil }
func (f *fakeVM) Resume(context.Context) error        { f.resumed.Add(1); return nil }
func (f *fakeVM) Save(ctx context.Context, exit bool) error {
	if f.save != nil {
		return f.save(ctx, exit)
	}
	if exit {
		f.Kill()
	}
	return nil
}
func (f *fakeVM) Console() []string { return f.lines }
func (f *fakeVM) Why() string       { return f.why }

// behave is a kild-init that does everything right. first may take a message over.
func (p *peer) behave(vm *fakeVM, first func(m *guestv1.ToGuest) bool) {
	p.opened(1)
	for {
		m, err := p.recv()
		if err != nil {
			return
		}
		if first != nil && first(m) {
			continue
		}
		switch m := m.Msg.(type) {
		case *guestv1.ToGuest_Prepare:
			_ = p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_Prepared{Prepared: &guestv1.Prepared{Uid: 101, Gid: 102, MemoryTotal: 200 << 20,
				Volumes: []*guestv1.VolumeInit{{Index: 0, Outcome: "copied", Owner: "101:102", Files: 3, Bytes: 9}, {Index: 77, Outcome: "copied"}}}}})
		case *guestv1.ToGuest_Start:
			_ = p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_Started{Started: &guestv1.Started{}}})
		case *guestv1.ToGuest_Ping:
			_ = p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_Pong{Pong: &guestv1.Pong{Id: m.Ping.Id}}})
		case *guestv1.ToGuest_GrowVolume:
			_ = p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_Grown{Grown: &guestv1.Grown{Index: m.GrowVolume.Index, SizeBytes: 2 << 30}}})
		case *guestv1.ToGuest_Signal:
			p.exit(vm, 128+int32(m.Signal.Number), false) //nolint:gosec // a signal
			return
		}
	}
}

// exit is a workload's end: the guest says so, waits until it was heard and turns the VM off.
func (p *peer) exit(vm *fakeVM, code int32, oom bool) {
	_ = p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_Exited{Exited: &guestv1.Exited{Code: code, OomKilled: oom}}})
	_, _ = io.Copy(io.Discard, p.r)
	vm.Kill()
}

func testVMFile(t *testing.T) *vmFile {
	t.Helper()
	b, err := proto.Marshal(&guestv1.Configure{Args: []string{"/app"}, Volumes: []*guestv1.Volume{{Path: "/data", Init: true}}})
	if err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(t.TempDir(), "disk")
	if err := os.WriteFile(disk, make([]byte, 100), 0o600); err != nil {
		t.Fatal(err)
	}
	return &vmFile{Configure: b, Volumes: []vmDisk{{Path: disk, Name: "data"}}, CrashLines: 3, BootMs: 5000, PrepareMs: 5000, StopMs: 1000, GraceMs: 1000, PingMs: 20, SilenceMs: 400, ClockMs: 60_000, GrowMs: 20}
}

type vmRun struct {
	s        *session
	out, err *lockedBuffer
	end      chan endFile
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// started boots a VM with a fake guest and starts its workload.
func started(t *testing.T, v *vmFile, dir runDir, vm *fakeVM, change func(*session)) *vmRun {
	t.Helper()
	r := &vmRun{out: &lockedBuffer{}, err: &lockedBuffer{}, end: make(chan endFile, 1)}
	r.s = newSession(v, dir, vm, r.out, r.err)
	if change != nil {
		change(r.s)
	}
	if _, err := r.s.boot(nil); err != nil {
		t.Fatal(err)
	}
	go func() { r.end <- r.s.run() }()
	t.Cleanup(vm.Kill)
	if err := r.ask("start", 0); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *vmRun) ask(op string, signal int) error {
	c := make(chan error, 1)
	select {
	case r.s.requests <- request{Op: op, Signal: signal, reply: c}:
		return <-c
	case <-r.s.vm.Gone():
		return errGone
	}
}

func (r *vmRun) ended(t *testing.T) endFile {
	t.Helper()
	select {
	case e := <-r.end:
		return e
	case <-time.After(10 * time.Second):
		t.Fatal("the VM did not end")
		return endFile{}
	}
}

// outputEnds serves the output connection: nothing, then its end.
func outputEnds(p *peer) {
	p.opened(1)
	_ = p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_End{End: &guestv1.End{}}})
}

func TestSessionRuns(t *testing.T) {
	vm := newFakeVM()
	var got atomic.Pointer[guestv1.Configure]
	dir := fakeGuest(t, func(p *peer, o *guestv1.Open) {
		if o.GetOutput() != nil {
			p.opened(1)
			_ = p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_Stdout{Stdout: []byte("hello\n")}})
			_ = p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_Stderr{Stderr: []byte("oh\n")}})
			_ = p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_End{End: &guestv1.End{}}})
			return
		}
		p.behave(vm, func(m *guestv1.ToGuest) bool {
			if c := m.GetConfigure(); c != nil {
				got.Store(c)
			}
			return false
		})
	})
	v := testVMFile(t)
	s := newSession(v, dir, vm, io.Discard, io.Discard)
	b, err := s.boot(&guestNet{Dev: "eth0", MAC: "02:00:00:00:00:01", MTU: 1420, PortStart: "0"})
	if err != nil {
		t.Fatal(err)
	}
	// The volume a guest made up (77) is not in the report: the host writes a record per volume.
	if b.UID != 101 || b.GID != 102 || b.Kernel != "6.18.70" || len(b.Volumes) != 1 || b.Volumes[0].Files != 3 {
		t.Fatalf("%+v", b)
	}
	if c := got.Load(); c.StopTimeoutMs != 1000 || c.Network.GetMtu() != 1420 || c.Sysctls["net.ipv4.ip_unprivileged_port_start"] != "0" {
		t.Fatalf("%v", c)
	}
	vm.Kill()

	vm = newFakeVM()
	r := started(t, v, dir, vm, nil)
	if err := r.ask("start", 0); err == nil {
		t.Fatal("started twice")
	}
	if err := r.ask("state", 0); err != nil {
		t.Fatal(err)
	}
	if err := r.ask("kill", 15); err != nil {
		t.Fatal(err)
	}
	if e := r.ended(t); e.Code != 143 || e.Message != "" || e.OOM {
		t.Fatalf("%+v", e)
	}
	if r.out.String() != "hello\n" || r.err.String() != "oh\n" {
		t.Fatalf("%q %q", r.out.String(), r.err.String())
	}
	if err := r.s.kill(request{Signal: 15}); !errors.Is(err, errNotRunning) { // what the shim takes for "already ended"
		t.Fatal(err)
	}
}

// TestGuestStartRefused: the guest's own words for a command that is not in the image, and no VM left behind.
func TestGuestStartRefused(t *testing.T) {
	vm := newFakeVM()
	dir := fakeGuest(t, func(p *peer, o *guestv1.Open) {
		if o.GetOutput() != nil {
			outputEnds(p)
			return
		}
		p.behave(vm, func(m *guestv1.ToGuest) bool {
			if m.GetStart() != nil {
				_ = p.send(fail(connect.CodeNotFound, "/app is not in the image"))
				return true
			}
			return false
		})
	})
	r := &vmRun{s: newSession(testVMFile(t), dir, vm, io.Discard, io.Discard), end: make(chan endFile, 1)}
	if _, err := r.s.boot(nil); err != nil {
		t.Fatal(err)
	}
	go func() { r.end <- r.s.run() }()
	if err := r.ask("start", 0); err == nil || !strings.Contains(err.Error(), "/app is not in the image") {
		t.Fatal(err)
	}
	if e := r.ended(t); e.Code != crashCode {
		t.Fatalf("%+v", e)
	}
}

// TestGuestPanic: the reason and the console's last lines are in the service's log.
func TestGuestPanic(t *testing.T) {
	console := []string{"one", "two", "Kernel panic - not syncing: sysrq triggered crash", "CPU: 0 PID: 7", "Rebooting in 1 seconds.."}
	const fc = "2026-12-22T22:31:55.715120875 [vm-c73d029c206aa13a05d6:main:INFO] Vmm is stopping."
	if why := crash([]string{"one", "[    0.759199] Kernel panic - not sy" + fc, "ncing: Attempted to kill init!", fc}); why != "its kernel panicked (Attempted to kill init!)" {
		t.Errorf("Firecracker's log in the middle of the kernel's reason: %s", why)
	}
	if why := crash([]string{"[    0.680149] Kernel pa" + fc, "nic" + fc, "- not syncing: Attempted to kill init!"}); why != "its kernel panicked (Attempted to kill init!)" {
		t.Error(why)
	}
	if why := crash([]string{fc}); why != "it said nothing on its console" {
		t.Errorf("nothing but Firecracker's log: %s", why)
	}
	t.Run("while it runs", func(t *testing.T) {
		vm := newFakeVM()
		vm.lines = console
		dir := fakeGuest(t, func(p *peer, o *guestv1.Open) {
			if o.GetOutput() != nil {
				outputEnds(p)
				return
			}
			p.behave(vm, func(m *guestv1.ToGuest) bool {
				if m.GetSignal() != nil {
					vm.Kill() // no goodbye
					return true
				}
				return false
			})
		})
		r := started(t, testVMFile(t), dir, vm, nil)
		_ = r.ask("kill", 1)
		e := r.ended(t)
		if e.Code != crashCode || !strings.Contains(e.Message, "its kernel panicked (sysrq triggered crash)") {
			t.Fatalf("%+v", e)
		}
		if log := r.err.String(); !strings.Contains(log, "vm console: Kernel panic - not syncing: sysrq triggered crash\n") || strings.Contains(log, "console: two") {
			t.Fatalf("crashLines is 3: %q", log)
		}
	})
	t.Run("while it boots", func(t *testing.T) {
		vm := newFakeVM()
		vm.lines = console
		dir := fakeGuest(t, func(p *peer, _ *guestv1.Open) { vm.Kill() })
		log := &lockedBuffer{}
		_, err := newSession(testVMFile(t), dir, vm, io.Discard, log).boot(nil)
		if err == nil || !strings.Contains(err.Error(), "its kernel panicked (sysrq triggered crash)") || !strings.Contains(log.String(), "vm console: Rebooting") {
			t.Fatalf("%v; log %q", err, log)
		}
	})
	t.Run("never answers", func(t *testing.T) {
		vm := newFakeVM()
		dir := fakeGuest(t, func(p *peer, _ *guestv1.Open) { _, _ = p.recv() })
		v := testVMFile(t)
		v.BootMs = 100
		if _, err := newSession(v, dir, vm, io.Discard, io.Discard).boot(nil); err == nil || !strings.Contains(err.Error(), "bootTimeoutMs") {
			t.Fatal(err)
		}
	})
}

// TestGuestOom: running out of memory inside the VM is an out of memory for Kild too, whether the
// guest could still say so or its kernel had nothing left to kill.
func TestGuestOom(t *testing.T) {
	for name, tc := range map[string]struct {
		lines []string
		oom   func(p *peer, vm *fakeVM)
		code  int
	}{
		"the workload was killed": {oom: func(p *peer, vm *fakeVM) { p.exit(vm, 137, true) }, code: 137},
		"the kernel gave up": {lines: []string{"Kernel panic - not syncing: Out of memory and no killable processes..."}, oom: func(p *peer, vm *fakeVM) {
			_ = p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_OomKill{OomKill: &guestv1.OomKill{Count: 1}}})
			_ = p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_Pong{}})
			time.Sleep(50 * time.Millisecond) // it is read before the VM goes
			vm.Kill()
		}, code: crashCode},
	} {
		t.Run(name, func(t *testing.T) {
			vm := newFakeVM()
			vm.lines = tc.lines
			dir := fakeGuest(t, func(p *peer, o *guestv1.Open) {
				if o.GetOutput() != nil {
					outputEnds(p)
					return
				}
				p.behave(vm, func(m *guestv1.ToGuest) bool {
					if m.GetSignal() == nil {
						return false
					}
					tc.oom(p, vm)
					return true
				})
			})
			r := started(t, testVMFile(t), dir, vm, nil)
			_ = r.ask("kill", 1)
			if e := r.ended(t); !e.OOM || e.Code != tc.code {
				t.Fatalf("%+v", e)
			}
		})
	}
}

// TestVsockTimeout: a guest that is quiet for a moment has not crashed; one that stays quiet is switched off.
func TestVsockTimeout(t *testing.T) {
	quiet := func(limit time.Duration) (*vmRun, *fakeVM, *atomic.Bool) {
		vm := newFakeVM()
		vm.lines = []string{"rcu: INFO: rcu_sched self-detected stall on CPU"}
		var hush atomic.Bool
		dir := fakeGuest(t, func(p *peer, o *guestv1.Open) {
			if o.GetOutput() != nil {
				outputEnds(p)
				return
			}
			p.behave(vm, func(m *guestv1.ToGuest) bool { return hush.Load() && m.GetPing() != nil })
		})
		v := testVMFile(t)
		v.SilenceMs = int(limit.Milliseconds())
		return started(t, v, dir, vm, nil), vm, &hush
	}

	r, vm, hush := quiet(2 * time.Second)
	hush.Store(true)
	time.Sleep(300 * time.Millisecond) // fifteen pings
	hush.Store(false)
	select {
	case <-vm.Gone():
		t.Fatal("a moment of silence ended the VM")
	case <-time.After(300 * time.Millisecond):
	}
	if err := r.ask("state", 0); err != nil {
		t.Fatal(err)
	}

	r, _, hush = quiet(200 * time.Millisecond)
	hush.Store(true)
	if e := r.ended(t); e.Code != 137 || !strings.Contains(e.Message, "did not answer for 200ms (guestTimeoutMs") || !strings.Contains(e.Message, "stall on CPU") {
		t.Fatalf("%+v", e)
	}
}

// TestPrepareTimeout: a guest that answers and is never ready is switched off too.
func TestPrepareTimeout(t *testing.T) {
	vm := newFakeVM()
	dir := fakeGuest(t, func(p *peer, _ *guestv1.Open) {
		p.behave(vm, func(m *guestv1.ToGuest) bool { return m.GetPrepare() != nil })
	})
	v := testVMFile(t)
	v.PrepareMs = 300 // less than SilenceMs, and pings are answered
	if _, err := newSession(v, dir, vm, io.Discard, io.Discard).boot(nil); err == nil || !strings.Contains(err.Error(), "within 300ms (prepareTimeoutMs") {
		t.Fatal(err)
	}
	select {
	case <-vm.Gone():
	default:
		t.Fatal("the VM runs on")
	}
}

// TestKillWhileBroken: while a guest hides from its control connection a kill is
// still taken at once, and ends the VM.
func TestKillWhileBroken(t *testing.T) {
	vm := newFakeVM()
	var conns atomic.Int32
	dir := fakeGuest(t, func(p *peer, o *guestv1.Open) {
		if o.GetOutput() != nil {
			outputEnds(p)
			return
		}
		if conns.Add(1) > 1 {
			_, _ = p.recv() // no answer
			return
		}
		p.behave(vm, func(m *guestv1.ToGuest) bool {
			if m.GetSignal() != nil {
				_ = p.Close()
			}
			return m.GetSignal() != nil
		})
	})
	v := testVMFile(t)
	v.SilenceMs, v.StopMs, v.GraceMs = 60_000, 200, 200
	r := started(t, v, dir, vm, nil)
	_ = r.ask("kill", 1)
	for deadline := time.Now().Add(5 * time.Second); conns.Load() < 2 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	begun := time.Now()
	if err := r.ask("kill", 9); err != nil || time.Since(begun) > 3*time.Second {
		t.Fatalf("after %s: %v", time.Since(begun), err)
	}
	if e := r.ended(t); e.Code != 137 || !strings.Contains(e.Message, "switched off") {
		t.Fatalf("%+v", e)
	}
}

// TestGuestReconnect: the control connection breaks, as after a snapshot; the workload runs on and its end is heard.
func TestGuestReconnect(t *testing.T) {
	vm := newFakeVM()
	var conns atomic.Int32
	again := make(chan struct{})
	dir := fakeGuest(t, func(p *peer, o *guestv1.Open) {
		if o.GetOutput() != nil {
			outputEnds(p)
			return
		}
		n := conns.Add(1)
		first := n == 1
		if !first {
			<-again
		}
		if n == 2 { // it runs, but has no thread to spare: no reason to give it up
			_ = p.send(fail(connect.CodeResourceExhausted, "64 requests run in this VM already"))
			return
		}
		p.behave(vm, func(m *guestv1.ToGuest) bool {
			if first && m.GetSignal() != nil {
				_ = p.Close()
				return true
			}
			return false
		})
	})
	v := testVMFile(t)
	v.SilenceMs = 10_000
	r := started(t, v, dir, vm, nil)
	_ = r.ask("kill", 1)
	deadline := time.Now().Add(5 * time.Second)
	for conns.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if err := r.ask("state", 0); err != nil {
		t.Fatal(err)
	}
	if err := r.ask("kill", 15); err != nil { // before there is a new one: it is told then
		t.Fatal(err)
	}
	close(again)
	if e := r.ended(t); e.Code != 143 {
		t.Fatalf("%+v", e)
	}
}

// TestGuestClock: after the host slept, the guest's clock is set at the next ping and not only a minute later.
func TestGuestClock(t *testing.T) {
	vm := newFakeVM()
	var set atomic.Int64
	dir := fakeGuest(t, func(p *peer, o *guestv1.Open) {
		if o.GetOutput() != nil {
			outputEnds(p)
			return
		}
		p.behave(vm, func(m *guestv1.ToGuest) bool {
			if c := m.GetSetClock(); c != nil {
				set.Store(c.UnixNs)
			}
			return false
		})
	})
	base, begun := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), time.Now()
	var slept atomic.Int64
	r := started(t, testVMFile(t), dir, vm, func(s *session) {
		s.clock = func() (time.Time, time.Duration) {
			mono := time.Since(begun)
			return base.Add(mono + time.Duration(slept.Load())), mono
		}
	})
	if at := time.Unix(0, set.Load()); at.Sub(base) > time.Minute || at.Before(base) {
		t.Fatalf("set at the start: %s", at)
	}
	time.Sleep(100 * time.Millisecond)
	before := set.Load()
	slept.Store(int64(8 * time.Hour))
	deadline := time.Now().Add(5 * time.Second)
	for set.Load() == before && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if at := time.Unix(0, set.Load()); at.Sub(base) < 8*time.Hour {
		t.Fatalf("after eight hours of sleep the guest was told %s", at.UTC())
	}
	if err := r.ask("state", 0); err != nil {
		t.Fatal(err)
	}
}

// slowWriter is a log nobody reads until it is opened.
type slowWriter struct {
	open chan struct{}
	n    atomic.Int64
}

func (w *slowWriter) Write(p []byte) (int, error) {
	<-w.open
	w.n.Add(int64(len(p)))
	return len(p), nil
}

// TestGuestLogBackpressure: threat model, a full vsock. A workload that writes
// faster than its log is read is slowed down: this side keeps a bounded amount,
// the VM is still answered for, and nothing is lost.
func TestGuestLogBackpressure(t *testing.T) {
	vm := newFakeVM()
	const total = 64 << 20
	var sent atomic.Int64
	dir := fakeGuest(t, func(p *peer, o *guestv1.Open) {
		if o.GetOutput() == nil {
			p.behave(vm, nil)
			return
		}
		p.opened(1)
		piece := make([]byte, chunkSize)
		for sent.Load() < total {
			if p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_Stdout{Stdout: piece}}) != nil {
				return
			}
			sent.Add(int64(len(piece)))
		}
		_ = p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_End{End: &guestv1.End{}}})
	})
	w := &slowWriter{open: make(chan struct{})}
	r := started(t, testVMFile(t), dir, vm, func(s *session) { s.stdout = w })
	time.Sleep(time.Second) // longer than SilenceMs: its pings are answered meanwhile
	if n := sent.Load(); n > 8<<20 {
		t.Fatalf("%d MiB were taken from the guest while nobody read them", n>>20)
	}
	if err := r.ask("state", 0); err != nil {
		t.Fatalf("a full log ended the VM: %v", err)
	}
	close(w.open)
	deadline := time.Now().Add(20 * time.Second)
	for w.n.Load() < total && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := w.n.Load(); n != total {
		t.Fatalf("%d of %d bytes arrived", n, total)
	}
	_ = r.ask("kill", 9)
	if e := r.ended(t); e.Code != 137 {
		t.Fatalf("%+v", e)
	}
}

// TestSessionGrow: a longer disk file reaches the guest once.
func TestSessionGrow(t *testing.T) {
	vm := newFakeVM()
	dir := fakeGuest(t, func(p *peer, o *guestv1.Open) {
		if o.GetOutput() != nil {
			outputEnds(p)
			return
		}
		p.behave(vm, nil)
	})
	v := testVMFile(t)
	r := started(t, v, dir, vm, nil)
	time.Sleep(100 * time.Millisecond)
	if n := vm.grown.Load(); n != 0 {
		t.Fatalf("it was told to grow %d times without a reason", n)
	}
	if err := os.Truncate(v.Volumes[0].Path, 4096); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(r.err.String(), "volume data grew to 2048 MiB") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if n := vm.grown.Load(); n != 1 {
		t.Fatalf("told %d times; log %q", n, r.err)
	}
}

// TestStuckShutdown: a guest that takes SIGKILL and never ends is switched off.
func TestStuckShutdown(t *testing.T) {
	vm := newFakeVM()
	dir := fakeGuest(t, func(p *peer, o *guestv1.Open) {
		if o.GetOutput() != nil {
			outputEnds(p)
			return
		}
		p.behave(vm, func(m *guestv1.ToGuest) bool { return m.GetSignal() != nil })
	})
	v := testVMFile(t)
	r := started(t, v, dir, vm, nil)
	begun := time.Now()
	if err := r.ask("kill", 9); err != nil {
		t.Fatal(err)
	}
	if e := r.ended(t); e.Code != 137 || !strings.Contains(e.Message, "switched off") {
		t.Fatalf("%+v", e)
	}
	if d := time.Since(begun); d < v.end() {
		t.Fatalf("after only %s: what the workload wrote needs time to be written", d)
	}
}

// TestConsoleFlood: threat model, a guest that floods its console. What is kept is bounded, in memory and in a file.
func TestConsoleFlood(t *testing.T) {
	var file bytes.Buffer
	c := &console{most: 1 << 10, file: &file, left: 4 << 10}
	line := []byte("\x1b[31mflood\n")
	for range 200_000 {
		_, _ = c.Write(line)
	}
	_, _ = c.Write(bytes.Repeat([]byte("y"), 1<<20)) // one write larger than everything
	_, _ = c.Write([]byte("\nlast line\n"))
	if n := cap(c.buf); n > 16<<10 {
		t.Fatalf("it holds %d bytes for a limit of %d", n, c.most)
	}
	lines := c.lines()
	if lines[len(lines)-1] != "last line" || len(strings.Join(lines, "\n")) > c.most {
		t.Fatalf("%d lines, the last one %q", len(lines), lines[len(lines)-1])
	}
	if s := file.String(); !strings.HasPrefix(s, string(line)) || len(s) > 5<<10 || !strings.HasSuffix(s, "consoleFileMiB in the c/microvm settings]\n") {
		t.Errorf("the file has %d bytes: %q", len(s), s[max(0, len(s)-100):])
	}
	_, w, _ := os.Pipe()
	_ = w.Close()
	c = &console{most: 1 << 10, file: w, left: 1 << 10}
	if n, err := c.Write(line); n != len(line) || err != nil || c.file != nil || len(c.lines()) != 1 {
		t.Errorf("a file that takes nothing stops the console: %d, %v", n, err)
	}
}
