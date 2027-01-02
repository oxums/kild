package registry

// The right of one build on another machine to upload one image (docs/36
// `buildnodes`, D412). The machine has no login here. It has a Grant: a handler
// for one repository and one tag that ends with the build.
//
//   - Layers are stored under their digest, so none is another content than its
//     name says, and nothing that is here already changes.
//   - Manifests stay in memory. Nothing the machine sends is an image until Take
//     has looked at it: no tag, and no entry that would push an older image out
//     of registry.retention.keep.
//   - Nothing comes back. All it says about the past is whether a layer is in
//     this repository, which is how unchanged ones are not sent again. The layers of
//     a public base image are got from its registry instead (source.go).
//
// It is no filter in front of Handler: what a request may do is decided where it
// is done. Uploads that looked the rights up somewhere else were how others were
// hurt (Quay CVE-2026-32589, Gitea CVE-2026-117685).

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/oxums/kild/core/config"
)

const (
	// BuildKit uploads 4 layers at a time. More open ones are left over from
	// tries that broke off, and each is a file here.
	grantUploads = 64
	// An image is one manifest; with an index and what is attested about it, 3.
	// They are in memory, so it is also how many come at the same time.
	grantManifests = 8
	// Linux mounts 500 layers for one container. Each is looked for on the disk.
	grantLayers = 1000
	// How many things a manifest lists: one takes 3 bytes in it, and 200 in memory.
	grantThings = 20 * grantLayers
	// What a layer counts besides its bytes: each is a file, and files run out too.
	grantFile = 64 << 10
	// How many bytes go by between two looks at the free space.
	grantLook = 64 << 20
)

// GrantOptions says what one build may upload.
type GrantOptions struct {
	Repo, Tag string
	Arch      string // the image it was asked for is for linux on this GOARCH
	Max       int64  // bytes in all, 0: no limit
	TooMuch   string // what to say when it is more
	// How many base images the build may name, whose layers this server then gets
	// itself (source.go). 0: the machine sends everything.
	Bases int
	// Room is why nothing more fits on this machine's disk, nil when it does.
	Room func() error
	// Refused hears what the machine tried and may not do. It must not block.
	Refused func(what string)
}

// Grant is the right to upload one image. Take or Drop ends it.
type Grant struct {
	r      *Registry
	o      GrantOptions
	ctx    context.Context
	cancel context.CancelFunc
	// For a build cache (CacheGrant), and the image of the same build: its layers
	// need not be sent once more.
	cache bool
	image *Grant
	bases bases

	mu        sync.Mutex
	ended     bool
	layers    map[string]bool // that came whole, by digest
	uploads   map[string]bool // that it opened, by id; true: a request is writing to it
	opening   int
	putting   int                     // manifests on their way
	manifests map[string]sentManifest // by digest
	top       string                  // the digest its tag names
	spent     int64
	looked    int64 // spent, when Room was last asked
	sent      int64 // bytes of layers that came
	announced int64 // and those the requests so far said they have
	fault     error // the first thing that went wrong on this side
}

type sentManifest struct {
	ct   string
	body []byte
	m    grantManifest
}

type grantManifest struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType"`
	Config        *grantDescriptor  `json:"config"`
	Layers        []grantDescriptor `json:"layers"`
	Manifests     []grantDescriptor `json:"manifests"`
	Subject       *descriptor       `json:"subject"`
}

type grantDescriptor struct {
	descriptor
	URLs     []string  `json:"urls"`
	Platform *platform `json:"platform"`
}

// Grant gives one build the right to upload one image.
func (r *Registry) Grant(o GrantOptions) (*Grant, error) {
	if !validName(o.Repo) || !tagRe.MatchString(o.Tag) || r.isMirrorRepo(o.Repo) {
		return nil, fmt.Errorf("registry: %s:%s is no image a build may upload", o.Repo, o.Tag)
	}
	g := &Grant{r: r, o: o, uploads: map[string]bool{}, layers: map[string]bool{}, manifests: map[string]sentManifest{}}
	g.ctx, g.cancel = context.WithCancel(context.Background())
	r.upMu.Lock()
	defer r.upMu.Unlock()
	if r.grants == nil {
		r.grants = map[*Grant]time.Time{}
	}
	r.grants[g] = time.Now().Add(-2 * time.Second) // the clock of files is a little behind
	return g, nil
}

