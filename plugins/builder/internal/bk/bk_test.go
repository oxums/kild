package bk

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func tgz(t *testing.T, hs ...tar.Header) []byte {
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for _, h := range hs {
		body := []byte("x")
		if h.Typeflag == tar.TypeReg {
			h.Size = 1
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			_, _ = tw.Write(body)
		}
	}
	_ = tw.Close()
	_ = gz.Close()
	return b.Bytes()
}

func TestUntarRefusesEscapes(t *testing.T) {
	for name, h := range map[string]tar.Header{
		"dotdot":   {Name: "../evil", Typeflag: tar.TypeReg, Mode: 0o644},
		"absolute": {Name: "/etc/evil", Typeflag: tar.TypeReg, Mode: 0o644},
		"link":     {Name: "a/l", Typeflag: tar.TypeSymlink, Linkname: "../../etc/passwd"},
	} {
		if err := untar(bytes.NewReader(tgz(t, h)), filepath.Join(t.TempDir(), "x"), 1<<20, false); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	dir := filepath.Join(t.TempDir(), "ok")
	if err := untar(bytes.NewReader(tgz(t, tar.Header{Name: "./src/a.txt", Typeflag: tar.TypeReg, Mode: 0o644})), dir, 1<<20, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "src", "a.txt")); err != nil {
		t.Error(err)
	}
	if err := untar(bytes.NewReader(tgz(t, tar.Header{Name: "big", Typeflag: tar.TypeReg})), filepath.Join(t.TempDir(), "y"), 0, false); err == nil {
		t.Error("size limit not enforced")
	}
}

func symlink(t *testing.T, to, at string) {
	t.Helper()
	if err := os.Symlink(to, at); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
}

// s -> . makes s/t -> .. look like a link inside the archive, but it leads out.
func TestUntarRefusesChainedLinks(t *testing.T) {
	symlink(t, "x", filepath.Join(t.TempDir(), "probe"))
	top := t.TempDir()
	hs := []tar.Header{{Name: "s", Typeflag: tar.TypeSymlink, Linkname: "."}, {Name: "s/t", Typeflag: tar.TypeSymlink, Linkname: ".."}}
	for _, h := range []tar.Header{{Name: "s/t/evil", Typeflag: tar.TypeReg}, {Name: "t/evil", Typeflag: tar.TypeDir}, {Name: "t/evil", Typeflag: tar.TypeSymlink, Linkname: "x"}} {
		err := untar(bytes.NewReader(tgz(t, append(hs, h)...)), filepath.Join(top, "src"), 1<<20, false)
		if err == nil || !strings.Contains(err.Error(), "must not lead out") {
			t.Errorf("%s: %v", h.Name, err)
		}
		if _, err := os.Lstat(filepath.Join(top, "evil")); err == nil {
			t.Fatalf("%s was written outside the source", h.Name)
		}
		_ = os.RemoveAll(filepath.Join(top, "src"))
	}
	if err := untar(bytes.NewReader(tgz(t, hs[0], tar.Header{Name: "s/fine", Typeflag: tar.TypeReg})), filepath.Join(top, "ok"), 1<<20, false); err != nil {
		t.Errorf("a link inside the source: %v", err)
	}
}

// A root directory that is a link out of the source would make a folder of
// the host the build context.
func TestFetchRefusesRootOutside(t *testing.T) {
	symlink(t, "x", filepath.Join(t.TempDir(), "probe"))
	b := tgz(t, tar.Header{Name: "real/a", Typeflag: tar.TypeReg}, tar.Header{Name: "in", Typeflag: tar.TypeSymlink, Linkname: "real"},
		tar.Header{Name: "s", Typeflag: tar.TypeSymlink, Linkname: "."}, tar.Header{Name: "s/out", Typeflag: tar.TypeSymlink, Linkname: ".."})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(b) }))
	defer srv.Close()
	fetch := func(root string) error {
		_, err := Fetch(t.Context(), &Config{}, &builderv1.Source{RootDir: root, Kind: &builderv1.Source_Archive{Archive: &builderv1.ArchiveSource{
			Url: srv.URL, Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(b))}}}, filepath.Join(t.TempDir(), "src"), func(string) {})
		return err
	}
	if err := fetch("in"); err != nil {
		t.Errorf("a link to a folder of the source: %v", err)
	}
	if err := fetch("out"); err == nil || !strings.Contains(err.Error(), "leads out of the source") {
		t.Errorf("a root directory outside the source: %v", err)
	}
}

// Railpack and Nixpacks run on the host: while they read the source, no link
// in it may reach the host's files (php.ini -> the server's key).
func TestClosedHidesTheHost(t *testing.T) {
	host, dir := t.TempDir(), t.TempDir()
	write := func(p string) {
		if err := os.WriteFile(p, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(host, "key"))
	write(filepath.Join(dir, "a"))
	links := map[string]string{"php.ini": filepath.Join(host, "key"), "etc": host, "via": "php.ini", "dangling": filepath.Join(host, "new"), "fine": "a"}
	for at, to := range links {
		symlink(t, to, filepath.Join(dir, at))
	}
	co := &Checkout{Dir: dir, Root: dir}
	ran := errors.New("ran")
	err := co.Closed(func() error {
		for _, p := range []string{"php.ini", "etc/key", "via", "dangling"} {
			if _, err := os.ReadFile(filepath.Join(dir, p)); err == nil {
				t.Errorf("%s reaches the host", p)
			}
		}
		if _, err := os.ReadFile(filepath.Join(dir, "fine")); err != nil {
			t.Errorf("a link inside the source: %v", err)
		}
		write(filepath.Join(dir, "dangling")) // what the planner writes stays, and stays here
		return ran
	})
	if !errors.Is(err, ran) {
		t.Fatalf("err %v", err)
	}
	if _, err := os.Lstat(filepath.Join(host, "new")); err == nil {
		t.Error("the planner wrote to the host through a link")
	}
	delete(links, "dangling")
	for at, to := range links {
		if got, err := os.Readlink(filepath.Join(dir, at)); err != nil || got != to {
			t.Errorf("%s -> %q (%v) afterwards, want %q", at, got, err, to)
		}
	}
	for p, ok := range map[string]bool{"a": true, "fine": true, "php.ini": false, "via": false, "etc/key": false} {
		if _, err := co.ReadFile(filepath.Join(dir, p)); (err == nil) != ok {
			t.Errorf("ReadFile %s: %v", p, err)
		}
	}
}

// TestMain lets the test binary play a buildctl whose BuildKit never stops
// talking, or one that says how it was called.
func TestMain(m *testing.M) {
	if file := os.Getenv("KILD_BUILDCTL_ARGS"); file != "" {
		_ = os.WriteFile(file, []byte(strings.Join(os.Args, "\n")), 0o600)
		os.Exit(1)
	}
	if os.Getenv("KILD_FAKE_BUILDCTL") == "1" {
		line := `{"logs":[{"vertex":"sha256:a","stream":1,"data":"` + strings.Repeat("eHh4", 1<<18) + `"}]}` + "\n"
		for {
			if _, err := os.Stderr.WriteString(line); err != nil {
				os.Exit(1)
			}
		}
	}
	os.Exit(m.Run())
}

// The BuildKit of a microVM is not trusted: it cannot fill this process's memory.
func TestRunStopsAFlood(t *testing.T) {
	t.Setenv("KILD_FAKE_BUILDCTL", "1")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute) // over a minute in QEMU
	defer cancel()
	_, err := Run(ctx, Tools{Addr: "unix:///x", Buildctl: os.Args[0], Isolated: true}, Solve{ImageRef: "127.0.0.1:5100/a:b", Dir: t.TempDir()}, func(*builderv1.BuildResponse) {})
	if err == nil || !strings.Contains(err.Error(), "more than 128.0MB of progress") {
		t.Fatalf("err %v", err)
	}
}

