package registry

// Edge cases of WebAssembly components as OCI artifacts, each pinned below:
//
// Storing (TestWasmPushAndOpen, TestWasmPushLimits, TestWasmPushConcurrent)
//  - the same bytes and title give the same manifest digest; the config has what the spec requires
//  - a title that is a path, has control characters or is far too long
//  - exactly at the limit; one byte over, read no further than that byte; limits of 0, below 0 and the largest int64
//  - cancelled before and during the upload, a client that goes away: nothing is left behind
//  - the same upload many times at once; a repository name that is a path
//
// The bytes (TestWasmKinds)
//  - component; core module; ELF (.cwasm); gzip; zip; text; HTML; empty; cut short; other format versions
//
// Opening (TestWasmOpen, TestWasmRetention)
//  - only in another repository; unknown digest; bad digest; an image; an index; content gone from the disk
//  - opening counts as use for retention, also while a retention pass is running
//  - retention and garbage collection while the component is open
//
// Pulling (TestWasmPull, TestWasmPullRefuses, TestWasmPullCancel)
//  - token auth, a blob redirect to another host, title from the layer or the manifest, Spin's layer type
//  - index: the wasm entry, the only entry, no wasm entry, an index in an index
//  - several layers, Spin application, container image, compressed layer, unknown type, no layer, not a manifest
//  - descriptor over the limit (nothing downloaded), descriptor that lies, wrong layer digest, wrong manifest digest
//  - 404, 401, a body that stops coming and a cancel, a body cut short
//
// Where a reference may point (TestWasmPullGuard, TestWasmPullCredentials, TestBlockedForRefs)
//  - Kild's own registry by its address and by a name that leads to it; localhost, loopback, 0.0.0.0, link-local
//  - a redirect to loopback; metadata and private addresses, also through NAT64 and IPv4-mapped, unless the admin named the registry
//  - things that are not references
//  - a registry that speaks plain HTTP: the error says how to set it up
//  - the login goes to its own registry only: not to a redirect's host, on another port either, nor to a realm that host names

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"
)

// component is a component's header and n more bytes, which nothing here reads.
func component(n int) []byte {
	return append([]byte("\x00asm\x0d\x00\x01\x00"), bytes.Repeat([]byte{7}, n)...)
}

const wasmRepo = "functions/res_01j9zq5x6m7n8p9q0r1s2t3v4w"

// nothingStored fails when the registry holds any blob, repository or upload.
func nothingStored(t *testing.T, r *Registry) {
	t.Helper()
	for _, d := range []string{"uploads", "blobs/sha256", "repos"} {
		ents, err := os.ReadDir(filepath.Join(r.Dir(), filepath.FromSlash(d)))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range ents {
			t.Errorf("left behind: %s/%s", d, e.Name())
		}
	}
}

func wantErr(t *testing.T, err, is error, parts ...string) {
	t.Helper()
	if err == nil || is != nil && !errors.Is(err, is) {
		t.Fatalf("error %v, want one matching %v", err, is)
	}
	for _, p := range parts {
		if !strings.Contains(err.Error(), p) {
			t.Errorf("error %q does not say %q", err, p)
		}
	}
	if strings.Contains(err.Error(), "%!") {
		t.Errorf("badly formatted error %q", err)
	}
}

