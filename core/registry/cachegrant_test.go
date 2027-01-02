package registry

import (
	"fmt"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

const (
	cacheOfMine   = "kild-cache/ws_1/prj_1/svc_1/feature"
	cacheOfMain   = "kild-cache/ws_1/prj_1/svc_1/main"
	cacheOfOthers = "kild-cache/ws_1/prj_1/svc_2/main"
)

// cacheOf sends a build cache of one layer, as BuildKit does, and returns what answered its manifest.
func cacheOf(t *testing.T, srv *httptest.Server, repo, tag, layer string) (resp, string) {
	t.Helper()
	list := []byte(`{"layers":[],"records":[],"of":"` + layer + `"}`)
	dgs := []string{}
	for _, b := range [][]byte{list, []byte(layer)} {
		dg := digestOf(b)
		r := do(t, srv, "POST", "/v2/"+repo+"/blobs/uploads/", nil)
		if r.code != 202 {
			return r, ""
		}
		want(t, do(t, srv, "PUT", r.h.Get("Location")+"?digest="+dg, b, "Content-Type", "application/octet-stream"), 201)
		dgs = append(dgs, dg)
	}
	m := fmt.Appendf(nil, `{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":%q,"digest":%q,"size":%d},"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":%q,"size":%d}]}`,
		mtOCIManifest, cacheConfig, dgs[0], len(list), dgs[1], len(layer))
	return do(t, srv, "PUT", "/v2/"+repo+"/manifests/"+tag, m, "Content-Type", mtOCIManifest), digestOf(m)
}

// A machine that was taken over has the right of one build: it reads the caches of
// that service, writes one tag, and nobody finds that before the image was taken.
func TestCacheOfOneService(t *testing.T) {
	r, all := newReg(t)
	r1, _ := cacheOf(t, all, cacheOfMain, "arm64", "what main left")
	want(t, r1, 201)
	r1, _ = cacheOf(t, all, cacheOfMain, "amd64", "for another processor")
	want(t, r1, 201)
	r1, theirs := cacheOf(t, all, cacheOfOthers, "arm64", "a secret of another service")
	want(t, r1, 201)
	image := grantOf(t, r, all, GrantOptions{})
	right := func() (*CacheGrant, *httptest.Server) {
		g, err := r.CacheGrant([]string{cacheOfMine + ":arm64", cacheOfMain + ":arm64"}, GrantOptions{Repo: cacheOfMine, Tag: "arm64", Arch: "arm64"}, image.Grant)
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(g)
		t.Cleanup(srv.Close)
		return g, srv
	}
	g, srv := right()
	want(t, do(t, srv, "GET", "/v2/"+cacheOfMain+"/manifests/arm64", nil), 200)
	want(t, do(t, srv, "GET", "/v2/"+cacheOfMain+"/blobs/"+digestOf([]byte("what main left")), nil), 200)

	secret := digestOf([]byte("a secret of another service"))
	for _, x := range [][2]string{
		{"GET", "/v2/" + cacheOfOthers + "/manifests/arm64"},
		{"GET", "/v2/" + cacheOfOthers + "/blobs/" + secret},
		{"GET", "/v2/" + cacheOfMain + "/blobs/" + secret}, // it knows the digest, and asks in its own place
		{"GET", "/v2/" + cacheOfMine + "/blobs/" + secret},
		{"HEAD", "/v2/" + cacheOfMine + "/blobs/" + secret},
		{"GET", "/v2/" + cacheOfMain + "/manifests/" + theirs},
		{"GET", "/v2/" + cacheOfMain + "/manifests/amd64"},
		{"GET", "/v2/" + cacheOfMain + "/../../svc_2/main/manifests/arm64"},
		{"GET", "/v2/" + cacheOfMain + "%2f..%2f..%2fsvc_2%2fmain/manifests/arm64"},
		{"GET", "/v2/" + cacheOfMain + "/tags/list"},
		{"GET", "/v2/_catalog"},
		{"DELETE", "/v2/" + cacheOfMine + "/manifests/arm64"},
		{"DELETE", "/v2/" + cacheOfMain + "/manifests/arm64"},
		{"POST", "/v2/" + cacheOfMain + "/blobs/uploads/"},
		{"GET", "/v2/" + mine + "/manifests/dep_1"},
	} {
		if res := do(t, srv, x[0], x[1], nil); res.code < 300 {
			t.Errorf("%s %s: %d %s", x[0], x[1], res.code, res.body)
		}
	}
	// Taking a layer over from another repository, which every registry offers, starts an upload instead.
	want(t, do(t, srv, "POST", "/v2/"+cacheOfMine+"/blobs/uploads/?mount="+secret+"&from="+cacheOfOthers, nil), 202)
	if res := do(t, srv, "GET", "/v2/"+cacheOfMine+"/blobs/"+secret, nil); res.code != 404 {
		t.Errorf("the layer of another service came over: %d", res.code)
	}
	if res, _ := cacheOf(t, srv, cacheOfMine, "main", "x"); res.code < 400 {
		t.Errorf("another tag: %d", res.code)
	}

	// What it sends is the cache once its image was taken, and not before.
	sent, _ := cacheOf(t, srv, cacheOfMine, "arm64", "what this build made")
	want(t, sent, 201)
	want(t, do(t, all, "GET", "/v2/"+cacheOfMine+"/manifests/arm64", nil), 404)
	if ok, err := g.Keep(); !ok || err != nil {
		t.Fatal(ok, err)
	}
	now := do(t, all, "GET", "/v2/"+cacheOfMine+"/manifests/arm64", nil)
	want(t, now, 200)
	if res := do(t, srv, "GET", "/v2/"+cacheOfMain+"/manifests/arm64", nil); res.code < 400 {
		t.Errorf("the right outlived its build: %d", res.code)
	}

	// A build whose image was not taken leaves the cache as it was.
	g, srv = right()
	sent, _ = cacheOf(t, srv, cacheOfMine, "arm64", "poison")
	want(t, sent, 201)
	g.Drop()
	if got := do(t, all, "GET", "/v2/"+cacheOfMine+"/manifests/arm64", nil); string(got.body) != string(now.body) {
		t.Errorf("a build that failed changed the cache: %s", got.body)
	}
}

// Caches that nobody finds any more go, and none that an open build may still read.
func TestOldCachesGo(t *testing.T) {
	r, all := newReg(t)
	age := func(dg string, old time.Duration) {
		hx, _ := parseDigest(dg)
		at := time.Now().Add(-old)
		if err := os.Chtimes(r.linkPath(cacheOfMain, kManifests, hx), at, at); err != nil {
			t.Fatal(err)
		}
	}
	_, old := cacheOf(t, all, cacheOfMain, "arm64", "one")
	_, last := cacheOf(t, all, cacheOfMain, "arm64", "two")
	_, other := cacheOf(t, all, cacheOfMain, "amd64", "three") // an older tag is no older cache
	there := func(what string, dg string, yes bool) {
		t.Helper()
		if _, err := r.Retain(t.Context(), cacheOfMain, 10, nil); err != nil {
			t.Fatal(err)
		}
		if code := do(t, all, "HEAD", "/v2/"+cacheOfMain+"/manifests/"+dg, nil).code; (code == 200) != yes {
			t.Errorf("%s: %d", what, code)
		}
	}
	age(old, 3*time.Hour)
	age(other, 4*time.Hour)
	there("the newest came just now, so a build may have begun with the one before it", old, true)
	g, err := r.Grant(GrantOptions{Repo: mine, Tag: "dep_9", Arch: "arm64"})
	if err != nil {
		t.Fatal(err)
	}
	r.grants[g] = time.Now().Add(-3 * time.Hour)
	age(last, 2*time.Hour)
	there("a build on another machine runs for longer", old, true)
	g.Drop()
	there("nothing may read it any more", old, false)
	there("the cache", last, true)
	there("the cache for another processor", other, true)
}
