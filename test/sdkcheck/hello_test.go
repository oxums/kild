package sdkcheck

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/test/conformance"
)

// The components a newcomer starts from, under the real host and their kind's conformance suite.
// (TypeScript's is in sdk/ts/conformance_test.go.)
func TestSdkHello(t *testing.T) {
	root := filepath.Join("..", "..")
	for _, c := range []struct{ name, sdk, kind, file string }{
		{"rust egress", "rust", "egress", ""},
		{"python egress", "python", "egress", "sdk/python/template/main.py"},
		{"python storage", "python", "storage", "sdk/python/examples/disk.py"},
	} {
		t.Run(c.name, func(t *testing.T) {
			each(t, func(t *testing.T, s target) {
				if s.name != c.sdk {
					t.Skip("another SDK's")
				}
				def := component.Definition{ID: c.name, Mode: component.ModeProcess, Binary: s.args[0], Args: []string{filepath.Join(root, c.file)}}
				if c.sdk == "rust" { // next to examples/check
					def.Args = nil
					def.Binary = filepath.Join(filepath.Dir(filepath.Dir(s.args[0])), "hello-egress"+filepath.Ext(s.args[0]))
				}
				info, err := conformance.Discover(ctx(t), def, nil)
				if err != nil {
					t.Fatal(err)
				}
				def.ID = info.ID
				results, err := conformance.Run(t.Context(), conformance.Options{Kind: c.kind, Definition: def})
				if err != nil {
					t.Fatal(err)
				}
				conformance.Report(t, results)
			})
		})
	}
}

// Every .kpkg in KILD_SDK_PACKAGES (CI packs them with each template's pack.sh) installs on a host like this one and serves.
func TestSdkPackages(t *testing.T) {
	dir := os.Getenv("KILD_SDK_PACKAGES")
	if dir == "" {
		t.Skip("KILD_SDK_PACKAGES names no folder with .kpkg files: run `just sdk-packages`")
	}
	files, err := filepath.Glob(filepath.Join(dir, "*"+component.PackageExt))
	if err != nil || len(files) == 0 {
		t.Fatalf("no .kpkg in %s: %v", dir, err)
	}
	for _, file := range files {
		t.Run(filepath.Base(file), func(t *testing.T) {
			b, err := os.Open(file)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = b.Close() }()
			state := shortDir(t)
			h := component.New(component.Options{StateDir: state, Config: config.NewResolver(nil, map[string]any{
				"component.packages.allow_unsigned": true, "component.packages.dir": filepath.Join(state, "drop-in")})})
			if err := h.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				_ = h.Close(c)
			})
			st, err := h.AddPackage(ctx(t), filepath.Base(file), b, false)
			if runtime.GOOS != "linux" && strings.Contains(st.Error, "has no build for this host") {
				t.Skip("the Rust components are Linux programs")
			}
			if err != nil || st.State != component.PackageLoaded {
				t.Fatalf("%v: %+v", err, st)
			}
			info, err := h.Describe(ctx(t), st.ID)
			if err != nil {
				t.Fatal(err)
			}
			if python := strings.Contains(file, "disk") || strings.Contains(file, "python"); python && runtime.GOOS != "windows" && len(info.Requirements) == 0 {
				t.Error("the add form and the doctor do not show the Python it needs")
			}
			snap, err := h.Create(ctx(t), component.CreateRequest{Component: st.ID, Name: "packed", Config: json.RawMessage(info.Defaults)})
			if err != nil {
				t.Fatal(err)
			}
			eventually(t, 15*time.Second, "serving instance", func() bool { sn, _ := h.Get(snap.ID); return sn.State == component.StateServing })
		})
	}
}
