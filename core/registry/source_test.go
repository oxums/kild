package registry

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Layers from where they are from (D506). Whatever that registry does, the image here
// is whole, and nobody gets a layer by it that was not public.

// hub is docker.io with one image, library/base.
type hub struct {
	srv   *httptest.Server
	ref   string
	serve func(w http.ResponseWriter, req *http.Request, layer []byte) // nil: as it should be

	mu    sync.Mutex
	asked []string // the layers, by digest
	auth  []string
}

func newHub(t *testing.T, serve func(http.ResponseWriter, *http.Request, []byte), layers ...[]byte) *hub {
	t.Helper()
	m := manifestOf(imageConfig("linux", "arm64"), layers...)
	h := &hub{ref: "docker.io/library/base@" + digestOf(m), serve: serve}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, dg, _ := strings.Cut(req.URL.Path, "/blobs/")
		h.mu.Lock()
		if dg != "" {
			h.asked = append(h.asked, dg)
		}
		if a := req.Header.Get("Authorization"); a != "" {
			h.auth = append(h.auth, a)
		}
		h.mu.Unlock()
		if strings.HasSuffix(req.URL.Path, "/library/base/manifests/"+digestOf(m)) {
			w.Header().Set("Content-Type", mtOCIManifest)
			_, _ = w.Write(m)
			return
		}
		for _, l := range layers {
			if digestOf(l) != dg {
				continue
			}
			if h.serve != nil {
				h.serve(w, req, l)
			} else {
				_, _ = w.Write(l)
			}
			return
		}
		http.NotFound(w, req)
	}))
	t.Cleanup(h.srv.Close)
	return h
}

// file is the settings of a server that finds h on the internet.
func (h *hub) file() map[string]any {
	return map[string]any{"registry.sources.min_size": 1,
		"registry.mirror.upstreams": []any{map[string]any{"name": "docker.io", "url": h.srv.URL, "enabled": true}}}
}

func (h *hub) requests() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string{}, h.asked...)
}

func manifestOf(cfg []byte, layers ...[]byte) []byte {
	var ls []string
	for _, l := range layers {
		ls = append(ls, fmt.Sprintf(`{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":%q,"size":%d}`, digestOf(l), len(l)))
	}
	return fmt.Appendf(nil, `{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},"layers":[%s]}`,
		mtOCIManifest, digestOf(cfg), len(cfg), strings.Join(ls, ","))
}

// build sends an image of these layers, each only when it is not there, and takes it.
func (x *granted) build(t *testing.T, layers ...[]byte) string {
	t.Helper()
	cfg := imageConfig("linux", "arm64")
	x.layerOf(t, cfg)
	for _, l := range layers {
		x.layerOf(t, l)
	}
	m := manifestOf(cfg, layers...)
	want(t, x.put(t, "dep_2", m, mtOCIManifest), 201)
	d, err := x.Take()
	if err != nil || d.Digest != digestOf(m) {
		t.Fatalf("%+v, %v", d, err)
	}
	return d.Digest
}

// whole pulls the layers of an image as another machine does.
func whole(t *testing.T, all *httptest.Server, image string, layers ...[]byte) {
	t.Helper()
	want(t, do(t, all, "GET", "/v2/"+mine+"/manifests/"+image, nil, "Accept", mtOCIManifest), 200)
	for _, l := range layers {
		if got := do(t, all, "GET", "/v2/"+mine+"/blobs/"+digestOf(l), nil); got.code != 200 || !bytes.Equal(got.body, l) {
			t.Errorf("a layer of it: %d, %d bytes", got.code, len(got.body))
		}
	}
}

func (x *granted) has(t *testing.T, layer []byte) bool {
	t.Helper()
	return do(t, x.srv, "HEAD", "/v2/"+mine+"/blobs/"+digestOf(layer), nil).code == 200
}

// The base image is deleted where it is from, and the image that was built on it runs on.
func TestSourceGoneLater(t *testing.T) {
	base, app := []byte("the base"), []byte("the app")
	h := newHub(t, nil, base)
	r, all := open(t, t.TempDir(), h.file())
	x := grantOf(t, r, all, GrantOptions{Bases: 3})
	x.Base(h.ref)
	var asks sync.WaitGroup
	var there atomic.Int32
	for range 4 { // the image and its cache ask for the same one
		asks.Go(func() {
			if res, err := http.Head(x.srv.URL + "/v2/" + mine + "/blobs/" + digestOf(base)); err == nil && res.Body.Close() == nil && res.StatusCode == 200 {
				there.Add(1)
			}
		})
	}
	asks.Wait()
	image := x.build(t, base, app)
	if n, from := x.Saved(); there.Load() != 4 || len(h.requests()) != 1 || n != int64(len(base)) || from != "docker.io" {
		t.Errorf("%d of 4 heard that it is there; it was got %d times; %d bytes from %q", there.Load(), len(h.requests()), n, from)
	}
	other, _ := pushImage(t, all, "kild/prj_2/db", "v1", base) // it has the layer too, and nobody knows where from

	h.srv.Close()
	backdate(t, r.Dir())
	if _, _, err := r.GC(t.Context()); err != nil {
		t.Fatal(err)
	}
	whole(t, all, image, base, app)
	if got := r.Sources(mine + "@" + image); !reflect.DeepEqual(got, []Source{{"docker.io/library/base", []string{digestOf(base)}}}) {
		t.Errorf("where nodes find its layers: %+v", got)
	}
	if got := r.Sources("kild/prj_2/db@" + other); got != nil {
		t.Errorf("one image says where the layers of another are: %+v", got)
	}

	// With the images goes what was known about them.
	want(t, do(t, all, "DELETE", "/v2/"+mine+"/manifests/"+image, nil), 202)
	want(t, do(t, all, "DELETE", "/v2/kild/prj_2/db/manifests/"+other, nil), 202)
	for range 2 {
		backdate(t, r.Dir())
		if _, _, err := r.GC(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	for _, kind := range []string{"public", "images"} {
		if left, err := listHex(filepath.Join(r.Dir(), "sources", kind)); err != nil || len(left) > 0 {
			t.Errorf("left behind in %s: %v, %v", kind, left, err)
		}
	}
}

// A machine that was taken over names an image of its own, whose manifest lists a layer
// of another service. Knowing its digest must not be enough to get it.
func TestSourceListsWhatIsNotPublic(t *testing.T) {
	secret := []byte("another project's secret")
	h := newHub(t, func(w http.ResponseWriter, req *http.Request, _ []byte) { http.NotFound(w, req) }, secret)
	r, all := open(t, t.TempDir(), h.file())
	pushImage(t, all, "kild/prj_2/db", "v1", secret)
	x := grantOf(t, r, all, GrantOptions{Bases: 3})
	x.Base(h.ref)
	if x.has(t, secret) {
		t.Error("it heard that the layer is there")
	}
	cfg := imageConfig("linux", "arm64")
	x.layerOf(t, cfg)
	if res := x.put(t, "dep_2", manifestOf(cfg, secret), mtOCIManifest); res.errCode() != "MANIFEST_BLOB_UNKNOWN" {
		t.Errorf("an image with that layer: %d %s", res.code, res.body)
	}
	if hx, _ := parseDigest(digestOf(secret)); exists(r.linkPath(mine, kBlobs, hx)) {
		t.Error("the layer is in its repository")
	}
}

// Every way a registry can fail ends with the layers being sent, without asking it for
// the next one too. Others stop asking it only when it is down or wants to be left alone:
// whoever names one broken image must not keep docker.io from everybody.
func TestSourceFails(t *testing.T) {
	inside := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) { t.Errorf("a server inside was asked for %s", req.URL) }))
	t.Cleanup(inside.Close)
	half := func(w http.ResponseWriter, layer []byte) {
		_, _ = w.Write(layer[:len(layer)/2])
		w.(http.Flusher).Flush()
	}
	for name, c := range map[string]struct {
		serve func(http.ResponseWriter, *http.Request, []byte)
		left  bool
	}{
		"it is gone":    {func(w http.ResponseWriter, req *http.Request, _ []byte) { http.NotFound(w, req) }, false},
		"too many":      {func(w http.ResponseWriter, _ *http.Request, _ []byte) { w.WriteHeader(http.StatusTooManyRequests) }, true},
		"it is down":    {func(http.ResponseWriter, *http.Request, []byte) { panic(http.ErrAbortHandler) }, true},
		"other bytes":   {func(w http.ResponseWriter, _ *http.Request, l []byte) { _, _ = w.Write(bytes.ToUpper(l)) }, false},
		"too few":       {func(w http.ResponseWriter, _ *http.Request, l []byte) { half(w, l) }, false},
		"it breaks off": {func(w http.ResponseWriter, _ *http.Request, l []byte) { half(w, l); panic(http.ErrAbortHandler) }, false},
		"nothing more":  {func(w http.ResponseWriter, req *http.Request, l []byte) { half(w, l); <-req.Context().Done() }, true},
		"it never stops": {func(w http.ResponseWriter, _ *http.Request, l []byte) {
			for { // until nobody reads any more
				if _, err := w.Write(l); err != nil {
					return
				}
			}
		}, false},
		"it drips": {func(w http.ResponseWriter, req *http.Request, l []byte) {
			for i := 0; i < len(l) && req.Context().Err() == nil; i++ {
				_, _ = w.Write(l[i : i+1])
				w.(http.Flusher).Flush()
				time.Sleep(100 * time.Millisecond)
			}
		}, false},
		"it leads inside": {func(w http.ResponseWriter, req *http.Request, _ []byte) {
			http.Redirect(w, req, inside.URL+req.URL.Path, http.StatusTemporaryRedirect)
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			base, more, app := bytes.Repeat([]byte("the base "), 20), []byte("more of the base"), []byte("the app")
			h := newHub(t, c.serve, base, more)
			file := h.file()
			file["registry.mirror.upstream_timeout"], file["registry.sources.wait"] = 1000, 3000
			r, all := open(t, t.TempDir(), file)
			x := grantOf(t, r, all, GrantOptions{Bases: 3})
			x.Base(h.ref)
			whole(t, all, x.build(t, base, more, app), base, more, app)
			if got := h.requests(); len(got) != 1 {
				t.Errorf("it was asked %d times", len(got))
			}
			if n, from := x.Saved(); n != 0 || from != "" {
				t.Errorf("%d bytes came from %q", n, from)
			}
			if c.left {
				soon(t, "it is left alone", func() bool { return r.leftAlone("docker.io") })
			}
			soon(t, "no half of a layer is left", func() bool {
				es, err := os.ReadDir(filepath.Join(r.Dir(), "mirror-tmp"))
				return len(es) == 0 && (err == nil || os.IsNotExist(err))
			})
			if r.leftAlone("docker.io") != c.left {
				t.Errorf("others leave it alone: %v", !c.left)
			}
		})
	}
}

