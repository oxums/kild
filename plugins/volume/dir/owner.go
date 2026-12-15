package dir

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"syscall"
	"time"

	"connectrpc.com/connect"

	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

// SetOwner is "Fix volume permissions" (D71): every entry of the volume goes
// to uid:gid. Kubernetes does the same walk for fsGroup on every mount; Kild
// only does it when asked, for volumes made before volume initialisation or
// filled by another image.
func (d *driver) SetOwner(ctx context.Context, req *connect.Request[volumev1.SetOwnerRequest], stream *connect.ServerStream[volumev1.SetOwnerResponse]) error {
	c, root, err := d.state()
	if err != nil {
		return err
	}
	d.mu.Lock()
	m, err := d.load(root, req.Msg.VolumeId)
	d.mu.Unlock()
	if err != nil {
		return err
	}
	return ChownTree(ctx, DataPath(root, m.VolumeID), req.Msg.Uid, req.Msg.Gid, time.Duration(c.SetOwnerProgressMs)*time.Millisecond, stream.Send)
}

// ChownTree gives dir and everything under it to uid:gid, sending progress
// every `every` (0: only the last message, with done set). It never follows a
// symbolic link: the walk goes through an os.Root opened at dir, so a link,
// or a directory swapped for one by a running workload mid-walk, can't lead
// outside the volume, and links themselves are changed with lchown. Entries
// already owned by uid:gid are left alone, so a second run is cheap. Linux
// clears set-user-ID and set-group-ID bits on chown; they are not restored
// (a data volume has no business holding set-ID programs).
func ChownTree(ctx context.Context, dir string, uid, gid uint32, every time.Duration, send func(*volumev1.SetOwnerResponse) error) error {
	if uid == math.MaxUint32 || gid == math.MaxUint32 {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("uid and gid must be below 4294967295 (-1 means \"leave unchanged\" to chown)"))
	}
	if !ownersSupported {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("changing file owners needs a Linux (or other Unix) host: volumes keep the owner they have here. "+
			"On a real node this runs under the kild agent, as root"))
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("open the volume's data at %s: %w", dir, err))
	}
	defer func() { _ = r.Close() }()
	res := &volumev1.SetOwnerResponse{}
	_ = fs.WalkDir(r.FS(), ".", func(string, fs.DirEntry, error) error { // a count first, for the progress share
		res.FilesTotal++
		return ctx.Err()
	})
	last := time.Now()
	err = fs.WalkDir(r.FS(), ".", func(p string, de fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil { // vanished, or a directory that can't be read: count it and go on
			res.Skipped++
			return nil
		}
		res.FilesDone++
		if info, err := r.Lstat(p); err == nil {
			if u, g, ok := ownerOf(info); ok && u == uid && g == gid {
				return nil
			}
		}
		switch err := r.Lchown(p, int(uid), int(gid)); {
		case errors.Is(err, fs.ErrNotExist):
			res.Skipped++
		case errors.Is(err, syscall.EPERM) || errors.Is(err, fs.ErrPermission):
			return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("not allowed to change the owner of %s in the volume (%w). "+
				"The volume driver must run as root: it does under the kild agent; a driver in the server process can't do this", p, err))
		case err != nil:
			return connect.NewError(connect.CodeInternal, fmt.Errorf("change the owner of %s in the volume: %w", p, err))
		default:
			res.Changed++
		}
		if every > 0 && time.Since(last) >= every {
			last = time.Now()
			return send(res)
		}
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return connect.NewError(connect.CodeDeadlineExceeded, fmt.Errorf("stopped after %d of %d files: %w. Run it again: files already done are skipped", res.FilesDone, res.FilesTotal, ctx.Err()))
		}
		return err
	}
	res.Done = true
	return send(res)
}
