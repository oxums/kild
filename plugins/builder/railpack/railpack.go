// Package railpack is b/railpack: zero-config builds. `railpack prepare` is
// Detect (providers, versions, commands, start command), and the build runs
// Railpack's plan through its BuildKit frontend, both pinned to one Railpack
// release (https://railpack.com/platforms/running-railpack-in-production).
package railpack

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

	"github.com/lu2000luk/kild/core/toolcache/folders"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
	"github.com/lu2000luk/kild/plugins/builder/dockerfile"
	"github.com/lu2000luk/kild/plugins/builder/internal/bk"
	"github.com/lu2000luk/kild/plugins/hostreq"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "b/railpack"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	bk.Config
	FrontendImage         string `json:"frontendImage"`
	PrepareTimeoutSeconds int    `json:"prepareTimeoutSeconds"`
	Suggestions           bool   `json:"suggestions"`
}

var instanceSchema = bk.Schema("Railpack builder", `
    "frontendImage": {"type": "string", "default": "`+bk.RailpackFrontend+`", "minLength": 1, "title": "Frontend image",
      "description": "Railpack's BuildKit frontend. Pinned to the Railpack CLI this Kild release ships (`+bk.RailpackVersion+`); change it only together with that.",
      "x-ui": {"group": "Railpack", "order": 40, "advanced": true}},
    "prepareTimeoutSeconds": {"type": "integer", "default": 120, "minimum": 5, "maximum": 3600, "title": "Detect timeout",
      "description": "How long railpack prepare may take (it may look up language versions online).", "x-ui": {"group": "Railpack", "order": 41, "unit": "s", "advanced": true}},
    "suggestions": {"type": "boolean", "default": false, "title": "Show suggestions",
      "description": "Include Railpack's suggestions (not only its warnings) in the detected plan.", "x-ui": {"group": "Railpack", "order": 42}}`)

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	var cfg sdk.Config[Config]
	fe := &frontend{cfg: &cfg}
	b := bk.NewBuilder(ID, env, fe, func() *bk.Config { return &cfg.Get().Config })
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "builder", Version: "0.1.0", DisplayName: "Railpack", Icon: "train-front",
			Description:    "Zero-config builds: detects the language and framework and builds an image without a Dockerfile.",
			DocsURL:        "docs/07-build-and-source.md#builders-b",
			Contracts:      map[string][]string{"builder": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
			Requirements: hostreq.BuildKit,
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
		Close: b.Runs.Close,
	}, nil
}

type frontend struct{ cfg *sdk.Config[Config] }

// Gateways implements bk.Gateways.
func (f *frontend) Gateways() []string { return []string{f.cfg.Get().FrontendImage} }

func (f *frontend) Languages() []string {
	return []string{"node", "python", "go", "php", "java", "ruby", "rust", "elixir", "deno", "gleam", "dotnet", "cpp", "shell", "static"}
}

// info is railpack's --info-out file.
type info struct {
	Success          bool                       `json:"success"`
	DetectedProvider []string                   `json:"detectedProviders"`
	Metadata         map[string]string          `json:"metadata"`
	Resolved         map[string]resolvedPackage `json:"resolvedPackages"`
	Logs             []struct {
		Level string `json:"Level"`
		Msg   string `json:"Msg"`
	} `json:"logs"`
}

type resolvedPackage struct {
	ResolvedVersion string `json:"resolvedVersion"`
}

// rpPlan is the part of railpack's build plan a Kild plan shows.
type rpPlan struct {
	Steps []struct {
		Name     string `json:"name"`
		Commands []struct {
			Cmd        string `json:"cmd"`
			CustomName string `json:"customName"`
		} `json:"commands"`
	} `json:"steps"`
	Deploy struct {
		StartCommand string `json:"startCommand"`
	} `json:"deploy"`
}