func readWasm(t *testing.T, r *Registry, repo string, w Wasm) []byte {
	t.Helper()
	got, rc, err := r.OpenWasm(t.Context(), repo, w.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	w.Source = "" // only the pull knows it
	if got != w {
		t.Fatalf("opened %+v, stored %+v", got, w)
	}
	return b
}

func TestWasmPushAndOpen(t *testing.T) {
	r, srv := newReg(t)
	data := component(100_000)
	w, err := r.PushWasm(t.Context(), wasmRepo, bytes.NewReader(data), 1<<20, "app.wasm")
	if err != nil {
		t.Fatal(err)
	}
	if w.Digest != digestOf(data) || w.Size != int64(len(data)) || w.Title != "app.wasm" || w.Source != "" {
		t.Fatalf("stored %+v", w)
	}
	if !bytes.Equal(readWasm(t, r, wasmRepo, w), data) {
		t.Fatal("other bytes came back")
	}

	// What wkg and other readers get over HTTP.
	res := do(t, srv, "GET", "/v2/"+wasmRepo+"/manifests/"+w.Manifest, nil, "Accept", mtOCIManifest)
	want(t, res, 200)
	var m manifest
	if err := json.Unmarshal(res.body, &m); err != nil {
		t.Fatal(err)
	}
	if m.MediaType != mtOCIManifest || m.Config.MediaType != "application/vnd.wasm.config.v0+json" || len(m.Layers) != 1 ||
		m.Layers[0].MediaType != "application/wasm" || m.Layers[0].Digest != w.Digest || m.Layers[0].Annotations["org.opencontainers.image.title"] != "app.wasm" {
		t.Fatalf("manifest %s", res.body)
	}
	res = do(t, srv, "GET", "/v2/"+wasmRepo+"/blobs/"+m.Config.Digest, nil)
	want(t, res, 200)
	if got, exp := string(res.body), `{"architecture":"wasm","component":{"exports":[],"imports":[]},"created":"1970-01-01T00:00:00Z","layerDigests":["`+w.Digest+`"],"os":"wasip2"}`; got != exp {
		t.Fatalf("config %s\nwant   %s", got, exp)
	}

	again, err := r.PushWasm(t.Context(), wasmRepo, bytes.NewReader(data), 1<<20, "app.wasm")
	if err != nil || again != w {
		t.Fatalf("the same upload gave %+v (%v), first %+v", again, err, w)
	}
	other, err := r.PushWasm(t.Context(), wasmRepo, bytes.NewReader(data), 1<<20, "")
	if err != nil || other.Digest != w.Digest || other.Manifest == w.Manifest || other.Title != "" {
		t.Fatalf("without a title: %+v (%v)", other, err)
	}
	for in, out := range map[string]string{
		"target/wasm32-wasip2/release/app.wasm": "app.wasm", `C:\src\app.wasm`: "app.wasm", "a\r\nb.wasm": "ab.wasm",
		"größe.wasm": "größe.wasm", "/": "", ".": "", strings.Repeat("a", 256): "",
	} {
		if got := fileName(in); got != out {
			t.Errorf("fileName(%q) = %q, want %q", in, got, out)
		}
	}
	for _, repo := range []string{"", "../x", "functions/../x", "Functions/x", "functions//x"} {
		_, err := r.PushWasm(t.Context(), repo, bytes.NewReader(data), 1<<20, "")
		wantErr(t, err, nil, "repository name")
		_, err = r.PullWasm(t.Context(), "ghcr.io/o/app:1", repo, 1<<20)
		wantErr(t, err, nil, "repository name")
		_, _, err = r.OpenWasm(t.Context(), repo, w.Manifest)
		wantErr(t, err, nil, "repository name")
	}
}

func TestWasmKinds(t *testing.T) {
	r, _ := newReg(t)
	for _, c := range []struct{ name, data, says string }{
		{"core module", "\x00asm\x01\x00\x00\x00rest", "wasm32-wasip2"},
		{"core module, componentize", "\x00asm\x01\x00\x00\x00", "wasm-tools component new"},
		{"precompiled", "\x7fELF\x02\x01\x01\x00rest", ".cwasm"},
		{"gzip", "\x1f\x8b\x08\x00\x00\x00\x00\x00rest", "gunzip"},
		{"zip", "PK\x03\x04\x14\x00\x00\x00rest", "zip archive"},
		{"wat", "(module (func))", "wasm-tools parse"},
		{"short wat", "(x)", "wasm-tools parse"},
		{"web page", "<!DOCTYPE html>", "error page"},
		{"empty", "", "empty"},
		{"magic only", "\x00asm", "only 4 bytes"},
		{"header cut short", "\x00asm\x0d\x00\x01", "only 7 bytes"},
		{"older component", "\x00asm\x0c\x00\x01\x00rest", "newer or older toolchain"},
		{"final component", "\x00asm\x01\x00\x01\x00rest", "newer or older toolchain"},
		{"other layer", "\x00asm\x0d\x00\x02\x00rest", "layer 2"},
		{"other core version", "\x00asm\x02\x00\x00\x00rest", "format version 2"},
		{"anything else", "\x89PNG\r\n\x1a\nrest", "does not start like"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := r.PushWasm(t.Context(), wasmRepo, strings.NewReader(c.data), 1<<20, "app.wasm")
			wantErr(t, err, ErrNotWasm, c.says)
			_, err = r.PushWasm(t.Context(), wasmRepo, iotest.OneByteReader(strings.NewReader(c.data)), 1<<20, "app.wasm")
			wantErr(t, err, ErrNotWasm, c.says)
		})
	}
	nothingStored(t, r)
}

