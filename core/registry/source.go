package registry

// Where layers come from (Smart layer transfer, D506). The layers of a base image
// are the same everywhere, so a machine that built on one does not send them: this
// server gets them from the registry they are from, once for all images, and a node
// that pulls gets them there too.
//
// An image here always has all its layers. "It is at docker.io" is never a reason to
// keep less: OCI gave that up (non-distributable layers, image-spec 965), because an
// image then works only for as long as somebody else keeps its base and lets you have
// it. So a build hears that a layer is here only once it is, and every way that fails
// ends with the layer being sent as before.
//
// Nothing a machine says is believed (D412). It names an image, and the server reads
// that manifest and the layers itself, each proved by its digest, on the internet only
// and without any login: what is private is sent, and no node is ever pointed at it.
//
// Files: sources/manifests/<hex> is a manifest as its registry has it, and
// sources/layers/<hex> says which repository has that layer.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/distribution/reference"

	"github.com/oxums/kild/core/config"
)

var (
	setSourceWait = config.NewDuration("registry.sources.wait", 45*time.Second,
		config.Desc("Wait for base layers", "With Smart layer transfer, how long a build on a node waits for the server to get a layer of its base image from the registry it is from. After that the node sends the layer. A proxy in front of Kild that ends quiet requests sooner needs less."),
		config.UnitOf("ms"), config.Range(0, 600_000), config.IsAdvanced())
	setSourceMin = config.NewInt("registry.sources.min_size", 16<<10,
		config.Desc("Smallest base layer to get from its registry", "With Smart layer transfer, smaller layers are sent: asking another registry for so little takes longer. Many images share such layers, an empty one above all."),
		config.UnitOf("bytes"), config.Range(1, 1<<30), config.IsAdvanced())
	// SetSourceNodeWait is how long a node waits for a registry before it asks this server.
	SetSourceNodeWait = config.NewDuration("registry.sources.node_wait", 10*time.Second,
		config.Desc("Wait for a registry on a node", "With Smart layer transfer, a node that starts an image gets the layers of its base image from the registry they are from. When nothing arrives for this long, it gets them from the server."),
		config.UnitOf("ms"), config.Range(100, 600_000), config.IsAdvanced())
	// SetSourceRetry counts on the server and on nodes.
	SetSourceRetry = config.NewDuration("registry.sources.retry_after", 10*time.Minute,
		config.Desc("Ask a registry again after", "With Smart layer transfer, a registry that could not be reached or that limits downloads is left alone for this long. Base layers are sent from machine to machine meanwhile."),
		config.UnitOf("ms"), config.Range(0, 24*3_600_000), config.IsAdvanced())
)

// Source is a repository on the internet and the layers of an image that it has.
type Source struct {
	Repository string // "docker.io/library/alpine"
	Layers     []string
}

// sources is what this server is getting, and whom it leaves alone.
type sources struct {
	mu      sync.Mutex
	getting map[string]*getting // by digest
	silent  map[string]time.Time
}

type getting struct {
	done chan struct{}
	err  error
}

func (r *Registry) sourcePath(kind, hx string) string {
	return filepath.Join(r.dir, "sources", kind, hx)
}

// baseOf reads which layers an image on the internet has for arch. With a tag alone it
// is what the tag is now: when that is not what the build got, no layer is the same.
func (r *Registry) baseOf(ctx context.Context, ref, arch string) (repo string, layers []descriptor, err error) {
	if _, err := reference.ParseNormalizedNamed(ref); err != nil { // it becomes a part of the address
		return "", nil, fmt.Errorf("%.200q: %w", ref, errNoReference)
	}
	up, urepo, _ := r.remoteUpstream(ref)
	if !refHostRe.MatchString(up.Name) || !validName(urepo) {
		return "", nil, fmt.Errorf("%.200q: %w", ref, errNoReference)
	}
	if h := hostPort(up.URL); h == RefHost(r.cfg) || h == r.Addr() {
		return "", nil, refusal("it is in Kild's own registry")
	}
	_, dg, _ := strings.Cut(ref, "@")
	if dg == "" {
		if dg, err = r.RemoteDigest(ForFork(ctx), ref); err != nil {
			return "", nil, err
		}
	}
	client, done := r.guardedClient()
	defer done()
	up.client = client
	m, err := r.sourceManifest(ctx, up, urepo, dg)
	if err != nil {
		return "", nil, err
	}
	if len(m.Manifests) > 0 {
		dg = ""
		for _, c := range m.Manifests {
			if p := c.Platform; p != nil && p.OS == "linux" && p.Architecture == arch {
				dg = c.Digest
				break
			}
		}
		if _, err := parseDigest(dg); err != nil {
			return "", nil, fmt.Errorf("%.200q has nothing for linux/%s", ref, arch)
		}
		if m, err = r.sourceManifest(ctx, up, urepo, dg); err != nil {
			return "", nil, err
		}
	}
	least := int64(setSourceMin.Get(r.cfg, config.Instance))
	for _, l := range m.Layers[:min(len(m.Layers), grantLayers)] {
		if _, err := parseDigest(l.Digest); err == nil && l.Size >= least && len(l.URLs) == 0 {
			layers = append(layers, l.descriptor)
		}
	}
	return up.Name + "/" + urepo, layers, nil
}