// The folders of RUN --mount=type=cache are those of one service. A service
// cannot name another one's with a build argument.
func TestCacheMountsAreApart(t *testing.T) {
	file := filepath.Join(t.TempDir(), "args")
	t.Setenv("KILD_BUILDCTL_ARGS", file)
	named := func(ns string) string {
		t.Helper()
		_, _ = Run(t.Context(), Tools{Addr: "unix:///x", Buildctl: os.Args[0]}, Solve{ImageRef: "127.0.0.1:5100/a:b", Dir: t.TempDir(), Frontend: []string{"--opt", "filename=Dockerfile"},
			Cache: &buildcachev1.CacheDescriptors{Disabled: true, MountNamespace: ns}, BuildArgs: map[string]string{"BUILDKIT_CACHE_MOUNT_NS": "of-another", "Z": "1"}}, func(*builderv1.BuildResponse) {})
		args, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		all := strings.Split(string(args), "build-arg:BUILDKIT_CACHE_MOUNT_NS=")
		last, _, _ := strings.Cut(all[len(all)-1], "\n")
		return last
	}
	a, b := named("w/p/a"), named("w/p/b")
	if len(a) != 16 || a == b || a != named("w/p/a") || named("") != "of-another" {
		t.Errorf("%q, %q", a, b)
	}
}

func TestPushedDigest(t *testing.T) {
	good := "sha256:" + strings.Repeat("a", 64)
	if d, err := pushedDigest([]byte(`{"containerimage.digest":"` + good + `"}`)); err != nil || d != good {
		t.Errorf("%q %v", d, err)
	}
	for _, bad := range []string{`{}`, `x`, `{"containerimage.digest":"` + good + `/../../../other"}`, `{"containerimage.digest":"latest"}`} {
		if d, err := pushedDigest([]byte(bad)); err == nil {
			t.Errorf("%s: took %q", bad, d)
		}
	}
}

func TestValidateSourceAndCache(t *testing.T) {
	c := &Config{}
	git := func(u string) *builderv1.Source {
		return &builderv1.Source{Kind: &builderv1.Source_Git{Git: &builderv1.GitSource{Url: u}}}
	}
	if p, _ := ValidateSource(c, git("file:///etc")); p != "/source/git/url" {
		t.Errorf("file:// accepted without allowLocalSources")
	}
	if p, _ := ValidateSource(c, &builderv1.Source{RootDir: "../x", Kind: git("https://e.com/r.git").Kind}); p != "/source/rootDir" {
		t.Errorf("root dir escape: %q", p)
	}
	if p, _ := ValidateSource(c, &builderv1.Source{Kind: &builderv1.Source_Archive{Archive: &builderv1.ArchiveSource{Url: "file:///a.tgz"}}}); p != "/source/archive/digest" {
		t.Errorf("archive without digest: %q", p)
	}
	dir := t.TempDir()
	if a := cacheAttrs(&buildcachev1.CacheRef{Type: "local", Attrs: map[string]string{"src": dir}}, "src"); a != "" {
		t.Errorf("an empty local cache was imported: %q", a)
	}
	_ = os.WriteFile(filepath.Join(dir, "index.json"), []byte("{}"), 0o644)
	if a := cacheAttrs(&buildcachev1.CacheRef{Type: "local", Attrs: map[string]string{"src": dir}}, "src"); a != "type=local,src="+dir {
		t.Errorf("import %q", a)
	}
	if a := cacheAttrs(&buildcachev1.CacheRef{Type: "local", Attrs: map[string]string{"dest": dir}}, "dest"); !strings.HasSuffix(a, ",mode=max") {
		t.Errorf("export %q", a)
	}
	if r, repo, tag, err := SplitRef("127.0.0.1:5100/kild/builds:abc"); err != nil || r != "127.0.0.1:5100" || repo != "kild/builds" || tag != "abc" {
		t.Errorf("SplitRef: %q %q %q %v", r, repo, tag, err)
	}
}