// counter counts what is read of an endless component.
type counter struct{ n int64 }

func (c *counter) Read(p []byte) (int, error) {
	n := copy(p, component(0)[min(c.n, 8):])
	for i := n; i < len(p); i++ {
		p[i] = 7
	}
	c.n += int64(len(p))
	return len(p), nil
}

func TestWasmPushLimits(t *testing.T) {
	r, _ := newReg(t)
	const limit = 200_000
	for _, lim := range []int64{limit, 8, 7, 1, 0} {
		body := &counter{}
		_, err := r.PushWasm(t.Context(), wasmRepo, body, lim, "")
		wantErr(t, err, ErrTooLarge, fmt.Sprintf("larger than %d bytes", lim))
		if body.n != lim+1 {
			t.Errorf("limit %d: read %d bytes", lim, body.n)
		}
	}
	_, err := r.PushWasm(t.Context(), wasmRepo, &counter{}, -5, "")
	wantErr(t, err, ErrTooLarge)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = r.PushWasm(ctx, wasmRepo, bytes.NewReader(component(10)), limit, "")
	wantErr(t, err, context.Canceled)

	// Cancelled, and gone, when half of it has arrived.
	ctx, cancel = context.WithCancel(t.Context())
	half := io.MultiReader(bytes.NewReader(component(100_000)), readFunc(func(p []byte) (int, error) { cancel(); return copy(p, "more"), nil }), &counter{n: 8})
	_, err = r.PushWasm(ctx, wasmRepo, half, 1<<40, "")
	wantErr(t, err, context.Canceled, "nothing was stored")
	_, err = r.PushWasm(t.Context(), wasmRepo, io.MultiReader(bytes.NewReader(component(100_000)), iotest.ErrReader(io.ErrUnexpectedEOF)), 1<<20, "")
	wantErr(t, err, io.ErrUnexpectedEOF, "nothing was stored")
	_, err = r.PushWasm(t.Context(), wasmRepo, io.MultiReader(strings.NewReader("\x00as"), iotest.ErrReader(io.ErrUnexpectedEOF)), 1<<20, "")
	wantErr(t, err, io.ErrUnexpectedEOF, "nothing was stored")
	nothingStored(t, r)

	for _, lim := range []int64{limit, math.MaxInt64} {
		if w, err := r.PushWasm(t.Context(), wasmRepo, bytes.NewReader(component(limit-8)), lim, ""); err != nil || w.Size != limit {
			t.Fatalf("limit %d: %+v, %v", lim, w, err)
		}
	}
}

type readFunc func([]byte) (int, error)

func (f readFunc) Read(p []byte) (int, error) { return f(p) }