// grantedSince is t, or when the oldest open right began if that is before:
// what came for it is no image yet, however long the rest takes.
func (r *Registry) grantedSince(t time.Time) time.Time {
	r.upMu.Lock()
	defer r.upMu.Unlock()
	for _, since := range r.grants {
		if since.Before(t) {
			t = since
		}
	}
	return t
}

// Fault is what went wrong on this side, such as a full disk: the machine only
// hears that something did.
func (g *Grant) Fault() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.fault
}

// Progress is how many bytes of layers have come, and how many are known of so
// far: a layer is announced when its upload starts.
func (g *Grant) Progress() (sent, announced int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.sent, max(g.sent, g.announced)
}

func (g *Grant) moved(sent, announced int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sent, g.announced = g.sent+sent, g.announced+announced
}

func (g *Grant) failed(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fault == nil {
		g.fault = err
	}
}

var errGrantEnded = errf(http.StatusForbidden, "DENIED", "this build is over, so nothing more is taken from it")

// ServeHTTP answers the machine. Paths are as everywhere in the registry: /v2/<repository>/...
func (g *Grant) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
	err := g.route(w, req)
	if err == nil {
		return
	}
	var re *regErr
	known := errors.As(err, &re)
	if full := errors.Is(err, syscall.ENOSPC); full || !known {
		g.r.log.Error("a build's upload failed", "repository", g.o.Repo, "path", req.URL.Path, "err", err)
		if full && known { // appendChunk says that the chunk broke off
			err = g.r.diskErr("write upload", re.cause)
		}
		g.failed(err)
		re = errf(http.StatusInternalServerError, "UNKNOWN", "the server could not store it, and its log says why")
	}
	writeErr(w, re)
}

func (g *Grant) route(w http.ResponseWriter, req *http.Request) error {
	if g.ctx.Err() != nil {
		g.refused(req.Method + " " + req.URL.Path + " after the build was over")
		return errGrantEnded
	}
	if p := req.URL.Path; (req.Method == http.MethodGet || req.Method == http.MethodHead) && (p == "/v2/" || p == "/v2") {
		return g.r.route(w, req)
	}
	// Nothing in these paths needs an escape, and each is a way to say one path here and another one there.
	rest, mine := strings.CutPrefix(req.URL.EscapedPath(), "/v2/"+g.o.Repo+"/")
	if mine && !strings.Contains(rest, "%") {
		if id, ok := strings.CutPrefix(rest, "blobs/uploads/"); ok {
			if id == "" && req.Method == http.MethodPost {
				return g.open(w, req)
			}
			if id != "" && (req.Method == http.MethodGet || req.Method == http.MethodPatch || req.Method == http.MethodPut || req.Method == http.MethodDelete) {
				return g.write(w, req, id)
			}
		} else if dg, ok := strings.CutPrefix(rest, "blobs/"); ok && req.Method == http.MethodHead {
			return g.layer(w, req, dg)
		} else if ref, ok := strings.CutPrefix(rest, "manifests/"); ok && req.Method == http.MethodHead {
			return g.manifest(w, ref)
		} else if ok && req.Method == http.MethodPut {
			return g.putManifest(w, req, ref)
		}
	}
	return g.refuse(req.Method + " " + req.URL.Path)
}

// refuse is for what no builder of Kild ever asks for.
func (g *Grant) refuse(what string) error {
	g.refused(what)
	return errf(http.StatusForbidden, "DENIED", "refused: a build on another machine may upload the image %s:%s, and nothing else", g.o.Repo, g.o.Tag)
}

func (g *Grant) refused(what string) {
	if g.o.Refused != nil {
		g.o.Refused(what)
	}
}

// ---- layers ----

// layer says whether a layer is here. The machine then leaves it out, so
// garbage collection must not take it before the image that needs it is there.
func (g *Grant) layer(w http.ResponseWriter, req *http.Request, dg string) error {
	hx, err := parseDigest(dg)
	if err != nil {
		return err
	}
	g.r.content.RLock()
	// Only what this build sent itself: with the digest of another layer alone it could read that.
	here := g.r.hasBlob(g.o.Repo, hx) || g.image.has(dg) && g.r.hasBlob(g.image.o.Repo, hx)
	if here {
		_ = g.r.linkBlob(g.o.Repo, hx) // it is there; this only makes it young again
	}
	g.r.content.RUnlock()
	if !here {
		g.base(req.Context(), dg, hx) // or one that everybody can read
	}
	return g.r.blobRoute(w, req, g.o.Repo, dg)
}