// A base image that only a login opens, one in the network of this server, and one in its
// own registry: the layers are sent, and no machine hears where they are.
func TestSourceIsNotPublic(t *testing.T) {
	base := []byte("the base")
	h := newHub(t, nil, base)
	private := h.srv.Config.Handler
	h.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if _, pw, _ := req.BasicAuth(); pw != "pw" {
			w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		private.ServeHTTP(w, req)
	})
	inside := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) { t.Errorf("a server inside was asked for %s", req.URL) }))
	t.Cleanup(inside.Close)
	file := h.file()
	file["registry.mirror.logins"] = `{"auths":{"docker.io":{"auth":"` + base64.StdEncoding.EncodeToString([]byte("me:pw")) + `"}}}`
	r, all := open(t, t.TempDir(), file)
	own, _ := pushImage(t, all, "kild/prj_2/db", "v1", base)
	_, at, _ := strings.Cut(h.ref, "@")
	refs := []string{h.ref, strings.TrimPrefix(inside.URL, "http://") + "/library/base@" + at, RefHost(r.cfg) + "/kild/prj_2/db@" + own}
	x := grantOf(t, r, all, GrantOptions{Bases: 3})
	for _, ref := range refs {
		x.Base(ref)
	}
	if x.has(t, base) {
		t.Error("the build heard that the layer is there")
	}
	image := x.build(t, base)
	r.Learn(t.Context(), image, refs, []string{"arm64"}) // as after a build on this machine
	if got := r.Sources(mine + "@" + image); got != nil {
		t.Errorf("nodes hear of %+v", got)
	}
	if len(h.auth) > 0 {
		t.Errorf("a login was sent: %q", h.auth)
	}
}

// Two builds wait for one download. It ends with the build that began it, and the other
// one gets the layer all the same.
func TestSourceOfTwoBuilds(t *testing.T) {
	base := []byte("the base")
	began, ended := make(chan struct{}), make(chan struct{})
	var n atomic.Int32
	h := newHub(t, func(w http.ResponseWriter, req *http.Request, l []byte) {
		if n.Add(1) == 1 {
			_, _ = io.WriteString(w, "the")
			w.(http.Flusher).Flush()
			close(began)
			<-req.Context().Done()
			close(ended)
			return
		}
		_, _ = w.Write(l)
	}, base)
	r, all := open(t, t.TempDir(), h.file())
	first := grantOf(t, r, all, GrantOptions{Tag: "dep_1", Bases: 3})
	second := grantOf(t, r, all, GrantOptions{Bases: 3})
	first.Base(h.ref)
	second.Base(h.ref)
	go func() { // nobody hears the answer
		if res, err := http.Head(first.srv.URL + "/v2/" + mine + "/blobs/" + digestOf(base)); err == nil {
			_ = res.Body.Close()
		}
	}()
	<-began
	got := make(chan int, 1)
	go func() {
		code := 0
		if res, err := http.Head(second.srv.URL + "/v2/" + mine + "/blobs/" + digestOf(base)); err == nil {
			code = res.StatusCode
			_ = res.Body.Close()
		}
		got <- code
	}()
	time.Sleep(50 * time.Millisecond) // it waits now; if not, it asks for itself
	first.Drop()
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the download goes on for a build that is over")
	}
	if code := <-got; code != 200 || n.Load() != 2 {
		t.Errorf("the other build: %d, after %d requests", code, n.Load())
	}
	if r.leftAlone("docker.io") {
		t.Error("the registry did nothing wrong, and is left alone")
	}
}
