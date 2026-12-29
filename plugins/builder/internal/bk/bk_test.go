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

func TestProgress(t *testing.T) {
	var evs []*builderv1.BuildResponse
	p := newProgress(func(e *builderv1.BuildResponse) { evs = append(evs, e) })
	var plain strings.Builder
	in := `{"vertexes":[{"digest":"sha256:aaaaaaaaaaaaaaaa","name":"[1/2] FROM x","started":"2026-01-01T00:00:00Z"}]}
not json: a buildctl message
{"logs":[{"vertex":"sha256:aaaaaaaaaaaaaaaa","stream":1,"data":"aGVsbG8Kd29y"}]}
{"logs":[{"vertex":"sha256:aaaaaaaaaaaaaaaa","stream":2,"data":"bGQK"}]}
{"vertexes":[{"digest":"sha256:aaaaaaaaaaaaaaaa","name":"[1/2] FROM x","started":"2026-01-01T00:00:00Z","completed":"2026-01-01T00:00:02Z","cached":true}]}
{"Vertexes":[{"Digest":"sha256:bbbbbbbbbbbbbbbb","Name":"[2/2] RUN false","Started":"2026-01-01T00:00:02Z","Completed":"2026-01-01T00:00:03Z","Error":"exit code: 1"}]}
{"vertexes":[{"digest":"sha256:cccccccccccccccc","name":"export","started":"2026-01-01T00:00:03Z"}]}
`
	p.read(strings.NewReader(in), &plain)
	p.finishOpen()
	var kinds []string
	for _, e := range evs {
		switch x := e.Event.(type) {
		case *builderv1.BuildResponse_StepStarted:
			kinds = append(kinds, "start:"+x.StepStarted.StepId)
		case *builderv1.BuildResponse_Log:
			kinds = append(kinds, "log:"+x.Log.Text)
		case *builderv1.BuildResponse_StepFinished:
			kinds = append(kinds, "fin:"+x.StepFinished.Error)
		}
	}
	want := "start:aaaaaaaaaaaa,log:hello,log:world,log:CACHED,fin:,start:bbbbbbbbbbbb,fin:exit code: 1,start:cccccccccccc,fin:interrupted"
	if got := strings.Join(kinds, ","); got != want {
		t.Errorf("events\n got %s\nwant %s", got, want)
	}
	if p.failed != "[2/2] RUN false: exit code: 1" || !strings.Contains(plain.String(), "a buildctl message") {
		t.Errorf("failed %q plain %q", p.failed, plain.String())
	}
}

// The layers of a FROM are what a caller can show progress of; unpacking and pushing are not downloads.
func TestDownloadProgress(t *testing.T) {
	var got []string
	p := newProgress(func(e *builderv1.BuildResponse) {
		if x := e.GetProgress(); x != nil {
			got = append(got, fmt.Sprintf("%s %d/%d", x.StepId, x.CurrentBytes, x.TotalBytes))
		}
	})
	p.read(strings.NewReader(`{"vertexes":[{"digest":"sha256:aaaaaaaaaaaaaaaa","name":"FROM x","started":"2026-01-01T00:00:00Z"}]}
{"statuses":[{"id":"sha256:1","vertex":"sha256:aaaaaaaaaaaaaaaa","current":10,"total":100},{"id":"sha256:2","vertex":"sha256:aaaaaaaaaaaaaaaa","current":5,"total":50}]}
{"statuses":[{"id":"sha256:1","vertex":"sha256:aaaaaaaaaaaaaaaa","current":60,"total":100}]}
{"statuses":[{"id":"extracting sha256:1","vertex":"sha256:aaaaaaaaaaaaaaaa","current":1,"total":9}]}
{"statuses":[{"id":"sha256:1","vertex":"sha256:aaaaaaaaaaaaaaaa","current":100,"total":100},{"id":"sha256:2","vertex":"sha256:aaaaaaaaaaaaaaaa","current":50,"total":50}]}
`), &strings.Builder{})
	if want := "aaaaaaaaaaaa 15/150,aaaaaaaaaaaa 150/150"; strings.Join(got, ",") != want {
		t.Errorf("progress %v, want %s: the one in between came too soon after the first", got, want)
	}
}

// BuildKit never says CACHED of a FROM, so what it downloads decides.
func TestFromThatWasThere(t *testing.T) {
	const at = `{"vertexes":[{"digest":"sha256:aaaaaaaaaaaaaaaa","name":"[1/2] FROM docker.io/library/node:24@sha256:1","started":"2026-01-01T00:00:0%d","completed":"2026-01-01T00:00:0%d"}]`
	const pull = `{"statuses":[{"id":"sha256:1","vertex":"sha256:aaaaaaaaaaaaaaaa","current":100,"total":100}]}`
	step := func(from, to int) string { return fmt.Sprintf(strings.ReplaceAll(at, "%d", "%dZ"), from, to) + "}" }
	for name, c := range map[string]struct{ in, want string }{
		"there":                    {step(0, 1), "true 1000"},
		"downloaded":               {`{"vertexes":[{"digest":"sha256:aaaaaaaaaaaaaaaa","name":"[1/2] FROM x","started":"2026-01-01T00:00:00Z"}]}` + "\n" + pull + "\n" + step(0, 3), "false 3000"},
		"downloaded for the next":  {step(0, 1) + "\n" + pull + "\n" + step(2, 6), "true 1000,false 4000"},
		"another step runs always": {strings.Replace(step(0, 1), "FROM ", "RUN ", 1), "false 1000"},
	} {
		var got []string
		p := newProgress(func(e *builderv1.BuildResponse) {
			if x := e.GetStepFinished(); x != nil {
				got = append(got, fmt.Sprint(x.Cached, " ", x.DurationMs))
			}
		})
		p.read(strings.NewReader(c.in), &strings.Builder{})
		if strings.Join(got, ",") != c.want {
			t.Errorf("%s: %v, want %s", name, got, c.want)
		}
	}
}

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

func TestLimitsProblem(t *testing.T) {
	for want, c := range map[string]Config{
		"":                {Rootless: "always", DaemonExtraArgs: []string{"--config=/x"}}, // nothing to write for a rootless one
		"buildkitAddress": {BuildkitAddress: "tcp://10.0.0.5:1234"},
		"--config":        {Rootless: "never", DaemonExtraArgs: []string{"--config", "/x"}},
	} {
		if got := c.limitsProblem("linux"); (got == "") != (want == "") || !strings.Contains(got, want) {
			t.Errorf("%+v: %q, want %q", c, got, want)
		}
	}
	if got := (&Config{}).limitsProblem("windows"); !strings.Contains(got, "only Linux has") {
		t.Errorf("%q", got)
	}
}

// A build with limits has a daemon and a key file of its own, so it waits for no other build's keys.
func TestS3KeysPerDaemon(t *testing.T) {
	a, b := filepath.Join(t.TempDir(), "keys"), filepath.Join(t.TempDir(), "keys")
	for file, key := range map[string]string{a: "one", b: "two"} {
		release, err := gateOf(file).acquire(t.Context(), file, "kild", map[string]string{"access_key_id": key}, func() { t.Error("it waits") })
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		if got, _ := os.ReadFile(file); !strings.Contains(string(got), "aws_access_key_id = "+key) {
			t.Errorf("%s has %q", file, got)
		}
	}
	if first := gateOf(a); first != gateOf(a) {
		t.Error("two builds of one daemon do not see each other")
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

// The real failure from the installed unit: buildctl said only "exit code: 1"; the cause was in buildkitd.log.
func TestDaemonErrorsExplainExitCode(t *testing.T) {
	log := filepath.Join(t.TempDir(), "buildkitd.log")
	old := "time=x level=error msg=\"an earlier build\"\n"
	now := "time=y level=info msg=\"running server\"\n" +
		"runc run failed: unable to start container process: error during container init: sethostname: operation not permitted\n" +
		"time=z level=error msg=\"/moby.buildkit.v1.Control/Solve returned error: exit code: 1\"\n"
	if err := os.WriteFile(log, []byte(old+now), 0o600); err != nil {
		t.Fatal(err)
	}
	got := daemonErrors(log, int64(len(old)))
	if len(got) != 1 || !strings.Contains(got[0], "sethostname") { // not the earlier build, nor what buildctl says itself
		t.Fatalf("got %q", got)
	}
	if h := hint("exit code: 1 (buildkitd: " + got[0] + ")"); !strings.Contains(h, "ProtectHostname=no") {
		t.Errorf("no fix in %q", h)
	}
	if daemonErrors("", 0) != nil {
		t.Error("an external daemon has no log to read")
	}
}

// TestExplainMissingBase: the message names the image, the architecture and the line, and keeps BuildKit's
// own words, by which the catalog of fixes knows it.
func TestExplainMissingBase(t *testing.T) {
	// As buildctl 0.35.2 prints it (cmd/buildctl/main.go handleErr, solver/errdefs/source.go Print).
	out := "Dockerfile:2\n--------------------\n   1 |     # syntax\n   2 | >>> FROM node:24 AS build\n   3 |     RUN npm ci\n--------------------\nerror: failed to solve: node:24: failed to resolve source metadata for docker.io/library/node:24: no match for platform in manifest: not found\n"
	for _, msg := range []string{
		"[internal] load metadata for docker.io/library/node:24: no match for platform in manifest: not found",
		"error: failed to solve: node:24: failed to resolve source metadata for docker.io/library/node:24: no match for platform in manifest: not found",
	} {
		got := missingBase(msg, out, []string{"linux/riscv64"})
		if !strings.HasPrefix(got, "Dockerfile line 2, FROM node:24 AS build: node:24 has no riscv64 build.") {
			t.Errorf("%q", got)
		}
	}
	if got := missingBase("[internal] load metadata for ghcr.io/acme/x:1: no match for platform in manifest: not found", "", []string{"linux/arm64/v8"}); !strings.HasPrefix(got, "A base image of the build: ghcr.io/acme/x:1 has no arm64") {
		t.Errorf("%q", got)
	}
	if got := missingBase("process \"/bin/sh -c npm ci\" did not complete successfully: exit code: 1", out, nil); got != "" {
		t.Errorf("another failure: %q", got)
	}
}

func TestCauseOf(t *testing.T) {
	if c := causeOf("  feature `edition2024` is required"); !strings.Contains(c, "RAILPACK_RUST_VERSION") {
		t.Errorf("edition2024: %q", c)
	}
	if c := causeOf(`runc run failed: unable to start container process: error during container init: error mounting "proc" to rootfs at "/proc": operation not permitted`); !strings.Contains(c, `mounting "proc"`) {
		t.Errorf("a step that never started: %q", c)
	}
	if c := causeOf("Compiling serde v1.0.200"); c != "" {
		t.Errorf("plain line got a cause: %q", c)
	}
}

// D72: no git or archive is an empty context, only with an inline Dockerfile.
func TestEmptySourceNeedsInlineDockerfile(t *testing.T) {
	c := &Config{}
	if p, _ := ValidateSource(c, &builderv1.Source{}); p != "/source" {
		t.Errorf("no source and no inline Dockerfile: %q", p)
	}
	if p, _ := ValidateSource(c, &builderv1.Source{DockerfileInline: "FROM alpine", RootDir: "app"}); p != "/source/rootDir" {
		t.Errorf("an empty context with a root directory: %q", p)
	}
	dir := filepath.Join(t.TempDir(), "src")
	co, err := Fetch(t.Context(), c, &builderv1.Source{DockerfileInline: "FROM alpine"}, dir, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if ents, err := os.ReadDir(co.Root); err != nil || len(ents) != 0 || co.Root != dir {
		t.Errorf("empty context %q: %v %v", co.Root, ents, err)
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
