package helpers

import (
	"archive/tar"
	"archive/zip"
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

func TestResumeAcrossRestart(t *testing.T) {
	blob := goodArchive(t)
	s := newSrv(t, blob)
	dir := t.TempDir()
	man := manifestFor(s.URL, blob, TarGz)
	seedPart(t, dir, man, blob[:1000])
	mustEnsure(t, newMgr(t, dir, man, nil))
	if rs := s.rangeHeaders(); len(rs) != 1 || rs[0] != "bytes=1000-" {
		t.Fatalf("want one ranged request from 1000, got %q", rs)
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

func TestServerWithoutRange(t *testing.T) {
	blob := goodArchive(t)
	s := newSrv(t, blob)
	s.override = func(w http.ResponseWriter, r *http.Request, n int32) bool {
		_, _ = w.Write(blob) // ignores Range: 200 with the whole file
		return true
	}
	dir := t.TempDir()
	man := manifestFor(s.URL, blob, TarGz)
	seedPart(t, dir, man, blob[:1000])
	mustEnsure(t, newMgr(t, dir, man, nil))
	if s.gets.Load() != 1 {
		t.Fatalf("want 1 request, got %d", s.gets.Load())
	}
}

func TestPartialLargerThanExpectedRestarts(t *testing.T) {
	blob := goodArchive(t)
	s := newSrv(t, blob)
	dir := t.TempDir()
	man := manifestFor(s.URL, blob, TarGz)
	seedPart(t, dir, man, append(append([]byte{}, blob...), "junk"...))
	mustEnsure(t, newMgr(t, dir, man, nil))
	if rs := s.rangeHeaders(); len(rs) != 1 || rs[0] != "" {
		t.Fatalf("want one full request, got %q", rs)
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

func TestNotFound(t *testing.T) {
	s := newSrv(t, nil)
	s.override = func(w http.ResponseWriter, r *http.Request, n int32) bool { http.NotFound(w, r); return true }
	_, err := newMgr(t, t.TempDir(), manifestFor(s.URL, goodArchive(t), TarGz), nil).Ensure(context.Background(), "tool")
	wantCode(t, err, CodeNotFound)
	if s.gets.Load() != 1 {
		t.Fatalf("404 must not be retried, got %d requests", s.gets.Load())
	}
}

func TestRateLimitRetryAfter(t *testing.T) {
	blob := goodArchive(t)
	s := newSrv(t, blob)
	s.override = func(w http.ResponseWriter, r *http.Request, n int32) bool {
		if n == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return true
		}
		return false
	}
	start := time.Now()
	mustEnsure(t, newMgr(t, t.TempDir(), manifestFor(s.URL, blob, TarGz), nil))
	if time.Since(start) < 900*time.Millisecond {
		t.Fatal("Retry-After not honoured")
	}

	// Asked to wait longer than helpers.retry_after.max: fail now, say how long.
	s2 := newSrv(t, blob)
	s2.override = func(w http.ResponseWriter, r *http.Request, n int32) bool {
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
		return true
	}
	_, err := newMgr(t, t.TempDir(), manifestFor(s2.URL, blob, TarGz), nil).Ensure(context.Background(), "tool")
	if e := wantCode(t, err, CodeRateLimited); e.RetryAfter != time.Hour || !strings.Contains(e.Why, "1h0m0s") {
		t.Fatalf("RetryAfter %v, why %q", e.RetryAfter, e.Why)
	}
}

func TestServerErrorRetried(t *testing.T) {
	blob := goodArchive(t)
	s := newSrv(t, blob)
	s.override = func(w http.ResponseWriter, r *http.Request, n int32) bool {
		if n <= 2 {
			w.WriteHeader(http.StatusBadGateway)
			return true
		}
		return false
	}
	mustEnsure(t, newMgr(t, t.TempDir(), manifestFor(s.URL, blob, TarGz), nil))
	if s.gets.Load() != 3 {
		t.Fatalf("want 3 requests, got %d", s.gets.Load())
	}
}

func TestOffline(t *testing.T) {
	s := httptest.NewServer(http.NotFoundHandler())
	url := s.URL
	s.Close() // nothing listens there now
	_, err := newMgr(t, t.TempDir(), manifestFor(url, goodArchive(t), TarGz), map[string]any{"helpers.retries": 0}).Ensure(context.Background(), "tool")
	wantCode(t, err, CodeOffline)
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

func TestOversizedEntryRejected(t *testing.T) {
	blob := goodArchive(t)
	s := newSrv(t, blob)
	_, err := newMgr(t, t.TempDir(), manifestFor(s.URL, blob, TarGz), map[string]any{"helpers.extract.max_bytes": 1 << 20}).Ensure(context.Background(), "tool")
	if err != nil {
		t.Fatalf("payload is under 1 MiB: %v", err)
	}
	big := tarGz(t, entry{name: "bin/tool", body: make([]byte, 1<<20+1)}, entry{name: "bin/toolctl", body: []byte("c")})
	s2 := newSrv(t, big)
	_, err = newMgr(t, t.TempDir(), manifestFor(s2.URL, big, TarGz), map[string]any{"helpers.extract.max_bytes": 1 << 20}).Ensure(context.Background(), "tool")
	wantCode(t, err, CodeBadArchive)
}

func TestDiskSpaceChecked(t *testing.T) {
	blob := goodArchive(t)
	s := newSrv(t, blob)
	m := newMgr(t, t.TempDir(), manifestFor(s.URL, blob, TarGz), nil)
	m.opts.FreeSpace = func(string) (uint64, error) { return 4096, nil }
	_, err := m.Ensure(context.Background(), "tool")
	e := wantCode(t, err, CodeDiskFull)
	if !strings.Contains(e.Why, "4.0 KiB free") {
		t.Fatalf("why: %s", e.Why)
	}
	if s.gets.Load() != 0 {
		t.Fatal("downloaded despite no space")
	}
}

func TestUnsupportedPlatform(t *testing.T) {
	m := New(Options{Config: settings(nil), DataDir: t.TempDir(), OS: "windows", Arch: "amd64"})
	_, err := m.Ensure(context.Background(), "caddy")
	e := wantCode(t, err, CodeUnsupported)
	if !strings.Contains(e.Why, "linux/amd64, linux/arm64") || !strings.Contains(e.Fix, "KILD_HELPERS_CADDY_URL") {
		t.Fatalf("%v", e)
	}
	_, err = m.Ensure(context.Background(), "nope")
	wantCode(t, err, CodeUnknownHelper)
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

// A program without a riscv64 build is refused with the way out, and somebody's own build of it, named in
// the environment, is downloaded and checked like any other.
func TestOverrideOnRiscv(t *testing.T) {
	raw := []byte("#!/bin/sh\necho firecracker\n")
	s := newSrv(t, raw)
	on := func() *Manager {
		return New(Options{Config: config.NewResolver(nil, nil), DataDir: t.TempDir(), OS: "linux", Arch: "riscv64", FreeSpace: func(string) (uint64, error) { return 1 << 40, nil }})
	}
	m := on()
	if m.Supports("firecracker") {
		t.Skip("the manifest has a riscv64 build of firecracker now: name another program here")
	}
	_, err := m.Ensure(context.Background(), "firecracker")
	if e := wantCode(t, err, CodeUnsupported); !strings.Contains(e.What, "linux/riscv64") || !strings.Contains(e.Fix, "KILD_HELPERS_FIRECRACKER_URL") {
		t.Errorf("the refusal: %v", e)
	}
	t.Setenv("KILD_HELPERS_FIRECRACKER_VERSION", "9.9.9-mine")
	t.Setenv("KILD_HELPERS_FIRECRACKER_URL", s.URL+"/firecracker")
	t.Setenv("KILD_HELPERS_FIRECRACKER_SHA256", sum(raw))
	m = on()
	if !m.Supports("firecracker") {
		t.Error("the override does not switch it on")
	}
	p, err := m.Ensure(context.Background(), "firecracker")
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(p); err != nil || string(b) != string(raw) {
		t.Errorf("%s: %q, %v", p, b, err)
	}
	t.Setenv("KILD_HELPERS_FIRECRACKER_SHA256", strings.Repeat("0", 64))
	if _, err := on().Ensure(context.Background(), "firecracker"); err == nil {
		t.Error("a file with another checksum was accepted")
	}
}

func TestMirror(t *testing.T) {
	blob := goodArchive(t)
	var gotPath string
	s := newSrv(t, blob)
	s.override = func(w http.ResponseWriter, r *http.Request, n int32) bool { gotPath = r.URL.Path; return false }
	man := manifestFor("https://github.example", blob, TarGz)
	mustEnsure(t, newMgr(t, t.TempDir(), man, map[string]any{"helpers.mirror": s.URL + "/mirror/"}))
	if gotPath != "/mirror/github.example/dl/tool-1.0.0.tar.gz" {
		t.Fatalf("mirror path %q", gotPath)
	}

	// A local directory works as a mirror too (air-gapped hosts).
	mir := t.TempDir()
	f := filepath.Join(mir, "github.example", "dl", "tool-1.0.0.tar.gz")
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, blob, 0o644); err != nil {
		t.Fatal(err)
	}
	mustEnsure(t, newMgr(t, t.TempDir(), man, map[string]any{"helpers.mirror": mir}))
}

func TestZip(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range map[string][]byte{"bin/tool": payload, "bin/toolctl": []byte("c")} {
		w, _ := zw.Create(name)
		_, _ = w.Write(body)
	}
	_ = zw.Close()
	s := newSrv(t, buf.Bytes())
	mustEnsure(t, newMgr(t, t.TempDir(), manifestFor(s.URL, buf.Bytes(), Zip), nil))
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

func TestBackoffBounds(t *testing.T) {
	for n := range 40 {
		if d := backoff(n, time.Second, 30*time.Second); d < 0 || d > 30*time.Second {
			t.Fatalf("backoff(%d) = %v", n, d)
		}
	}
	if retryAfter("120") != 2*time.Minute || retryAfter("") != 0 || retryAfter("soon") != 0 {
		t.Fatal("retryAfter")
	}
	if d := retryAfter(time.Now().Add(time.Minute).UTC().Format(http.TimeFormat)); d < 58*time.Second || d > time.Minute {
		t.Fatalf("http-date Retry-After %v", d)
	}
}

// TestNetworkCaddy downloads the real pinned Caddy for linux/amd64. Opt in: KILD_HELPERS_NETTEST=1.
func TestNetworkCaddy(t *testing.T) {
	if os.Getenv("KILD_HELPERS_NETTEST") != "1" {
		t.Skip("set KILD_HELPERS_NETTEST=1 to download Caddy from GitHub")
	}
	m := New(Options{DataDir: t.TempDir(), OS: "linux", Arch: "amd64", Config: config.NewResolver(nil, map[string]any{"helpers.timeout.stall": 120_000})})
	p, err := m.Ensure(context.Background(), "caddy")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Verify("caddy"); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil || fi.Size() < 10<<20 {
		t.Fatalf("caddy at %s: %v", p, err)
	}
	t.Logf("caddy: %s (%s)", p, humanBytes(fi.Size()))
}

func itoa(n int) string { return strconv.Itoa(n) }

func TestPermissionDenied(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs unix permissions and a non-root user")
	}
	blob := goodArchive(t)
	s := newSrv(t, blob)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "helpers"), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "helpers"), 0o700) })
	_, err := newMgr(t, dir, manifestFor(s.URL, blob, TarGz), nil).Ensure(context.Background(), "tool")
	if e := wantCode(t, err, CodePermission); !strings.Contains(e.Fix, "chown") || !strings.Contains(e.Fix, "KILD_HELPERS_DIR") {
		t.Fatal(e.Fix)
	}
}
