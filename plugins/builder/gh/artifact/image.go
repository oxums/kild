package artifact

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// Spec is an image to assemble: the artifact under AppDir on a base image.
type Spec struct {
	Base       string // image reference, Docker-style ("debian:bookworm-slim")
	Mirror     string // path prefix of Kild's pull-through mirror on Target's registry; empty: pull upstream
	Platform   Platform
	Tree       *Tree
	AppDir     string // "/app"
	Executable string // slash path inside Tree
	Args       []string
	Port       uint32
	Labels     map[string]string
	Created    time.Time // image and file times, so one run always gives one digest
	Target     Repo
	Tag        string
	TempDir    string
	Log        func(string)
}

// Image is what was pushed.
type Image struct {
	Digest     digest.Digest
	Size       int64
	Entrypoint []string
	Cmd        []string
	User       string
	Ports      []uint32
	Platform   string
}

// StartCommand is the entrypoint and command as one shell-quoted line.
func (i *Image) StartCommand() string { return ShellJoin(append(slices.Clone(i.Entrypoint), i.Cmd...)) }

// Assemble builds and pushes the image. The base comes from Kild's mirror on
// the target registry when it has it (layers are mounted, not copied), else
// from its upstream registry.
func (r *Registry) Assemble(ctx context.Context, s Spec) (*Image, error) {
	host, name, ref, err := ParseRef(s.Base)
	if err != nil {
		return nil, fmt.Errorf("base image: %w. Fix the baseImage setting", err)
	}
	src := Repo{APIHost(host), name}
	var man *ocispec.Manifest
	var mt string
	if s.Mirror != "" {
		mirror := Repo{s.Target.Host, strings.Trim(s.Mirror, "/") + "/" + host + "/" + name}
		if man, mt, err = r.ResolvePlatform(ctx, mirror, ref, s.Platform); err == nil {
			src = mirror
			s.Log("base image " + s.Base + " from Kild's mirror " + mirror.String())
		} else {
			s.Log(fmt.Sprintf("base image %s is not in Kild's mirror (%v); pulling it from %s", s.Base, err, src.Host))
		}
	}
	if man == nil {
		if man, mt, err = r.ResolvePlatform(ctx, src, ref, s.Platform); err != nil {
			return nil, fmt.Errorf("pull the base image %s: %w. Check the name and this host's internet access, or set baseImage to an image in a reachable registry", s.Base, err)
		}
		s.Log("base image " + s.Base + " from " + src.Host)
	}
	var cfg ocispec.Image
	if err := r.BlobJSON(ctx, src, man.Config.Digest, &cfg); err != nil {
		return nil, fmt.Errorf("read the base image's config: %w", err)
	}
	if cfg.Architecture != "" && cfg.Architecture != s.Platform.Arch {
		return nil, fmt.Errorf("the base image %s is built for %s/%s, not %s: choose a base for %s with baseImage", s.Base, cfg.OS, cfg.Architecture, s.Platform, s.Platform)
	}

	lf, err := writeLayer(s)
	if err != nil {
		return nil, fmt.Errorf("pack the artifact into a layer: %w", err)
	}
	defer func() { _ = os.Remove(lf.path) }()

	mounted := 0
	for _, l := range man.Layers {
		m, err := r.CopyBlob(ctx, src, s.Target, l)
		if err != nil {
			return nil, fmt.Errorf("copy base layer %s to %s: %w", short(l.Digest), s.Target, err)
		}
		if m {
			mounted++
		}
	}
	s.Log(fmt.Sprintf("base layers: %d mounted, %d copied", mounted, len(man.Layers)-mounted))
	f, err := os.Open(lf.path)
	if err != nil {
		return nil, err
	}
	err = r.PutBlob(ctx, s.Target, lf.digest, lf.size, f)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("push the artifact layer: %w", err)
	}
	s.Log(fmt.Sprintf("artifact layer %s (%s)", short(lf.digest), HumanSize(lf.size)))

	created := s.Created.UTC().Truncate(time.Second)
	// shortcut: decoding into ocispec.Image drops Docker-only config fields (Healthcheck, OnBuild); keep them via a raw map if bases need them.
	c := &cfg.Config
	c.Entrypoint, c.Cmd, c.WorkingDir = append([]string{path.Join(s.AppDir, s.Executable)}, s.Args...), nil, s.AppDir
	if s.Port > 0 {
		if c.ExposedPorts == nil {
			c.ExposedPorts = map[string]struct{}{}
		}
		c.ExposedPorts[strconv.Itoa(int(s.Port))+"/tcp"] = struct{}{}
		c.Env = setEnv(c.Env, "PORT", strconv.Itoa(int(s.Port)))
	}
	if len(s.Labels) > 0 {
		if c.Labels == nil {
			c.Labels = map[string]string{}
		}
		maps.Copy(c.Labels, s.Labels)
	}
	cfg.Created = &created
	cfg.OS, cfg.Architecture = s.Platform.OS, s.Platform.Arch
	if s.Platform.Variant != "" {
		cfg.Variant = s.Platform.Variant
	}
	cfg.RootFS.Type = "layers"
	cfg.RootFS.DiffIDs = append(cfg.RootFS.DiffIDs, lf.diffID)
	cfg.History = append(cfg.History, ocispec.History{Created: &created, CreatedBy: "kild: COPY artifact " + s.AppDir, Comment: "assembled from a CI artifact"})

	cfgMT, layerMT := ocispec.MediaTypeImageConfig, ocispec.MediaTypeImageLayerGzip
	if mt == DockerManifest {
		cfgMT, layerMT = DockerConfig, DockerLayerGzip
	}
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	cfgDesc := ocispec.Descriptor{MediaType: cfgMT, Digest: digest.FromBytes(cfgBytes), Size: int64(len(cfgBytes))}
	if err := r.PutBlob(ctx, s.Target, cfgDesc.Digest, cfgDesc.Size, bytes.NewReader(cfgBytes)); err != nil {
		return nil, fmt.Errorf("push the image config: %w", err)
	}
	out := ocispec.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: mt, Config: cfgDesc,
		Layers: append(slices.Clone(man.Layers), ocispec.Descriptor{MediaType: layerMT, Digest: lf.digest, Size: lf.size})}
	body, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	d, err := r.PutManifest(ctx, s.Target, s.Tag, mt, body)
	if err != nil {
		return nil, err
	}
	img := describe(cfg, s.Platform)
	img.Digest = d
	img.Size = int64(len(body)) + cfgDesc.Size
	for _, l := range out.Layers {
		img.Size += l.Size
	}
	return img, nil
}

