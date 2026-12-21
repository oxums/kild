// Package citest holds what the b/gl and b/fj tests share: Linux executables
// built once, zips, an embedded registry with a tiny base image mirrored
// from a Docker Hub-like upstream, and a builder client. Nothing here talks
// to a real forge or registry.
package citest

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/registry"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
	"github.com/lu2000luk/kild/plugins/builder/internal/artifact"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

var (
	exeOnce sync.Once
	exes    map[string][]byte
	exeErr  error
)

// HelloExe is a static Linux Go program for arch (amd64, arm64), built once.
func HelloExe(t *testing.T, arch string) []byte {
	t.Helper()
	exeOnce.Do(func() {
		if pre := os.Getenv("KILD_GH_TEST_EXES"); pre != "" { // prebuilt hello-<arch>, for hosts without Go
			exes = map[string][]byte{}
			for _, a := range []string{"amd64", "arm64"} {
				if exes[a], exeErr = os.ReadFile(filepath.Join(pre, "hello-"+a)); exeErr != nil {
					return
				}
			}
			return
		}
		dir, err := os.MkdirTemp("", "kild-ci-exe-*")
		if err != nil {
			exeErr = err
			return
		}
		defer func() { _ = os.RemoveAll(dir) }()
		if exeErr = os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"hello\") }\n"), 0o600); exeErr != nil {
			return
		}
		if exeErr = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module hello\n\ngo 1.22\n"), 0o600); exeErr != nil {
			return
		}
		exes = map[string][]byte{}
		for _, a := range []string{"amd64", "arm64"} {
			out := filepath.Join(dir, "hello-"+a)
			cmd := exec.Command("go", "build", "-buildvcs=false", "-trimpath", "-ldflags=-s -w", "-o", out, ".")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+a, "GOFLAGS=", "GOWORK=off")
			if b, err := cmd.CombinedOutput(); err != nil {
				exeErr = fmt.Errorf("go build: %v\n%s", err, b)
				return
			}
			if exes[a], exeErr = os.ReadFile(out); exeErr != nil {
				return
			}
		}
	})
	if exeErr != nil {
		t.Fatal(exeErr)
	}
	return exes[arch]
}

// Zip packs files, sorted by name.
func Zip(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		w, err := zw.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(files[n])
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// Bomb is a small zip that unpacks to n bytes of zeros.
func Bomb(t *testing.T, n int) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("zeros.bin")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write(make([]byte, n))
	_ = zw.Close()
	return buf.Bytes()
}

func tarOf(files map[string][]byte, gz bool) []byte {
	var buf bytes.Buffer
	var w io.Writer = &buf
	var g *gzip.Writer
	if gz {
		g = gzip.NewWriter(&buf)
		w = g
	}
	tw := tar.NewWriter(w)
	for n, b := range files {
		_ = tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(b)), Typeflag: tar.TypeReg})
		_, _ = tw.Write(b)
	}
	_ = tw.Close()
	if g != nil {
		_ = g.Close()
	}
	return buf.Bytes()
}

// Host is a server's host:port.
func Host(s *httptest.Server) string { u, _ := url.Parse(s.URL); return u.Host }

// Registry is the embedded registry, mirroring docker.io from an upstream
// that holds library/tiny:1 (an amd64 base image).
func Registry(t *testing.T) (reg, upstream *httptest.Server) {
	t.Helper()
	inner := openRegistry(t, "")
	seedBase(t, Host(inner), "library/tiny")
	return openRegistry(t, inner.URL), inner
}

func openRegistry(t *testing.T, upstream string) *httptest.Server {
	var file map[string]any
	if upstream != "" {
		file = map[string]any{"registry.mirror.upstreams": []any{map[string]any{"name": "docker.io", "url": upstream, "enabled": true}}}
	}
	reg, err := registry.Open(registry.Options{Dir: t.TempDir(), Config: config.NewResolver(nil, file)})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(reg.Handler())
	t.Cleanup(srv.Close)
	return srv
}

