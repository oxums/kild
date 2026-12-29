package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The attacks of docs/36 `buildnodes`, part 3, on the right to upload: a build
// machine that was taken over sends whatever it likes.

const mine = "kild/prj_1/svc_1"

type granted struct {
	*Grant
	r   *Registry
	srv *httptest.Server // the machine's way in
	all *httptest.Server // the registry itself

	mu      sync.Mutex
	refused []string
}

func grant(t *testing.T, o GrantOptions, file map[string]any) *granted {
	t.Helper()
	r, all := open(t, t.TempDir(), file)
	return grantOf(t, r, all, o)
}

func grantOf(t *testing.T, r *Registry, all *httptest.Server, o GrantOptions) *granted {
	t.Helper()
	x := &granted{r: r, all: all}
	if o.Repo == "" {
		o.Repo = mine
	}
	if o.Tag == "" {
		o.Tag = "dep_2"
	}
	if o.Arch == "" {
		o.Arch = "arm64"
	}
	o.Refused = func(what string) { x.mu.Lock(); x.refused = append(x.refused, what); x.mu.Unlock() }
	var err error
	if x.Grant, err = r.Grant(o); err != nil {
		t.Fatal(err)
	}
	x.srv = httptest.NewServer(x.Grant)
	t.Cleanup(x.srv.Close)
	return x
}

func (x *granted) heard() int { x.mu.Lock(); defer x.mu.Unlock(); return len(x.refused) }

// layerOf uploads one layer as BuildKit does: is it there, open, all of it at once.
func (x *granted) layerOf(t *testing.T, data []byte) string {
	t.Helper()
	dg := digestOf(data)
	if do(t, x.srv, "HEAD", "/v2/"+mine+"/blobs/"+dg, nil).code == 200 {
		return dg
	}
	r := do(t, x.srv, "POST", "/v2/"+mine+"/blobs/uploads/", nil)
	want(t, r, 202)
	want(t, do(t, x.srv, "PUT", r.h.Get("Location")+"?digest="+dg, data, "Content-Type", "application/octet-stream"), 201)
	return dg
}

func imageConfig(osName, arch string) []byte {
	return fmt.Appendf(nil, `{"architecture":%q,"os":%q}`, arch, osName)
}

// image uploads a config and a layer, and returns the manifest to send.
func (x *granted) image(t *testing.T, osName, arch, layer string) []byte {
	t.Helper()
	cfg := imageConfig(osName, arch)
	return imageManifest(x.layerOf(t, cfg), x.layerOf(t, []byte(layer)), len(cfg), len(layer))
}

func (x *granted) put(t *testing.T, ref string, body []byte, ct string) resp {
	t.Helper()
	return do(t, x.srv, "PUT", "/v2/"+mine+"/manifests/"+ref, body, "Content-Type", ct)
}

// stored is everything a pull could see: tags, manifests, referrers and which
// layers other repositories have.
func stored(t *testing.T, r *Registry) map[string]string {
	t.Helper()
	out := map[string]string{}
	root := filepath.Join(r.dir, "repos")
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if rel = filepath.ToSlash(rel); strings.HasPrefix(rel, mine+"/"+kBlobs) {
			return nil
		}
		b, err := os.ReadFile(p)
		out[rel] = string(b)
		return err
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return out
}

func halves(t *testing.T, r *Registry) int {
	t.Helper()
	es, err := os.ReadDir(filepath.Join(r.dir, "uploads"))
	if err != nil {
		t.Fatal(err)
	}
	return len(es)
}

func TestGrantUpload(t *testing.T) {
	x := grant(t, GrantOptions{Max: 1 << 20}, nil)
	_, old := pushImage(t, x.all, mine, "dep_1", []byte("the base image's layer"))
	before := stored(t, x.r)

	want(t, do(t, x.srv, "GET", "/v2/", nil), 200)
	if c := do(t, x.srv, "HEAD", "/v2/"+mine+"/blobs/"+digestOf([]byte("the base image's layer")), nil).code; c != 200 {
		t.Errorf("a layer that is there would be sent again: %d", c)
	}
	m := x.image(t, "linux", "arm64", "the app")
	if c := do(t, x.srv, "HEAD", "/v2/"+mine+"/manifests/dep_2", nil).code; c != 404 {
		t.Errorf("an image that was not uploaded: %d", c)
	}
	want(t, x.put(t, "dep_2", m, mtOCIManifest), 201)
	want(t, x.put(t, "dep_2", m, mtOCIManifest), 201) // the answer got lost, and it sends the same again
	if r := do(t, x.srv, "HEAD", "/v2/"+mine+"/manifests/dep_2", nil); r.code != 200 || r.h.Get("Docker-Content-Digest") != digestOf(m) {
		t.Errorf("its own image: %d %s", r.code, r.h.Get("Docker-Content-Digest"))
	}
	if got := stored(t, x.r); !maps.Equal(got, before) {
		t.Errorf("something is an image before anybody looked at it: %v", got)
	}
	d, err := x.Take()
	if err != nil || d.Digest != digestOf(m) || d.MediaType != mtOCIManifest {
		t.Fatalf("%+v, %v", d, err)
	}
	if got, err := x.r.Resolve(context.Background(), mine, "dep_2"); err != nil || got.Digest != digestOf(m) {
		t.Errorf("the tag: %+v, %v", got, err)
	}
	if got, err := x.r.Resolve(context.Background(), mine, "dep_1"); err != nil || got.Digest != digestOf(old) {
		t.Errorf("the image before: %+v, %v", got, err)
	}
	if x.heard() > 0 || halves(t, x.r) > 0 {
		t.Errorf("refused %q, %d files of uploads", x.refused, halves(t, x.r))
	}
}