func describe(cfg ocispec.Image, p Platform) *Image {
	img := &Image{Entrypoint: cfg.Config.Entrypoint, Cmd: cfg.Config.Cmd, User: cfg.Config.User, Platform: p.String()}
	for port := range cfg.Config.ExposedPorts {
		n, _, _ := strings.Cut(port, "/")
		if v, err := strconv.ParseUint(n, 10, 16); err == nil {
			img.Ports = append(img.Ports, uint32(v))
		}
	}
	sort.Slice(img.Ports, func(i, j int) bool { return img.Ports[i] < img.Ports[j] })
	return img
}

func setEnv(env []string, k, v string) []string {
	out := slices.DeleteFunc(slices.Clone(env), func(e string) bool { return strings.HasPrefix(e, k+"=") })
	return append(out, k+"="+v)
}

func short(d digest.Digest) string {
	e := d.Encoded()
	if len(e) > 12 {
		e = e[:12]
	}
	return e
}

// HumanSize prints bytes as KB/MB/GB.
func HumanSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

type layerFile struct {
	path           string
	digest, diffID digest.Digest
	size           int64
}

type counter struct{ n int64 }

func (c *counter) Write(p []byte) (int, error) { c.n += int64(len(p)); return len(p), nil }

// writeLayer packs the tree under AppDir as a gzip tar, deterministically:
// lexical order, one mtime, uid/gid 0. Files keep the modes the archive
// recorded; otherwise executables (ELF or #!) get 0755 and the rest 0644.
func writeLayer(s Spec) (*layerFile, error) {
	f, err := os.CreateTemp(s.TempDir, "layer-*.tar.gz")
	if err != nil {
		return nil, err
	}
	lf := &layerFile{path: f.Name()}
	ok := false
	defer func() {
		_ = f.Close()
		if !ok {
			_ = os.Remove(lf.path)
		}
	}()
	zh, uh, n := sha256.New(), sha256.New(), &counter{}
	gz := gzip.NewWriter(io.MultiWriter(f, zh, n))
	tw := tar.NewWriter(io.MultiWriter(gz, uh))
	mtime := s.Created.UTC().Truncate(time.Second)
	hdr := func(name string, mode int64, typ byte, size int64) error {
		return tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Typeflag: typ, Size: size, ModTime: mtime, Format: tar.FormatPAX})
	}
	app := strings.Trim(path.Clean("/"+s.AppDir), "/")
	if app == "" {
		return nil, fmt.Errorf("appDir %q must be a folder below /, such as /app", s.AppDir)
	}
	parts := strings.Split(app, "/")
	for i := range parts {
		if err := hdr(strings.Join(parts[:i+1], "/")+"/", 0o755, tar.TypeDir, 0); err != nil {
			return nil, err
		}
	}
	err = filepath.WalkDir(s.Tree.Dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == s.Tree.Dir {
			return err
		}
		rel, err := filepath.Rel(s.Tree.Dir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		switch {
		case d.IsDir():
			return hdr(app+"/"+rel+"/", 0o755, tar.TypeDir, 0)
		case !d.Type().IsRegular():
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode, known := s.Tree.Modes[rel]
		if !known {
			mode = 0o644
			if IsELF(p) || isScript(p) {
				mode = 0o755
			}
		}
		if rel == s.Executable {
			mode |= 0o755
		}
		if err := hdr(app+"/"+rel, int64(mode.Perm()), tar.TypeReg, info.Size()); err != nil {
			return err
		}
		src, err := os.Open(p)
		if err != nil {
			return err
		}
		defer func() { _ = src.Close() }()
		_, err = io.Copy(tw, src)
		return err
	})
	if err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	lf.digest = digest.NewDigest(digest.SHA256, zh)
	lf.diffID = digest.NewDigest(digest.SHA256, uh)
	lf.size = n.n
	ok = true
	return lf, nil
}

