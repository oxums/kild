package registry

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/oxums/kild/core/config"
)

// Manifest media types this registry accepts.
const (
	mtOCIManifest    = "application/vnd.oci.image.manifest.v1+json"
	mtOCIIndex       = "application/vnd.oci.image.index.v1+json"
	mtDockerManifest = "application/vnd.docker.distribution.manifest.v2+json"
	mtDockerList     = "application/vnd.docker.distribution.manifest.list.v2+json"
)

func isIndex(mt string) bool { return mt == mtOCIIndex || mt == mtDockerList }

type descriptor struct {
	MediaType    string            `json:"mediaType"`
	Digest       string            `json:"digest"`
	Size         int64             `json:"size"`
	ArtifactType string            `json:"artifactType,omitempty"`
	Annotations  map[string]string `json:"annotations,omitempty"`
}

type manifest struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType"`
	ArtifactType  string            `json:"artifactType"`
	Config        *descriptor       `json:"config"`
	Layers        []descriptor      `json:"layers"`
	Manifests     []descriptor      `json:"manifests"`
	Subject       *descriptor       `json:"subject"`
	Annotations   map[string]string `json:"annotations"`
}

// refs lists every digest a manifest points to (config, layers, children; not the subject).
func (m *manifest) refs() []descriptor {
	out := append([]descriptor(nil), m.Layers...)
	if m.Config != nil {
		out = append(out, *m.Config)
	}
	return append(out, m.Manifests...)
}

func (r *Registry) readManifest(hx string) (*manifest, error) {
	raw, err := os.ReadFile(r.blobPath(hx))
	if err != nil {
		return nil, err
	}
	var m manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, errors.New("manifest sha256:" + hx + " is not valid JSON: " + err.Error())
	}
	return &m, nil
}

// resolve turns a tag or digest into the manifest descriptor stored in repo.
func (r *Registry) resolve(repo, ref string) (Descriptor, error) {
	dg := ref
	if !strings.Contains(ref, ":") {
		if !tagRe.MatchString(ref) {
			return Descriptor{}, errf(400, "TAG_INVALID", "%q is not a valid tag", ref)
		}
		tags, err := r.readTags(repo)
		if err != nil {
			return Descriptor{}, err
		}
		if dg = tags[ref]; dg == "" {
			return Descriptor{}, errf(404, "MANIFEST_UNKNOWN", "tag %s is not in %s", ref, repo)
		}
	}
	hx, err := parseDigest(dg)
	if err != nil {
		return Descriptor{}, err
	}
	mt, err := os.ReadFile(r.linkPath(repo, kManifests, hx))
	if err != nil {
		return Descriptor{}, errf(404, "MANIFEST_UNKNOWN", "manifest %s is not in %s", ref, repo)
	}
	st, err := os.Stat(r.blobPath(hx))
	if err != nil {
		return Descriptor{}, errf(404, "MANIFEST_UNKNOWN", "manifest %s of %s has no content on disk (deleted outside Kild?); push it again", ref, repo)
	}
	return Descriptor{Digest: dg, MediaType: string(mt), Size: st.Size()}, nil
}

