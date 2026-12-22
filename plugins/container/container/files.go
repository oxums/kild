package container

import (
	"context"
	"errors"
	"fmt"
	"net"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
	"github.com/lu2000luk/kild/sdk/go/fsroot"
	"github.com/lu2000luk/kild/sdk/go/portfwd"
)

// The file calls work on /proc/<pid>/root of the workload's main process:
// the kernel resolves it in the workload's mount namespace, so volumes and
// file mounts show where the workload sees them, and no shell is needed.

func (b *backend) pid(ctx context.Context, handle string) (uint32, error) {
	_, t, err := b.task(ctx, handle)
	if err != nil {
		return 0, err
	}
	if t == nil {
		return 0, errNotRunning(handle)
	}
	pid := t.Pid()
	if pid == 0 {
		return 0, errNotRunning(handle)
	}
	return pid, nil
}

func (b *backend) openTree(ctx context.Context, handle string) (*fsroot.Tree, error) {
	pid, err := b.pid(ctx, handle)
	if err != nil {
		return nil, err
	}
	return fsroot.Open(fmt.Sprintf("/proc/%d/root", pid), fsroot.Options{Special: fsroot.WorkloadSpecial})
}

func (b *backend) Files(ctx context.Context, req *connect.Request[filesv1.FilesRequest]) (*connect.Response[filesv1.FilesResponse], error) {
	if b.fl.VM != nil {
		if err := b.vmRunning(ctx, req.Msg.Target); err != nil {
			return nil, err
		}
		res, err := b.fl.VM.Files(ctx, req.Msg)
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(res), nil
	}
	if b.fl.ExecFiles {
		return b.execFiles(ctx, req)
	}
	return fsroot.Files(ctx, b.openTree, req)
}

func (b *backend) ReadFile(ctx context.Context, req *connect.Request[filesv1.ReadFileRequest], stream *connect.ServerStream[filesv1.ReadFileResponse]) error {
	if b.fl.VM != nil {
		return b.vmReadFile(ctx, req.Msg, stream)
	}
	if b.fl.ExecFiles {
		return b.execReadFile(ctx, req, stream)
	}
	return fsroot.ReadFile(ctx, b.openTree, req, stream)
}

func (b *backend) WriteFile(ctx context.Context, stream *connect.ClientStream[filesv1.WriteFileRequest]) (*connect.Response[filesv1.WriteFileResponse], error) {
	if b.fl.VM != nil {
		return b.vmWriteFile(ctx, stream)
	}
	if b.fl.ExecFiles {
		return b.execWriteFile(ctx, stream)
	}
	return fsroot.WriteFile(ctx, b.openTree, stream)
}

// PortForward dials from inside the workload's network namespace, so the
// target is whatever the workload itself reaches (its own ports, the
// environment's .internal names), and nothing the host alone could.
func (b *backend) PortForward(ctx context.Context, stream *connect.BidiStream[containerv1.PortForwardRequest, containerv1.PortForwardResponse]) error {
	first, err := stream.Receive()
	if err != nil {
		return err
	}
	start := first.GetStart()
	if start == nil || start.Port == 0 || start.Port > 65535 {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("the first PortForward message must be start with a port (1-65535)"))
	}
	pid, err := b.pid(ctx, start.Handle)
	if err != nil {
		return err
	}
	dial := func() (net.Conn, error) { return dialInWorkload(ctx, pid, start.Host, start.Port) }
	if b.fl.VM != nil {
		dial = func() (net.Conn, error) { return b.fl.VM.Dial(ctx, start.Handle, start.Host, start.Port) }
	}
	conn, err := dial()
	if err != nil {
		return err
	}
	return portfwd.Pipe(ctx, conn, stream)
}
