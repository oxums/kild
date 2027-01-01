package toolcache

// The tool adapters: each maps its tool's cache protocol onto the blob
// helpers in gateway.go. Sources: Turborepo's Remote Cache API (the spec at
// turborepo.dev/api/remote-cache-spec), Nx's self-hosted cache spec (from
// memory, to verify), Bazel's HTTP caching protocol (bazel.build/remote/caching),
// Gradle's HttpBuildCache, the Maven build cache extension's remote cache,
// ccache's HTTP storage backend, sccache's WebDAV backend (OpenDAL), and the
// GOCACHEPROG protocol (cmd/go/internal/cacheprog).

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/toolcache/folders"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
)

type adapter struct {
	// json: errors as {"code","message"} (Turborepo); else plain text.
	json bool
	// The statuses for "not cached because too large" and "the quota is full":
	// what the tool treats as a skipped upload, never a failed build.
	tooLarge, quotaFull int
	serve               func(rq *request)
}

var adapters = map[string]*adapter{
	"turbo":   {json: true, tooLarge: http.StatusRequestEntityTooLarge, quotaFull: http.StatusInsufficientStorage, serve: serveTurbo},
	"nx":      {tooLarge: http.StatusRequestEntityTooLarge, quotaFull: http.StatusInsufficientStorage, serve: serveNx},
	"bazel":   {tooLarge: http.StatusRequestEntityTooLarge, quotaFull: http.StatusInsufficientStorage, serve: serveBazel},
	"moon":    {tooLarge: http.StatusRequestEntityTooLarge, quotaFull: http.StatusInsufficientStorage, serve: serveMoon},
	"gradle":  {tooLarge: http.StatusRequestEntityTooLarge, quotaFull: http.StatusRequestEntityTooLarge, serve: servePlain(false)},
	"maven":   {tooLarge: http.StatusRequestEntityTooLarge, quotaFull: http.StatusRequestEntityTooLarge, serve: servePlain(false)},
	"ccache":  {tooLarge: http.StatusRequestEntityTooLarge, quotaFull: http.StatusInsufficientStorage, serve: servePlain(true)},
	"sccache": {tooLarge: http.StatusRequestEntityTooLarge, quotaFull: http.StatusInsufficientStorage, serve: serveWebDAV},
	"go":      {tooLarge: http.StatusRequestEntityTooLarge, quotaFull: http.StatusInsufficientStorage, serve: serveGo},
}

// foldersOnly is the adapter of a tool with no cache protocol: serveFolder answers
// what there is.
var foldersOnly = &adapter{tooLarge: http.StatusRequestEntityTooLarge, quotaFull: http.StatusInsufficientStorage, serve: func(rq *request) {
	rq.fail(http.StatusNotFound, "not_found", rq.tool.Name+" has no remote cache of its own. Kild keeps its folders: in builds with RUN --mount=type=cache, elsewhere with `kild cache run "+rq.tool.ID+" -- <command>`.", "")
}}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (rq *request) method(allowed ...string) bool {
	for _, m := range allowed {
		if rq.r.Method == m {
			return true
		}
	}
	rq.w.Header().Set("Allow", strings.Join(allowed, ", "))
	rq.fail(http.StatusMethodNotAllowed, "method", rq.r.Method+" is not part of "+rq.tool.Name+"'s cache protocol here.", "")
	return false
}

// ---- Turborepo ----

// Meta keys Turborepo sends on upload and gets back on download.
var turboHeaders = map[string]string{"x-artifact-duration": "duration", "x-artifact-tag": "tag", "x-artifact-sha": "sha", "x-artifact-dirty-hash": "dirty"}

