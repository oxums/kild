package parity

import (
	"net/url"
	"os"
	"path/filepath"
	"testing"
)

// Components written in Rust and Python (docs/33 "sdks", D366): the packages of the hello components
// load through the public API and serve. `just sdk-packages` makes them; what the SDKs do in detail is test/sdkcheck.
func TestComponentSdks(t *testing.T) {
	c := item(t, "components.sdks")
	dir := os.Getenv("KILD_SDK_PACKAGES")
	files, _ := filepath.Glob(filepath.Join(dir, "*.kpkg"))
	if dir == "" || len(files) == 0 {
		t.Skip("needs the packages of the Rust and Python components: run `just sdk-packages dist`, then set KILD_SDK_PACKAGES to that folder")
	}
	setInstance(t, c, "component.packages.allow_unsigned", true)
	for _, f := range files {
		t.Run(filepath.Base(f), func(t *testing.T) {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			v := upload(t, c, filepath.Base(f), b)
			t.Cleanup(func() {
				_ = c.call("DELETE", "/v1/component-packages/"+url.PathEscape(filepath.Base(f))+"?confirm=true", nil, nil)
			})
			if v.State != "loaded" {
				t.Fatalf("%+v", v)
			}
			var comp compView
			c.ok(t, "POST", "/v1/components", map[string]any{"component": v.ID, "name": "Parity " + v.ID}, &comp)
			t.Cleanup(func() {
				_ = c.call("DELETE", "/v1/components/"+comp.ID+"?confirm="+url.QueryEscape(comp.Name), nil, nil)
			})
			waitComponent(t, c, comp.ID, "served", func(v compView) bool { return v.State == "serving" })
		})
	}
}
