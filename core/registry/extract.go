package registry

// Reading files out of an image (D121): a function whose source is a build's
// output takes a file or folder of the built image as its code. The layers
// are streamed from the image's registry (the embedded one, or any other with
// the login of the image's project) and applied as the OCI image spec says
// (https://github.com/opencontainers/image-spec/blob/main/layer.md):
// whiteouts and opaque whiteouts hide what lower layers had, a later layer's
// file replaces an earlier one. Only files under the asked path are kept in
// memory, so a large base image costs network, not memory.

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strings"

	"github.com/klauspost/compress/zstd"

	"github.com/lu2000luk/kild/core/config"
)

// ImageFile is one regular file read out of an image.
type ImageFile struct {
	Path    string // relative to the asked path (a single file: its base name)
	Content []byte
}

// ImageRef is one regular file ImageFilesTo stored: the reference its sink returned.
type ImageRef struct {
	Path string // relative to the asked path (a single file: its base name)
	Ref  string
	Size int64
}

// Sink stores one file's content (read to the end) and returns a reference
// to it: ImageFilesTo keeps references, not bytes, so a large folder costs
// disk, not memory. A file a later layer replaces was stored anyway; the
// caller's store drops what nothing references.
type Sink func(r io.Reader) (ref string, size int64, err error)

// FileLimits bound what ImageFiles keeps.
type FileLimits struct {
	MaxBytes int                   // the files together; 0: no limit
	MaxFiles int                   // 0: no limit
	Only     func(abs string) bool // set: the files it is false for are stepped over and count for nothing
}

// Errors ImageFiles wraps, for callers that explain them.
var (
	ErrNoSuchPath = errors.New("no such path in the image")
	ErrTooLarge   = errors.New("over the limit")
)

// ImageFiles reads the file or folder at dir of image ref (for a
// multi-platform image, the linux/arch one). A relative dir is relative to
// the image's working directory. It returns the files and the absolute path
// they were read from. Symbolic links and hard links are skipped and listed
// in skipped, so the caller can say so.
func (r *Registry) ImageFiles(ctx context.Context, ref, dir, arch string, lim FileLimits) (files []ImageFile, abs string, skipped []string, err error) {
	fs, abs, err := r.imageLayers(ctx, ref, dir, arch, lim, nil)
	if err != nil {
		return nil, abs, nil, err
	}
	files, err = fs.result()
	return files, abs, fs.skipped, err
}

// ImageFilesTo is ImageFiles for large folders (a static site's build
// output, D208): each file is handed to sink as it is read.
func (r *Registry) ImageFilesTo(ctx context.Context, ref, dir, arch string, lim FileLimits, sink Sink) (files []ImageRef, abs string, skipped []string, err error) {
	fs, abs, err := r.imageLayers(ctx, ref, dir, arch, lim, sink)
	if err != nil {
		return nil, abs, nil, err
	}
	files, err = fs.refs()
	return files, abs, fs.skipped, err
}

