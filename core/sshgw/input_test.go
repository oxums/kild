package sshgw

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/pem"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/filebrowser"
	"github.com/lu2000luk/kild/core/terminal"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
	"github.com/lu2000luk/kild/sdk/go/cutoff"
)

// box is a container whose commands print what they read, kept from taking half of it for all of it
// as in every backend (sdk/go/cutoff). says is what happens in it, in order.
type box struct {
	containerv1connect.UnimplementedContainerServiceHandler
	starts chan struct{}
	says   chan string
	finish chan struct{} // closed: a command ends when its input has
}

func (b *box) Exec(ctx context.Context, st *connect.BidiStream[containerv1.ExecRequest, containerv1.ExecResponse]) error {
	m, err := st.Receive()
	if err != nil {
		return err
	}
	exit := &containerv1.ExecResponse{Msg: &containerv1.ExecResponse_ExitCode{}}
	start := m.GetStart()
	if len(start.Command) > 3 { // core/terminal/hangup.go, for a terminal that was left
		b.says <- "hung up"
		return st.Send(exit)
	}
	_, mark := cutoff.Mark(start.Env, start.Tty)
	cmd := cutoff.Guard(ctx, mark, time.Second, func(context.Context, string) { b.says <- "killed" })
	defer cmd.End()
	all := make(chan struct{}, 2)
	b.starts <- struct{}{}
	fed := make(chan struct{})
	go func() {
		defer close(fed)
		cmd.Feed(st, func(p []byte) error {
			b.says <- string(p)
			return st.Send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_Stdout{Stdout: p}})
		}, func() { b.says <- "end of input"; all <- struct{}{} }, func(uint32, uint32) {})
	}()
	defer func() { <-fed }() // it answers on the stream, which nobody may use after this returns
	select {
	case <-all:
	case <-cmd.Context.Done():
		return ctx.Err()
	}
	select {
	case <-b.finish:
	case <-ctx.Done():
	}
	cmd.Ended()
	return st.Send(exit)
}

func (b *box) WriteFile(_ context.Context, st *connect.ClientStream[filesv1.WriteFileRequest]) (*connect.Response[filesv1.WriteFileResponse], error) {
	for st.Receive() {
		if d := st.Msg().GetData(); len(d) > 0 {
			b.says <- string(d)
		}
	}
	if err := st.Err(); err != nil {
		b.says <- "half a file"
		return nil, err
	}
	b.says <- "a whole file"
	return connect.NewResponse(&filesv1.WriteFileResponse{Info: &filesv1.FileInfo{}}), nil
}

func (b *box) hear(t *testing.T, want ...string) {
	t.Helper()
	for _, w := range want {
		select {
		case got := <-b.says:
			if got != w {
				t.Fatalf("%q, want %q", got, w)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("nothing happens, want %q", w)
		}
	}
}

// service is a backend with one service, which runs in a box.
type service struct {
	fakeBackend
	*box
	wl    *terminal.Workload
	ended chan map[string]any // the audit entries of what is over
	addr  string              // of its gateway
}

func (s *service) Resolve(context.Context, *auth.Principal, string) (*Target, error) {
	return &Target{Name: "db", Chain: config.Instance}, nil
}
func (s *service) Workload(context.Context, *Target) (*terminal.Workload, error) { return s.wl, nil }
func (s *service) Files(context.Context, *auth.Principal, *Target) (*filebrowser.Target, bool, error) {
	return filebrowser.WorkloadTarget(s.wl, "res_db", "db"), true, nil
}
func (s *service) Audit(_ context.Context, _ *auth.Principal, _ *Target, action string, meta map[string]any) {
	if strings.HasSuffix(action, ".ended") {
		s.ended <- meta
	}
}

// end is the audit entry of the next command that is over.
func (s *service) end(t *testing.T) map[string]any {
	t.Helper()
	select {
	case m := <-s.ended:
		return m
	case <-time.After(5 * time.Second):
		t.Fatal("the gateway still waits for the command")
		return nil
	}
}

func newService(t *testing.T, settings ...[2]string) *service {
	t.Helper()
	s := &service{box: &box{starts: make(chan struct{}, 16), says: make(chan string, 16), finish: make(chan struct{})}, ended: make(chan map[string]any, 16)}
	_, h := containerv1connect.NewContainerServiceHandler(s.box)
	srv := httptest.NewUnstartedServer(h)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	s.wl = &terminal.Workload{Backend: containerv1connect.NewContainerServiceClient(srv.Client(), srv.URL), Caps: &containerv1.Capabilities{ExecTty: true}}
	cfg := config.NewResolver(config.NewMemStore(), nil)
	for _, x := range append([][2]string{{"sshgw.input_check", "300ms"}, {"sshgw.keepalive", "200ms"}}, settings...) {
		if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, x[0], x[1], ""); err != nil {
			t.Fatal(err)
		}
	}
	terms := terminal.NewManager(terminal.Options{Config: cfg})
	g, err := New(Options{Config: cfg, DataDir: t.TempDir(), Backend: s, Terminals: terms})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go g.serve(t.Context(), c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close(); terms.Close(); srv.CloseClientConnections(); srv.Close() })
	s.addr = ln.Addr().String()
	return s
}

