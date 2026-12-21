package static

import (
	"cmp"
	"container/list"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/static/rules"
)

// SiteHeader names the site a request is for, as "<environment id>/<resource
// id>". Routers set it on static sites' routes, replacing whatever a client
// sent (as X-Kild-Function, D126).
const SiteHeader = "X-Kild-Site"

// Control paths of kild static-serve, answered only without SiteHeader.
const (
	HealthPath = "/.kild-static/health"
	StopPath   = "/.kild-static/stop"
	TokenHdr   = "X-Kild-Static-Token"
)

// Health is what the health path answers.
type Health struct {
	Service   string `json:"service"` // "kild-static-serve"
	Version   string `json:"version"`
	Root      string `json:"root"`
	Addr      string `json:"addr"`
	Manifests int    `json:"manifests"` // the cache size it was started with
	PID       int    `json:"pid"`
}

// Server serves static sites from a Store: the pointer is read once per
// request, so the whole request sees one manifest (blobs never change).
type Server struct {
	Store  *Store
	Log    *slog.Logger
	Health Health
	Token  string // the stop token; empty: no remote stop
	Stop   func() // called on an authorised stop
	cache  *manifestCache
	initMu sync.Once
	counts counters
}

// NewServer is a server over st with a manifest cache of size n.
func NewServer(st *Store, n int, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	sv := &Server{Store: st, Log: log, cache: newManifestCache(n)}
	sv.counts.init() // its boot id and start time
	return sv
}

func (sv *Server) init() {
	sv.initMu.Do(func() {
		if sv.cache == nil {
			sv.cache = newManifestCache(256)
		}
	})
}

// Manifest reads manifest h (cached).
func (sv *Server) Manifest(h string) (*Manifest, error) {
	sv.init()
	if m := sv.cache.get(h); m != nil {
		return m, nil
	}
	var m Manifest
	if err := sv.Store.ReadJSON(h, &m); err != nil {
		return nil, err
	}
	rules.Compile(m.Redirects) // before the manifest is shared between requests
	rules.CompileHeaders(m.Headers)
	sv.cache.put(h, &m)
	return &m, nil
}

func (sv *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	site := r.Header.Get(SiteHeader)
	if site == "" {
		sv.control(w, r)
		return
	}
	env, rest, ok := strings.Cut(site, "/")
	res, dep, preview := strings.Cut(rest, "@") // "<env>/<res>@<deployment>": a deployment's preview (D308)
	if !ok {
		plain(w, r, http.StatusBadRequest, "Bad site header", "The router sent a site name Kild cannot read ("+site+").")
		return
	}
	var mh string
	if preview {
		w.Header().Set("X-Robots-Tag", "noindex") // a preview is never the address to index (Netlify, Vercel, Cloudflare Pages do the same)
		k, err := sv.Store.Preview(env, res, dep)
		if errors.Is(err, fs.ErrNotExist) {
			plain(w, r, http.StatusNotFound, "Preview not found", "This deployment's files are no longer kept (static.deployments.keep), so it has no preview. Open a newer deployment's preview from the site's Deployments tab.")
			return
		}
		if err != nil {
			sv.Log.Error("static: read previews", "site", site, "err", err)
			w.Header().Set("Retry-After", "1")
			plain(w, r, http.StatusServiceUnavailable, "Preview unavailable", "Kild cannot read this site's deployments ("+err.Error()+"). Try again; if it keeps happening, check the disk under the data directory's static folder.")
			return
		}
		mh = k.Manifest
	} else {
		ptr, err := sv.Store.Live(env, res)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			sv.Log.Error("static: read live pointer", "site", site, "err", err)
			w.Header().Set("Retry-After", "1")
			plain(w, r, http.StatusServiceUnavailable, "Site unavailable", "Kild cannot read which version of this site is live ("+err.Error()+"). Try again; if it keeps happening, redeploy the site.")
			return
		}
		if err != nil {
			plain(w, r, http.StatusNotFound, "Nothing deployed yet", "This static site has no live deployment. Deploy one: kild up --static ./dist, or connect a repository.")
			return
		}
		mh = ptr.Manifest
	}
	// Counted only once the site (or the preview's deployment) is known to exist, so stray
	// requests make no counters; previews apart (D310). The key is a slice of the header: no allocation.
	sw := statusPool.Get().(*statusWriter)
	sw.ResponseWriter, sw.status = w, 0
	defer func(c *siteCount) {
		c.add(cmp.Or(sw.status, http.StatusOK), preview)
		sw.ResponseWriter = nil
		statusPool.Put(sw)
	}(sv.counts.site(site[:len(env)+1+len(res)]))
	w = sw
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		plain(w, r, http.StatusMethodNotAllowed, "Method not allowed", "A static site answers GET and HEAD only. To send forms or API calls, add a proxy rule (Settings → Proxy) to a service.")
		return
	}
	p := r.URL.Path
	if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\x00\\") {
		plain(w, r, http.StatusBadRequest, "Bad path", "The address has a character a site path cannot have.")
		return
	}
	if c := cleanURLPath(p); c != p {
		redirect(w, r, c, http.StatusMovedPermanently)
		return
	}
	m, err := sv.Manifest(mh)
	if err != nil {
		sv.Log.Error("static: read manifest", "site", site, "manifest", mh, "err", err)
		plain(w, r, http.StatusServiceUnavailable, "Site files unavailable", "Kild cannot read this site's file list. Redeploy the site; if it keeps happening, check the disk under the data directory's static folder.")
		return
	}
	sv.serveSite(w, r, m, p)
}

// serveSite runs the lookup order (after Netlify): forced redirects, a file
// (with clean URLs), the other redirects, the single-page fallback for page
// navigations, the not-found page.
func (sv *Server) serveSite(w http.ResponseWriter, r *http.Request, m *Manifest, p string) {
	host := strings.ToLower(r.Host)
	if h, _, err := splitHostPort(host); err == nil {
		host = h
	}
	q := r.URL.Query()
	ep := r.URL.EscapedPath() // rules are written URL-encoded
	if rule, to, ok := rules.Match(m.Redirects, host, ep, q, func(x *rules.Redirect) bool { return x.Force }); ok {
		sv.applyRule(w, r, m, host, p, rule, to)
		return
	}
	file, canon := lookup(m, p)
	if canon != "" {
		redirect(w, r, canon, http.StatusMovedPermanently)
		return
	}
	if file != "" {
		sv.serveFile(w, r, m, host, file, http.StatusOK)
		return
	}
	if rule, to, ok := rules.Match(m.Redirects, host, ep, q, func(x *rules.Redirect) bool { return !x.Force }); ok {
		sv.applyRule(w, r, m, host, p, rule, to)
		return
	}
	if m.Site.SPA && navigation(r, p) {
		if _, ok := m.Files["/index.html"]; ok {
			sv.serveFile(w, r, m, host, "/index.html", http.StatusOK)
			return
		}
	}
	sv.notFound(w, r, m, host, p)
}

func (sv *Server) notFound(w http.ResponseWriter, r *http.Request, m *Manifest, host, p string) {
	if nf := m.Site.NotFound; nf != "" {
		if _, ok := m.Files[nf]; ok {
			sv.serveFile(w, r, m, host, nf, http.StatusNotFound)
			return
		}
	}
	plain(w, r, http.StatusNotFound, "Not found", "There is no page at "+p+" on this site.")
}

func (sv *Server) applyRule(w http.ResponseWriter, r *http.Request, m *Manifest, host, p string, rule *rules.Redirect, to string) {
	switch {
	case rule.Status >= 300 && rule.Status < 400:
		redirect(w, r, to, rule.Status)
	case rule.Status == http.StatusOK: // a rewrite: the target's file, the address unchanged
		file := ruleTarget(m, to)
		if file == "" {
			sv.notFound(w, r, m, host, p)
			return
		}
		sv.serveFile(w, r, m, host, file, http.StatusOK)
	default: // 404, 410…: the target's file with that status
		if file := ruleTarget(m, to); file != "" {
			sv.serveFile(w, r, m, host, file, rule.Status)
			return
		}
		plain(w, r, rule.Status, http.StatusText(rule.Status), "")
	}
}

// ruleTarget is the file a rewrite names: the file itself (/index.html, even
// with clean URLs), else what its address serves, following one canonical
// redirect (/docs to /docs/).
func ruleTarget(m *Manifest, to string) string {
	target := to
	if u, err := url.Parse(to); err == nil {
		target = u.Path
	}
	target = cleanURLPath(target)
	if _, ok := m.Files[target]; ok {
		return target
	}
	file, canon := lookup(m, target)
	if file == "" && canon != "" {
		file, _ = lookup(m, canon)
	}
	return file
}

// lookup finds the file for a request path. canon, when set, is the one
// address of that file the request should be redirected to (clean URLs:
// /about.html and /about/ go to /about; a folder gets its trailing slash).
// Each address redirects at most once and never back.
func lookup(m *Manifest, p string) (file, canon string) {
	has := func(x string) bool { _, ok := m.Files[x]; return ok }
	clean := m.Site.CleanURLs
	if strings.HasSuffix(p, "/") {
		if has(p + "index.html") {
			return p + "index.html", ""
		}
		if base := strings.TrimSuffix(p, "/"); clean && base != "" && has(base+".html") {
			return "", base
		}
		return "", ""
	}
	if has(p) {
		if clean && strings.HasSuffix(p, ".html") {
			if path.Base(p) == "index.html" {
				return "", strings.TrimSuffix(p, "index.html")
			}
			if base := strings.TrimSuffix(p, ".html"); !has(base) {
				return "", base
			}
		}
		return p, ""
	}
	if clean && has(p+".html") {
		if path.Base(p) == "index" { // /docs/index is /docs/
			return "", strings.TrimSuffix(p, "index")
		}
		return p + ".html", ""
	}
	if has(p + "/index.html") {
		return "", p + "/"
	}
	return "", ""
}

// cleanURLPath removes . and .. parts and repeated slashes, keeping a trailing slash.
func cleanURLPath(p string) string {
	c := path.Clean(p)
	if strings.HasSuffix(p, "/") && c != "/" {
		c += "/"
	}
	return c
}

// navigation reports a browser asking for a page (not an asset): the
// single-page fallback answers only these, so a missing script is a 404.
func navigation(r *http.Request, p string) bool {
	if ext := path.Ext(path.Base(p)); ext != "" && ext != ".html" && ext != ".htm" {
		return false
	}
	if m := r.Header.Get("Sec-Fetch-Mode"); m != "" {
		return m == "navigate"
	}
	if d := r.Header.Get("Sec-Fetch-Dest"); d != "" {
		return d == "document" || d == "iframe"
	}
	return strings.Contains(r.Header.Get("Accept"), "text/html")
}

func (sv *Server) serveFile(w http.ResponseWriter, r *http.Request, m *Manifest, host, file string, status int) {
	f := m.Files[file]
	hdr := w.Header()
	hdr.Set("Content-Type", f.Type)
	hdr.Set("X-Content-Type-Options", "nosniff")
	if Hashed(file, m.Site.ImmutableDirs) && m.Site.CacheAssetsMs > 0 && status == http.StatusOK {
		hdr.Set("Cache-Control", "public, max-age="+strconv.FormatInt(m.Site.CacheAssetsMs/1000, 10)+", immutable")
	} else {
		hdr.Set("Cache-Control", "public, max-age=0, must-revalidate")
	}
	hash, etag := f.Hash, `"`+f.Hash[:32]+`"`
	if f.Gzip != "" || f.Br != "" {
		hdr.Add("Vary", "Accept-Encoding")
	}
	// A range is served from the file itself, never a compressed copy
	// (byte offsets would point into the compressed bytes).
	if r.Header.Get("Range") == "" {
		switch {
		case f.Br != "" && accepts(r, "br"):
			hash, etag = f.Br, `"`+f.Hash[:32]+`-br"`
			hdr.Set("Content-Encoding", "br")
		case f.Gzip != "" && accepts(r, "gzip"):
			hash, etag = f.Gzip, `"`+f.Hash[:32]+`-gz"`
			hdr.Set("Content-Encoding", "gzip")
		}
	}
	hdr.Set("ETag", etag)
	rules.Apply(m.Headers, host, r.URL.EscapedPath(), hdr)
	blob, err := sv.Store.Open(hash)
	if err != nil {
		sv.Log.Error("static: open file", "path", file, "blob", hash, "err", err)
		hdr.Del("Content-Encoding")
		hdr.Del("ETag")
		plain(w, r, http.StatusServiceUnavailable, "File unavailable", "Kild cannot read "+file+" of this site. Redeploy the site to store its files again.")
		return
	}
	defer func() { _ = blob.Close() }() // read-only
	if status == http.StatusOK {
		http.ServeContent(w, r, "", time.Time{}, blob)
		return
	}
	st, _ := blob.Stat()
	if st != nil {
		hdr.Set("Content-Length", strconv.FormatInt(st.Size(), 10))
	}
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, blob) // the client went away: nothing to do
	}
}

// accepts reports whether Accept-Encoding allows enc (q above 0).
func accepts(r *http.Request, enc string) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		name, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(name), enc) {
			continue
		}
		params = strings.ReplaceAll(params, " ", "")
		if q, ok := strings.CutPrefix(params, "q="); ok {
			v, err := strconv.ParseFloat(q, 64)
			return err == nil && v > 0
		}
		return true
	}
	return false
}

// Hashed reports a file whose name carries a content hash, so it can be
// cached for good: a hex part of 8 or more with a digit (webpack, CRA), a
// base64-like part with digits inside it and mixed case (Rollup, Vite,
// esbuild, Astro), or, under one of dirs, any 8-character or longer part
// after the first.
func Hashed(p string, dirs []string) bool {
	base := path.Base(p)
	if path.Ext(base) == ".html" { // a page keeps its address: never cached for a year
		return false
	}
	name := strings.TrimSuffix(base, path.Ext(base))
	parts := strings.FieldsFunc(name, func(r rune) bool { return r == '.' || r == '-' })
	// Rollup 4 hashes are base64url and may hold a dash (index-B-kqHQzE): also
	// try each dot part after its first dash, whole.
	for _, d := range strings.Split(name, ".") {
		if _, after, ok := strings.Cut(d, "-"); ok && strings.Contains(after, "-") {
			parts = append(parts, after)
		}
	}
	if len(parts) < 2 {
		return false
	}
	inDir := false
	for _, d := range dirs {
		if d = strings.Trim(strings.TrimSpace(d), "/"); d != "" && strings.HasPrefix(p, "/"+d+"/") {
			inDir = true
			break
		}
	}
	for _, s := range parts[1:] {
		if len(s) < 8 {
			continue
		}
		var digit, upper, lower, hex, other, letterAfterDigit bool
		hex = true
		for _, c := range s {
			switch {
			case c >= '0' && c <= '9':
				digit = true
			case c >= 'a' && c <= 'z':
				lower = true
				letterAfterDigit = letterAfterDigit || digit
				if c > 'f' {
					hex = false
				}
			case c >= 'A' && c <= 'Z':
				upper, hex = true, false
				letterAfterDigit = letterAfterDigit || digit
			case c == '_' || c == '-':
				hex = false
			default:
				other, hex = true, false
			}
		}
		switch {
		case other:
		case hex && digit:
			return true
		case digit && upper && lower && letterAfterDigit && len(s) <= 16:
			return true
		case inDir:
			return true
		}
	}
	return false
}

func redirect(w http.ResponseWriter, r *http.Request, to string, status int) {
	if r.URL.RawQuery != "" && !strings.Contains(to, "?") && !strings.Contains(to, "://") {
		to += "?" + r.URL.RawQuery
	}
	w.Header().Set("Location", to)
	w.Header().Set("Cache-Control", "public, max-age=0, must-revalidate")
	w.WriteHeader(status)
}

func plain(w http.ResponseWriter, r *http.Request, status int, title, detail string) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>%d %s</title>`+
		`<body style="font:15px/1.5 system-ui,sans-serif;max-width:32rem;margin:20vh auto;padding:0 1rem;color:#333"><h1 style="font-size:1.2rem">%s</h1><p>%s</p>`,
		status, htmlEsc(title), htmlEsc(title), htmlEsc(detail))
}

func htmlEsc(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(s)
}

func splitHostPort(h string) (string, string, error) {
	if i := strings.LastIndex(h, ":"); i >= 0 && !strings.HasSuffix(h, "]") {
		return h[:i], h[i+1:], nil
	}
	return h, "", errors.New("no port")
}

// control answers the health and stop paths (requests without SiteHeader).
func (sv *Server) control(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == HealthPath && r.Method == http.MethodGet:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(sv.Health) // the prober went away: nothing to do
	case r.URL.Path == StatsPath && r.Method == http.MethodGet:
		if sv.Token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get(TokenHdr)), []byte(sv.Token)) != 1 {
			plain(w, r, http.StatusForbidden, "Forbidden", "Only the Kild server that started this process may read its counts.")
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = sv.counts.write(w) // the core went away: it reads again
	case r.URL.Path == StopPath && r.Method == http.MethodPost:
		if sv.Token == "" || sv.Stop == nil || subtle.ConstantTimeCompare([]byte(r.Header.Get(TokenHdr)), []byte(sv.Token)) != 1 {
			plain(w, r, http.StatusForbidden, "Forbidden", "Only the Kild server that started this process may stop it.")
			return
		}
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusAccepted)
		_ = http.NewResponseController(w).Flush() // the answer is out before a Stop that closes connections at once
		go sv.Stop()
	default:
		plain(w, r, http.StatusNotFound, "No site", "This is kild static-serve. Requests reach a site through the router, which names it.")
	}
}

// ---- manifest cache ----

type manifestCache struct {
	mu    sync.Mutex
	n     int
	ll    *list.List
	items map[string]*list.Element
}

type cacheItem struct {
	key string
	m   *Manifest
}

func newManifestCache(n int) *manifestCache {
	return &manifestCache{n: max(n, 1), ll: list.New(), items: map[string]*list.Element{}}
}

func (c *manifestCache) get(k string) *Manifest {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.items[k]; ok {
		c.ll.MoveToFront(e)
		return e.Value.(*cacheItem).m
	}
	return nil
}

func (c *manifestCache) put(k string, m *Manifest) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.items[k]; ok {
		c.ll.MoveToFront(e)
		return
	}
	c.items[k] = c.ll.PushFront(&cacheItem{k, m})
	for c.ll.Len() > c.n {
		e := c.ll.Back()
		c.ll.Remove(e)
		delete(c.items, e.Value.(*cacheItem).key)
	}
}

// ReadToken reads (or makes) the stop token kild static-serve and the core share.
func (s *Store) ReadToken() (string, error) {
	p := s.Root + string(os.PathSeparator) + "serve.token"
	if b, err := os.ReadFile(p); err == nil && len(strings.TrimSpace(string(b))) >= 32 {
		return strings.TrimSpace(string(b)), nil
	}
	tok := NewUploadID()[4:] + NewUploadID()[4:]
	if err := os.MkdirAll(s.Root, 0o750); err != nil {
		return "", err
	}
	return tok, writeAtomic(p, []byte(tok))
}