// sourceManifest is a manifest by its digest. One that was read before is not asked
// for again: it is what Docker Hub counts.
func (r *Registry) sourceManifest(ctx context.Context, up Upstream, urepo, dg string) (*grantManifest, error) {
	hx, err := parseDigest(dg)
	if err != nil {
		return nil, err
	}
	p := r.sourcePath("manifests", hx)
	body, err := os.ReadFile(p)
	if sum := sha256.Sum256(body); err != nil || hex.EncodeToString(sum[:]) != hx {
		if _, body, _, err = r.fetchManifest(ctx, up, urepo, dg, ""); err != nil {
			return nil, err
		}
		if err := writeAtomic(p, body); err != nil {
			return nil, r.diskErr("store a base image's manifest", err)
		}
	}
	touch(p)
	m := &grantManifest{}
	if err := json.Unmarshal(body, m); err != nil {
		return nil, fmt.Errorf("the manifest %s of %s/%s cannot be read: %w", dg, up.Name, urepo, err)
	}
	return m, nil
}

// fromSource writes down who has those of the layers that are here.
func (r *Registry) fromSource(repo string, layers ...descriptor) {
	for _, l := range layers {
		if hx, err := parseDigest(l.Digest); err == nil && exists(r.blobPath(hx)) {
			if p := r.sourcePath("layers", hx); !exists(p) {
				if err := writeAtomic(p, []byte(repo)); err != nil { // the machines that pull it get it from here
					r.log.Warn("could not write down where a layer is from", "layer", l.Digest, "err", err)
				}
			}
		}
	}
}

// Learn finds out which layers of the images that were built here are also where
// their base images are from. Refs without a digest say nothing.
func (r *Registry) Learn(ctx context.Context, ref, arch string) error {
	host, _, _ := SplitImageRef(ref)
	if !strings.Contains(ref, "@") || r.leftAlone(host) {
		return nil
	}
	repo, layers, err := r.baseOf(ForFork(ctx), ref, arch)
	if err != nil {
		r.leave(ctx, host, err)
		return err
	}
	r.fromSource(repo, layers...)
	return nil
}

// Sources are the repositories on the internet that have layers of an image that is
// here: "kild/api@sha256:..." or "kild/api:tag", without the host.
func (r *Registry) Sources(image string) (out []Source) {
	name, ref := splitRef(image)
	layers, err := r.ImageLayers(name, ref)
	if err != nil { // whoever pulls it hears why
		return nil
	}
	at := map[string]int{}
	for _, dg := range layers {
		hx, err := parseDigest(dg)
		if err != nil {
			continue
		}
		b, err := os.ReadFile(r.sourcePath("layers", hx))
		if err != nil || len(b) == 0 {
			continue
		}
		i, ok := at[string(b)]
		if !ok {
			i = len(out)
			at[string(b)] = i
			out = append(out, Source{Repository: string(b)})
		}
		out[i].Layers = append(out[i].Layers, dg)
	}
	return out
}

// leftAlone: this registry did not answer a moment ago.
func (r *Registry) leftAlone(host string) bool {
	r.src.mu.Lock()
	defer r.src.mu.Unlock()
	until, ok := r.src.silent[host]
	if ok && time.Now().After(until) {
		delete(r.src.silent, host)
		ok = false
	}
	return ok
}

