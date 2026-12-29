package static

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// ---- helpers ----

func newStore(t *testing.T) *Store {
	t.Helper()
	return &Store{Root: t.TempDir()}
}

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// putFile stores content and returns its entry.
func putFile(t *testing.T, st *Store, p, content string) Entry {
	t.Helper()
	h, n, err := st.Put(strings.NewReader(content), "", 0)
	if err != nil {
		t.Fatalf("put %s: %v", p, err)
	}
	return Entry{Path: p, Hash: h, Size: n}
}

// build stores files, makes their file set and manifest, and returns both hashes.
func build(t *testing.T, st *Store, files map[string]string, site Site, o FileSetOptions) (fsHash, mHash string) {
	t.Helper()
	var entries []Entry
	for p, c := range files {
		entries = append(entries, putFile(t, st, p, c))
	}
	set, err := st.NewFileSet(entries, o)
	if err != nil {
		t.Fatalf("file set: %v", err)
	}
	if fsHash, err = st.PutJSON(set); err != nil {
		t.Fatal(err)
	}
	if _, mHash, err = st.NewManifest(fsHash, site, RuleLimits{}, time.Now()); err != nil {
		t.Fatalf("manifest: %v", err)
	}
	return fsHash, mHash
}

// goLive makes a deployment live and remembers it.
func goLive(t *testing.T, st *Store, env, res, dep, fsHash, mHash string) {
	t.Helper()
	if err := st.SetLive(env, res, Pointer{Manifest: mHash, Deployment: dep, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := st.Remember(env, res, Kept{Deployment: dep, FileSet: fsHash, Manifest: mHash, At: time.Now()}, 0); err != nil {
		t.Fatal(err)
	}
}

func countBlobs(t *testing.T, st *Store) int {
	t.Helper()
	n := 0
	err := filepath.WalkDir(filepath.Join(st.Root, "blobs"), func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !d.IsDir() {
			n++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func newResolver() *config.Resolver { return config.NewResolver(config.NewMemStore(), nil) }

func setInstance(t *testing.T, cfg *config.Resolver, key string, v any) {
	t.Helper()
	if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, ""); err != nil {
		t.Fatalf("set %s: %v", key, err)
	}
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// ---- tests ----

func TestConcurrentBlobPut(t *testing.T) {
	st := newStore(t)
	content := strings.Repeat("the same file\n", 4096)
	want := hashOf(content)

	const n = 32
	var wg sync.WaitGroup
	errs := make([]error, n)
	hashes := make([]string, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hashes[i], _, errs[i] = st.Put(strings.NewReader(content), want, 0)
		}()
	}
	wg.Wait()
	for i := range n {
		if errs[i] != nil || hashes[i] != want {
			t.Fatalf("put %d: %q %v", i, hashes[i], errs[i])
		}
	}
	if got := countBlobs(t, st); got != 1 {
		t.Fatalf("%d blob files, want 1", got)
	}
	raw, err := os.ReadFile(st.BlobPath(want))
	if err != nil || string(raw) != content {
		t.Fatalf("blob content wrong (%d bytes, %v)", len(raw), err)
	}
	if tmps, _ := os.ReadDir(filepath.Join(st.Root, "tmp")); len(tmps) != 0 {
		t.Fatalf("temporary files left: %v", tmps)
	}

	// A wrong hash stores nothing.
	other := hashOf("something else")
	if _, _, err := st.Put(strings.NewReader("not that"), other, 0); !errors.Is(err, ErrMismatch) {
		t.Fatalf("wrong hash: %v, want ErrMismatch", err)
	}
	if st.Has(other) || st.Has(hashOf("not that")) || countBlobs(t, st) != 1 {
		t.Fatal("a mismatched put left a blob")
	}
	if tmps, _ := os.ReadDir(filepath.Join(st.Root, "tmp")); len(tmps) != 0 {
		t.Fatalf("a mismatched put left temporary files: %v", tmps)
	}
	if _, _, err := st.Put(strings.NewReader("x"), "XYZ", 0); !errors.Is(err, ErrBadHash) {
		t.Fatalf("bad hash: %v", err)
	}
	if _, _, err := st.Put(strings.NewReader("too long"), "", 3); !errors.Is(err, ErrTooLarge) || st.Has(hashOf("too long")) {
		t.Fatalf("over max: %v", err)
	}
}

func TestPathSafety(t *testing.T) {
	ok := map[string]string{
		"index.html":         "/index.html",
		"/a/b.html":          "/a/b.html",
		"assets/app.3f2a.js": "/assets/app.3f2a.js",
		"/café/ü.html":       "/café/ü.html",
		"/.well-known/x":     "/.well-known/x",
	}
	for in, want := range ok {
		if got, err := CleanPath(in); err != nil || got != want {
			t.Errorf("CleanPath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	bad := map[string]string{
		"":                                   "empty",
		"/":                                  "empty",
		"../etc/passwd":                      ". or ..",
		"/a/../b":                            ". or ..",
		"/a/./b":                             ". or ..",
		"/a//b":                              "empty part",
		"/a/":                                "empty part",
		"/a\x00b":                            "NUL",
		"/a\x01b":                            "control",
		"/a\x7fb":                            "control",
		"/a\nb":                              "control",
		`a\b.html`:                           "backslash",
		"/" + strings.Repeat("a", 1100):      "1024",
		"/" + strings.Repeat("a", 256) + "x": "255",
		"/bad\xffutf8":                       "UTF-8",
	}
	for in, why := range bad {
		if _, err := CleanPath(in); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("CleanPath(%q) = %v; want an error about %q", in, err, why)
		}
	}

	h := hashOf("x")
	err := CheckEntries([]Entry{{Path: "/A.html", Hash: h}, {Path: "/a.html", Hash: h}}, Limits{})
	if err == nil || !strings.Contains(err.Error(), "/A.html and /a.html differ only in letter case") {
		t.Fatalf("case clash: %v", err)
	}
	err = CheckEntries([]Entry{{Path: "../x", Hash: h}, {Path: "/ok", Hash: "nothex"}, {Path: "/neg", Hash: h, Size: -1}}, Limits{})
	if err == nil || !strings.Contains(err.Error(), ". or ..") || !strings.Contains(err.Error(), "not a lower-case hex SHA-256") || !strings.Contains(err.Error(), "negative") {
		t.Fatalf("every problem reported: %v", err)
	}
	entries := []Entry{{Path: "a/b.html", Hash: h}}
	if err := CheckEntries(entries, Limits{}); err != nil || entries[0].Path != "/a/b.html" {
		t.Fatalf("clean entry: %v %q", err, entries[0].Path)
	}

	// The server refuses traversal: it never reads outside the manifest, and
	// a path with .. is redirected to its clean form inside the site.
	st := newStore(t)
	fsH, mH := build(t, st, map[string]string{"/index.html": "home", "/x/a.html": "a"}, Site{}, FileSetOptions{})
	goLive(t, st, "env1", "web", "d1", fsH, mH)
	sv := NewServer(st, 4, discardLog())
	for _, c := range []struct {
		target string
		status int
		loc    string
	}{
		{"/x/../../../etc/passwd", 301, "/etc/passwd"},
		{"/x/%2e%2e/%2e%2e/etc/passwd", 301, "/etc/passwd"},
		{"//evil.example/x", 301, "/evil.example/x"},
		{"/etc/passwd", 404, ""},
	} {
		w := do(sv, "GET", "env1/web", c.target)
		if w.Code != c.status || w.Header().Get("Location") != c.loc {
			t.Errorf("%s: %d %q, want %d %q", c.target, w.Code, w.Header().Get("Location"), c.status, c.loc)
		}
	}
	for _, p := range []string{"/a\\..\\..\\x", "/a\x00b"} {
		r := request("GET", "env1/web", "/")
		r.URL.Path = p
		w := serve(sv, r)
		if w.Code != 400 {
			t.Errorf("%q: %d, want 400", p, w.Code)
		}
	}
	// A file set leaves bad paths out with a warning instead of failing.
	set, err := st.NewFileSet([]Entry{putFile(t, st, "/ok.html", "ok"), {Path: "../up", Hash: h, Size: 1}}, FileSetOptions{})
	if err != nil || len(set.Files) != 1 || len(set.Warnings) != 1 || !strings.Contains(set.Warnings[0].Text, ". or ..") {
		t.Fatalf("file set: %v %+v", err, set)
	}
}

func TestWindowsPaths(t *testing.T) {
	if got := SlashPath(`assets\js\app.3f2a.js`); got != "assets/js/app.3f2a.js" {
		t.Fatalf("SlashPath = %q", got)
	}
	if got, err := CleanPath(SlashPath(`assets\app.js`)); err != nil || got != "/assets/app.js" {
		t.Fatalf("clean after SlashPath: %q %v", got, err)
	}
	_, err := CleanPath(`assets\app.js`)
	if err == nil || !strings.Contains(err.Error(), "backslash") || !strings.Contains(err.Error(), "forward slashes") {
		t.Fatalf("backslash error: %v", err)
	}
}

func TestEmptyOutput(t *testing.T) {
	st := newStore(t)
	var le *LimitError
	if _, err := st.NewFileSet(nil, FileSetOptions{}); !errors.As(err, &le) || !strings.Contains(le.What, "no files") {
		t.Fatalf("no entries: %v", err)
	}
	only := []Entry{putFile(t, st, "/.env", "SECRET=1"), putFile(t, st, "/.git/config", "x")}
	if _, err := st.NewFileSet(only, FileSetOptions{Dotfiles: "well-known"}); !errors.As(err, &le) || !strings.Contains(le.What, "every file was left out") {
		t.Fatalf("only dot files: %v", err)
	}
	svc := &Service{Blobs: st, Config: newResolver(), Now: time.Now}
	if _, _, err := svc.Commit(&Upload{ID: NewUploadID()}, ""); !errors.As(err, &le) {
		t.Fatalf("empty upload committed: %v", err)
	}
	// A build whose output folder is missing or empty fails in the build, naming the setting.
	df := Dockerfile(Config{BuildCommand: "npm run build", OutputDirectory: "dist"}, "node:22")
	if !strings.Contains(df, `test -d "dist"`) || !strings.Contains(df, "missing or empty after the build") || !strings.Contains(df, "Output directory") {
		t.Fatalf("Dockerfile has no output check:\n%s", df)
	}
}

func TestLimits(t *testing.T) {
	cfg := newResolver()
	if got := LimitsOf(cfg, config.Instance); got != (Limits{Files: 20000, FileBytes: 25 << 20, SiteBytes: 1 << 30}) {
		t.Fatalf("defaults: %+v", got)
	}
	setInstance(t, cfg, "static.files.max", 2)
	setInstance(t, cfg, "static.file.max_bytes", 100)
	setInstance(t, cfg, "static.site.max_bytes", 150)
	if err := cfg.Set(config.Ref{Scope: config.ScopeProject, ID: "prj_1"}, "static.files.max", 5, ""); err != nil {
		t.Fatal(err)
	}
	lim := LimitsOf(cfg, config.Instance)
	if lim != (Limits{Files: 2, FileBytes: 100, SiteBytes: 150}) {
		t.Fatalf("instance: %+v", lim)
	}
	if got := LimitsOf(cfg, chain("prj_1")).Files; got != 5 {
		t.Fatalf("project override: %d", got)
	}

	h := hashOf("x")
	for _, c := range []struct {
		name    string
		entries []Entry
		want    []string
	}{
		{"files", []Entry{{Path: "/a", Hash: h, Size: 1}, {Path: "/b", Hash: h, Size: 1}, {Path: "/c", Hash: h, Size: 1}}, []string{"3 files", "limit of 2", "static.files.max"}},
		{"file bytes", []Entry{{Path: "/big.bin", Hash: h, Size: 101}}, []string{"/big.bin", "101 B", "static.file.max_bytes"}},
		{"site bytes", []Entry{{Path: "/a", Hash: h, Size: 80}, {Path: "/b", Hash: h, Size: 80}}, []string{"160 B", "150 B", "static.site.max_bytes"}},
	} {
		err := CheckEntries(c.entries, lim)
		var le *LimitError
		if !errors.As(err, &le) {
			t.Errorf("%s: %v, want a LimitError", c.name, err)
			continue
		}
		for _, w := range c.want {
			if !strings.Contains(le.What, w) {
				t.Errorf("%s: %q does not say %q", c.name, le.What, w)
			}
		}
	}
	if err := CheckEntries([]Entry{{Path: "/a", Hash: h, Size: 100}, {Path: "/b", Hash: h, Size: 50}}, lim); err != nil {
		t.Fatalf("at the limits: %v", err)
	}
	// The file set refuses the same way.
	st := newStore(t)
	big := putFile(t, st, "/big.txt", strings.Repeat("x", 101))
	var le *LimitError
	if _, err := st.NewFileSet([]Entry{big}, FileSetOptions{Limits: lim}); !errors.As(err, &le) || !strings.Contains(le.What, "static.file.max_bytes") {
		t.Fatalf("file set over the limit: %v", err)
	}
}

func TestUploadInterrupted(t *testing.T) {
	st := newStore(t)
	now := time.Now()
	a, b, c := "aaa", "bbbb", "ccccc"
	u := &Upload{ID: NewUploadID(), Environment: "env1", Resource: "web", CreatedAt: now, ExpiresAt: now.Add(time.Hour),
		Entries: []Entry{{Path: "/a", Hash: hashOf(a), Size: 3}, {Path: "/b", Hash: hashOf(b), Size: 4}, {Path: "/c", Hash: hashOf(c), Size: 5}}}
	if err := st.SaveUpload(u); err != nil {
		t.Fatal(err)
	}
	// The connection drops after one file.
	if _, _, err := st.Put(strings.NewReader(a), hashOf(a), 0); err != nil {
		t.Fatal(err)
	}
	st.Received(u.ID, hashOf(a))
	// Another site stores b; this upload never sent it, so it is still asked for.
	if _, _, err := st.Put(strings.NewReader(b), "", 0); err != nil {
		t.Fatal(err)
	}

	for round := range 2 { // a resumed upload asks again: the marks survive
		got, err := st.GetUpload(u.ID, now)
		if err != nil {
			t.Fatal(err)
		}
		miss, n := st.Missing(got, st.Known("web"))
		if fmt.Sprint(miss) != fmt.Sprint([]string{hashOf(b), hashOf(c)}) || n != 9 {
			t.Fatalf("round %d: missing %v (%d bytes)", round, miss, n)
		}
	}
	// Nothing was committed.
	if _, err := st.Live("env1", "web"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("live after an interrupted upload: %v", err)
	}
	if h, _ := st.History("env1", "web"); len(h) != 0 {
		t.Fatalf("history after an interrupted upload: %v", h)
	}

	// An open upload keeps its blobs through a sweep, even ones past the grace period.
	if _, err := st.Sweep(now.Add(30*time.Minute), time.Minute, keepN(0), nil); err != nil || !st.Has(hashOf(a)) || !st.Has(hashOf(b)) {
		t.Fatalf("an open upload's blob was swept (%v)", err)
	}
	// Expired: gone, and its blobs are swept after the grace period.
	if _, err := st.GetUpload(u.ID, now.Add(2*time.Hour)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expired upload: %v", err)
	}
	uploadJSON := filepath.Join(st.Root, "uploads", u.ID+".json")
	if exists(uploadJSON) {
		t.Fatal("expired upload file left")
	}
	if _, err := st.Sweep(now.Add(48*time.Hour), 24*time.Hour, keepN(0), nil); err != nil {
		t.Fatal(err)
	}
	if st.Has(hashOf(a)) || st.Has(hashOf(b)) {
		t.Fatal("an expired upload's blobs were kept")
	}

	// An upload that expires without being read again is removed by the sweep, marks too.
	u2 := &Upload{ID: NewUploadID(), Environment: "env1", Resource: "web", CreatedAt: now, ExpiresAt: now.Add(time.Hour), Entries: u.Entries}
	if err := st.SaveUpload(u2); err != nil {
		t.Fatal(err)
	}
	st.Received(u2.ID, hashOf(c))
	if _, err := st.Sweep(now.Add(2*time.Hour), 24*time.Hour, keepN(0), nil); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(st.Root, "uploads", u2.ID+".json")) || exists(filepath.Join(st.Root, "uploads", u2.ID+".d")) {
		t.Fatal("the sweep left an expired upload or its marks")
	}

	t.Run("marks of an upload GetUpload expired", func(t *testing.T) {
		if exists(filepath.Join(st.Root, "uploads", u.ID+".d")) {
			t.Fatal("received marks of an expired upload are never removed")
		}
	})
}

func TestCommitVerifiesBlobs(t *testing.T) {
	st := newStore(t)
	svc := &Service{Blobs: st, Config: newResolver(), Now: time.Now}
	a := putFile(t, st, "/a.txt", "stored")
	b := Entry{Path: "/b.txt", Hash: hashOf("never sent"), Size: 10}
	u := &Upload{ID: NewUploadID(), Entries: []Entry{a, b}}
	_, _, err := svc.Commit(u, "")
	var me *MissingError
	if !errors.As(err, &me) || fmt.Sprint(me.Paths) != "[/b.txt]" || !strings.Contains(err.Error(), "kild up --static") {
		t.Fatalf("commit with a missing blob: %v", err)
	}
	if _, _, err := st.Put(strings.NewReader("never sent"), b.Hash, 0); err != nil {
		t.Fatal(err)
	}
	state, _, err := svc.Commit(u, "")
	if err != nil || !ValidHash(state.FileSet) || state.Files != 2 || state.Origin.Kind != "upload" || state.Origin.Upload != u.ID {
		t.Fatalf("commit: %+v %v", state, err)
	}

	// The manifest checks every blob too; a failed one leaves the live site alone.
	fs0, m0 := build(t, st, map[string]string{"/index.html": "v0"}, Site{}, FileSetOptions{})
	goLive(t, st, "env1", "web", "d0", fs0, m0)
	if err := os.Remove(st.BlobPath(a.Hash)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.NewManifest(state.FileSet, Site{}, RuleLimits{}, time.Now()); !errors.As(err, &me) || fmt.Sprint(me.Paths) != "[/a.txt]" {
		t.Fatalf("manifest with a missing blob: %v", err)
	}
	if _, _, err := st.NewManifest(hashOf("no such file list"), Site{}, RuleLimits{}, time.Now()); !errors.As(err, &me) {
		t.Fatalf("manifest of an unknown file set: %v", err)
	}
	if p, err := st.Live("env1", "web"); err != nil || p.Manifest != m0 {
		t.Fatalf("live changed: %+v %v", p, err)
	}
	// MissingError lists five paths and counts the rest.
	long := (&MissingError{Paths: []string{"/1", "/2", "/3", "/4", "/5", "/6", "/7"}}).Error()
	if !strings.Contains(long, "7 files") || !strings.Contains(long, "and 2 more") || strings.Contains(long, "/6") {
		t.Fatalf("long MissingError: %s", long)
	}
}

func TestRollbackKeptOnly(t *testing.T) {
	cfg := newResolver()
	setInstance(t, cfg, "static.deployments.keep", 3)
	keep := SetKeep.Get(cfg, config.Instance)
	st := newStore(t)
	for i := 1; i <= 5; i++ {
		k := Kept{Deployment: fmt.Sprintf("d%d", i), FileSet: hashOf(fmt.Sprint("fs", i)), Manifest: hashOf(fmt.Sprint("m", i)), At: time.Now()}
		if err := st.Remember("env1", "web", k, keep); err != nil {
			t.Fatal(err)
		}
	}
	ids := func(env string) string {
		list, err := st.History(env, "web")
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, k := range list {
			out = append(out, k.Deployment)
		}
		return strings.Join(out, ",")
	}
	if got := ids("env1"); got != "d3,d4,d5" {
		t.Fatalf("history %s, want d3,d4,d5", got)
	}
	kept := (&Service{Blobs: st}).KeptOf("env1", "web")
	var keys []string
	for k := range kept {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if strings.Join(keys, ",") != "d3,d4,d5" || kept["d4"].Manifest != hashOf("m4") {
		t.Fatalf("KeptOf %v", kept)
	}
	// Going live again with a kept deployment (a rollback) moves it last, once.
	if err := st.Remember("env1", "web", kept["d4"], keep); err != nil {
		t.Fatal(err)
	}
	if got := ids("env1"); got != "d3,d5,d4" {
		t.Fatalf("after rollback %s", got)
	}
	if got := ids("env2"); got != "" {
		t.Fatalf("another environment's history: %s", got)
	}
	if len((&Service{Blobs: st}).KeptOf("env1", "nothing")) != 0 {
		t.Fatal("a site with no history keeps something")
	}
}

func TestSweepGrace(t *testing.T) {
	st := newStore(t)
	now := time.Now()
	o := FileSetOptions{}
	// env1/web: three deployments, two kept (keep 2): G only in the oldest.
	fs1, m1 := build(t, st, map[string]string{"/g.txt": "G only old"}, Site{}, o)
	fs2, m2 := build(t, st, map[string]string{"/a.txt": "A kept"}, Site{}, o)
	fs3, m3 := build(t, st, map[string]string{"/a.txt": "A kept", "/a2.txt": "A2 kept"}, Site{}, o)
	goLive(t, st, "env1", "web", "d1", fs1, m1)
	goLive(t, st, "env1", "web", "d2", fs2, m2)
	goLive(t, st, "env1", "web", "d3", fs3, m3)
	// env1/live: only a pointer.
	_, mb := build(t, st, map[string]string{"/b.txt": "B live"}, Site{}, o)
	if err := st.SetLive("env1", "live", Pointer{Manifest: mb}); err != nil {
		t.Fatal(err)
	}
	// An open upload.
	c := putFile(t, st, "/c.txt", "C uploading")
	if err := st.SaveUpload(&Upload{ID: NewUploadID(), Environment: "env1", Resource: "web", Entries: []Entry{c}, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	// env2/gone: a deleted site.
	fsF, mF := build(t, st, map[string]string{"/f.txt": "F deleted site"}, Site{}, o)
	goLive(t, st, "env2", "gone", "dF", fsF, mF)
	d := putFile(t, st, "/d", "D unreferenced")

	// Every blob is old, then E is written now.
	err := filepath.WalkDir(filepath.Join(st.Root, "blobs"), func(p string, de fs.DirEntry, err error) error {
		if err != nil || de.IsDir() {
			return err
		}
		old := now.Add(-48 * time.Hour)
		return os.Chtimes(p, old, old)
	})
	if err != nil {
		t.Fatal(err)
	}
	e := putFile(t, st, "/e", "E young")

	alive := func(env, res string) bool { return env != "env2" }
	res, err := st.Sweep(now, 24*time.Hour, keepN(2), alive)
	if err != nil {
		t.Fatal(err)
	}
	for name, h := range map[string]string{"A": hashOf("A kept"), "A2": hashOf("A2 kept"), "B": hashOf("B live"), "C": c.Hash, "E": e.Hash,
		"fs2": fs2, "m2": m2, "fs3": fs3, "m3": m3, "mb": mb} {
		if !st.Has(h) {
			t.Errorf("%s was swept", name)
		}
	}
	for name, h := range map[string]string{"G": hashOf("G only old"), "fs1": fs1, "m1": m1, "D": d.Hash, "F": hashOf("F deleted site"), "fsF": fsF, "mF": mF} {
		if st.Has(h) {
			t.Errorf("%s was kept", name)
		}
	}
	if res.SitesRemoved != 1 || res.Removed != 7 || res.FreedBytes == 0 {
		t.Errorf("result %+v", res)
	}
	if exists(filepath.Join(st.Root, "history", "env2", "gone")) || exists(filepath.Join(st.Root, "live", "env2", "gone")) {
		t.Error("a deleted site's history or pointer is left")
	}
	if again, err := st.Sweep(now, 24*time.Hour, keepN(2), alive); err != nil || again.Removed != 0 || again.SitesRemoved != 0 {
		t.Errorf("second sweep %+v %v", again, err)
	}
}

func TestPreviewSharesBlobs(t *testing.T) {
	st := newStore(t)
	o := FileSetOptions{}
	prod := map[string]string{"/index.html": "<h1>home</h1>", "/app.js": "console.log(1)", "/style.css": "body{}"}
	fsP, mP := build(t, st, prod, Site{}, o)
	goLive(t, st, "prod", "web", "d1", fsP, mP)

	// A PR preview in another environment changes one file.
	preview := map[string]string{"/index.html": "<h1>home</h1>", "/app.js": "console.log(2)", "/style.css": "body{}"}
	var entries []Entry
	for p, c := range preview {
		entries = append(entries, Entry{Path: p, Hash: hashOf(c), Size: int64(len(c))})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	known := st.Known("web")
	miss, _ := st.Missing(&Upload{ID: NewUploadID(), Environment: "pr-1", Resource: "web", Entries: entries}, known)
	if fmt.Sprint(miss) != fmt.Sprint([]string{hashOf("console.log(2)")}) {
		t.Fatalf("missing %v, want only the changed file", miss)
	}
	before := countBlobs(t, st)
	putFile(t, st, "/app.js", "console.log(2)")
	if _, err := st.NewFileSet(entries, o); err != nil {
		t.Fatal(err)
	}
	if got := countBlobs(t, st) - before; got != 1 {
		t.Fatalf("the preview added %d blob files, want 1 (the changed file)", got)
	}

	// An unchanged preview sends nothing and stores no new file.
	var same []Entry
	for p, c := range prod {
		same = append(same, Entry{Path: p, Hash: hashOf(c), Size: int64(len(c))})
	}
	if miss, _ := st.Missing(&Upload{ID: NewUploadID(), Environment: "pr-2", Resource: "web", Entries: same}, st.Known("web")); len(miss) != 0 {
		t.Fatalf("unchanged preview misses %v", miss)
	}
	before = countBlobs(t, st)
	if _, err := st.NewFileSet(same, o); err != nil {
		t.Fatal(err)
	}
	if got := countBlobs(t, st) - before; got != 0 {
		t.Fatalf("an unchanged preview added %d blob files", got)
	}
	// Another site does not learn this site's files.
	if len(st.Known("other")) != 0 {
		t.Fatal("Known leaks across sites")
	}
}

func TestNewFileSetVariants(t *testing.T) {
	st := newStore(t)
	js := strings.Repeat("console.log('hello world');\n", 200)
	entries := []Entry{
		putFile(t, st, "/app.js", js),
		putFile(t, st, "/app.js.br", "pretend brotli"),
		putFile(t, st, "/logo.png", "\x89PNG\r\n\x1a\n...."),
		putFile(t, st, "/blob", "<!doctype html><html></html>"),
		putFile(t, st, "/.well-known/security.txt", "Contact: x"),
		putFile(t, st, "/.env", "SECRET=1"),
	}
	set, err := st.NewFileSet(entries, FileSetOptions{Dotfiles: "well-known", CompressMin: 100, CompressTypes: []string{"text/", "application/json"}, Sniff: st.Sniff})
	if err != nil {
		t.Fatal(err)
	}
	app := set.Files["/app.js"]
	if app.Br != hashOf("pretend brotli") || app.Gzip == "" || app.GzipSize >= app.Size || !st.Has(app.Gzip) || app.Type != "text/javascript; charset=utf-8" {
		t.Fatalf("app.js %+v", app)
	}
	if set.Files["/logo.png"].Gzip != "" || set.Files["/logo.png"].Type != "image/png" {
		t.Fatalf("logo %+v", set.Files["/logo.png"])
	}
	if typ := set.Files["/blob"].Type; !strings.HasPrefix(typ, "text/html") {
		t.Fatalf("sniffed type %q", typ)
	}
	if _, ok := set.Files["/.env"]; ok {
		t.Fatal(".env served")
	}
	if _, ok := set.Files["/.well-known/security.txt"]; !ok || len(set.Warnings) != 1 {
		t.Fatalf("dot files: %+v", set.Warnings)
	}
	if !bytes.Contains([]byte(set.Warnings[0].Text), []byte("static.dotfiles")) {
		t.Fatalf("warning does not name the setting: %+v", set.Warnings[0])
	}
}

func keepN(n int) func(env, res string) int { return func(string, string) int { return n } }

type noSites struct{ store.Store }

func (noSites) GetRevision(context.Context, string, int64) (*domain.Revision, error) {
	return nil, store.ErrNotFound
}
func (noSites) GetEnvironment(context.Context, string) (*domain.Environment, error) {
	return nil, store.ErrNotFound
}

// TestSweepNeeds: what the undo of going back in time may start again keeps its
// site and its files, and when nobody knows what that is nothing is removed.
func TestSweepNeeds(t *testing.T) {
	st := newStore(t)
	gone, m := build(t, st, map[string]string{"/a.txt": "a site that is not in the settings"}, Site{}, FileSetOptions{})
	goLive(t, st, "env1", "gone", "d1", gone, m)
	old, _ := build(t, st, map[string]string{"/b.txt": "older than what a site keeps"}, Site{}, FileSetOptions{})
	all := countBlobs(t, st)
	ran := func(id, res, files string) *domain.Deployment {
		r, err := WithState(&domain.Resource{Kind: domain.KindStatic, Name: res}, &State{FileSet: files})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(deploy.Snapshot{Resource: r})
		if err != nil {
			t.Fatal(err)
		}
		return &domain.Deployment{ID: id, EnvironmentID: "env1", ResourceID: res, Snapshot: raw}
	}
	needs, unread := []*domain.Deployment{ran("d1", "gone", gone), ran("d2", "web", old)}, errors.New("the database is locked")
	svc := &Service{Blobs: st, St: noSites{}, Config: newResolver(), Now: func() time.Time { return time.Now().Add(1000 * time.Hour) },
		Needs: func(context.Context) ([]*domain.Deployment, error) { return needs, unread }}
	if _, err := svc.Sweep(context.Background()); !errors.Is(err, unread) || countBlobs(t, st) != all {
		t.Fatalf("%v, and %d of %d files are left", err, countBlobs(t, st), all)
	}
	unread = nil
	if res, err := svc.Sweep(context.Background()); err != nil || res.SitesRemoved != 0 || !st.Has(hashOf("a site that is not in the settings")) || !st.Has(hashOf("older than what a site keeps")) {
		t.Fatalf("%+v %v", res, err)
	}
	if h, err := st.History("env1", "gone"); err != nil || len(h) != 1 {
		t.Fatalf("its history: %v %v", h, err)
	}
	needs = nil
	if res, err := svc.Sweep(context.Background()); err != nil || res.SitesRemoved != 1 || countBlobs(t, st) != 0 {
		t.Fatalf("%+v %v, and %d files are left", res, err, countBlobs(t, st))
	}
}

// What a lower static.deployments.keep deletes is counted before it is saved:
// not the live deployment, one in both lists once, and only files nothing else uses.
func TestLess(t *testing.T) {
	st := newStore(t)
	o := FileSetOptions{}
	for i, files := range []map[string]string{{"/a.txt": "only the first", "/s.txt": "shared"}, {"/b.txt": "only the second"}, {"/s.txt": "shared"}} {
		fs, m := build(t, st, files, Site{}, o)
		dep := fmt.Sprintf("d%d", i+1)
		goLive(t, st, "env1", "web", dep, fs, m)
		if err := st.Stage("env1", "web", Kept{Deployment: dep, FileSet: fs, Manifest: m, At: time.Unix(int64(i+1), 0)}, 9); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	n, size, _ := st.less("env1", "web", 3, 1, st.inUse(now, keepN(1)))
	if n != 2 {
		t.Fatalf("%d deployments go, want 2", n)
	}
	before, err := st.Sweep(now.Add(48*time.Hour), time.Hour, keepN(3), nil)
	if err != nil || before.Removed != 0 {
		t.Fatalf("something went without a change: %+v %v", before, err)
	}
	after, err := st.Sweep(now.Add(48*time.Hour), time.Hour, keepN(1), nil)
	if err != nil || after.FreedBytes != size || size == 0 {
		t.Fatalf("said %d bytes, and %+v went (%v)", size, after, err)
	}
	if n, size, _ := st.less("env1", "web", 1, 3, st.inUse(now, keepN(3))); n != 0 || size != 0 {
		t.Fatalf("a higher number deletes %d, %d bytes", n, size)
	}
}
