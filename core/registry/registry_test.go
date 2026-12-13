package registry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

type resp struct {
	code int
	h    http.Header
	body []byte
}

func (r resp) errCode() string {
	var e struct{ Errors []struct{ Code string } }
	if json.Unmarshal(r.body, &e) != nil || len(e.Errors) == 0 {
		return ""
	}
	return e.Errors[0].Code
}

func open(t *testing.T, dir string, file map[string]any) (*Registry, *httptest.Server) {
	t.Helper()
	r, err := Open(Options{Dir: dir, Config: config.NewResolver(nil, file)})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(r.Handler())
	t.Cleanup(srv.Close)
	return r, srv
}

func newReg(t *testing.T) (*Registry, *httptest.Server) { return open(t, t.TempDir(), nil) }

func do(t *testing.T, srv *httptest.Server, method, path string, body []byte, hdr ...string) resp {
	t.Helper()
	if !strings.HasPrefix(path, "http") {
		path = srv.URL + path
	}
	req, err := http.NewRequest(method, path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Add(hdr[i], hdr[i+1])
	}
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return resp{res.StatusCode, res.Header, b}
}

func want(t *testing.T, r resp, code int) {
	t.Helper()
	if r.code != code {
		t.Fatalf("status %d, want %d: %s", r.code, code, r.body)
	}
}

func digestOf(b []byte) string { s := sha256.Sum256(b); return "sha256:" + hex.EncodeToString(s[:]) }

func pushBlob(t *testing.T, srv *httptest.Server, repo string, data []byte) string {
	t.Helper()
	dg := digestOf(data)
	want(t, do(t, srv, "POST", "/v2/"+repo+"/blobs/uploads/?digest="+dg, data, "Content-Type", "application/octet-stream"), 201)
	return dg
}

func imageManifest(cfg, layer string, cfgSize, layerSize int) []byte {
	return fmt.Appendf(nil, `{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":%q,"size":%d}]}`,
		mtOCIManifest, cfg, cfgSize, layer, layerSize)
}

// pushImage pushes a config, one layer and a manifest tagged tag.
func pushImage(t *testing.T, srv *httptest.Server, repo, tag string, layer []byte) (string, []byte) {
	t.Helper()
	cfg := []byte(`{"architecture":"amd64","os":"linux","n":"` + tag + `"}`)
	cd, ld := pushBlob(t, srv, repo, cfg), pushBlob(t, srv, repo, layer)
	m := imageManifest(cd, ld, len(cfg), len(layer))
	r := do(t, srv, "PUT", "/v2/"+repo+"/manifests/"+tag, m, "Content-Type", mtOCIManifest)
	want(t, r, 201)
	if r.h.Get("Docker-Content-Digest") != digestOf(m) {
		t.Fatalf("digest header %q", r.h.Get("Docker-Content-Digest"))
	}
	return digestOf(m), m
}

func TestPing(t *testing.T) {
	_, srv := newReg(t)
	r := do(t, srv, "GET", "/v2/", nil)
	want(t, r, 200)
	if r.h.Get("Docker-Distribution-API-Version") != "registry/2.0" {
		t.Fatal("missing API version header")
	}
	if c := do(t, srv, "GET", "/v2/Bad/tags/list", nil).errCode(); c != "NAME_INVALID" {
		t.Fatalf("code %q", c)
	}
}

