package templates_test

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/templates"
	bundled "github.com/lu2000luk/kild/templates"
)

func recorded(t *testing.T) map[string][]string {
	t.Helper()
	var m map[string][]string
	if err := json.Unmarshal(bundled.Platforms, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// templates/platforms.json covers the gallery well enough to be worth something, and says for riscv64
// what the registries said when it was recorded.
func TestPlatformsFile(t *testing.T) {
	c, err := templates.NewCatalog(bundled.FS)
	if err != nil {
		t.Fatal(err)
	}
	m := recorded(t)
	total, known := 0, 0
	for _, tpl := range c.List() {
		for _, s := range tpl.Services {
			if s.Image != "" {
				total++
				if len(m[s.Image]) > 0 {
					known++
				} else {
					t.Logf("%s: %s is not recorded: KILD_RECORD_PLATFORMS=1 go test ./core/templates -run TestRecordPlatforms", tpl.ID, s.Image)
				}
			}
		}
		if img, _ := tpl.Unbuilt(m, []string{"amd64"}); img != "" {
			t.Errorf("%s cannot run on x86-64: %s", tpl.ID, img)
		}
	}
	// A new version that nobody recorded yet is not marked, which is no reason to fail a build.
	if known*10 < total*9 {
		t.Errorf("only %d of %d images are recorded", known, total)
	}
	riscv := []string{"riscv64"}
	if img, _ := c.Get("postgres").Unbuilt(m, riscv); img != "" {
		t.Errorf("postgres runs on riscv64, and is marked for %s", img)
	}
	if img, has := c.Get("mariadb").Unbuilt(m, riscv); !strings.HasPrefix(img, "mariadb:") || len(has) == 0 {
		t.Errorf("mariadb on riscv64: %q, %v", img, has)
	}
	if img, _ := c.Get("mariadb").Unbuilt(m, []string{"riscv64", "arm64"}); img != "" {
		t.Errorf("with an arm64 node mariadb runs, and is marked for %s", img)
	}
	if img, _ := c.Get("mariadb").Unbuilt(nil, riscv); img != "" {
		t.Errorf("not recorded is not missing: %s", img)
	}
}

// TestRecordPlatforms adds the images platforms.json lacks, keeps what it cannot look up (Docker Hub
// answers about 100 of these an hour), and drops what no template uses any more. "refresh" looks all of them up again.
func TestRecordPlatforms(t *testing.T) {
	mode := os.Getenv("KILD_RECORD_PLATFORMS")
	if mode == "" {
		t.Skip("set KILD_RECORD_PLATFORMS=1 to ask the registries (or =refresh to ask for every image again)")
	}
	c, err := templates.NewCatalog(bundled.FS)
	if err != nil {
		t.Fatal(err)
	}
	reg, err := registry.Open(registry.Options{Config: config.NewResolver(nil, nil), Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	old, out := recorded(t), map[string][]string{}
	for _, tpl := range c.List() {
		for _, s := range tpl.Services {
			if s.Image == "" || out[s.Image] != nil {
				continue
			}
			if has := old[s.Image]; has != nil {
				out[s.Image] = has
				if mode != "refresh" {
					continue
				}
			}
			p, err := reg.Platforms(context.Background(), s.Image, "")
			if err != nil {
				t.Logf("%s: %v", s.Image, err)
				continue
			}
			has := []string{}
			for _, a := range []string{"amd64", "arm64", "riscv64"} {
				if p.Has(a) {
					has = append(has, a)
				}
			}
			out[s.Image] = has
		}
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("../../templates/platforms.json", append(b, '\n'), 0o644); err != nil { //nolint:gosec // a source file
		t.Fatal(err)
	}
}
