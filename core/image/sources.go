package image

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/containerd/containerd/v2/core/remotes"
	remoteserrors "github.com/containerd/containerd/v2/core/remotes/errors"
	"github.com/containerd/errdefs"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// Sources is where layers of an image are from, beside the registry the image is
// in (Smart layer transfer, D506): a base image's at docker.io. They are asked for
// there first, without the login of the image, and come from the image's own
// registry when that does not work. A layer is what its digest says, whoever sent it.
type Sources struct {
	Layers map[string]string // digest to repository: "docker.io/library/alpine"
	Wait   time.Duration     // nothing came for this long: the image's own registry has it
	Retry  time.Duration     // and the others are then left alone for this long
}

var errQuiet = errors.New("nothing arrived from it for a while")

// away is the registries that did not answer from this machine, and until when they are left alone.
type away struct {
	mu    sync.Mutex
	until map[string]time.Time
}

func (a *away) is(host string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return time.Now().Before(a.until[host])
}

func (a *away) set(host string, d time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.until == nil {
		a.until = map[string]time.Time{}
	}
	a.until[host] = time.Now().Add(d)
}

// sourced is the image's own registry, with from for some of its layers.
type sourced struct {
	remotes.Resolver
	s    *Service
	from *Sources
	came func(dg, host string) // the layer comes from host, "" for the image's own registry
}

func (r sourced) Fetcher(ctx context.Context, ref string) (remotes.Fetcher, error) {
	own, err := r.Resolver.Fetcher(ctx, ref)
	if err != nil {
		return nil, err
	}
	return remotes.FetcherFunc(func(ctx context.Context, d ocispec.Descriptor) (io.ReadCloser, error) {
		repo := r.from.Layers[d.Digest.String()]
		host, _, _ := strings.Cut(repo, "/")
		if repo == "" || r.s.away.is(host) {
			return own.Fetch(ctx, d)
		}
		b := &twoWays{r: r, host: host, dg: d.Digest, size: d.Size, pull: ctx}
		b.own = func() (io.ReadCloser, error) { return own.Fetch(ctx, d) }
		b.first = func(ctx context.Context) (io.ReadCloser, error) {
			f, err := r.s.resolver(ctx, nil).Fetcher(ctx, repo)
			if err != nil {
				return nil, err
			}
			d := d
			d.URLs = nil
			return f.Fetch(ctx, d)
		}
		b.ctx, b.cancel = context.WithCancelCause(ctx)
		return b, nil
	}), nil
}

// within is s with a wait that is over before the pull counts as stalled.
func (s *Sources) within(stall time.Duration) *Sources {
	out := *s
	if stall > 0 && out.Wait > stall/2 {
		out.Wait = stall / 2
	}
	return &out
}

// answered: the registry works, it only does not have this layer for us (any more).
func answered(err error) bool {
	var st remoteserrors.ErrUnexpectedStatus
	return errdefs.IsNotFound(err) || errors.As(err, &st) && (st.StatusCode == http.StatusUnauthorized || st.StatusCode == http.StatusForbidden)
}

// twoWays reads a layer where it is from, and goes on at the image's own registry,
// from the same byte, when that breaks off.
type twoWays struct {
	r      sourced
	host   string
	dg     digest.Digest
	size   int64
	first  func(context.Context) (io.ReadCloser, error)
	own    func() (io.ReadCloser, error)
	pull   context.Context
	ctx    context.Context // of first, a part of pull
	cancel context.CancelCauseFunc

	rc   io.ReadCloser // what is read now
	off  int64
	told bool // that it comes from first
	back bool // it is the own registry's turn
}

func (b *twoWays) open() (err error) {
	if b.rc != nil {
		return nil
	}
	if b.back {
		b.rc, err = b.own()
	} else {
		b.rc, err = b.first(b.ctx)
	}
	if err != nil || b.off == 0 {
		return err
	}
	s, ok := b.rc.(io.Seeker)
	if !ok {
		return errors.New("this layer cannot be read from the middle")
	}
	_, err = s.Seek(b.off, io.SeekStart)
	return err
}

func (b *twoWays) Read(p []byte) (int, error) {
	for {
		stop := func() bool { return true }
		if !b.back {
			stop = time.AfterFunc(b.r.from.Wait, func() { b.cancel(errQuiet) }).Stop
		}
		err := b.open()
		n := 0
		if err == nil {
			n, err = b.rc.Read(p)
		}
		stop()
		if n > 0 && !b.back && !b.told {
			b.told = true
			b.r.came(b.dg.String(), b.host)
		}
		b.off += int64(n)
		if b.back || err == nil || err == io.EOF && b.off >= b.size || b.pull.Err() != nil {
			return n, err
		}
		if !answered(err) {
			b.r.s.away.set(b.host, b.r.from.Retry)
		}
		b.r.came(b.dg.String(), "")
		_ = b.close()
		b.back = true
		if n > 0 {
			return n, nil
		}
	}
}

func (b *twoWays) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		off += b.off
	case io.SeekEnd:
		off += b.size
	}
	if off < 0 {
		return 0, errors.New("before the start of the layer")
	}
	if off != b.off {
		_ = b.close()
		b.off = off
	}
	return off, nil
}

func (b *twoWays) close() error {
	if b.rc == nil {
		return nil
	}
	err := b.rc.Close()
	b.rc = nil
	return err
}

func (b *twoWays) Close() error {
	defer b.cancel(nil)
	return b.close()
}
