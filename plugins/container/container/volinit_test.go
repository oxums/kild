package container

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// chowns records what fill gives to whom (and does nothing: tests aren't root).
type chowns struct {
	mu sync.Mutex
	m  map[string][2]uint32
}

func watchChown(t *testing.T) *chowns {
	c := &chowns{m: map[string][2]uint32{}}
	prev := lchownAt
	lchownAt = func(_ *os.Root, name string, uid, gid uint32) error {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.m[filepath.ToSlash(name)] = [2]uint32{uid, gid}
		return nil
	}
	t.Cleanup(func() { lchownAt = prev })
	return c
}

func write(t *testing.T, p string, data string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

func openRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func shift(id uint32) uint32 { return id + 100000 }

func TestFillCopiesTheImagesFiles(t *testing.T) {
	c := watchChown(t)
	img, data := t.TempDir(), t.TempDir()
	write(t, filepath.Join(img, "home/node/.n8n/config"), "{}", 0o600)
	write(t, filepath.Join(img, "home/node/.n8n/nodes/package.json"), "{\"a\":1}", 0o644)
	write(t, filepath.Join(data, "home-stale"), "", 0o644) // never removed: fill only adds and overwrites
	write(t, filepath.Join(data, "config"), "half-copied by a run cut short", 0o644)
	linked := os.Symlink("/etc/passwd", filepath.Join(img, "home/node/.n8n/escape")) == nil
	if linked {
		// a link out of the image's directory is copied as a link, never followed
		_ = os.Symlink("../../..", filepath.Join(img, "home/node/.n8n/up"))
	}

	r, err := fill(context.Background(), fillJob{image: openRoot(t, img), path: "/home/node/.n8n", data: data, user: [2]uint32{1000, 1000}, mapID: shift})
	if err != nil {
		t.Fatal(err)
	}
	if !r.copied || r.bytes != int64(len("{}")+len("{\"a\":1}")) {
		t.Errorf("result %+v", r)
	}
	if b, _ := os.ReadFile(filepath.Join(data, "config")); string(b) != "{}" {
		t.Errorf("config = %q: a resumed copy overwrites what an earlier run left", b)
	}
	if b, _ := os.ReadFile(filepath.Join(data, "nodes/package.json")); string(b) != "{\"a\":1}" {
		t.Errorf("nested file = %q", b)
	}
	if _, err := os.Stat(filepath.Join(data, "home-stale")); err != nil {
		t.Errorf("fill removed a file it did not write: %v", err)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(filepath.Join(data, "config")); fi.Mode().Perm() != 0o600 {
			t.Errorf("config mode %v, want the image's 0600", fi.Mode().Perm())
		}
	}
	// Owners: the image's, through the remap.
	srcInfo, _ := os.Lstat(filepath.Join(img, "home/node/.n8n/config"))
	u, g := ownerOf(srcInfo)
	for _, name := range []string{".", "config", "nodes", "nodes/package.json"} {
		if got := c.m[name]; got != [2]uint32{shift(u), shift(g)} {
			t.Errorf("%s owned by %v, want %v", name, got, [2]uint32{shift(u), shift(g)})
		}
	}
	if linked {
		to, err := os.Readlink(filepath.Join(data, "escape"))
		if err != nil || filepath.ToSlash(to) != "/etc/passwd" { // Windows reports it with backslashes
			t.Errorf("link copied as %q, %v", to, err)
		}
		if _, ok := c.m["escape"]; !ok {
			t.Error("the link's own owner was not set")
		}
		if fi, err := os.Lstat(filepath.Join(data, "up")); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
			t.Errorf("a link to a parent should stay a link: %v %v", fi, err)
		}
	}
}

func TestFillPathNotInImage(t *testing.T) {
	c := watchChown(t)
	img, data := t.TempDir(), t.TempDir()
	write(t, filepath.Join(img, "etc/passwd"), "root:x:0:0::/root:/bin/sh\n", 0o644)
	r, err := fill(context.Background(), fillJob{image: openRoot(t, img), path: "/kild-data", data: data, user: [2]uint32{1000, 1001}, mapID: shift})
	if err != nil || r.copied {
		t.Fatalf("%+v, %v", r, err)
	}
	if got := c.m["."]; got != [2]uint32{101000, 101001} || len(c.m) != 1 {
		t.Errorf("chowned %v, want only the root to the user through the remap", c.m)
	}
}