// imageLayers applies the image's layers under dir.
func (r *Registry) imageLayers(ctx context.Context, ref, dir, arch string, lim FileLimits, sink Sink) (_ *layered, abs string, err error) {
	up, repo, tag := r.remoteUpstream(ref)
	if _, dg, ok := strings.Cut(ref, "@"); ok {
		tag = dg
	}
	max := int64(setManifestMax.Get(r.cfg, config.Instance))
	get := func(p, accept string, v any) error {
		hdr := http.Header{}
		if accept != "" {
			hdr.Set("Accept", accept)
		}
		res, err := r.upstream(ctx, up, http.MethodGet, repo, p, hdr)
		if err != nil {
			return err
		}
		defer func() { _ = res.Body.Close() }() // read below
		if res.StatusCode != http.StatusOK {
			return upstreamErr(up, repo, tag, res)
		}
		return json.NewDecoder(io.LimitReader(res.Body, max)).Decode(v)
	}
	type desc struct {
		MediaType string `json:"mediaType"`
		Digest    string `json:"digest"`
	}
	var m struct {
		Config    *desc  `json:"config"`
		Layers    []desc `json:"layers"`
		Manifests []struct {
			Digest   string `json:"digest"`
			Platform *struct {
				OS           string `json:"os"`
				Architecture string `json:"architecture"`
			} `json:"platform"`
		} `json:"manifests"`
	}
	if err := get("/manifests/"+tag, manifestAccept, &m); err != nil {
		return nil, "", err
	}
	for _, c := range m.Manifests {
		if c.Platform != nil && c.Platform.OS == "linux" && c.Platform.Architecture == arch {
			m.Manifests = nil
			if err := get("/manifests/"+c.Digest, manifestAccept, &m); err != nil {
				return nil, "", err
			}
			break
		}
	}
	if len(m.Manifests) > 0 {
		return nil, "", fmt.Errorf("the image %s has no linux/%s variant", ref, arch)
	}
	workdir := "/"
	if m.Config != nil && m.Config.Digest != "" {
		var cfg struct {
			Config struct {
				WorkingDir string `json:"WorkingDir"`
			} `json:"config"`
		}
		if err := get("/blobs/"+m.Config.Digest, "", &cfg); err != nil {
			return nil, "", err
		}
		if cfg.Config.WorkingDir != "" {
			workdir = cfg.Config.WorkingDir
		}
	}
	abs = dir
	if !strings.HasPrefix(abs, "/") {
		abs = path.Join(workdir, abs)
	}
	abs = path.Clean("/" + abs)
	fs := newLayered(abs, lim)
	fs.sink, fs.stop = sink, ctx.Err
	for _, l := range m.Layers {
		res, err := r.upstream(ctx, up, http.MethodGet, repo, "/blobs/"+l.Digest, nil)
		if err != nil {
			return nil, abs, err
		}
		if res.StatusCode != http.StatusOK {
			err = upstreamErr(up, repo, l.Digest, res)
		} else {
			err = fs.apply(res.Body, l.MediaType)
		}
		_ = res.Body.Close() // read above
		if err != nil {
			return nil, abs, fmt.Errorf("layer %s: %w", l.Digest, err)
		}
	}
	return fs, abs, nil
}

// layered is the part of an image's filesystem under one path, built layer by layer.
type layered struct {
	root    string
	lim     FileLimits
	files   map[string]layerFile // absolute path → content
	size    int
	skipped []string
	sink    Sink         // set: contents go to it, files hold references
	stop    func() error // set: asked before each entry, so that a small layer with very much in it ends in time
}

// layerFile is a file's content, or the sink's reference to it.
type layerFile struct {
	b   []byte
	ref string
	n   int
}

func newLayered(root string, lim FileLimits) *layered {
	return &layered{root: root, lim: lim, files: map[string]layerFile{}}
}

func (f *layered) under(p string) bool {
	return f.root == "/" || p == f.root || strings.HasPrefix(p, f.root+"/")
}

// maxPath is the longest path of a file: Linux has none longer than 4095. A layer can name longer ones, of up to
// a megabyte each, that nobody could unpack.
const maxPath = 4096

// maxWindow is how far back a zstd layer may reach, and so what unpacking it holds in memory: what zstd itself
// takes without being told to take more.
const maxWindow = 128 << 20

// parents calls f with every folder that p is in, the nearest first, until it says stop.
func parents(p string, f func(string) (stop bool)) {
	for p != "/" {
		if p = path.Dir(p); f(p) {
			return
		}
	}
}

// remove drops the files that are in gone, or below something in gone or in emptied: one go over them all.
func (f *layered) remove(gone, emptied map[string]bool) {
	if len(gone)+len(emptied) == 0 {
		return
	}
	for k, v := range f.files {
		out := gone[k]
		if !out {
			parents(k, func(d string) bool { out = gone[d] || emptied[d]; return out })
		}
		if out {
			f.size -= v.n
			delete(f.files, k)
		}
	}
}

