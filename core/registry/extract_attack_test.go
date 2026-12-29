package registry

// Attacks by an image: Kild reads the layers of whatever a service runs, to look for source maps (D384).

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

const layerType = "application/vnd.oci.image.layer.v1.tar+gzip"

// TestAttackLinks: nobody who asks for some files only wants to know the links. An image may have millions, each with a
// name of up to a megabyte, and a megabyte of one letter is a kilobyte of the layer.
func TestAttackLinks(t *testing.T) {
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	w := tar.NewWriter(z)
	for i := range 1003 {
		name := fmt.Sprintf("app/%d", i)
		if i >= 1000 {
			name += strings.Repeat("/a", 500_000)
		}
		if err := w.WriteHeader(&tar.Header{Name: name, Linkname: "x", Typeflag: tar.TypeSymlink}); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(w.Close(), z.Close()); err != nil {
		t.Fatal(err)
	}
	size, held := b.Len(), 0
	fs := newLayered("/", FileLimits{MaxFiles: 10, Only: func(string) bool { return false }})
	err := fs.apply(&b, layerType)
	for _, name := range fs.skipped {
		held += len(name)
	}
	if err != nil || len(fs.skipped) > 10 {
		t.Errorf("a layer of %d bytes: %d links with %d bytes are kept in memory, %v", size, len(fs.skipped), held, err)
	}
}

// TestAttackWhiteouts: what a layer takes away is looked up, not compared with every file there is.
func TestAttackWhiteouts(t *testing.T) {
	var gone [][2]string
	for i := range 2000 {
		gone = append(gone, [2]string{fmt.Sprintf("app/dist/assets/.wh.old-%d", i), ""})
	}
	remove := func(files int) time.Duration {
		fs := newLayered("/", FileLimits{Only: func(string) bool { return true }})
		for i := range files {
			fs.files[fmt.Sprintf("/app/dist/assets/chunk-%d.js.map", i)] = layerFile{n: 1} // of the layers below
		}
		b := layer(t, gone...)
		start := time.Now()
		if err := fs.apply(b, layerType); err != nil || len(fs.files) != files {
			t.Fatal(len(fs.files), err)
		}
		return time.Since(start)
	}
	remove(1)            // whatever is only slow once
	const files = 10_000 // Kild takes up to 20 000 out of an image
	if one, all := min(remove(1), remove(1), remove(1)), min(remove(files), remove(files)); all > 10*one {
		t.Errorf("a layer that takes %d files away takes %v over one file, and %v over %d", len(gone), one, all, files)
	}
}

// TestAttackWindow: how much memory it takes to unpack a layer is not for the layer to say.
func TestAttackWindow(t *testing.T) {
	var b bytes.Buffer
	z, err := zstd.NewWriter(&b, zstd.WithWindowSize(zstd.MaxWindowSize), zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	w := tar.NewWriter(z)
	if err := w.WriteHeader(&tar.Header{Name: "a", Size: 40 << 20, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	_, err = w.Write(make([]byte, 40<<20))
	if err = errors.Join(err, w.Close(), z.Close()); err != nil {
		t.Fatal(err)
	}
	size := b.Len()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err = newLayered("/", FileLimits{Only: func(string) bool { return false }}).apply(&b, "application/vnd.oci.image.layer.v1.tar+zstd")
	runtime.ReadMemStats(&after)
	if n := (after.TotalAlloc - before.TotalAlloc) >> 20; n > 100 { // refused would be fine too
		t.Errorf("a layer of %d bytes, unpacked 40 MB, takes %d MB, %v", size, n, err)
	}
}