func seedBase(t *testing.T, regHost, repo string) {
	t.Helper()
	ctx := context.Background()
	c := &artifact.Registry{HTTP: http.DefaultClient, Insecure: func(string) bool { return true }}
	target := artifact.Repo{Host: regHost, Name: repo}
	plain := tarOf(map[string][]byte{"etc/base-release": []byte("tiny 1\n")}, false)
	layer := tarOf(map[string][]byte{"etc/base-release": []byte("tiny 1\n")}, true)
	cfg, _ := json.Marshal(ocispec.Image{Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"},
		Config: ocispec.ImageConfig{Env: []string{"PATH=/usr/bin:/bin"}, User: "65532"}, RootFS: ocispec.RootFS{Type: "layers", DiffIDs: []digest.Digest{digest.FromBytes(plain)}}})
	put := func(b []byte) ocispec.Descriptor {
		d := digest.FromBytes(b)
		if err := c.PutBlob(ctx, target, d, int64(len(b)), bytes.NewReader(b)); err != nil {
			t.Fatal(err)
		}
		return ocispec.Descriptor{Digest: d, Size: int64(len(b))}
	}
	cd, ld := put(cfg), put(layer)
	cd.MediaType, ld.MediaType = ocispec.MediaTypeImageConfig, ocispec.MediaTypeImageLayerGzip
	man, _ := json.Marshal(ocispec.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest, Config: cd, Layers: []ocispec.Descriptor{ld}})
	md, err := c.PutManifest(ctx, target, digest.FromBytes(man).String(), ocispec.MediaTypeImageManifest, man)
	if err != nil {
		t.Fatal(err)
	}
	idx, _ := json.Marshal(ocispec.Index{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageIndex, Manifests: []ocispec.Descriptor{
		{MediaType: ocispec.MediaTypeImageManifest, Digest: md, Size: int64(len(man)), Platform: &ocispec.Platform{OS: "linux", Architecture: "amd64"}}}})
	if _, err := c.PutManifest(ctx, target, "1", ocispec.MediaTypeImageIndex, idx); err != nil {
		t.Fatal(err)
	}
}

// Builder runs a builder plugin over HTTP with cfg on top of the test registry's.
type Builder struct {
	Client builderv1connect.BuilderServiceClient
	Reg    *httptest.Server
}

// Start configures and mounts the plugin a factory makes.
func Start(t *testing.T, f sdk.Factory, cfg map[string]any) *Builder {
	t.Helper()
	reg, _ := Registry(t)
	full := map[string]any{"registry": Host(reg), "staticBase": "tiny:1", "pollIntervalSeconds": 1, "pollMaxSeconds": 1, "detectDownloadMB": 64}
	for k, v := range cfg {
		full[k] = v
	}
	raw, _ := json.Marshal(full)
	p, err := f(&sdk.Env{InstanceID: "test", StateDir: t.TempDir(), Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Configure(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	p.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(func() { srv.Close(); p.Close() })
	return &Builder{Client: builderv1connect.NewBuilderServiceClient(srv.Client(), srv.URL), Reg: reg}
}

// Source is a git source.
func Source(repoURL, ref, sha, token string) *builderv1.Source {
	return &builderv1.Source{Kind: &builderv1.Source_Git{Git: &builderv1.GitSource{Url: repoURL, Ref: ref, Commit: sha, Username: "oauth2", Password: token}}}
}

// Build runs one build and drains its stream.
func (b *Builder) Build(t *testing.T, id string, src *builderv1.Source, opts map[string]string) ([]*builderv1.BuildResponse, *builderv1.BuildResult, error) {
	t.Helper()
	return b.BuildCtx(context.Background(), t, id, src, opts)
}

// BuildCtx is Build under ctx.
func (b *Builder) BuildCtx(ctx context.Context, t *testing.T, id string, src *builderv1.Source, opts map[string]string) ([]*builderv1.BuildResponse, *builderv1.BuildResult, error) {
	t.Helper()
	req := &builderv1.BuildRequest{BuildId: id, Source: src, Options: opts, ImageRef: Host(b.Reg) + "/p/hello:" + id}
	stream, err := b.Client.Build(ctx, connect.NewRequest(req))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	var evs []*builderv1.BuildResponse
	var res *builderv1.BuildResult
	for stream.Receive() {
		evs = append(evs, stream.Msg())
		if r := stream.Msg().GetResult(); r != nil {
			res = r
		}
	}
	return evs, res, stream.Err()
}

// Logs joins a build's log lines and step errors.
func Logs(evs []*builderv1.BuildResponse) string {
	var b strings.Builder
	for _, ev := range evs {
		if l := ev.GetLog(); l != nil {
			b.WriteString(l.Text + "\n")
		}
		if f := ev.GetStepFinished(); f != nil && f.Error != "" {
			b.WriteString("ERROR " + f.Error + "\n")
		}
	}
	return b.String()
}
