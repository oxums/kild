package dir

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"connectrpc.com/connect"

	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

func TestChownTree(t *testing.T) {
	data := t.TempDir()
	outside := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(data, "a", "b"), 0o755))
	must(os.WriteFile(filepath.Join(data, "a", "b", "f"), []byte("x"), 0o644))
	must(os.WriteFile(filepath.Join(outside, "secret"), []byte("x"), 0o600))
	linked := os.Symlink(outside, filepath.Join(data, "escape")) == nil // Windows may not allow links

	var last *volumev1.SetOwnerResponse
	send := func(r *volumev1.SetOwnerResponse) error { last = r; return nil }
	if err := ChownTree(context.Background(), data, math.MaxUint32, 0, 0, send); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("uid -1: %v, want InvalidArgument", err)
	}
	uid, gid := os.Getuid(), os.Getgid()
	err := ChownTree(context.Background(), data, uint32(max(uid, 0)), uint32(max(gid, 0)), 0, send) //nolint:gosec // test ids
	if runtime.GOOS == "windows" {
		if connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("on Windows: %v, want FailedPrecondition saying why", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err) // giving files to our own user needs no root
	}
	want := uint64(4) // ., a, a/b, a/b/f
	if linked {
		want++ // the link itself, never what it points to
	}
	if !last.Done || last.FilesDone != want || last.FilesTotal != want || last.Changed != 0 {
		t.Errorf("last message %+v, want done, %d files, none changed (already ours)", last, want)
	}
}
