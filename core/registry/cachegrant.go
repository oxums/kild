package registry

// The right of one build on another machine to use the build cache that machines
// share (docs/36 `buildnodes`, D494). It is like Grant, and next to it: a build
// that may read a cache may still read no image, and what it writes to the cache
// is no image.
//
//   - It reads the repositories of its own scope: its branch's, and those the
//     branch falls back to. Nothing in them is from another service.
//   - It writes one tag, and only once its image was taken (Keep). Until then
//     nobody finds anything of it.

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// A build cache in an image manifest, as BuildKit writes it with image-manifest=true.
const cacheConfig = "application/vnd.buildkit.cacheconfig.v0"

// CacheGrant is that right. Keep or Drop ends it.
type CacheGrant struct {
	r       *Registry
	ctx     context.Context
	cancel  context.CancelFunc
	read    []string // repository:tag
	write   *Grant   // nil: it only reads
	refused func(what string)
}

// CacheGrant gives one build the right to read caches, each as repository:tag, and
// to write the one of o. o.Repo "": none. Layers that its image has already are
// not sent twice.
func (r *Registry) CacheGrant(read []string, o GrantOptions, image *Grant) (*CacheGrant, error) {
	g := &CacheGrant{r: r, refused: o.Refused}
	for _, ref := range read {
		repo, tag, _ := strings.Cut(ref, ":")
		if !validName(repo) || !tagRe.MatchString(tag) || r.isMirrorRepo(repo) {
			return nil, errors.New("registry: " + ref + " is no build cache a build may read")
		}
		g.read = append(g.read, ref)
	}
	if o.Repo != "" {
		w, err := r.Grant(o)
		if err != nil {
			return nil, err
		}
		w.cache, w.image = true, image
		g.write = w
	}
	g.ctx, g.cancel = context.WithCancel(context.Background())
	return g, nil
}

// Has says whether a path below /v2/ is about one of its repositories.
func (g *CacheGrant) Has(path string) bool {
	return g != nil && (g.write != nil && strings.HasPrefix(path, "/v2/"+g.write.o.Repo+"/") || g.reads(path) != "")
}

// reads is the repository of a path, "" when it may read none there.
func (g *CacheGrant) reads(path string) string {
	for _, ref := range g.read {
		if repo, _, _ := strings.Cut(ref, ":"); strings.HasPrefix(path, "/v2/"+repo+"/") {
			return repo
		}
	}
	return ""
}

// ServeHTTP answers the machine.
func (g *CacheGrant) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	path := req.URL.EscapedPath()
	repo := g.reads(path)
	rest := strings.TrimPrefix(path, "/v2/"+repo+"/")
	ref, manifest := strings.CutPrefix(rest, "manifests/")
	dg, blob := strings.CutPrefix(rest, "blobs/")
	switch {
	case repo == "" || strings.Contains(rest, "%"):
	case manifest && (req.Method == http.MethodGet || req.Method == http.MethodHead) && (slices.Contains(g.read, repo+":"+ref) || digestOnly(ref)):
		g.pull(w, req, func(w http.ResponseWriter, in *http.Request) error { return g.r.manifestRoute(w, in, repo, ref) })
		return
	case blob && req.Method == http.MethodGet && digestOnly(dg):
		g.pull(w, req, func(w http.ResponseWriter, in *http.Request) error { return g.r.blobRoute(w, in, repo, dg) })
		return
	}
	if g.write != nil && strings.HasPrefix(path, "/v2/"+g.write.o.Repo+"/") {
		g.write.ServeHTTP(w, req)
		return
	}
	what := req.Method + " " + req.URL.Path
	if g.refused != nil {
		g.refused(what)
	}
	w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
	writeErr(w, errf(http.StatusForbidden, "DENIED", "refused: a build on another machine may use the build cache of its own service, and nothing else"))
}

func digestOnly(ref string) bool { _, err := parseDigest(ref); return err == nil }

// pull hands on what a read needs, and nothing else of the request.
func (g *CacheGrant) pull(w http.ResponseWriter, req *http.Request, from func(http.ResponseWriter, *http.Request) error) {
	w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
	if g.ctx.Err() != nil {
		writeErr(w, errGrantEnded)
		return
	}
	in := (&http.Request{Method: req.Method, URL: &url.URL{Path: req.URL.Path}, Header: http.Header{}}).WithContext(req.Context())
	for _, h := range []string{"Accept", "Range"} {
		if v := req.Header.Values(h); len(v) > 0 {
			in.Header[h] = v
		}
	}
	err := from(&endsWith{ResponseWriter: w, ctx: g.ctx}, in)
	if err == nil {
		return
	}
	var re *regErr
	if !errors.As(err, &re) {
		g.r.log.Error("a build's cache could not be read", "path", req.URL.Path, "err", err)
		re = errf(http.StatusInternalServerError, "UNKNOWN", "the server could not read it, and its log says why")
	}
	writeErr(w, re)
}

// endsWith is an answer that stops when the build is over.
type endsWith struct {
	http.ResponseWriter
	ctx context.Context
}

func (w *endsWith) Write(p []byte) (int, error) {
	if w.ctx.Err() != nil {
		return 0, errGrantEnded
	}
	return w.ResponseWriter.Write(p)
}

// Keep ends the right, and what was written is the cache from now on. False: there
// is nothing new, or what came is no cache, and err says what was wrong.
func (g *CacheGrant) Keep() (bool, error) {
	defer g.Drop()
	if g.write == nil {
		return false, nil
	}
	w := g.write
	w.end()
	w.mu.Lock()
	defer w.mu.Unlock()
	top, ok := w.manifests[w.top]
	if !ok {
		return false, w.fault
	}
	if top.m.Subject != nil { // it would hang on another manifest, and stay as long as that
		return false, errors.New("it says something about another image")
	}
	_, err := g.r.storeManifest(w.o.Repo, w.top, top.ct, top.body, []string{w.o.Tag})
	return err == nil, err
}

// Drop ends the right. What was there before stays the cache.
func (g *CacheGrant) Drop() {
	if g == nil {
		return
	}
	g.cancel()
	if g.write != nil {
		g.write.Drop()
	}
}