// containerd/BuildKit: HEAD, POST, PATCH chunks, PUT ?digest with the last chunk.
func TestChunkedPush(t *testing.T) {
	_, srv := newReg(t)
	data := bytes.Repeat([]byte("kild-layer-"), 1000)
	dg := digestOf(data)
	want(t, do(t, srv, "HEAD", "/v2/app/blobs/"+dg, nil), 404)

	r := do(t, srv, "POST", "/v2/app/blobs/uploads/", nil)
	want(t, r, 202)
	loc := r.h.Get("Location")
	if loc == "" || r.h.Get("Docker-Upload-UUID") == "" || r.h.Get("Range") != "0-0" {
		t.Fatalf("bad headers %v", r.h)
	}
	r = do(t, srv, "PATCH", loc, data[:4000], "Content-Range", "0-3999", "Content-Type", "application/octet-stream")
	want(t, r, 202)
	if r.h.Get("Range") != "0-3999" {
		t.Fatalf("range %q", r.h.Get("Range"))
	}
	// out of order
	r = do(t, srv, "PATCH", loc, data[5000:6000], "Content-Range", "5000-5999")
	want(t, r, 416)
	if r.h.Get("Range") != "0-3999" {
		t.Fatalf("416 range %q", r.h.Get("Range"))
	}
	r = do(t, srv, "GET", loc, nil)
	want(t, r, 204)
	if r.h.Get("Range") != "0-3999" {
		t.Fatalf("status range %q", r.h.Get("Range"))
	}
	r = do(t, srv, "PATCH", loc, data[4000:8000]) // streamed, no Content-Range
	want(t, r, 202)
	r = do(t, srv, "PUT", loc+"?digest="+dg, data[8000:], "Content-Range", fmt.Sprintf("8000-%d", len(data)-1))
	want(t, r, 201)
	if r.h.Get("Location") != "/v2/app/blobs/"+dg || r.h.Get("Docker-Content-Digest") != dg {
		t.Fatalf("bad headers %v", r.h)
	}
	r = do(t, srv, "HEAD", "/v2/app/blobs/"+dg, nil)
	want(t, r, 200)
	if r.h.Get("Content-Length") != fmt.Sprint(len(data)) || r.h.Get("Docker-Content-Digest") != dg {
		t.Fatalf("bad HEAD %v", r.h)
	}
	r = do(t, srv, "GET", "/v2/app/blobs/"+dg, nil, "Range", "bytes=10-19")
	want(t, r, 206)
	if !bytes.Equal(r.body, data[10:20]) {
		t.Fatal("range body")
	}
	want(t, do(t, srv, "GET", loc, nil), 404) // session is gone
	want(t, do(t, srv, "HEAD", "/v2/other/blobs/"+dg, nil), 404)
}

func TestMonolithicAndDigestMismatch(t *testing.T) {
	r, srv := newReg(t)
	pushBlob(t, srv, "app", []byte("hello"))
	res := do(t, srv, "POST", "/v2/app/blobs/uploads/?digest="+digestOf([]byte("other")), []byte("hello"))
	want(t, res, 400)
	if res.errCode() != "DIGEST_INVALID" {
		t.Fatal(res.errCode())
	}
	// chunked mismatch discards the session
	res = do(t, srv, "POST", "/v2/app/blobs/uploads/", nil)
	loc := res.h.Get("Location")
	want(t, do(t, srv, "PUT", loc+"?digest="+digestOf([]byte("x")), []byte("y")), 400)
	want(t, do(t, srv, "GET", loc, nil), 404)
	if ents, _ := os.ReadDir(filepath.Join(r.Dir(), "uploads")); len(ents) != 0 {
		t.Fatalf("uploads left: %d", len(ents))
	}
	// DELETE upload
	loc = do(t, srv, "POST", "/v2/app/blobs/uploads/", nil).h.Get("Location")
	want(t, do(t, srv, "DELETE", loc, nil), 204)
	want(t, do(t, srv, "GET", loc, nil), 404)
	if c := do(t, srv, "POST", "/v2/app/blobs/uploads/?digest=sha512:abc", nil).errCode(); c != "DIGEST_INVALID" {
		t.Fatal(c)
	}
}

func TestMount(t *testing.T) {
	_, srv := newReg(t)
	dg := pushBlob(t, srv, "a", []byte("shared"))
	r := do(t, srv, "POST", "/v2/b/blobs/uploads/?mount="+dg+"&from=a", nil)
	want(t, r, 201)
	if r.h.Get("Location") != "/v2/b/blobs/"+dg {
		t.Fatal(r.h.Get("Location"))
	}
	want(t, do(t, srv, "HEAD", "/v2/b/blobs/"+dg, nil), 200)
	// unknown blob: fall back to a new session
	r = do(t, srv, "POST", "/v2/c/blobs/uploads/?mount="+digestOf([]byte("nope"))+"&from=a", nil)
	want(t, r, 202)
	if r.h.Get("Docker-Upload-UUID") == "" {
		t.Fatal("no session")
	}
}

