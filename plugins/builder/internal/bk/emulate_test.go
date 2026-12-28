package bk

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/emulation"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

const own = "linux/" + runtime.GOARCH

func TestPlatforms(t *testing.T) {
	other := "linux/" + emulation.Others()[0]
	for name, c := range map[string]struct {
		cfg     Config
		want    []string
		refused string // what is said about other, "" when it is built
	}{
		"nothing set: all": {Config{}, append([]string{own}, "linux/"+emulation.Others()[0], "linux/"+emulation.Others()[1]), ""},
		"the setting narrows": {Config{Platforms: []string{own}}, []string{own},
			other + " is not built here: this builder builds " + own + " (platforms setting). Add " + other + " under Platforms in Settings, Components, or clear that list"},
		"only another": {Config{Platforms: []string{other}}, []string{other}, ""},
		"it never adds": {Config{Platforms: []string{own, "linux/s390x"}}, []string{own},
			other + " is not built here: this builder builds " + own + " (platforms setting). Add " + other + " under Platforms in Settings, Components, or clear that list"},
		"nothing is left": {Config{Platforms: []string{"linux/s390x"}}, nil,
			other + " is not built here: this builder builds nothing that this machine can make (platforms setting). Add " + other + " under Platforms in Settings, Components, or clear that list"},
		"somebody else's BuildKit": {Config{BuildkitAddress: "tcp://b:1"}, []string{own},
			other + " is not built here: this builder builds " + own + " (platforms setting). Add " + other + " under Platforms in Settings, Components, if the BuildKit at tcp://b:1 can build it"},
		"and what it can": {Config{BuildkitAddress: "tcp://b:1", Platforms: []string{other}}, []string{other}, ""},
	} {
		b := &Builder{Conf: func() *Config { return &c.cfg }}
		if got := b.Platforms(); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
		got := ""
		for _, e := range b.validate(&builderv1.BuildRequest{Source: &builderv1.Source{DockerfileInline: "FROM x"}, Platforms: []string{other}}).Errors {
			got += e.Message
		}
		if got != c.refused {
			t.Errorf("%s: refused with %q, want %q", name, got, c.refused)
		}
	}
	for _, c := range []struct {
		platforms []string
		address   string
		want      string
	}{{nil, "", ""}, {[]string{own}, "", ""}, {[]string{other}, "", emulation.Others()[0]}, {[]string{own, other + "/v8"}, "", emulation.Others()[0]}, {[]string{other}, "tcp://b:1", ""}} {
		if got := (&Config{BuildkitAddress: c.address}).emulates(c.platforms); got != c.want {
			t.Errorf("emulates %v at %q: %q, want %q", c.platforms, c.address, got, c.want)
		}
	}
}

// A step that crashes under emulation is explained. One that runs on the machine's own processor, fails
// like any other program or is not emulated at all is not.
func TestEmulatorCrash(t *testing.T) {
	const exit = `process \"/bin/sh -c npm ci\" did not complete successfully: exit code: `
	const said = "qemu: uncaught target signal 11 (Segmentation fault) - core dumped\n"
	// together: BuildKit sends what a step said and that it failed in one message, or in two.
	run := func(emulates, code, out string, together bool) string {
		p := newProgress(func(*builderv1.BuildResponse) {})
		p.emulates, p.stop = emulates, func() {}
		log := `"logs":[{"vertex":"sha256:a","stream":2,"data":"` + base64.StdEncoding.EncodeToString([]byte(out)) + `"}]`
		step := `"vertexes":[{"digest":"sha256:a","name":"[build 2/3] RUN npm ci","started":"2026-01-01T00:00:00Z"`
		failed := step + `,"error":"` + exit + code + `"}]`
		if together {
			p.apply(status(t, "{"+failed+","+log+"}"))
		} else {
			p.apply(status(t, "{"+step+"}],"+log+"}"))
			p.apply(status(t, "{"+failed+"}"))
		}
		return p.cause
	}
	for _, together := range []bool{false, true} {
		for _, code := range []string{"132", "133", "134", "139"} {
			if got := run("arm64", code, said, together); !strings.HasPrefix(got, "A program crashed under emulation (exit code "+code+"): this step ran for arm64 on this "+runtime.GOARCH+" machine.") || !strings.Contains(got, "$BUILDPLATFORM") {
				t.Errorf("%s: %q", code, got)
			}
		}
		if got := run("arm64", "1", said, together); !strings.HasPrefix(got, "A program crashed under emulation: this step") {
			t.Errorf("a crash inside npm: %q", got)
		}
		for name, got := range map[string]string{
			"not emulated":                   run("", "139", said, together),
			"the machine's own processor":    run("arm64", "139", "Segmentation fault\n", together),
			"a failure without the emulator": run("arm64", "1", "npm error\n", together),
		} {
			if got != "" {
				t.Errorf("%s: %q", name, got)
			}
		}
	}
}

// A step whose only program crashes never ends (TestEmulatedBuilds): the build is stopped once it is silent, and not while it goes on.
func TestEmulatorHang(t *testing.T) {
	const crash = "qemu: uncaught target signal 11 (Segmentation fault) - core dumped"
	for name, c := range map[string]struct {
		emulates string
		then     func(p *progress)
		stops    bool
	}{
		"silent": {"arm64", func(*progress) {}, true},
		"it goes on": {"arm64", func(p *progress) {
			for range 20 {
				time.Sleep(20 * time.Millisecond)
				p.log("sha256:a", "compiling", "stdout")
			}
		}, false},
		"it ends": {"arm64", func(p *progress) {
			p.apply(status(t, `{"vertexes":[{"digest":"sha256:a","name":"RUN x","completed":"2026-01-01T00:00:01Z"}]}`))
			time.Sleep(300 * time.Millisecond)
		}, false},
		"not emulated": {"", func(*progress) { time.Sleep(300 * time.Millisecond) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			stopped := make(chan struct{}, 9)
			p := newProgress(func(*builderv1.BuildResponse) {})
			p.emulates, p.hang, p.stop = c.emulates, 200*time.Millisecond, func() { stopped <- struct{}{} }
			p.apply(status(t, `{"vertexes":[{"digest":"sha256:a","name":"RUN x","started":"2026-01-01T00:00:00Z"}]}`))
			p.log("sha256:a", crash, "stderr")
			c.then(p)
			if c.stops {
				select {
				case <-stopped:
				case <-time.After(5 * time.Second):
				}
			}
			if p.hung.Load() != c.stops {
				t.Errorf("stopped: %v", p.hung.Load())
			}
			p.finishOpen()
		})
	}
}

func status(t *testing.T, line string) *solveStatus {
	t.Helper()
	got := &solveStatus{}
	if err := json.Unmarshal([]byte(line), got); err != nil {
		t.Fatal(err)
	}
	return got
}

// An image without a list of platforms: BuildKit only warns, and Kild ends the build before its first step.
func TestForeignBase(t *testing.T) {
	const warn = `{"warnings":[{"vertex":"sha256:a","short":"SW52YWxpZEJhc2VJbWFnZVBsYXRmb3JtOiBCYXNlIGltYWdlIGFjbWUvYXBwOjEgd2FzIHB1bGxlZCB3aXRoIHBsYXRmb3JtICJsaW51eC9hbWQ2NCIsIGV4cGVjdGVkICJsaW51eC9hcm02NCIgZm9yIGN1cnJlbnQgYnVpbGQ="}]}`
	for emulates, want := range map[string]string{"": "", "arm64": "acme/app:1 has no arm64 build. Start FROM an image that has one, or set the service's architecture to amd64, the only one it is made for. If the build only copies files out of it, say so: FROM --platform=linux/amd64 acme/app:1"} {
		stopped := false
		p := newProgress(func(*builderv1.BuildResponse) {})
		p.emulates, p.stop = emulates, func() { stopped = true }
		p.apply(status(t, warn))
		if p.foreignBase != want || stopped != (want != "") {
			t.Errorf("emulates %q: %q, stopped %v", emulates, p.foreignBase, stopped)
		}
	}
	if got := foreignBase(`InvalidBaseImagePlatform: Base image acme/files:1 was pulled with platform "linux/", expected "linux/arm64" for current build`); got != "" {
		t.Errorf("an image that names no processor: %q", got)
	}
	if got := foreignBase("FromAsCasing: 'as' and 'FROM' keywords' casing do not match (line 1)"); got != "" {
		t.Errorf("another warning: %q", got)
	}
}

// An installation of a Kild that dropped the emulators gets them when a build needs them, once, and the
// files its daemon runs from stay the ones they are.
func TestEmulatorsForAnOldInstallation(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("BuildKit is for Linux")
	}
	arch := emulation.Others()[1]
	if emulation.Here(emulation.Dir)[arch].Usable() {
		arch = emulation.Others()[0]
	}
	if emulation.Here(emulation.Dir)[arch].Usable() {
		t.Skip("this machine's kernel emulates everything already")
	}
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for _, f := range slices.Concat(helperBuildKit.Files, helperBuildKit.Extra, []string{"buildkit-qemu-s390x"}) {
		if err := tw.WriteHeader(&tar.Header{Name: "bin/" + f, Mode: 0o755, Typeflag: tar.TypeReg, Size: 3}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte("new"))
	}
	_ = tw.Close()
	_ = gz.Close()
	was := helperBuildKit.SHA256
	t.Cleanup(func() { helperBuildKit.SHA256 = was })
	sum := sha256.Sum256(b.Bytes())
	helperBuildKit.SHA256 = map[string]string{runtime.GOARCH: hex.EncodeToString(sum[:])}
	asked, down := 0, true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if asked++; down {
			http.Error(w, "no", http.StatusBadGateway)
			return
		}
		_, _ = w.Write(b.Bytes())
	}))
	defer srv.Close()

	c, d := &Config{WorkDir: t.TempDir(), HelperMirror: srv.URL, DownloadTimeoutSeconds: 30}, &Daemon{}
	bin := filepath.Join(c.WorkDir, "helpers", "buildkit@"+helperBuildKit.Version)
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range helperBuildKit.Files {
		if err := os.WriteFile(filepath.Join(bin, f), []byte("old"), 0o755); err != nil { //nolint:gosec // a program
			t.Fatal(err)
		}
	}
	if got, err := ensureHelper(t.Context(), c, filepath.Dir(bin), helperBuildKit); err != nil || got != bin || asked != 0 {
		t.Fatalf("a build for this machine needs no download: %q %v, asked %d", got, err, asked)
	}
	said := ""
	log := func(s string) { said += s }
	if err := d.Emulators(t.Context(), c, "", arch, log); err == nil || !strings.Contains(err.Error(), "needs BuildKit's emulator for it") || !strings.Contains(err.Error(), "502") {
		t.Fatalf("a mirror that is down: %v", err)
	}
	if !filesThere(bin, helperBuildKit.Files) {
		t.Fatal("the failed download took BuildKit away")
	}
	down = false
	for range 2 {
		if err := d.Emulators(t.Context(), c, "", arch, log); err != nil {
			t.Fatal(err)
		}
	}
	read := func(f string) string { x, _ := os.ReadFile(filepath.Join(bin, f)); return string(x) }
	if asked != 2 || !filesThere(bin, helperBuildKit.Extra) || read("buildkitd") != "old" || read(emulatorFile(arch)) != "new" || read("buildkit-qemu-s390x") != "" {
		t.Errorf("asked %d times, buildkitd %q, %s %q", asked, read("buildkitd"), emulatorFile(arch), read(emulatorFile(arch)))
	}
	if !strings.Contains(said, "fetching BuildKit's emulators") {
		t.Errorf("the log says %q", said)
	}
	if list, _ := os.ReadDir(filepath.Dir(bin)); len(list) != 1 {
		t.Errorf("a download was left: %v", list)
	}
}
