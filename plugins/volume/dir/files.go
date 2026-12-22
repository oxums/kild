package dir

import (
	"context"
	"fmt"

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

// changeFiles runs fn, which writes to a volume's files, unless the volume is closed.
func (d *driver) changeFiles(id string, fn func() error) error {
	if err := d.isOpen(id); err != nil {
		return err
	}
	if err := fn(); err != nil {
		return err
	}
	return d.stayedOpen(id)
}

func (d *driver) isOpen(id string) error {
	_, root, err := d.state()
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	m, err := d.load(root, id)
	if err != nil {
		return err
	}
	return m.ClosedErr()
}

// stayedOpen is asked after a change: what was written once the volume was
// closed is not in the copy on the other machine, and must not be reported as
// saved.
func (d *driver) stayedOpen(id string) error {
	if err := d.isOpen(id); err != nil {
		return connect.NewError(connect.CodeAborted, fmt.Errorf("the volume was closed while its files were changed, so the change may be missing on the machine it moves to. Do it again there: %w", err))
	}
	return nil
}

func (d *driver) Files(ctx context.Context, req *connect.Request[filesv1.FilesRequest]) (res *connect.Response[filesv1.FilesResponse], err error) {
	switch req.Msg.Op.(type) {
	case *filesv1.FilesRequest_List, *filesv1.FilesRequest_Stat, nil:
		return fsroot.Files(ctx, d.openTree, req)
	}
	err = d.changeFiles(req.Msg.Target, func() (err error) {
		res, err = fsroot.Files(ctx, d.openTree, req)
		return err
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (d *driver) ReadFile(ctx context.Context, req *connect.Request[filesv1.ReadFileRequest], stream *connect.ServerStream[filesv1.ReadFileResponse]) error {
	return fsroot.ReadFile(ctx, d.openTree, req, stream)
}

func (d *driver) WriteFile(ctx context.Context, stream *connect.ClientStream[filesv1.WriteFileRequest]) (*connect.Response[filesv1.WriteFileResponse], error) {
	id := ""
	res, err := fsroot.WriteFile(ctx, func(ctx context.Context, target string) (*fsroot.Tree, error) {
		id = target
		if err := d.isOpen(id); err != nil {
			return nil, err
		}
		return d.openTree(ctx, id)
	}, stream)
	if err == nil {
		err = d.stayedOpen(id)
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}