func TestManifests(t *testing.T) {
	reg, srv := newReg(t)
	cd := pushBlob(t, srv, "app", []byte("{}"))
	missing := imageManifest(cd, digestOf([]byte("missing")), 2, 7)
	r := do(t, srv, "PUT", "/v2/app/manifests/v1", missing, "Content-Type", mtOCIManifest)
	want(t, r, 400)
	if r.errCode() != "MANIFEST_BLOB_UNKNOWN" {
		t.Fatal(r.errCode())
	}
	if c := do(t, srv, "PUT", "/v2/app/manifests/v1", missing, "Content-Type", "application/vnd.docker.distribution.manifest.v1+json").errCode(); c != "MANIFEST_INVALID" {
		t.Fatal(c)
	}
	dg, m := pushImage(t, srv, "app", "v1", []byte("layer"))
	for _, ref := range []string{"v1", dg} {
		r = do(t, srv, "GET", "/v2/app/manifests/"+ref, nil, "Accept", mtOCIManifest+", "+mtDockerManifest)
		want(t, r, 200)
		if !bytes.Equal(r.body, m) || r.h.Get("Content-Type") != mtOCIManifest || r.h.Get("Docker-Content-Digest") != dg {
			t.Fatalf("GET %s: %v", ref, r.h)
		}
	}
	r = do(t, srv, "HEAD", "/v2/app/manifests/v1", nil)
	want(t, r, 200)
	if r.h.Get("Content-Length") != fmt.Sprint(len(m)) {
		t.Fatal("HEAD length")
	}
	// Accept negotiation: a client that only takes Docker types does not get an OCI manifest
	want(t, do(t, srv, "GET", "/v2/app/manifests/v1", nil, "Accept", mtDockerManifest), 404)
	want(t, do(t, srv, "GET", "/v2/app/manifests/v1", nil, "Accept", "*/*"), 200)
	// digest in URL must match
	if c := do(t, srv, "PUT", "/v2/app/manifests/"+digestOf([]byte("x")), m, "Content-Type", mtOCIManifest).errCode(); c != "DIGEST_INVALID" {
		t.Fatal(c)
	}
	// too large
	big := append(m[:len(m)-1:len(m)-1], []byte(`,"annotations":{"x":"`+strings.Repeat("a", 5<<20)+`"}}`)...)
	want(t, do(t, srv, "PUT", "/v2/app/manifests/big", big, "Content-Type", mtOCIManifest), 413)

	d, err := reg.Resolve(context.Background(), "app", "v1")
	if err != nil || d.Digest != dg || d.Size != int64(len(m)) || d.MediaType != mtOCIManifest {
		t.Fatal(d, err)
	}
	if _, err := reg.Resolve(context.Background(), "app", "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err := reg.Tag(context.Background(), "app", dg, "stable"); err != nil {
		t.Fatal(err)
	}
	want(t, do(t, srv, "GET", "/v2/app/manifests/stable", nil), 200)
	want(t, do(t, srv, "DELETE", "/v2/app/manifests/stable", nil), 202)
	want(t, do(t, srv, "GET", "/v2/app/manifests/stable", nil), 404)
	want(t, do(t, srv, "GET", "/v2/app/manifests/v1", nil), 200)
	// ?tag= on a digest push (end-7b)
	want(t, do(t, srv, "PUT", "/v2/app/manifests/"+dg+"?tag=a&tag=b", m, "Content-Type", mtOCIManifest), 201)
	tags, _ := reg.Tags(context.Background(), "app")
	if strings.Join(tags, ",") != "a,b,v1" {
		t.Fatal(tags)
	}
}

