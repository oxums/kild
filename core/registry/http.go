package registry

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/lu2000luk/kild/core/config"
)

// regErr is an error with the spec's code and an HTTP status.
type regErr struct {
	status int
	code   string
	msg    string
	cause  error // what msg describes, for errors.Is and errors.As; may be nil
}

func (e *regErr) Error() string { return e.code + ": " + e.msg }
func (e *regErr) Unwrap() error { return e.cause }

func errf(status int, code, format string, a ...any) *regErr {
	return &regErr{status: status, code: code, msg: fmt.Sprintf(format, a...)}
}

// Is lets Go API callers match ErrNotFound and ErrLogin.
func (e *regErr) Is(target error) bool {
	return target == ErrNotFound && e.status == http.StatusNotFound || target == ErrLogin && e.code == "UNAUTHORIZED"
}

// ErrLogin: another registry wants a login that registry.mirror.logins does not have, or refused the one it has.
var ErrLogin = errors.New("the registry wants a login")

var (
	reUploads   = regexp.MustCompile(`^(.+)/blobs/uploads/([^/]*)$`)
	reBlob      = regexp.MustCompile(`^(.+)/blobs/([^/]+)$`)
	reManifest  = regexp.MustCompile(`^(.+)/manifests/([^/]+)$`)
	reTags      = regexp.MustCompile(`^(.+)/tags/list$`)
	reReferrers = regexp.MustCompile(`^(.+)/referrers/([^/]+)$`)
)

// Handler serves the OCI Distribution API under /v2/.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
		if id := req.Header.Get(loopHeader); id != "" && id == r.self { // PullWasm reached this server (wasm.go)
			w.Header().Set(loopHeader, id)
			writeErr(w, errf(http.StatusLoopDetected, "DENIED", "an artifact reference may not read this server's own registry"))
			return
		}
		if !r.authorized(req) {
			w.Header().Set("WWW-Authenticate", `Basic realm="kild-registry"`)
			writeErr(w, errf(401, "UNAUTHORIZED", "this registry needs a username and password (registry.auth.username / registry.auth.password); log in with `docker login <host>`"))
			return
		}
		if err := r.route(w, req); err != nil {
			var re *regErr
			if !errors.As(err, &re) {
				r.log.Error("registry request failed", "method", req.Method, "path", req.URL.Path, "err", err)
				re = errf(500, "UNKNOWN", "%v", err)
			}
			writeErr(w, re)
		}
	})
}

func (r *Registry) authorized(req *http.Request) bool {
	user := setUser.Get(r.cfg, config.Instance)
	if user == "" {
		return true
	}
	u, p, ok := req.BasicAuth()
	pass := setPassword.Reveal(r.cfg, config.Instance)
	return ok && subtle.ConstantTimeCompare([]byte(u), []byte(user))&subtle.ConstantTimeCompare([]byte(p), []byte(pass)) == 1
}

func writeErr(w http.ResponseWriter, e *regErr) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(e.status)
	_ = json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]any{{"code": e.code, "message": e.msg}}}) // client gone: nothing to do
}