// leave has a registry left alone when it is the registry, or the way to it, that
// does not work. An image that is private or not there says nothing about the others.
func (r *Registry) leave(ctx context.Context, host string, err error) {
	var re *regErr
	if errors.Is(context.Cause(ctx), context.Canceled) || errors.As(err, &re) && (re.code == "UNAUTHORIZED" || re.status == http.StatusNotFound) || errors.As(err, new(refusal)) || errors.Is(err, errNoReference) {
		return
	}
	r.src.mu.Lock()
	defer r.src.mu.Unlock()
	if r.src.silent == nil {
		r.src.silent = map[string]time.Time{}
	}
	r.src.silent[host] = time.Now().Add(SetSourceRetry.Get(r.cfg, config.Instance))
}

// get has a layer of repo here. It goes on when who asked has gone: the next build
// needs it too. Two that want the same layer wait for one download.
func (r *Registry) get(ctx context.Context, repo string, l descriptor) error {
	hx, err := parseDigest(l.Digest)
	if err != nil || exists(r.blobPath(hx)) {
		return err
	}
	host, _, _ := strings.Cut(repo, "/")
	if r.leftAlone(host) {
		return errf(http.StatusServiceUnavailable, "UNAVAILABLE", "%s did not answer a moment ago", host)
	}
	r.src.mu.Lock()
	g := r.src.getting[hx]
	if g == nil {
		if r.src.getting == nil {
			r.src.getting = map[string]*getting{}
		}
		g = &getting{done: make(chan struct{})}
		r.src.getting[hx] = g
		go func() {
			g.err = r.download(repo, l, hx)
			if g.err != nil {
				r.leave(context.Background(), host, g.err)
				r.log.Info("could not get a base layer from its registry, so the build sends it", "layer", l.Digest, "from", repo, "err", g.err)
			}
			r.src.mu.Lock()
			delete(r.src.getting, hx)
			r.src.mu.Unlock()
			close(g.done)
		}()
	}
	r.src.mu.Unlock()
	select {
	case <-g.done:
		return g.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Registry) download(repo string, l descriptor, hx string) error {
	ctx, cancel := context.WithCancel(ForFork(context.Background()))
	defer cancel()
	quiet := setMirrorTimeout.Get(r.cfg, config.Instance)
	stuck := time.AfterFunc(quiet, cancel)
	defer stuck.Stop()
	up, urepo, _ := r.remoteUpstream(repo)
	client, done := r.guardedClient()
	defer done()
	up.client = client
	res, err := r.upstream(ctx, up, http.MethodGet, urepo, "/blobs/"+l.Digest, nil)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }() // read below
	if res.StatusCode != http.StatusOK {
		return upstreamErr(up, urepo, l.Digest, res)
	}
	tmp := filepath.Join(r.dir, "mirror-tmp")
	if err := os.MkdirAll(tmp, 0o750); err != nil {
		return r.diskErr("create download directory", err)
	}
	f, err := os.CreateTemp(tmp, "blob-")
	if err != nil {
		return r.diskErr("start download", err)
	}
	defer func() { _ = os.Remove(f.Name()) }() // gone after the rename
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h, moves(func() { stuck.Reset(quiet) })), io.LimitReader(res.Body, l.Size+1))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	switch {
	case err != nil:
		return r.diskErr("download a base layer", err)
	case n != l.Size || hex.EncodeToString(h.Sum(nil)) != hx:
		return fmt.Errorf("%s sent something else than %s", up.Name, l.Digest)
	}
	r.content.RLock()
	defer r.content.RUnlock()
	if err := os.Rename(f.Name(), r.blobPath(hx)); err != nil && !exists(r.blobPath(hx)) {
		return r.diskErr("store blob", err)
	}
	return nil
}

// moves calls itself on every write.
type moves func()

func (m moves) Write(p []byte) (int, error) { m(); return len(p), nil }

