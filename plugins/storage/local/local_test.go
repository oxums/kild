package local

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/test/conformance"
)

func TestConformance(t *testing.T) {
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "storage", Definition: component.Definition{ID: ID, Mode: component.ModeInProc, Factory: New},
		Config: json.RawMessage(`{"minPartKiB": 64}`)})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

// keyN makes 100k keys spread over 100 folders, inserted out of order.
func keyN(i int) string { return fmt.Sprintf("dir-%02d/file-%06d", i%100, (i*7919)%100000) }

// TestIndex100k: inserting and paging through 100k keys stays fast and exact.
func TestIndex100k(t *testing.T) {
	const n = 100_000
	ix := newIndex()
	start := time.Now()
	for i := range n {
		ix.put(&entry{Key: keyN(i), Size: 1})
	}
	insert := time.Since(start)
	if len(ix.keys) != n || !slices.IsSorted(ix.keys) || ix.bytes != n {
		t.Fatalf("index has %d keys (sorted %v) and %d bytes, want %d", len(ix.keys), slices.IsSorted(ix.keys), ix.bytes, n)
	}

	start = time.Now()
	seen, pages, after := 0, 0, ""
	for {
		l := ix.list("", "", after, 1000)
		pages++
		seen += len(l.objects)
		if !l.more {
			break
		}
		after, _ = decodeToken(l.next)
	}
	full := time.Since(start)
	if seen != n || pages != n/1000 {
		t.Fatalf("paged %d keys in %d pages, want %d in %d", seen, pages, n, n/1000)
	}

	start = time.Now()
	l := ix.list("", "/", "", 1000)
	folders := time.Since(start)
	if len(l.prefixes) != 100 || len(l.objects) != 0 || l.more {
		t.Fatalf("delimiter listing: %d prefixes, %d objects, more %v; want 100 folders", len(l.prefixes), len(l.objects), l.more)
	}
	start = time.Now()
	page := ix.list("dir-42/", "/", "dir-42/file-050000", 1000)
	mid := time.Since(start)
	if len(page.objects) == 0 || page.more || page.objects[0].Key <= "dir-42/file-050000" {
		t.Fatalf("mid-folder page: %d objects starting at %q", len(page.objects), page.objects[0].Key)
	}
	t.Logf("100k keys: insert %s (%s/key), page through all %s, 100-folder delimiter list %s, one mid-folder page %s",
		insert, insert/n, full, folders, mid)
	if folders > 50*time.Millisecond || mid > 50*time.Millisecond {
		t.Errorf("listing is too slow: folders %s, page %s (want well under 50 ms)", folders, mid)
	}
}

func BenchmarkListPage100k(b *testing.B) {
	ix := newIndex()
	for i := range 100_000 {
		ix.put(&entry{Key: keyN(i)})
	}
	b.ResetTimer()
	for i := range b.N {
		ix.list("dir-"+strconv.Itoa(10+i%90)+"/", "/", "", 1000)
	}
}

// TestIndexLoad100k: a bucket with 100k sidecars on disk loads into a correct
// index, and orphaned data files from an interrupted write are removed.
func TestIndexLoad100k(t *testing.T) {
	n := 100_000
	if testing.Short() || runtime.GOOS == "windows" {
		n = 5_000 // shortcut: creating 100k files takes minutes on NTFS with Defender; the full size runs on Linux
	}
	b := &bucket{dir: t.TempDir()}
	for i := range n {
		e := &entry{Key: keyN(i), Size: 3}
		h := keyHash(e.Key)
		e.Data = h + "-x.data"
		if i == 0 {
			_ = os.MkdirAll(filepath.Join(b.objectsDir(), "00"), 0o750)
		}
		shard := filepath.Join(b.objectsDir(), h[:2])
		if err := os.MkdirAll(shard, 0o750); err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(e)
		if err := os.WriteFile(filepath.Join(shard, h+".json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	orphan := filepath.Join(b.objectsDir(), "00", "orphan-1.data")
	if err := os.WriteFile(orphan, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := b.loadIndex(16); err != nil {
		t.Fatal(err)
	}
	t.Logf("loaded %d sidecars in %s", n, time.Since(start))
	if len(b.idx.keys) != n || !slices.IsSorted(b.idx.keys) || b.idx.bytes != uint64(3*n) {
		t.Fatalf("loaded %d keys, %d bytes", len(b.idx.keys), b.idx.bytes)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Errorf("orphaned data file survived the index load: %v", err)
	}
}
