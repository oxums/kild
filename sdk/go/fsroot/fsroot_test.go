package fsroot

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"connectrpc.com/connect"

	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
)

func tree(t *testing.T) (*Tree, string) {
	t.Helper()
	dir := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(dir, "etc", "app"), 0o755))
	must(os.MkdirAll(filepath.Join(dir, "proc", "1"), 0o755))
	must(os.WriteFile(filepath.Join(dir, "etc", "app", "conf"), []byte("hello world"), 0o644))
	must(os.WriteFile(filepath.Join(dir, "proc", "1", "environ"), []byte("SECRET=1"), 0o644))
	tr, err := Open(dir, Options{Special: WorkloadSpecial, ChunkSize: 4})
	must(err)
	t.Cleanup(func() { _ = tr.Close() })
	return tr, dir
}

func code(err error) connect.Code { return connect.CodeOf(err) }

func read(t *testing.T, tr *Tree, p string, off, n int64) (string, error) {
	t.Helper()
	var buf bytes.Buffer
	err := tr.Read(context.Background(), &filesv1.ReadFileRequest{Path: p, Offset: off, Length: n}, func(m *filesv1.ReadFileResponse) error {
		buf.Write(m.Data)
		return nil
	})
	return buf.String(), err
}

func write(t *testing.T, tr *Tree, start *filesv1.WriteStart, chunks ...string) error {
	t.Helper()
	i := 0
	_, err := tr.Write(start, func() ([]byte, error) {
		if i == len(chunks) {
			return nil, io.EOF
		}
		i++
		return []byte(chunks[i-1]), nil
	})
	return err
}