func TestIndexAndImageSize(t *testing.T) {
	reg, srv := newReg(t)
	shared := []byte("shared-layer-bytes")
	cfg1, cfg2 := []byte(`{"os":"linux","architecture":"amd64"}`), []byte(`{"os":"linux","architecture":"arm64"}`)
	sd, c1, c2 := pushBlob(t, srv, "app", shared), pushBlob(t, srv, "app", cfg1), pushBlob(t, srv, "app", cfg2)
	m1, m2 := imageManifest(c1, sd, len(cfg1), len(shared)), imageManifest(c2, sd, len(cfg2), len(shared))
	idx := fmt.Appendf(nil, `{"schemaVersion":2,"mediaType":%q,"manifests":[{"mediaType":%q,"digest":%q,"size":%d,"platform":{"os":"linux","architecture":"amd64"}},{"mediaType":%q,"digest":%q,"size":%d}]}`,
		mtOCIIndex, mtOCIManifest, digestOf(m1), len(m1), mtOCIManifest, digestOf(m2), len(m2))
	r := do(t, srv, "PUT", "/v2/app/manifests/multi", idx, "Content-Type", mtOCIIndex)
	want(t, r, 400)
	if r.errCode() != "MANIFEST_BLOB_UNKNOWN" {
		t.Fatal(r.errCode())
	}
	want(t, do(t, srv, "PUT", "/v2/app/manifests/"+digestOf(m1), m1, "Content-Type", mtOCIManifest), 201)
	want(t, do(t, srv, "PUT", "/v2/app/manifests/"+digestOf(m2), m2, "Content-Type", mtOCIManifest), 201)
	want(t, do(t, srv, "PUT", "/v2/app/manifests/multi", idx, "Content-Type", mtOCIIndex), 201)
	size, err := reg.ImageSize(context.Background(), "app", digestOf(idx))
	if err != nil {
		t.Fatal(err)
	}
	if exp := int64(len(idx) + len(m1) + len(m2) + len(cfg1) + len(cfg2) + len(shared)); size != exp {
		t.Fatalf("size %d, want %d", size, exp)
	}
}

func TestTagsAndCatalogPagination(t *testing.T) {
	_, srv := newReg(t)
	dg, m := pushImage(t, srv, "team/app", "a", []byte("l"))
	for _, tag := range []string{"b", "c", "d", "e"} {
		want(t, do(t, srv, "PUT", "/v2/team/app/manifests/"+tag, m, "Content-Type", mtOCIManifest), 201)
	}
	_ = dg
	var body struct{ Tags []string }
	r := do(t, srv, "GET", "/v2/team/app/tags/list?n=2", nil)
	want(t, r, 200)
	_ = json.Unmarshal(r.body, &body)
	if strings.Join(body.Tags, ",") != "a,b" || !strings.Contains(r.h.Get("Link"), `last=b`) || !strings.Contains(r.h.Get("Link"), `rel="next"`) {
		t.Fatalf("page 1: %v %q", body.Tags, r.h.Get("Link"))
	}
	r = do(t, srv, "GET", "/v2/team/app/tags/list?n=2&last=d", nil)
	_ = json.Unmarshal(r.body, &body)
	if strings.Join(body.Tags, ",") != "e" || r.h.Get("Link") != "" {
		t.Fatalf("last page: %v %q", body.Tags, r.h.Get("Link"))
	}
	r = do(t, srv, "GET", "/v2/team/app/tags/list?n=0", nil)
	_ = json.Unmarshal(r.body, &body)
	if len(body.Tags) != 0 || r.h.Get("Link") != "" {
		t.Fatal("n=0")
	}
	if c := do(t, srv, "GET", "/v2/nope/tags/list", nil).errCode(); c != "NAME_UNKNOWN" {
		t.Fatal(c)
	}
	pushBlob(t, srv, "zz", []byte("x"))
	var cat struct{ Repositories []string }
	_ = json.Unmarshal(do(t, srv, "GET", "/v2/_catalog", nil).body, &cat)
	if strings.Join(cat.Repositories, ",") != "team/app,zz" {
		t.Fatal(cat.Repositories)
	}
}