func serveTurbo(rq *request) {
	rest := strings.TrimPrefix(rq.rest, "v8/") // turbo calls <TURBO_API>/v8/artifacts/…
	switch {
	case rest == "artifacts/status":
		if !rq.method(http.MethodGet) {
			return
		}
		status := "enabled"
		if rq.cl == nil {
			status = "disabled"
		} else if q := rq.s.Quota(rq.c.Workspace, rq.writes().project); q > 0 {
			if used, err := rq.s.measured(rq.r.Context(), rq.cl, rq.c.Workspace, rq.writes().project); err == nil && used >= q {
				status = "over_limit"
			}
		}
		writeJSON(rq.w, http.StatusOK, map[string]string{"status": status})
	case rest == "artifacts":
		if rq.method(http.MethodPost) {
			turboQuery(rq)
		}
	case rest == "artifacts/events":
		if rq.method(http.MethodPost) {
			_, _ = io.Copy(io.Discard, io.LimitReader(rq.r.Body, 1<<20)) // the gateway counts hits itself
			rq.w.WriteHeader(http.StatusOK)
		}
	case strings.HasPrefix(rest, "artifacts/"):
		hash := strings.TrimPrefix(rest, "artifacts/")
		switch rq.r.Method {
		case http.MethodGet, http.MethodHead:
			head := rq.r.Method == http.MethodHead
			rq.serveBlob(hash, func(h http.Header, in *buildcachev1.BlobInfo) {
				for hdr, m := range turboHeaders {
					if v := in.Meta[m]; v != "" && (!head || m != "tag") {
						h.Set(hdr, v)
					}
				}
			})
		case http.MethodPut:
			meta := map[string]string{}
			for hdr, m := range turboHeaders {
				if v := rq.r.Header.Get(hdr); v != "" {
					meta[m] = v
				}
			}
			if len(meta["tag"]) > 600 {
				rq.fail(http.StatusBadRequest, "bad_request", "x-artifact-tag is longer than 600 characters.", "")
				return
			}
			if _, ok := rq.putBlob(hash, "", meta); ok {
				writeJSON(rq.w, http.StatusAccepted, map[string][]string{"urls": {rq.r.URL.Path}})
			}
		default:
			rq.method(http.MethodGet, http.MethodHead, http.MethodPut)
		}
	default:
		rq.fail(http.StatusNotFound, "not_found", "Not a Turborepo remote cache endpoint.", "")
	}
}

// turboQuery answers POST /artifacts: each hash's size, duration and tag, or null.
func turboQuery(rq *request) {
	var in struct {
		Hashes []string `json:"hashes"`
	}
	if err := json.NewDecoder(io.LimitReader(rq.r.Body, 1<<20)).Decode(&in); err != nil {
		rq.fail(http.StatusBadRequest, "bad_request", "The body must be {\"hashes\": [...]}: "+err.Error(), "")
		return
	}
	if len(in.Hashes) > 1000 {
		rq.fail(http.StatusBadRequest, "bad_request", "At most 1000 hashes per query.", "")
		return
	}
	out := map[string]any{}
	for _, h := range in.Hashes {
		if !ValidKey(h) {
			out[h] = map[string]any{"error": map[string]string{"message": "not a valid hash"}}
			continue
		}
		info, err := rq.stat(h)
		if err != nil || info == nil {
			out[h] = nil
			continue
		}
		d, _ := strconv.ParseInt(info.Meta["duration"], 10, 64)
		e := map[string]any{"size": info.Size, "taskDurationMs": d}
		if t := info.Meta["tag"]; t != "" {
			e["tag"] = t
		}
		out[h] = e
	}
	writeJSON(rq.w, http.StatusOK, out)
}

// ---- Nx: GET and PUT <server>/v1/cache/{hash} ----

func serveNx(rq *request) {
	hash, ok := strings.CutPrefix(rq.rest, "v1/cache/")
	if !ok {
		rq.fail(http.StatusNotFound, "not_found", "Not an Nx remote cache endpoint: Nx calls <NX_SELF_HOSTED_REMOTE_CACHE_SERVER>/v1/cache/<hash>.", "")
		return
	}
	switch rq.r.Method {
	case http.MethodGet, http.MethodHead:
		rq.serveBlob(hash, nil)
	case http.MethodPut:
		if ValidKey(hash) && rq.c.Write != "" && rq.cl != nil {
			k := rq.key(rq.writes(), hash)
			if res, err := rq.cl.BlobStat(rq.r.Context(), connect.NewRequest(&buildcachev1.BlobStatRequest{Key: k})); err == nil && res.Msg.Found {
				rq.fail(http.StatusConflict, "exists", "Cannot override an existing record.", "")
				return
			}
		}
		if _, ok := rq.putBlob(hash, "", nil); ok {
			rq.w.WriteHeader(http.StatusAccepted)
		}
	default:
		rq.method(http.MethodGet, http.MethodHead, http.MethodPut)
	}
}

// ---- Bazel: /ac/<sha256> and /cas/<sha256>, with an optional instance name before them ----

var hex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

func serveBazel(rq *request) {
	parts := strings.Split(rq.rest, "/")
	if len(parts) == 3 { // <instance>/ac/<hash>: bazel-remote's form; the instance is ignored
		parts = parts[1:]
	}
	if len(parts) != 2 || (parts[0] != "ac" && parts[0] != "cas") || !hex64.MatchString(parts[1]) {
		rq.fail(http.StatusBadRequest, "bad_key", fmt.Sprintf("%.80q is not ac/<sha256> or cas/<sha256> (64 lowercase hex digits).", rq.rest), ResRefused)
		return
	}
	key := parts[0] + "/" + parts[1]
	switch rq.r.Method {
	case http.MethodGet, http.MethodHead:
		rq.serveBlob(key, nil)
	case http.MethodPut:
		sha := ""
		if parts[0] == "cas" {
			sha = parts[1] // a CAS entry is addressed by its own hash: the store refuses a body that does not match
		}
		if _, ok := rq.putBlob(key, sha, nil); ok {
			rq.w.WriteHeader(http.StatusOK)
		}
	default:
		rq.method(http.MethodGet, http.MethodHead, http.MethodPut)
	}
}

