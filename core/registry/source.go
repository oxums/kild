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
// Nothing a machine says is believed (D412), and nothing a registry on the internet
// says: anybody can run one. So the server reads the manifest and the layers itself,
// each proved by its digest, on the internet only and without any login: what is
// private is sent, and no node is ever pointed at it. That a layer a manifest lists is
// here already proves nothing, since it may be one of another service, until this server
// got it from the internet once. And what one image is made from says nothing about
// other images, or whoever lists alpine's layers would be asked for them by all nodes.
//
// Files: sources/manifests/<hex> is a manifest as its registry has it,
// sources/public/<hex> says that this server got that layer from the internet, and
// sources/images/<hex> which layers of that image are in which repositories there.

import (
	"bytes"
	"cmp"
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
	"sync/atomic"
	"syscall"
	"time"

	"github.com/distribution/reference"

	"github.com/oxums/kild/core/config"
)

var (
	setSourceWait = config.NewDuration("registry.sources.wait", 45*time.Second,
		config.Desc("Wait for base layers", "With Smart layer transfer, how long a build on a node waits for the server to get the layers of its base images from the registry they are from. After that the node sends them. A proxy in front of Kild that ends quiet requests sooner needs less. 0: it does not wait, and the node sends everything."),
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
	Repository string   `json:"repository"` // "docker.io/library/alpine"
	Layers     []string `json:"layers"`
}

// sources is what this server is getting, and whom it leaves alone.
type sources struct {
	mu      sync.Mutex
	getting map[string]*getting // by repository@digest: another one may have it while this one does not answer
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
		if n := bytes.Count(body, []byte(",")); n > grantThings { // as for what a build sends: they take far more memory than they are long
			return nil, fmt.Errorf("the manifest %s of %s/%s lists %d things", dg, up.Name, urepo, n)
		}
		if err := writeAtomic(p, body); err != nil { // the next build asks for it again
			r.log.Warn("could not keep a base image's manifest", "err", r.diskErr("store it", err))
		}
	}
	touch(p)
	m := &grantManifest{}
	if err := json.Unmarshal(body, m); err != nil {
		return nil, fmt.Errorf("the manifest %s of %s/%s cannot be read: %w", dg, up.Name, urepo, err)
	}
	return m, nil
}

// Learn finds out which layers of an image that was built here are also where its base
// images are from: docker.io/library/alpine:3.20@sha256:... All are asked at the same
// time: after one that is slow, the next would look as if it was.
func (r *Registry) Learn(ctx context.Context, image string, bases, arches []string) {
	var mu sync.Mutex
	from := map[string]string{}
	var all sync.WaitGroup
	for _, ref := range bases {
		host, _, _ := SplitImageRef(ref)
		all.Go(func() {
			for _, arch := range arches {
				if r.leftAlone(host) {
					return
				}
				repo, layers, err := r.baseOf(ForFork(ctx), ref, arch)
				if err != nil {
					r.leave(host, err)
					r.log.Info("could not read a base image, so nodes get its layers from here", "image", ref, "err", err)
					continue
				}
				mu.Lock()
				for _, l := range layers {
					if from[l.Digest] == "" {
						from[l.Digest] = repo
					}
				}
				mu.Unlock()
			}
		})
	}
	all.Wait()
	r.remember(image, from)
}

// remember writes down where else layers of an image are. from is by digest, and may
// have layers that are not in the image: those of an earlier stage.
func (r *Registry) remember(image string, from map[string]string) {
	hx, err := parseDigest(image)
	if err != nil || len(from) == 0 {
		return
	}
	in := map[string]bool{}
	r.layersOf(hx, in)
	at := map[string][]string{}
	for dg, repo := range from {
		if in[dg] {
			at[repo] = append(at[repo], dg)
		}
	}
	if len(at) == 0 {
		return
	}
	var out []Source
	for _, repo := range slices.Sorted(maps.Keys(at)) {
		slices.Sort(at[repo])
		out = append(out, Source{Repository: repo, Layers: at[repo]})
	}
	b, _ := json.Marshal(out)
	if err := writeOnce(r.sourcePath("images", hx), b); err != nil { // nodes get them from here
		r.log.Warn("could not write down where layers of an image are from", "image", image, "err", err)
	}
}

// layersOf adds the layers of an image, for every processor it is for.
func (r *Registry) layersOf(hx string, in map[string]bool) {
	m, err := r.readManifest(hx)
	if err != nil { // whoever pulls it hears why
		return
	}
	for _, l := range m.Layers {
		in[l.Digest] = true
	}
	for _, d := range m.Manifests {
		if c, err := parseDigest(d.Digest); err == nil && isManifest(d.MediaType) {
			r.layersOf(c, in)
		}
	}
}

// Sources are the repositories on the internet that have layers of an image that is
// here: "kild/api@sha256:..." or "kild/api:tag", without the host.
func (r *Registry) Sources(image string) (out []Source) {
	d, err := r.resolve(splitRef(image))
	if err != nil { // whoever pulls it hears why
		return nil
	}
	hx, _ := parseDigest(d.Digest)
	if b, err := os.ReadFile(r.sourcePath("images", hx)); err == nil {
		_ = json.Unmarshal(b, &out) // written whole, or not at all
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

// errSilent is a registry that began to send a layer and then sent nothing more.
var errSilent = errors.New("nothing came for a while (registry.mirror.upstream_timeout)")

// leave has a registry left alone when it does not answer, or limits downloads. Anything
// else is about one image: whoever names one that is broken must not keep others from it.
func (r *Registry) leave(host string, err error) {
	var re *regErr
	if errors.Is(err, context.Canceled) || errors.As(err, new(refusal)) || // the build is over; and where Kild does not go
		!errors.Is(err, errSilent) && !errors.Is(err, context.DeadlineExceeded) && !(errors.As(err, &re) && (re.code == "UNAVAILABLE" || re.code == "TOOMANYREQUESTS")) {
		return
	}
	r.src.mu.Lock()
	defer r.src.mu.Unlock()
	if r.src.silent == nil {
		r.src.silent = map[string]time.Time{}
	}
	maps.DeleteFunc(r.src.silent, func(_ string, until time.Time) bool { return time.Now().After(until) })
	r.src.silent[host] = time.Now().Add(SetSourceRetry.Get(r.cfg, config.Instance))
}

// public: this layer is here, and this server got it from the internet once.
func (r *Registry) public(hx string) bool {
	return exists(r.sourcePath("public", hx)) && exists(r.blobPath(hx))
}

// get has a layer here that this server got from the internet itself. Two builds that
// want the same one wait for one download, which ends with the build that began it: it
// costs the machine that named it nothing, so nothing of it may stay.
func (g *Grant) get(ctx context.Context, repo string, l descriptor, hx string) error {
	r := g.r
	host, _, _ := strings.Cut(repo, "/")
	for {
		if r.public(hx) {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if r.leftAlone(host) {
			return errf(http.StatusServiceUnavailable, "UNAVAILABLE", "%s did not answer a moment ago", host)
		}
		r.src.mu.Lock()
		d := r.src.getting[repo+"@"+l.Digest]
		if d == nil {
			if g.bases.getting.Add(1) > grantUploads { // each is a file and a connection
				g.bases.getting.Add(-1)
				r.src.mu.Unlock()
				return errf(http.StatusTooManyRequests, "TOOMANYREQUESTS", "this build waits for %d base layers", grantUploads)
			}
			if r.src.getting == nil {
				r.src.getting = map[string]*getting{}
			}
			d = &getting{done: make(chan struct{})}
			r.src.getting[repo+"@"+l.Digest] = d
			go func() {
				defer g.bases.getting.Add(-1)
				d.err = r.download(ForFork(g.ctx), repo, l, hx, g.room)
				if d.err != nil && g.ctx.Err() == nil {
					r.leave(host, d.err)
					r.log.Info("could not get a base layer from its registry, so the build sends it", "layer", l.Digest, "from", repo, "err", d.err)
				}
				r.src.mu.Lock()
				delete(r.src.getting, repo+"@"+l.Digest)
				r.src.mu.Unlock()
				close(d.done)
			}()
		}
		r.src.mu.Unlock()
		select {
		case <-d.done:
			if !errors.Is(d.err, context.Canceled) {
				return d.err
			}
			// The build that began it is over, and this one is not.
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (r *Registry) download(ctx context.Context, repo string, l descriptor, hx string, room func() error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	quiet := setMirrorTimeout.Get(r.cfg, config.Instance)
	stuck := time.AfterFunc(quiet, func() { cancel(errSilent) })
	defer stuck.Stop()
	up, urepo, _ := r.remoteUpstream(repo)
	client, done := r.guardedClient()
	defer done()
	up.client = client
	res, err := r.upstream(ctx, up, http.MethodGet, urepo, "/blobs/"+l.Digest, nil)
	if err != nil {
		return cmp.Or(context.Cause(ctx), err)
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
	looked := int64(0)
	n, err := io.Copy(io.MultiWriter(f, h, came(func(n int) error {
		stuck.Reset(quiet)
		if looked += int64(n); looked < grantLook {
			return nil
		}
		looked = 0
		return room() // others fill the disk meanwhile
	})), io.LimitReader(res.Body, l.Size+1))
	if err != nil && !errors.Is(err, syscall.ENOSPC) {
		_ = f.Close() // it is removed
		return cmp.Or(context.Cause(ctx), fmt.Errorf("the download from %s broke off: %w", up.Name, err))
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	switch {
	case err != nil:
		return r.diskErr("store a base layer", err)
	case n != l.Size || hex.EncodeToString(h.Sum(nil)) != hx:
		return fmt.Errorf("%s sent something else than %s", up.Name, l.Digest)
	}
	r.content.RLock()
	defer r.content.RUnlock()
	if err := os.Rename(f.Name(), r.blobPath(hx)); err != nil && !exists(r.blobPath(hx)) {
		return r.diskErr("store blob", err)
	}
	if err := writeOnce(r.sourcePath("public", hx), []byte(repo)); err != nil {
		return r.diskErr("write down that a layer is public", err)
	}
	return nil
}

// came hears of every write, and may end it.
type came func(n int) error

func (c came) Write(p []byte) (int, error) { return len(p), c(len(p)) }

// forgetSources removes what is known about layers and images that are gone, and
// manifests that no build asked for in a while. GC holds the content lock.
func (r *Registry) forgetSources(cutoff time.Time) {
	old := time.Now().Add(-setMirrorTTL.Get(r.cfg, config.Instance))
	left := func(hx string, _ time.Time) bool { return !exists(r.blobPath(hx)) }
	for kind, gone := range map[string]func(hx string, at time.Time) bool{
		"public": left, "images": left,
		"manifests": func(_ string, at time.Time) bool { return at.Before(old) },
	} {
		all, err := listHex(filepath.Join(r.dir, "sources", kind))
		if err != nil {
			r.log.Warn("could not look through the sources of layers; the next collection retries", "err", err)
			continue
		}
		for _, hx := range all {
			if st, err := os.Stat(r.sourcePath(kind, hx)); err == nil && st.ModTime().Before(cutoff) && gone(hx, st.ModTime()) {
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
	spent   int64
	late    bool // one did not come, or not in time: what is not here now is sent
	getting atomic.Int32
}

type baseLayer struct {
	repo string
	descriptor
	asked bool // it counts
	saved bool // it came from repo, and not from the machine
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
		b.named, b.layers = map[string]bool{}, map[string]*baseLayer{}
	}
	b.named[ref] = true
	read := make(chan struct{})
	b.reading = append(b.reading, read)
	go func() {
		defer close(read)
		// Nobody waits longer. But with no wait at all nodes still want to know.
		ctx, cancel := context.WithTimeout(ForFork(g.ctx), max(setSourceWait.Get(g.r.cfg, config.Instance), setMirrorTimeout.Get(g.r.cfg, config.Instance)))
		defer cancel()
		repo, layers, err := g.r.baseOf(ctx, ref, g.o.Arch)
		if err != nil {
			if g.ctx.Err() == nil {
				g.r.leave(host, err)
				g.r.log.Info("could not read a base image, so the build sends its layers", "image", ref, "err", err)
			}
			return
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		for _, l := range layers {
			if b.layers[l.Digest] == nil {
				b.layers[l.Digest] = &baseLayer{repo: repo, descriptor: l}
			}
		}
	}()
}

// base puts the layer dg into the repository of g when it is one of the base image. The
// build waits for that, but not for long, and only until one did not come.
func (g *Grant) base(ctx context.Context, dg, hx string) {
	of := g // a build cache has the layers of the image's bases
	if g.image != nil {
		of = g.image
	}
	b := &of.bases
	b.mu.Lock()
	reading, wait := b.reading, setSourceWait.Get(g.r.cfg, config.Instance)
	if b.late {
		wait = 0
	}
	b.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	defer context.AfterFunc(g.ctx, cancel)()
	late := func() {
		if !errors.Is(ctx.Err(), context.Canceled) { // else whoever asked went away, and may ask again
			b.mu.Lock()
			b.late = true
			b.mu.Unlock()
		}
	}
	for _, read := range reading {
		select {
		case <-read:
			continue
		default:
		}
		select {
		case <-read:
		case <-ctx.Done():
			late()
			return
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
	if l == nil || g.room() != nil {
		return
	}
	if g.get(ctx, l.repo, l.descriptor, hx) != nil {
		late()
		return
	}
	g.r.content.RLock()
	err := g.r.linkBlob(g.o.Repo, hx)
	g.r.content.RUnlock()
	if g == of && err == nil && g.r.hasBlob(g.o.Repo, hx) { // else GC was faster
		b.mu.Lock()
		l.saved = true
		b.mu.Unlock()
	}
}

// from says which repository each layer of the base images is in.
func (b *bases) from() map[string]string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]string, len(b.layers))
	for dg, l := range b.layers {
		out[dg] = l.repo
	}
	return out
}

// Saved is how many bytes of layers the machine did not send, and the registries they
// came from instead: "docker.io and ghcr.io".
func (g *Grant) Saved() (n int64, from string) {
	g.bases.mu.Lock()
	defer g.bases.mu.Unlock()
	hosts := map[string]bool{}
	for _, l := range g.bases.layers {
		if l.saved {
			host, _, _ := strings.Cut(l.repo, "/")
			n, hosts[host] = n+l.Size, true
		}
	}
	return n, strings.Join(slices.Sorted(maps.Keys(hosts)), " and ")
}