// prepare runs `railpack prepare` on the checkout and reads its outputs.
func (f *frontend) prepare(ctx context.Context, b *bk.Builder, co *bk.Checkout, out string, extra []string) (*info, *rpPlan, []byte, error) {
	c := f.cfg.Get()
	bin, err := bk.Railpack(ctx, &c.Config, b.Env.StateDir)
	if err != nil {
		return nil, nil, nil, err
	}
	planPath, infoPath := filepath.Join(out, "railpack-plan.json"), filepath.Join(out, "railpack-info.json")
	args := append([]string{"prepare", co.Root, "--plan-out", planPath, "--info-out", infoPath, "--hide-pretty-plan"}, extra...)
	var stdout []byte
	for attempt := 0; attempt < 2; attempt++ { // exit 75 is transient per Railpack's docs: retry once
		cctx, cancel := context.WithTimeout(ctx, time.Duration(max(5, c.PrepareTimeoutSeconds))*time.Second)
		cmd := exec.CommandContext(cctx, bin, args...) //nolint:gosec // pinned binary
		cmd.Env = append(os.Environ(), "NO_COLOR=1")
		err = co.Closed(func() (err error) { stdout, err = cmd.CombinedOutput(); return err })
		timedOut := cctx.Err() != nil
		cancel()
		if timedOut && ctx.Err() == nil {
			return nil, nil, nil, fmt.Errorf("railpack prepare took longer than %ds (prepareTimeoutSeconds)", c.PrepareTimeoutSeconds)
		}
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 75 {
			break
		}
	}
	if ctx.Err() != nil {
		return nil, nil, nil, ctx.Err()
	}
	var in info
	raw, rerr := os.ReadFile(infoPath)
	if rerr != nil || json.Unmarshal(raw, &in) != nil {
		if err != nil {
			return nil, nil, nil, fmt.Errorf("railpack prepare failed: %w: %s", err, strings.TrimSpace(string(stdout)))
		}
		return nil, nil, nil, errors.New("railpack prepare wrote no readable info file")
	}
	if !in.Success {
		return &in, nil, nil, nil
	}
	planRaw, err := os.ReadFile(planPath)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("railpack prepare wrote no plan: %w", err)
	}
	var p rpPlan
	if err := json.Unmarshal(planRaw, &p); err != nil {
		return nil, nil, nil, fmt.Errorf("railpack's plan is not JSON: %w", err)
	}
	return &in, &p, planRaw, nil
}

// toPlan turns railpack's outputs into a Kild plan.
func (f *frontend) toPlan(in *info, p *rpPlan) *builderv1.Plan {
	out := &builderv1.Plan{Builder: ID}
	if len(in.DetectedProvider) > 0 {
		out.Language = in.DetectedProvider[0]
		pkg := map[string]string{"golang": "go"}[out.Language]
		if pkg == "" {
			pkg = out.Language
		}
		if r, ok := in.Resolved[pkg]; ok {
			out.LanguageVersion = r.ResolvedVersion
		}
	}
	keys := make([]string, 0, len(in.Metadata))
	for k := range in.Metadata {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if strings.Contains(strings.ToLower(k), "framework") && in.Metadata[k] != "" {
			out.Framework = in.Metadata[k]
			break
		}
	}
	for _, l := range in.Logs {
		switch strings.ToLower(l.Level) {
		case "warn", "error":
			out.Warnings = append(out.Warnings, l.Msg)
		case "suggestion":
			if f.cfg.Get().Suggestions {
				out.Warnings = append(out.Warnings, "Suggestion: "+l.Msg)
			}
		}
	}
	if p == nil {
		return out
	}
	out.StartCommand = p.Deploy.StartCommand
	for _, s := range p.Steps {
		var cmds []string
		for _, c := range s.Commands {
			if c.Cmd != "" {
				cmds = append(cmds, c.Cmd)
			}
		}
		joined := strings.Join(cmds, " && ")
		out.Steps = append(out.Steps, &builderv1.Step{Id: s.Name, Name: s.Name, Command: joined})
		switch s.Name {
		case "install":
			out.InstallCommand = joined
		case "build":
			out.BuildCommand = joined
		}
	}
	return out
}

// dockerfileFE builds what is a Dockerfile build, not a Railpack one: an
// inline Dockerfile (D72) or a service's Dockerfile path. Both run BuildKit's
// dockerfile.v0 frontend, as b/dockerfile does, so an install whose only
// builder is Railpack (the setup default) builds them too.
var dockerfileFE = dockerfile.Frontend()

func wantsDockerfile(src *builderv1.Source) bool {
	return src.GetDockerfileInline() != "" || src.GetConfigPath() != ""
}

func (f *frontend) Detect(ctx context.Context, b *bk.Builder, co *bk.Checkout, src *builderv1.Source) (*builderv1.DetectResponse, error) {
	if wantsDockerfile(src) {
		return dockerfileFE.Detect(ctx, b, co, src)
	}
	out, err := os.MkdirTemp(filepath.Dir(co.Dir), "rp-")
	if err != nil {
		return nil, err
	}
	in, p, _, err := f.prepare(ctx, b, co, out, nil)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	plan := f.toPlan(in, p)
	if _, err := os.Stat(filepath.Join(co.Root, "Dockerfile")); err == nil {
		plan.Warnings = append(plan.Warnings, "the repository has a Dockerfile: automatic builder selection builds it with the Dockerfile builder instead")
	}
	return &builderv1.DetectResponse{Matched: in.Success, Plan: plan}, nil
}

