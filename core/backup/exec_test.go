package backup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"testing"
	"testing/iotest"
	"time"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
)

var errWhole = errors.New("close_stdin came")

// chatty is a command that prints before it has read its input.
type chatty struct {
	containerv1connect.UnimplementedContainerServiceHandler
	ended chan error
}

func (c chatty) Exec(_ context.Context, st *connect.BidiStream[containerv1.ExecRequest, containerv1.ExecResponse]) error {
	if err := st.Send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_Stderr{Stderr: []byte("NOTICE\n")}}); err != nil {
		return err
	}
	for {
		m, err := st.Receive()
		if m.GetCloseStdin() {
			err = errWhole
		}
		if err != nil {
			c.ended <- err
			return nil
		}
	}
}

// Input that breaks off ends the call, and the command never takes it for a
// complete one, also when it already printed something.
func TestExecBrokenInput(t *testing.T) {
	h := chatty{ended: make(chan error, 2)}
	_, handler := containerv1connect.NewContainerServiceHandler(h)
	srv := httptest.NewUnstartedServer(handler)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	client := containerv1connect.NewContainerServiceClient(srv.Client(), srv.URL)
	broken := errors.New("the backup is corrupt")
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	for name, c := range map[string]struct {
		in   io.Reader
		stop time.Duration
		want error
	}{
		"corrupt":  {io.MultiReader(bytes.NewReader(make([]byte, 100<<10)), iotest.ErrReader(broken)), time.Minute, broken},
		"canceled": {pr, 300 * time.Millisecond, context.DeadlineExceeded},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), c.stop)
			defer cancel()
			printed := make(chan struct{}, 1)
			in := io.Reader(c.in)
			if name == "corrupt" { // only once the answer has begun
				in = io.MultiReader(readerFunc(func([]byte) (int, error) { <-printed; return 0, io.EOF }), c.in)
			}
			done := make(chan error, 1)
			go func() {
				_, err := execIn(ctx, client, "h", "cat", nil, in, nil, func(string) { printed <- struct{}{} })
				done <- err
			}()
			select {
			case err := <-done:
				if !errors.Is(err, c.want) && connect.CodeOf(err) != connect.CodeDeadlineExceeded {
					t.Fatalf("got %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the call hangs")
			}
			select {
			case err := <-h.ended:
				if errors.Is(err, errWhole) {
					t.Fatal("the command saw a complete input")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the command still runs")
			}
		})
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }
