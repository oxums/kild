package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/functions"
	"github.com/lu2000luk/kild/core/imports/spin"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

// A repository over HTTP: the manifest, a component in it, one that has to be built, and nothing outside of it.
func TestSpinRepository(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	root := t.TempDir()
	work := filepath.Join(root, "app")
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "core.autocrlf=false"}, args...)...)
		cmd.Dir = work
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	for name, body := range map[string]string{"apps/shop/spin.toml": "hello", "apps/shop/core.wasm": "\x00asm\x01\x00\x00\x00", "lib/web.wasm": string(functions.StarterWasm), "apps/shop/api/src/lib.rs": "x", "apps/shop/other/Dockerfile": "FROM scratch"} {
		p := filepath.Join(work, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q", "-b", "main")
	git("add", ".")
	git("commit", "-q", "-m", "x")
	git("config", "http.receivepack", "false")
	backend := filepath.Join(git("--exec-path"), "git-http-backend")
	if _, err := os.Stat(backend); err != nil {
		backend += ".exe"
	}
	srv := httptest.NewServer(&cgi.Handler{Path: backend, Env: []string{"GIT_PROJECT_ROOT=" + filepath.ToSlash(root), "GIT_HTTP_EXPORT_ALL=1"}, InheritEnv: []string{"PATH", "SYSTEMROOT"}})
	defer srv.Close()

	ctx, cfg := context.Background(), config.NewResolver(nil, nil)
	s := &Server{cfg: cfg, fn: &functions.Service{Config: cfg}}
	src := &builderv1.GitSource{Url: srv.URL + "/app/.git", Ref: "refs/heads/main"}
	if _, err := s.cloneTree(ctx, src, t.TempDir()); err == nil || !strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("an address of Kild's own network: %v", err)
	}
	cfg = config.NewResolver(nil, map[string]any{"outbound.allowed_hosts": "127.0.0.1"})
	s = &Server{cfg: cfg, fn: &functions.Service{Config: cfg}}
	if _, err := s.cloneTree(ctx, &builderv1.GitSource{Url: src.Url, Ref: "refs/heads/nope"}, t.TempDir()); err == nil || !strings.Contains(err.Error(), "no branch nope") {
		t.Errorf("a branch that is not there: %v", err)
	}
	dir := t.TempDir()
	r, err := s.cloneTree(ctx, src, dir)
	if err != nil {
		t.Fatal(err)
	}
	if r.commit != git("rev-parse", "HEAD") {
		t.Errorf("commit %s", r.commit)
	}
	var out strings.Builder
	if err := r.read(ctx, "apps/shop/spin.toml", 100, &out); err != nil || out.String() != "hello" {
		t.Errorf("read: %v %q", err, out.String())
	}
	if err := r.read(ctx, "apps/shop/spin.toml", 3, &out); err == nil {
		t.Error("a file over the limit was read")
	}
	im := &spinImport{s: s, dir: dir, repo: r, file: "apps/shop/spin.toml", caps: &functionv1.Capabilities{Artifacts: true}, in: &SpinImportInput{Repository: &SpinImportRepository{URL: "github.com/a/b", Branch: "main"}}}
	source := func(p, command, workdir string) *spinSource {
		c := &spin.Component{ID: "x", Source: spin.Source{Path: p}}
		if command != "" {
			c.Build = &spin.Build{Command: command, Workdir: workdir}
		}
		return im.pathSource(ctx, c)
	}
	if g := source("../../lib/web.wasm", "", ""); g.src == nil || g.src.Path != "lib/web.wasm" || g.check.State != checkRuns {
		t.Errorf("a component in the repository: %+v", g)
	}
	if g := source("core.wasm", "", ""); !strings.Contains(g.reason, "core WebAssembly module") {
		t.Errorf("a core module: %+v", g)
	}
	if g := source("../../../x.wasm", "", ""); !strings.Contains(g.reason, "outside") {
		t.Errorf("outside of the repository: %+v", g)
	}
	if g := source("api/target/wasm32-wasip2/release/api.wasm", "cargo build --manifest-path api/Cargo.toml", ""); g.src == nil || g.src.Kind != "git" || g.src.Path != "apps/shop/api" || g.src.Entry != "src/lib.rs" || g.check.State != checkUnread {
		t.Errorf("compiled by Kild: %+v", g)
	}
	if g := source("other/x.wasm", "make", "other"); g.src == nil || g.src.Kind != "build" || g.src.RootDirectory != "apps/shop/other" || g.src.Path != "x.wasm" {
		t.Errorf("built with its Dockerfile: %+v", g)
	}
	if g := source("nope/x.wasm", "make", "nope"); g.reason == "" || g.fix == "" {
		t.Errorf("nothing to build it with: %+v", g)
	}
}