func (g *Grant) has(dg string) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.layers[dg]
}

// open starts an upload. "Take this layer from that repository" (mount) is left
// out: the machine sends it instead.
func (g *Grant) open(w http.ResponseWriter, req *http.Request) error {
	g.mu.Lock()
	full := len(g.uploads)+g.opening >= grantUploads
	if !full {
		g.opening++
	}
	g.mu.Unlock()
	if full {
		return errf(http.StatusTooManyRequests, "TOOMANYREQUESTS", "this build has %d unfinished uploads. Finish them first", grantUploads)
	}
	err := g.pass(w, req, "")
	id := w.Header().Get("Docker-Upload-UUID")
	g.mu.Lock()
	g.opening--
	if err == nil && id != "" {
		g.uploads[id] = false
	}
	ended := g.ended
	g.mu.Unlock()
	if err == nil && id != "" {
		// Without this file nobody takes the upload up again after a restart, and Open removes it.
		_ = os.Remove(g.r.uploadPath(id) + ".repo")
		if ended {
			g.discard(id)
		}
	}
	return err
}

// write is every request on an upload that is open.
func (g *Grant) write(w http.ResponseWriter, req *http.Request, id string) error {
	g.mu.Lock()
	busy, mine := g.uploads[id]
	if mine && !busy {
		g.uploads[id] = true
	}
	g.mu.Unlock()
	if !mine {
		return g.refuse(req.Method + " on an upload that this build did not start")
	}
	if busy {
		return errf(http.StatusConflict, "BLOB_UPLOAD_INVALID", "another request still writes to this upload")
	}
	err := g.pass(w, req, id)
	g.r.upMu.Lock()
	open := g.r.uploads[id] != nil
	g.r.upMu.Unlock()
	g.mu.Lock()
	if g.uploads[id] = false; !open {
		delete(g.uploads, id)
	}
	if dg := req.URL.Query().Get("digest"); err == nil && req.Method == http.MethodPut && len(g.layers) < grantThings {
		g.layers[dg] = true
	}
	ended := g.ended
	g.mu.Unlock()
	if ended && open {
		g.discard(id)
	}
	return err
}

// pass hands a request on an upload to the registry: only its digest, its body
// and which part of the layer it is.
func (g *Grant) pass(w http.ResponseWriter, req *http.Request, id string) error {
	if req.Method != http.MethodGet && req.Method != http.MethodDelete {
		if err := g.room(); err != nil {
			return err
		}
		file := int64(0)
		if id == "" {
			file = grantFile
		}
		if err := g.spend(file, max(req.ContentLength, 0)); err != nil {
			return err
		}
	}
	body := &grantBody{r: req.Body, g: g}
	g.moved(0, max(req.ContentLength, 0))
	in := (&http.Request{Method: req.Method, URL: &url.URL{Path: req.URL.Path}, Header: http.Header{}, Body: body, ContentLength: req.ContentLength}).WithContext(req.Context())
	if id != "" { // a whole layer with the first request would have an upload that nobody here knows the id of
		in.URL.RawQuery = url.Values{"digest": {req.URL.Query().Get("digest")}}.Encode()
	}
	if v := req.Header.Get("Content-Range"); v != "" {
		in.Header.Set("Content-Range", v)
	}
	err := g.r.uploadRoute(w, in, g.o.Repo, id)
	if err != nil { // the part was rolled back
		_ = g.spend(-body.n, 0)
		g.moved(-body.n, -max(req.ContentLength, 0))
	}
	return err
}

// grantBody counts what is sent and stops when the build is over.
type grantBody struct {
	r io.ReadCloser
	g *Grant
	n int64
}

func (b *grantBody) Close() error { return b.r.Close() }

func (b *grantBody) Read(p []byte) (int, error) {
	if b.g.ctx.Err() != nil {
		return 0, errGrantEnded
	}
	n, err := b.r.Read(p)
	b.n += int64(n)
	b.g.moved(int64(n), 0)
	if serr := b.g.spend(int64(n), 0); serr != nil {
		return n, serr
	}
	if b.g.ctx.Err() != nil { // it ended while this read waited
		return n, errGrantEnded
	}
	return n, err
}

// spend counts n more bytes, of which ahead more are announced, and now and
// then looks whether there is room for them.
func (g *Grant) spend(n, ahead int64) error {
	g.mu.Lock()
	g.spent += n
	over := n+ahead > 0 && g.o.Max > 0 && ahead > g.o.Max-g.spent
	look := g.spent-g.looked >= grantLook
	if look {
		g.looked = g.spent
	}
	g.mu.Unlock()
	if over {
		g.failed(errors.New(g.o.TooMuch))
		return errf(http.StatusRequestEntityTooLarge, "DENIED", "%s", g.o.TooMuch)
	}
	if look {
		return g.room()
	}
	return nil
}

func (g *Grant) room() error {
	if g.o.Room == nil {
		return nil
	}
	err := g.o.Room()
	if err == nil {
		return nil
	}
	g.failed(err)
	return errf(http.StatusInsufficientStorage, "DENIED", "%v", err)
}

// ---- manifests ----

func (g *Grant) find(ref string) (sentManifest, string, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if ref == g.o.Tag {
		ref = g.top
	}
	s, ok := g.manifests[ref]
	return s, ref, ok
}

// manifest answers what this build sent itself. That an older image has the
// same manifest is nothing it has to know.
func (g *Grant) manifest(w http.ResponseWriter, ref string) error {
	s, dg, ok := g.find(ref)
	if !ok {
		return errf(http.StatusNotFound, "MANIFEST_UNKNOWN", "this build did not upload %s", ref)
	}
	w.Header().Set("Content-Type", s.ct)
	w.Header().Set("Docker-Content-Digest", dg)
	w.Header().Set("Content-Length", fmt.Sprint(len(s.body)))
	w.WriteHeader(http.StatusOK)
	return nil
}

func (g *Grant) putManifest(w http.ResponseWriter, req *http.Request, ref string) error {
	if req.URL.RawQuery != "" { // ?tag= gives it more names
		return g.refuse("PUT " + req.URL.Path + " with ?" + req.URL.RawQuery)
	}
	g.mu.Lock()
	full := g.putting >= grantManifests
	if !full {
		g.putting++
	}
	g.mu.Unlock()
	if full {
		return errf(http.StatusTooManyRequests, "TOOMANYREQUESTS", "this build sends %d manifests at the same time. Finish them first", grantManifests)
	}
	defer func() { g.mu.Lock(); defer g.mu.Unlock(); g.putting-- }()
	limit := int64(setManifestMax.Get(g.r.cfg, config.Instance))
	body, err := io.ReadAll(io.LimitReader(req.Body, limit+1))
	if err != nil {
		return errf(http.StatusBadRequest, "MANIFEST_INVALID", "could not read the manifest: %v", err)
	}
	if int64(len(body)) > limit {
		return errf(http.StatusRequestEntityTooLarge, "SIZE_INVALID", "the manifest is larger than %d bytes (registry.manifest.max_size)", limit)
	}
	sum := sha256.Sum256(body)
	dg := "sha256:" + hex.EncodeToString(sum[:])
	switch {
	case ref == g.o.Tag:
	case !strings.Contains(ref, ":"):
		return g.refuse("PUT of another tag, " + ref)
	case ref != dg:
		return errf(http.StatusBadRequest, "DIGEST_INVALID", "the manifest's digest is %s, not %s as in the URL", dg, ref)
	}
	ct, _, _ := strings.Cut(req.Header.Get("Content-Type"), ";")
	s := sentManifest{ct: strings.TrimSpace(ct), body: body}
	if err := g.check(&s); err != nil {
		return err
	}
	g.mu.Lock()
	_, again := g.manifests[dg]
	second, many := ref == g.o.Tag && g.top != "" && g.top != dg, !again && len(g.manifests) >= grantManifests
	ended := g.ended
	if !second && !many && !ended {
		g.manifests[dg] = s
		if ref == g.o.Tag {
			g.top = dg
		}
	}
	g.mu.Unlock()
	switch {
	case ended:
		return errGrantEnded
	case second:
		return g.refuse("PUT of a second image to its tag")
	case many:
		return g.refuse(fmt.Sprintf("more than %d manifests", grantManifests))
	}
	w.Header().Set("Location", "/v2/"+g.o.Repo+"/manifests/"+dg)
	w.Header().Set("Docker-Content-Digest", dg)
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusCreated)
	return nil
}

const (
	attestedLayer = "application/vnd.in-toto+json"
	noImage       = "that is no image for Linux as BuildKit makes them: "
)