func TestTree(t *testing.T) {
	tr, _ := tree(t)
	res, err := tr.Do(&filesv1.FilesRequest{Op: &filesv1.FilesRequest_List{List: &filesv1.ListOp{Path: "/"}}})
	if err != nil || len(res.Entries) != 2 || res.Entries[0].Name != "etc" || !res.Entries[1].Special {
		t.Fatalf("list /: %v %+v", err, res)
	}
	if got, err := read(t, tr, "/etc/app/conf", 6, 0); err != nil || got != "world" {
		t.Fatalf("read with offset: %q %v", got, err)
	}
	if got, _ := read(t, tr, "etc/app/../app/conf", 0, 5); got != "hello" {
		t.Fatalf("read with length: %q", got)
	}
	for _, p := range []string{"/../../etc/app/conf", "/../etc/app/conf"} { // cleaned to stay inside
		if got, err := read(t, tr, p, 0, 0); err != nil || got != "hello world" {
			t.Fatalf("%s: %q %v", p, got, err)
		}
	}
	if _, err := read(t, tr, "/proc/1/environ", 0, 0); code(err) != connect.CodePermissionDenied {
		t.Fatalf("/proc must never open: %v", err)
	}
	if _, err := tr.Do(&filesv1.FilesRequest{Op: &filesv1.FilesRequest_List{List: &filesv1.ListOp{Path: "/proc"}}}); code(err) != connect.CodePermissionDenied {
		t.Fatalf("/proc must not list: %v", err)
	}
	if _, err := read(t, tr, "/nope", 0, 0); code(err) != connect.CodeNotFound {
		t.Fatalf("missing: %v", err)
	}
	if _, err := read(t, tr, "/etc", 0, 0); code(err) != connect.CodeFailedPrecondition {
		t.Fatalf("dir read: %v", err)
	}

	// write: create, exclusive, truncate, offset
	if err := write(t, tr, &filesv1.WriteStart{Path: "/etc/new", Truncate: true}, "ab", "cd"); err != nil {
		t.Fatal(err)
	}
	if err := write(t, tr, &filesv1.WriteStart{Path: "/etc/new", Exclusive: true}, "x"); code(err) != connect.CodeAlreadyExists {
		t.Fatalf("exclusive: %v", err)
	}
	if err := write(t, tr, &filesv1.WriteStart{Path: "/etc/new", Offset: 1}, "Z"); err != nil {
		t.Fatal(err)
	}
	if got, _ := read(t, tr, "/etc/new", 0, 0); got != "aZcd" {
		t.Fatalf("offset write: %q", got)
	}
	if err := write(t, tr, &filesv1.WriteStart{Path: "/proc/1/environ", Truncate: true}, "x"); code(err) != connect.CodePermissionDenied {
		t.Fatalf("write /proc: %v", err)
	}

	// mkdir, rename, remove
	if _, err := tr.Do(&filesv1.FilesRequest{Op: &filesv1.FilesRequest_Mkdir{Mkdir: &filesv1.MkdirOp{Path: "/a/b/c", Parents: true}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Do(&filesv1.FilesRequest{Op: &filesv1.FilesRequest_Mkdir{Mkdir: &filesv1.MkdirOp{Path: "/x/y"}}}); code(err) != connect.CodeNotFound {
		t.Fatalf("mkdir without parents: %v", err)
	}
	if _, err := tr.Do(&filesv1.FilesRequest{Op: &filesv1.FilesRequest_Rename{Rename: &filesv1.RenameOp{From: "/etc/new", To: "/etc/app/conf"}}}); code(err) != connect.CodeAlreadyExists {
		t.Fatalf("rename onto existing: %v", err)
	}
	if _, err := tr.Do(&filesv1.FilesRequest{Op: &filesv1.FilesRequest_Rename{Rename: &filesv1.RenameOp{From: "/a", To: "/a/b/c/a"}}}); code(err) != connect.CodeInvalidArgument {
		t.Fatalf("rename into itself: %v", err)
	}
	if _, err := tr.Do(&filesv1.FilesRequest{Op: &filesv1.FilesRequest_Rename{Rename: &filesv1.RenameOp{From: "/etc/new", To: "/a/moved"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Do(&filesv1.FilesRequest{Op: &filesv1.FilesRequest_Remove{Remove: &filesv1.RemoveOp{Path: "/a"}}}); code(err) != connect.CodeFailedPrecondition {
		t.Fatalf("remove non-empty: %v", err)
	}
	if _, err := tr.Do(&filesv1.FilesRequest{Op: &filesv1.FilesRequest_Remove{Remove: &filesv1.RemoveOp{Path: "/a", Recursive: true}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Do(&filesv1.FilesRequest{Op: &filesv1.FilesRequest_Remove{Remove: &filesv1.RemoveOp{Path: "/", Recursive: true}}}); code(err) != connect.CodeInvalidArgument {
		t.Fatalf("remove root: %v", err)
	}
	if _, err := tr.Do(&filesv1.FilesRequest{}); code(err) != connect.CodeInvalidArgument {
		t.Fatalf("no op: %v", err)
	}
}

func TestSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	tr, dir := tree(t)
	outside := t.TempDir()
	_ = os.WriteFile(filepath.Join(outside, "secret"), []byte("host"), 0o600)
	_ = os.Symlink("/etc/app", filepath.Join(dir, "abs"))                      // absolute: re-rooted at the tree
	_ = os.Symlink("../../../../"+outside+"/secret", filepath.Join(dir, "up")) // relative escape: clamped at the root
	_ = os.Symlink(outside, filepath.Join(dir, "host"))                        // absolute host path: re-rooted, so missing
	if got, err := read(t, tr, "/abs/conf", 0, 0); err != nil || got != "hello world" {
		t.Fatalf("absolute link: %q %v", got, err)
	}
	if got, err := read(t, tr, "/up", 0, 0); err == nil {
		t.Fatalf("relative escape read %q", got)
	}
	if got, err := read(t, tr, "/host/secret", 0, 0); err == nil {
		t.Fatalf("host path read %q", got)
	}
	res, err := tr.Do(&filesv1.FilesRequest{Op: &filesv1.FilesRequest_List{List: &filesv1.ListOp{Path: "/"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range res.Entries {
		if e.Name == "abs" && (!e.IsLink || !e.IsDir || e.LinkTarget != "/etc/app") {
			t.Fatalf("link entry: %+v", e)
		}
	}
	// removing a link removes the link, not its target
	if _, err := tr.Do(&filesv1.FilesRequest{Op: &filesv1.FilesRequest_Remove{Remove: &filesv1.RemoveOp{Path: "/abs", Recursive: true}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "etc", "app", "conf")); err != nil {
		t.Fatal("target removed with the link")
	}
}
