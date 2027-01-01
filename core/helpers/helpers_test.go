package helpers

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

const plat = "linux/amd64"

// payload is the fake binary: incompressible, so the archive is big enough to cut in the middle.
var payload = func() []byte {
	b := make([]byte, 300_000)
	r := rand.New(rand.NewPCG(1, 2))
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}()

type entry struct {
	name string
	body []byte
	typ  byte
}

func tarGz(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		hdr := &tar.Header{Name: e.name, Mode: 0o755, Size: int64(len(e.body)), Typeflag: typ}
		if typ == tar.TypeSymlink {
			hdr.Size, hdr.Linkname = 0, "/etc/passwd"
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if typ == tar.TypeReg {
			if _, err := tw.Write(e.body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// srv serves blob with Range support and counts requests.
type srv struct {
	*httptest.Server
	blob     []byte
	gets     atomic.Int32
	ranges   []string
	mu       sync.Mutex
	override func(w http.ResponseWriter, r *http.Request, n int32) bool // true: handled
}

func newSrv(t *testing.T, blob []byte) *srv {
	s := &srv{blob: blob}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := s.gets.Add(1)
		s.mu.Lock()
		s.ranges = append(s.ranges, r.Header.Get("Range"))
		s.mu.Unlock()
		if s.override != nil && s.override(w, r, n) {
			return
		}
		w.Header().Set("ETag", `"`+sum(s.blob)[:16]+`"`)
		http.ServeContent(w, r, "x.tar.gz", time.Unix(1700000000, 0), bytes.NewReader(s.blob))
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *srv) rangeHeaders() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.ranges...)
}

func manifestFor(url string, blob []byte, archive string, files ...string) *Manifest {
	if len(files) == 0 {
		files = []string{"bin/tool", "bin/toolctl"}
	}
	return &Manifest{Schema: 1, Helpers: []Helper{{Name: "tool", Version: "1.0.0", Platforms: map[string]Artifact{
		plat: {URL: url + "/dl/tool-1.0.0.tar.gz", SHA256: sum(blob), Size: int64(len(blob)), Unpacked: int64(2 * len(payload)), Archive: archive, Files: files},
	}}}}
}

func settings(over map[string]any) *config.Resolver {
	vals := map[string]any{
		"helpers.backoff.initial": 1,
		"helpers.backoff.max":     5,
		"helpers.retries":         3,
		"helpers.timeout.stall":   30_000, // generous: a busy CI runner can pause a local download for over a second
		"helpers.lock.poll":       10,
	}
	for k, v := range over {
		vals[k] = v
	}
	return config.NewResolver(nil, vals)
}

func newMgr(t *testing.T, dir string, man *Manifest, over map[string]any) *Manager {
	t.Helper()
	return New(Options{Config: settings(over), DataDir: dir, Manifest: man, OS: "linux", Arch: "amd64",
		FreeSpace: func(string) (uint64, error) { return 1 << 40, nil }})
}

func goodArchive(t *testing.T) []byte {
	return tarGz(t, entry{name: "README.md", body: []byte("hi")}, entry{name: "./bin/tool", body: payload}, entry{name: "bin/toolctl", body: []byte("ctl")})
}

func mustEnsure(t *testing.T, m *Manager) string {
	t.Helper()
	p, err := m.Ensure(context.Background(), "tool")
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	got, err := os.ReadFile(p)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("binary at %s: wrong content (%v)", p, err)
	}
	return p
}

// wantCode returns a copy (not an error value) so callers may ignore it.
func wantCode(t *testing.T, err error, c Code) Error {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Code != c {
		t.Fatalf("want %s error, got %v", c, err)
	}
	if e.What == "" || e.Why == "" || e.Fix == "" {
		t.Fatalf("error lacks what/why/fix: %+v", e)
	}
	return *e
}

func TestEmbeddedManifest(t *testing.T) {
	m := Embedded()
	for _, name := range []string{"caddy", "buildkit", "victoria-metrics", "victoria-logs"} {
		h, ok := m.Get(name)
		if !ok {
			t.Fatalf("%s missing", name)
		}
		for _, p := range []string{"linux/amd64", "linux/arm64"} {
			if a, ok := h.Platforms[p]; !ok || a.Size == 0 || a.Unpacked == 0 {
				t.Errorf("%s: %s missing or without sizes", name, p)
			}
		}
	}
}

func TestFullDownloadThenCached(t *testing.T) {
	blob := goodArchive(t)
	s := newSrv(t, blob)
	dir := t.TempDir()
	var phases []Phase
	m := newMgr(t, dir, manifestFor(s.URL, blob, TarGz), nil)
	m.opts.Progress = func(p Progress) {
		if len(phases) == 0 || phases[len(phases)-1] != p.Phase {
			phases = append(phases, p.Phase)
		}
	}
	p := mustEnsure(t, m)
	if want := filepath.Join(dir, "helpers", "tool", "1.0.0", "linux-amd64", "tool"); p != want {
		t.Fatalf("path %s, want %s", p, want)
	}
	if b, _ := os.ReadFile(filepath.Join(filepath.Dir(p), "toolctl")); string(b) != "ctl" {
		t.Fatal("second file not extracted")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(p), "README.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("extracted a file nobody asked for")
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(p); fi.Mode()&0o111 == 0 {
			t.Fatalf("not executable: %v", fi.Mode())
		}
	}
	for _, leftover := range []string{".part", ".part.json", "tool.tmp"} {
		if _, err := os.Stat(filepath.Join(filepath.Dir(p), leftover)); err == nil {
			t.Fatalf("%s left behind", leftover)
		}
	}
	if strings.Join(phasesStr(phases), ",") != "download,verify,extract,done" {
		t.Fatalf("phases %v", phases)
	}
	phases = nil
	mustEnsure(t, m)
	if s.gets.Load() != 1 || len(phases) != 1 || phases[0] != PhaseCached {
		t.Fatalf("second Ensure: %d requests, phases %v", s.gets.Load(), phases)
	}
	// Another platform's build sits beside it (kild helpers fetch --arch arm64).
	arm := manifestFor(s.URL, blob, TarGz)
	arm.Helpers[0].Platforms["linux/arm64"] = arm.Helpers[0].Platforms[plat]
	ma := newMgr(t, dir, arm, nil)
	ma.opts.Arch = "arm64"
	if pa := mustEnsure(t, ma); filepath.Base(filepath.Dir(pa)) != "linux-arm64" {
		t.Fatalf("arm64 path %s", pa)
	}
	if s.gets.Load() != 2 {
		t.Fatalf("arm64 should download once more, got %d requests", s.gets.Load())
	}
	// A fresh process re-hashes and still uses the cache.
	mustEnsure(t, newMgr(t, dir, manifestFor(s.URL, blob, TarGz), nil))
	if s.gets.Load() != 2 {
		t.Fatal("cache not used by a new manager")
	}
}

func phasesStr(ps []Phase) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = string(p)
	}
	return out
}