// storeManifest validates and stores a manifest, links it in repo and points
// tags at it. It returns the subject digest, if any.
func (r *Registry) storeManifest(repo, dg, ct string, body []byte, tags []string) (string, error) {
	var m manifest
	if err := json.Unmarshal(body, &m); err != nil {
		return "", errf(400, "MANIFEST_INVALID", "the manifest is not valid JSON: %v", err)
	}
	if ct == "" {
		ct = m.MediaType
	}
	if m.MediaType != "" && m.MediaType != ct {
		return "", errf(400, "MANIFEST_INVALID", "Content-Type %s does not match the manifest's mediaType %s", ct, m.MediaType)
	}
	switch ct {
	case mtOCIManifest, mtDockerManifest, mtOCIIndex, mtDockerList:
	default:
		return "", errf(400, "MANIFEST_INVALID", "media type %q is not supported; push an OCI image manifest/index or a Docker v2 schema 2 manifest/list", ct)
	}
	if m.SchemaVersion != 2 {
		return "", errf(400, "MANIFEST_INVALID", "schemaVersion is %d; only 2 is supported", m.SchemaVersion)
	}
	if !isIndex(ct) && m.Config == nil {
		return "", errf(400, "MANIFEST_INVALID", "an image manifest needs a config descriptor")
	}
	hx, _ := parseDigest(dg)
	r.content.RLock()
	defer r.content.RUnlock()
	for _, d := range m.refs() {
		if strings.Contains(d.MediaType, "foreign") || strings.Contains(d.MediaType, "nondistributable") {
			continue // never pushed (Windows base layers)
		}
		dhx, err := parseDigest(d.Digest)
		if err != nil {
			return "", errf(400, "MANIFEST_INVALID", "descriptor digest %q is invalid", d.Digest)
		}
		if isIndex(ct) && !exists(r.linkPath(repo, kManifests, dhx)) || !isIndex(ct) && !r.hasBlob(repo, dhx) {
			return "", errf(400, "MANIFEST_BLOB_UNKNOWN", "the manifest references %s, which is not in %s; push it first", d.Digest, repo)
		}
	}
	if err := writeOnce(r.blobPath(hx), body); err != nil {
		return "", r.diskErr("store manifest", err)
	}
	if err := writeOnce(r.linkPath(repo, kManifests, hx), []byte(ct)); err != nil {
		return "", r.diskErr("link manifest", err)
	}
	subject := ""
	if m.Subject != nil {
		shx, err := parseDigest(m.Subject.Digest)
		if err != nil {
			return "", errf(400, "MANIFEST_INVALID", "subject digest %q is invalid", m.Subject.Digest)
		}
		at := m.ArtifactType
		if at == "" && m.Config != nil && !isIndex(ct) {
			at = m.Config.MediaType
		}
		raw, _ := json.Marshal(descriptor{MediaType: ct, Digest: dg, Size: int64(len(body)), ArtifactType: at, Annotations: m.Annotations})
		if err := writeOnce(filepath.Join(r.linkPath(repo, kReferrers, shx), hx), raw); err != nil {
			return "", r.diskErr("store referrer", err)
		}
		subject = m.Subject.Digest
	}
	if len(tags) > 0 {
		if err := r.updateTags(repo, func(t map[string]string) bool {
			for _, tag := range tags {
				t[tag] = dg
			}
			return true
		}); err != nil {
			return "", r.diskErr("write tags", err)
		}
	}
	return subject, nil
}

// deleteRef deletes a tag, or a manifest revision with every tag pointing at it.
func (r *Registry) deleteRef(repo, ref string) error {
	r.content.RLock()
	defer r.content.RUnlock()
	if !strings.Contains(ref, ":") {
		found := false
		if err := r.updateTags(repo, func(t map[string]string) bool {
			_, found = t[ref]
			delete(t, ref)
			return found
		}); err != nil {
			return r.diskErr("write tags", err)
		}
		if !found {
			return errf(404, "MANIFEST_UNKNOWN", "tag %s is not in %s", ref, repo)
		}
		return nil
	}
	hx, err := parseDigest(ref)
	if err != nil {
		return err
	}
	return r.deleteRevision(repo, hx)
}

// deleteRevision unlinks manifest hx from repo (caller holds content, read).
func (r *Registry) deleteRevision(repo, hx string) error {
	link := r.linkPath(repo, kManifests, hx)
	if !exists(link) {
		return errf(404, "MANIFEST_UNKNOWN", "manifest sha256:%s is not in %s", hx, repo)
	}
	if m, err := r.readManifest(hx); err == nil && m.Subject != nil {
		if shx, err := parseDigest(m.Subject.Digest); err == nil {
			_ = os.Remove(filepath.Join(r.linkPath(repo, kReferrers, shx), hx)) // listing skips referrers without a revision anyway
		}
	}
	if err := r.updateTags(repo, func(t map[string]string) bool {
		changed := false
		for k, v := range t {
			if v == "sha256:"+hx {
				delete(t, k)
				changed = true
			}
		}
		return changed
	}); err != nil {
		return r.diskErr("write tags", err)
	}
	if err := os.Remove(link); err != nil {
		return r.diskErr("delete manifest", err)
	}
	return nil
}

