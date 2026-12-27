package terminal

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
)

// box is a container on a backend that lets a program run on when its caller leaves. A terminal
// in it ends as end says (nil: never); hung gets the ids that are hung up.
type box struct {
	containerv1connect.UnimplementedContainerServiceHandler
	end  func(*connect.BidiStream[containerv1.ExecRequest, containerv1.ExecResponse]) error
	ids  chan string
	hung chan string
}

func (b *box) Exec(ctx context.Context, st *connect.BidiStream[containerv1.ExecRequest, containerv1.ExecResponse]) error {
	m, err := st.Receive()
	if err != nil {
		return err
	}
	switch start := m.GetStart(); {
	case start.Tty:
		b.ids <- start.Env[idVar]
		if b.end != nil {
			return b.end(st)
		}
		<-ctx.Done()
		return ctx.Err()
	case len(start.Command) == 5 && start.Command[2] == hangUpScript:
		b.hung <- start.Command[4]
	}
	return st.Send(exitCode(0))
}

func exitCode(n int32) *containerv1.ExecResponse {
	return &containerv1.ExecResponse{Msg: &containerv1.ExecResponse_ExitCode{ExitCode: n}}
}

// A shell that Kild leaves is ended in its container too, whatever the backend does: Docker lets it
// run on, with all a guest started in it. One that ended by itself is not looked for, and one whose
// connection broke (a VM that is saved) is left alone.
func TestHangUp(t *testing.T) {
	type stream = *connect.BidiStream[containerv1.ExecRequest, containerv1.ExecResponse]
	for name, c := range map[string]struct {
		end  func(stream) error
		hung bool
	}{
		"Kild ends it":        {nil, true},
		"it exits":            {func(st stream) error { return st.Send(exitCode(0)) }, false},
		"the backend lost it": {func(st stream) error { return st.Send(exitCode(-1)) }, true},
		"the stream breaks":   {func(stream) error { return errors.New("the VM is being saved") }, false},
	} {
		t.Run(name, func(t *testing.T) {
			b := &box{end: c.end, ids: make(chan string, 1), hung: make(chan string, 1)}
			_, h := containerv1connect.NewContainerServiceHandler(b)
			srv := httptest.NewUnstartedServer(h)
			srv.EnableHTTP2 = true
			srv.StartTLS()
			defer srv.Close()
			m := NewManager(Options{Config: config.NewResolver(config.NewMemStore(), nil)})
			s, err := m.Start(t.Context(), StartParams{Owner: "usr_ana", Shell: "/bin/sh", Workload: &Workload{
				Backend: containerv1connect.NewContainerServiceClient(srv.Client(), srv.URL), Caps: &containerv1.Capabilities{ExecTty: true}}})
			if err != nil {
				t.Fatal(err)
			}
			id := <-b.ids
			if c.end != nil {
				<-s.gone
			}
			m.Close() // returns when the shell is gone, so that a restart leaves none
			select {
			case got := <-b.hung:
				if !c.hung || got != id || id == "" {
					t.Errorf("%q was hung up, the shell has %q", got, id)
				}
			default:
				if c.hung {
					t.Error("the shell runs on")
				}
			}
		})
	}
}

// Of all that has the id only the terminal's own program is ended, first gently.
func TestHangUpScript(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh on this machine")
	}
	proc := filepath.ToSlash(t.TempDir())
	for pid, p := range map[string][2]string{
		"1":  {"(node) S 0 1 1 0", "PATH=/bin\x00"},                                         // the service
		"7":  {"(a) sh) S 0 7 7 34816", "TERM=xterm\x00KEY=a\nb\x00" + idVar + "=sh_1\x00"}, // the terminal
		"8":  {"(bash) S 0 8 8 34817", idVar + "=sh_2\x00"},                                 // somebody else's
		"9":  {"(vim) S 7 9 7 34816", idVar + "=sh_1\x00"},                                  // runs in it
		"12": {"(zsh) S 11 12 12 34818", idVar + "=sh_1\x00"},                               // in a tmux that was started in it
	} {
		dir := filepath.Join(proc, pid)
		if err := errors.Join(os.Mkdir(dir, 0o755), os.WriteFile(filepath.Join(dir, "stat"), []byte(pid+" "+p[0]+" -1\n"), 0o600),
			os.WriteFile(filepath.Join(dir, "environ"), []byte(p[1]), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	script := `kill() { echo "$@"; }; sleep() { :; }; ` + strings.ReplaceAll(hangUpScript, "/proc", proc)
	for id, want := range map[string]string{"sh_1": "-HUP 7\n-KILL 7\n", "sh_3": ""} {
		out, err := exec.Command(sh, "-c", script, "sh", id).Output()
		if err != nil || string(out) != want {
			t.Errorf("%s: %q, %v", id, out, err)
		}
	}
}
