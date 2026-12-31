package blobs

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s.Fsync = false
	return s
}

func key(k string) *buildcachev1.BlobKey {
	return &buildcachev1.BlobKey{WorkspaceId: "ws", ProjectId: "p1", Tool: "bazel", Scope: "shared", Key: k}
}

func hdr(k string, size int64, sha string) *buildcachev1.BlobPutHeader {
	return &buildcachev1.BlobPutHeader{Key: key(k), Size: size, Sha256: sha}
}

func read(t *testing.T, s *Store, k string) ([]byte, error) {
	t.Helper()
	r, err := s.Get(key(k))
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	return io.ReadAll(r)
}

// cutReader gives n bytes, then fails as a dropped connection does.
type cutReader struct{ n int }

func (c *cutReader) Read(p []byte) (int, error) {
	if c.n <= 0 {
		return 0, errors.New("connection reset by peer")
	}
	m := min(len(p), c.n)
	for i := range m {
		p[i] = 'x'
	}
	c.n -= m
	return m, nil
}

// TestBlobPutAtomic: an upload cut halfway, one shorter than announced, a
// crash's leftover temporary file and a truncated blob file are never readable.
func TestBlobPutAtomic(t *testing.T) {
	s := newStore(t)
	if _, err := s.Put(hdr("cut", 10_000, ""), &cutReader{n: 4000}, 0); err == nil {
		t.Fatal("a cut upload was stored")
	}
	if _, err := s.Put(hdr("short", 10_000, ""), strings.NewReader("only this"), 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an upload shorter than its size: %v", err)
	}
	for _, k := range []string{"cut", "short"} {
		if _, err := read(t, s, k); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v, want a miss", k, err)
		}
	}
	tmps, _ := filepath.Glob(filepath.Join(s.Root, "*", "*", "*", "*", "*", tmpPrefix+"*"))
	if len(tmps) != 0 {
		t.Errorf("temporary files left behind: %v", tmps)
	}

	// A blob file cut by a crash before the sync: its trailer is gone, so it is a miss and removed.
	body := bytes.Repeat([]byte("y"), 3000)
	if _, err := s.Put(hdr("whole", int64(len(body)), hexSHA(body)), bytes.NewReader(body), 0); err != nil {
		t.Fatal(err)
	}
	p := s.path(key("whole"))
	if err := os.Truncate(p, 2000); err != nil {
		t.Fatal(err)
	}
	if _, err := read(t, s, "whole"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a truncated blob: %v, want a miss", err)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Errorf("the truncated blob was not removed: %v", err)
	}

	// A body damaged on disk with its trailer intact fails at the end of the read.
	if _, err := s.Put(hdr("rot", int64(len(body)), ""), bytes.NewReader(body), 0); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(s.path(key("rot")), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteAt([]byte("z"), 10)
	_ = f.Close()
	if _, err := read(t, s, "rot"); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Errorf("a damaged body read as %v", err)
	}

	// A leftover temporary file older than an hour is swept by a prefix delete.
	old := filepath.Join(filepath.Dir(s.path(key("rot"))), tmpPrefix+"crash")
	_ = os.WriteFile(old, []byte("partial"), 0o600)
	past := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(old, past, past)
	if _, err := s.Delete(&buildcachev1.BlobKey{WorkspaceId: "ws"}, 1<<40, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("an old temporary file was not swept")
	}
}

// TestBlobPutConcurrent: many writers of one key all succeed and readers
// meanwhile only ever see one whole body.
func TestBlobPutConcurrent(t *testing.T) {
	s := newStore(t)
	bodies := [][]byte{bytes.Repeat([]byte("a"), 200_000), bytes.Repeat([]byte("b"), 300_000), bytes.Repeat([]byte("c"), 100_000)}
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := range 12 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			b := bodies[i%3]
			if _, err := s.Put(hdr("k", int64(len(b)), hexSHA(b)), bytes.NewReader(b), 0); err != nil {
				errs <- err
			}
		}()
		go func() {
			defer wg.Done()
			got, err := read(t, s, "k")
			if errors.Is(err, ErrNotFound) {
				return
			}
			if err != nil {
				errs <- err
				return
			}
			if !bytes.Equal(got, bodies[0]) && !bytes.Equal(got, bodies[1]) && !bytes.Equal(got, bodies[2]) {
				errs <- errors.New("a reader saw a mix of writes")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	got, err := read(t, s, "k")
	if err != nil || (!bytes.Equal(got, bodies[0]) && !bytes.Equal(got, bodies[1]) && !bytes.Equal(got, bodies[2])) {
		t.Fatalf("final blob: %d bytes, %v", len(got), err)
	}
}

// TestGetDuringPrune: a blob opened before a prune is read whole; after
// it, the blob is a miss.
func TestGetDuringPrune(t *testing.T) {
	s := newStore(t)
	body := bytes.Repeat([]byte("p"), 1<<20)
	if _, err := s.Put(hdr("big", int64(len(body)), ""), bytes.NewReader(body), 0); err != nil {
		t.Fatal(err)
	}
	r, err := s.Get(key("big"))
	if err != nil {
		t.Fatal(err)
	}
	head := make([]byte, 1000)
	if _, err := io.ReadFull(r, head); err != nil {
		t.Fatal(err)
	}
	res, err := s.Delete(&buildcachev1.BlobKey{WorkspaceId: "ws", ProjectId: "p1"}, 0, 0) // clear everything
	if err != nil {
		t.Fatal(err)
	}
	rest, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil || len(head)+len(rest) != len(body) {
		t.Fatalf("the open blob was cut by the prune: %d bytes, %v", len(head)+len(rest), err)
	}
	if runtime.GOOS != "windows" && res.Removed != 1 {
		t.Errorf("removed %d, want 1", res.Removed)
	}
	if runtime.GOOS == "windows" && res.Removed == 0 {
		// Windows keeps a file open by a reader: the prune skipped it and takes it next time.
		if _, err := s.Delete(&buildcachev1.BlobKey{WorkspaceId: "ws", ProjectId: "p1"}, 0, 0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := read(t, s, "big"); !errors.Is(err, ErrNotFound) {
		t.Errorf("after the prune: %v, want a miss", err)
	}
}

// failReader fails the test if anything reads it.
type failReader struct{ t *testing.T }

func (f failReader) Read([]byte) (int, error) {
	f.t.Error("the body was read")
	return 0, io.EOF
}

// TestBlobTooLarge: a known size over the limit is refused before the body
// is read; an unknown one as soon as it passes the limit.
func TestBlobTooLarge(t *testing.T) {
	s := newStore(t)
	if _, err := s.Put(hdr("big", 2048, ""), failReader{t}, 1024); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("known size: %v", err)
	}
	if _, err := s.Put(hdr("chunked", -1, ""), bytes.NewReader(make([]byte, 5000)), 1024); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("unknown size: %v", err)
	}
	if _, err := s.Put(hdr("fits", -1, ""), bytes.NewReader(make([]byte, 1024)), 1024); err != nil {
		t.Fatalf("a blob at the limit: %v", err)
	}
}

// TestKeyValidation: keys outside the allowed characters never reach the disk.
func TestKeyValidation(t *testing.T) {
	s := newStore(t)
	for _, k := range []string{"", "../x", "a/../b", "a/./b", "./a", "a//b", "/a", "a/", `a\b`, "a b", "a%2e", strings.Repeat("a", 513)} {
		if _, err := s.Put(hdr(k, 1, ""), strings.NewReader("x"), 0); !errors.Is(err, ErrInvalid) {
			t.Errorf("key %q: %v, want invalid", k, err)
		}
	}
	for _, k := range []string{"ac/" + strings.Repeat("0", 64), "a.b-c_d", "ab/cdef", ".sccache_check"} {
		if _, err := s.Put(hdr(k, 1, ""), strings.NewReader("x"), 0); err != nil {
			t.Errorf("key %q refused: %v", k, err)
		}
	}
	if _, err := s.Put(&buildcachev1.BlobPutHeader{Key: &buildcachev1.BlobKey{Tool: "go", Key: "x"}, Size: 1}, strings.NewReader("x"), 0); !errors.Is(err, ErrInvalid) {
		t.Errorf("no workspace: %v", err)
	}
	big := map[string]string{"tag": strings.Repeat("t", MaxMeta)}
	if _, err := s.Put(&buildcachev1.BlobPutHeader{Key: key("m"), Size: 1, Meta: big}, strings.NewReader("x"), 0); !errors.Is(err, ErrInvalid) {
		t.Errorf("oversized meta: %v", err)
	}
}

// TestPruneLRU: max_bytes removes the least recently used first; a read refreshes a blob.
func TestPruneLRU(t *testing.T) {
	s := newStore(t)
	now := time.Now()
	for i, k := range []string{"a", "b", "c"} {
		s.now = func() time.Time { return now.Add(time.Duration(i) * time.Minute) }
		if _, err := s.Put(hdr(k, 10_000, ""), bytes.NewReader(make([]byte, 10_000)), 0); err != nil {
			t.Fatal(err)
		}
		at := now.Add(time.Duration(i) * time.Minute)
		_ = os.Chtimes(s.path(key(k)), at, at)
	}
	s.now = func() time.Time { return now.Add(time.Hour) }
	if _, err := read(t, s, "a"); err != nil { // a is now the most recent
		t.Fatal(err)
	}
	res, err := s.Delete(&buildcachev1.BlobKey{WorkspaceId: "ws"}, 15_000, 0) // sizes on disk include each blob's small trailer
	if err != nil || res.Removed != 2 {
		t.Fatalf("prune: %v %v", res, err)
	}
	if _, err := read(t, s, "a"); err != nil {
		t.Errorf("the recently read blob was pruned: %v", err)
	}
	res, err = s.Delete(&buildcachev1.BlobKey{WorkspaceId: "ws"}, 0, 30*time.Minute)
	if err != nil || res.Removed != 0 {
		t.Fatalf("age prune removed a fresh blob: %v %v", res, err)
	}
}

func hexSHA(b []byte) string { return KeyHash(string(b)) }

// The sizes of all tools come in one call.
func TestStatPerTool(t *testing.T) {
	s := newStore(t)
	for tool, n := range map[string]int{"npm": 2, "turbo": 1} {
		for i := range n {
			h := hdr("k"+strconv.Itoa(i), 4, "")
			h.Key.Tool = tool
			if _, err := s.Put(h, strings.NewReader("body"), 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	k := key("")
	k.Tool = ""
	res, err := s.Stat(k)
	if err != nil || len(res.Tools) != 2 || res.Tools[0].Tool != "npm" || res.Tools[0].Entries != 2 || res.Tools[1].Entries != 1 || res.Tools[0].Bytes+res.Tools[1].Bytes != res.Bytes || res.Entries != 3 {
		t.Errorf("%v %v", res, err)
	}
	if k.Tool = "npm"; true {
		if res, err := s.Stat(k); err != nil || len(res.Tools) != 0 || res.Entries != 2 {
			t.Errorf("one tool: %v %v", res, err)
		}
	}
}
