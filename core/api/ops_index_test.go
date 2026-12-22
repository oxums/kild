package api_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/component/index"
	"github.com/lu2000luk/kild/core/config"
)

// The component index over the API (D362): who may use it, what an empty official index says, and a
// component from install to uninstall. How far an index is trusted is tested in core/component/index.
func TestComponentIndexAPI(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	member := h.user(owner, "bob@example.com", "user")
	inst := config.Ref{Scope: config.ScopeInstance}
	const base, hello = "/v1/component-index", "/v1/component-index/e/hello"

	for _, r := range [][2]string{{"GET", base}, {"POST", base + "/refresh"}, {"GET", hello}, {"DELETE", hello + "/install"}} {
		member.fails(403, "forbidden", r[0], r[1], nil)
	}
	member.fails(403, "forbidden", "POST", hello+"/install", map[string]any{})
	member.fails(403, "forbidden", "PUT", hello+"/pin", map[string]any{"pinned": true})

	var l index.List
	owner.ok("GET", base, nil, &l)
	if len(l.Items) != 0 || len(l.Sources) != 1 || !l.Sources[0].Official || l.Sources[0].State != index.StateNotReady {
		t.Fatalf("without an official index: %+v", l)
	}
	if err := h.cfg.Set(inst, "flags.component-index", false, ""); err != nil {
		t.Fatal(err)
	}
	owner.fails(404, "feature_off", "GET", base, nil)
	if err := h.cfg.Set(inst, "flags.component-index", true, ""); err != nil {
		t.Fatal(err)
	}

	if testing.Short() {
		t.Skip("builds a binary")
	}
	exe := filepath.Join(t.TempDir(), "e-hello.exe")
	if msg, err := exec.Command("go", "build", "-o", exe, "github.com/lu2000luk/kild/core/component/testdata/e-hello").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, msg)
	}
	bin, err0 := os.ReadFile(exe)
	pub, err1 := component.NewMinisignSigner()
	key, err2 := component.NewMinisignSigner()
	m := component.PackageManifest{ID: "e/hello", Kind: "egress", Version: "1.0.0", Publisher: "Acme", Contracts: map[string]string{"component": "1", "egress": ">=1.0 <2"},
		Permissions: []component.Permission{{Name: "internet"}}}
	m.Run.Mode, m.Run.Binaries = component.ModeProcess, map[string]string{component.Platform(): "bin/e-hello.exe"}
	var pkg bytes.Buffer
	if err := errors.Join(err0, err1, err2, component.Pack(&pkg, m, []component.PackFile{{Path: "bin/e-hello.exe", Data: bin, Mode: 0o755}}, pub)); err != nil {
		t.Fatal(err)
	}
	h256 := sha256.Sum256(pkg.Bytes())
	sum, dir, now := hex.EncodeToString(h256[:]), t.TempDir(), time.Now()
	doc, err := json.Marshal(index.Doc{Type: index.DocType, Format: index.Format, Name: "acme", Version: 1, Created: now, Expires: now.Add(time.Hour),
		Publishers: map[string]index.Publisher{"acme": {Name: "Acme", Key: pub.Key.String()}},
		Components: []index.Entry{{ID: "e/hello", Kind: "egress", Name: "Hello", Summary: "Says hello.", Publisher: "acme", Versions: []index.Version{{Version: "1.0.0", Published: now,
			Contracts: m.Contracts, Permissions: m.Permissions, Packages: []index.Package{{Platforms: []string{component.Platform()}, SHA256: sum, Size: int64(pkg.Len())}}}}}}})
	if err := errors.Join(err, os.MkdirAll(filepath.Join(dir, "packages"), 0o750), os.WriteFile(filepath.Join(dir, "packages", sum+component.PackageExt), pkg.Bytes(), 0o600),
		os.WriteFile(filepath.Join(dir, index.FileName), doc, 0o600), os.WriteFile(filepath.Join(dir, index.SigName), key.Sign(doc, ""), 0o600),
		h.cfg.Set(inst, "component.index.urls", dir+" "+key.Key.String(), "")); err != nil {
		t.Fatal(err)
	}
	owner.ok("POST", base+"/refresh", nil, &l)
	if len(l.Items) != 1 || l.Items[0].ID != "e/hello" || l.Items[0].Latest == nil || l.Items[0].Latest.Blocked != "" {
		t.Fatalf("%+v", l)
	}

	owner.fails(404, "not_installed", "PUT", hello+"/pin", map[string]any{"pinned": true})
	owner.fails(422, "consent_needed", "POST", hello+"/install", map[string]any{})
	owner.fails(409, "review_again", "POST", hello+"/install", map[string]any{"consent": "0000"})
	var op index.Operation
	owner.ok("POST", hello+"/install", map[string]any{"consent": l.Items[0].Latest.Consent}, &op)
	var d index.Detail
	installed := func() {
		t.Helper()
		for end := time.Now().Add(60 * time.Second); d.Operation == nil || d.Operation.FinishedAt == nil; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("still installing: %+v", d.Operation)
			}
			d = index.Detail{}
			owner.ok("GET", hello, nil, &d)
		}
		if d.Operation.Phase != index.PhaseDone || d.Installed == nil || d.Installed.Version != "1.0.0" {
			t.Fatalf("%+v %+v", d.Operation, d.Installed)
		}
	}
	installed()
	owner.fails(409, "not_running", "DELETE", hello+"/install", nil)
	owner.ok("PUT", hello+"/pin", map[string]any{"pinned": true}, nil)
	d = index.Detail{}
	if owner.ok("GET", hello, nil, &d); !d.Installed.Pinned {
		t.Error("not pinned")
	}

	owner.ok("DELETE", "/v1/component-packages/"+url.PathEscape(d.Installed.File)+"?confirm=true", nil, nil)
	d = index.Detail{}
	if owner.ok("GET", hello, nil, &d); d.Installed != nil {
		t.Errorf("uninstalled and still listed as installed: %+v", d.Installed)
	}

	// Its file was deleted by hand: uninstalling removes what is left, and a second time there is nothing.
	owner.ok("POST", hello+"/install", map[string]any{"consent": d.Latest.Consent}, nil)
	installed()
	file := "/v1/component-packages/" + url.PathEscape(d.Installed.File) + "?confirm=true"
	if err := os.Remove(filepath.Join(h.host.PackagesDir(), d.Installed.File)); err != nil {
		t.Fatal(err)
	}
	owner.ok("POST", "/v1/component-packages/rescan", nil, nil)
	owner.ok("DELETE", file, nil, nil)
	d = index.Detail{}
	if owner.ok("GET", hello, nil, &d); d.Installed != nil {
		t.Errorf("%+v", d.Installed)
	}
	owner.fails(404, "", "DELETE", file, nil)
	res := owner.do("GET", "/v1/audit?action=component.&limit=50", nil, nil)
	var log bytes.Buffer
	_, _ = log.ReadFrom(res.Body)
	for _, a := range []string{"component.index.installed", "component.index.pinned", "component.package.removed"} {
		if !strings.Contains(log.String(), a) {
			t.Errorf("the audit log lacks %s: %s", a, log.String())
		}
	}
}
