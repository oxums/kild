package buildnodes

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/registry"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
)

// sendCache hands in a build cache as BuildKit does, and returns what the server said to it.
func (c *call) sendCache(layer []byte) int {
	repo, tag, _ := strings.Cut(c.req.Remote.Shared.Exports[0].Attrs["ref"], ":")
	list := []byte(`{"layers":[],"records":[]}`)
	for _, b := range [][]byte{list, layer} {
		r := c.ask("POST", "/v2/"+repo+"/blobs/uploads/", nil)
		if r.Code == http.StatusAccepted {
			r = c.ask("PUT", r.Header().Get("Location")+"?digest="+digest(b), b)
		}
		if r.Code != http.StatusCreated {
			return r.Code
		}
	}
	m := fmt.Appendf(nil, `{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.buildkit.cacheconfig.v0","digest":%q,"size":%d},"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":%q,"size":%d}]}`,
		manifestType, digest(list), len(list), digest(layer), len(layer))
	return c.ask("PUT", "/v2/"+repo+"/manifests/"+tag, m, "Content-Type", manifestType).Code
}

// The next machine starts from the cache that the last one left. Whatever goes wrong with
// that cache, the image is there and the cache is the one from before. A fork has no part in it.
func TestSharedCache(t *testing.T) {
	const most = 1 << 20
	f := newFleet(t, map[string]any{"build.nodes.upload_max": most})
	const repo = "kild-cache/ws/prj_1/svc_1/main"
	var does func(c *call)
	work := func(ctx context.Context, c *call) error { does(c); return good(ctx, c) }
	a := f.add("a", mine, work)
	b := f.add("b", mine, work)
	finds := func(c *call, want string) {
		t.Helper()
		r := c.ask("GET", "/v2/"+repo+"/manifests/"+mine, nil)
		if want == "" {
			if r.Code != http.StatusNotFound {
				t.Errorf("there was a cache before the first build: %d %s", r.Code, r.Body)
			}
			return
		}
		if l := c.ask("GET", "/v2/"+repo+"/blobs/"+digest([]byte(want)), nil); r.Code != 200 || !strings.Contains(r.Body.String(), digest([]byte(want))) || l.Body.String() != want {
			t.Errorf("%s found %d %s, and the layer %d", c.m.id, r.Code, r.Body, l.Code)
		}
	}
	n := 0
	build := func(change func(*order), what func(c *call)) string {
		t.Helper()
		n++
		o := f.order(fmt.Sprintf("dep_%d", n), mine)
		ref := []*buildcachev1.CacheRef{{Type: "registry", Attrs: map[string]string{"ref": registry.RefHost(f.o.Config) + "/" + repo + ":" + mine, "mode": "max"}}}
		o.Share, o.Request.Cache.Imports, o.Request.Cache.Exports = true, ref, ref
		if change != nil {
			change(o)
		}
		does = what
		if err := o.build(); err != nil || o.result.GetDigest() != f.stored(o.Deployment) {
			t.Errorf("build %d has no image: %v, %v", n, err, o.result)
		}
		return o.said()
	}
	has(t, "the first", build(nil, func(c *call) {
		finds(c, "")
		if code := c.sendCache([]byte("left by one")); code != http.StatusCreated {
			t.Errorf("its cache was not taken: %d", code)
		}
	}), "The other machines have the build cache of this build now")

	for _, m := range []*machine{a, b} { // whichever built it: the other one is the only one left
		if m.count() == 1 {
			f.change(m.id, func(p *nodes.BuildPlace) { p.Out = "It is unreachable" })
		}
	}
	has(t, "one whose agent knows nothing of it", build(nil, func(c *call) { finds(c, "left by one") }), "sent no build cache")
	has(t, "one with too much", build(nil, func(c *call) {
		if code := c.sendCache(bytes.Repeat([]byte("x"), most+1)); code < 400 {
			t.Errorf("a cache over the limit was taken: %d", code)
		}
	}), "the other machines do not get the build cache of this build", "build.nodes.upload_max")
	build(func(o *order) { o.Untrusted = true }, func(c *call) {
		if c.req.Remote.Shared != nil {
			t.Errorf("a fork was told of the cache: %v", c.req.Remote.Shared)
		}
		for _, x := range [][2]string{{"GET", "manifests/" + mine}, {"GET", "blobs/" + digest([]byte("left by one"))}, {"POST", "blobs/uploads/"}} {
			if r := c.ask(x[0], "/v2/"+repo+"/"+x[1], nil); r.Code != http.StatusForbidden {
				t.Errorf("a fork asked for %s %s: %d", x[0], x[1], r.Code)
			}
		}
	})
	build(nil, func(c *call) { finds(c, "left by one"); c.sendCache([]byte("left by one")) })
}
