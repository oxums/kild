package static

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dustin/go-humanize"

	"github.com/lu2000luk/kild/core/static/rules"
)

// Warning is a problem found in a deployment's files (rules.Warning).
type Warning = rules.Warning

// File is one file of a deployment.
type File struct {
	Hash     string `json:"h"`
	Size     int64  `json:"s"`
	Type     string `json:"t,omitempty"`
	Gzip     string `json:"gz,omitempty"` // a gzip copy: shipped as <path>.gz, or made when the file set was
	GzipSize int64  `json:"gzs,omitempty"`
	Br       string `json:"br,omitempty"` // a brotli copy the site shipped as <path>.br
	BrSize   int64  `json:"brs,omitempty"`
}

// FileSet is a deployment's files by clean path ("/index.html"): what an
// upload or a build produced, before the site's settings.
type FileSet struct {
	V        int             `json:"v"`
	Files    map[string]File `json:"files"`
	Warnings []Warning       `json:"warnings,omitempty"`
}

// Bytes is the file set's size (the files themselves, not their compressed copies).
func (f *FileSet) Bytes() int64 {
	var n int64
	for _, x := range f.Files {
		n += x.Size
	}
	return n
}

// Site is how a site is served: its settings at the time of the deployment.
type Site struct {
	SPA           bool     `json:"spa,omitempty"`
	CleanURLs     bool     `json:"cleanUrls,omitempty"`
	NotFound      string   `json:"notFound,omitempty"` // a path of the site ("/404.html"); empty: Kild's page
	CacheAssetsMs int64    `json:"cacheAssetsMs,omitempty"`
	ImmutableDirs []string `json:"immutableDirs,omitempty"`
	SourceMaps    bool     `json:"sourceMaps,omitempty"` // serve them; default: they are left out
}

// Manifest is what kild static-serve serves for a site: the files (rules
// files left out), the settings and the parsed rules.
type Manifest struct {
	V         int                `json:"v"`
	FileSet   string             `json:"fileSet"`
	Files     map[string]File    `json:"files"`
	Site      Site               `json:"site"`
	Redirects []rules.Redirect   `json:"redirects,omitempty"`
	Headers   []rules.HeaderRule `json:"headers,omitempty"`
	Warnings  []Warning          `json:"warnings,omitempty"`
	CreatedAt time.Time          `json:"createdAt"`
}

// Rules files: read at the root, never served.
const (
	RedirectsFile = "/_redirects"
	HeadersFile   = "/_headers"
)

// Entry is one file an upload or a build offers.
type Entry struct {
	Path string `json:"path" doc:"Slash-separated, relative to the site's root: index.html, assets/app.3f2a.js."`
	Hash string `json:"hash" doc:"The file's SHA-256, lower-case hex."`
	Size int64  `json:"size" minimum:"0"`
}

