package conformance

import (
	"bytes"
	"context"
	"io"
	"strings"
	"time"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

// fileCalls are the kild.files.v1 calls of one service (container or volume).
type fileCalls struct {
	files func(context.Context, *connect.Request[filesv1.FilesRequest]) (*connect.Response[filesv1.FilesResponse], error)
	read  func(context.Context, *connect.Request[filesv1.ReadFileRequest]) (*connect.ServerStreamForClient[filesv1.ReadFileResponse], error)
	write func(context.Context) *connect.ClientStreamForClient[filesv1.WriteFileRequest, filesv1.WriteFileResponse]
}

// checkFiles runs the file contract inside dir of target: write, read back
// with an offset, list, rename, refuse escapes, remove.
func checkFiles(t *T, c fileCalls, target, dir string) {
	ctx := t.Context()
	base := strings.TrimSuffix(dir, "/") + "/kild-conf-" + randID()
	do := func(r *filesv1.FilesRequest) (*filesv1.FilesResponse, error) {
		r.Target = target
		res, err := c.files(ctx, connect.NewRequest(r))
		if err != nil {
			return nil, err
		}
		return res.Msg, nil
	}
	_, err := do(&filesv1.FilesRequest{Op: &filesv1.FilesRequest_Mkdir{Mkdir: &filesv1.MkdirOp{Path: base + "/sub", Parents: true}}})
	t.Must(err, "Files mkdir with parents")
	t.Cleanup(func() {
		_, _ = do(&filesv1.FilesRequest{Op: &filesv1.FilesRequest_Remove{Remove: &filesv1.RemoveOp{Path: base, Recursive: true}}})
	})
	ws := c.write(ctx)
	t.Must(ws.Send(&filesv1.WriteFileRequest{Msg: &filesv1.WriteFileRequest_Start{Start: &filesv1.WriteStart{Target: target, Path: base + "/sub/hello.txt", Truncate: true}}}), "WriteFile start")
	for _, chunk := range []string{"hello ", "kild"} {
		t.Must(ws.Send(&filesv1.WriteFileRequest{Msg: &filesv1.WriteFileRequest_Data{Data: []byte(chunk)}}), "WriteFile data")
	}
	wr, err := ws.CloseAndReceive()
	t.Must(err, "WriteFile")
	if wr.Msg.GetInfo().GetSize() != 10 {
		t.Errorf("WriteFile reported size %d, want 10", wr.Msg.GetInfo().GetSize())
	}
	rs, err := c.read(ctx, connect.NewRequest(&filesv1.ReadFileRequest{Target: target, Path: base + "/sub/hello.txt", Offset: 6}))
	t.Must(err, "ReadFile")
	var got bytes.Buffer
	first := true
	for rs.Receive() {
		if first && rs.Msg().GetInfo() == nil {
			t.Errorf("the first ReadFile message carries no info")
		}
		first = false
		got.Write(rs.Msg().GetData())
	}
	if err := rs.Err(); err != nil && err != io.EOF {
		t.Errorf("ReadFile stream: %v", err)
	}
	if got.String() != "kild" {
		t.Errorf("ReadFile from offset 6 returned %q, want \"kild\"", got.String())
	}
	ls, err := do(&filesv1.FilesRequest{Op: &filesv1.FilesRequest_List{List: &filesv1.ListOp{Path: base + "/sub"}}})
	t.Must(err, "Files list")
	if len(ls.Entries) != 1 || ls.Entries[0].Name != "hello.txt" || ls.Entries[0].IsDir {
		t.Errorf("list returned %v, want one file hello.txt", ls.Entries)
	}
	_, err = do(&filesv1.FilesRequest{Op: &filesv1.FilesRequest_Rename{Rename: &filesv1.RenameOp{From: base + "/sub/hello.txt", To: base + "/moved.txt"}}})
	t.Must(err, "Files rename")
	st, err := do(&filesv1.FilesRequest{Op: &filesv1.FilesRequest_Stat{Stat: &filesv1.StatOp{Path: base + "/moved.txt"}}})
	t.Must(err, "Files stat after rename")
	if st.Info.GetSize() != 10 {
		t.Errorf("stat after rename: size %d, want 10", st.Info.GetSize())
	}
	_, err = do(&filesv1.FilesRequest{Op: &filesv1.FilesRequest_Remove{Remove: &filesv1.RemoveOp{Path: base}}})
	wantCode(t, err, connect.CodeFailedPrecondition, "removing a non-empty directory without recursive")
	_, err = do(&filesv1.FilesRequest{Op: &filesv1.FilesRequest_Stat{Stat: &filesv1.StatOp{Path: base + "/nope"}}})
	wantCode(t, err, connect.CodeNotFound, "stat of a missing path")
	// ".." never leaves the root: "/../../x" is "/x".
	esc, err := do(&filesv1.FilesRequest{Op: &filesv1.FilesRequest_Stat{Stat: &filesv1.StatOp{Path: "/../../.." + base + "/moved.txt"}}})
	t.Must(err, "stat through ../ at the root")
	if esc.Info.GetSize() != 10 {
		t.Errorf("/../ resolved somewhere else: %v", esc.Info)
	}
	_, err = do(&filesv1.FilesRequest{Op: &filesv1.FilesRequest_Remove{Remove: &filesv1.RemoveOp{Path: base, Recursive: true}}})
	t.Must(err, "Files remove recursive")
}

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
	Register("volume",
		Scenario{Name: "files", Description: "Files, ReadFile and WriteFile work on a volume that no workload holds", Run: func(t *T) {
			c := volumeClient(t)
			caps, err := c.GetCapabilities(t.Context(), connect.NewRequest(&volumev1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if !caps.Msg.Capabilities.GetFiles() {
				t.Skipf("no files capability")
			}
			v := createVolume(t, "files")
			checkFiles(t, fileCalls{c.Files, c.ReadFile, c.WriteFile}, v.VolumeId, "/")
			_, err = c.Files(t.Context(), connect.NewRequest(&filesv1.FilesRequest{Target: "conf-missing-" + randID(), Op: &filesv1.FilesRequest_List{List: &filesv1.ListOp{Path: "/"}}}))
			wantCode(t, err, connect.CodeNotFound, "listing a missing volume")
		}},
	)
}