// An index with one image and what BuildKit attests about it.
func TestGrantIndex(t *testing.T) {
	x := grant(t, GrantOptions{}, nil)
	img := x.image(t, "linux", "arm64", "the app")
	cfg, said := imageConfig("unknown", "unknown"), []byte(`{"predicateType":"https://slsa.dev/provenance/v1"}`)
	att := fmt.Appendf(nil, `{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},"layers":[{"mediaType":%q,"digest":%q,"size":%d}],"subject":{"mediaType":%q,"digest":%q,"size":%d}}`,
		mtOCIManifest, x.layerOf(t, cfg), len(cfg), attestedLayer, x.layerOf(t, said), len(said), mtOCIManifest, digestOf(img), len(img))
	index := indexOf(child(img, "linux", "arm64"), child(att, "unknown", "unknown"))
	want(t, x.put(t, digestOf(img), img, mtOCIManifest), 201)
	want(t, x.put(t, digestOf(att), att, mtOCIManifest), 201)
	want(t, x.put(t, "dep_2", index, mtOCIIndex), 201)
	if d, err := x.Take(); err != nil || d.Digest != digestOf(index) {
		t.Fatalf("%+v, %v", d, err)
	}
	if _, err := x.r.Resolve(context.Background(), mine, digestOf(img)); err != nil {
		t.Error(err)
	}
}

func child(m []byte, osName, arch string) string {
	return fmt.Sprintf(`{"mediaType":%q,"digest":%q,"size":%d,"platform":{"os":%q,"architecture":%q}}`, mtOCIManifest, digestOf(m), len(m), osName, arch)
}

func indexOf(children ...string) []byte {
	return fmt.Appendf(nil, `{"schemaVersion":2,"mediaType":%q,"manifests":[%s]}`, mtOCIIndex, strings.Join(children, ","))
}