func backdate(t *testing.T, root string) {
	old := time.Now().Add(-48 * time.Hour)
	_ = filepath.Walk(root, func(p string, _ os.FileInfo, err error) error {
		if err == nil {
			_ = os.Chtimes(p, old, old)
		}
		return nil
	})
}

func TestDeleteAndGC(t *testing.T) {
	reg, srv := newReg(t)
	ctx := context.Background()
	layer := []byte("layer-to-free")
	dg, _ := pushImage(t, srv, "app", "v1", layer)
	keepDg, _ := pushImage(t, srv, "app", "v2", []byte("layer-to-keep"))
	want(t, do(t, srv, "DELETE", "/v2/app/manifests/"+dg, nil), 202)
	want(t, do(t, srv, "GET", "/v2/app/manifests/v1", nil), 404)
	// just uploaded: grace keeps it
	if _, n, err := reg.GC(ctx); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	stray := pushBlob(t, srv, "app", []byte("in-flight, no manifest yet"))
	backdate(t, reg.Dir())
	freshStray := pushBlob(t, srv, "app", []byte("fresh in-flight"))
	freed, n, err := reg.GC(ctx)
	if err != nil || n != 4 || freed == 0 { // v1 manifest, its config, its layer, the old stray
		t.Fatal(freed, n, err)
	}
	for _, d := range []string{digestOf(layer), stray} {
		want(t, do(t, srv, "HEAD", "/v2/app/blobs/"+d, nil), 404)
	}
	want(t, do(t, srv, "HEAD", "/v2/app/blobs/"+freshStray, nil), 200)
	want(t, do(t, srv, "GET", "/v2/app/manifests/"+keepDg, nil), 200)
	want(t, do(t, srv, "HEAD", "/v2/app/blobs/"+digestOf([]byte("layer-to-keep")), nil), 200)
	// blob delete
	want(t, do(t, srv, "DELETE", "/v2/app/blobs/"+freshStray, nil), 202)
	want(t, do(t, srv, "HEAD", "/v2/app/blobs/"+freshStray, nil), 404)
}

func TestRetention(t *testing.T) {
	reg, srv := newReg(t)
	ctx := context.Background()
	var dgs []string
	for i := range 4 {
		dg, _ := pushImage(t, srv, "app", fmt.Sprint("b", i), fmt.Appendf(nil, "layer-%d", i))
		hx, _ := parseDigest(dg)
		at := time.Now().Add(time.Duration(i-10) * time.Minute)
		_ = os.Chtimes(reg.linkPath("app", kManifests, hx), at, at)
		dgs = append(dgs, dg)
	}
	// a signature referring to b0 rides along with it
	sigCfg := pushBlob(t, srv, "app", []byte("{}"))
	sig := fmt.Appendf(nil, `{"schemaVersion":2,"mediaType":%q,"artifactType":"application/vnd.dev.cosign","config":{"mediaType":"application/vnd.oci.empty.v1+json","digest":%q,"size":2},"layers":[],"subject":{"mediaType":%q,"digest":%q,"size":1}}`,
		mtOCIManifest, sigCfg, mtOCIManifest, dgs[0])
	r := do(t, srv, "PUT", "/v2/app/manifests/"+digestOf(sig), sig, "Content-Type", mtOCIManifest)
	want(t, r, 201)
	if r.h.Get("OCI-Subject") != dgs[0] {
		t.Fatal("OCI-Subject", r.h.Get("OCI-Subject"))
	}
	var idx struct{ Manifests []descriptor }
	r = do(t, srv, "GET", "/v2/app/referrers/"+dgs[0]+"?artifactType=application/vnd.dev.cosign", nil)
	_ = json.Unmarshal(r.body, &idx)
	if len(idx.Manifests) != 1 || idx.Manifests[0].Digest != digestOf(sig) || r.h.Get("OCI-Filters-Applied") != "artifactType" {
		t.Fatalf("referrers %s", r.body)
	}

	// keep newest 1 (b3) + protected b0 (with its signature)
	n, err := reg.Retain(ctx, "app", 1, func(d string) bool { return d == dgs[0] })
	if err != nil || n != 2 {
		t.Fatal(n, err)
	}
	tags, _ := reg.Tags(ctx, "app")
	if strings.Join(tags, ",") != "b0,b3" {
		t.Fatal(tags)
	}
	want(t, do(t, srv, "GET", "/v2/app/manifests/"+digestOf(sig), nil), 200)
	// unprotect: b0 and its signature go
	if n, err = reg.Retain(ctx, "app", 1, nil); err != nil || n != 2 {
		t.Fatal(n, err)
	}
	r = do(t, srv, "GET", "/v2/app/referrers/"+dgs[0], nil)
	want(t, r, 200)
	_ = json.Unmarshal(r.body, &idx)
	if len(idx.Manifests) != 0 {
		t.Fatal("referrer survived")
	}
}

