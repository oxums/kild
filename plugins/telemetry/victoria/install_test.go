package victoria

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/helpers"
)

func sumOf(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func tarball(t *testing.T, name string, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// installerFor is an installer for arch whose victoria-logs 1.56.0 comes from a test server.
func installerFor(t *testing.T, arch string, over map[string]any) (in *installer, gets *atomic.Int32, program []byte) {
	t.Helper()
	program, gets = []byte("downloaded"), &atomic.Int32{}
	blob := tarball(t, "victoria-logs-prod", program)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		gets.Add(1)
		_, _ = w.Write(blob)
	}))
	t.Cleanup(srv.Close)
	man := &helpers.Manifest{Schema: 1, Helpers: []helpers.Helper{{Name: "victoria-logs", Version: "1.56.0", Platforms: map[string]helpers.Artifact{
		"linux/amd64": {URL: srv.URL + "/a.tar.gz", SHA256: sumOf(blob), Archive: helpers.TarGz, Files: []string{"victoria-logs-prod"}}}}}}
	data := t.TempDir()
	m := helpers.New(helpers.Options{Config: config.NewResolver(nil, over), DataDir: data, Manifest: man, OS: "linux", Arch: arch})
	return &installer{m: m, dir: filepath.Join(data, "components", "x", "bin"), urlTmpl: defaultURL, timeout: time.Minute, log: slog.New(slog.DiscardHandler)}, gets, program
}

func put(t *testing.T, p string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o755); err != nil { //nolint:gosec // a program
		t.Fatal(err)
	}
}

// The folder of a server from before o/victoria used core/helpers: its programs
// are used while they are the released ones, and nothing is downloaded.
func TestVictoriaKeepsBinaries(t *testing.T) {
	logs := binary{name: "victoria-logs", repo: "VictoriaLogs", exe: "victoria-logs-prod", version: "v1.56.0"}
	old := []byte("the program of an earlier release")
	asset := "victoria-logs-linux-amd64-v1.56.0.tar.gz"
	was := released[asset]
	released[asset] = release{archive: was.archive, program: sumOf(old)}
	defer func() { released[asset] = was }()

	in, gets, _ := installerFor(t, "amd64", nil)
	put(t, in.path(logs), old)
	p, err := in.ensure(t.Context(), logs)
	if err != nil || p != in.path(logs) || gets.Load() != 0 {
		t.Fatalf("ensure = %s, %v after %d downloads; want the old file and none", p, err, gets.Load())
	}

	// Damaged: core/helpers downloads it into its own folder, and the old file stays.
	in, gets, program := installerFor(t, "amd64", nil)
	put(t, in.path(logs), []byte("half of it"))
	p, err = in.ensure(t.Context(), logs)
	if err != nil || !strings.HasPrefix(p, in.m.Dir()) || gets.Load() != 1 {
		t.Fatalf("ensure = %s, %v after %d downloads; want one into %s", p, err, gets.Load(), in.m.Dir())
	}
	if b, _ := os.ReadFile(p); !bytes.Equal(b, program) {
		t.Fatalf("the program is %q", b)
	}

	// A version of the admin's own, put there by hand: as before.
	in, gets, _ = installerFor(t, "amd64", nil)
	own := logs
	own.version = "v9.9.9"
	put(t, in.path(own), []byte("mine"))
	if p, err := in.ensure(t.Context(), own); err != nil || p != in.path(own) || gets.Load() != 0 {
		t.Fatalf("own version: %s, %v", p, err)
	}
}

// A server set up with a version that a later release no longer pins starts from
// the program it has, without a download (docs/36, the telemetry of a server without internet).
func TestVictoriaKeepsVersionAfterRaise(t *testing.T) {
	logs := binary{name: "victoria-logs", repo: "VictoriaLogs", exe: "victoria-logs-prod", version: "v1.56.0"}
	in, gets, _ := installerFor(t, "amd64", nil)
	first, err := in.ensure(t.Context(), logs)
	if err != nil || gets.Load() != 1 {
		t.Fatalf("%s, %v after %d downloads", first, err, gets.Load())
	}
	pin, _ := in.m.Manifest().Get("victoria-logs")
	asset := in.asset(logs)
	was := released[asset]
	released[asset] = release{archive: pin.Platforms["linux/amd64"].SHA256}
	defer func() { released[asset] = was }()

	raised := pin
	raised.Version = "1.57.0"
	in.m = helpers.New(helpers.Options{Config: config.NewResolver(nil, nil), DataDir: filepath.Dir(in.m.Dir()), OS: "linux", Arch: "amd64",
		Manifest: &helpers.Manifest{Schema: 1, Helpers: []helpers.Helper{raised}}})
	if p, err := in.ensure(t.Context(), logs); err != nil || p != first || gets.Load() != 1 {
		t.Fatalf("after the raise: %s, %v after %d downloads; want %s and no new one", p, err, gets.Load(), first)
	}
}