// What a machine asks for that is not its own. Nothing of it changes or shows anything.
func TestGrantAttacks(t *testing.T) {
	x := grant(t, GrantOptions{}, nil)
	oldest, old := pushImage(t, x.all, mine, "dep_1", []byte("last week's layer"))
	pushImage(t, x.all, "kild/prj_2/db", "v1", []byte("another project's secret"))
	secret, layer := digestOf([]byte("another project's secret")), digestOf([]byte("last week's layer"))
	// Another build of the same service on another machine, in the middle of a layer.
	other := grantOf(t, x.r, x.all, GrantOptions{Tag: "dep_3"})
	theirs := do(t, other.srv, "POST", "/v2/"+mine+"/blobs/uploads/", nil).h.Get("Location")
	want(t, do(t, other.srv, "PATCH", theirs, []byte("half of it")), 202)
	local := do(t, x.all, "POST", "/v2/"+mine+"/blobs/uploads/", nil).h.Get("Location") // and one of the server's own builder

	m := x.image(t, "linux", "arm64", "the app")
	before := stored(t, x.r)
	typed := []string{"Content-Type", mtOCIManifest}
	for name, a := range map[string]struct {
		method, path string
		body         []byte
		hdr          []string
	}{
		"replace the image before":             {"PUT", "/v2/" + mine + "/manifests/dep_1", m, typed},
		"another tag":                          {"PUT", "/v2/" + mine + "/manifests/latest", m, typed},
		"one more tag":                         {"PUT", "/v2/" + mine + "/manifests/dep_2?tag=dep_1", m, typed},
		"one more tag by digest":               {"PUT", "/v2/" + mine + "/manifests/" + digestOf(m) + "?tag=dep_1&tag=latest", m, typed},
		"another service":                      {"PUT", "/v2/kild/prj_2/db/manifests/v1", m, typed},
		"another service, its own tag":         {"PUT", "/v2/kild/prj_2/db/manifests/dep_2", m, typed},
		"a repository below its own":           {"PUT", "/v2/" + mine + "/more/manifests/dep_2", m, typed},
		"a repository that starts like it":     {"POST", "/v2/" + mine + "1/blobs/uploads/", nil, nil},
		"another service by dots":              {"PUT", "/v2/" + mine + "/../../prj_2/db/manifests/dep_2", m, typed},
		"another service by escaped dots":      {"PUT", "/v2/" + mine + "/%2e%2e/%2e%2e/prj_2/db/manifests/dep_2", m, typed},
		"another service by an escaped slash":  {"PUT", "/v2/" + mine + "/manifests/..%2f..%2fprj_2%2fdb%2fmanifests%2fdep_2", m, typed},
		"another path by an empty element":     {"PUT", "/v2//" + mine + "/manifests/dep_1", m, typed},
		"delete the image before":              {"DELETE", "/v2/" + mine + "/manifests/dep_1", nil, nil},
		"delete it by digest":                  {"DELETE", "/v2/" + mine + "/manifests/" + oldest, nil, nil},
		"delete a layer":                       {"DELETE", "/v2/" + mine + "/blobs/" + layer, nil, nil},
		"list every service":                   {"GET", "/v2/_catalog", nil, nil},
		"list the images":                      {"GET", "/v2/" + mine + "/tags/list", nil, nil},
		"list what hangs on one":               {"GET", "/v2/" + mine + "/referrers/" + oldest, nil, nil},
		"read the image before":                {"GET", "/v2/" + mine + "/manifests/dep_1", nil, []string{"Accept", mtOCIManifest}},
		"read it by digest":                    {"GET", "/v2/" + mine + "/manifests/" + oldest, nil, []string{"Accept", mtOCIManifest}},
		"read a layer of it":                   {"GET", "/v2/" + mine + "/blobs/" + layer, nil, nil},
		"read another service's layer":         {"GET", "/v2/kild/prj_2/db/blobs/" + secret, nil, nil},
		"see that another service has a layer": {"HEAD", "/v2/kild/prj_2/db/blobs/" + secret, nil, nil},
		"read the pull-through cache":          {"GET", "/v2/mirror/docker.io/library/alpine/manifests/3", nil, nil},
		"write into the pull-through cache":    {"PUT", "/v2/mirror/docker.io/library/alpine/manifests/3", m, typed},
		"see another build's upload":           {"GET", theirs, nil, nil},
		"change another build's upload":        {"PATCH", theirs, []byte("evil"), nil},
		"end another build's upload":           {"PUT", theirs + "?digest=" + digestOf([]byte("half of it")), nil, nil},
		"drop another build's upload":          {"DELETE", theirs, nil, nil},
		"change an upload of the server's own": {"PATCH", local, []byte("evil"), nil},
		"an upload named by a path":            {"GET", "/v2/" + mine + "/blobs/uploads/../../../../secret", nil, nil},
		"another API":                          {"GET", "/v1/nodes", nil, nil},
		"a method of its own":                  {"PURGE", "/v2/" + mine + "/manifests/dep_1", nil, nil},
	} {
		heard := x.heard()
		r := do(t, x.srv, a.method, a.path, a.body, a.hdr...)
		if r.code != 403 {
			t.Errorf("%s: %d %s", name, r.code, r.body)
		}
		if x.heard() != heard+1 {
			t.Errorf("%s: nobody heard of it", name)
		}
		if bytes.Contains(r.body, []byte("secret")) && !strings.Contains(a.path, "secret") {
			t.Errorf("%s shows %s", name, r.body)
		}
	}

	// "Take this layer from there" is answered with a place to send it to.
	r := do(t, x.srv, "POST", "/v2/"+mine+"/blobs/uploads/?mount="+secret+"&from=kild/prj_2/db", nil)
	want(t, r, 202)
	want(t, do(t, x.srv, "DELETE", r.h.Get("Location"), nil), 204)
	stolen := imageManifest(digestOf(imageConfig("linux", "arm64")), secret, len(imageConfig("linux", "arm64")), len("another project's secret"))
	if r := x.put(t, "dep_2", stolen, mtOCIManifest); r.errCode() != "MANIFEST_BLOB_UNKNOWN" {
		t.Errorf("an image with another service's layer: %d %s", r.code, r.body)
	}
	// That an older image has the same manifest is not said either.
	if c := do(t, x.srv, "HEAD", "/v2/"+mine+"/manifests/"+oldest, nil).code; c != 404 {
		t.Errorf("an older image: %d", c)
	}
	// The one image it may send, and then another one in its place.
	want(t, x.put(t, "dep_2", m, mtOCIManifest), 201)
	if r := x.put(t, "dep_2", x.image(t, "linux", "arm64", "something else"), mtOCIManifest); r.code != 403 {
		t.Errorf("a second image: %d", r.code)
	}
	if got := stored(t, x.r); !maps.Equal(got, before) {
		t.Errorf("before the build ended, the registry has %v", slices.Collect(maps.Keys(got)))
	}
	// The other builds go on as if nothing had happened.
	want(t, do(t, other.srv, "PUT", theirs+"?digest="+digestOf([]byte("half of it, and the rest")), []byte(", and the rest")), 201)
	want(t, do(t, x.all, "PUT", local+"?digest="+digestOf([]byte("local")), []byte("local")), 201)
	if d, err := x.Take(); err != nil || d.Digest != digestOf(m) {
		t.Errorf("%+v, %v", d, err)
	}
	if d, err := x.r.Resolve(context.Background(), mine, "dep_1"); err != nil || d.Digest != digestOf(old) {
		t.Errorf("the image before: %+v, %v", d, err)
	}
}