// SlashPath turns a path the CLI read on Windows (assets\app.js) into the
// site's form (assets/app.js). Paths are always sent in that form; the server
// refuses backslashes (CleanPath).
func SlashPath(p string) string { return strings.ReplaceAll(p, `\`, "/") }

// CleanPath checks one file path of a site and returns it as "/a/b.html".
// Refused: empty paths, "." or ".." parts, NUL and control characters,
// backslashes, invalid UTF-8, and over-long paths or parts.
func CleanPath(p string) (string, error) {
	bad := func(why string) (string, error) {
		return "", fmt.Errorf("the path %q %s", p, why)
	}
	switch {
	case p == "" || p == "/":
		return bad("is empty: name a file")
	case !utf8.ValidString(p):
		return bad("is not valid UTF-8")
	case strings.Contains(p, `\`):
		return bad(`has a backslash: send paths with forward slashes (kild up --static does this on Windows)`)
	case len(p) > 1024:
		return bad("is longer than 1024 bytes")
	}
	for _, r := range p {
		if r == 0 || unicode.IsControl(r) {
			return bad("has a NUL or control character")
		}
	}
	parts := strings.Split(strings.TrimPrefix(p, "/"), "/")
	for _, s := range parts {
		switch {
		case s == "":
			return bad("has an empty part (// or a trailing slash): name each file, not folders")
		case s == "." || s == "..":
			return bad("has a . or .. part: paths stay inside the site")
		case len(s) > 255:
			return bad("has a part longer than 255 bytes")
		}
	}
	return "/" + strings.Join(parts, "/"), nil
}

// dotted reports whether a clean path has a part starting with a dot, and whether it is under /.well-known.
func dotted(p string) (dot, wellKnown bool) {
	for _, s := range strings.Split(p[1:], "/") {
		if strings.HasPrefix(s, ".") {
			dot = true
		}
	}
	return dot, strings.HasPrefix(p, "/.well-known/")
}

// FileSetOptions are the limits and choices a file set is made with.
type FileSetOptions struct {
	Limits        Limits
	Dotfiles      string   // none, well-known, all
	CompressMin   int64    // a gzip copy for text files at least this large
	CompressTypes []string // content type prefixes that get one
	Sniff         func(hash string) []byte
}

// LimitError is a deployment over a limit, with the numbers.
type LimitError struct{ What string }

func (e *LimitError) Error() string { return e.What }

// CheckLimits refuses entries over the limits, before anything is uploaded.
func CheckLimits(entries []Entry, lim Limits) error {
	var total int64
	var biggest Entry
	for _, e := range entries {
		total += e.Size
		if e.Size > biggest.Size {
			biggest = e
		}
	}
	switch {
	case lim.Files > 0 && len(entries) > lim.Files:
		return &LimitError{fmt.Sprintf("the site has %d files, over the limit of %d (static.files.max). Leave out what the site does not serve (source maps, raw media), or raise static.files.max", len(entries), lim.Files)}
	case lim.FileBytes > 0 && biggest.Size > lim.FileBytes:
		return &LimitError{fmt.Sprintf("%s is %s, over the %s limit for one file (static.file.max_bytes). Put large media in a bucket, or raise static.file.max_bytes",
			biggest.Path, humanize.IBytes(uint64(biggest.Size)), humanize.IBytes(uint64(lim.FileBytes)))} //nolint:gosec // sizes are not negative
	case lim.SiteBytes > 0 && total > lim.SiteBytes:
		return &LimitError{fmt.Sprintf("the site's files add up to %s, over the %s limit (static.site.max_bytes). Leave out what the site does not serve, or raise static.site.max_bytes",
			humanize.IBytes(uint64(total)), humanize.IBytes(uint64(lim.SiteBytes)))} //nolint:gosec // sizes are not negative
	}
	return nil
}

// CheckEntries validates an upload's file list: every path clean, every hash
// valid, no two paths equal under case folding (a case-insensitive disk or a
// rule could confuse them), within the limits. All problems are reported.
func CheckEntries(entries []Entry, lim Limits) error {
	var errs []string
	seen := map[string]string{}
	for i, e := range entries {
		p, err := CleanPath(e.Path)
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		entries[i].Path = p
		if !ValidHash(e.Hash) {
			errs = append(errs, fmt.Sprintf("%s: hash %q is not a lower-case hex SHA-256", p, e.Hash))
		}
		if e.Size < 0 {
			errs = append(errs, p+": size is negative")
		}
		k := strings.ToLower(p)
		if o, ok := seen[k]; ok {
			errs = append(errs, fmt.Sprintf("%s and %s differ only in letter case: rename one (on case-insensitive disks and in some browsers they are the same file)", o, p))
		}
		seen[k] = p
		if len(errs) >= 20 {
			errs = append(errs, "and more")
			break
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return CheckLimits(entries, lim)
}

// NewFileSet makes a file set from entries whose blobs are stored: dot files
// filtered by the setting, precompressed .gz and .br files linked to their
// originals, gzip copies made for text files, content types set. Problems
// that leave a file out are warnings; limits are errors.
func (s *Store) NewFileSet(entries []Entry, o FileSetOptions) (*FileSet, error) {
	if len(entries) == 0 {
		return nil, &LimitError{"there are no files to serve"}
	}
	if err := CheckLimits(entries, o.Limits); err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	fsx := &FileSet{V: 1, Files: map[string]File{}}
	seen := map[string]string{}
	for _, e := range entries {
		p, err := CleanPath(e.Path)
		if err != nil {
			fsx.Warnings = append(fsx.Warnings, Warning{File: e.Path, Text: "Left out: " + err.Error() + "."})
			continue
		}
		if !ValidHash(e.Hash) {
			return nil, fmt.Errorf("%s: %w", p, ErrBadHash)
		}
		if dot, wk := dotted(p); dot && (o.Dotfiles == "none" || o.Dotfiles == "well-known" && !wk) {
			fsx.Warnings = append(fsx.Warnings, Warning{File: p, Text: "Left out: a dot file, which static.dotfiles does not serve (set it to all to serve dot files)."})
			continue
		}
		k := strings.ToLower(p)
		if prev, ok := seen[k]; ok {
			fsx.Warnings = append(fsx.Warnings, Warning{File: p, Text: "Left out: it differs from " + prev + " only in letter case. Rename one of them."})
			continue
		}
		seen[k] = p
		fsx.Files[p] = File{Hash: e.Hash, Size: e.Size}
	}
	if len(fsx.Files) == 0 {
		return nil, &LimitError{"every file was left out (see the warnings), so there is nothing to serve"}
	}
	for p, f := range fsx.Files {
		var head []byte
		if ext := path.Ext(p); TypeByExt(ext) == "" && o.Sniff != nil {
			head = o.Sniff(f.Hash)
		}
		f.Type = typeOf(p, head)
		if gz, ok := fsx.Files[p+".gz"]; ok && !strings.HasSuffix(p, ".gz") {
			f.Gzip, f.GzipSize = gz.Hash, gz.Size
		}
		if br, ok := fsx.Files[p+".br"]; ok && !strings.HasSuffix(p, ".br") {
			f.Br, f.BrSize = br.Hash, br.Size
		}
		fsx.Files[p] = f
	}
	for p, f := range fsx.Files {
		if f.Gzip != "" || f.Size < o.CompressMin || f.Size == 0 || !compressible(f.Type, o.CompressTypes) || p == RedirectsFile || p == HeadersFile {
			continue
		}
		h, n, err := s.gzipBlob(f.Hash)
		if err != nil {
			return nil, fmt.Errorf("compressing %s: %w", p, err)
		}
		if h != "" && n < f.Size-f.Size/20 { // keep it only if it saves at least 5%
			f.Gzip, f.GzipSize = h, n
			fsx.Files[p] = f
		}
	}
	return fsx, nil
}

func compressible(typ string, prefixes []string) bool {
	for _, p := range prefixes {
		if p = strings.TrimSpace(p); p != "" && strings.HasPrefix(typ, p) {
			return true
		}
	}
	return false
}

// gzipBlob stores a gzip copy of blob h.
func (s *Store) gzipBlob(h string) (string, int64, error) {
	f, err := s.Open(h)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }() // read-only
	pr, pw := io.Pipe()
	go func() {
		zw, _ := gzip.NewWriterLevel(pw, gzip.BestCompression)
		_, err := io.Copy(zw, f)
		if cerr := zw.Close(); err == nil {
			err = cerr
		}
		_ = pw.CloseWithError(err) // nil err closes normally
	}()
	gh, n, err := s.Put(pr, "", 0)
	_ = pr.Close() // stop the writer if Put failed early
	return gh, n, err
}

// webTypes are the content types of common web files, so a site is served
// the same on every OS (mime.TypeByExtension reads the Windows registry).
var webTypes = map[string]string{
	".html": "text/html; charset=utf-8", ".htm": "text/html; charset=utf-8", ".css": "text/css; charset=utf-8",
	".js": "text/javascript; charset=utf-8", ".mjs": "text/javascript; charset=utf-8", ".cjs": "text/javascript; charset=utf-8",
	".json": "application/json", ".map": "application/json", ".webmanifest": "application/manifest+json",
	".txt": "text/plain; charset=utf-8", ".md": "text/markdown; charset=utf-8", ".csv": "text/csv; charset=utf-8",
	".xml": "application/xml", ".rss": "application/rss+xml", ".atom": "application/atom+xml",
	".svg": "image/svg+xml", ".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif",
	".webp": "image/webp", ".avif": "image/avif", ".ico": "image/x-icon", ".bmp": "image/bmp",
	".woff": "font/woff", ".woff2": "font/woff2", ".ttf": "font/ttf", ".otf": "font/otf", ".eot": "application/vnd.ms-fontobject",
	".wasm": "application/wasm", ".pdf": "application/pdf", ".zip": "application/zip",
	".mp4": "video/mp4", ".webm": "video/webm", ".mp3": "audio/mpeg", ".ogg": "audio/ogg", ".wav": "audio/wav",
	".gz": "application/gzip", ".br": "application/octet-stream",
}

// TypeByExt is the content type of an extension ("" when unknown).
func TypeByExt(ext string) string {
	ext = strings.ToLower(ext)
	if t, ok := webTypes[ext]; ok {
		return t
	}
	return mime.TypeByExtension(ext)
}

func typeOf(p string, head []byte) string {
	if t := TypeByExt(path.Ext(p)); t != "" {
		return t
	}
	if len(head) > 0 {
		return http.DetectContentType(head)
	}
	return "application/octet-stream"
}

// sniff reads the first 512 bytes of blob h.
func (s *Store) sniff(h string) []byte {
	f, err := s.Open(h)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }() // read-only
	b := make([]byte, 512)
	n, _ := io.ReadFull(f, b)
	return b[:n]
}

// Sniff is the default FileSetOptions.Sniff.
func (s *Store) Sniff(h string) []byte { return s.sniff(h) }

// MissingError lists blobs a deployment needs that are not stored.
type MissingError struct {
	Paths []string
}

func (e *MissingError) Error() string {
	ex := e.Paths
	if len(ex) > 5 {
		ex = append(ex[:5:5], fmt.Sprintf("and %d more", len(e.Paths)-5))
	}
	return fmt.Sprintf("%d files of the deployment are not stored (%s): upload them again (kild up --static resumes and sends only those), or redeploy to build them again", len(e.Paths), strings.Join(ex, ", "))
}

// Verify checks that every blob a file set needs is stored.
func (s *Store) Verify(f *FileSet) error {
	var miss []string
	for p, x := range f.Files {
		for _, h := range []string{x.Hash, x.Gzip, x.Br} {
			if h != "" && !s.Has(h) {
				miss = append(miss, p)
				break
			}
		}
	}
	if len(miss) > 0 {
		sort.Strings(miss)
		return &MissingError{Paths: miss}
	}
	return nil
}

// RuleLimits bound a site's rules files.
type RuleLimits struct{ Redirects, Headers int }

// IsSourceMap reports whether a file is the source map of a script or a style sheet, also a packed copy.
func IsSourceMap(p string) bool { return reSourceMap.MatchString(p) }

var reSourceMap = regexp.MustCompile(`(?i)\.(?:[cm]?js|css)\.map(?:\.gz|\.br|\.zst)?$`)

// NewManifest makes the manifest of a file set under a site's settings:
// every blob checked, the rules files parsed (bad lines and loops are
// warnings), the manifest stored. It returns the manifest and its hash.
func (s *Store) NewManifest(fsHash string, site Site, lim RuleLimits, now time.Time) (*Manifest, string, error) {
	var set FileSet
	if err := s.ReadJSON(fsHash, &set); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, "", &MissingError{Paths: []string{"the file list " + fsHash}}
		}
		return nil, "", fmt.Errorf("reading file list %s: %w", fsHash, err)
	}
	if err := s.Verify(&set); err != nil {
		return nil, "", err
	}
	m := &Manifest{V: 1, FileSet: fsHash, Files: make(map[string]File, len(set.Files)), Site: site, Warnings: append([]Warning(nil), set.Warnings...), CreatedAt: now.UTC()}
	maps := 0
	for p, f := range set.Files {
		if p == RedirectsFile || p == HeadersFile {
			continue
		}
		if !site.SourceMaps && IsSourceMap(p) { // the file set keeps them, for errors in browsers (D384)
			maps++
			continue
		}
		m.Files[p] = f
	}
	if maps > 0 {
		m.Warnings = append(m.Warnings, Warning{File: "*.map", Text: fmt.Sprintf("%d source maps are not served: they hold your source code. Kild uses them itself for errors in browsers. To serve them, turn on Settings → Public source maps.", maps)})
	}
	if f, ok := set.Files[RedirectsFile]; ok {
		src, err := s.readSmall(f.Hash, 4<<20)
		if err != nil {
			return nil, "", fmt.Errorf("reading _redirects: %w", err)
		}
		var ws []Warning
		m.Redirects, ws = rules.ParseRedirects(src, lim.Redirects)
		m.Warnings = append(m.Warnings, ws...)
		m.Warnings = append(m.Warnings, rules.Cycles(m.Redirects)...)
	}
	if f, ok := set.Files[HeadersFile]; ok {
		src, err := s.readSmall(f.Hash, 4<<20)
		if err != nil {
			return nil, "", fmt.Errorf("reading _headers: %w", err)
		}
		var ws []Warning
		m.Headers, ws = rules.ParseHeaders(src, lim.Headers)
		m.Warnings = append(m.Warnings, ws...)
	}
	if site.NotFound != "" {
		if _, ok := m.Files[site.NotFound]; !ok {
			m.Warnings = append(m.Warnings, Warning{File: site.NotFound, Text: "The not-found page " + site.NotFound + " is not among the files, so missing pages get Kild's plain 404. Add it to the output, or change Settings → Not-found page."})
		}
	}
	if site.SPA {
		if _, ok := m.Files["/index.html"]; !ok {
			m.Warnings = append(m.Warnings, Warning{File: "/index.html", Text: "Single-page fallback is on, but there is no index.html at the root, so page addresses that are not files get a 404. Add index.html, or turn the fallback off."})
		}
	}
	h, err := s.PutJSON(m)
	return m, h, err
}

func (s *Store) readSmall(h string, max int64) ([]byte, error) {
	f, err := s.Open(h)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }() // read-only
	var b bytes.Buffer
	if _, err := io.Copy(&b, io.LimitReader(f, max+1)); err != nil {
		return nil, err
	}
	if int64(b.Len()) > max {
		return nil, fmt.Errorf("%w: larger than %d bytes", ErrTooLarge, max)
	}
	return b.Bytes(), nil
}
