package container

import (
	"context"
	"fmt"
	"strings"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/dustin/go-humanize"
	"github.com/opencontainers/image-spec/identity"
)

// copyProgress writes a deploy-log line every `every` while containerd copies
// an image's files for a user namespace (WithUserNSRemappedSnapshot reports no
// progress of its own). The copy is the active "<id>-remap" snapshot on top of
// the image's chain; its disk usage against the image's unpacked size gives
// the share done. Call stop when the copy ends.
func (b *backend) copyProgress(ctx context.Context, handle string, cl *containerd.Client, snapshotter string, img containerd.Image, every time.Duration) (stop func()) {
	if every <= 0 {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		start := time.Now()
		sn := cl.SnapshotService(snapshotter)
		chain, total := "", int64(0)
		if diffs, err := img.RootFS(ctx); err == nil {
			chain = identity.ChainID(diffs).String()
			// The unpacked size in this snapshotter: each layer's committed snapshot
			// holds its own diff. (img.Usage counts the compressed blobs when its
			// snapshot lookup misses this snapshotter, which made "3.6 GiB of 1.1 GiB".)
			for _, id := range identity.ChainIDs(diffs) {
				if u, err := sn.Usage(ctx, id.String()); err == nil {
					total += u.Size
				}
			}
		}
		if total <= 0 {
			total, _ = img.Usage(ctx, containerd.WithSnapshotUsage())
		}
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			copied := int64(-1)
			if chain != "" {
				_ = sn.Walk(ctx, func(ctx context.Context, info snapshots.Info) error {
					if info.Kind == snapshots.KindActive && info.Parent == chain && strings.HasSuffix(info.Name, "-remap") {
						if u, err := sn.Usage(ctx, info.Name); err == nil {
							copied = max(copied, u.Size)
						}
					}
					return nil
				})
			}
			b.sysLog(handle, copyNote(time.Since(start), copied, total))
		}
	}()
	return func() { cancel(); <-done }
}

// copyNote is one progress line; copied < 0 or total <= 0 means unknown.
func copyNote(elapsed time.Duration, copied, total int64) string {
	s := "still copying the image's files (" + elapsed.Round(time.Second).String()
	switch {
	case copied >= 0 && total > 0 && copied <= total:
		pct := min(copied*100/total, 99)                                                                                 // it ends when containerd says so, not at 100%
		s += fmt.Sprintf(", about %s of %s, %d%%", humanize.IBytes(uint64(copied)), humanize.IBytes(uint64(total)), pct) //nolint:gosec // sizes are positive
	case copied >= 0:
		s += ", " + humanize.IBytes(uint64(copied)) + " so far" //nolint:gosec // positive; past the estimate, a share would be wrong
	case total > 0:
		s += ", image is " + humanize.IBytes(uint64(total)) //nolint:gosec // positive
	}
	return s + ")"
}