// Images that are not what was asked for: none of them gets its tag.
func TestGrantRefusesImages(t *testing.T) {
	type sends func(t *testing.T, x *granted)
	put := func(ref string, body func(x *granted) []byte, ct string, code int) sends {
		return func(t *testing.T, x *granted) {
			t.Helper()
			b := body(x)
			if ref == "" {
				want(t, x.put(t, digestOf(b), b, ct), code)
				return
			}
			want(t, x.put(t, ref, b, ct), code)
		}
	}
	for name, c := range map[string]struct {
		send sends
		says string
	}{
		"nothing at all": {func(*testing.T, *granted) {}, "uploaded no image"},
		"only by digest": {func(t *testing.T, x *granted) {
			m := x.image(t, "linux", "arm64", "a")
			want(t, x.put(t, digestOf(m), m, mtOCIManifest), 201)
		}, "uploaded no image"},
		"another processor": {func(t *testing.T, x *granted) {
			want(t, x.put(t, "dep_2", x.image(t, "linux", "amd64", "a"), mtOCIManifest), 201)
		}, `its image is for "linux/amd64", and linux/arm64 was asked for`},
		"Windows": {func(t *testing.T, x *granted) {
			want(t, x.put(t, "dep_2", x.image(t, "windows", "arm64", "a"), mtOCIManifest), 201)
		}, `"windows/arm64"`},
		"no processor": {func(t *testing.T, x *granted) {
			want(t, x.put(t, "dep_2", x.image(t, "", "", "a"), mtOCIManifest), 201)
		}, `its image is for "/"`},
		"an index that lies about the processor": {func(t *testing.T, x *granted) {
			m := x.image(t, "linux", "amd64", "a")
			want(t, x.put(t, digestOf(m), m, mtOCIManifest), 201)
			want(t, x.put(t, "dep_2", indexOf(child(m, "linux", "arm64")), mtOCIIndex), 201)
		}, `"linux/amd64"`},
		"an image for two processors": {func(t *testing.T, x *granted) {
			a, b := x.image(t, "linux", "arm64", "a"), x.image(t, "linux", "amd64", "b")
			want(t, x.put(t, digestOf(a), a, mtOCIManifest), 201)
			want(t, x.put(t, digestOf(b), b, mtOCIManifest), 201)
			want(t, x.put(t, "dep_2", indexOf(child(a, "linux", "arm64"), child(b, "linux", "amd64")), mtOCIIndex), 201)
		}, `"linux/amd64"`},
		"two images for one": {func(t *testing.T, x *granted) {
			a, b := x.image(t, "linux", "arm64", "a"), x.image(t, "linux", "arm64", "b")
			want(t, x.put(t, digestOf(a), a, mtOCIManifest), 201)
			want(t, x.put(t, digestOf(b), b, mtOCIManifest), 201)
			want(t, x.put(t, "dep_2", indexOf(child(a, "linux", "arm64"), child(b, "linux", "arm64")), mtOCIIndex), 201)
		}, "more than one image"},
		"a real image that says it is for no processor": {func(t *testing.T, x *granted) {
			a, b := x.image(t, "linux", "arm64", "a"), x.image(t, "linux", "arm64", "b")
			want(t, x.put(t, digestOf(a), a, mtOCIManifest), 201)
			want(t, x.put(t, digestOf(b), b, mtOCIManifest), 201)
			want(t, x.put(t, "dep_2", indexOf(child(a, "linux", "arm64"), child(b, "unknown", "unknown")), mtOCIIndex), 201)
		}, "for no processor"},
		"an index of an image it did not upload": {func(t *testing.T, x *granted) {
			want(t, x.put(t, "dep_2", indexOf(child([]byte("an older one"), "linux", "arm64")), mtOCIIndex), 201)
		}, "which it did not upload"},
		"an index that calls an index an image": {func(t *testing.T, x *granted) {
			a := x.image(t, "linux", "arm64", "a")
			in := indexOf(child(a, "linux", "arm64"))
			want(t, x.put(t, digestOf(a), a, mtOCIManifest), 201)
			want(t, x.put(t, digestOf(in), in, mtOCIIndex), 201)
			want(t, x.put(t, "dep_2", indexOf(child(in, "linux", "arm64")), mtOCIIndex), 201)
		}, "which it did not upload"},
		"an index of a name that goes on and on": {func(t *testing.T, x *granted) {
			want(t, x.put(t, "dep_2", indexOf(strings.Replace(child([]byte("x"), "linux", "arm64"), "sha256:", strings.Repeat("sha256:", 1<<19), 1)), mtOCIIndex), 201)
		}, "which it did not upload"},
		"an older image again, and something to hang on it": {func(t *testing.T, x *granted) { // it would stay as long as that one does
			old, a := pushed(t, x, "dep_1"), x.image(t, "linux", "arm64", "a")
			a = append(bytes.TrimSuffix(a, []byte("}")), fmt.Appendf(nil, `,"subject":{"mediaType":%q,"digest":%q,"size":%d}}`, mtOCIManifest, digestOf(old), len(old))...)
			want(t, x.put(t, digestOf(old), old, mtOCIManifest), 201)
			want(t, x.put(t, digestOf(a), a, mtOCIManifest), 201)
			want(t, x.put(t, "dep_2", indexOf(child(a, "linux", "arm64")), mtOCIIndex), 201)
		}, "another image"},
		"something to hang on an older image": {func(t *testing.T, x *granted) {
			m := x.image(t, "linux", "arm64", "a")
			m = append(bytes.TrimSuffix(m, []byte("}")), fmt.Appendf(nil, `,"subject":{"mediaType":%q,"digest":%q,"size":3}}`, mtOCIManifest, digestOf([]byte("an older one")))...)
			want(t, x.put(t, "dep_2", m, mtOCIManifest), 201)
		}, "another image"},
		"a config that is none": {func(t *testing.T, x *granted) {
			cfg := []byte("no JSON")
			want(t, x.put(t, "dep_2", imageManifest(x.layerOf(t, cfg), x.layerOf(t, []byte("a")), len(cfg), 1), mtOCIManifest), 201)
		}, "cannot be read"},
		// What a pull would fetch from elsewhere, or trip over.
		"a layer from an address": {put("dep_2", func(x *granted) []byte {
			return bytes.Replace(x.image(t, "linux", "arm64", "a"), []byte(`"size":1}`), []byte(`"size":1,"urls":["http://169.254.169.254/latest/meta-data"]}`), 1)
		}, mtOCIManifest, 400), "uploaded no image"},
		"an image from an address": {func(t *testing.T, x *granted) { // whoever pulls asks there first
			m := x.image(t, "linux", "arm64", "a")
			want(t, x.put(t, digestOf(m), m, mtOCIManifest), 201)
			want(t, x.put(t, "dep_2", indexOf(strings.TrimSuffix(child(m, "linux", "arm64"), "}")+`,"urls":["http://169.254.169.254/latest/meta-data"]}`), mtOCIIndex), 400)
		}, "uploaded no image"},
		"an index that nobody can read later": {func(t *testing.T, x *granted) { // its image would be stored before it
			m := x.image(t, "linux", "arm64", "a")
			want(t, x.put(t, digestOf(m), m, mtOCIManifest), 201)
			want(t, x.put(t, "dep_2", append(bytes.TrimSuffix(indexOf(child(m, "linux", "arm64")), []byte("}")), `,"annotations":{"a":1}}`...), mtOCIIndex), 400)
		}, "uploaded no image"},
		"a layer that is never pushed": {put("dep_2", func(x *granted) []byte {
			return bytes.Replace(x.image(t, "linux", "arm64", "a"), []byte("image.layer.v1"), []byte("image.layer.nondistributable.v1"), 1)
		}, mtOCIManifest, 400), "uploaded no image"},
		"a layer of a size it does not have": {put("dep_2", func(x *granted) []byte {
			return bytes.Replace(x.image(t, "linux", "arm64", "a"), []byte(`"size":1}`), []byte(`"size":1000000}`), 1)
		}, mtOCIManifest, 400), "uploaded no image"},
		"a layer it did not upload": {put("dep_2", func(x *granted) []byte {
			cfg := imageConfig("linux", "arm64")
			return imageManifest(x.layerOf(t, cfg), digestOf([]byte("not there")), len(cfg), 9)
		}, mtOCIManifest, 400), "uploaded no image"},
		"an index in an index": {put("dep_2", func(*granted) []byte {
			return indexOf(strings.Replace(child([]byte("x"), "linux", "arm64"), mtOCIManifest, mtOCIIndex, 1))
		}, mtOCIIndex, 400), "uploaded no image"},
		"another kind of thing":           {put("dep_2", func(*granted) []byte { return []byte(`{"schemaVersion":2}`) }, "application/vnd.cncf.helm.config.v1+json", 400), "uploaded no image"},
		"a type and another one in it":    {put("dep_2", func(x *granted) []byte { return x.image(t, "linux", "arm64", "a") }, mtOCIIndex, 400), "uploaded no image"},
		"a digest that is not its digest": {put(digestOf([]byte("x")), func(x *granted) []byte { return x.image(t, "linux", "arm64", "a") }, mtOCIManifest, 400), "uploaded no image"},
	} {
		t.Run(name, func(t *testing.T) {
			x := grant(t, GrantOptions{}, nil)
			pushImage(t, x.all, mine, "dep_1", []byte("what runs"))
			before := stored(t, x.r)
			c.send(t, x)
			d, err := x.Take()
			if err == nil || !strings.Contains(err.Error(), c.says) || len(err.Error()) > 300 {
				t.Errorf("%+v, %.500v; want %q", d, err, c.says)
			}
			if got := stored(t, x.r); !maps.Equal(got, before) {
				t.Errorf("the registry has %v", slices.Collect(maps.Keys(got)))
			}
		})
	}
}