func (r *Registry) route(w http.ResponseWriter, req *http.Request) error {
	p := req.URL.Path
	if p == "/v2" || p == "/v2/" {
		if req.Method != http.MethodGet && req.Method != http.MethodHead {
			return errf(405, "UNSUPPORTED", "use GET /v2/")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
		return nil
	}
	rest, ok := strings.CutPrefix(p, "/v2/")
	if !ok {
		return errf(404, "NOT_FOUND", "%s is not a registry path; the API lives under /v2/", p)
	}
	if rest == "_catalog" {
		return r.catalog(w, req)
	}
	type rt struct {
		re *regexp.Regexp
		fn func(w http.ResponseWriter, req *http.Request, name, arg string) error
	}
	for _, x := range []rt{{reUploads, r.uploadRoute}, {reBlob, r.blobRoute}, {reManifest, r.manifestRoute},
		{reTags, func(w http.ResponseWriter, req *http.Request, name, _ string) error { return r.tagsList(w, req, name) }},
		{reReferrers, r.referrers}} {
		m := x.re.FindStringSubmatch(rest)
		if m == nil {
			continue
		}
		if !validName(m[1]) {
			return errf(400, "NAME_INVALID", "%q is not a valid repository name (lowercase letters, digits and . _ - separators, / between components)", m[1])
		}
		arg := ""
		if len(m) > 2 {
			arg = m[2]
		}
		if r.isMirrorRepo(m[1]) {
			kind := map[*regexp.Regexp]string{reBlob: "blob", reManifest: "manifest", reTags: "tags"}[x.re]
			return r.mirrorRoute(w, req, kind, m[1], arg)
		}
		return x.fn(w, req, m[1], arg)
	}
	return errf(404, "NOT_FOUND", "%s is not a registry path", p)
}

// ---- blobs ----

func (r *Registry) blobRoute(w http.ResponseWriter, req *http.Request, name, dg string) error {
	hx, err := parseDigest(dg)
	if err != nil {
		return err
	}
	switch req.Method {
	case http.MethodGet, http.MethodHead:
		if !r.hasBlob(name, hx) {
			return errf(404, "BLOB_UNKNOWN", "blob %s is not in %s", dg, name)
		}
		f, err := os.Open(r.blobPath(hx))
		if err != nil {
			return errf(404, "BLOB_UNKNOWN", "blob %s is not in %s", dg, name)
		}
		defer func() { _ = f.Close() }() // read-only
		st, err := f.Stat()
		if err != nil {
			return r.diskErr("stat blob", err)
		}
		w.Header().Set("Docker-Content-Digest", dg)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("ETag", `"`+dg+`"`)
		http.ServeContent(w, req, "", st.ModTime(), f) // Range, If-None-Match, HEAD
		return nil
	case http.MethodDelete:
		r.content.RLock()
		defer r.content.RUnlock()
		p := r.linkPath(name, kBlobs, hx)
		if !exists(p) {
			return errf(404, "BLOB_UNKNOWN", "blob %s is not in %s", dg, name)
		}
		if err := os.Remove(p); err != nil {
			return r.diskErr("delete blob link", err)
		}
		w.WriteHeader(http.StatusAccepted)
		return nil
	}
	return errf(405, "UNSUPPORTED", "%s is not allowed on blobs", req.Method)
}

// ---- uploads ----

func uploadHeaders(w http.ResponseWriter, name string, u *upload) {
	end := u.size - 1
	if end < 0 {
		end = 0
	}
	w.Header().Set("Location", "/v2/"+name+"/blobs/uploads/"+u.id)
	w.Header().Set("Docker-Upload-UUID", u.id)
	w.Header().Set("Range", fmt.Sprintf("0-%d", end))
	w.Header().Set("Content-Length", "0")
}

func blobCreated(w http.ResponseWriter, name, dg string) {
	w.Header().Set("Location", "/v2/"+name+"/blobs/"+dg)
	w.Header().Set("Docker-Content-Digest", dg)
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusCreated)
}

// chunkRange validates Content-Range against the session and returns the
// expected chunk length (-1 when unknown).
func chunkRange(w http.ResponseWriter, req *http.Request, name string, u *upload) (int64, error) {
	want := req.ContentLength
	cr := req.Header.Get("Content-Range")
	if cr == "" {
		return want, nil
	}
	a, b, ok := strings.Cut(strings.TrimPrefix(cr, "bytes "), "-")
	start, e1 := strconv.ParseInt(a, 10, 64)
	end, e2 := strconv.ParseInt(b, 10, 64)
	if !ok || e1 != nil || e2 != nil || end < start {
		uploadHeaders(w, name, u)
		return 0, errf(416, "BLOB_UPLOAD_INVALID", "Content-Range %q is not <start>-<end>", cr)
	}
	if start != u.size {
		uploadHeaders(w, name, u)
		return 0, errf(416, "BLOB_UPLOAD_INVALID", "chunk starts at %d but the upload has %d bytes; resend from byte %d", start, u.size, u.size)
	}
	if want >= 0 && want != end-start+1 {
		uploadHeaders(w, name, u)
		return 0, errf(416, "BLOB_UPLOAD_INVALID", "Content-Range %q announces %d bytes but Content-Length is %d", cr, end-start+1, want)
	}
	return end - start + 1, nil
}