func isScript(name string) bool {
	f, err := os.Open(name)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	head := make([]byte, 2)
	_, err = io.ReadFull(f, head)
	return err == nil && string(head) == "#!"
}

// ShellJoin quotes args for display as one shell line.
func ShellJoin(args []string) string {
	out := make([]string, len(args))
	for i, a := range args {
		if a == "" || strings.ContainsAny(a, " \t\n'\"\\$`;&|<>(){}*?!#~") {
			a = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
		out[i] = a
	}
	return strings.Join(out, " ")
}

// SplitArgs reads an args setting: a JSON array, or words with shell-style
// quoting ('…', "…", backslash escapes).
func SplitArgs(s string) ([]string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	if strings.HasPrefix(s, "[") {
		var out []string
		if err := json.Unmarshal([]byte(s), &out); err != nil {
			return nil, fmt.Errorf("args looks like a JSON array but is not one: %w", err)
		}
		return out, nil
	}
	var out []string
	var cur strings.Builder
	inWord, quote, esc := false, rune(0), false
	for _, c := range s {
		switch {
		case esc:
			cur.WriteRune(c)
			esc = false
		case c == '\\' && quote != '\'':
			esc, inWord = true, true
		case quote != 0:
			if c == quote {
				quote = 0
			} else {
				cur.WriteRune(c)
			}
		case c == '\'' || c == '"':
			quote, inWord = c, true
		case c == ' ' || c == '\t' || c == '\n':
			if inWord {
				out = append(out, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteRune(c)
			inWord = true
		}
	}
	if quote != 0 || esc {
		return nil, fmt.Errorf("args has an unclosed quote or a trailing backslash: %q", s)
	}
	if inWord {
		out = append(out, cur.String())
	}
	return out, nil
}