// A machine that sends more than its image: nothing fills this one's disk.
func TestGrantLimits(t *testing.T) {
	big := bytes.Repeat([]byte("x"), 300<<10)
	start := func(t *testing.T, x *granted) string {
		t.Helper()
		r := do(t, x.srv, "POST", "/v2/"+mine+"/blobs/uploads/", nil)
		want(t, r, 202)
		return r.h.Get("Location")
	}
	t.Run("size", func(t *testing.T) {
		x := grant(t, GrantOptions{Max: 700 << 10, TooMuch: "the image is too big (build.nodes.upload_max)"}, nil)
		open := []string{start(t, x), start(t, x), start(t, x)}
		want(t, do(t, x.srv, "PATCH", open[0], big), 202)
		for name, body := range map[string]io.Reader{"announced": bytes.NewReader(big), "not announced": io.MultiReader(bytes.NewReader(big))} {
			open = open[1:]
			req, _ := http.NewRequest("PATCH", x.srv.URL+open[0], body)
			res, err := x.srv.Client().Do(req)
			if err != nil {
				continue // the server hung up on it, which is as good
			}
			b, _ := io.ReadAll(res.Body)
			_ = res.Body.Close()
			if res.StatusCode != 413 || !bytes.Contains(b, []byte("build.nodes.upload_max")) {
				t.Errorf("%s: %d %s", name, res.StatusCode, b)
			}
		}
		if want := int64(3*grantFile + len(big)); x.spent != want {
			t.Errorf("%d bytes counted, want %d", x.spent, want)
		}
		if _, err := x.Take(); err == nil || err.Error() != "the image is too big (build.nodes.upload_max)" {
			t.Errorf("the deployment hears %v", err)
		}
		if n := halves(t, x.r); n > 0 {
			t.Errorf("%d files are left", n)
		}
	})
	t.Run("many small ones", func(t *testing.T) {
		x := grant(t, GrantOptions{Max: 1 << 20, TooMuch: "too much"}, nil)
		n := 0
		for ; n < 1000; n++ {
			r := do(t, x.srv, "POST", "/v2/"+mine+"/blobs/uploads/", nil)
			if r.code != 202 {
				break
			}
			b := []byte{byte(n), byte(n >> 8)}
			if do(t, x.srv, "PUT", r.h.Get("Location")+"?digest="+digestOf(b), b).code != 201 {
				break
			}
		}
		if n > 16 {
			t.Errorf("%d tiny layers in a megabyte: each leaves files", n)
		}
	})
	t.Run("many open ones", func(t *testing.T) {
		x := grant(t, GrantOptions{}, nil)
		for range grantUploads {
			start(t, x)
		}
		want(t, do(t, x.srv, "POST", "/v2/"+mine+"/blobs/uploads/", nil), 429)
		x.Drop()
		if n := halves(t, x.r); n > 0 {
			t.Errorf("%d files are left", n)
		}
	})
	t.Run("many manifests", func(t *testing.T) {
		x := grant(t, GrantOptions{}, map[string]any{"registry.manifest.max_size": 8192})
		m := x.image(t, "linux", "arm64", "a")
		for i := range grantManifests + 1 {
			b := append(bytes.TrimSuffix(m, []byte("}")), fmt.Appendf(nil, `,"annotations":{"n":"%d"}}`, i)...)
			if r := x.put(t, digestOf(b), b, mtOCIManifest); r.code != 201 != (i == grantManifests) {
				t.Errorf("manifest %d: %d", i, r.code)
			}
		}
		if r := x.put(t, "dep_2", append(m, bytes.Repeat([]byte(" "), 8192)...), mtOCIManifest); r.code != 413 {
			t.Errorf("a manifest that is too large: %d", r.code)
		}
	})
	t.Run("many manifests at the same time", func(t *testing.T) {
		x := grant(t, GrantOptions{}, nil)
		m := x.image(t, "linux", "arm64", "a")
		coming := func() int { x.Grant.mu.Lock(); defer x.Grant.mu.Unlock(); return x.putting }
		var slow []*io.PipeWriter
		for range grantManifests {
			r, w := io.Pipe()
			slow = append(slow, w)
			req, _ := http.NewRequest("PUT", x.srv.URL+"/v2/"+mine+"/manifests/dep_2", r)
			go func() {
				if res, err := x.srv.Client().Do(req); err == nil {
					_ = res.Body.Close()
				}
			}()
			_, _ = w.Write([]byte("{")) // and no more
		}
		soon(t, "they are all on their way", func() bool { return coming() == grantManifests })
		want(t, x.put(t, "dep_2", m, mtOCIManifest), 429)
		for _, w := range slow {
			_ = w.CloseWithError(errors.New("given up"))
		}
		soon(t, "they are over", func() bool { return coming() == 0 })
		want(t, x.put(t, "dep_2", m, mtOCIManifest), 201)
	})
	t.Run("a manifest that names thousands", func(t *testing.T) {
		x := grant(t, GrantOptions{}, nil)
		m := x.image(t, "linux", "arm64", "a")
		want(t, x.put(t, digestOf(m), m, mtOCIManifest), 201)
		again := child(m, "unknown", "unknown")
		if r := x.put(t, "dep_2", indexOf(slices.Repeat([]string{again}, grantManifests+1)...), mtOCIIndex); r.code != 400 { // each would be stored once more
			t.Errorf("an index that names one manifest again and again: %d", r.code)
		}
		layer := fmt.Sprintf(`{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":%q,"size":1}`, x.layerOf(t, []byte("b")))
		many := bytes.Replace(m, []byte(`"layers":[`), []byte(`"layers":[`+strings.Repeat(layer+",", grantLayers)), 1)
		if r := x.put(t, "dep_2", many, mtOCIManifest); r.code != 400 || !bytes.Contains(r.body, []byte("it names 1001 layers")) {
			t.Errorf("an image with a thousand layers: %d %.300s", r.code, r.body)
		}
	})
	t.Run("a manifest that is a hundred times larger once it is read", func(t *testing.T) {
		x := grant(t, GrantOptions{}, nil)
		b := []byte(`{"schemaVersion":2,"layers":[{}` + strings.Repeat(",{}", 1<<20) + `]}`)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		if r := x.put(t, "dep_2", b, mtOCIManifest); r.code != 400 || !bytes.Contains(r.body, []byte("it lists 1048577 things")) {
			t.Errorf("%d %.300s", r.code, r.body)
		}
		if runtime.ReadMemStats(&after); after.TotalAlloc-before.TotalAlloc > 100<<20 {
			t.Errorf("%d MB for one manifest of %d MB", (after.TotalAlloc-before.TotalAlloc)>>20, len(b)>>20)
		}
	})
	t.Run("a part that broke off counts nothing", func(t *testing.T) {
		x := grant(t, GrantOptions{Max: 1 << 20, TooMuch: "too much"}, nil)
		at := start(t, x)
		for range 8 {
			r := do(t, x.srv, "PATCH", at, big, "Content-Range", "5-9")
			for end := time.Now().Add(10 * time.Second); r.code == 409 && time.Now().Before(end); time.Sleep(5 * time.Millisecond) { // it has not heard of the cut yet
				r = do(t, x.srv, "PATCH", at, big, "Content-Range", "5-9")
			}
			want(t, r, 416) // not where the upload is
			req, _ := http.NewRequest("PATCH", x.srv.URL+at, io.MultiReader(bytes.NewReader(big[:200<<10]), broken{}))
			if res, err := x.srv.Client().Do(req); err == nil {
				_ = res.Body.Close()
			}
		}
		counted := func() int64 { x.Grant.mu.Lock(); defer x.Grant.mu.Unlock(); return x.spent }
		soon(t, "nothing was kept, so nothing counts", func() bool { return counted() == grantFile })
	})
	t.Run("no room here", func(t *testing.T) {
		full := errors.New("the server's disk has 1.0 GiB free")
		x := grant(t, GrantOptions{Room: func() error { return full }}, nil)
		if r := do(t, x.srv, "POST", "/v2/"+mine+"/blobs/uploads/", nil); r.code != 507 || !bytes.Contains(r.body, []byte("1.0 GiB")) {
			t.Errorf("%d %s", r.code, r.body)
		}
		if _, err := x.Take(); !errors.Is(err, full) || !errors.Is(x.Fault(), full) {
			t.Errorf("the deployment hears %v, fault %v", err, x.Fault())
		}
	})
	t.Run("the disk is full", func(t *testing.T) {
		x := grant(t, GrantOptions{}, nil)
		x.failed(x.r.diskErr("write upload", syscall.ENOSPC))
		x.failed(errors.New("later trouble"))
		if _, err := x.Take(); err == nil || !strings.Contains(err.Error(), "the disk is full: free space under") {
			t.Errorf("the deployment hears %v", err)
		}
	})
}

