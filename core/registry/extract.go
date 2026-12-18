package registry

// Reading files out of an image (D121): a function whose source is a build's
// output takes a file or folder of the built image as its code. The layers
// are streamed from the image's registry (the embedded one, or any other with
// registry.mirror.logins) and applied as the OCI image spec says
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

// FileLimits bound what ImageFiles keeps.
type FileLimits struct {
	MaxBytes int // the files together; 0: no limit
	MaxFiles int // 0: no limit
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
		return nil, "", nil, err
	}
	for _, c := range m.Manifests {
		if c.Platform != nil && c.Platform.OS == "linux" && c.Platform.Architecture == arch {
			m.Manifests = nil
			if err := get("/manifests/"+c.Digest, manifestAccept, &m); err != nil {
				return nil, "", nil, err
			}
			break
		}
	}
	if len(m.Manifests) > 0 {
		return nil, "", nil, fmt.Errorf("the image %s has no linux/%s variant", ref, arch)
	}
	workdir := "/"
	if m.Config != nil && m.Config.Digest != "" {
		var cfg struct {
			Config struct {
				WorkingDir string `json:"WorkingDir"`
			} `json:"config"`
		}
		if err := get("/blobs/"+m.Config.Digest, "", &cfg); err != nil {
			return nil, "", nil, err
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
	for _, l := range m.Layers {
		res, err := r.upstream(ctx, up, http.MethodGet, repo, "/blobs/"+l.Digest, nil)
		if err != nil {
			return nil, abs, nil, err
		}
		if res.StatusCode != http.StatusOK {
			err = upstreamErr(up, repo, l.Digest, res)
		} else {
			err = fs.apply(res.Body, l.MediaType)
		}
		_ = res.Body.Close() // read above
		if err != nil {
			return nil, abs, nil, fmt.Errorf("layer %s: %w", l.Digest, err)
		}
	}
	files, err = fs.result()
	return files, abs, fs.skipped, err
}

// layered is the part of an image's filesystem under one path, built layer by layer.
type layered struct {
	root    string
	lim     FileLimits
	files   map[string][]byte // absolute path → content
	size    int
	skipped []string
}

func newLayered(root string, lim FileLimits) *layered {
	return &layered{root: root, lim: lim, files: map[string][]byte{}}
}

func (f *layered) under(p string) bool {
	return f.root == "/" || p == f.root || strings.HasPrefix(p, f.root+"/")
}

// drop removes p and everything below it.
func (f *layered) drop(p string) {
	for k, v := range f.files {
		if k == p || strings.HasPrefix(k, strings.TrimSuffix(p, "/")+"/") {
			f.size -= len(v)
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
		z, err := zstd.NewReader(body)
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
	own := map[string][]byte{}
	var hide []string // whiteouts and opaque directories of this layer
	var opaque []string
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := path.Clean("/" + strings.TrimPrefix(h.Name, "./"))
		base, parent := path.Base(name), path.Dir(name)
		switch {
		case base == ".wh..wh..opq":
			opaque = append(opaque, parent)
			continue
		case strings.HasPrefix(base, ".wh."):
			hide = append(hide, path.Join(parent, strings.TrimPrefix(base, ".wh.")))
			continue
		}
		if !f.under(name) && !strings.HasPrefix(f.root, name+"/") {
			continue
		}
		switch h.Typeflag {
		case tar.TypeReg:
			if !f.under(name) {
				hide = append(hide, name) // a file replaces a directory on the way to root
				continue
			}
			if f.lim.MaxFiles > 0 && len(own)+len(f.files) >= f.lim.MaxFiles && f.files[name] == nil && own[name] == nil {
				return fmt.Errorf("%w: more than %d files under %s", ErrTooLarge, f.lim.MaxFiles, f.root)
			}
			budget := int64(1 << 62)
			if f.lim.MaxBytes > 0 {
				budget = int64(f.lim.MaxBytes-f.size) + 1
			}
			b, err := io.ReadAll(io.LimitReader(tr, max(budget, 1)))
			if err != nil {
				return err
			}
			if f.lim.MaxBytes > 0 && f.size+len(b) > f.lim.MaxBytes {
				return fmt.Errorf("%w: the files under %s add up to more than %d bytes", ErrTooLarge, f.root, f.lim.MaxBytes)
			}
			own[name] = b
		case tar.TypeSymlink, tar.TypeLink:
			if f.under(name) {
				f.skipped = append(f.skipped, name)
			}
		}
	}
	for _, d := range opaque {
		f.drop(d + "/")
	}
	for _, p := range hide {
		f.drop(p)
	}
	for k, v := range own {
		f.drop(k + "/") // a file replaces a directory of the same name
		if old, ok := f.files[k]; ok {
			f.size -= len(old)
		}
		f.files[k] = v
		f.size += len(v)
	}
	if f.lim.MaxBytes > 0 && f.size > f.lim.MaxBytes {
		return fmt.Errorf("%w: the files under %s add up to more than %d bytes", ErrTooLarge, f.root, f.lim.MaxBytes)
	}
	return nil
}

// result is the files relative to the root, sorted (a single file: its base name).
func (f *layered) result() ([]ImageFile, error) {
	if b, ok := f.files[f.root]; ok {
		return []ImageFile{{Path: path.Base(f.root), Content: b}}, nil
	}
	if len(f.files) == 0 {
		return nil, fmt.Errorf("%w: nothing at %s", ErrNoSuchPath, f.root)
	}
	out := make([]ImageFile, 0, len(f.files))
	for k, v := range f.files {
		out = append(out, ImageFile{Path: strings.TrimPrefix(strings.TrimPrefix(k, f.root), "/"), Content: v})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}
