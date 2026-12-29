package bk

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"connectrpc.com/connect"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// A clone arrives on another machine as it was: its links too, also those that
// lead out of it, and nothing is read through them.
func TestPackAndUnpack(t *testing.T) {
	symlink(t, "x", filepath.Join(t.TempDir(), "probe"))
	host := filepath.Join(t.TempDir(), "secret-of-the-server")
	from, to := t.TempDir(), filepath.Join(t.TempDir(), "src")
	for name, mode := range map[string]os.FileMode{"a/b/run.sh": 0o755, "a/plain": 0o644} {
		p := filepath.Join(from, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("text of "+name), mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(host, []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(from, "empty"), 0o750); err != nil {
		t.Fatal(err)
	}
	links := map[string]string{"near": "a/plain", "a/up": "../../../etc/passwd", "far": host}
	for at, dest := range links {
		symlink(t, dest, filepath.Join(from, at))
	}
	var b bytes.Buffer
	if err := pack(from, &b); err != nil {
		t.Fatal(err)
	}
	if err := untar(bytes.NewReader(b.Bytes()), to, 1<<20, true); err != nil {
		t.Fatal(err)
	}
	for at, dest := range links {
		if got, err := os.Readlink(filepath.Join(to, at)); err != nil || filepath.ToSlash(got) != filepath.ToSlash(dest) {
			t.Errorf("%s leads to %q, %v", at, got, err)
		}
	}
	if got, err := os.ReadFile(filepath.Join(to, "a/b/run.sh")); err != nil || string(got) != "text of a/b/run.sh" {
		t.Errorf("%q, %v", got, err)
	}
	if fi, err := os.Stat(filepath.Join(to, "empty")); err != nil || !fi.IsDir() {
		t.Errorf("a folder without files: %v", err)
	}
	if runtime.GOOS != "windows" {
		for name, want := range map[string]os.FileMode{"a/b/run.sh": 0o755, "a/plain": 0o644} {
			if fi, err := os.Stat(filepath.Join(to, name)); err != nil || fi.Mode().Perm()&0o111 != want&0o111 {
				t.Errorf("%s: %v, %v", name, fi, err)
			}
		}
	}
	if err := untar(bytes.NewReader(b.Bytes()), filepath.Join(t.TempDir(), "x"), 1<<20, false); err == nil {
		t.Error("an upload of a user may have links that lead out")
	}
	// A link in a clone is one, but nothing is written through it.
	evil := tgz(t, tar.Header{Name: "out", Typeflag: tar.TypeSymlink, Linkname: filepath.Dir(host)}, tar.Header{Name: "out/evil", Typeflag: tar.TypeReg})
	if err := untar(bytes.NewReader(evil), filepath.Join(t.TempDir(), "y"), 1<<20, true); err == nil {
		t.Error("a file was written through a link")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(host), "evil")); err == nil {
		t.Error("it is outside")
	}
}

func TestPackSource(t *testing.T) {
	work, upload := t.TempDir(), filepath.Join(t.TempDir(), "up.tar.gz")
	archive := tgz(t, tar.Header{Name: "src/a.txt", Typeflag: tar.TypeReg, Mode: 0o644})
	if err := os.WriteFile(upload, archive, 0o600); err != nil {
		t.Fatal(err)
	}
	b := &Builder{Env: &sdk.Env{Logger: slog.New(slog.DiscardHandler)}, Conf: func() *Config { return &Config{WorkDir: work, MaxSourceMB: 1} }}
	mux := http.NewServeMux()
	mux.Handle(builderv1connect.NewBuilderServiceHandler(b))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	ask := func(src *builderv1.Source) (packed []byte, log string, err error) {
		st, err := builderv1connect.NewBuilderServiceClient(srv.Client(), srv.URL).PackSource(context.Background(), connect.NewRequest(&builderv1.PackSourceRequest{Source: src}))
		if err != nil {
			return nil, "", err
		}
		defer func() { _ = st.Close() }()
		for st.Receive() {
			packed = append(packed, st.Msg().GetData()...)
			log += st.Msg().GetLog().GetText()
		}
		return packed, log, st.Err()
	}
	u := "file://" + filepath.ToSlash(upload)
	if runtime.GOOS == "windows" {
		u = "file:///" + filepath.ToSlash(upload)
	}
	at := &builderv1.Source{Kind: &builderv1.Source_Archive{Archive: &builderv1.ArchiveSource{Url: u, Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(archive))}}, RootDir: "src"}
	got, log, err := ask(at)
	if runtime.GOOS == "windows" && err != nil {
		t.Skip("a file:// address has no drive letter here:", err)
	}
	if err != nil || !strings.Contains(log, "unpacking") {
		t.Fatalf("%v, log %q", err, log)
	}
	to := filepath.Join(t.TempDir(), "x")
	if err := untar(bytes.NewReader(got), to, 1<<20, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(to, "src", "a.txt")); err != nil {
		t.Errorf("the whole source has to be in it, and the root directory is the build's: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(work, "builds", "*")); len(left) > 0 {
		t.Errorf("the clone is still there: %v", left)
	}
	at.GetArchive().Digest = "sha256:" + strings.Repeat("0", 64)
	if _, _, err := ask(at); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("another source than the one it asked for: %v", err)
	}
	if _, _, err := ask(nil); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("no source: %v", err)
	}
}