// Whoever answers for a repository can neither hold the import, nor send it elsewhere, nor fill the server.
func TestSpinRepositoryHostile(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	s := &Server{cfg: config.NewResolver(nil, map[string]any{"outbound.allowed_hosts": "127.0.0.1"})}
	stop, asked := make(chan struct{}), 0
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if asked++; asked > 1 { // git, after Kild's own question
			select {
			case <-stop:
			case <-r.Context().Done():
			}
		}
	}))
	defer hang.Close()
	defer close(stop)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	hung, err := os.MkdirTemp("", "kild-spin-test-") // Windows has no process groups: git's helper keeps it open a little longer there
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(hung) }()
	begun := time.Now()
	if _, err := s.cloneTree(ctx, &builderv1.GitSource{Url: hang.URL + "/a"}, hung); err == nil || time.Since(begun) > 20*time.Second {
		t.Errorf("a server that never answers git: %v after %s", err, time.Since(begun))
	}

	away := httptest.NewServer(http.RedirectHandler("http://169.254.169.254/x/info/refs", http.StatusFound))
	defer away.Close()
	if _, _, err := s.publicRepo(context.Background(), away.URL+"/a"); err == nil || !strings.Contains(err.Error(), "169.254.169.254") {
		t.Errorf("a redirect to an internal address: %v", err)
	}

	hops := 0
	round := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hops++
		http.Redirect(w, r, "/again", http.StatusFound)
	}))
	defer round.Close()
	few := &Server{cfg: config.NewResolver(nil, map[string]any{"outbound.allowed_hosts": "127.0.0.1", "imports.spin.max_redirects": 2})}
	if _, err := few.guardedGet(context.Background(), round.URL); err == nil || !strings.Contains(err.Error(), "imports.spin.max_redirects") || hops != 3 {
		t.Errorf("redirects without an end: %v after %d requests, want the first and 2 redirects", err, hops)
	}

	k := kept{max: 4}
	for range 3 {
		if n, err := k.Write([]byte("abc")); n != 3 || err != nil {
			t.Fatal(n, err)
		}
	}
	if k.String() != "abca" {
		t.Errorf("kept %q", k.String())
	}
	for version, ok := range map[string]bool{"git version 2.34.1": false, "git version 2.37.0": true, "git version 2.50.1 (Apple Git-155)": true, "git version 2.51.0.windows.1": true, "": false} {
		if err := gitCanPin(version); (err == nil) != ok {
			t.Errorf("%q: %v", version, err)
		}
	}

	dir := t.TempDir()
	bctx, end := boundDisk(context.Background(), dir, 1000)
	defer end()
	if err := os.WriteFile(filepath.Join(dir, "pack"), make([]byte, 2000), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-bctx.Done():
		if context.Cause(bctx) != errSpinDisk {
			t.Error(context.Cause(bctx))
		}
	case <-time.After(10 * time.Second):
		t.Error("too much on the disk stops nothing")
	}
}

// A download is kept only when it is the file the manifest names, and not longer than a component may be.
func TestSpinDownload(t *testing.T) {
	cfg := config.NewResolver(nil, nil)
	im := &spinImport{s: &Server{cfg: cfg, fn: &functions.Service{Config: cfg}}, dir: t.TempDir(), caps: &functionv1.Capabilities{MaxBundleBytes: 4}}
	sum := sha256.Sum256([]byte("good"))
	digest := "sha256:" + hex.EncodeToString(sum[:])
	for body, want := range map[string]string{"good": "", "evil": "not the one the manifest names", "good and more": "more than 4 bytes"} {
		why, fix := im.keep(&spinSource{digest: digest}, strings.NewReader(body))
		if (want == "") != (why == "") || !strings.Contains(why, want) || (why == "") != (fix == "") {
			t.Errorf("%q: %q %q", body, why, fix)
		}
	}
}
