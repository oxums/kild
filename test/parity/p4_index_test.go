package parity

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"crypto/sha256"
	"encoding/hex"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/component/index"
)

// The component index (docs/33 "index", D362), public API only: a third party's signed component
// installs from an index with a test key and serves, and an unsigned one is refused without the
// admin setting. The index is a folder, so the server under test must run on this machine.
func TestComponentIndex(t *testing.T) {
	c := item(t, "components.index")
	pub, key := testSigner(t), testSigner(t)
	bin := goBuild(t, "github.com/lu2000luk/kild/core/component/testdata/e-hello")
	dir := t.TempDir()
	version := func(id string, signer *component.MinisignSigner) index.Entry {
		m := component.PackageManifest{ID: id, Kind: "egress", Version: "1.0.0", Publisher: "Parity", Contracts: map[string]string{"component": "1", "egress": ">=1.0 <2"},
			Permissions: []component.Permission{{Name: "internet"}}}
		file := map[bool]string{true: "bin/e-hello.exe", false: "bin/e-hello"}[runtime.GOOS == "windows"]
		m.Run.Mode, m.Run.Binaries = component.ModeProcess, map[string]string{component.Platform(): file}
		var b bytes.Buffer
		if err := component.Pack(&b, m, []component.PackFile{{Path: file, Data: bin, Mode: 0o755}}, signer); err != nil {
			t.Fatal(err)
		}
		h := sha256.Sum256(b.Bytes())
		sum := hex.EncodeToString(h[:])
		if err := errors.Join(os.MkdirAll(filepath.Join(dir, "packages"), 0o755), os.WriteFile(filepath.Join(dir, "packages", sum+component.PackageExt), b.Bytes(), 0o644)); err != nil {
			t.Fatal(err)
		}
		return index.Entry{ID: id, Kind: "egress", Name: "Hello", Summary: "Says hello.", Versions: []index.Version{{Version: "1.0.0", Published: time.Now(), Contracts: m.Contracts,
			Permissions: m.Permissions, Packages: []index.Package{{Platforms: []string{component.Platform()}, SHA256: sum, Size: int64(b.Len())}}}}}
	}
	signed, unsigned := version("e/hello", pub), version("e/unsigned", nil)
	signed.Publisher, unsigned.Publisher = "parity", "nobody"
	doc, err := json.Marshal(index.Doc{Type: index.DocType, Format: index.Format, Name: "parity", Version: time.Now().Unix(), Created: time.Now(), Expires: time.Now().Add(time.Hour),
		Publishers: map[string]index.Publisher{"parity": {Name: "Parity", Key: pub.Key.String()}, "nobody": {Name: "Nobody"}}, Components: []index.Entry{signed, unsigned}})
	if err := errors.Join(err, os.WriteFile(filepath.Join(dir, index.FileName), doc, 0o644), os.WriteFile(filepath.Join(dir, index.SigName), key.Sign(doc, ""), 0o644)); err != nil {
		t.Fatal(err)
	}
	setInstance(t, c, "component.index.urls", dir+" "+key.Key.String())

	var list index.List
	c.ok(t, "POST", "/v1/component-index/refresh", nil, &list)
	if len(list.Sources) != 1 || list.Sources[0].Error != "" || len(list.Items) != 2 {
		t.Fatalf("%+v", list)
	}
	var d index.Detail
	c.ok(t, "GET", "/v1/component-index/e/unsigned", nil, &d)
	if d.Latest == nil || d.Latest.BlockedTag != "Not signed" {
		t.Fatalf("%+v", d.Latest)
	}
	if err := c.call("POST", "/v1/component-index/e/unsigned/install", map[string]any{"consent": d.Latest.Consent}, nil); err == nil {
		t.Fatal("an unsigned component was installed without the admin setting")
	}

	d = index.Detail{}
	c.ok(t, "GET", "/v1/component-index/e/hello", nil, &d)
	c.ok(t, "POST", "/v1/component-index/e/hello/install", map[string]any{"consent": d.Latest.Consent}, nil)
	eventually(t, func() string { return "e/hello was not installed: " + d.Operation.Error }, func() bool {
		d = index.Detail{}
		return c.call("GET", "/v1/component-index/e/hello", nil, &d) == nil && d.Operation != nil && d.Operation.Phase == index.PhaseDone
	})
	t.Cleanup(func() {
		_ = c.call("DELETE", "/v1/component-packages/"+url.PathEscape(d.Installed.File)+"?confirm=true", nil, nil)
	})
	var comp compView
	c.ok(t, "POST", "/v1/components", map[string]any{"component": "e/hello", "name": "Parity index"}, &comp)
	t.Cleanup(func() {
		_ = c.call("DELETE", "/v1/components/"+comp.ID+"?confirm="+url.QueryEscape(comp.Name), nil, nil)
	})
	if v := waitComponent(t, c, comp.ID, "served", func(v compView) bool { return v.State == "serving" }); v.Tier != string(component.TierVerified) {
		t.Errorf("tier %s", v.Tier)
	}
}

func testSigner(t *testing.T) *component.MinisignSigner {
	t.Helper()
	s, err := component.NewMinisignSigner()
	if err != nil {
		t.Fatal(err)
	}
	return s
}
