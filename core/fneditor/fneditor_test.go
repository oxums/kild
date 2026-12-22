package fneditor

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha512"
	"encoding/base64"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

func tgz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(body))
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

func sri512(b []byte) string {
	h := sha512.Sum512(b)
	return "sha512-" + base64.StdEncoding.EncodeToString(h[:])
}

func TestSRI(t *testing.T) {
	s, err := parseSRI(sri512([]byte("abc")))
	if err != nil {
		t.Fatal(err)
	}
	s.h.Write([]byte("abc"))
	if err := s.check(); err != nil {
		t.Fatalf("matching hash refused: %v", err)
	}
	s, _ = parseSRI(sri512([]byte("abc")))
	s.h.Write([]byte("abd"))
	if err := s.check(); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("a different file was accepted: %v", err)
	}
	for _, bad := range []string{"", "md5-AAAA", "sha512-not base64!"} {
		if _, err := parseSRI(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestUnpack(t *testing.T) {
	ok := tgz(t, map[string]string{"package/dist/out/a.js": "a", "package/dist/package.json": `{"version":"1.91.1"}`, "package/README.md": "skip me"})
	dir := t.TempDir()
	if err := unpack(bytes.NewReader(ok), dir, "package/dist", 1<<20); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "out", "a.js")); string(b) != "a" {
		t.Fatalf("out/a.js = %q", b)
	}
	if _, err := os.Stat(filepath.Join(dir, "README.md")); err == nil {
		t.Fatal("a file outside the root was unpacked")
	}
	if v := buildVersion(dir); v != "1.91.1" {
		t.Fatalf("version %q", v)
	}
	evil := tgz(t, map[string]string{"package/dist/../../etc/x": "no"})
	if err := unpack(bytes.NewReader(evil), t.TempDir(), "package/dist", 1<<20); err != nil {
		// cleaned to etc/x, outside the root: skipped, so nothing is found
		if !strings.Contains(err.Error(), "nothing under") {
			t.Fatalf("unexpected error %v", err)
		}
	}
	big := tgz(t, map[string]string{"r/a": strings.Repeat("x", 100), "r/b": strings.Repeat("y", 100)})
	if err := unpack(bytes.NewReader(big), t.TempDir(), "r", 150); err == nil || !strings.Contains(err.Error(), "max_unpacked_bytes") {
		t.Fatalf("archive bomb guard: %v", err)
	}
	if err := unpack(bytes.NewReader(ok), t.TempDir(), "elsewhere", 1<<20); err == nil || !strings.Contains(err.Error(), "functions.editor.vscode.root") {
		t.Fatalf("wrong root: %v", err)
	}
}