type broken struct{}

func (broken) Read([]byte) (int, error) { return 0, errors.New("the line was cut") }

// soon waits for what the server hears of a little later, such as a cut.
func soon(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
	}
}

// The build is over while the machine still sends.
func TestGrantEnds(t *testing.T) {
	x := grant(t, GrantOptions{}, nil)
	m := x.image(t, "linux", "arm64", "a")
	idle := do(t, x.srv, "POST", "/v2/"+mine+"/blobs/uploads/", nil).h.Get("Location")
	want(t, do(t, x.srv, "PATCH", idle, []byte("half")), 202)
	at := do(t, x.srv, "POST", "/v2/"+mine+"/blobs/uploads/", nil).h.Get("Location")
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	done := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest("PATCH", x.srv.URL+at, pr)
		res, err := x.srv.Client().Do(req)
		if err != nil {
			done <- 0
			return
		}
		_ = res.Body.Close()
		done <- res.StatusCode
	}()
	if _, err := pw.Write([]byte("half a lay")); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) { // the server has it
		x.Grant.mu.Lock()
		busy := x.uploads[filepath.Base(at)]
		x.Grant.mu.Unlock()
		if busy {
			break
		}
	}
	x.Drop()
	_, _ = pw.Write([]byte("er"))
	_ = pw.Close() // over HTTP/1 the server waits for it before it answers
	if c := <-done; c == 202 {
		t.Error("it wrote on after the end")
	}
	for deadline := time.Now().Add(10 * time.Second); halves(t, x.r) > 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d files of uploads are left", halves(t, x.r))
		}
	}
	for _, r := range []resp{x.put(t, "dep_2", m, mtOCIManifest), do(t, x.srv, "POST", "/v2/"+mine+"/blobs/uploads/", nil), do(t, x.srv, "PATCH", idle, []byte("x")), do(t, x.srv, "GET", "/v2/", nil)} {
		if r.code != 403 {
			t.Errorf("after the end: %d %s", r.code, r.body)
		}
	}
	if x.heard() != 4 {
		t.Errorf("heard of %q", x.refused)
	}
	if _, err := x.r.Resolve(context.Background(), mine, "dep_2"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a build that was dropped has an image: %v", err)
	}
}