// A build under limits must not run when its cgroup does not have them.
func TestCheckLimits(t *testing.T) {
	r := &builderv1.BuildResources{Cgroup: "/kild-builds/a", MemoryBytes: 1 << 30, CpuMillis: 1500}
	for _, c := range []struct{ memory, cpu, want string }{
		{"1073741824", "150000 100000", ""},
		{"1073737728", "150000 100000", ""}, // the kernel's whole pages
		{"max", "150000 100000", "memory.max"},
		{"2147483648", "150000 100000", "memory.max"},
		{"", "150000 100000", "memory.max"},
		{"1073741824", "max 100000", "cpu.max"},
		{"1073741824", "", "cpu.max"},
	} {
		if err := checkLimits(r, c.memory, c.cpu); (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("memory %q, cpu %q: %v", c.memory, c.cpu, err)
		}
	}
	if err := checkLimits(&builderv1.BuildResources{Cgroup: "/kild-builds/a", CpuMillis: 1000}, "max", "100000 100000"); err != nil {
		t.Errorf("no memory limit was asked for: %v", err)
	}
}

// The toml of a rootful daemon with limits, read back with BuildKit's own names.
func TestRootfulLimits(t *testing.T) {
	got := rootfulLimits("/kild-builds/a.b", []string{"ghcr.io/railwayapp/railpack-frontend:v1@sha256:x"})
	for _, want := range []string{"[worker.oci]\n  defaultCgroupParent = \"/kild-builds/a.b\"", "[frontend.\"gateway.v0\"]\n  allowedRepositories = [\"docker/dockerfile\",\"docker/dockerfile-upstream\",\"ghcr.io/railwayapp/railpack-frontend:v1@sha256:x\"]"} {
		if !strings.Contains(got, want) {
			t.Errorf("%s\nhas not %s", got, want)
		}
	}
}

// Limits that nobody holds the build to are refused, not ignored. A microVM has its own.
func TestValidateLimits(t *testing.T) {
	b := &Builder{Conf: func() *Config { return &Config{} }}
	req := &builderv1.BuildRequest{BuildId: "a", Source: &builderv1.Source{DockerfileInline: "FROM scratch"}, Resources: &builderv1.BuildResources{MemoryBytes: 1 << 30}}
	refused := func() bool { return strings.Contains(fmt.Sprint(b.validate(req)), "needs the cgroup") }
	if !refused() {
		t.Error("a limit without a cgroup was taken")
	}
	req.Resources.Cgroup = "/kild-builds/a"
	if refused() {
		t.Error("a limit with a cgroup was refused")
	}
	req.Resources.Cgroup, req.Isolation = "", &builderv1.Isolation{Address: "unix:///x"}
	if refused() {
		t.Error("a microVM needs no cgroup")
	}
}

// A server that is killed during a build leaves its folder with the registry
// logins. The next one removes it, but no folder in use and nobody's own.
func TestSweepBuildFolders(t *testing.T) {
	work := t.TempDir()
	b := &Builder{Env: &sdk.Env{Logger: slog.New(slog.DiscardHandler)}, Conf: func() *Config { return &Config{WorkDir: work} }}
	used, done, err := b.scratch("builds")
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Dir(used)
	left, own := filepath.Join(base, "kild-1"), filepath.Join(base, "2026")
	for _, dir := range []string{left, own} {
		if err := os.MkdirAll(filepath.Join(dir, "docker"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir+".lock", nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	there := func(p string) bool { _, err := os.Stat(p); return err == nil }
	b.sweep()
	if there(left) != (runtime.GOOS != "linux") { // without locks nobody knows whether it is in use
		t.Errorf("the folder of a killed build is there: %v", there(left))
	}
	if !there(used) || !there(own) {
		t.Errorf("a folder in use is there: %v, somebody's own: %v", there(used), there(own))
	}
	if done(); there(used) || there(used+".lock") {
		t.Error("a finished build left its folder or its lock")
	}
}
