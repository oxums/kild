package portfwd

import (
	"context"
	"errors"
	"fmt"
	"io"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
)

// Stream is the client's side of a PortForward call that is connected.
type Stream = connect.BidiStreamForClient[containerv1.PortForwardRequest, containerv1.PortForwardResponse]

// Open connects to a port on the loopback of a running workload. The stream
// outlives ctx, which only bounds the dial; reset ends it at once.
func Open(ctx context.Context, c containerv1connect.ContainerServiceClient, handle string, port uint32) (*Stream, func(), error) {
	st, reset, err := open(ctx, c, &containerv1.PortForwardStart{Handle: handle, Port: port})
	if err != nil {
		return nil, nil, fmt.Errorf("connect to port %d inside the container: %w", port, err)
	}
	return st, reset, nil
}

// OpenDisplay is Open for one connection to the screen of a virtual machine.
func OpenDisplay(ctx context.Context, c containerv1connect.ContainerServiceClient, handle string) (*Stream, func(), error) {
	st, reset, err := open(ctx, c, &containerv1.PortForwardStart{Handle: handle, Display: true})
	if err != nil {
		return nil, nil, fmt.Errorf("connect to the machine's screen: %w", err)
	}
	return st, reset, nil
}

func open(ctx context.Context, c containerv1connect.ContainerServiceClient, start *containerv1.PortForwardStart) (*Stream, func(), error) {
	sctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	st := c.PortForward(sctx) // not a named result: reset may still run after the return has set those to nil
	// Cancelling is not enough: net/http looks at the context of a running
	// HTTP/2 request only once its body ended, and the workload would keep a
	// connection that is still open. CloseResponse resets the stream.
	reset := func() { cancel(); _ = st.CloseResponse() }
	stop := context.AfterFunc(ctx, reset)
	err := st.Send(&containerv1.PortForwardRequest{Msg: &containerv1.PortForwardRequest_Start{Start: start}})
	if err == nil || errors.Is(err, io.EOF) { // on EOF Receive says why
		var first *containerv1.PortForwardResponse
		if first, err = st.Receive(); err == nil && !first.GetConnected() {
			err = errors.New("the container backend did not connect")
		}
	}
	if !stop() || err != nil {
		reset()
		if err == nil {
			err = context.Cause(ctx)
		}
		return nil, nil, err
	}
	return st, reset, nil
}
