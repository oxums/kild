package artifact

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// Archive kinds ImageArchive reports.
const (
	ArchiveOCI    = "oci"    // an OCI image layout (also what docker save writes since Docker 25)
	ArchiveDocker = "docker" // docker save's manifest.json and layer tars
)

type dockerEntry struct {
	Config   string
	RepoTags []string
	Layers   []string
}

// ImageArchive reports whether an unpacked tree is an image archive.
func ImageArchive(dir string) string {
	if _, err := os.Stat(filepath.Join(dir, ocispec.ImageLayoutFile)); err == nil {
		if _, err := os.Stat(filepath.Join(dir, "index.json")); err == nil {
			return ArchiveOCI
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "manifest.json")); err == nil {
		var dm []dockerEntry
		if json.Unmarshal(b, &dm) == nil && len(dm) > 0 && dm[0].Config != "" && len(dm[0].Layers) > 0 {
			return ArchiveDocker
		}
	}
	return ""
}

// PushArchive pushes an image archive as it is, for one platform.
func (r *Registry) PushArchive(ctx context.Context, dir string, p Platform, target Repo, tag string, log func(string)) (*Image, error) {
	if ImageArchive(dir) == ArchiveOCI {
		return r.pushOCI(ctx, dir, p, target, tag)
	}
	return r.pushDocker(ctx, dir, p, target, tag, log)
}

func local(dir, rel string) (string, error) {
	if !filepath.IsLocal(filepath.FromSlash(rel)) {
		return "", fmt.Errorf("the image archive names %q, outside the archive", rel)
	}
	return filepath.Join(dir, filepath.FromSlash(rel)), nil
}

func blobPath(dir string, d digest.Digest) (string, error) {
	if err := d.Validate(); err != nil {
		return "", fmt.Errorf("the image archive has a bad digest %q: %w", d, err)
	}
	return filepath.Join(dir, "blobs", d.Algorithm().String(), d.Encoded()), nil
}

func readBlob(dir string, d digest.Digest) ([]byte, error) {
	p, err := blobPath(dir, d)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, fmt.Errorf("the image archive is missing blob %s: %w", d, err)
	}
	if digest.FromBytes(b) != d {
		return nil, fmt.Errorf("blob %s in the image archive does not match its digest", d)
	}
	return b, nil
}

// pickManifest walks an OCI index (nested ones too) to the manifest for p.
func pickManifest(dir string, idx ocispec.Index, p Platform, depth int) (*ocispec.Descriptor, error) {
	if depth > 4 {
		return nil, errors.New("the image archive's indexes nest too deeply")
	}
	var only *ocispec.Descriptor
	n := 0
	for i, d := range idx.Manifests {
		if isIndex(d.MediaType) {
			b, err := readBlob(dir, d.Digest)
			if err != nil {
				return nil, err
			}
			var sub ocispec.Index
			if err := json.Unmarshal(b, &sub); err != nil {
				return nil, err
			}
			if m, err := pickManifest(dir, sub, p, depth+1); err == nil {
				return m, nil
			}
			continue
		}
		if d.Platform != nil && d.Platform.OS == "unknown" {
			continue // attestations
		}
		if p.matches(d.Platform) {
			return &idx.Manifests[i], nil
		}
		if d.Platform == nil {
			only = &idx.Manifests[i]
			n++
		}
	}
	if n == 1 {
		return only, nil // checked against the config's architecture by the caller
	}
	return nil, fmt.Errorf("the image archive has no %s image", p)
}

func checkArch(cfg ocispec.Image, p Platform) error {
	if cfg.Architecture != "" && cfg.Architecture != p.Arch {
		return fmt.Errorf("the image archive holds a %s/%s image, but the service runs on %s: build the image for %s in the workflow (docker buildx build --platform %s)", cfg.OS, cfg.Architecture, p, p, p)
	}
	return nil
}

func (r *Registry) pushFile(ctx context.Context, target Repo, path string, d digest.Digest, size int64) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return r.PutBlob(ctx, target, d, size, f)
}