func (r *Registry) uploadRoute(w http.ResponseWriter, req *http.Request, name, id string) error {
	if id == "" {
		if req.Method != http.MethodPost {
			return errf(405, "UNSUPPORTED", "start an upload with POST /v2/%s/blobs/uploads/", name)
		}
		return r.startUpload(w, req, name)
	}
	u, err := r.getUpload(name, id)
	if err != nil {
		return err
	}
	defer u.mu.Unlock()
	switch req.Method {
	case http.MethodGet:
		uploadHeaders(w, name, u)
		w.WriteHeader(http.StatusNoContent)
		return nil
	case http.MethodDelete:
		r.dropUpload(u)
		w.WriteHeader(http.StatusNoContent)
		return nil
	case http.MethodPatch:
		want, err := chunkRange(w, req, name, u)
		if err != nil {
			return err
		}
		if err := r.appendChunk(u, req.Body, want); err != nil {
			return err
		}
		uploadHeaders(w, name, u)
		w.WriteHeader(http.StatusAccepted)
		return nil
	case http.MethodPut:
		dg := req.URL.Query().Get("digest")
		hx, err := parseDigest(dg)
		if err != nil {
			return err
		}
		want, err := chunkRange(w, req, name, u)
		if err != nil {
			return err
		}
		if want != 0 {
			if err := r.appendChunk(u, req.Body, want); err != nil {
				return err
			}
		}
		if err := r.commit(u, hx); err != nil {
			return err
		}
		blobCreated(w, name, dg)
		return nil
	}
	return errf(405, "UNSUPPORTED", "%s is not allowed on an upload", req.Method)
}

func (r *Registry) startUpload(w http.ResponseWriter, req *http.Request, name string) error {
	q := req.URL.Query()
	if mount := q.Get("mount"); mount != "" {
		if hx, err := parseDigest(mount); err == nil {
			if from := q.Get("from"); validName(from) && r.hasBlob(from, hx) {
				r.content.RLock()
				err := r.linkBlob(name, hx)
				if err == nil && !exists(r.blobPath(hx)) { // GC ran in between
					err = os.ErrNotExist
				}
				r.content.RUnlock()
				if err == nil {
					blobCreated(w, name, mount)
					return nil
				}
			}
		}
		// spec end-11: when mounting fails, start a normal upload instead
	}
	dg := q.Get("digest")
	var hx string
	if dg != "" {
		var err error
		if hx, err = parseDigest(dg); err != nil {
			return err
		}
	}
	u, err := r.newUpload(name)
	if err != nil {
		return err
	}
	defer u.mu.Unlock()
	if dg == "" {
		uploadHeaders(w, name, u)
		w.WriteHeader(http.StatusAccepted)
		return nil
	}
	if err := r.appendChunk(u, req.Body, req.ContentLength); err != nil {
		r.dropUpload(u)
		return err
	}
	if err := r.commit(u, hx); err != nil {
		r.dropUpload(u)
		return err
	}
	blobCreated(w, name, dg)
	return nil
}

// ---- manifests ----

func (r *Registry) manifestRoute(w http.ResponseWriter, req *http.Request, name, ref string) error {
	switch req.Method {
	case http.MethodGet, http.MethodHead:
		d, err := r.resolve(name, ref)
		if err != nil {
			return err
		}
		if !accepts(req.Header.Values("Accept"), d.MediaType) {
			return errf(404, "MANIFEST_UNKNOWN", "manifest %s is %s, which the request's Accept header does not list; add it to Accept", ref, d.MediaType)
		}
		hx, _ := parseDigest(d.Digest)
		var body []byte
		if req.Method == http.MethodGet {
			if body, err = os.ReadFile(r.blobPath(hx)); err != nil {
				return r.diskErr("read manifest", err)
			}
		}
		w.Header().Set("Content-Type", d.MediaType)
		w.Header().Set("Docker-Content-Digest", d.Digest)
		w.Header().Set("ETag", `"`+d.Digest+`"`)
		w.Header().Set("Content-Length", strconv.FormatInt(d.Size, 10))
		_, _ = w.Write(body) // client gone: nothing to do
		return nil
	case http.MethodPut:
		return r.putManifest(w, req, name, ref)
	case http.MethodDelete:
		if err := r.deleteRef(name, ref); err != nil {
			return err
		}
		w.WriteHeader(http.StatusAccepted)
		return nil
	}
	return errf(405, "UNSUPPORTED", "%s is not allowed on manifests", req.Method)
}

// accepts implements Accept negotiation: no header (or a wildcard) takes anything.
func accepts(accept []string, mt string) bool {
	if len(accept) == 0 {
		return true
	}
	for _, h := range accept {
		for _, part := range strings.Split(h, ",") {
			t, _, _ := strings.Cut(part, ";")
			switch strings.TrimSpace(t) {
			case mt, "*/*", "application/*", "application/json", "":
				return true
			}
		}
	}
	return false
}

