package link

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
)

type echo struct {
	containerv1connect.UnimplementedContainerServiceHandler
}

// Exec sends back what it gets, message by message.
func (echo) Exec(_ context.Context, s *connect.BidiStream[containerv1.ExecRequest, containerv1.ExecResponse]) error {
	for {
		m, err := s.Receive()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := s.Send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_Stdout{Stdout: m.GetStdin()}}); err != nil {
			return err
		}
	}
}

// A terminal needs both directions at once over the reversed connection: every
// answer arrives while the request is still open.
func TestTunnelCarriesTwoWayStreams(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	served := make(chan error, 1)
	go func() { // the node: it dials, and serves
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			served <- err
			return
		}
		mux := http.NewServeMux()
		mux.Handle(containerv1connect.NewContainerServiceHandler(echo{}))
		served <- Serve(ctx, c, mux, 2*time.Second, 100)
	}()
	raw, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	cc, err := NewClient(ctx, raw, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	cl := containerv1connect.NewContainerServiceClient(doer{cc}, "http://node")
	st := cl.Exec(ctx)
	big := bytes.Repeat([]byte("kild"), 100_000)
	for i, in := range [][]byte{[]byte("ls\n"), big, []byte("exit\n")} {
		if err := st.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Stdin{Stdin: in}}); err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
		m, err := st.Receive()
		if err != nil {
			t.Fatalf("receive %d: %v", i, err)
		}
		if !bytes.Equal(m.GetStdout(), in) {
			t.Fatalf("message %d came back with %d bytes instead of %d", i, len(m.GetStdout()), len(in))
		}
	}
	_ = st.CloseRequest()
	if _, err := st.Receive(); !errors.Is(err, io.EOF) {
		t.Fatalf("after closing: %v", err)
	}
	_ = st.CloseResponse()
	time.Sleep(2500 * time.Millisecond) // longer than the silence limit: pings keep an idle connection open
	if cc.Err() != nil {
		t.Fatalf("an idle connection died: %v", cc.Err())
	}
	_ = cc.Close()
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("serve: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("the node kept serving a closed connection")
	}
}

type doer struct{ cc *http.ClientConn }

func (d doer) Do(r *http.Request) (*http.Response, error) { return d.cc.RoundTrip(r) }