// ---- moon: Bazel's protocol over HTTP, after it asked for <url>/status
// (moonrepo.dev/docs/guides/remote-cache, crates/cache-remote/src/http_remote_storage.rs) ----

func serveMoon(rq *request) {
	if rq.rest == "status" {
		if rq.method(http.MethodGet, http.MethodHead) {
			rq.w.WriteHeader(http.StatusOK)
		}
		return
	}
	serveBazel(rq)
}

// ---- the folders of tools (package folders): GET, HEAD and PUT
// <url>/_folders/<folder>/<processor>[/<whose>]/<lockfiles> ----

// latest names the newest archive of a group. In what the projects share each has one
// of its own as well.
const latest = "latest"

func (rq *request) latest() string { return latest + "-" + rq.c.Project }

// mostOfOthers is how large an archive of another project may be that stands in for one
// this project does not have: most of it is for nothing.
func (rq *request) mostOfOthers() uint64 {
	return uint64(max(SetFolderOthers.Get(rq.s.o.Config, rq.chain), 0)) //nolint:gosec // not below 0
}

func serveFolder(rq *request) {
	rq.ad = foldersOnly // its errors are plain text for every tool
	parts := strings.Split(strings.TrimPrefix(rq.rest, folders.Path), "/")
	t, _ := folders.Lookup(rq.tool.ID)
	f, ok := t.Folder(parts[0])
	n := 3
	if f.Own { // made from a project's code
		n = 4
	}
	if f.Own || f.Mixed || rq.r.Header.Get(folders.MixedHeader) != "" { // it stays there, whoever asks
		rq.merges = false
	}
	exact := parts[len(parts)-1]
	if !ok || len(parts) != n || strings.HasPrefix(exact, latest) || !ValidKey(rq.rest) {
		rq.fail(http.StatusNotFound, "not_found", "Not a cache folder of "+rq.tool.Name+".", "")
		return
	}
	group := strings.TrimSuffix(rq.rest, exact)
	switch rq.r.Method {
	case http.MethodGet, http.MethodHead:
		k := rq.rest
		if rq.r.Header.Get(folders.OlderHeader) != "" {
			if in, _ := rq.stat(k); in == nil {
				k = rq.newest(group, k)
			}
		}
		rq.serveBlob(k, func(h http.Header, _ *buildcachev1.BlobInfo) { h.Set(folders.KeyHeader, strings.TrimPrefix(k, group)) })
	case http.MethodPut:
		if in, ok := rq.putBlob(rq.rest, "", nil); ok {
			if to := rq.writes(); to.project == SharedProject {
				rq.name(to, group+rq.latest(), rq.rest)
				if in.GetSize() <= rq.mostOfOthers() { // else no other project takes it, and they go on with the one before
					rq.name(to, group+latest, rq.rest)
				}
			} else {
				rq.name(to, group+latest, rq.rest)
			}
			rq.w.WriteHeader(http.StatusCreated)
		}
	default:
		rq.method(http.MethodGet, http.MethodHead, http.MethodPut)
	}
}

// newest is the key of the newest archive of a group, and reading is limited to
// where it is: the project's own before one of another project, which has to be small
// enough. Without one the exact key comes back, which is a miss.
func (rq *request) newest(group, exact string) string {
	places, ok := rq.places()
	if !ok || rq.cl == nil {
		return exact
	}
	type try struct {
		place
		name   string
		others bool
	}
	var tries, last []try
	for _, p := range places {
		if p.project == SharedProject {
			tries, last = append(tries, try{p, rq.latest(), false}), append(last, try{p, latest, true})
		} else {
			tries = append(tries, try{p, latest, false})
		}
	}
	for _, p := range append(tries, last...) {
		f := rq.openAt(p.place, group+p.name)
		if f == nil {
			continue
		}
		var name []byte
		for f.stream.Receive() {
			if c, ok := f.stream.Msg().Part.(*buildcachev1.BlobGetResponse_Chunk); ok && len(name) <= 512 {
				name = append(name, c.Chunk...)
			}
		}
		f.close()
		k := string(name)
		if rest, ok := strings.CutPrefix(k, group); !ok || strings.Contains(rest, "/") || !ValidKey(k) {
			continue
		}
		rq.only = &p.place
		if in, _ := rq.stat(k); in != nil && (!p.others || in.Size <= rq.mostOfOthers()) {
			return k
		}
		rq.only = nil
	}
	return exact
}