func (r *Registry) tags(repo string) ([]string, error) {
	t, err := r.readTags(repo)
	if err != nil {
		return nil, err
	}
	if len(t) == 0 && !r.repoExists(repo) {
		return nil, errf(404, "NAME_UNKNOWN", "repository %s does not exist", repo)
	}
	out := make([]string, 0, len(t))
	for k := range t {
		out = append(out, k)
	}
	sort.Strings(out)
	return out, nil
}

// ---- Go API ----

// Resolve returns the manifest a tag or digest names in repo. Unknown refs
// return an error matching ErrNotFound.
func (r *Registry) Resolve(_ context.Context, repo, ref string) (Descriptor, error) {
	return r.resolve(repo, ref)
}

// Tag points tag at manifest digest (already in repo) and marks it as the
// newest image for retention.
func (r *Registry) Tag(_ context.Context, repo, digest, tag string) error {
	if !tagRe.MatchString(tag) {
		return errf(400, "TAG_INVALID", "%q is not a valid tag", tag)
	}
	hx, err := parseDigest(digest)
	if err != nil {
		return err
	}
	r.content.RLock()
	defer r.content.RUnlock()
	link := r.linkPath(repo, kManifests, hx)
	if !exists(link) {
		return errf(404, "MANIFEST_UNKNOWN", "manifest %s is not in %s", digest, repo)
	}
	touch(link)
	return r.updateTags(repo, func(t map[string]string) bool { t[tag] = digest; return true })
}

// Delete removes a tag, or a manifest (by digest) with all its tags. Blobs are
// freed by the next GC.
func (r *Registry) Delete(_ context.Context, repo, ref string) error { return r.deleteRef(repo, ref) }

// Repositories lists every repository, sorted.
func (r *Registry) Repositories(_ context.Context) ([]string, error) { return r.repositories() }

// Tags lists repo's tags, sorted.
func (r *Registry) Tags(_ context.Context, repo string) ([]string, error) { return r.tags(repo) }