func TestRestartPersistence(t *testing.T) {
	dir := t.TempDir()
	_, srv := open(t, dir, nil)
	dg, m := pushImage(t, srv, "app", "v1", []byte("persist"))
	data := []byte("half-done-upload-continues-after-restart")
	loc := do(t, srv, "POST", "/v2/app/blobs/uploads/", nil).h.Get("Location")
	want(t, do(t, srv, "PATCH", loc, data[:10], "Content-Range", "0-9"), 202)
	srv.Close()

	_, srv2 := open(t, dir, nil)
	r := do(t, srv2, "GET", "/v2/app/manifests/v1", nil)
	want(t, r, 200)
	if !bytes.Equal(r.body, m) || r.h.Get("Docker-Content-Digest") != dg {
		t.Fatal("manifest after restart")
	}
	r = do(t, srv2, "GET", loc, nil)
	want(t, r, 204)
	if r.h.Get("Range") != "0-9" {
		t.Fatal(r.h.Get("Range"))
	}
	want(t, do(t, srv2, "PUT", loc+"?digest="+digestOf(data), data[10:], "Content-Range", fmt.Sprintf("10-%d", len(data)-1)), 201)
	want(t, do(t, srv2, "GET", "/v2/app/blobs/"+digestOf(data), nil), 200)
}

func TestConcurrentSameBlob(t *testing.T) {
	reg, srv := newReg(t)
	data := bytes.Repeat([]byte("same"), 50_000)
	dg := digestOf(data)
	var wg sync.WaitGroup
	errs := make(chan string, 20)
	for i := range 20 {
		wg.Go(func() {
			repo := fmt.Sprint("r", i%3)
			var r resp
			if i%2 == 0 {
				r = do(t, srv, "POST", "/v2/"+repo+"/blobs/uploads/?digest="+dg, data)
			} else {
				loc := do(t, srv, "POST", "/v2/"+repo+"/blobs/uploads/", nil).h.Get("Location")
				do(t, srv, "PATCH", loc, data[:1000], "Content-Range", "0-999")
				r = do(t, srv, "PUT", loc+"?digest="+dg, data[1000:])
			}
			if r.code != 201 {
				errs <- fmt.Sprint(r.code, string(r.body))
			}
		})
	}
	// concurrent tag writes too
	dg0, m := pushImage(t, srv, "r0", "t", []byte("x"))
	for i := range 10 {
		wg.Go(func() {
			if r := do(t, srv, "PUT", fmt.Sprint("/v2/r0/manifests/t", i), m, "Content-Type", mtOCIManifest); r.code != 201 {
				errs <- string(r.body)
			}
		})
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
	tags, _ := reg.Tags(context.Background(), "r0")
	if len(tags) != 11 {
		t.Fatal(tags)
	}
	_ = dg0
	r := do(t, srv, "GET", "/v2/r1/blobs/"+dg, nil)
	want(t, r, 200)
	if !bytes.Equal(r.body, data) {
		t.Fatal("blob corrupted")
	}
	if ents, _ := os.ReadDir(filepath.Join(reg.Dir(), "uploads")); len(ents) != 0 {
		t.Fatalf("uploads left: %d", len(ents))
	}
}

func TestAuth(t *testing.T) {
	_, srv := open(t, t.TempDir(), map[string]any{"registry.auth.username": "kild", "registry.auth.password": "s3cret"})
	r := do(t, srv, "GET", "/v2/", nil)
	want(t, r, 401)
	if r.errCode() != "UNAUTHORIZED" || !strings.HasPrefix(r.h.Get("WWW-Authenticate"), "Basic") {
		t.Fatal(r.h)
	}
	req, _ := http.NewRequest("GET", srv.URL+"/v2/", nil)
	req.SetBasicAuth("kild", "wrong")
	res, _ := srv.Client().Do(req)
	_ = res.Body.Close()
	if res.StatusCode != 401 {
		t.Fatal(res.StatusCode)
	}
	req.SetBasicAuth("kild", "s3cret")
	res, _ = srv.Client().Do(req)
	_ = res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal(res.StatusCode)
	}
}

