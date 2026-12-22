package deploy_test

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

// TestFunctionFilesReachTheBuilder (D361, edge cases 1 and 10): 5 MB of a
// function's files go to the builder as an archive whose digest is right, any
// name in it as it is; the archive is gone once the build ended.
func TestFunctionFilesReachTheBuilder(t *testing.T) {
	w := newWorld(t)
	want := map[string]string{
		"index.js": "export default {}", "data/large.txt": strings.Repeat("0123456789abcde\n", 5<<20/16),
		"-rf": "dash", "it's \"quoted\" $(id).txt": "quotes", "dir with space/ü.txt": "unicode", ".dockerignore": "*", "logo.bin": "\x00\xff",
	}
	files := []map[string]string{{"path": "logo.bin", "content": "AP8=", "encoding": "base64"}}
	for p, c := range want {
		if p != "logo.bin" {
			files = append(files, map[string]string{"path": p, "content": c})
		}
	}
	const df = "FROM alpine:3.24\nCOPY files/ /app/\n"
	spec, _ := json.Marshal(map[string]any{"function": map[string]any{"files": files}, "config": map[string]any{"builder": "dockerfile", "dockerfileInline": df}})
	w.doc.Resources[w.resID] = &domain.Resource{Kind: domain.KindFunction, Name: "web", Hostname: "web", Spec: spec}
	got := map[string]string{}
	w.spy.onBuild = func(req *builderv1.BuildRequest) {
		a := req.Source.GetArchive()
		if a == nil || req.Source.DockerfileInline != df {
			t.Errorf("source %v: want an archive and the planned Dockerfile", req.Source)
			return
		}
		u, err := url.Parse(a.Url)
		if err != nil || u.Scheme != "file" {
			t.Errorf("url %q", a.Url)
			return
		}
		raw, err := os.ReadFile(localPath(u.Path))
		if err != nil {
			t.Error(err)
			return
		}
		if sum := sha256.Sum256(raw); a.Digest != "sha256:"+hex.EncodeToString(sum[:]) {
			t.Errorf("digest %s", a.Digest)
		}
		gz, err := gzip.NewReader(strings.NewReader(string(raw)))
		if err != nil {
			t.Error(err)
			return
		}
		for tr := tar.NewReader(gz); ; {
			h, err := tr.Next()
			if errors.Is(err, io.EOF) {
				return
			}
			if err != nil {
				t.Error(err)
				return
			}
			b, _ := io.ReadAll(tr)
			if h.Typeflag != tar.TypeReg {
				t.Errorf("%s is not a plain file", h.Name)
			}
			got[strings.TrimPrefix(h.Name, "files/")] = string(b)
		}
	}
	w.boot(nil)
	w.waitState(w.deploy("large").ID, domain.DeployActive, 90*time.Second) // 5 MB through the race detector
	if len(got) != len(want) {
		t.Errorf("%d files in the archive, want %d", len(got), len(want))
	}
	for p, c := range want {
		if got[p] != c {
			t.Errorf("%s: %d bytes, want %d", p, len(got[p]), len(c))
		}
	}
	u, _ := url.Parse(w.spy.lastBuild(t).Source.GetArchive().GetUrl())
	if _, err := os.Stat(localPath(u.Path)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the archive is still there after the build: %v", err)
	}
}

// TestSlowStartPreset (edge case 8): a function whose runner planned a start
// limit takes traffic once its port answers, not once its process runs, and
// one that never listens fails after its language's own limit.
func TestSlowStartPreset(t *testing.T) {
	var refuse atomic.Int64
	deploy.SetDialReplica(t, func(context.Context, string, string) (net.Conn, error) {
		if refuse.Add(-1) >= 0 {
			return nil, &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
		}
		c, _ := net.Pipe()
		return c, nil
	})
	w := newWorld(t)
	w.doc.Resources[w.resID] = &domain.Resource{Kind: domain.KindFunction, Name: "web", Hostname: "web", Variables: map[string]domain.Variable{"PORT": {Value: "8080"}},
		Spec: json.RawMessage(`{"function":{"files":[{"path":"a","content":"b"}]},"config":{"builder":"dockerfile","dockerfileInline":"FROM alpine\nLABEL dev.kild.start-seconds=2\n"}}`)}
	w.boot(nil)
	refuse.Store(10)
	w.waitState(w.deploy("slow").ID, domain.DeployActive, 20*time.Second)
	if n := refuse.Load(); n >= 0 {
		t.Errorf("active with %d refused connections to go", n+1)
	}
	refuse.Store(1 << 40)
	d := w.waitState(w.deploy("never").ID, domain.DeployFailed, 20*time.Second)
	if !strings.Contains(d.Message, "did not listen on port 8080 within 2s") || !strings.Contains(d.Message, "start limit") {
		t.Errorf("message %q", d.Message)
	}
}

func localPath(p string) string {
	if filepath.Separator == '\\' {
		p = strings.TrimPrefix(p, "/")
	}
	return filepath.FromSlash(p)
}