// ImageSize is the bytes an image takes: its manifest, config and layers; for
// an index, the index plus every platform manifest, each blob counted once.
func (r *Registry) ImageSize(_ context.Context, repo, digest string) (int64, error) {
	d, err := r.resolve(repo, digest)
	if err != nil {
		return 0, err
	}
	seen := map[string]bool{d.Digest: true}
	total := d.Size
	var walk func(dg string, depth int) error
	walk = func(dg string, depth int) error {
		hx, err := parseDigest(dg)
		if err != nil {
			return err
		}
		m, err := r.readManifest(hx)
		if err != nil {
			return r.diskErr("read manifest", err)
		}
		for _, c := range m.refs() {
			if seen[c.Digest] {
				continue
			}
			seen[c.Digest] = true
			total += c.Size
			if isIndex(m.MediaType) || len(m.Manifests) > 0 {
				if depth > 8 {
					return errf(400, "MANIFEST_INVALID", "indexes nest deeper than 8 levels")
				}
				if err := walk(c.Digest, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return total, walk(d.Digest, 0)
}

// ImageLayers are the digests of an image's layers, from the bottom up. One for
// several processors has no single list, and is refused.
func (r *Registry) ImageLayers(repo, digest string) ([]string, error) {
	d, err := r.resolve(repo, digest)
	if err != nil {
		return nil, err
	}
	for range 2 {
		hx, err := parseDigest(d.Digest)
		if err != nil {
			return nil, err
		}
		m, err := r.readManifest(hx)
		if err != nil {
			return nil, r.diskErr("read manifest", err)
		}
		// Beside the image an index has what BuildKit says about how it was made.
		images := slices.DeleteFunc(m.Manifests, func(c descriptor) bool { return c.Annotations["vnd.docker.reference.type"] != "" })
		if len(m.Manifests) == 0 {
			out := make([]string, len(m.Layers))
			for i, l := range m.Layers {
				out[i] = l.Digest
			}
			return out, nil
		}
		if len(images) != 1 {
			break
		}
		d.Digest = images[0].Digest
	}
	return nil, errf(400, "UNSUPPORTED", "%s@%s has more than one image in it", repo, digest)
}

// ExpireUploads deletes upload sessions untouched for registry.upload.expiry.
func (r *Registry) ExpireUploads(ctx context.Context) (int, error) {
	cutoff := time.Now().Add(-setUploadExpiry.Get(r.cfg, config.Instance))
	ents, err := os.ReadDir(filepath.Join(r.dir, "uploads"))
	if err != nil {
		return 0, r.diskErr("list uploads", err)
	}
	n := 0
	for _, e := range ents {
		if ctx.Err() != nil {
			return n, ctx.Err()
		}
		id := strings.TrimSuffix(e.Name(), ".repo")
		info, err := e.Info()
		if !uploadRe.MatchString(id) || err != nil || info.ModTime().After(cutoff) || id != e.Name() {
			continue
		}
		r.upMu.Lock()
		u := r.uploads[id]
		if u == nil {
			u = &upload{id: id}
			r.uploads[id] = u
		}
		r.upMu.Unlock()
		if !u.mu.TryLock() {
			continue // a chunk is streaming right now
		}
		r.dropUpload(u)
		u.mu.Unlock()
		n++
	}
	// sidecars left without data (crash between the two creates)
	for _, e := range ents {
		if id, ok := strings.CutSuffix(e.Name(), ".repo"); ok && uploadRe.MatchString(id) && !exists(r.uploadPath(id)) {
			if info, err := e.Info(); err == nil && info.ModTime().Before(cutoff) {
				_ = os.Remove(r.uploadPath(e.Name())) // best effort
			}
		}
	}
	return n, nil
}

// GC deletes blobs no manifest revision references, once they are older than
// registry.gc.grace (so pushes in progress survive) and than every build on
// another machine that still uploads. It runs online: pushes
// wait only while it holds the content lock.
func (r *Registry) GC(ctx context.Context) (freed int64, removed int, err error) {
	r.content.Lock()
	defer r.content.Unlock()
	cutoff := r.grantedSince(time.Now().Add(-setGCGrace.Get(r.cfg, config.Instance)))
	repos, err := r.repositories()
	if err != nil {
		return 0, 0, r.diskErr("list repositories", err)
	}
	marked := map[string]bool{}
	for _, repo := range repos {
		revs, err := listHex(filepath.Join(r.repoDir(repo), kManifests, "sha256"))
		if err != nil {
			return 0, 0, r.diskErr("list manifests", err)
		}
		for _, hx := range revs {
			if ctx.Err() != nil {
				return 0, 0, ctx.Err()
			}
			marked[hx] = true
			m, err := r.readManifest(hx)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil { // never sweep what an unreadable manifest might reference
				return 0, 0, r.diskErr("read manifest of "+repo+" (fix or delete it with DELETE /v2/"+repo+"/manifests/sha256:"+hx+")", err)
			}
			for _, d := range m.refs() {
				if dhx, err := parseDigest(d.Digest); err == nil {
					marked[dhx] = true
				}
			}
		}
	}
	linked := map[string]bool{}
	for _, repo := range repos {
		dir := filepath.Join(r.repoDir(repo), kBlobs, "sha256")
		links, err := listHex(dir)
		if err != nil {
			return 0, 0, r.diskErr("list blob links", err)
		}
		for _, hx := range links {
			p := filepath.Join(dir, hx)
			if st, err := os.Stat(p); !marked[hx] && err == nil && st.ModTime().Before(cutoff) {
				_ = os.Remove(p) // a failed removal only keeps the blob one more round
				continue
			}
			linked[hx] = true
		}
	}
	blobs, err := listHex(filepath.Join(r.dir, "blobs", "sha256"))
	if err != nil {
		return 0, 0, r.diskErr("list blobs", err)
	}
	for _, hx := range blobs {
		if marked[hx] || linked[hx] {
			continue
		}
		p := r.blobPath(hx)
		st, err := os.Stat(p)
		if err != nil || st.ModTime().After(cutoff) {
			continue
		}
		if err := os.Remove(p); err != nil {
			r.log.Warn("could not delete an unreferenced blob; the next collection retries", "blob", hx, "err", err)
			continue
		}
		freed += st.Size()
		removed++
	}
	r.forgetSources(cutoff)
	return freed, removed, nil
}

// Retain keeps the newest keep images of repo (by push or Tag time), anything
// protect returns true for, and everything those reference (platform manifests,
// referrers such as signatures). Every other manifest is deleted with its tags;
// GC then frees the blobs. It returns how many manifests were deleted.
//
// A build cache that lost its tag to a newer one, or was cleared, does not count
// as one of them: nobody finds it any more. It stays while a build may still read
// it, which is for registry.gc.grace after the last one came, or longer for
// builds on other machines.
func (r *Registry) Retain(ctx context.Context, repo string, keep int, protect func(digest string) bool) (int, error) {
	r.content.RLock()
	defer r.content.RUnlock()
	revs, err := listHex(filepath.Join(r.repoDir(repo), kManifests, "sha256"))
	if err != nil {
		return 0, r.diskErr("list manifests", err)
	}
	type rev struct {
		hx      string
		t       time.Time
		m       *manifest
		subject string
	}
	all := map[string]*rev{}
	child := map[string]bool{}
	for _, hx := range revs {
		st, err := os.Stat(r.linkPath(repo, kManifests, hx))
		if err != nil {
			continue
		}
		m, err := r.readManifest(hx)
		if err != nil {
			return 0, r.diskErr("read manifest of "+repo, err)
		}
		v := &rev{hx: hx, t: st.ModTime(), m: m}
		if m.Subject != nil {
			v.subject, _ = parseDigest(m.Subject.Digest)
		}
		all[hx] = v
		for _, d := range m.Manifests {
			if dhx, err := parseDigest(d.Digest); err == nil {
				child[dhx] = true
			}
		}
	}
	var top []*rev
	for _, v := range all {
		if !child[v.hx] && all[v.subject] == nil {
			top = append(top, v)
		}
	}
	sort.Slice(top, func(i, j int) bool { return top[i].t.After(top[j].t) })
	kept := map[string]bool{}
	var mark func(hx string)
	mark = func(hx string) {
		v := all[hx]
		if v == nil || kept[hx] {
			return
		}
		kept[hx] = true
		for _, d := range v.m.Manifests {
			if dhx, err := parseDigest(d.Digest); err == nil {
				mark(dhx)
			}
		}
		for _, o := range all { // referrers of a kept manifest stay with it
			if o.subject == hx {
				mark(o.hx)
			}
		}
	}
	tags, err := r.readTags(repo)
	if err != nil {
		return 0, err
	}
	named := map[string]bool{}
	for _, dg := range tags {
		named[strings.TrimPrefix(dg, "sha256:")] = true
	}
	quiet := len(top) > 0 && top[0].t.Before(r.grantedSince(time.Now().Add(-setGCGrace.Get(r.cfg, config.Instance))))
	for i, v := range top {
		lost := quiet && !named[v.hx] && v.m.Config != nil && v.m.Config.MediaType == cacheConfig
		if i < keep && !lost {
			mark(v.hx)
		}
	}
	for hx := range all {
		if protect != nil && protect("sha256:"+hx) {
			mark(hx)
		}
	}
	n := 0
	for hx, v := range all {
		if kept[hx] {
			continue
		}
		if ctx.Err() != nil {
			return n, ctx.Err()
		}
		if st, err := os.Stat(r.linkPath(repo, kManifests, hx)); err == nil && st.ModTime().After(v.t) {
			continue // pushed or used again since this pass listed it: the next pass ranks it anew
		}
		if err := r.deleteRevision(repo, hx); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}
