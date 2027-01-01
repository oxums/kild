// Package nixpacks is b/nixpacks: builds with Nixpacks, for projects that
// already rely on it (a nixpacks.toml or nixpacks.json) or whose owner picks
// it. Nixpacks is in maintenance mode (Railpack replaced it, docs/07), so it
// is never the automatic choice without its config file.
//
// How it runs, as Coolify does: `nixpacks detect` and `nixpacks plan` are
// Detect; a build runs `nixpacks build <dir> --out <dir>`, which writes
// .nixpacks/Dockerfile into the checkout without building, and BuildKit's
// Dockerfile frontend builds that, so the cache, platforms, registry push and
// progress are the same as every other builder's.
// https://nixpacks.com/docs/cli, https://nixpacks.com/docs/configuration/file
//
// Nixpacks passes variables as Dockerfile ARGs, which end up in the image's
// history: build secrets are therefore never given to it (the build log says
// so), only plain build variables.
package nixpacks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
	"github.com/lu2000luk/kild/plugins/builder/dockerfile"
	"github.com/lu2000luk/kild/plugins/builder/internal/bk"
	"github.com/lu2000luk/kild/plugins/hostreq"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/require"
)

const ID = "b/nixpacks"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	bk.Config
	Binary             string   `json:"binary"`
	PlanTimeoutSeconds int      `json:"planTimeoutSeconds"`
	ConfigFiles        []string `json:"configFiles"`
}

var instanceSchema = bk.Schema("Nixpacks builder", `
    "binary": {"type": "string", "default": "nixpacks", "minLength": 1, "title": "nixpacks program",
      "description": "Name or absolute path of the nixpacks CLI. Install it with: curl -sSL https://nixpacks.com/install.sh | bash",
      "x-ui": {"group": "Nixpacks", "order": 40}},
    "planTimeoutSeconds": {"type": "integer", "default": 120, "minimum": 5, "maximum": 3600, "title": "Plan timeout",
      "description": "How long nixpacks detect, plan and the Dockerfile generation may take.", "x-ui": {"group": "Nixpacks", "order": 41, "unit": "s", "advanced": true}},
    "configFiles": {"type": "array", "items": {"type": "string", "minLength": 1}, "default": ["nixpacks.toml", "nixpacks.json"], "minItems": 1,
      "title": "Config file names", "description": "Automatic builder selection picks Nixpacks only when one of these files is in the root directory.",
      "x-ui": {"group": "Nixpacks", "order": 42, "widget": "tags", "advanced": true}}`)

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	var cfg sdk.Config[Config]
	fe := &frontend{cfg: &cfg}
	b := bk.NewBuilder(ID, env, fe, func() *bk.Config { return &cfg.Get().Config })
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "builder", Version: "0.1.0", DisplayName: "Nixpacks", Icon: "snowflake",
			Description:    "Builds with Nixpacks for projects that use a nixpacks.toml. Legacy: Railpack is its successor.",
			DocsURL:        "docs/29-p3-sources.md#nixpacks",
			Contracts:      map[string][]string{"builder": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
			Requirements: append([]require.Requirement{hostreq.Nixpacks}, hostreq.BuildKit...),
		},
		Configure: func(_ context.Context, raw json.RawMessage) error {
			raw, err := bk.WithDefaults(instanceSchema, raw)
			if err != nil {
				return err
			}
			if _, err := cfg.Set(raw); err != nil {
				return err
			}
			b.Tune()
			return nil
		},
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(builderv1connect.NewBuilderServiceHandler(b, opts...))
		},
		Health: func(context.Context) error { _, err := fe.binary(); return err },
		Close:  b.Runs.Close,
	}, nil
}

type frontend struct{ cfg *sdk.Config[Config] }

func (f *frontend) Languages() []string {
	return []string{"node", "python", "go", "php", "java", "ruby", "rust", "elixir", "deno", "dart", "crystal", "haskell", "swift", "zig", "staticfile"}
}

