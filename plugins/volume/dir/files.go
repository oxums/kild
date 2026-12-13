package dir

import (
	"context"

	"connectrpc.com/connect"

	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
	"github.com/lu2000luk/kild/sdk/go/fsroot"
)

// The file calls work on a volume's data directory, attached or not: "/" is
// what a workload sees at its mount path.

func (d *driver) openTree(_ context.Context, id string) (*fsroot.Tree, error) {
	_, root, err := d.state()
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	_, err = d.load(root, id)
	d.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return fsroot.Open(DataPath(root, id), fsroot.Options{})
}

func (d *driver) Files(ctx context.Context, req *connect.Request[filesv1.FilesRequest]) (*connect.Response[filesv1.FilesResponse], error) {
	return fsroot.Files(ctx, d.openTree, req)
}

func (d *driver) ReadFile(ctx context.Context, req *connect.Request[filesv1.ReadFileRequest], stream *connect.ServerStream[filesv1.ReadFileResponse]) error {
	return fsroot.ReadFile(ctx, d.openTree, req, stream)
}

func (d *driver) WriteFile(ctx context.Context, stream *connect.ClientStream[filesv1.WriteFileRequest]) (*connect.Response[filesv1.WriteFileResponse], error) {
	return fsroot.WriteFile(ctx, d.openTree, stream)
}
