package toolcache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/s3gw"
	"github.com/lu2000luk/kild/core/toolcache/folders"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	"github.com/lu2000luk/kild/gen/kild/buildcache/v1/buildcachev1connect"
)

type blobClient = buildcachev1connect.BuildCacheServiceClient

// Base is the gateway's mount point; each tool is under Base + id + "/".
const Base = "/v1/cache/"

// ScopeHeader names a scope to write (or read) instead of the token's own;
// writing any scope but the token's is refused (the poisoning rule).
const ScopeHeader = "X-Kild-Cache-Scope"

// IsGatewayPath reports whether p is served by the gateway, which checks
// its own tokens (they are not Kild API tokens) and its own body sizes.
func IsGatewayPath(p string) bool {
	rest, ok := strings.CutPrefix(p, Base)
	if !ok {
		return false
	}
	id, _, _ := strings.Cut(rest, "/")
	_, known := Lookup(id)
	return known && len(rest) > len(id) // "/v1/cache/turbo" alone is not a tool URL
}

var keyRe = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`)

// ValidKey is the gateway's key rule (the components check it again):
// [A-Za-z0-9._-] segments joined by '/', no "." or ".." segment, at most 512 bytes.
func ValidKey(k string) bool {
	if k == "" || len(k) > 512 || !keyRe.MatchString(k) {
		return false
	}
	for _, s := range strings.Split(k, "/") {
		if s == "." || s == ".." {
			return false
		}
	}
	return true
}

// request is one gateway call, authenticated.
type request struct {
	w     http.ResponseWriter
	r     *http.Request
	s     *Service
	tool  Tool
	ad    *adapter
	rest  string // the path after /v1/cache/<tool>/
	tok   string
	c     Claims
	chain config.Chain
	cl    blobClient // nil: no store
	why   string     // why cl is nil
	// merges: what trusted builds share is that of the workspace's projects (D471).
	merges bool
	only   *place // nil: every place the token reads
}

// place is where an entry is: a project, or SharedProject, and a scope in it.
type place struct{ project, scope string }

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, Base)
	id, rest, _ := strings.Cut(rest, "/")
	t, ok := Lookup(id)
	if !ok {
		http.Error(w, fmt.Sprintf("no tool cache %q here: the tools are %s", id, strings.Join(IDs(), ", ")), http.StatusNotFound)
		return
	}
	ad := adapters[id]
	if ad == nil {
		ad = foldersOnly
	}
	rq := &request{w: w, r: r, s: s, tool: t, ad: ad, rest: rest}
	if !SetEnabled.Get(s.o.Config, config.Instance) {
		rq.fail(http.StatusForbidden, "disabled", "Tool caches are off on this Kild instance (toolcache.enabled). The tool builds without the cache.", ResDenied)
		return
	}
	rq.tok = tokenOf(r)
	c, err := Verify(s.Key(), rq.tok, s.o.now(), SetLeeway.Get(s.o.Config, config.Instance))
	switch {
	case errors.Is(err, ErrExpired):
		w.Header().Set("WWW-Authenticate", `Bearer realm="kild-cache", error="invalid_token"`)
		rq.fail(http.StatusUnauthorized, "expired", "The tool cache token expired. A build's token lasts its timeout plus toolcache.token.build_grace; outside builds run `kild cache env "+id+"` again. The tool builds without the cache meanwhile.", ResDenied)
		return
	case err != nil:
		w.Header().Set("WWW-Authenticate", `Bearer realm="kild-cache"`)
		rq.fail(http.StatusUnauthorized, "unauthenticated", "Missing or invalid tool cache token. Get one with `kild cache env "+id+"` (or POST /v1/cache/token); it goes in the tool's settings as a bearer token or as the password.", ResDenied)
		return
	}
	if c.Main != 0 && s.o.MainCutAt != nil {
		switch at, err := s.o.MainCutAt(r.Context()); {
		case err != nil:
			rq.fail(http.StatusServiceUnavailable, "unavailable", "Kild can't check this tool cache token right now. The tool builds without the cache meanwhile.", ResDenied)
			return
		case !at.IsZero() && c.Main <= at.Unix():
			w.Header().Set("WWW-Authenticate", `Bearer realm="kild-cache", error="invalid_token"`)
			rq.fail(http.StatusUnauthorized, "expired", "This tool cache token ended when the main instance was cut off. Sign in with your password for this instance and run `kild cache env "+id+"` again.", ResDenied)
			return
		}
	}
	rq.c, rq.chain = c, Chain(c.Workspace, c.Project)
	switch {
	case !c.Allows(id):
		rq.fail(http.StatusForbidden, "forbidden", "This token is not for "+t.Name+": get one that includes it (`kild cache env "+id+"`).", ResDenied)
		return
	case !SetEnabled.Get(s.o.Config, rq.chain) || !t.enabled.Get(s.o.Config, rq.chain):
		rq.fail(http.StatusForbidden, "disabled", t.Name+"'s cache is off for this project (toolcache.enabled or toolcache."+id+".enabled). Turn it on in the project's Settings > Build cache.", ResDenied)
		return
	}
	if ok, wait := s.rate.allow(Fingerprint(rq.tok), s.o.now(), SetRate.Get(s.o.Config, config.Instance), SetBurst.Get(s.o.Config, config.Instance)); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		rq.fail(http.StatusTooManyRequests, "rate_limited", "Too many cache requests for this token (toolcache.rate per second). The tool treats this as a miss.", ResRefused)
		return
	}
	if cl, err := s.o.Client(c.Instance); err != nil || !s.works(r.Context(), c.Instance) {
		rq.why = ErrUnavailable.Error()
	} else {
		rq.cl = cl
	}
	rq.merges = c.Merged && Shares(s.o.Config, c.Workspace, c.Project)
	if strings.HasPrefix(rest, folders.Path) {
		serveFolder(rq)
		return
	}
	ad.serve(rq)
}

// tokenOf takes the token from a bearer header, or from basic auth's
// password (Gradle, Maven, sccache and ccache can only send that).
func tokenOf(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	if user, pass, ok := r.BasicAuth(); ok {
		if pass == "" {
			return user
		}
		return pass
	}
	return ""
}

// fail answers an error the tool's way and counts it.
func (rq *request) fail(status int, code, msg, result string) {
	if result != "" && rq.c.Project != "" { // unauthenticated calls count against no project
		rq.s.count(rq.c.Project, rq.tool.ID, result, 0, 0, 0)
	}
	if rq.ad != nil && rq.ad.json {
		writeJSON(rq.w, status, map[string]string{"code": code, "message": msg})
		return
	}
	rq.w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	rq.w.Header().Set("X-Content-Type-Options", "nosniff")
	rq.w.WriteHeader(status)
	if rq.r.Method != http.MethodHead {
		_, _ = io.WriteString(rq.w, msg+"\n")
	}
}

func (rq *request) badKey(k string) {
	rq.fail(http.StatusBadRequest, "bad_key", fmt.Sprintf("%.80q is not a valid cache key: use 1 to 512 characters of A-Z a-z 0-9 . _ - in segments joined by /, without . or .. segments.", k), ResRefused)
}

func (rq *request) key(p place, k string) *buildcachev1.BlobKey {
	return &buildcachev1.BlobKey{WorkspaceId: rq.c.Workspace, ProjectId: p.project, Tool: rq.tool.ID, Scope: p.scope, Key: k}
}

// writes is where the request may write. Only a token that writes "shared" anyway
// writes what the projects share: a pull request has a scope of its own.
func (rq *request) writes() place {
	if rq.c.Write == ScopeShared && rq.merges {
		return place{SharedProject, rq.poolScopes()[0]}
	}
	return place{rq.c.Project, rq.c.Write}
}

// mayWrite answers the request when it may not. Where only builds of protected
// environments write "shared", a person's token does not, nor one from before the
// project had the setting. The same goes for "shared-<key>" (Build.Own).
func (rq *request) mayWrite() bool {
	switch {
	case rq.c.Write == "":
		rq.fail(http.StatusForbidden, "read_only", "This token is read-only: the tool can read the cache but not change it.", ResDenied)
	case strings.HasPrefix(rq.c.Write, ScopeShared) && !rq.c.Protected && SetSharedWrite.Get(rq.s.o.Config, rq.chain) == "protected":
		rq.fail(http.StatusForbidden, "protected", "Only builds of protected environments write this project's shared cache (toolcache.shared_write is protected), and this token is not of one. Get a token that writes your own part (`kild cache env` without --write-shared), or set toolcache.shared_write to environments in the project's Settings > Build cache.", ResDenied)
	default:
		return true
	}
	return false
}

// poolScopes are the parts of what the projects share that this one uses, the one it
// writes first. A project where only protected environments write "shared" must not
// read what the other environments of another project wrote.
func (rq *request) poolScopes() []string {
	if SetSharedWrite.Get(rq.s.o.Config, rq.chain) == "protected" {
		return []string{scopeProtected}
	}
	return []string{ScopeShared, scopeProtected}
}

// places are where to look, in order: what the projects share comes before what the
// project had of its own in "shared", which it goes on reading.
func (rq *request) places() ([]place, bool) {
	if rq.only != nil {
		return []place{*rq.only}, true
	}
	scopes, ok := rq.readScopes()
	var out []place
	for _, sc := range scopes {
		if sc == ScopeShared && rq.merges {
			for _, pool := range rq.poolScopes() {
				out = append(out, place{SharedProject, pool})
			}
		}
		out = append(out, place{rq.c.Project, sc})
	}
	return out, ok
}

// readScopes are the scopes to look in, in order: the named one when the
// request names a readable one, else the token's.
func (rq *request) readScopes() ([]string, bool) {
	if sc := rq.r.Header.Get(ScopeHeader); sc != "" {
		for _, x := range rq.c.Read {
			if x == sc {
				return []string{sc}, true
			}
		}
		return nil, false
	}
	return rq.c.Read, true
}

// found is an open blob: its info and the rest of the stream.
type found struct {
	info   *buildcachev1.BlobInfo
	stream *connect.ServerStreamForClient[buildcachev1.BlobGetResponse]
	cancel context.CancelFunc
}

func (f *found) close() {
	if f.stream != nil {
		_ = f.stream.Close()
	}
	f.cancel()
}

// open finds key in the readable scopes. A store that is missing, slow or
// failing is a miss: the tool builds without the cache.
func (rq *request) open(k string) (*found, error) {
	places, ok := rq.places()
	if !ok {
		return nil, errScope
	}
	if rq.cl == nil {
		return nil, nil
	}
	for _, p := range places {
		if f := rq.openAt(p, k); f != nil {
			return f, nil
		}
	}
	return nil, nil
}

func (rq *request) openAt(p place, k string) *found {
	ctx, cancel := context.WithCancel(rq.r.Context())
	timer := time.AfterFunc(SetBackendTimeout.Get(rq.s.o.Config, config.Instance), cancel)
	st, err := rq.cl.BlobGet(ctx, connect.NewRequest(&buildcachev1.BlobGetRequest{Key: rq.key(p, k)}))
	if err == nil && st.Receive() {
		timer.Stop()
		if in, ok := st.Msg().Part.(*buildcachev1.BlobGetResponse_Info); ok {
			return &found{info: in.Info, stream: st, cancel: cancel}
		}
	}
	timer.Stop()
	if st != nil {
		if serr := st.Err(); serr != nil && connect.CodeOf(serr) != connect.CodeNotFound {
			rq.s.o.Log.Debug("tool cache lookup failed: a miss", "tool", rq.tool.ID, "scope", p.scope, "err", serr)
		}
		_ = st.Close()
	}
	cancel()
	return nil
}

var errScope = errors.New("scope not readable")

// stat finds key's info in the readable scopes (nil: a miss).
func (rq *request) stat(k string) (*buildcachev1.BlobInfo, error) {
	places, ok := rq.places()
	if !ok {
		return nil, errScope
	}
	if rq.cl == nil {
		return nil, nil
	}
	for _, p := range places {
		key := rq.key(p, k)
		ctx, cancel := context.WithTimeout(rq.r.Context(), SetBackendTimeout.Get(rq.s.o.Config, config.Instance))
		res, err := rq.cl.BlobStat(ctx, connect.NewRequest(&buildcachev1.BlobStatRequest{Key: key}))
		cancel()
		if err == nil && res.Msg.Found {
			return res.Msg.Info, nil
		}
	}
	return nil, nil
}

func etag(in *buildcachev1.BlobInfo) string { return `"` + in.Sha256 + `"` }

// serveBlob answers GET or HEAD for key: headers from the blob (extra adds
// the tool's own), 304 for a matching If-None-Match, 404 for a miss. The
// body is passed on one chunk behind, so a blob that fails its integrity
// check at the end is cut short and the tool sees a broken download.
func (rq *request) serveBlob(k string, extra func(h http.Header, in *buildcachev1.BlobInfo)) {
	if !ValidKey(k) {
		rq.badKey(k)
		return
	}
	head := rq.r.Method == http.MethodHead
	var f *found
	var in *buildcachev1.BlobInfo
	var err error
	if head {
		in, err = rq.stat(k)
	} else {
		f, err = rq.open(k)
		if f != nil {
			defer f.close()
			in = f.info
		}
	}
	if err != nil {
		rq.fail(http.StatusForbidden, "forbidden", "This token may not read the scope named in "+ScopeHeader+".", ResDenied)
		return
	}
	if in == nil {
		if !head {
			rq.s.count(rq.c.Project, rq.tool.ID, ResMiss, 0, 0, 0)
		}
		rq.fail(http.StatusNotFound, "not_found", "Not in the cache.", "")
		return
	}
	h := rq.w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Length", strconv.FormatUint(in.Size, 10))
	h.Set("ETag", etag(in))
	if in.CreatedMs > 0 {
		h.Set("Last-Modified", time.UnixMilli(in.CreatedMs).UTC().Format(http.TimeFormat))
	}
	if extra != nil {
		extra(h, in)
	}
	if inm := rq.r.Header.Get("If-None-Match"); inm != "" && (inm == "*" || strings.Contains(inm, etag(in))) {
		h.Del("Content-Length")
		rq.w.WriteHeader(http.StatusNotModified)
		return
	}
	if head {
		rq.w.WriteHeader(http.StatusOK)
		return
	}
	rq.w.WriteHeader(http.StatusOK)
	var pending []byte
	var sent uint64
	for f.stream.Receive() {
		c, ok := f.stream.Msg().Part.(*buildcachev1.BlobGetResponse_Chunk)
		if !ok {
			continue
		}
		if len(pending) > 0 {
			if _, err := rq.w.Write(pending); err != nil {
				return // the tool went away
			}
			sent += uint64(len(pending))
		}
		pending = append(pending[:0], c.Chunk...)
	}
	if err := f.stream.Err(); err != nil || sent+uint64(len(pending)) != in.Size {
		rq.s.o.Log.Warn("tool cache blob could not be read whole: the download is cut, a miss for the tool", "tool", rq.tool.ID, "err", err)
		rq.s.count(rq.c.Project, rq.tool.ID, ResError, 0, 0, 0)
		panic(http.ErrAbortHandler) // the client sees fewer bytes than Content-Length
	}
	_, _ = rq.w.Write(pending)
	saved, _ := strconv.ParseInt(in.Meta["duration"], 10, 64)
	rq.s.count(rq.c.Project, rq.tool.ID, ResHit, 0, in.Size, saved)
}

// putBlob stores the request body under key in the token's write scope.
// sha (lowercase hex, optional) is checked by the store: Bazel's CAS key.
// It answers the response itself unless ok is passed back true with no
// body written (the adapter then writes its own success).
func (rq *request) putBlob(k, sha string, meta map[string]string) (*buildcachev1.BlobInfo, bool) {
	if !ValidKey(k) {
		rq.badKey(k)
		return nil, false
	}
	scope := rq.c.Write
	if sc := rq.r.Header.Get(ScopeHeader); sc != "" && sc != scope {
		rq.fail(http.StatusForbidden, "forbidden", fmt.Sprintf("This token writes the %q scope only; %q is written by trusted builds (toolcache.shared_write). Pull requests read the shared cache and write their own.", scope, sc), ResDenied)
		return nil, false
	}
	if !rq.mayWrite() {
		return nil, false
	}
	if rq.cl == nil {
		rq.fail(http.StatusServiceUnavailable, "unavailable", rq.why, ResError)
		return nil, false
	}
	limit := uint64(max(SetMaxBlob.Get(rq.s.o.Config, rq.chain), 0))
	size := rq.r.ContentLength
	if size > 0 && uint64(size) > limit {
		rq.fail(rq.ad.tooLarge, "too_large", fmt.Sprintf("This entry is %d bytes, over the %d-byte limit (toolcache.blob.max_bytes). It is not cached.", size, limit), ResRefused)
		return nil, false
	}
	to := rq.writes()
	key := rq.key(to, k)
	if rq.r.Header.Get("If-None-Match") == "*" {
		ctx, cancel := context.WithTimeout(rq.r.Context(), SetBackendTimeout.Get(rq.s.o.Config, config.Instance))
		res, err := rq.cl.BlobStat(ctx, connect.NewRequest(&buildcachev1.BlobStatRequest{Key: key}))
		cancel()
		if err == nil && res.Msg.Found {
			rq.fail(http.StatusPreconditionFailed, "exists", "Already in the cache.", "")
			return nil, false
		}
	}
	if q := rq.s.Quota(rq.c.Workspace, to.project); q > 0 {
		used, err := rq.s.measured(rq.r.Context(), rq.cl, rq.c.Workspace, to.project)
		if err == nil && used+uint64(max(size, 0)) > q {
			rq.s.kick(rq.c.Workspace, to.project)
			rq.s.quotaHit(rq.c.Project, rq.tool.ID)
			whose, setting := "project's", SetQuota.Key
			if to.project == SharedProject {
				whose, setting = "projects' shared", SetShareQuota.Key
			}
			rq.fail(rq.ad.quotaFull, "over_limit", fmt.Sprintf("The %s tool caches are full (%d of %d bytes, %s). The oldest entries are being pruned; this entry is not cached.", whose, used, q, setting), ResRefused)
			return nil, false
		}
	}
	ctx, cancel := context.WithCancel(rq.r.Context())
	defer cancel()
	st := rq.cl.BlobPut(ctx)
	if err := st.Send(&buildcachev1.BlobPutRequest{Part: &buildcachev1.BlobPutRequest_Header{Header: &buildcachev1.BlobPutHeader{
		Key: key, Size: size, Sha256: sha, Meta: meta, MaxBytes: limit}}}); err == nil {
		buf := make([]byte, 256<<10)
		for {
			n, rerr := s3gw.Fill(rq.r.Body, buf)
			if n > 0 {
				if err := st.Send(&buildcachev1.BlobPutRequest{Part: &buildcachev1.BlobPutRequest_Chunk{Chunk: buf[:n]}}); err != nil {
					break // the store answered early: CloseAndReceive has why
				}
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				cancel() // without ending the request, which can overtake this: the store would keep half of the entry
				rq.fail(http.StatusBadRequest, "cut", "The upload was cut before its end; nothing was stored.", ResError)
				return nil, false
			}
		}
	}
	res, err := st.CloseAndReceive()
	if err == nil {
		rq.s.grew(rq.c.Workspace, to.project, res.Msg.Info.GetSize())
		rq.s.count(rq.c.Project, rq.tool.ID, ResPut, res.Msg.Info.GetSize(), 0, 0)
		return res.Msg.Info, true
	}
	switch connect.CodeOf(err) {
	case connect.CodeInvalidArgument:
		msg := cacheMsg(err)
		if sha != "" && strings.Contains(msg, "SHA-256") {
			msg = "The body does not match its key: " + msg + ". Nothing was stored."
		}
		rq.fail(http.StatusBadRequest, "bad_request", msg, ResRefused)
	case connect.CodeResourceExhausted:
		rq.fail(rq.ad.tooLarge, "too_large", cacheMsg(err)+" (toolcache.blob.max_bytes). It is not cached.", ResRefused)
	case connect.CodeUnimplemented:
		rq.fail(http.StatusServiceUnavailable, "unavailable", ErrUnavailable.Error(), ResError)
	default:
		rq.s.o.Log.Warn("tool cache upload failed", "tool", rq.tool.ID, "err", err)
		rq.fail(http.StatusServiceUnavailable, "unavailable", "The cache store failed: "+cacheMsg(err)+". The tool builds without it.", ResError)
	}
	return nil, false
}

// deleteBlob removes key from the token's write scope.
func (rq *request) deleteBlob(k string) {
	if !ValidKey(k) {
		rq.badKey(k)
		return
	}
	if !rq.mayWrite() {
		return
	}
	if rq.cl == nil {
		rq.fail(http.StatusServiceUnavailable, "unavailable", rq.why, ResError)
		return
	}
	key := rq.key(rq.writes(), k)
	if _, err := rq.cl.BlobDelete(rq.r.Context(), connect.NewRequest(&buildcachev1.BlobDeleteRequest{Key: key})); err != nil {
		rq.fail(http.StatusServiceUnavailable, "unavailable", "The cache store failed: "+cacheMsg(err), ResError)
		return
	}
	rq.w.WriteHeader(http.StatusNoContent)
}

func cacheMsg(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}