// check looks at a manifest by itself; Take looks at how they belong together.
func (g *Grant) check(s *sentManifest) error {
	bad := func(format string, a ...any) error {
		return errf(http.StatusBadRequest, "MANIFEST_INVALID", noImage+format, a...)
	}
	if n := bytes.Count(s.body, []byte(",")); n > grantThings {
		return bad("it lists %d things", n)
	}
	if json.Unmarshal(s.body, &s.m) != nil || json.Unmarshal(s.body, &manifest{}) != nil { // the second is how it is read once it is stored
		return bad("its manifest cannot be read")
	}
	m := &s.m
	switch {
	case m.SchemaVersion != 2:
		return bad("schemaVersion is %d", m.SchemaVersion)
	case m.MediaType != "" && m.MediaType != s.ct:
		return bad("the Content-Type is %.80q and its mediaType %.80q", s.ct, m.MediaType)
	case len(m.Layers) > grantLayers || len(m.Manifests) > grantManifests:
		return bad("it names %d layers and %d manifests", len(m.Layers), len(m.Manifests))
	case isIndex(s.ct) && !g.cache:
		if m.Config != nil || len(m.Layers) > 0 || len(m.Manifests) == 0 {
			return bad("an index has manifests, and nothing else")
		}
		for _, d := range m.Manifests {
			if !isManifest(d.MediaType) || len(d.URLs) > 0 { // an index in an index hides what is in it, and a machine that pulls asks at the addresses first
				return bad("its index has a %.80q with %d addresses of its own", d.MediaType, len(d.URLs))
			}
		}
		return nil
	case !isManifest(s.ct):
		return bad("its media type is %.80q", s.ct)
	case g.cache && (m.Config == nil || m.Config.MediaType != cacheConfig || m.Config.Size > int64(setManifestMax.Get(g.r.cfg, config.Instance))):
		return bad("it is no build cache, or its list is larger than registry.manifest.max_size")
	case m.Config == nil || len(m.Manifests) > 0:
		return bad("it has no config")
	}
	for i, d := range append([]grantDescriptor{*m.Config}, m.Layers...) {
		ok := strings.HasPrefix(d.MediaType, "application/vnd.oci.image.layer.v1.tar") || strings.HasPrefix(d.MediaType, "application/vnd.docker.image.rootfs.diff.tar") || d.MediaType == attestedLayer
		if i == 0 {
			ok = g.cache || d.MediaType == "application/vnd.oci.image.config.v1+json" || d.MediaType == "application/vnd.docker.container.image.v1+json"
		}
		if !ok || len(d.URLs) > 0 { // whoever pulls it would get such a layer from there
			return bad("it has a %.80q with %d addresses of its own", d.MediaType, len(d.URLs))
		}
		hx, err := parseDigest(d.Digest)
		if err != nil {
			return bad("%.80q is no digest", d.Digest)
		}
		if !g.r.hasBlob(g.o.Repo, hx) {
			return errf(http.StatusBadRequest, "MANIFEST_BLOB_UNKNOWN", "%s is not in %s; push it first", d.Digest, g.o.Repo)
		}
		if st, err := os.Stat(g.r.blobPath(hx)); err != nil || st.Size() != d.Size {
			return bad("%s does not have the %d bytes it says", d.Digest, d.Size)
		}
	}
	return nil
}

// ---- the end ----