func (r *Registry) putManifest(w http.ResponseWriter, req *http.Request, name, ref string) error {
	max := int64(setManifestMax.Get(r.cfg, config.Instance))
	body, err := io.ReadAll(io.LimitReader(req.Body, max+1))
	if err != nil {
		return errf(400, "MANIFEST_INVALID", "could not read the manifest: %v", err)
	}
	if int64(len(body)) > max {
		return errf(413, "SIZE_INVALID", "the manifest is larger than %d bytes; raise registry.manifest.max_size if this is expected", max)
	}
	ct, _, _ := strings.Cut(req.Header.Get("Content-Type"), ";")
	sum := sha256.Sum256(body)
	dg := "sha256:" + hex.EncodeToString(sum[:])
	tags := req.URL.Query()["tag"]
	if strings.Contains(ref, ":") {
		if ref != dg {
			if _, err := parseDigest(ref); err != nil {
				return err
			}
			return errf(400, "DIGEST_INVALID", "the manifest's digest is %s, not %s as in the URL", dg, ref)
		}
	} else {
		tags = append([]string{ref}, tags...)
	}
	for _, t := range tags {
		if !tagRe.MatchString(t) {
			return errf(400, "TAG_INVALID", "%q is not a valid tag (up to 128 of letters, digits, _ . -; not starting with . or -)", t)
		}
	}
	subject, err := r.storeManifest(name, dg, strings.TrimSpace(ct), body, tags)
	if err != nil {
		return err
	}
	if subject != "" {
		w.Header().Set("OCI-Subject", subject)
	}
	w.Header().Set("Location", "/v2/"+name+"/manifests/"+dg)
	w.Header().Set("Docker-Content-Digest", dg)
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusCreated)
	return nil
}

// ---- listing ----

// page applies n/last pagination (spec end-8b) and sets the Link header.
func page(w http.ResponseWriter, req *http.Request, path string, all []string) ([]string, error) {
	q := req.URL.Query()
	if last := q.Get("last"); last != "" {
		i := sort.SearchStrings(all, last)
		if i < len(all) && all[i] == last {
			i++
		}
		all = all[i:]
	}
	ns := q.Get("n")
	if ns == "" {
		return all, nil
	}
	n, err := strconv.Atoi(ns)
	if err != nil || n < 0 {
		return nil, errf(400, "PAGINATION_NUMBER_INVALID", "n=%q is not a non-negative number", ns)
	}
	if n < len(all) {
		all = all[:n]
		if n > 0 {
			w.Header().Set("Link", fmt.Sprintf(`<%s?n=%d&last=%s>; rel="next"`, path, n, url.QueryEscape(all[n-1])))
		}
	}
	return all, nil
}

func writeJSON(w http.ResponseWriter, ct string, v any) {
	w.Header().Set("Content-Type", ct)
	_ = json.NewEncoder(w).Encode(v) // client gone: nothing to do
}

func (r *Registry) tagsList(w http.ResponseWriter, req *http.Request, name string) error {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		return errf(405, "UNSUPPORTED", "use GET for tags")
	}
	tags, err := r.tags(name)
	if err != nil {
		return err
	}
	out, err := page(w, req, "/v2/"+name+"/tags/list", tags)
	if err != nil {
		return err
	}
	writeJSON(w, "application/json", map[string]any{"name": name, "tags": out})
	return nil
}

func (r *Registry) catalog(w http.ResponseWriter, req *http.Request) error {
	repos, err := r.repositories()
	if err != nil {
		return r.diskErr("list repositories", err)
	}
	out, err := page(w, req, "/v2/_catalog", repos)
	if err != nil {
		return err
	}
	writeJSON(w, "application/json", map[string]any{"repositories": out})
	return nil
}

func (r *Registry) referrers(w http.ResponseWriter, req *http.Request, name, dg string) error {
	hx, err := parseDigest(dg)
	if err != nil {
		return err
	}
	dir := r.linkPath(name, kReferrers, hx)
	ents, err := listHex(dir)
	if err != nil {
		return r.diskErr("list referrers", err)
	}
	at := req.URL.Query().Get("artifactType")
	list := []json.RawMessage{}
	for _, e := range ents {
		if !exists(r.linkPath(name, kManifests, e)) {
			continue // deleted manifest whose referrer file is left over
		}
		raw, err := os.ReadFile(dir + string(os.PathSeparator) + e)
		if err != nil {
			continue
		}
		if at != "" {
			var d descriptor
			if json.Unmarshal(raw, &d) != nil || d.ArtifactType != at {
				continue
			}
		}
		list = append(list, raw)
	}
	if at != "" {
		w.Header().Set("OCI-Filters-Applied", "artifactType")
	}
	writeJSON(w, mtOCIIndex, map[string]any{"schemaVersion": 2, "mediaType": mtOCIIndex, "manifests": list})
	return nil
}