// forgetSources removes what is known about layers that are gone, and manifests that
// no build asked for in a while. GC holds the content lock.
func (r *Registry) forgetSources(cutoff time.Time) {
	old := time.Now().Add(-setMirrorTTL.Get(r.cfg, config.Instance))
	for kind, gone := range map[string]func(hx string, at time.Time) bool{
		"layers":    func(hx string, at time.Time) bool { return at.Before(cutoff) && !exists(r.blobPath(hx)) },
		"manifests": func(_ string, at time.Time) bool { return at.Before(cutoff) && at.Before(old) },
	} {
		all, err := listHex(filepath.Join(r.dir, "sources", kind))
		if err != nil {
			r.log.Warn("could not look through the sources of layers; the next collection retries", "err", err)
			continue
		}
		for _, hx := range all {
			if st, err := os.Stat(r.sourcePath(kind, hx)); err == nil && gone(hx, st.ModTime()) {
				_ = os.Remove(r.sourcePath(kind, hx)) // one more round
			}
		}
	}
}

// ---- for one build ----

// bases are the base images that a build named, and what came of it.
type bases struct {
	mu      sync.Mutex
	named   map[string]bool
	reading []chan struct{}
	layers  map[string]*baseLayer // by digest
	saved   map[string]int64      // bytes that were not sent, by registry
	spent   int64
}

type baseLayer struct {
	repo string
	descriptor
	asked bool // it counts
}

// Base hears which image the build starts from, as its steps name it. The machine
// says so, so it only decides which public image this server looks at.
func (g *Grant) Base(ref string) {
	host, _, _ := SplitImageRef(ref)
	b := &g.bases
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.named[ref] || len(b.named) >= g.o.Bases || g.r.leftAlone(host) {
		return
	}
	if b.named == nil {
		b.named, b.layers, b.saved = map[string]bool{}, map[string]*baseLayer{}, map[string]int64{}
	}
	b.named[ref] = true
	read := make(chan struct{})
	b.reading = append(b.reading, read)
	go func() {
		defer close(read)
		repo, layers, err := g.r.baseOf(ForFork(g.ctx), ref, g.o.Arch)
		if err != nil {
			g.r.leave(g.ctx, host, err)
			g.r.log.Info("could not read a base image, so the build sends its layers", "image", ref, "err", err)
			return
		}
		g.r.fromSource(repo, layers...)
		b.mu.Lock()
		defer b.mu.Unlock()
		for _, l := range layers {
			if _, ok := b.layers[l.Digest]; !ok {
				b.layers[l.Digest] = &baseLayer{repo: repo, descriptor: l}
			}
		}
	}()
}

// base has the layer dg in the repository of g when it is one of the base image. The
// build waits for that, but not for long; then it sends the layer.
func (g *Grant) base(ctx context.Context, dg, hx string) bool {
	of := g // a build cache has the layers of the image's bases
	if g.image != nil {
		of = g.image
	}
	b := &of.bases
	ctx, cancel := context.WithTimeout(ctx, setSourceWait.Get(g.r.cfg, config.Instance))
	defer cancel()
	b.mu.Lock()
	reading := b.reading
	b.mu.Unlock()
	for _, read := range reading {
		select {
		case <-read:
		case <-ctx.Done():
			return false
		}
	}
	b.mu.Lock()
	l := b.layers[dg]
	if l != nil && !l.asked {
		if g.o.Max > 0 && l.Size > g.o.Max-b.spent { // what is got for a build has the same limit as what it sends
			l = nil
		} else {
			l.asked = true
			b.spent += l.Size
		}
	}
	b.mu.Unlock()
	if l == nil || of.room() != nil {
		return false
	}
	if err := g.r.get(ctx, l.repo, l.descriptor); err != nil {
		return false
	}
	if st, err := os.Stat(g.r.blobPath(hx)); err != nil || st.Size() != l.Size {
		return false
	}
	g.r.content.RLock()
	err := g.r.linkBlob(g.o.Repo, hx)
	g.r.content.RUnlock()
	if err != nil || !g.r.hasBlob(g.o.Repo, hx) { // GC was faster
		return false
	}
	g.r.fromSource(l.repo, l.descriptor)
	if g == of {
		host, _, _ := strings.Cut(l.repo, "/")
		b.mu.Lock()
		b.saved[host] += l.Size
		b.mu.Unlock()
	}
	return true
}

// Saved is how many bytes of layers the machine did not send, and the registries they
// came from instead: "docker.io and ghcr.io".
func (g *Grant) Saved() (n int64, from string) {
	g.bases.mu.Lock()
	defer g.bases.mu.Unlock()
	for _, size := range g.bases.saved {
		n += size
	}
	return n, strings.Join(slices.Sorted(maps.Keys(g.bases.saved)), " and ")
}
