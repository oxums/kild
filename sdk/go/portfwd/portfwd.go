// Package portfwd carries a kild.container.v1 PortForward stream over a
// dialled connection, for container backends.
package portfwd

import (
	"context"
	"errors"
	"io"
	"net"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Pipe copies between a dialled connection and a PortForward stream until
// either side ends; container backends share it.
func Pipe(ctx context.Context, conn net.Conn, stream *connect.BidiStream[containerv1.PortForwardRequest, containerv1.PortForwardResponse]) error {
	defer func() { _ = conn.Close() }()
	if err := stream.Send(&containerv1.PortForwardResponse{Msg: &containerv1.PortForwardResponse_Connected{Connected: true}}); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()
	go func() { // client → workload
		defer cancel()
		for {
			msg, err := stream.Receive()
			if err != nil {
				return
			}
			if msg.GetCloseWrite() {
				if cw, ok := conn.(interface{ CloseWrite() error }); ok {
					_ = cw.CloseWrite()
				}
				continue
			}
			if _, err := conn.Write(msg.GetData()); err != nil {
				return
			}
		}
	}()
	buf := make([]byte, 32<<10)
	for {
		n, err := conn.Read(buf)
		if n > 0 {
			if serr := stream.Send(&containerv1.PortForwardResponse{Msg: &containerv1.PortForwardResponse_Data{Data: append([]byte(nil), buf[:n]...)}}); serr != nil {
				return serr
			}
		}
		if errors.Is(err, io.EOF) || ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return nil //nolint:nilerr // the connection closed: the stream ends normally
		}
	}
}