func (s *service) dial(t *testing.T) (net.Conn, ssh.Conn, <-chan ssh.NewChannel, <-chan *ssh.Request) {
	t.Helper()
	raw, err := net.Dial("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	conn, chans, reqs, err := ssh.NewClientConn(raw, s.addr, &ssh.ClientConfig{User: "db.production",
		Auth: []ssh.AuthMethod{ssh.Password("kild_pat_ok")}, HostKeyCallback: ssh.InsecureIgnoreHostKey()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return raw, conn, chans, reqs
}

func (s *service) login(t *testing.T) (net.Conn, *ssh.Client) {
	t.Helper()
	raw, conn, chans, reqs := s.dial(t)
	return raw, ssh.NewClient(conn, chans, reqs)
}

// run starts a command. Its client answers what it does not know with a failure, as OpenSSH's does, or is silent.
func (s *service) run(t *testing.T, cl *ssh.Client, tty, silent bool) (ssh.Channel, <-chan uint32) {
	t.Helper()
	ch, reqs, err := cl.OpenChannel("session", nil)
	if err != nil {
		t.Fatal(err)
	}
	status := make(chan uint32, 1)
	go func() {
		for r := range reqs {
			if r.Type == "exit-status" {
				status <- binary.BigEndian.Uint32(r.Payload)
			} else if r.WantReply && !silent {
				_ = r.Reply(false, nil)
			}
		}
	}()
	if tty {
		if _, err := ch.SendRequest("pty-req", true, ssh.Marshal(ptyReq{Term: "xterm", Cols: 80, Rows: 24})); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := ch.SendRequest("exec", true, ssh.Marshal(struct{ Command string }{"psql -1"})); !ok || err != nil {
		t.Fatal(ok, err)
	}
	<-s.starts
	return ch, status
}

// TestInputEnds: the command is told that its input is complete when its client ended it, and is
// ended itself when only the connection or the channel broke, which the library reports the same way (D422).
func TestInputEnds(t *testing.T) {
	for name, c := range map[string]struct {
		leave  func(raw net.Conn, ch ssh.Channel)
		silent bool   // the client answers no request
		none   bool   // it leaves before it has sent any input
		want   string // what the command sees after that
		stays  bool   // the connection does
	}{
		"all of it":                       {leave: func(_ net.Conn, ch ssh.Channel) { _ = ch.CloseWrite() }, want: "end of input", stays: true},
		"the client never answers":        {leave: func(_ net.Conn, ch ssh.Channel) { _ = ch.CloseWrite() }, silent: true, want: "end of input", stays: true},
		"the connection breaks":           {leave: func(raw net.Conn, _ ssh.Channel) { _ = raw.Close() }, want: "killed"},
		"it breaks before any input":      {leave: func(raw net.Conn, _ ssh.Channel) { _ = raw.Close() }, none: true, want: "killed"},
		"only the channel closes":         {leave: func(_ net.Conn, ch ssh.Channel) { _ = ch.Close() }, want: "killed", stays: true},
		"ssh is killed, its master stays": {leave: func(_ net.Conn, ch ssh.Channel) { _ = ch.CloseWrite(); _ = ch.Close() }, want: "killed", stays: true},
	} {
		t.Run(name, func(t *testing.T) {
			s := newService(t)
			close(s.finish)
			raw, cl := s.login(t)
			ch, status := s.run(t, cl, false, c.silent)
			if !c.none {
				_, _ = io.WriteString(ch, "a dump")
				s.hear(t, "a dump")
				_, _ = io.ReadFull(ch, make([]byte, len("a dump"))) // it has answered, as psql does after each statement
			}
			c.leave(raw, ch)
			s.hear(t, c.want)
			end := s.end(t)
			if whole := c.want == "end of input"; whole && end["exitCode"] != int32(0) || whole == (end["reason"] != nil) {
				t.Errorf("the audit log says %v", end)
			} else if whole && <-status != 0 {
				t.Error("the client got no exit status 0")
			}
			if c.stays {
				ses, err := cl.NewSession()
				if err != nil {
					t.Fatal(err)
				}
				ses.Stdin = strings.NewReader("another")
				if err := ses.Run("psql -1"); err != nil {
					t.Error("the next command on the connection:", err)
				}
				s.hear(t, "another", "end of input")
			}
		})
	}
}

type broken struct{ ssh.Channel }

func (broken) SendRequest(string, bool, []byte) (bool, error) { return false, io.EOF }

// In TestInputEnds a broken channel also ends the command from the other side at the same moment, which hides it
// when this answer is wrong.
func TestStillThere(t *testing.T) {
	if stillThere(broken{}, time.Minute) {
		t.Error("a client whose channel is broken counts as there")
	}
}

// TestLeave: a command that has all of its input goes on without its client, and a terminal does not.
func TestLeave(t *testing.T) {
	s := newService(t)
	_, cl := s.login(t)
	ch, _ := s.run(t, cl, false, false)
	_, _ = io.WriteString(ch, "a dump")
	_ = ch.CloseWrite()
	s.hear(t, "a dump", "end of input")
	_ = ch.Close()
	tty, _ := s.run(t, cl, true, false)
	_, _ = io.WriteString(tty, "vi")
	s.hear(t, "vi")
	_, _ = io.ReadFull(tty, make([]byte, len("vi")))
	_ = tty.Close()
	for got := ""; got != "hung up"; {
		select {
		case got = <-s.says:
			if got == "killed" {
				t.Fatal("the command was ended")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the terminal runs on")
		}
	}
	s.end(t) // the terminal's
	close(s.finish)
	if end := s.end(t); end["exitCode"] != int32(0) {
		t.Errorf("the command ended with %v", end)
	}
}

// TestKeepalive: a client hears from the gateway (what for: TestInputOpenSSH, a shared connection), and one that
// nobody uses is closed all the same.
func TestKeepalive(t *testing.T) {
	s := newService(t, [2]string{"sshgw.idle_timeout", "1s"})
	raw, _, _, reqs := s.dial(t)
	late := time.AfterFunc(10*time.Second, func() { _ = raw.Close() })
	n := 0
	for r := range reqs { // ends with the connection
		if r.Type != "keepalive@openssh.com" || r.WantReply {
			t.Errorf("%+v", r)
		}
		n++
	}
	if !late.Stop() || n < 3 {
		t.Errorf("closed late, or too few: %d", n)
	}
}

// TestUploadEnds: a file is whole when its client closes it, and never because the connection or the channel broke.
func TestUploadEnds(t *testing.T) {
	for name, c := range map[string]struct {
		leave func(raw net.Conn, sc *sftp.Client, f *sftp.File)
		want  string
	}{
		"closed":                {func(_ net.Conn, _ *sftp.Client, f *sftp.File) { _ = f.Close() }, "a whole file"},
		"the channel ends":      {func(_ net.Conn, sc *sftp.Client, _ *sftp.File) { _ = sc.Close() }, "half a file"},
		"the connection breaks": {func(raw net.Conn, _ *sftp.Client, _ *sftp.File) { _ = raw.Close() }, "half a file"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newService(t)
			raw, cl := s.login(t)
			sc, err := sftp.NewClient(cl)
			if err != nil {
				t.Fatal(err)
			}
			f, err := sc.Create("/data/dump.sql")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(f, "a dump"); err != nil {
				t.Fatal(err)
			}
			s.hear(t, "a dump")
			c.leave(raw, sc, f)
			s.hear(t, c.want)
		})
	}
}

// TestInputOpenSSH is TestInputEnds with the ssh that people have, also over a shared connection. Its master
// says that one of its clients was killed only when anything else happens there, which is the keepalive.
func TestInputOpenSSH(t *testing.T) {
	bin, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("no ssh on this machine")
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "ssh") // t.TempDir is too long for a socket on macOS
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	key := filepath.Join(dir, "key")
	if err := os.WriteFile(key, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newService(t)
	s.known = signer.PublicKey()
	close(s.finish)
	_, port, _ := net.SplitHostPort(s.addr)
	ssh := func(args ...string) *exec.Cmd {
		c := exec.Command(bin, append([]string{"-F", "none", "-i", key, "-p", port, "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes",
			"-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=" + filepath.Join(dir, "known"), "-o", "LogLevel=ERROR"}, args...)...)
		c.Stderr = os.Stderr
		return c
	}
	const host = "db.production@127.0.0.1"
	try := func(t *testing.T, args ...string) {
		whole := ssh(append(args, host, "psql -1")...)
		whole.Stdin = strings.NewReader("a dump")
		if err := whole.Run(); err != nil {
			t.Fatal(err)
		}
		s.hear(t, "a dump", "end of input")

		half := ssh(append(args, host, "psql -1")...)
		in, err := half.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := half.Start(); err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(in, "a dump")
		s.hear(t, "a dump")
		_ = half.Process.Kill()
		s.hear(t, "killed")
		_ = half.Wait()
	}
	t.Run("its own connection", func(t *testing.T) { try(t) })
	t.Run("a shared connection", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("ssh shares no connections on Windows")
		}
		sock := filepath.Join(dir, "s")
		master := ssh("-M", "-S", sock, "-N", host)
		if err := master.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = master.Process.Kill(); _ = master.Wait() })
		for range 200 {
			if _, err := os.Stat(sock); err == nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		try(t, "-S", sock)
		try(t, "-S", sock) // the connection is still there
	})
}