// Take ends the right and makes what was uploaded the image it is for. Nothing
// is an image before, and nothing the machine said about it counts: the digest
// and the processor are read from what is stored here.
func (g *Grant) Take() (Descriptor, error) {
	defer g.Drop()
	g.end()
	g.mu.Lock()
	defer g.mu.Unlock()
	top, ok := g.manifests[g.top]
	if !ok {
		if g.fault != nil {
			return Descriptor{}, g.fault
		}
		return Descriptor{}, errors.New("it uploaded no image")
	}
	image, more := top, []string{}
	if isIndex(top.ct) {
		found := false
		for _, d := range top.m.Manifests {
			c, ok := g.manifests[d.Digest]
			if !ok || c.ct != d.MediaType || int64(len(c.body)) != d.Size {
				return Descriptor{}, fmt.Errorf("its image names the manifest %.80q, which it did not upload", d.Digest)
			}
			more = append(more, d.Digest)
			if d.Platform != nil && d.Platform.OS == "unknown" && d.Platform.Architecture == "unknown" { // what BuildKit attests about an image
				for _, l := range c.m.Layers {
					if l.MediaType != attestedLayer {
						return Descriptor{}, fmt.Errorf("its image has a manifest that says it is for no processor and has the layer %s", l.Digest)
					}
				}
				continue
			}
			if d.Platform != nil && (d.Platform.OS != "linux" || d.Platform.Architecture != g.o.Arch) {
				return Descriptor{}, wrongProcessor(*d.Platform, g.o.Arch)
			}
			if found {
				return Descriptor{}, errors.New("it uploaded more than one image")
			}
			image, found = c, true
		}
		if !found {
			return Descriptor{}, errors.New("its image has nothing that runs")
		}
	}
	for _, l := range image.m.Layers {
		if l.MediaType == attestedLayer {
			return Descriptor{}, errors.New("its image has nothing that runs")
		}
	}
	p, err := g.config(image.m.Config.Digest)
	if err != nil {
		return Descriptor{}, err
	}
	if p.OS != "linux" || p.Architecture != g.o.Arch {
		return Descriptor{}, wrongProcessor(p, g.o.Arch)
	}
	all := append(slices.Clone(more), g.top)
	for _, dg := range all { // before the first is stored: a part of an image counts as one, and pushes older ones out
		if s := g.manifests[dg].m.Subject; s != nil && !slices.Contains(more, s.Digest) { // it would hang on an older image, and stay as long as that
			return Descriptor{}, fmt.Errorf("its image says something about %.80q, which is another image", s.Digest)
		}
	}
	for _, dg := range all {
		s := g.manifests[dg]
		var tags []string
		if dg == g.top {
			tags = []string{g.o.Tag}
		}
		if _, err := g.r.storeManifest(g.o.Repo, dg, s.ct, s.body, tags); err != nil {
			return Descriptor{}, err
		}
	}
	g.r.remember(g.top, g.bases.from())
	return Descriptor{Digest: g.top, MediaType: top.ct, Size: int64(len(top.body))}, nil
}

// WrongProcessor is the error of an image that is as it should be, but for another processor.
type WrongProcessor struct{ Is, Want string }

func (e *WrongProcessor) Error() string {
	return fmt.Sprintf("its image is for %.40q, and %s was asked for", e.Is, e.Want)
}

func wrongProcessor(p platform, want string) error {
	return &WrongProcessor{Is: p.OS + "/" + p.Architecture, Want: "linux/" + want}
}

// config reads which processor an image is for.
func (g *Grant) config(dg string) (p platform, err error) {
	hx, err := parseDigest(dg)
	if err != nil {
		return p, err
	}
	f, err := os.Open(g.r.blobPath(hx))
	if err != nil {
		return p, g.r.diskErr("read the image's config", err)
	}
	defer func() { _ = f.Close() }() // read-only
	limit := int64(setManifestMax.Get(g.r.cfg, config.Instance))
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return p, g.r.diskErr("read the image's config", err)
	}
	if int64(len(b)) > limit || json.Unmarshal(b, &p) != nil {
		return p, errors.New("its image has a config that cannot be read")
	}
	return p, nil
}

// Drop ends the right, and what was uploaded is no image. Whole layers stay for
// registry.gc.grace, so the next try does not send them again.
func (g *Grant) Drop() {
	g.end()
	g.r.upMu.Lock()
	defer g.r.upMu.Unlock()
	delete(g.r.grants, g)
}

// end lets nothing more in. A request that is still writing stops at its next
// read and removes its half layer itself.
func (g *Grant) end() {
	g.cancel()
	g.mu.Lock()
	g.ended = true
	var idle []string
	for id, busy := range g.uploads {
		if !busy {
			idle = append(idle, id)
		}
	}
	g.mu.Unlock()
	for _, id := range idle {
		g.discard(id)
	}
}

func (g *Grant) discard(id string) {
	if u, err := g.r.getUpload(g.o.Repo, id); err == nil {
		g.r.dropUpload(u)
		u.mu.Unlock()
	}
	g.mu.Lock()
	delete(g.uploads, id)
	g.mu.Unlock()
}

// dropOrphans removes what builds were uploading when this server was stopped.
// Every other upload has a file that says whose it is.
func (r *Registry) dropOrphans() {
	es, _ := os.ReadDir(filepath.Join(r.dir, "uploads")) // ExpireUploads says when it cannot be read
	for _, e := range es {
		if p := r.uploadPath(e.Name()); uploadRe.MatchString(e.Name()) && !exists(p+".repo") {
			if err := os.Remove(p); err != nil {
				r.log.Warn("could not remove what is left of a build's upload; it goes after registry.upload.expiry", "file", p, "err", err)
			}
		}
	}
}