func TestStartAndPortInUse(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	busy, err := Open(Options{Dir: t.TempDir(), Config: config.NewResolver(nil, map[string]any{"registry.listen": ln.Addr().String()})})
	if err != nil {
		t.Fatal(err)
	}
	if err := busy.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "KILD_REGISTRY_LISTEN") {
		t.Fatal(err)
	}
	reg, err := Open(Options{Dir: t.TempDir(), Config: config.NewResolver(nil, map[string]any{"registry.listen": "127.0.0.1:0"})})
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	res, err := http.Get("http://" + reg.Addr() + "/v2/")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := reg.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestExpireUploads(t *testing.T) {
	reg, srv := newReg(t)
	loc := do(t, srv, "POST", "/v2/app/blobs/uploads/", nil).h.Get("Location")
	if n, _ := reg.ExpireUploads(context.Background()); n != 0 {
		t.Fatal("fresh upload expired")
	}
	backdate(t, filepath.Join(reg.Dir(), "uploads"))
	if n, err := reg.ExpireUploads(context.Background()); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	want(t, do(t, srv, "GET", loc, nil), 404)
}

// TestMaintainProtect: the protect hook loads once per pass, its images
// survive retention, and a hook that fails prunes nothing.
func TestMaintainProtect(t *testing.T) {
	reg, srv := open(t, t.TempDir(), map[string]any{"registry.retention.keep": 1})
	ctx := context.Background()
	var dgs []string
	for i := range 3 {
		dg, _ := pushImage(t, srv, "app", fmt.Sprint("b", i), fmt.Appendf(nil, "layer-%d", i))
		hx, _ := parseDigest(dg)
		at := time.Now().Add(time.Duration(i-10) * time.Minute)
		_ = os.Chtimes(reg.linkPath("app", kManifests, hx), at, at)
		dgs = append(dgs, dg)
	}
	reg.SetProtect(func(context.Context) (func(string, string) bool, error) { return nil, errors.New("db down") })
	if err := reg.maintain(ctx); err == nil || !strings.Contains(err.Error(), "nothing pruned") {
		t.Fatal(err)
	}
	if tags, _ := reg.Tags(ctx, "app"); len(tags) != 3 {
		t.Fatal("pruned without a protect set:", tags)
	}
	loads := 0
	reg.SetProtect(func(context.Context) (func(string, string) bool, error) {
		loads++
		return func(repo, d string) bool { return repo == "app" && d == dgs[0] }, nil
	})
	if err := reg.maintain(ctx); err != nil {
		t.Fatal(err)
	}
	if tags, _ := reg.Tags(ctx, "app"); strings.Join(tags, ",") != "b0,b2" || loads != 1 {
		t.Fatal(tags, loads)
	}
}

func TestRefHost(t *testing.T) {
	for listen, want := range map[string]string{"127.0.0.1:5100": "127.0.0.1:5100", ":5100": "127.0.0.1:5100", "0.0.0.0:5200": "127.0.0.1:5200", "10.0.0.2:5100": "10.0.0.2:5100"} {
		if got := RefHost(config.NewResolver(nil, map[string]any{"registry.listen": listen})); got != want {
			t.Errorf("listen %q: got %q, want %q", listen, got, want)
		}
	}
}
