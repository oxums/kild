package registry

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"strings"
	"testing"
)

// layer is a gzip tar of name → content ("" for whiteout markers).
func layer(t *testing.T, entries ...[2]string) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: e[0], Mode: 0o644, Size: int64(len(e[1])), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e[1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf
}

func TestLayeredAppliesWhiteouts(t *testing.T) {
	const gz = "application/vnd.oci.image.layer.v1.tar+gzip"
	fs := newLayered("/app/dist", FileLimits{})
	for _, l := range []*bytes.Buffer{
		layer(t, [2]string{"app/dist/worker.js", "v1"}, [2]string{"app/dist/old.js", "old"}, [2]string{"app/dist/sub/a.js", "a"}, [2]string{"app/src/x.ts", "src"}),
		layer(t, [2]string{"app/dist/.wh.old.js", ""}, [2]string{"app/dist/worker.js", "v2"}),
		layer(t, [2]string{"app/dist/sub/.wh..wh..opq", ""}, [2]string{"app/dist/sub/b.js", "b"}),
	} {
		if err := fs.apply(l, gz); err != nil {
			t.Fatal(err)
		}
	}
	got, err := fs.result()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"sub/b.js": "b", "worker.js": "v2"}
	if len(got) != len(want) {
		t.Fatalf("files %+v, want %v", got, want)
	}
	for _, f := range got {
		if want[f.Path] != string(f.Content) {
			t.Errorf("%s = %q, want %q", f.Path, f.Content, want[f.Path])
		}
	}
}

func TestLayeredSingleFileAndLimits(t *testing.T) {
	const gz = "application/vnd.docker.image.rootfs.diff.tar.gzip"
	fs := newLayered("/kild-function/hello.ts", FileLimits{})
	if err := fs.apply(layer(t, [2]string{"kild-function/hello.ts", "export default {}"}), gz); err != nil {
		t.Fatal(err)
	}
	if got, err := fs.result(); err != nil || len(got) != 1 || got[0].Path != "hello.ts" {
		t.Fatalf("single file: %+v %v", got, err)
	}
	if _, err := newLayered("/missing", FileLimits{}).result(); !errors.Is(err, ErrNoSuchPath) {
		t.Errorf("a missing path: %v", err)
	}
	big := newLayered("/d", FileLimits{MaxBytes: 4})
	if err := big.apply(layer(t, [2]string{"d/a", "123"}, [2]string{"d/b", "45"}), gz); !errors.Is(err, ErrTooLarge) {
		t.Errorf("over max bytes: %v", err)
	}
	many := newLayered("/d", FileLimits{MaxFiles: 1})
	if err := many.apply(layer(t, [2]string{"d/a", "1"}, [2]string{"d/b", "2"}), gz); !errors.Is(err, ErrTooLarge) {
		t.Errorf("over max files: %v", err)
	}
}

// A sink receives each file as it is read; later layers win and limits hold (D208).
// Only what is wanted is kept and counted, and a later layer still takes it away.
func TestLayeredOnly(t *testing.T) {
	const gz = "application/vnd.oci.image.layer.v1.tar+gzip"
	fs := newLayered("/", FileLimits{MaxFiles: 2, Only: func(p string) bool { return strings.HasSuffix(p, ".map") }})
	for _, l := range []*bytes.Buffer{
		layer(t, [2]string{"app/a.js", "x"}, [2]string{"app/a.js.map", "a"}, [2]string{"etc/passwd", "x"}, [2]string{"app/b.js.map", "b"}),
		layer(t, [2]string{"app/.wh.b.js.map", ""}, [2]string{"app/c.js", "x"}),
	} {
		if err := fs.apply(l, gz); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := fs.result(); err != nil || len(got) != 1 || got[0].Path != "app/a.js.map" {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestLayeredSink(t *testing.T) {
	const gz = "application/vnd.oci.image.layer.v1.tar+gzip"
	var stored []string
	fs := newLayered("/kild-static", FileLimits{MaxBytes: 10})
	fs.sink = func(r io.Reader) (string, int64, error) {
		b, err := io.ReadAll(r)
		stored = append(stored, string(b))
		return "ref:" + string(b), int64(len(b)), err
	}
	for _, l := range []*bytes.Buffer{
		layer(t, [2]string{"kild-static/index.html", "v1"}, [2]string{"other/x", "no"}),
		layer(t, [2]string{"kild-static/index.html", "v2"}, [2]string{"kild-static/a/b.css", "css"}),
	} {
		if err := fs.apply(l, gz); err != nil {
			t.Fatal(err)
		}
	}
	got, err := fs.refs()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != (ImageRef{Path: "a/b.css", Ref: "ref:css", Size: 3}) || got[1] != (ImageRef{Path: "index.html", Ref: "ref:v2", Size: 2}) {
		t.Fatalf("refs = %+v", got)
	}
	if len(stored) != 3 {
		t.Fatalf("stored %v, want the three files under the path", stored)
	}
	if err := fs.apply(layer(t, [2]string{"kild-static/big", "0123456789"}), gz); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("over the byte limit: err = %v", err)
	}
}