// A mount path through a link resolves inside the image, like runc's
// securejoin: the official Mastodon image links /mastodon to /opt/mastodon and
// its compose file mounts /mastodon/public/system.
func TestFillFollowsLinksInsideTheImage(t *testing.T) {
	watchChown(t)
	base := t.TempDir()
	img, data := filepath.Join(base, "img"), t.TempDir()
	write(t, filepath.Join(img, "opt/mastodon/public/system/keep"), "k", 0o644)
	write(t, filepath.Join(base, "outside/secret"), "host file", 0o644)
	if err := os.Symlink("/opt/mastodon", filepath.Join(img, "mastodon")); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	r, err := fill(context.Background(), fillJob{image: openRoot(t, img), path: "/mastodon/public/system", data: data, mapID: shift})
	if err != nil || !r.copied {
		t.Fatalf("absolute link inside the image: %+v, %v", r, err)
	}
	if b, _ := os.ReadFile(filepath.Join(data, "keep")); string(b) != "k" {
		t.Errorf("keep = %q, want the image's /opt/mastodon/public/system copied", b)
	}

	// Links that point out of the image stay in it: ".." stops at its root, so
	// they name a path the image lacks and the volume starts empty.
	_ = os.Symlink("../outside", filepath.Join(img, "up"))
	_ = os.Symlink("/../../outside", filepath.Join(img, "abs"))
	for _, p := range []string{"/up", "/abs", "/mastodon/../../outside"} {
		data := t.TempDir()
		r, err := fill(context.Background(), fillJob{image: openRoot(t, img), path: p, data: data, mapID: shift})
		if err != nil || r.copied {
			t.Errorf("%s: %+v, %v; want skipped quietly", p, r, err)
		}
		if _, err := os.Stat(filepath.Join(data, "secret")); err == nil {
			t.Errorf("%s: copied a file from outside the image", p)
		}
	}

	_ = os.Symlink("/loop", filepath.Join(img, "loop"))
	if _, err := fill(context.Background(), fillJob{image: openRoot(t, img), path: "/loop/x", data: t.TempDir(), mapID: shift}); err == nil || !strings.Contains(err.Error(), "symbolic links") {
		t.Errorf("link loop: %v, want it named", err)
	}
}

func TestFillOwnerOverrideAndNoCopy(t *testing.T) {
	c := watchChown(t)
	img, data := t.TempDir(), t.TempDir()
	write(t, filepath.Join(img, "data/seed"), "x", 0o644)
	ident := func(id uint32) uint32 { return id }
	if _, err := fill(context.Background(), fillJob{image: openRoot(t, img), path: "/data", data: data, owner: "999", mapID: ident}); err != nil {
		t.Fatal(err)
	}
	if c.m["seed"] != [2]uint32{999, 999} || c.m["."] != [2]uint32{999, 999} {
		t.Errorf("owner override: %v, want every entry 999:999", c.m)
	}

	c = watchChown(t)
	data2 := t.TempDir()
	r, err := fill(context.Background(), fillJob{image: openRoot(t, img), path: "/data", data: data2, noCopy: true, user: [2]uint32{1000, 1000}, mapID: ident})
	if err != nil || r.copied {
		t.Fatalf("no copy: %+v, %v", r, err)
	}
	if _, err := os.Stat(filepath.Join(data2, "seed")); err == nil {
		t.Error("no_copy copied the image's files")
	}
	if c.m["."] != [2]uint32{1000, 1000} {
		t.Errorf("no copy: %v, want the root given to the user", c.m)
	}
}

func TestFillTooBig(t *testing.T) {
	watchChown(t)
	img, data := t.TempDir(), t.TempDir()
	write(t, filepath.Join(img, "big/blob"), strings.Repeat("x", 2<<20), 0o644)
	_, err := fill(context.Background(), fillJob{image: openRoot(t, img), path: "/big", data: data, mapID: shift, maxBytes: 1 << 20})
	if err == nil || !strings.Contains(err.Error(), "copyUpMaxMiB") || !strings.Contains(err.Error(), "volumes.copy_up") {
		t.Fatalf("over the limit: %v, want the two ways out", err)
	}
	if _, err := os.Stat(filepath.Join(data, "blob")); err == nil {
		t.Error("copied before checking the size")
	}
}

func TestInitRecordAndEmpty(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, initFile)
	if r, err := readInit(p); r != nil || err != nil {
		t.Fatalf("missing record: %v %v", r, err)
	}
	if err := writeInit(p, &initRecord{State: initCopying, Path: "/data"}); err != nil {
		t.Fatal(err)
	}
	if r, _ := readInit(p); r == nil || r.State != initCopying || r.AtMs == 0 {
		t.Fatalf("record %+v", r)
	}
	write(t, p, "{nope", 0o600)
	if _, err := readInit(p); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Errorf("damaged record: %v", err)
	}

	data := t.TempDir()
	if ok, _ := volumeEmpty(data); !ok {
		t.Error("empty dir not empty")
	}
	_ = os.Mkdir(filepath.Join(data, "lost+found"), 0o700)
	if ok, _ := volumeEmpty(data); !ok {
		t.Error("lost+found alone counts as empty")
	}
	write(t, filepath.Join(data, "db"), "", 0o600)
	if ok, _ := volumeEmpty(data); ok {
		t.Error("a volume with data counted as empty")
	}
}

func TestParseOwner(t *testing.T) {
	for in, want := range map[string][3]uint32{"1000": {1000, 0, 0}, "1000:50": {1000, 50, 1}} {
		u, g, has, err := parseOwner(in)
		hasN := uint32(0)
		if has {
			hasN = 1
		}
		if err != nil || [3]uint32{u, g, hasN} != want {
			t.Errorf("parseOwner(%q) = %d %d %v %v", in, u, g, has, err)
		}
	}
	for _, bad := range []string{"", "node", "1000:", ":1", "4294967295", "1:4294967295", "-1"} {
		if _, _, _, err := parseOwner(bad); err == nil {
			t.Errorf("parseOwner(%q) accepted", bad)
		}
	}
}
