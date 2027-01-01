package nixpacks

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/plugins/builder/internal/bk"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const samplePlan = `{"providers":[],"buildImage":"ghcr.io/railwayapp/nixpacks:ubuntu","variables":{"NODE_ENV":"production"},
"phases":{"build":{"cmds":["npm run build"]},"install":{"cmds":["npm ci"]},"setup":{"nixPkgs":["nodejs_18","npm-9_x"]}},"start":{"cmd":"npm run start"}}`

// TestMain lets the test binary play the nixpacks CLI (KILD_FAKE_NIXPACKS=1).
func TestMain(m *testing.M) {
	if os.Getenv("KILD_FAKE_NIXPACKS") == "1" {
		args := os.Args[1:]
		switch args[0] {
		case "detect":
			fmt.Println("node")
		case "plan":
			fmt.Println(samplePlan)
		case "build":
			out := args[3]
			_ = os.MkdirAll(filepath.Join(out, ".nixpacks"), 0o755)
			_ = os.WriteFile(filepath.Join(out, ".nixpacks", "Dockerfile"), []byte("FROM scratch\n"), 0o644)
			_ = os.WriteFile(filepath.Join(out, ".nixpacks", "nixpkgs-0a.nix"), []byte("openssl_3"), 0o644)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func fe(t *testing.T, binary string) *frontend {
	var cfg sdk.Config[Config]
	raw, err := bk.WithDefaults(instanceSchema, json.RawMessage(fmt.Sprintf(`{"binary":%q}`, binary)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Set(raw); err != nil {
		t.Fatal(err)
	}
	return &frontend{cfg: &cfg}
}

func TestToPlan(t *testing.T) {
	p, err := ToPlan("node", []byte(samplePlan))
	if err != nil {
		t.Fatal(err)
	}
	if p.Language != "node" || p.StartCommand != "npm run start" || p.InstallCommand != "npm ci" || p.BuildCommand != "npm run build" {
		t.Fatalf("plan %+v", p)
	}
	if got := []string{p.Steps[0].Id, p.Steps[1].Id, p.Steps[2].Id}; strings.Join(got, ",") != "setup,install,build" {
		t.Fatalf("step order %v", got)
	}
}

func TestMissingBinarySaysHowToInstall(t *testing.T) {
	_, err := fe(t, "nixpacks-not-installed-here").binary()
	if err == nil || !strings.Contains(err.Error(), "nixpacks.com/install.sh") && !strings.Contains(err.Error(), "install") {
		t.Fatalf("err %v", err)
	}
}

func TestDetectNeedsConfigUnlessAsked(t *testing.T) {
	t.Setenv("KILD_FAKE_NIXPACKS", "1")
	f := fe(t, os.Args[0])
	dir := t.TempDir()
	co := &bk.Checkout{Dir: dir, Root: dir}
	res, err := f.Detect(context.Background(), nil, co, &builderv1.Source{})
	if err != nil || res.Matched {
		t.Fatalf("without nixpacks.toml: %v %v", res, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "nixpacks.toml"), []byte("[start]\ncmd = 'x'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res, err := f.Detect(context.Background(), nil, co, &builderv1.Source{}); err != nil || !res.Matched || res.Plan.Language != "node" {
		t.Fatalf("with nixpacks.toml: %v %v", res, err)
	}
}

// The source is not trusted: .nixpacks -> a folder of the host must not make
// nixpacks write there.
func TestPrepareStaysInTheSource(t *testing.T) {
	t.Setenv("KILD_FAKE_NIXPACKS", "1")
	f := fe(t, os.Args[0])
	dir, host := t.TempDir(), t.TempDir()
	if err := os.Symlink(host, filepath.Join(dir, ".nixpacks")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	j := &bk.Job{Req: &builderv1.BuildRequest{}, Checkout: &bk.Checkout{Dir: dir, Root: dir}, Dir: t.TempDir(), Log: func(string) {}}
	if _, _, err := f.Prepare(context.Background(), nil, j); err != nil {
		t.Fatal(err)
	}
	if es, _ := os.ReadDir(host); len(es) != 0 {
		t.Fatalf("nixpacks wrote %v on the host", es)
	}
}

func TestPrepareKeepsSecretsOut(t *testing.T) {
	t.Setenv("KILD_FAKE_NIXPACKS", "1")
	f := fe(t, os.Args[0])
	dir := t.TempDir()
	var logs []string
	j := &bk.Job{Req: &builderv1.BuildRequest{Secrets: []*builderv1.SecretMount{{Id: "TOKEN", Value: "x"}}, BuildArgs: map[string]string{"A": "1"}},
		Checkout: &bk.Checkout{Dir: dir, Root: dir}, Dir: t.TempDir(), Log: func(s string) { logs = append(logs, s) }}
	args, plan, err := f.Prepare(context.Background(), nil, j)
	if err != nil {
		t.Fatal(err)
	}
	if len(j.Req.Secrets) != 0 || !strings.Contains(strings.Join(logs, "\n"), "not given to Nixpacks") {
		t.Fatalf("secrets reached nixpacks: %v %v", j.Req.Secrets, logs)
	}
	if !strings.Contains(strings.Join(args, " "), "dockerfile="+filepath.Join(dir, ".nixpacks")) || plan.Builder != ID {
		t.Fatalf("args %v plan %v", args, plan)
	}
	if !strings.Contains(j.Recipe, "openssl_3") || !strings.Contains(j.System, "openssl_3") { // the Dockerfile says only the name of that file
		t.Error("the packages do not count for what is compiled with them")
	}
}