func TestWasmPushConcurrent(t *testing.T) {
	r, _ := newReg(t)
	data := component(300_000)
	got := make([]Wasm, 12)
	var wg sync.WaitGroup
	for i := range got {
		wg.Go(func() {
			w, err := r.PushWasm(context.Background(), wasmRepo, bytes.NewReader(data), 1<<20, "app.wasm")
			if err != nil {
				t.Error(err)
			}
			got[i] = w
		})
		wg.Go(func() { // collections run while the uploads link their blobs
			if _, _, err := r.GC(context.Background()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for _, w := range got {
		if w != got[0] {
			t.Fatalf("%+v and %+v", w, got[0])
		}
	}
	if !bytes.Equal(readWasm(t, r, wasmRepo, got[0]), data) {
		t.Fatal("other bytes came back")
	}
	if ents, _ := os.ReadDir(filepath.Join(r.Dir(), "uploads")); len(ents) != 0 {
		t.Fatalf("%d upload files left", len(ents))
	}
}

func TestWasmOpen(t *testing.T) {
	r, srv := newReg(t)
	w, err := r.PushWasm(t.Context(), wasmRepo, bytes.NewReader(component(10)), 1<<20, "app.wasm")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = r.OpenWasm(t.Context(), "functions/res_other", w.Manifest)
	wantErr(t, err, ErrNotFound, "never uploaded", "registry.retention.keep")
	_, _, err = r.OpenWasm(t.Context(), wasmRepo, digestOf([]byte("nope")))
	wantErr(t, err, ErrNotFound, "registry.retention.keep")
	_, _, err = r.OpenWasm(t.Context(), wasmRepo, w.Digest) // the component's digest is not the artifact's
	wantErr(t, err, ErrNotFound)
	for _, bad := range []string{"", "sha256:12", "sha256:../../x", "md5:abc"} {
		if _, _, err = r.OpenWasm(t.Context(), wasmRepo, bad); err == nil {
			t.Errorf("opened %q", bad)
		}
	}

	img, body := pushImage(t, srv, wasmRepo, "image", []byte("layer"))
	_, _, err = r.OpenWasm(t.Context(), wasmRepo, img)
	wantErr(t, err, ErrNotWasm, "container image")
	idx := fmt.Appendf(nil, `{"schemaVersion":2,"mediaType":%q,"manifests":[{"mediaType":%q,"digest":%q,"size":%d}]}`, mtOCIIndex, mtOCIManifest, img, len(body))
	want(t, do(t, srv, "PUT", "/v2/"+wasmRepo+"/manifests/index", idx, "Content-Type", mtOCIIndex), 201)
	_, _, err = r.OpenWasm(t.Context(), wasmRepo, digestOf(idx))
	wantErr(t, err, ErrNotWasm, "index")

	hx, _ := parseDigest(w.Digest)
	if err := os.Remove(r.blobPath(hx)); err != nil {
		t.Fatal(err)
	}
	_, _, err = r.OpenWasm(t.Context(), wasmRepo, w.Manifest)
	wantErr(t, err, ErrNotFound)
}

func TestWasmRetention(t *testing.T) {
	r, _ := newReg(t)
	push := func(n int) Wasm {
		w, err := r.PushWasm(t.Context(), wasmRepo, bytes.NewReader(component(n)), 1<<20, "app.wasm")
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	a, b, c := push(1), push(2), push(3)
	retain := func(keep, removed int, protect func(string) bool) {
		t.Helper()
		if n, err := r.Retain(t.Context(), wasmRepo, keep, protect); err != nil || n != removed {
			t.Fatalf("retention removed %d (%v), want %d", n, err, removed)
		}
	}

	// All are old, a is used again: it is the one kept.
	backdate(t, r.Dir())
	_ = readWasm(t, r, wasmRepo, a)
	// b is used while the pass runs, after it was listed as old.
	retain(1, 1, func(dg string) bool {
		if dg == b.Manifest {
			_ = readWasm(t, r, wasmRepo, b)
		}
		return false
	})
	_, _, err := r.OpenWasm(t.Context(), wasmRepo, c.Manifest)
	wantErr(t, err, ErrNotFound, "registry.retention.keep")

	// Removed and collected while open: the reader keeps its file, or the
	// system refuses the delete (Windows) and a later collection does it.
	_, rc, err := r.OpenWasm(t.Context(), wasmRepo, a.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	retain(0, 2, nil)
	backdate(t, r.Dir())
	if _, _, err := r.GC(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	if err != nil || !bytes.Equal(got, component(1)) {
		t.Fatalf("read %d bytes, %v", len(got), err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.GC(t.Context()); err != nil {
		t.Fatal(err)
	}
	if left, _ := listHex(filepath.Join(r.Dir(), "blobs", "sha256")); len(left) != 0 {
		t.Fatalf("%d blobs left", len(left))
	}

	// A stored artifact's own blobs outlive any collection.
	d := push(4)
	backdate(t, r.Dir())
	if _, _, err := r.GC(t.Context()); err != nil {
		t.Fatal(err)
	}
	_ = readWasm(t, r, wasmRepo, d)
}

func TestWasmStarter(t *testing.T) {
	f, err := os.Open(filepath.FromSlash("../../tools/f-wasm/tests/guests/starter.wasm"))
	if err != nil {
		t.Skip("no starter.wasm: ", err)
	}
	defer func() { _ = f.Close() }()
	r, _ := newReg(t)
	w, err := r.PushWasm(t.Context(), wasmRepo, f, 1<<30, f.Name())
	if err != nil || w.Title != "starter.wasm" {
		t.Fatalf("%+v, %v", w, err)
	}
	if b := readWasm(t, r, wasmRepo, w); digestOf(b) != w.Digest {
		t.Fatal("other bytes came back")
	}
}

// wasmUpstream is a registry with token auth whose blobs live on another host.
type wasmUpstream struct {
	srv, cdn  *httptest.Server
	manifests map[string]string // tag or digest → body
	blobs     map[string]string
	blob      http.HandlerFunc // replaces what the CDN answers

	mu     sync.Mutex
	logins []string // Authorization the token endpoint got
	cdnGot []string // Authorization the CDN got
	pulls  int      // blobs asked for
}

func newWasmUpstream(t *testing.T) *wasmUpstream {
	u := &wasmUpstream{manifests: map[string]string{}, blobs: map[string]string{}}
	u.cdn = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		u.mu.Lock()
		u.cdnGot = append(u.cdnGot, req.Header.Get("Authorization"))
		u.mu.Unlock()
		if u.blob != nil {
			u.blob(w, req)
			return
		}
		b, ok := u.blobs[strings.TrimPrefix(req.URL.Path, "/")]
		if !ok {
			http.NotFound(w, req)
			return
		}
		_, _ = io.WriteString(w, b)
	}))
	t.Cleanup(u.cdn.Close)
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/token" {
			u.mu.Lock()
			u.logins = append(u.logins, req.Header.Get("Authorization"))
			u.mu.Unlock()
			if strings.Contains(req.URL.Query().Get("scope"), "o/private") {
				http.Error(w, "no", http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"token":"t0k"}`)
			return
		}
		if req.Header.Get("Authorization") != "Bearer t0k" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+u.srv.URL+`/token",service="fake"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, ref, _ := strings.Cut(req.URL.Path, "/manifests/")
		if m, ok := u.manifests[ref]; ok {
			w.Header().Set("Content-Type", mtOCIManifest)
			_, _ = io.WriteString(w, m)
			return
		}
		if _, dg, ok := strings.Cut(req.URL.Path, "/blobs/"); ok {
			u.mu.Lock()
			u.pulls++
			u.mu.Unlock()
			http.Redirect(w, req, u.cdn.URL+"/"+dg, http.StatusTemporaryRedirect)
			return
		}
		http.NotFound(w, req)
	}))
	t.Cleanup(u.srv.Close)
	return u
}

// put stores a manifest under its digest and tag.
func (u *wasmUpstream) put(tag, body string) string {
	dg := digestOf([]byte(body))
	u.manifests[tag], u.manifests[dg] = body, body
	return dg
}

// art is a manifest with one layer per type|data pair.
func (u *wasmUpstream) art(layers ...string) string {
	var ls []descriptor
	for _, l := range layers {
		mt, data, _ := strings.Cut(l, "|")
		dg := digestOf([]byte(data))
		u.blobs[dg] = data
		ls = append(ls, descriptor{MediaType: mt, Digest: dg, Size: int64(len(data))})
	}
	b, _ := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": mtOCIManifest, "layers": ls,
		"config": descriptor{MediaType: "application/vnd.oci.empty.v1+json", Digest: digestOf([]byte("{}")), Size: 2}})
	return string(b)
}

// file is the settings that make u reachable as reg.test, with a login for it.
func (u *wasmUpstream) file(more ...any) map[string]any {
	ups := append([]any{
		map[string]any{"name": "reg.test", "url": u.srv.URL, "enabled": true},
		map[string]any{"name": "cdn.test", "url": u.cdn.URL, "enabled": true},
	}, more...)
	return map[string]any{"registry.mirror.upstreams": ups,
		"registry.mirror.logins": `{"auths":{"reg.test":{"username":"me","password":"pw"}}}`}
}

func TestWasmPull(t *testing.T) {
	u := newWasmUpstream(t)
	r, _ := open(t, t.TempDir(), u.file())
	data := string(component(50_000))
	layer := descriptor{MediaType: mtWasm, Digest: digestOf([]byte(data)), Size: int64(len(data)), Annotations: map[string]string{titleKey: "dist/app.wasm"}}
	u.blobs[layer.Digest] = data
	wkg, _ := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": mtOCIManifest, "layers": []descriptor{layer},
		"config": descriptor{MediaType: mtWasmConfig, Digest: digestOf([]byte("cfg")), Size: 3}})
	dg := u.put("1.2", string(wkg))

	w, err := r.PullWasm(t.Context(), " reg.test/o/app:1.2\n", wasmRepo, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if w.Digest != layer.Digest || w.Title != "app.wasm" || w.Source != "reg.test/o/app@"+dg {
		t.Fatalf("pulled %+v", w)
	}
	if string(readWasm(t, r, wasmRepo, w)) != data {
		t.Fatal("other bytes came back")
	}
	if len(u.logins) != 1 || !strings.HasPrefix(u.logins[0], "Basic ") {
		t.Fatalf("token requests %q, want one with the login", u.logins)
	}
	if len(u.cdnGot) != 1 || u.cdnGot[0] != "" {
		t.Fatalf("the redirect's host got the credentials %q", u.cdnGot)
	}
	// By its source, and uploaded by hand: the same artifact.
	again, err := r.PullWasm(t.Context(), w.Source, wasmRepo, 1<<20)
	if err != nil || again != w {
		t.Fatalf("pinned: %+v, %v", again, err)
	}
	pushed, err := r.PushWasm(t.Context(), wasmRepo, strings.NewReader(data), 1<<20, "app.wasm")
	if err != nil || pushed.Manifest != w.Manifest {
		t.Fatalf("pushed: %+v, %v", pushed, err)
	}

	entry := func(dg, os, arch string) string {
		return fmt.Sprintf(`{"mediaType":%q,"digest":%q,"size":1,"platform":{"os":%q,"architecture":%q}}`, mtOCIManifest, dg, os, arch)
	}
	index := func(entries ...string) string {
		return fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"manifests":[%s]}`, mtOCIIndex, strings.Join(entries, ","))
	}
	linux := u.put("linux", u.art("application/vnd.oci.image.layer.v1.tar+gzip|x"))
	spin := u.put("spin", u.art(mtWasmOld+"|"+string(component(5))))
	multi := u.put("multi", index(entry(linux, "linux", "amd64"), entry(dg, "wasip2", "wasm")))
	only := u.put("only", index(fmt.Sprintf(`{"mediaType":%q,"digest":%q,"size":1}`, mtOCIManifest, spin)))
	for ref, exp := range map[string][2]string{
		"reg.test/o/app:multi": {layer.Digest, multi},
		"reg.test/o/app:only":  {digestOf(component(5)), only},
		"reg.test/o/app:spin":  {digestOf(component(5)), spin},
	} {
		w, err := r.PullWasm(t.Context(), ref, wasmRepo, 1<<20)
		if err != nil || w.Digest != exp[0] || w.Source != "reg.test/o/app@"+exp[1] {
			t.Errorf("%s: %+v, %v", ref, w, err)
		}
	}

	u.put("titled", strings.Replace(u.art(mtWasm+"|"+data), `{`, `{"annotations":{"org.opencontainers.image.title":"whole.wasm"},`, 1))
	if w, err := r.PullWasm(t.Context(), "reg.test/o/app:titled", wasmRepo, 1<<20); err != nil || w.Title != "whole.wasm" {
		t.Errorf("a title on the manifest: %+v, %v", w, err)
	}

	// Nothing of these is stored.
	r, _ = open(t, t.TempDir(), u.file())
	u.put("linuxes", index(entry(linux, "linux", "amd64"), entry(linux, "linux", "arm64")))
	u.put("nested", index(entry(multi, "", "")))
	u.put("badchild", index(entry("../../x", "wasip2", "wasm")))
	for tag, says := range map[string]string{"linuxes": "no entry for the architecture wasm", "nested": "index of other manifests"} {
		_, err := r.PullWasm(t.Context(), "reg.test/o/app:"+tag, wasmRepo, 1<<20)
		wantErr(t, err, ErrNotWasm, says, "wkg oci push reg.test/o/app:"+tag+" app.wasm")
	}
	_, err = r.PullWasm(t.Context(), "reg.test/o/app:badchild", wasmRepo, 1<<20)
	wantErr(t, err, nil, "not a valid digest")
	nothingStored(t, r)
}

func TestWasmPullRefuses(t *testing.T) {
	u := newWasmUpstream(t)
	r, _ := open(t, t.TempDir(), u.file())
	comp := mtWasm + "|" + string(component(1000))
	for name, c := range map[string]struct {
		manifest string
		is       error
		says     string
	}{
		"image":      {u.art("application/vnd.oci.image.layer.v1.tar+gzip|a", "application/vnd.oci.image.layer.v1.tar+gzip|b"), ErrNotWasm, "container image"},
		"docker":     {u.art("application/vnd.docker.image.rootfs.diff.tar.gzip|a"), ErrNotWasm, "container image"},
		"untyped":    {u.art("application/vnd.oci.image.layer.v1.tar|" + string(component(5))), ErrNotWasm, "pushed without its type"},
		"layers":     {u.art(comp, mtWasm+"|"+string(component(9))), ErrNotWasm, "2 layers"},
		"spinapp":    {u.art(mtWasmOld+"|"+string(component(9)), mtSpinApp+"|{}"), ErrNotWasm, "Spin application"},
		"compressed": {u.art("application/wasm+gzip|x"), ErrNotWasm, "compressed"},
		"unknown":    {u.art("text/plain|x"), ErrNotWasm, `"text/plain"`},
		"empty":      {u.art(), ErrNotWasm, "no layer"},
		"module":     {u.art(mtWasm + "|\x00asm\x01\x00\x00\x00"), ErrNotWasm, "wasm32-wasip2"},
		"cwasm":      {u.art(mtWasm + "|\x7fELF\x02\x01\x01\x00"), ErrNotWasm, ".cwasm"},
		"html":       {"<html>", nil, "not a manifest"},
		"sha512":     {strings.ReplaceAll(u.art(comp), digestOf(component(1000)), "sha512:abc"), nil, "sha256 digests only"},
		"lies":       {strings.Replace(u.art(mtWasm+"|"+string(component(5000))), `"size":5008`, `"size":10`, 1), ErrTooLarge, "larger than 2000 bytes"},
		"noblob":     {strings.ReplaceAll(u.art(comp), digestOf(component(1000)), digestOf([]byte("gone"))), ErrNotFound, "does not exist"},
	} {
		u.put(name, c.manifest)
		_, err := r.PullWasm(t.Context(), "reg.test/o/app:"+name, wasmRepo, 2000)
		wantErr(t, err, c.is, "pulling reg.test/o/app:"+name, c.says)
	}

	u.put("big", u.art(mtWasm+"|"+string(component(5000))))
	u.pulls = 0
	_, err := r.PullWasm(t.Context(), "reg.test/o/app:big", wasmRepo, 2000)
	wantErr(t, err, ErrTooLarge, "5008 bytes, more than 2000")
	if u.pulls != 0 {
		t.Error("the layer was asked for although its descriptor is over the limit")
	}

	good := u.put("good", u.art(comp))
	u.blobs[digestOf(component(1000))] = string(component(999))
	_, err = r.PullWasm(t.Context(), "reg.test/o/app:good", wasmRepo, 2000)
	wantErr(t, err, nil, digestOf(component(999)), "nothing was stored")
	u.manifests[good] = u.art(comp) + " "
	_, err = r.PullWasm(t.Context(), "reg.test/o/app@"+good, wasmRepo, 2000)
	wantErr(t, err, nil, "digest", good)

	_, err = r.PullWasm(t.Context(), "reg.test/o/app:nope", wasmRepo, 2000)
	wantErr(t, err, ErrNotFound, "check the image name and tag")
	_, err = r.PullWasm(t.Context(), "reg.test/o/private:1", wasmRepo, 2000)
	wantErr(t, err, nil, "registry.mirror.logins")
	nothingStored(t, r)
}

func TestWasmPullCancel(t *testing.T) {
	u := newWasmUpstream(t)
	r, _ := open(t, t.TempDir(), u.file())
	u.put("1", u.art(mtWasm+"|"+string(component(100_000))))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	u.blob = func(w http.ResponseWriter, req *http.Request) {
		_, _ = w.Write(component(50_000))
		_ = http.NewResponseController(w).Flush()
		time.AfterFunc(50*time.Millisecond, cancel)
		<-req.Context().Done() // no more comes
	}
	_, err := r.PullWasm(ctx, "reg.test/o/app:1", wasmRepo, 1<<20)
	wantErr(t, err, context.Canceled)

	u.blob = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100008")
		_, _ = w.Write(component(50_000))
	}
	_, err = r.PullWasm(t.Context(), "reg.test/o/app:1", wasmRepo, 1<<20)
	wantErr(t, err, io.ErrUnexpectedEOF, "nothing was stored")
	nothingStored(t, r)
}

func TestWasmPullGuard(t *testing.T) {
	u := newWasmUpstream(t)
	inner := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("a server on loopback was reached") }))
	defer inner.Close()

	// Another name for this very server, which the admin even allows.
	r, srv := newReg(t)
	other, err := r.PushWasm(t.Context(), "functions/res_other", bytes.NewReader(component(3)), 1<<20, "secret.wasm")
	if err != nil {
		t.Fatal(err)
	}
	me, _ := open(t, r.Dir(), u.file(map[string]any{"name": "kild.test", "url": srv.URL, "enabled": true}))
	me.self = r.self // srv is me
	_, err = me.PullWasm(t.Context(), "kild.test/functions/res_other@"+other.Manifest, wasmRepo, 1<<20)
	wantErr(t, err, nil, "Kild's own registry", "upload the .wasm file")
	if strings.Contains(err.Error(), "internet connection") {
		t.Errorf("sends the user to the network: %v", err)
	}

	file := u.file(map[string]any{"name": "plain.test", "url": "https" + strings.TrimPrefix(u.srv.URL, "http"), "enabled": true})
	file["registry.listen"] = "registry.internal:5100"
	r, _ = open(t, t.TempDir(), file)
	for ref, says := range map[string]string{
		"plain.test/o/app:1": "it speaks plain HTTP",
		"registry.internal:5100/functions/res_other:latest":                     "Kild's own registry",
		strings.TrimPrefix(inner.URL, "http://") + "/o/app:1":                   "registry.mirror.upstreams",
		strings.Replace(inner.URL, "http://127.0.0.1", "localhost", 1) + "/o/a": "registry.mirror.upstreams",
		"[::1]:5000/o/app:1":              "registry.mirror.upstreams",
		"[::ffff:127.0.0.1]:5000/o/app:1": "is not an artifact reference",
		"0.0.0.0:5000/o/app:1":            "registry.mirror.upstreams",
		"169.254.169.254/o/app:1":         "registry.mirror.upstreams",
		"100.100.100.200/o/app:1":         "registry.mirror.upstreams",
		"":                                "is not an artifact reference",
		"https://ghcr.io/o/app:1":         "is not an artifact reference",
		"oci://ghcr.io/o/app:1":           "is not an artifact reference",
		"ghcr.io/../../o/app:1":           "is not an artifact reference",
		"ghcr.io?x=/o/app:1":              "is not an artifact reference",
		"ghcr.io/o/app@sha256:12":         "is not an artifact reference",
		"ghcr.io/o/app:1?x":               "is not an artifact reference",
		"me:pw@ghcr.io/o/app:1":           "is not an artifact reference",
	} {
		_, err := r.PullWasm(t.Context(), ref, wasmRepo, 1<<20)
		wantErr(t, err, nil, says)
	}

	u.put("1", u.art(mtWasm+"|"+string(component(5))))
	u.blob = func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, inner.URL+"/v2/functions/res_other/blobs/x", http.StatusFound)
	}
	_, err = r.PullWasm(t.Context(), "reg.test/o/app:1", wasmRepo, 1<<20)
	wantErr(t, err, nil, "127.0.0.1", "may not reach")
	nothingStored(t, r)
}

// The host a blob redirects to asks for a login: it must not get the registry's.
func TestWasmPullCredentials(t *testing.T) {
	u := newWasmUpstream(t)
	r, _ := open(t, t.TempDir(), u.file())
	u.put("1", u.art(mtWasm+"|"+string(component(5))))
	u.blob = func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/token" {
			_, _ = io.WriteString(w, `{"token":"other"}`)
			return
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+u.cdn.URL+`/token",service="evil"`)
		w.WriteHeader(http.StatusUnauthorized)
	}
	if _, err := r.PullWasm(t.Context(), "reg.test/o/app:1", wasmRepo, 1<<20); err == nil {
		t.Fatal("pulled")
	}
	if len(u.cdnGot) == 0 {
		t.Fatal("the redirect was not followed")
	}
	for _, a := range u.cdnGot {
		if a != "" {
			t.Errorf("the redirect's host got %q", a)
		}
	}
}

func TestBlockedForRefs(t *testing.T) {
	for ip, exp := range map[string]bool{
		"127.0.0.1": true, "127.8.9.1": true, "::1": true, "0.0.0.0": true, "::": true, "::ffff:127.0.0.1": true,
		"169.254.169.254": true, "169.254.170.2": true, "fe80::1%eth0": true, "fe80::a9fe:a9fe": true, "::ffff:169.254.169.254": true,
		"fd00:ec2::254": true, "fd20:ce::254": true, "168.63.129.16": true, "100.100.100.200": true, "224.0.0.1": true,
		"64:ff9b::7f00:1": true, "64:ff9b::a9fe:a9fe": true, "64:ff9b::a83f:8110": true,
		"10.0.0.5": true, "192.168.1.10": true, "172.16.0.1": true, "fd12:3456::1": true, "::ffff:10.0.0.5": true, "64:ff9b::a00:5": true,
		"140.82.121.34": false, "2606:50c0:8000::154": false, "64:ff9b::8c52:7922": false,
	} {
		if got := blockedForRefs(netip.MustParseAddr(ip)); got != exp {
			t.Errorf("blockedForRefs(%s) = %v, want %v", ip, got, exp)
		}
	}
}