// apply reads one layer (tar, optionally gzip or zstd compressed). Whiteouts
// hide lower layers only, so they are applied before the layer's own files.
func (f *layered) apply(body io.Reader, mediaType string) error {
	rd := body
	switch {
	case strings.Contains(mediaType, "zstd"):
		z, err := zstd.NewReader(body, zstd.WithDecoderMaxWindow(maxWindow), zstd.WithDecoderLowmem(true), zstd.WithDecoderConcurrency(1))
		if err != nil {
			return err
		}
		defer z.Close()
		rd = z
	case strings.Contains(mediaType, "gzip"), mediaType == "":
		g, err := gzip.NewReader(body)
		if err != nil {
			return err
		}
		defer func() { _ = g.Close() }() // read-only
		rd = g
	}
	tr := tar.NewReader(rd)
	own := map[string]layerFile{}
	gone, emptied := map[string]bool{}, map[string]bool{} // by whiteouts, and by opaque directories and files that replace one
	var below map[string]bool                             // the files of the layers below and their folders: only of those is a whiteout worth keeping
	known := func(p string) bool {
		if below == nil {
			below = map[string]bool{}
			for k := range f.files {
				below[k] = true
				parents(k, func(d string) bool { had := below[d]; below[d] = true; return had })
			}
		}
		return below[p]
	}
	for {
		if f.stop != nil {
			if err := f.stop(); err != nil {
				return err
			}
		}
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if len(h.Name) > maxPath {
			continue
		}
		name := path.Clean("/" + strings.TrimPrefix(h.Name, "./"))
		base, parent := path.Base(name), path.Dir(name)
		switch {
		case base == ".wh..wh..opq":
			if known(parent) {
				emptied[parent] = true
			}
			continue
		case strings.HasPrefix(base, ".wh."):
			if p := path.Join(parent, strings.TrimPrefix(base, ".wh.")); known(p) {
				gone[p] = true
			}
			continue
		}
		if !f.under(name) && !strings.HasPrefix(f.root, name+"/") {
			continue
		}
		switch h.Typeflag {
		case tar.TypeReg:
			if !f.under(name) {
				if known(name) { // a file replaces a directory on the way to root
					gone[name] = true
				}
				continue
			}
			if f.lim.Only != nil && !f.lim.Only(name) {
				continue
			}
			_, had := f.files[name]
			_, mine := own[name]
			if f.lim.MaxFiles > 0 && len(own)+len(f.files) >= f.lim.MaxFiles && !had && !mine {
				return fmt.Errorf("%w: more than %d files under %s", ErrTooLarge, f.lim.MaxFiles, f.root)
			}
			budget := int64(1 << 62)
			if f.lim.MaxBytes > 0 {
				budget = int64(f.lim.MaxBytes-f.size) + 1
			}
			var lf layerFile
			if f.sink != nil {
				ref, n, err := f.sink(io.LimitReader(tr, max(budget, 1)))
				if err != nil {
					return err
				}
				lf = layerFile{ref: ref, n: int(n)}
			} else {
				b, err := io.ReadAll(io.LimitReader(tr, max(budget, 1)))
				if err != nil {
					return err
				}
				lf = layerFile{b: b, n: len(b)}
			}
			if f.lim.MaxBytes > 0 && f.size+lf.n > f.lim.MaxBytes {
				return fmt.Errorf("%w: the files under %s add up to more than %d bytes", ErrTooLarge, f.root, f.lim.MaxBytes)
			}
			own[name] = lf
		case tar.TypeSymlink, tar.TypeLink:
			if f.under(name) && f.lim.Only == nil { // who asks for some files only is not told
				f.skipped = append(f.skipped, name)
			}
		}
	}
	for k := range own { // a file replaces a directory of the same name
		if known(k) {
			emptied[k] = true
		}
	}
	f.remove(gone, emptied)
	for k, v := range own {
		if old, ok := f.files[k]; ok {
			f.size -= old.n
		}
		f.files[k] = v
		f.size += v.n
	}
	if f.lim.MaxBytes > 0 && f.size > f.lim.MaxBytes {
		return fmt.Errorf("%w: the files under %s add up to more than %d bytes", ErrTooLarge, f.root, f.lim.MaxBytes)
	}
	return nil
}

// result is the files relative to the root, sorted (a single file: its base name).
func (f *layered) result() ([]ImageFile, error) {
	if b, ok := f.files[f.root]; ok {
		return []ImageFile{{Path: path.Base(f.root), Content: b.b}}, nil
	}
	if len(f.files) == 0 {
		return nil, fmt.Errorf("%w: nothing at %s", ErrNoSuchPath, f.root)
	}
	out := make([]ImageFile, 0, len(f.files))
	for k, v := range f.files {
		out = append(out, ImageFile{Path: strings.TrimPrefix(strings.TrimPrefix(k, f.root), "/"), Content: v.b})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// refs is result for a sink: the references, sorted by path.
func (f *layered) refs() ([]ImageRef, error) {
	if v, ok := f.files[f.root]; ok {
		return []ImageRef{{Path: path.Base(f.root), Ref: v.ref, Size: int64(v.n)}}, nil
	}
	if len(f.files) == 0 {
		return nil, fmt.Errorf("%w: nothing at %s", ErrNoSuchPath, f.root)
	}
	out := make([]ImageRef, 0, len(f.files))
	for k, v := range f.files {
		out = append(out, ImageRef{Path: strings.TrimPrefix(strings.TrimPrefix(k, f.root), "/"), Ref: v.ref, Size: int64(v.n)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}