func TestResumeAfterCutConnection(t *testing.T) {
	blob := goodArchive(t)
	s := newSrv(t, blob)
	half := len(blob) / 2
	s.override = func(w http.ResponseWriter, r *http.Request, n int32) bool {
		if n != 1 {
			return false
		}
		w.Header().Set("Content-Length", itoa(len(blob)))
		w.Header().Set("ETag", `"`+sum(blob)[:16]+`"`)
		_, _ = w.Write(blob[:half])
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler) // cut the connection mid-body
	}
	m := newMgr(t, t.TempDir(), manifestFor(s.URL, blob, TarGz), nil)
	mustEnsure(t, m)
	rs := s.rangeHeaders()
	if len(rs) != 2 || rs[1] != "bytes="+itoa(half)+"-" {
		t.Fatalf("second request should resume at %d, got ranges %q", half, rs)
	}
}

// seedPart leaves a partial download as a killed process would.
func seedPart(t *testing.T, dataDir string, man *Manifest, b []byte) {
	t.Helper()
	h := man.Helpers[0]
	a := h.Platforms[plat]
	vd := filepath.Join(dataDir, "helpers", h.Name, h.Version, "linux-amd64")
	if err := os.MkdirAll(vd, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vd, ".part"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	mb, _ := json.Marshal(partMeta{URL: a.URL, SHA256: a.SHA256})
	if err := os.WriteFile(filepath.Join(vd, ".part.json"), mb, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCorruptPartialGetsOneFreshTry(t *testing.T) {
	blob := goodArchive(t)
	s := newSrv(t, blob)
	dir := t.TempDir()
	man := manifestFor(s.URL, blob, TarGz)
	bad := append([]byte{}, blob[:1000]...)
	bad[10] ^= 0xff // e.g. garbage left by a power loss
	seedPart(t, dir, man, bad)
	mustEnsure(t, newMgr(t, dir, man, nil))
	if rs := s.rangeHeaders(); len(rs) != 2 || rs[0] != "bytes=1000-" || rs[1] != "" {
		t.Fatalf("want a resume then a full retry, got %q", rs)
	}
}

func TestStallResumes(t *testing.T) {
	blob := goodArchive(t)
	s := newSrv(t, blob)
	s.override = func(w http.ResponseWriter, r *http.Request, n int32) bool {
		if n != 1 {
			return false
		}
		w.Header().Set("Content-Length", itoa(len(blob)))
		_, _ = w.Write(blob[:5000])
		w.(http.Flusher).Flush()
		<-r.Context().Done() // hang until the client gives up
		return true
	}
	start := time.Now()
	mustEnsure(t, newMgr(t, t.TempDir(), manifestFor(s.URL, blob, TarGz), map[string]any{"helpers.timeout.stall": 1000}))
	if rs := s.rangeHeaders(); len(rs) != 2 || rs[1] != "bytes=5000-" {
		t.Fatalf("want a resume from 5000 after the stall, got %q", rs)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("stall timeout not applied")
	}
}

func TestChecksumMismatch(t *testing.T) {
	blob := goodArchive(t)
	s := newSrv(t, []byte(strings.Repeat("<html>captive portal</html>", 10)))
	man := manifestFor(s.URL, blob, TarGz)
	a := man.Helpers[0].Platforms[plat]
	a.Size = 0 // unknown size, so the body is read to the end
	man.Helpers[0].Platforms[plat] = a
	dir := t.TempDir()
	_, err := newMgr(t, dir, man, nil).Ensure(context.Background(), "tool")
	e := wantCode(t, err, CodeChecksum)
	if !strings.Contains(e.Fix, "sha256sum tool-1.0.0.tar.gz") || !strings.Contains(e.Fix, sum(blob)) {
		t.Fatalf("fix lacks the manual check: %s", e.Fix)
	}
	if _, err := os.Stat(filepath.Join(dir, "helpers", "tool", "1.0.0", "linux-amd64", ".part")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("bad download not removed")
	}
}

func TestConcurrentEnsureDownloadsOnce(t *testing.T) {
	blob := goodArchive(t)
	s := newSrv(t, blob)
	s.override = func(w http.ResponseWriter, r *http.Request, n int32) bool {
		time.Sleep(100 * time.Millisecond) // keep the download in flight while the others arrive
		return false
	}
	dir := t.TempDir()
	man := manifestFor(s.URL, blob, TarGz)
	shared := newMgr(t, dir, man, nil)
	var wg sync.WaitGroup
	errs := make(chan error, 10)
	for i := range 10 {
		m := shared
		if i%2 == 1 {
			m = newMgr(t, dir, man, nil) // another "process": only the lock file stops it
		}
		wg.Go(func() {
			_, err := m.Ensure(context.Background(), "tool")
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if s.gets.Load() != 1 {
		t.Fatalf("want 1 download, got %d", s.gets.Load())
	}
}

func TestCorruptCacheIsRedownloaded(t *testing.T) {
	blob := goodArchive(t)
	s := newSrv(t, blob)
	dir := t.TempDir()
	man := manifestFor(s.URL, blob, TarGz)
	p := mustEnsure(t, newMgr(t, dir, man, nil))
	bad := bytes.Repeat([]byte("X"), len(payload)) // same size: only a hash catches it
	if err := os.WriteFile(p, bad, 0o755); err != nil {
		t.Fatal(err)
	}
	m := newMgr(t, dir, man, nil)
	_, err := m.Verify("tool")
	wantCode(t, err, CodeCorruptCache)
	mustEnsure(t, m)
	if s.gets.Load() != 2 {
		t.Fatalf("want a second download, got %d requests", s.gets.Load())
	}
	if _, err := m.Verify("tool"); err != nil {
		t.Fatal(err)
	}
}

func TestPathTraversalRejected(t *testing.T) {
	for name, blob := range map[string][]byte{
		"dotdot":   tarGz(t, entry{name: "../evil", body: []byte("x")}, entry{name: "bin/tool", body: payload}, entry{name: "bin/toolctl", body: []byte("c")}),
		"absolute": tarGz(t, entry{name: "/etc/evil", body: []byte("x")}, entry{name: "bin/tool", body: payload}, entry{name: "bin/toolctl", body: []byte("c")}),
		"symlink":  tarGz(t, entry{name: "bin/tool", typ: tar.TypeSymlink}, entry{name: "bin/toolctl", body: []byte("c")}),
	} {
		t.Run(name, func(t *testing.T) {
			s := newSrv(t, blob)
			dir := t.TempDir()
			_, err := newMgr(t, dir, manifestFor(s.URL, blob, TarGz), nil).Ensure(context.Background(), "tool")
			wantCode(t, err, CodeBadArchive)
			if _, err := os.Stat(filepath.Join(dir, "helpers", "tool", "evil")); err == nil {
				t.Fatal("traversal entry written")
			}
		})
	}
}

func TestOverride(t *testing.T) {
	raw := []byte("#!/bin/sh\necho caddy\n")
	s := newSrv(t, raw)
	// The real manifest, overridden to a raw binary for a platform it lacks.
	m := New(Options{Config: settings(map[string]any{
		"helpers.caddy.version": "9.9.9-custom",
		"helpers.caddy.url":     s.URL + "/caddy",
		"helpers.caddy.sha256":  "SHA256:" + strings.ToUpper(sum(raw)),
	}), DataDir: t.TempDir(), OS: "windows", Arch: "amd64", FreeSpace: func(string) (uint64, error) { return 1 << 40, nil }})
	p, err := m.Ensure(context.Background(), "caddy")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(p) != "caddy" || filepath.Base(filepath.Dir(filepath.Dir(p))) != "9.9.9-custom" {
		t.Fatalf("path %s", p)
	}
	m2 := New(Options{Config: settings(map[string]any{"helpers.caddy.url": s.URL + "/caddy"}), DataDir: t.TempDir()})
	_, err = m2.Ensure(context.Background(), "caddy")
	if e := wantCode(t, err, CodeBadOverride); !strings.Contains(e.Why, "helpers.caddy.sha256 and helpers.caddy.version not set") {
		t.Fatal(e.Why)
	}
	m3 := New(Options{Config: settings(map[string]any{"helpers.caddy.url": s.URL, "helpers.caddy.version": "../x", "helpers.caddy.sha256": sum(raw)}), DataDir: t.TempDir()})
	_, err = m3.Ensure(context.Background(), "caddy")
	wantCode(t, err, CodeBadOverride)
}

func TestListAndPrune(t *testing.T) {
	blob := goodArchive(t)
	s := newSrv(t, blob)
	dir := t.TempDir()
	m := newMgr(t, dir, manifestFor(s.URL, blob, TarGz), nil)
	if st := m.List(); len(st) != 1 || st[0].Cached || st[0].Size != int64(len(blob)) {
		t.Fatalf("%+v", st)
	}
	mustEnsure(t, m)
	if st := m.List(); !st[0].Cached || st[0].Size != int64(len(payload)+3) {
		t.Fatalf("%+v", st)
	}
	old := filepath.Join(dir, "helpers", "tool", "0.9.0")
	gone := filepath.Join(dir, "helpers", "retired")
	for _, d := range []string{old, gone} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(d, "bin"), []byte("12345"), 0o644)
	}
	pr, err := m.Prune(true)
	if err != nil || len(pr) != 2 || pr[0].Size != 5 {
		t.Fatalf("dry run: %+v %v", pr, err)
	}
	if _, err := m.Prune(false); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{old, gone} {
		if _, err := os.Stat(d); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s not pruned", d)
		}
	}
	mustEnsure(t, m) // the current version survived
	if s.gets.Load() != 1 {
		t.Fatal("prune removed the current version")
	}
}

// A component keeps the version its settings name after a newer one is pinned: prune leaves a program that runs.
func TestPruneSparesRunning(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if runtime.GOOS != "linux" || err != nil {
		t.Skip("needs Linux, where a running program cannot be opened for writing, and sleep")
	}
	prog, err := os.ReadFile(sleep)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	blob := goodArchive(t)
	m := newMgr(t, dir, manifestFor("http://127.0.0.1:1", blob, TarGz), nil)
	runs := filepath.Join(dir, "helpers", "tool", "0.9.0", "linux-amd64", "sleep")
	if err := os.MkdirAll(filepath.Dir(runs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runs, prog, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(runs, "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop := func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }
	if f, err := os.OpenFile(runs, os.O_RDWR, 0); err == nil {
		_ = f.Close()
		stop()
		t.Skip("nothing guards a running program here: Linux 6.11 does not, nor does one that QEMU runs")
	}
	if pr, err := m.Prune(false); err != nil || len(pr) != 0 {
		t.Errorf("pruned %+v, %v", pr, err)
	}
	stop()
	if pr, err := m.Prune(false); err != nil || len(pr) != 1 {
		t.Errorf("after it ended: pruned %+v, %v", pr, err)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }
