package bk

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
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