func (f *frontend) Prepare(ctx context.Context, b *bk.Builder, j *bk.Job) ([]string, *builderv1.Plan, error) {
	r := j.Req
	if wantsDockerfile(r.GetSource()) {
		return dockerfileFE.Prepare(ctx, b, j)
	}
	if err := j.OnlyCommon("Railpack"); err != nil {
		return nil, nil, err
	}
	var extra []string
	if p := r.GetPlan(); p != nil {
		if p.StartCommand != "" {
			extra = append(extra, "--start-cmd", p.StartCommand)
		}
		if p.BuildCommand != "" {
			extra = append(extra, "--build-cmd", p.BuildCommand)
		}
	}
	// Railpack learns variable and secret names from --env; secret values reach the build only as secret mounts.
	envs := make([]string, 0, len(r.BuildArgs)+len(r.Secrets))
	for k, v := range r.BuildArgs {
		envs = append(envs, k+"="+v)
	}
	var hashed []string
	for _, s := range r.Secrets {
		envs = append(envs, s.GetId()+"=")
		if s.GetRef() != folders.SecretRef { // a new token for each build, which changes nothing about what is built
			hashed = append(hashed, s.GetId()+"="+s.GetValue())
		}
	}
	// Railpack's plan lists every --env name as a secret and its steps mount them
	// (as `railpack build` passes them): without a mount per variable the frontend
	// fails with "secret <NAME>: not found". The build args stay out of secrets-hash,
	// so per-deploy values (KILD_GIT_COMMIT_SHA) don't bust the layer cache.
	for k, v := range r.BuildArgs {
		r.Secrets = append(r.Secrets, &builderv1.SecretMount{Id: k, Value: v})
	}
	// Its frontend gives every secret of the plan to every step, so one more name
	// is a key of its own for all of them (D481). The steps see that variable.
	if k := r.GetCache().GetOwnKey(); k != "" {
		name := "KILD_CACHE_" + strings.ToUpper(k)
		envs = append(envs, name+"=1")
		r.Secrets = append(r.Secrets, &builderv1.SecretMount{Id: name, Value: "1"})
	}
	sort.Strings(envs)
	for _, e := range envs {
		extra = append(extra, "--env", e)
	}
	out := filepath.Join(j.Dir, "plan")
	if err := os.MkdirAll(out, 0o750); err != nil {
		return nil, nil, err
	}
	in, p, raw, err := f.prepare(ctx, b, j.Checkout, out, extra)
	if err != nil {
		return nil, nil, err
	}
	plan := f.toPlan(in, p)
	if !in.Success {
		return nil, nil, fmt.Errorf("Railpack could not plan a build for this source: %s. Add a start command, a Dockerfile, or see https://railpack.com", strings.Join(plan.Warnings, "; ")) //nolint:staticcheck // product name
	}
	for _, w := range plan.Warnings {
		j.Log("warning: " + w)
	}
	j.Log(fmt.Sprintf("Railpack %s: %s %s, start: %s", bk.RailpackVersion, plan.Language, plan.LanguageVersion, plan.StartCommand))
	if j.Emulates != "" && plan.Language == "dotnet" {
		j.Log(bk.DotnetWarning(j.Emulates))
	}
	args := []string{"--frontend", "gateway.v0", "--opt", "source=" + f.cfg.Get().FrontendImage,
		"--local", "context=" + j.Checkout.Root, "--local", "dockerfile=" + out}
	if ns := bk.MountNamespace(r.GetCache()); ns != "" {
		// Its frontend does not know BUILDKIT_CACHE_MOUNT_NS and names a folder <cache-key>-<name>.
		// With the slash a Dockerfile's step reaches the folder too, which is how it is filled.
		args = append(args, "--opt", "build-arg:cache-key="+ns+"/"+cachePrefix)
		j.Recipe = string(raw)
		if raw, j.Mounts, err = folderPlan(raw, plan.Language, r.GetFolders().GetTools()); err != nil {
			j.Log("warning: the cache folders of the plan are left as they are: " + err.Error())
		} else if raw != nil {
			if err := os.WriteFile(filepath.Join(out, "railpack-plan.json"), raw, 0o600); err != nil {
				return nil, nil, err
			}
		}
	}
	if len(hashed) > 0 {
		sort.Strings(hashed)
		sum := sha256.Sum256([]byte(strings.Join(hashed, "\n")))
		args = append(args, "--opt", "build-arg:secrets-hash="+hex.EncodeToString(sum[:]))
	}
	return args, plan, nil
}