// name writes down which archive of a group is the newest. When it cannot, builds
// with another lockfile find the one before.
func (rq *request) name(to place, k, exact string) {
	ctx, cancel := context.WithTimeout(rq.r.Context(), SetBackendTimeout.Get(rq.s.o.Config, config.Instance))
	defer cancel()
	st := rq.cl.BlobPut(ctx)
	if st.Send(&buildcachev1.BlobPutRequest{Part: &buildcachev1.BlobPutRequest_Header{Header: &buildcachev1.BlobPutHeader{Key: rq.key(to, k), Size: int64(len(exact))}}}) == nil {
		_ = st.Send(&buildcachev1.BlobPutRequest{Part: &buildcachev1.BlobPutRequest_Chunk{Chunk: []byte(exact)}})
	}
	if _, err := st.CloseAndReceive(); err != nil {
		rq.s.o.Log.Debug("the newest cache folder could not be named", "tool", rq.tool.ID, "err", err)
	}
}

// ---- Gradle (<url>/<key>), Maven (<url>/<path>), ccache (<url>/<key> in its layout) ----

func servePlain(deletes bool) func(rq *request) {
	return func(rq *request) {
		switch rq.r.Method {
		case http.MethodGet, http.MethodHead:
			rq.serveBlob(rq.rest, nil)
		case http.MethodPut:
			if _, ok := rq.putBlob(rq.rest, "", nil); ok {
				rq.w.WriteHeader(http.StatusCreated)
			}
		case http.MethodDelete:
			if deletes {
				rq.deleteBlob(rq.rest)
				return
			}
			rq.method(http.MethodGet, http.MethodHead, http.MethodPut)
		default:
			if deletes {
				rq.method(http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete)
			} else {
				rq.method(http.MethodGet, http.MethodHead, http.MethodPut)
			}
		}
	}
}

// ---- sccache over WebDAV (OpenDAL): GET, HEAD, PUT, DELETE, and the
// PROPFIND and MKCOL it sends before writes. Directories are not stored:
// every collection exists. ----

func serveWebDAV(rq *request) {
	key := strings.TrimSuffix(rq.rest, "/")
	dir := rq.rest == "" || strings.HasSuffix(rq.rest, "/")
	switch rq.r.Method {
	case "MKCOL":
		rq.w.WriteHeader(http.StatusCreated)
	case "PROPFIND":
		if dir {
			propfind(rq, 0, true)
			return
		}
		info, err := rq.stat(key)
		if err != nil || info == nil {
			rq.fail(http.StatusNotFound, "not_found", "Not in the cache.", "")
			return
		}
		propfind(rq, info.Size, false)
	case http.MethodGet, http.MethodHead:
		rq.serveBlob(key, nil)
	case http.MethodPut:
		if _, ok := rq.putBlob(key, "", nil); ok {
			rq.w.WriteHeader(http.StatusCreated)
		}
	case http.MethodDelete:
		if dir {
			rq.w.WriteHeader(http.StatusNoContent)
			return
		}
		rq.deleteBlob(key)
	default:
		rq.method(http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete, "PROPFIND", "MKCOL")
	}
}

// propfind answers a Depth 0 PROPFIND (RFC 4918) for one resource.
func propfind(rq *request, size uint64, collection bool) {
	kind, length := "", ""
	if collection {
		kind = "<D:collection/>"
	} else {
		length = fmt.Sprintf("<D:getcontentlength>%d</D:getcontentlength>", size)
	}
	rq.w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
	rq.w.WriteHeader(http.StatusMultiStatus)
	_, _ = fmt.Fprintf(rq.w, `<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:"><D:response><D:href>%s</D:href><D:propstat><D:prop><D:resourcetype>%s</D:resourcetype>%s</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`,
		xmlEscape(rq.r.URL.Path), kind, length)
}

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(s)
}

// ---- Go: GET and PUT <url>/<action id>, the output id in OutputHeader (kild cacheprog) ----

// OutputHeader carries a Go cache entry's output id (hex).
const OutputHeader = "X-Kild-Output-Id"

func serveGo(rq *request) {
	rq.merges = false // what was built from the project's code, as its folder
	switch rq.r.Method {
	case http.MethodGet, http.MethodHead:
		rq.serveBlob(rq.rest, func(h http.Header, in *buildcachev1.BlobInfo) { h.Set(OutputHeader, in.Meta["output"]) })
	case http.MethodPut:
		out := strings.ToLower(rq.r.Header.Get(OutputHeader))
		if out == "" || len(out) > 128 || strings.Trim(out, "0123456789abcdef") != "" {
			rq.fail(http.StatusBadRequest, "bad_request", OutputHeader+" must carry the output id in hex.", ResRefused)
			return
		}
		if _, ok := rq.putBlob(rq.rest, "", map[string]string{"output": out}); ok {
			rq.w.WriteHeader(http.StatusCreated)
		}
	default:
		rq.method(http.MethodGet, http.MethodHead, http.MethodPut)
	}
}
