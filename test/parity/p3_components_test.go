package parity

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/component/nativeshim/nativetest"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
)

// P3 components (docs/28, components agent; D99, D100): a package dropped in
// loads, a native library loads through the kild-shim host, crashing either
// leaves the platform serving and the component restarted; feature flags per
// instance and per project gate a real surface. Public API only.

type pkgView struct {
	File, State, Error, ID, Tier, Signer, Mode string
}

type compView struct {
	ID, Name, State, Mode, Tier, LastError string
	Restarts                               int
	Package                                *struct{ File string }
}

// upload PUTs a .kpkg as the body (the API way of dropping a file in).
func upload(t *testing.T, c *client, file string, data []byte) pkgView {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, c.base+"/v1/component-packages/"+url.PathEscape(file)+"?replace=true", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	res, err := c.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("upload %s: %d %s", file, res.StatusCode, b)
	}
	var v pkgView
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func setInstance(t *testing.T, c *client, key string, value any) {
	t.Helper()
	c.ok(t, "PUT", "/v1/config/instance/"+key, map[string]any{"value": value, "confirm": true}, nil)
	t.Cleanup(func() { _ = c.call("DELETE", "/v1/config/instance/"+key, nil, nil) })
}

func waitComponent(t *testing.T, c *client, id, what string, ok func(compView) bool) compView {
	t.Helper()
	var v compView
	eventually(t, func() string { return fmt.Sprintf("component %s never %s: %+v", id, what, v) }, func() bool {
		var got struct{ Instance compView } // GET answers {instance, transitions}
		err := c.call("GET", "/v1/components/"+id, nil, &got)
		v = got.Instance
		return err == nil && ok(v)
	})
	return v
}

func healthy(t *testing.T, c *client) {
	t.Helper()
	var h struct{ Status string }
	c.ok(t, "GET", "/v1/health", nil, &h)
	if h.Status != "ok" {
		t.Fatalf("health %q", h.Status)
	}
}

func goBuild(t *testing.T, pkg string) []byte {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "bin")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if out, err := exec.Command("go", "build", "-o", bin, pkg).CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", pkg, err, out)
	}
	b, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestComponentDropInPackage(t *testing.T) {
	c := item(t, "components.drop-in")
	bin := goBuild(t, "github.com/lu2000luk/kild/core/component/testdata/e-hello")
	helloBin := map[bool]string{true: "bin/e-hello.exe", false: "bin/e-hello"}[runtime.GOOS == "windows"] // Windows runs programs by extension
	m := component.PackageManifest{ID: "e/hello", Kind: "egress", Version: "1.0.0", Publisher: "Parity", Contracts: map[string]string{"egress": "1"}}
	m.Run.Mode = component.ModeProcess
	m.Run.Binaries = map[string]string{component.Platform(): helloBin}
	pack := func(s *component.MinisignSigner) []byte {
		var b bytes.Buffer
		if err := component.Pack(&b, m, []component.PackFile{{Path: helloBin, Data: bin, Mode: 0o755}}, s); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}

	// Unsigned is refused by default, saying how to fix it.
	if v := upload(t, c, "hello.kpkg", pack(nil)); v.State != "rejected" || !strings.Contains(v.Error, "not signed") {
		t.Fatalf("unsigned: %+v", v)
	}
	// Signed with a key the admin trusts: loaded, tier verified.
	signer, err := component.NewMinisignSigner()
	if err != nil {
		t.Fatal(err)
	}
	setInstance(t, c, "component.packages.trusted_keys", signer.Key.String())
	v := upload(t, c, "hello.kpkg", pack(signer))
	if v.State != "loaded" || v.ID != "e/hello" || v.Tier != "verified" || v.Signer != "trusted" {
		t.Fatalf("signed: %+v", v)
	}
	t.Cleanup(func() { _ = c.call("DELETE", "/v1/component-packages/hello.kpkg?confirm=true", nil, nil) })
	var list struct{ Items []pkgView }
	c.ok(t, "GET", "/v1/component-packages", nil, &list)
	if len(list.Items) == 0 {
		t.Fatal("the package list is empty")
	}

	var comp compView
	c.ok(t, "POST", "/v1/components", map[string]any{"component": "e/hello", "name": "Parity hello"}, &comp)
	t.Cleanup(func() {
		_ = c.call("DELETE", "/v1/components/"+comp.ID+"?confirm="+url.QueryEscape(comp.Name), nil, nil)
	})
	comp = waitComponent(t, c, comp.ID, "served", func(v compView) bool { return v.State == "serving" })
	if comp.Tier != "verified" || comp.Package == nil || comp.Package.File != "hello.kpkg" {
		t.Errorf("view: %+v", comp)
	}

	// Crash it: the platform keeps serving and the supervisor restarts it.
	c.ok(t, "POST", "/v1/components/"+comp.ID+"/crash?confirm=true", nil, nil)
	healthy(t, c)
	comp = waitComponent(t, c, comp.ID, "restarted", func(v compView) bool { return v.State == "serving" && v.Restarts >= 1 })
	healthy(t, c)
	// In use: the package can't be removed.
	c.fails(t, http.StatusConflict, "package_in_use", "DELETE", "/v1/component-packages/hello.kpkg?confirm=true", nil)
}