// binary finds the nixpacks program (the default also in ~/.local/bin, where the
// no-root install puts it) or says exactly how to install it.
func (f *frontend) binary() (string, error) {
	name := f.cfg.Get().Binary
	if name == "" || name == "nixpacks" {
		if p, err := hostreq.Nixpacks.Find(); err == nil {
			return p, nil
		}
		name = "nixpacks"
	}
	p, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("the nixpacks program (%s) is not installed on the build host. Why: Kild does not ship Nixpacks, which is in maintenance mode. "+
			"Fix: %s; or set this builder's binary to its full path; or switch the service's builder to Railpack, Nixpacks' successor", name, hostreq.Nixpacks.Fix())
	}
	return p, nil
}

// run runs nixpacks on the checkout, which is not trusted (bk.Checkout.Closed).
func (f *frontend) run(ctx context.Context, co *bk.Checkout, args ...string) (out []byte, err error) {
	bin, err := f.binary()
	if err != nil {
		return nil, err
	}
	t := time.Duration(max(5, f.cfg.Get().PlanTimeoutSeconds)) * time.Second
	cctx, cancel := context.WithTimeout(ctx, t)
	defer cancel()
	cmd := exec.CommandContext(cctx, bin, args...) //nolint:gosec // configured binary, arguments built here
	cmd.Env = append(os.Environ(), "NO_COLOR=1")
	err = co.Closed(func() (err error) { out, err = cmd.CombinedOutput(); return err })
	if cctx.Err() != nil && ctx.Err() == nil {
		return out, fmt.Errorf("nixpacks %s took longer than %s (planTimeoutSeconds)", args[0], t)
	}
	if err != nil {
		return out, fmt.Errorf("nixpacks %s failed: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

// HasConfig reports whether dir has a Nixpacks config file.
func HasConfig(dir string, names []string) string {
	for _, n := range names {
		if _, err := os.Stat(filepath.Join(dir, n)); err == nil {
			return n
		}
	}
	return ""
}

// nxPlan is the part of `nixpacks plan` a Kild plan shows.
type nxPlan struct {
	Phases map[string]struct {
		Cmds    []string `json:"cmds"`
		NixPkgs []string `json:"nixPkgs"`
	} `json:"phases"`
	Start struct {
		Cmd string `json:"cmd"`
	} `json:"start"`
}

// ToPlan turns nixpacks' detect and plan outputs into a Kild plan.
func ToPlan(providers string, raw []byte) (*builderv1.Plan, error) {
	var p nxPlan
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("nixpacks plan is not JSON (%v): %s", err, strings.TrimSpace(string(raw)))
	}
	out := &builderv1.Plan{Builder: ID, StartCommand: p.Start.Cmd}
	if f := strings.Fields(strings.ReplaceAll(providers, ",", " ")); len(f) > 0 {
		out.Language = f[0]
	}
	names := make([]string, 0, len(p.Phases))
	for n := range p.Phases {
		names = append(names, n)
	}
	order := map[string]int{"setup": 0, "install": 1, "build": 2}
	sort.Slice(names, func(i, j int) bool {
		oi, iok := order[names[i]]
		oj, jok := order[names[j]]
		switch {
		case iok && jok:
			return oi < oj
		case iok != jok:
			return iok
		}
		return names[i] < names[j]
	})
	for _, n := range names {
		ph := p.Phases[n]
		cmd := strings.Join(ph.Cmds, " && ")
		if cmd == "" && len(ph.NixPkgs) > 0 {
			cmd = "nix packages: " + strings.Join(ph.NixPkgs, ", ")
		}
		out.Steps = append(out.Steps, &builderv1.Step{Id: n, Name: n, Command: cmd})
		switch n {
		case "install":
			out.InstallCommand = strings.Join(ph.Cmds, " && ")
		case "build":
			out.BuildCommand = strings.Join(ph.Cmds, " && ")
		}
	}
	if out.StartCommand == "" {
		out.Warnings = append(out.Warnings, "Nixpacks found no start command: set one on the service (Settings → Deploy → Start command)")
	}
	return out, nil
}

func (f *frontend) Detect(ctx context.Context, _ *bk.Builder, co *bk.Checkout, src *builderv1.Source) (*builderv1.DetectResponse, error) {
	_ = src
	file := HasConfig(co.Root, f.cfg.Get().ConfigFiles)
	providers, err := f.run(ctx, co, "detect", co.Root)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	raw, err := f.run(ctx, co, "plan", co.Root, "--format", "json")
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	plan, err := ToPlan(strings.TrimSpace(string(providers)), raw)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	// Automatic selection takes Nixpacks only for projects configured for it;
	// a service whose builder is "nixpacks" asks with explicit (core/build).
	matched := file != "" || detectExplicit(ctx)
	if !matched {
		plan.Warnings = append(plan.Warnings, "no nixpacks.toml: automatic builder selection uses Railpack, Nixpacks' successor. Set the service's builder to Nixpacks to use it anyway")
	}
	return &builderv1.DetectResponse{Matched: matched && len(plan.Steps) > 0, Plan: plan}, nil
}

// detectExplicit: the service's builder setting is "nixpacks" (core/build sends nixpacks=explicit).
func detectExplicit(ctx context.Context) bool { return bk.DetectOptions(ctx)["nixpacks"] == "explicit" }

func (f *frontend) Prepare(ctx context.Context, _ *bk.Builder, j *bk.Job) ([]string, *builderv1.Plan, error) {
	if err := j.OnlyCommon("Nixpacks"); err != nil {
		return nil, nil, err
	}
	r := j.Req
	args := []string{"build", j.Checkout.Root, "--out", j.Checkout.Root, "--name", "kild-build"}
	if p := r.GetPlan(); p != nil {
		if p.StartCommand != "" {
			args = append(args, "--start-cmd", p.StartCommand)
		}
		if p.BuildCommand != "" {
			args = append(args, "--build-cmd", p.BuildCommand)
		}
		if p.InstallCommand != "" {
			args = append(args, "--install-cmd", p.InstallCommand)
		}
	}
	keys := make([]string, 0, len(r.BuildArgs))
	for k := range r.BuildArgs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "--env", k+"="+r.BuildArgs[k])
	}
	if len(r.Secrets) > 0 {
		j.Log(fmt.Sprintf("warning: %d build secret(s) are not given to Nixpacks: it would bake them into the image as build arguments. Use Railpack or a Dockerfile (secret mounts) if the build needs them", len(r.Secrets)))
		r.Secrets = nil
	}
	if _, err := f.run(ctx, j.Checkout, args...); err != nil {
		return nil, nil, err
	}
	dir := filepath.Join(j.Checkout.Root, ".nixpacks")
	text, err := j.Checkout.ReadFile(filepath.Join(dir, "Dockerfile"))
	if err != nil {
		return nil, nil, errors.New("nixpacks build --out wrote no .nixpacks/Dockerfile. Check the Nixpacks version (1.x is supported) and the build log above")
	}
	j.Mounts = dockerfile.Mounts(string(text))
	j.Recipe, j.System = dockerfile.Recipe(string(text), r.BuildArgs)
	nix, _ := filepath.Glob(filepath.Join(dir, "*.nix"))
	for _, p := range nix { // the packages: the Dockerfile has only the name of the file
		b, err := j.Checkout.ReadFile(p)
		if err != nil {
			return nil, nil, err
		}
		j.Recipe, j.System = j.Recipe+"\n"+string(b), j.System+"\n"+string(b)
	}
	plan := r.GetPlan()
	if len(plan.GetSteps()) == 0 {
		if raw, err := f.run(ctx, j.Checkout, "plan", j.Checkout.Root, "--format", "json"); err == nil {
			plan, _ = ToPlan("", raw)
		}
	}
	if plan == nil {
		plan = &builderv1.Plan{}
	}
	plan.Builder = ID
	if j.Emulates != "" && strings.HasPrefix(plan.InstallCommand, "dotnet ") {
		j.Log(bk.DotnetWarning(j.Emulates))
	}
	j.Log("Nixpacks wrote .nixpacks/Dockerfile; building it with BuildKit")
	return []string{"--frontend", "dockerfile.v0", "--local", "context=" + j.Checkout.Root, "--local", "dockerfile=" + dir, "--opt", "filename=Dockerfile"}, plan, nil
}