func TestFetchFromFile(t *testing.T) {
	arc := tgz(t, map[string]string{"vscode-web/out/vs/workbench/workbench.web.main.internal.js": "//", "vscode-web/package.json": `{"version":"1.151.0","type":"module"}`})
	src := filepath.Join(t.TempDir(), "vscode.tar.gz")
	if err := os.WriteFile(src, arc, 0o644); err != nil {
		t.Fatal(err)
	}
	// No pinned integrity: the checksum published next to the archive.
	if err := os.WriteFile(src+".sri", []byte(sri512(arc)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config.NewResolver(config.NewMemStore(), nil)
	set := func(k string, v any) {
		if err := cfg.Set(config.Instance[0], k, v, "test"); err != nil {
			t.Fatal(err)
		}
	}
	set(SetURL.Key, "file:///"+filepath.ToSlash(src))
	set(SetRoot.Key, "vscode-web")
	set(SetIntegrity.Key, "")
	c := &Cache{Dir: t.TempDir(), Config: cfg}
	c.Ensure()
	deadline := time.Now().Add(10 * time.Second)
	for c.Status().State == StateDownloading && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	st := c.Status()
	if st.State != StateReady || st.Version != "1.151.0" {
		t.Fatalf("status %+v", st)
	}
	if dir, ok := c.Path(st.Key); !ok || !ESM(dir) {
		t.Fatal("ready ES module build has no path, or is not seen as ESM")
	}
	if _, ok := c.Path("../x"); ok {
		t.Fatal("a key with a path was accepted")
	}

	set(SetIntegrity.Key, sri512([]byte("something else")))
	c.Ensure()
	// Missing too: Ensure can land while the first download is still clearing; that one then starts this.
	for st := c.Status().State; (st == StateDownloading || st == StateMissing) && time.Now().Before(deadline); st = c.Status().State {
		time.Sleep(20 * time.Millisecond)
	}
	if st := c.Status(); st.State != StateFailed || !strings.Contains(st.Error, "does not match") {
		t.Fatalf("a mismatching download: %+v", st)
	}
}

func TestWorkbenchPage(t *testing.T) {
	var buf bytes.Buffer
	err := WriteWorkbench(&buf, Workbench{Base: "/editor/vscode/abc", ExtPath: "/editor/ext/123", FunctionID: "res_1", Name: `</script><script>alert(1)</script>`, Dashboard: "/p/x", Dark: true,
		SamePath: "/editor/webview/abc", ProbeMs: 2000})
	if err != nil {
		t.Fatal(err)
	}
	page := buf.String()
	if strings.Contains(page, "<script>alert(1)") {
		t.Fatal("the function name was not escaped")
	}
	for _, want := range []string{`"kild.functionId":"res_1"`, "/editor/vscode/abc/out/vs/loader.js", "Default Dark Modern", `"scheme":"kildfn"`, "webviewEndpoint",
		`<script src="/editor/ext/123/media/boot.js"></script>`, "boot.installSubtle()", `same: "/editor/webview/abc"`, " 2000 , fetch)", `s.src = "/editor/vscode/abc" + "/out/vs/code/browser/workbench/workbench.js"`} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %s", want)
		}
	}
	buf.Reset()
	if err := WriteWorkbench(&buf, Workbench{Base: "/editor/vscode/abc", ESM: true, ExtPath: "/e", FunctionID: "res_1", Name: "fn", Gallery: "https://open-vsx.org/vscode/gallery", ItemURL: "https://open-vsx.org/vscode/item", CompileOnSave: true}); err != nil {
		t.Fatal(err)
	}
	page = buf.String()
	for _, want := range []string{"workbench.web.main.internal.js", "workbench.web.main.internal.css", "nls.messages.js", `type="module"`, "_VSCODE_FILE_ROOT",
		`"resourceUrlTemplate":"https://open-vsx.org/vscode/unpkg/{publisher}/{name}/{version}/{path}"`, `"kild.galleryEnabled":true`, `"kild.compile.onSave":true`} {
		if !strings.Contains(page, want) {
			t.Errorf("ESM page lacks %s", want)
		}
	}
	if strings.Contains(page, "loader.js") {
		t.Error("ESM page loads the AMD loader")
	}
	if !strings.Contains(page, "await window.kildWebview;\nconst config") {
		t.Error("the ESM page starts VS Code before it knows where webviews load from")
	}
	if strings.Contains(page, "vscode-cdn.net") {
		t.Error("the page names Microsoft's CDN without functions.editor.webview_origin cdn")
	}
	buf.Reset()
	if err := WriteWorkbench(&buf, Workbench{Base: "/b", ESM: true, ExtPath: "/e", FunctionID: "res_1", Name: "fn", Webview: "cdn"}); err != nil || !strings.Contains(buf.String(), "vscode-cdn.net/stable/{{commit}}/") {
		t.Errorf("cdn: %v", err)
	}
	rec := httptest.NewRecorder()
	WriteNotice(rec, Notice{Title: "T", Body: "<b>", Status: "/v1/function-editor", Back: "/"})
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "<b>") {
		t.Fatalf("notice: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	WriteNotice(rec, Notice{Title: "Couldn't prepare the editor", Body: "boom", Error: true, Fix: DownloadFix, Status: "/v1/function-editor", Retry: "/r", Back: "/"})
	if b := rec.Body.String(); !strings.Contains(b, "Copy error") || strings.Contains(b, `id="prog"`) || !strings.Contains(b, "functions.editor.vscode.url") || !strings.Contains(b, "<svg") {
		t.Fatalf("error notice: %s", b)
	}
	if _, hash := Ext(); len(hash) != 12 {
		t.Fatalf("extension hash %q", hash)
	}
}

func TestIsWebviewHost(t *testing.T) {
	h := strings.Repeat("0a1b2c3d", 6) + "4e5f" // 52 base-32 characters
	for host, want := range map[string]bool{h + ".localhost:7780": true, h + ".kild.example.com": true, "localhost:7780": false, "kild.example.com": false,
		strings.ToUpper(h) + ".localhost": false, h[:51] + ".localhost": false, strings.Repeat("z", 52) + ".x": false} {
		if IsWebviewHost(host) != want {
			t.Errorf("IsWebviewHost(%q) = %v", host, !want)
		}
	}
}