// Every build core/helpers pins is in released, so that it can still be checked after a later version replaced it.
func TestPinnedIsReleased(t *testing.T) {
	for _, b := range []binary{{name: "victoria-logs"}, {name: "victoria-metrics"}, {name: "victoria-traces"}} {
		h, _ := helpers.Embedded().Get(b.name)
		for on, art := range h.Platforms {
			asset := b.name + "-" + strings.ReplaceAll(on, "/", "-") + "-v" + h.Version + ".tar.gz"
			if released[asset].archive != art.SHA256 {
				t.Errorf("add %q: {archive: %q} to released in install.go, and keep the older ones", asset, art.SHA256)
			}
		}
	}
}

func TestComponentSettingsStillChooseTheBuild(t *testing.T) {
	blob := tarball(t, "victoria-logs-prod", []byte("mine"))
	var asked string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { asked = r.URL.Path; _, _ = w.Write(blob) }))
	defer srv.Close()
	b := binary{name: "victoria-logs", repo: "VictoriaLogs", exe: "victoria-logs-prod", version: "v9.0.0", sha256: strings.ToUpper(sumOf(blob))}

	in, _, _ := installerFor(t, "riscv64", nil)
	in.urlTmpl = srv.URL + "/{repo}/{version}/{asset}"
	p, err := in.ensure(t.Context(), b)
	if err != nil || !strings.HasPrefix(p, in.dir) {
		t.Fatalf("%s, %v; want it in %s, where a prune of the helpers does not take it", p, err, in.dir)
	}
	if asked != "/VictoriaLogs/v9.0.0/victoria-logs-linux-riscv64-v9.0.0.tar.gz" {
		t.Fatalf("asked for %s", asked)
	}

	b.sha256 = ""
	in, _, _ = installerFor(t, "amd64", nil)
	if _, err := in.ensure(t.Context(), b); err == nil || !strings.Contains(err.Error(), "set the logsSha256 setting") {
		t.Fatalf("an unknown version without a checksum: %v", err)
	}
	b.version, b.sha256 = "../../etc", sumOf(blob)
	if _, err := in.ensure(t.Context(), b); err == nil || !strings.Contains(err.Error(), "names a directory") {
		t.Fatalf("a version that is a path: %v", err)
	}
	b.version, b.sha256, in.ownDir = "v1.56.0", "", true
	if p, err := in.ensure(t.Context(), b); err != nil || !strings.HasPrefix(p, in.dir) {
		t.Fatalf("binDir set: %s, %v", p, err)
	}
}

// The versions in the settings' defaults are the ones core/helpers pins: a
// release that raises only one of them would download nothing it can check.
func TestDefaultVersionsArePinned(t *testing.T) {
	var sc struct {
		Properties map[string]struct {
			Default any `json:"default"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(instanceSchema, &sc); err != nil {
		t.Fatal(err)
	}
	for key, name := range map[string]string{"logsVersion": "victoria-logs", "metricsVersion": "victoria-metrics", "tracesVersion": "victoria-traces"} {
		h, ok := helpers.Embedded().Get(name)
		if !ok || sc.Properties[key].Default != "v"+h.Version {
			t.Errorf("%s is %v by default, and core/helpers/manifest.json pins %s %s", key, sc.Properties[key].Default, name, h.Version)
		}
	}
	if sc.Properties["downloadURL"].Default != defaultURL {
		t.Errorf("downloadURL's default is %v, defaultURL %s", sc.Properties["downloadURL"].Default, defaultURL)
	}
}

func TestPlatformError(t *testing.T) {
	m := func(arch string, over map[string]any) *helpers.Manager {
		return helpers.New(helpers.Options{Config: config.NewResolver(nil, over), DataDir: t.TempDir(), OS: "linux", Arch: arch})
	}
	if why := platformError(m("arm64", nil), &Config{Traces: true}); why != "" {
		t.Fatalf("arm64: %s", why)
	}
	why := platformError(m("mips64", nil), &Config{Traces: true})
	for _, want := range []string{"linux/mips64", "build of victoria-logs, victoria-metrics, victoria-traces", "helpers.victoria-logs.url, helpers.victoria-metrics.url, helpers.victoria-traces.url"} {
		if !strings.Contains(why, want) {
			t.Errorf("%q does not say %q", why, want)
		}
	}
	if why := platformError(m("mips64", nil), &Config{LogsSha256: "x", MetricsSha256: "x"}); why != "" {
		t.Errorf("builds named by the component's settings: %s", why)
	}
	over := map[string]any{}
	for _, n := range []string{"logs", "metrics", "traces"} {
		k := "helpers.victoria-" + n
		over[k+".version"], over[k+".url"], over[k+".sha256"] = "1.0.0", "https://example.com/x.tar.gz", strings.Repeat("a", 64)
	}
	if why := platformError(m("mips64", over), &Config{Traces: true}); why != "" {
		t.Errorf("builds named by helpers.*: %s", why)
	}
}
