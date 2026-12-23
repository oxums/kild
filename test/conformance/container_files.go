//go:build !usercli

package conformance

import (
	"bytes"
	"context"
	"strings"
	"time"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
)

func init() {
	Register("container",
		Scenario{Name: "files", Description: "Files, ReadFile and WriteFile work inside a running workload and stay inside its root", Run: func(t *T) {
			c := containerClient(t)
			caps, err := c.GetCapabilities(t.Context(), connect.NewRequest(&containerv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if !caps.Msg.Capabilities.GetFiles() {
				t.Skipf("no files capability")
			}
			w := apply(t, spec("files"))
			waitState(t, w.Handle, containerv1.WorkloadState_WORKLOAD_STATE_RUNNING)
			checkFiles(t, fileCalls{c.Files, c.ReadFile, c.WriteFile}, w.Handle, "/tmp")
			_, err = c.ReadFile(t.Context(), connect.NewRequest(&filesv1.ReadFileRequest{Target: w.Handle, Path: "/proc/1/environ"}))
			if err == nil { // server streams report errors on the first receive
				rs, _ := c.ReadFile(t.Context(), connect.NewRequest(&filesv1.ReadFileRequest{Target: w.Handle, Path: "/proc/1/environ"}))
				for rs.Receive() {
				}
				err = rs.Err()
			}
			wantCode(t, err, connect.CodePermissionDenied, "reading /proc/1/environ")
		}},
		Scenario{Name: "port-forward", Description: "PortForward reaches a port inside the workload's network", Run: func(t *T) {
			c := containerClient(t)
			caps, err := c.GetCapabilities(t.Context(), connect.NewRequest(&containerv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if !caps.Msg.Capabilities.GetPortForward() {
				t.Skipf("no port_forward capability")
			}
			w := apply(t, spec("portfwd"))
			waitState(t, w.Handle, containerv1.WorkloadState_WORKLOAD_STATE_RUNNING)
			var reply string
			t.Eventually(30*time.Second, "nothing answered HTTP on port 80 through PortForward", func() bool {
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				s := c.PortForward(ctx)
				if s.Send(&containerv1.PortForwardRequest{Msg: &containerv1.PortForwardRequest_Start{Start: &containerv1.PortForwardStart{Handle: w.Handle, Port: 80}}}) != nil {
					return false
				}
				if r, err := s.Receive(); err != nil || !r.GetConnected() {
					return false
				}
				_ = s.Send(&containerv1.PortForwardRequest{Msg: &containerv1.PortForwardRequest_Data{Data: []byte("GET / HTTP/1.0\r\nHost: localhost\r\n\r\n")}})
				var out bytes.Buffer
				for out.Len() < 12 {
					r, err := s.Receive()
					if err != nil {
						break
					}
					out.Write(r.GetData())
				}
				_ = s.CloseRequest()
				_ = s.CloseResponse()
				reply = out.String()
				return strings.HasPrefix(reply, "HTTP/1.")
			})
			s := c.PortForward(t.Context())
			_ = s.Send(&containerv1.PortForwardRequest{Msg: &containerv1.PortForwardRequest_Start{Start: &containerv1.PortForwardStart{Handle: w.Handle}}})
			_, err = s.Receive()
			wantCode(t, err, connect.CodeInvalidArgument, "PortForward without a port")
			_ = s.CloseRequest()
		}},
	)
}
