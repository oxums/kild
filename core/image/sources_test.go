package image

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/containerd/errdefs"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

type readFunc func(p []byte) (int, error)

func (f readFunc) Read(p []byte) (int, error) { return f(p) }

type seekable struct{ *bytes.Reader }

func (seekable) Close() error { return nil }

// A layer comes from the registry it is from and, from the byte where that fails, from
// the image's own. What is written must be that layer and never more, after a bounded
// time, and also when an earlier pull had its beginning (D506).
func TestTwoWays(t *testing.T) {
	layer := bytes.Repeat([]byte("0123456789"), 100)
	half := func(then func(ctx context.Context, p []byte) (int, error)) func(context.Context, int64) (io.ReadCloser, error) {
		return func(ctx context.Context, _ int64) (io.ReadCloser, error) {
			begin := bytes.NewReader(layer[:500])
			return io.NopCloser(readFunc(func(p []byte) (int, error) {
				if n, err := begin.Read(p); err == nil {
					return n, nil
				}
				return then(ctx, p)
			})), nil
		}
	}
	for name, c := range map[string]struct {
		first func(ctx context.Context, off int64) (io.ReadCloser, error)
		had   int64 // of an earlier pull
		own   int64 // where the own registry goes on, -1: it is not asked
		left  bool  // the next layers do not try it
	}{
		"all of it": {func(context.Context, int64) (io.ReadCloser, error) { return seekable{bytes.NewReader(layer)}, nil }, 0, -1, false},
		"the rest":  {func(context.Context, int64) (io.ReadCloser, error) { return seekable{bytes.NewReader(layer)}, nil }, 300, -1, false},
		"the rest, and it only sends all": {func(context.Context, int64) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(layer)), nil
		}, 300, 300, true},
		"it is gone":    {func(context.Context, int64) (io.ReadCloser, error) { return nil, errdefs.ErrNotFound }, 300, 300, false},
		"it breaks off": {half(func(context.Context, []byte) (int, error) { return 0, io.ErrUnexpectedEOF }), 0, 500, true},
		"too few":       {half(func(context.Context, []byte) (int, error) { return 0, io.EOF }), 0, 500, true},
		"it goes on for ever": {func(context.Context, int64) (io.ReadCloser, error) {
			return io.NopCloser(io.MultiReader(bytes.NewReader(layer), readFunc(func(p []byte) (int, error) { return len(p), nil }))), nil
		}, 0, -1, false},
		"nothing more": {half(func(ctx context.Context, _ []byte) (int, error) { <-ctx.Done(); return 0, ctx.Err() }), 0, 500, true},
		"it does not answer": {func(ctx context.Context, _ int64) (io.ReadCloser, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}, 0, 0, true},
	} {
		t.Run(name, func(t *testing.T) {
			s, from := &Service{}, ""
			b := &twoWays{host: "docker.io", size: int64(len(layer)), pull: t.Context(),
				r: sourced{s: s, from: &Sources{Wait: 200 * time.Millisecond, Retry: time.Hour}, came: func(_, host string) { from = host }}}
			b.ctx, b.cancel = context.WithCancelCause(t.Context())
			b.first = func(ctx context.Context) (io.ReadCloser, error) { return c.first(ctx, b.off) }
			own := int64(-1)
			b.own = func() (io.ReadCloser, error) { own = b.off; return seekable{bytes.NewReader(layer)}, nil }
			if c.had > 0 { // as content.Copy does
				if _, err := b.Seek(c.had, io.SeekStart); err != nil {
					t.Fatal(err)
				}
			}
			got, err := io.ReadAll(b)
			if err != nil || !bytes.Equal(got, layer[c.had:]) {
				t.Errorf("%d bytes, %v", len(got), err)
			}
			if own != c.own || s.away.is("docker.io") != c.left || (from == "") != (c.own >= 0) {
				t.Errorf("the own registry went on at %d, the other is left alone: %v, and it is said to be from %q", own, s.away.is("docker.io"), from)
			}
			_ = b.Close()
		})
	}
}

// One that sends just enough to never be silent does not hold up a deployment.
func TestTwoWaysDrips(t *testing.T) {
	layer := bytes.Repeat([]byte("x"), 1000)
	s := &Service{o: Options{SourceMinSpeed: 1000}}
	b := &twoWays{host: "evil.test", size: int64(len(layer)), pull: t.Context(),
		r: sourced{s: s, from: &Sources{Wait: 300 * time.Millisecond, Retry: time.Hour}, came: func(string, string) {}}}
	b.ctx, b.cancel = context.WithCancelCause(t.Context())
	defer b.Close()
	sent := 0
	b.first = func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(readFunc(func(p []byte) (int, error) { time.Sleep(20 * time.Millisecond); sent++; p[0] = 'x'; return 1, nil })), nil
	}
	b.own = func() (io.ReadCloser, error) { return seekable{bytes.NewReader(layer)}, nil }
	if got, err := io.ReadAll(b); err != nil || !bytes.Equal(got, layer) {
		t.Fatalf("%d bytes, %v", len(got), err)
	}
	if sent > 100 || !s.away.is("evil.test") {
		t.Errorf("it sent %d bytes one by one, and is left alone: %v", sent, s.away.is("evil.test"))
	}
}

// containerd goes on after what it has. Wrong bytes that are as many as the layer are
// left there, also by an agent that was killed, and no later pull gets past them.
func TestSpoiled(t *testing.T) {
	ctx := t.Context()
	cs, err := local.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	right, other := []byte("the layer as it is"), []byte("another layer of the image")
	dg := digest.FromBytes(right)
	fetch := func(data []byte, size int64, dg digest.Digest) error {
		w, err := content.OpenWriter(ctx, cs, content.WithRef("layer-"+dg.String()), content.WithDescriptor(ocispec.Descriptor{Digest: dg, Size: size}))
		if err != nil {
			return err
		}
		defer func() { _ = w.Close() }()
		return content.Copy(ctx, w, bytes.NewReader(data), size, dg)
	}
	if fetch(bytes.ToUpper(right), int64(len(right)), dg) == nil {
		t.Fatal("wrong bytes were taken")
	}
	if fetch(right, int64(len(right)), dg) == nil {
		t.Skip("containerd starts again by itself now: spoiled and this test can go")
	}
	half := digest.FromBytes(other)
	if fetch(other[:5], int64(len(other)), half) == nil {
		t.Fatal("half a layer was taken")
	}
	layers := map[string]blob{dg.String(): {size: int64(len(right)), layer: true}, half.String(): {size: int64(len(other)), layer: true}}
	dropped := map[string]bool{}
	if !spoiled(ctx, cs, layers, map[string]string{}, dropped) {
		t.Fatal("not seen")
	}
	if st, err := cs.Status(ctx, "layer-"+half.String()); err != nil || st.Offset != 5 {
		t.Errorf("what the own registry sent is gone: %+v, %v", st, err)
	}
	if spoiled(ctx, cs, layers, map[string]string{}, dropped) {
		t.Error("nothing is wrong any more, and it is pulled again")
	}
	// Its own registry sends the same: once more changes nothing.
	_ = fetch(bytes.ToUpper(right), int64(len(right)), dg)
	if spoiled(ctx, cs, layers, map[string]string{}, dropped) {
		t.Error("it would be pulled for ever")
	}
	if err := fetch(right, int64(len(right)), dg); err != nil {
		t.Errorf("the next pull: %v", err)
	}
}

// Whoever writes a FROM line names a registry, and nodes ask it. It is not to lead them
// to what listens in their own network, unless an admin set that registry up.
func TestStrangersRegistry(t *testing.T) {
	asked := 0
	inside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { asked++; w.WriteHeader(http.StatusNotFound) }))
	t.Cleanup(inside.Close)
	host := strings.TrimPrefix(inside.URL, "http://")
	d := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayerGzip, Digest: digest.FromString("x"), Size: 1}
	ask := func(o Options) error {
		o.CertsDir = t.TempDir()
		f, err := New(o).resolver(t.Context(), nil, true).Fetcher(t.Context(), host+"/library/base")
		if err != nil {
			return err
		}
		rc, err := f.Fetch(t.Context(), d)
		if err != nil {
			return err
		}
		defer func() { _ = rc.Close() }()
		_, err = io.ReadAll(rc)
		return err
	}
	if err := ask(Options{}); asked != 0 || err == nil || !strings.Contains(err.Error(), "not on the internet") {
		t.Errorf("asked %d times, %v", asked, err)
	}
	if err := ask(Options{Registries: []Registry{{Host: host, Insecure: true}}}); asked == 0 || !errors.Is(err, errdefs.ErrNotFound) {
		t.Errorf("one that an admin set up: asked %d times, %v", asked, err)
	}
}
