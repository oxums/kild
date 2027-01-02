package image

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/remotes"
	remoteserrors "github.com/containerd/containerd/v2/core/remotes/errors"
	"github.com/containerd/errdefs"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/oxums/kild/core/webhooks/outbound"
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

var (
	errQuiet = errors.New("nothing arrived from it for a while")
	errSlow  = errors.New("it is too slow")
)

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
			f, err := r.s.resolver(ctx, nil, true).Fetcher(ctx, repo)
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

	waited time.Duration // for the last bytes of first, and how many they are
	got    int64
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
	if b.off >= b.size { // one that goes on would fill the disk
		return 0, io.EOF
	}
	p = p[:min(int64(len(p)), b.size-b.off)]
	for {
		stop, start := func() bool { return true }, time.Now()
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
		if !b.back && err == nil && b.slow(int64(n), time.Since(start)) {
			err = errSlow
		}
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

// slow: less came than SourceMinSpeed for as long as a registry may say nothing.
func (b *twoWays) slow(n int64, took time.Duration) bool {
	b.waited, b.got = b.waited+took, b.got+n
	if b.waited < b.r.from.Wait {
		return false
	}
	is := float64(b.got) < b.waited.Seconds()*float64(b.r.s.o.SourceMinSpeed)
	b.waited, b.got = 0, 0
	return is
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

// spoiled says whether a pull failed because a layer came whole and is not what its
// digest says, and then removes it, with what else is left of those that used came from
// elsewhere. containerd goes on after the bytes it has, so every later pull of such a
// layer would fail too, also one of another image. dropped has what was removed for this
// pull before: what is wrong again has its own registry to blame.
func spoiled(ctx context.Context, cs content.IngestManager, layers map[string]blob, used map[string]string, dropped map[string]bool) bool {
	wrong, left := false, []string{}
	for dg, l := range layers {
		if st, err := cs.Status(ctx, "layer-"+dg); err == nil && l.layer { // remotes.MakeRefKey
			_, from := used[dg]
			if st.Offset >= l.size {
				wrong = true
			} else if !from {
				continue
			}
			left = append(left, dg)
		}
	}
	again := false
	for _, dg := range left {
		if wrong && cs.Abort(ctx, "layer-"+dg) == nil {
			delete(used, dg)
			again = again || !dropped[dg]
			dropped[dg] = true
		}
	}
	return again
}

// onInternet has c connect to addresses on the internet only, looked at after DNS and for
// each redirect: whoever wrote a FROM line chose the registry, and this machine's own
// network is none of theirs. A proxy that this machine is set up with is fine.
func onInternet(c *http.Client, host string) error {
	t, ok := c.Transport.(*http.Transport)
	if !ok {
		return errors.New("its connections cannot be checked")
	}
	proxies := map[string]bool{}
	for _, scheme := range []string{"http", "https"} {
		if p, err := http.ProxyFromEnvironment(&http.Request{URL: &url.URL{Scheme: scheme, Host: host}}); err == nil && p != nil {
			port := p.Port()
			if port == "" {
				port = map[string]string{"https": "443", "socks5": "1080", "socks5h": "1080"}[p.Scheme]
			}
			if port == "" {
				port = "80"
			}
			proxies[net.JoinHostPort(p.Hostname(), port)] = true
		}
	}
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		var d net.Dialer
		if !proxies[addr] {
			d.Control = func(_, address string, _ syscall.RawConn) error {
				at, err := netip.ParseAddrPort(address)
				if err == nil && outbound.BlockedBehindNAT64(at.Addr()) {
					err = errors.New(addr + " is not on the internet")
				}
				return err
			}
		}
		return d.DialContext(ctx, network, addr)
	}
	return nil
}