// The server was killed while a machine uploaded: its half layer is gone at the
// next start. One of somebody else may still be taken up again.
func TestGrantAfterARestart(t *testing.T) {
	x := grant(t, GrantOptions{}, nil)
	at := do(t, x.srv, "POST", "/v2/"+mine+"/blobs/uploads/", nil).h.Get("Location")
	want(t, do(t, x.srv, "PATCH", at, []byte("half")), 202)
	other := do(t, x.all, "POST", "/v2/kild/app/blobs/uploads/", nil).h.Get("Location")
	want(t, do(t, x.all, "PATCH", other, []byte("half")), 202)
	_, again := open(t, x.r.dir, nil)
	if exists(x.r.uploadPath(filepath.Base(at))) {
		t.Error("half a layer of a build is still there")
	}
	want(t, do(t, again, "GET", at, nil), 404)
	want(t, do(t, again, "GET", other, nil), 204)
}

// pushed reads a manifest that is in the registry.
func pushed(t *testing.T, x *granted, ref string) []byte {
	t.Helper()
	r := do(t, x.all, "GET", "/v2/"+mine+"/manifests/"+ref, nil, "Accept", mtOCIManifest)
	want(t, r, 200)
	return r.body
}

// An upload that takes longer than registry.gc.grace keeps its first layers, and
// they go once the build is over.
func TestGrantOutlastsTheGrace(t *testing.T) {
	x := grant(t, GrantOptions{}, nil)
	m := x.image(t, "linux", "arm64", "the first layer")
	x.r.upMu.Lock()
	x.r.grants[x.Grant] = time.Now().Add(-3 * time.Hour)
	x.r.upMu.Unlock()
	aged := func() {
		t.Helper()
		all, err := listHex(filepath.Join(x.r.dir, "blobs", "sha256"))
		if err != nil || len(all) != 2 {
			t.Fatal(all, err)
		}
		old := time.Now().Add(-2 * time.Hour) // the grace is one
		for _, hx := range all {
			for _, p := range []string{x.r.linkPath(mine, kBlobs, hx), x.r.blobPath(hx)} {
				if err := os.Chtimes(p, old, old); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	aged()
	if _, n, err := x.r.GC(context.Background()); err != nil || n != 0 {
		t.Fatalf("%d removed while it uploads, %v", n, err)
	}
	want(t, x.put(t, digestOf(m), m, mtOCIManifest), 201)
	x.Drop()
	if _, n, err := x.r.GC(context.Background()); err != nil || n != 2 {
		t.Errorf("%d removed after it, %v", n, err)
	}
}

// Garbage collection leaves a layer that a build was just told is here.
func TestGrantKeepsLayers(t *testing.T) {
	x := grant(t, GrantOptions{}, nil)
	layer := pushBlob(t, x.all, mine, []byte("of an image that is gone"))
	hx, _ := parseDigest(layer)
	old := time.Now().Add(-48 * time.Hour)
	for _, p := range []string{x.r.linkPath(mine, kBlobs, hx), x.r.blobPath(hx)} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	want(t, do(t, x.srv, "HEAD", "/v2/"+mine+"/blobs/"+layer, nil), 200)
	if _, n, err := x.r.GC(context.Background()); err != nil || n != 0 {
		t.Fatalf("%d removed, %v", n, err)
	}
	cfg := imageConfig("linux", "arm64")
	want(t, x.put(t, "dep_2", imageManifest(x.layerOf(t, cfg), layer, len(cfg), len("of an image that is gone")), mtOCIManifest), 201)
	if _, err := x.Take(); err != nil {
		t.Error(err)
	}
}

func TestGrantNeedsAName(t *testing.T) {
	r, _ := newReg(t)
	for _, o := range []GrantOptions{{}, {Repo: mine}, {Repo: "../etc", Tag: "a"}, {Repo: mine, Tag: "a/b"}, {Repo: "mirror/docker.io/library/alpine", Tag: "3"}} {
		if _, err := r.Grant(o); err == nil {
			t.Errorf("%+v", o)
		}
	}
	if b, _ := json.Marshal(grantDescriptor{}); !bytes.Contains(b, []byte("digest")) { // the embedded one is read
		t.Errorf("%s", b)
	}
}