func TestComponentNativeShim(t *testing.T) {
	c := item(t, "components.native-shim")
	info, _ := proto.Marshal(&componentv1.GetInfoResponse{Id: "e/native-parity", Kind: "egress", Version: "0.1.0", DisplayName: "Native parity",
		Contracts:      []*componentv1.ContractVersion{{Name: "component", Versions: []string{"1.0"}}, {Name: "egress", Versions: []string{"1.0"}}},
		InstanceSchema: []byte(`{"type":"object","properties":{"crash":{"type":"boolean","default":false}}}`), ConfigVersion: 1})
	lib, shim := nativetest.Build(t, info)
	data, err := os.ReadFile(lib)
	if err != nil {
		t.Fatal(err)
	}
	setInstance(t, c, "component.shim.binary", shim)
	setInstance(t, c, "component.packages.allow_unsigned", true)
	m := component.PackageManifest{ID: "e/native-parity", Kind: "egress", Version: "0.1.0", Contracts: map[string]string{"egress": "1"}}
	m.Run.Mode = component.ModeNative
	m.Run.Binaries = map[string]string{component.Platform(): "lib/" + filepath.Base(lib)}
	var b bytes.Buffer
	if err := component.Pack(&b, m, []component.PackFile{{Path: "lib/" + filepath.Base(lib), Data: data}}, nil); err != nil {
		t.Fatal(err)
	}
	v := upload(t, c, "native-parity.kpkg", b.Bytes())
	if v.State != "loaded" || v.Mode != "native" || v.Tier != "community" {
		t.Fatalf("native package: %+v", v)
	}
	t.Cleanup(func() { _ = c.call("DELETE", "/v1/component-packages/native-parity.kpkg?confirm=true", nil, nil) })

	var comp compView
	c.ok(t, "POST", "/v1/components", map[string]any{"component": "e/native-parity"}, &comp)
	t.Cleanup(func() {
		_ = c.call("DELETE", "/v1/components/"+comp.ID+"?confirm="+url.QueryEscape(comp.Name), nil, nil)
	})
	comp = waitComponent(t, c, comp.ID, "served through the shim", func(v compView) bool { return v.State == "serving" })
	if comp.Mode != "native" {
		t.Errorf("mode %s", comp.Mode)
	}

	// A segfault inside the library ("Test connection" with crash on): the call fails, kild does not.
	_ = c.call("POST", "/v1/components/"+comp.ID+"/test", map[string]any{"config": map[string]any{"crash": true}}, nil)
	healthy(t, c)
	comp = waitComponent(t, c, comp.ID, "restarted after the segfault", func(v compView) bool { return v.State == "serving" && v.Restarts >= 1 })
	if !strings.Contains(comp.LastError, "native library") {
		t.Errorf("the crash is not explained: %q", comp.LastError)
	}
	// Killing the shim process.
	c.ok(t, "POST", "/v1/components/"+comp.ID+"/crash?confirm=true", nil, nil)
	waitComponent(t, c, comp.ID, "restarted after the kill", func(v compView) bool { return v.State == "serving" && v.Restarts >= 2 })
	healthy(t, c)
}

func TestFeatureFlags(t *testing.T) {
	c := item(t, "flags.instance-project")
	type flag struct {
		Key                           string
		Stage                         string
		Instance, Enabled, PerProject bool
		Project                       *bool
		Source                        string
	}
	find := func(items []flag, key string) flag {
		for _, f := range items {
			if f.Key == key {
				return f
			}
		}
		t.Fatalf("flag %s is not listed", key)
		return flag{}
	}
	var list struct{ Items []flag }
	c.ok(t, "GET", "/v1/flags", nil, &list)
	f := find(list.Items, "sandbox.enabled")
	if !f.Instance || !f.PerProject || f.Stage == "" {
		t.Fatalf("sandbox.enabled: %+v", f)
	}

	// Off for one project only: that project's sandboxes are refused, another's are not.
	p := newProject(t, c)
	other := newProject(t, c)
	var got flag
	c.ok(t, "PUT", "/v1/flags/sandbox.enabled", map[string]any{"enabled": false, "projectId": p.ID}, &got)
	if got.Enabled || got.Project == nil || *got.Project || !got.Instance {
		t.Fatalf("after turning it off for the project: %+v", got)
	}
	c.ok(t, "GET", "/v1/flags?projectId="+p.ID, nil, &list)
	if f := find(list.Items, "sandbox.enabled"); f.Enabled || f.Source != "override" {
		t.Errorf("project view: %+v", f)
	}
	c.fails(t, http.StatusForbidden, "sandboxes_disabled", "POST", p.envPath()+"/sandboxes?wait=false", map[string]any{"name": "flagged"})
	var sb struct{ ID string }
	c.ok(t, "POST", other.envPath()+"/sandboxes?wait=false", map[string]any{"name": "allowed"}, &sb)
	_ = c.call("DELETE", "/v1/sandboxes/"+sb.ID+"?confirm=true", nil, nil)

	// Reset: the project inherits the instance value again.
	got = flag{}
	c.ok(t, "DELETE", "/v1/flags/sandbox.enabled?projectId="+p.ID, nil, &got)
	if !got.Enabled || got.Project != nil {
		t.Errorf("after reset: %+v", got)
	}
	c.fails(t, http.StatusNotFound, "", "PUT", "/v1/flags/no.such.flag", map[string]any{"enabled": true})
}
