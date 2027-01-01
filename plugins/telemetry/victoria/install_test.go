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