func (r *Registry) pushOCI(ctx context.Context, dir string, p Platform, target Repo, tag string) (*Image, error) {
	b, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		return nil, err
	}
	var idx ocispec.Index
	if err := json.Unmarshal(b, &idx); err != nil {
		return nil, fmt.Errorf("read the image archive's index.json: %w", err)
	}
	desc, err := pickManifest(dir, idx, p, 0)
	if err != nil {
		return nil, err
	}
	body, err := readBlob(dir, desc.Digest)
	if err != nil {
		return nil, err
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, fmt.Errorf("read the archive's image manifest: %w", err)
	}
	cfgBytes, err := readBlob(dir, m.Config.Digest)
	if err != nil {
		return nil, err
	}
	var cfg ocispec.Image
	if err := json.Unmarshal(cfgBytes, &cfg); err != nil {
		return nil, fmt.Errorf("read the archive's image config: %w", err)
	}
	if err := checkArch(cfg, p); err != nil {
		return nil, err
	}
	size := int64(len(body))
	for _, d := range append([]ocispec.Descriptor{m.Config}, m.Layers...) {
		path, err := blobPath(dir, d.Digest)
		if err != nil {
			return nil, err
		}
		if err := r.pushFile(ctx, target, path, d.Digest, d.Size); err != nil {
			return nil, err
		}
		size += d.Size
	}
	mt := m.MediaType
	if mt == "" {
		mt = desc.MediaType
	}
	if mt == "" {
		mt = ocispec.MediaTypeImageManifest
	}
	dg, err := r.PutManifest(ctx, target, tag, mt, body)
	if err != nil {
		return nil, err
	}
	img := describe(cfg, p)
	img.Digest, img.Size = dg, size
	return img, nil
}

// hashFile returns a file's digest and size, and whether it is gzip.
func hashFile(path string) (digest.Digest, int64, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, false, err
	}
	defer func() { _ = f.Close() }()
	br := bufio.NewReader(f)
	magic, _ := br.Peek(2)
	gz := len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b
	h := sha256.New()
	n, err := io.Copy(h, br)
	return digest.NewDigest(digest.SHA256, h), n, gz, err
}

func (r *Registry) pushDocker(ctx context.Context, dir string, p Platform, target Repo, tag string, log func(string)) (*Image, error) {
	b, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return nil, err
	}
	var dm []dockerEntry
	if err := json.Unmarshal(b, &dm); err != nil || len(dm) == 0 {
		return nil, fmt.Errorf("read the image archive's manifest.json: %v", err)
	}
	if len(dm) > 1 {
		log(fmt.Sprintf("the image archive holds %d images; pushing the first (%s). Save one image per artifact to choose", len(dm), strings.Join(dm[0].RepoTags, ", ")))
	}
	e := dm[0]
	cfgPath, err := local(dir, e.Config)
	if err != nil {
		return nil, err
	}
	cfgBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil, fmt.Errorf("the image archive is missing its config %s: %w", e.Config, err)
	}
	var cfg ocispec.Image
	if err := json.Unmarshal(cfgBytes, &cfg); err != nil {
		return nil, fmt.Errorf("read the archive's image config: %w", err)
	}
	if err := checkArch(cfg, p); err != nil {
		return nil, err
	}
	cfgDesc := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageConfig, Digest: digest.FromBytes(cfgBytes), Size: int64(len(cfgBytes))}
	if err := r.pushFile(ctx, target, cfgPath, cfgDesc.Digest, cfgDesc.Size); err != nil {
		return nil, err
	}
	m := ocispec.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest, Config: cfgDesc}
	size := cfgDesc.Size
	for _, l := range e.Layers {
		path, err := local(dir, l)
		if err != nil {
			return nil, err
		}
		d, n, gz, err := hashFile(path)
		if err != nil {
			return nil, fmt.Errorf("the image archive is missing layer %s: %w", l, err)
		}
		mt := ocispec.MediaTypeImageLayer
		if gz {
			mt = ocispec.MediaTypeImageLayerGzip
		}
		if err := r.pushFile(ctx, target, path, d, n); err != nil {
			return nil, err
		}
		m.Layers = append(m.Layers, ocispec.Descriptor{MediaType: mt, Digest: d, Size: n})
		size += n
	}
	body, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	dg, err := r.PutManifest(ctx, target, tag, m.MediaType, body)
	if err != nil {
		return nil, err
	}
	img := describe(cfg, p)
	img.Digest, img.Size = dg, size+int64(len(body))
	return img, nil
}
