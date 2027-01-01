// Package dockerfile is b/dockerfile: builds a repository's Dockerfile with
// BuildKit's dockerfile.v0 frontend. Detect reads the Dockerfile (base images,
// exposed ports, start command, user) so the plan can be shown before the
// first build.
package dockerfile

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"connectrpc.com/connect"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
	"github.com/lu2000luk/kild/plugins/builder/internal/bk"
	"github.com/lu2000luk/kild/plugins/hostreq"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "b/dockerfile"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	bk.Config
	DockerfileNames []string `json:"dockerfileNames"`
}

var instanceSchema = bk.Schema("Dockerfile builder", `
    "dockerfileNames": {"type": "array", "items": {"type": "string", "minLength": 1}, "default": ["Dockerfile", "Containerfile", "dockerfile"], "minItems": 1,
      "title": "Dockerfile names", "description": "File names Detect looks for in the root directory when the service names no Dockerfile path.",
      "x-ui": {"group": "Source", "order": 34, "widget": "tags", "advanced": true}}`)

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	var cfg sdk.Config[Config]
	fe := &frontend{names: func() []string { return cfg.Get().DockerfileNames }}
	b := bk.NewBuilder(ID, env, fe, func() *bk.Config { return &cfg.Get().Config })
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "builder", Version: "0.1.0", DisplayName: "Dockerfile", Icon: "svgl:docker",
			Description:    "Builds the repository's Dockerfile with BuildKit and pushes the image to the registry.",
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

type frontend struct{ names func() []string }

// DefaultNames are the Dockerfile names Detect looks for by default.
var DefaultNames = []string{"Dockerfile", "Containerfile", "dockerfile"}

// Frontend is the Dockerfile frontend with the default names, for builders
// that also build Dockerfiles (b/railpack: an inline Dockerfile or a
// Dockerfile path), so an install with only Railpack builds them too.
func Frontend() bk.Frontend { return &frontend{names: func() []string { return DefaultNames }} }

func (f *frontend) Languages() []string { return []string{"dockerfile"} }

// find locates the Dockerfile: the configured path, else the first known name.
func (f *frontend) find(co *bk.Checkout, src *builderv1.Source) (string, string) {
	if p := src.GetConfigPath(); p != "" {
		return filepath.Join(co.Root, filepath.FromSlash(p)), p
	}
	for _, n := range f.names() {
		if st, err := os.Stat(filepath.Join(co.Root, n)); err == nil && !st.IsDir() {
			return filepath.Join(co.Root, n), n
		}
	}
	return "", ""
}

func readErr(rel string, err error) error {
	return fmt.Errorf("read the Dockerfile %s: %w. Check the service's Dockerfile path (relative to the root directory); if it is a link, it must lead to a file of the same repository", rel, err)
}

func (f *frontend) Detect(_ context.Context, _ *bk.Builder, co *bk.Checkout, src *builderv1.Source) (*builderv1.DetectResponse, error) {
	if text := src.GetDockerfileInline(); text != "" {
		return &builderv1.DetectResponse{Matched: true, Plan: Parse(text)}, nil
	}
	path, rel := f.find(co, src)
	if path == "" {
		return &builderv1.DetectResponse{Matched: false}, nil
	}
	b, err := co.ReadFile(path)
	if err != nil {
		if src.GetConfigPath() != "" {
			return &builderv1.DetectResponse{Matched: false, Plan: &builderv1.Plan{Warnings: []string{
				fmt.Sprintf("no Dockerfile at %s (relative to the root directory): check the Dockerfile path setting", rel)}}}, nil
		}
		return nil, readErr(rel, err)
	}
	p := Parse(string(b))
	p.DockerfilePath = rel
	return &builderv1.DetectResponse{Matched: true, Plan: p}, nil
}

func (f *frontend) Prepare(_ context.Context, _ *bk.Builder, j *bk.Job) ([]string, *builderv1.Plan, error) {
	if text := j.Req.GetSource().GetDockerfileInline(); text != "" {
		return f.inline(j, text)
	}
	path, rel := f.find(j.Checkout, j.Req.Source)
	if path == "" {
		return nil, nil, fmt.Errorf("no Dockerfile in the root directory (looked for %s). Add one, set the service's Dockerfile path, or use the Railpack builder", strings.Join(f.names(), ", "))
	}
	b, err := j.Checkout.ReadFile(path)
	if err != nil {
		return nil, nil, readErr(rel, err)
	}
	plan := j.Req.GetPlan()
	if len(plan.GetSteps()) == 0 {
		plan = Parse(string(b))
	}
	plan.Builder, plan.DockerfilePath = ID, rel
	j.Mounts = Mounts(string(b))
	j.Recipe, j.System = Recipe(string(b), j.Req.BuildArgs)
	j.Syntax = Syntax(string(b), j.Req.BuildArgs)
	j.Log("Dockerfile " + rel)
	if j.Emulates != "" && compilesDotnet(string(b), j.Req.BuildArgs) {
		j.Log(bk.DotnetWarning(j.Emulates))
	}
	return []string{"--frontend", "dockerfile.v0", "--local", "context=" + j.Checkout.Root,
		"--local", "dockerfile=" + filepath.Dir(path), "--opt", "filename=" + filepath.Base(path)}, plan, nil
}

// inline builds the request's inline Dockerfile (D72): BuildKit reads the
// Dockerfile from its own local directory, so it is written next to the
// checkout, never into the build context.
func (f *frontend) inline(j *bk.Job, text string) ([]string, *builderv1.Plan, error) {
	dir := filepath.Join(j.Dir, "inline")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, nil, fmt.Errorf("write the inline Dockerfile: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(text), 0o600); err != nil {
		return nil, nil, fmt.Errorf("write the inline Dockerfile: %w", err)
	}
	plan := j.Req.GetPlan()
	if len(plan.GetSteps()) == 0 {
		plan = Parse(text)
	}
	plan.Builder, plan.DockerfilePath = ID, ""
	j.Mounts = Mounts(text)
	j.Recipe, j.System = Recipe(text, j.Req.BuildArgs)
	j.Syntax = Syntax(text, j.Req.BuildArgs)
	j.Log("inline Dockerfile (the service's Build settings)")
	if j.Emulates != "" && compilesDotnet(text, j.Req.BuildArgs) {
		j.Log(bk.DotnetWarning(j.Emulates))
	}
	return []string{"--frontend", "dockerfile.v0", "--local", "context=" + j.Checkout.Root,
		"--local", "dockerfile=" + dir, "--opt", "filename=Dockerfile"}, plan, nil
}

var (
	syntaxRe    = regexp.MustCompile(`(?i)^(?:#|//)\s*syntax\s*=\s*(\S+)`)
	directiveRe = regexp.MustCompile(`^(?:#|//)\s*[A-Za-z][A-Za-z0-9]*\s*=`)
)

// Syntax is the image of the frontend a build asks for itself: the build
// argument BUILDKIT_SYNTAX, or "# syntax=" before the first line that is
// neither empty nor such a directive. "" for none.
func Syntax(text string, buildArgs map[string]string) string {
	if s := strings.TrimSpace(buildArgs["BUILDKIT_SYNTAX"]); s != "" {
		return s
	}
	for l := range strings.Lines(strings.TrimPrefix(text, "\ufeff")) {
		l = strings.TrimSpace(l)
		if m := syntaxRe.FindStringSubmatch(l); m != nil {
			return m[1]
		}
		if l != "" && !strings.HasPrefix(l, "#!") && !directiveRe.MatchString(l) {
			break
		}
	}
	return ""
}

// Parse reads what a plan shows from a Dockerfile: one step per instruction,
// the final stage's base image, exposed ports, start command and user.
func Parse(text string) *builderv1.Plan {
	p := &builderv1.Plan{Builder: ID, Language: "dockerfile"}
	var base, user string
	var ports []uint32
	var cmd, entry string
	n := 0
	for _, ins := range instructions(text) {
		kw, args, _ := strings.Cut(ins, " ")
		kw, args = strings.ToUpper(kw), strings.TrimSpace(args)
		n++
		p.Steps = append(p.Steps, &builderv1.Step{Id: fmt.Sprintf("%d", n), Name: kw + " " + args, Command: map[string]string{"RUN": args}[kw]})
		switch kw {
		case "FROM":
			fields := strings.Fields(args)
			for len(fields) > 0 && strings.HasPrefix(fields[0], "--") {
				fields = fields[1:]
			}
			if len(fields) > 0 {
				base = fields[0]
			}
			ports, cmd, entry, user = nil, "", "", "" // a new stage starts clean
		case "EXPOSE":
			for _, f := range strings.Fields(args) {
				num, _, _ := strings.Cut(f, "/")
				if v, err := strconv.ParseUint(num, 10, 16); err == nil {
					ports = append(ports, uint32(v))
				}
			}
		case "CMD":
			cmd = command(args)
		case "ENTRYPOINT":
			entry = command(args)
		case "USER":
			user = args
		case "ARG", "ENV":
			name, _, _ := strings.Cut(strings.TrimSpace(args), "=")
			name, _, _ = strings.Cut(name, " ")
			if secretish(name) {
				p.Warnings = append(p.Warnings, fmt.Sprintf("%s %s looks like a secret: build arguments and ENV end up in the image; use RUN --mount=type=secret instead", kw, name))
			}
		}
	}
	p.Ports = ports
	p.StartCommand = strings.TrimSpace(entry + " " + cmd)
	if base != "" {
		lang, ver := language(base)
		if lang != "" {
			p.Language, p.LanguageVersion = lang, ver
		}
		if !strings.Contains(base, "@") && (!strings.Contains(lastSegment(base), ":") || strings.HasSuffix(base, ":latest")) {
			p.Warnings = append(p.Warnings, fmt.Sprintf("the base image %s is not pinned to a version: builds may change without a code change", base))
		}
	}
	if len(ports) == 0 {
		p.Warnings = append(p.Warnings, "the Dockerfile exposes no port: Kild uses the PORT variable or the service's port setting")
	}
	if user == "" || user == "root" || user == "0" {
		p.Warnings = append(p.Warnings, "the image runs as root: add a USER instruction to run as an unprivileged user")
	}
	return p
}

var (
	// shortcut: a library that a script of the repository installs is not seen; pin it in the Dockerfile.
	systemPackages = regexp.MustCompile(`\b(apt|apt-get|apk|dnf|microdnf|yum|zypper|pacman|nix-env)\b`)
	dollar         = regexp.MustCompile(`\$\{?(\w+)`)
)

// Recipe is the Dockerfile with the images its arguments choose and the arguments it
// declares, but for those of the commit: nothing compiled for one is right for no other.
// system is what of it says which libraries there are: the images, and the steps that
// install packages, with their arguments.
func Recipe(text string, args map[string]string) (all, system string) {
	bases(text, args, func(ref, platform string) { system += "\n" + platform + " " + ref })
	all = text + system
	named := map[string]bool{} // arguments of those steps
	for _, ins := range instructions(text) {
		if len(ins) > 4 && strings.EqualFold(ins[:4], "RUN ") && systemPackages.MatchString(ins) {
			system += "\n" + ins
			for _, m := range dollar.FindAllStringSubmatch(ins, -1) {
				named[m[1]] = true
			}
		}
	}
	commit := args["KILD_GIT_COMMIT_SHA"]
	for _, ins := range instructions(text) {
		f := strings.Fields(ins)
		if len(f) < 2 || !strings.EqualFold(f[0], "ARG") && !strings.EqualFold(f[0], "ENV") {
			continue
		}
		for _, a := range f[1:] {
			if name, _, _ := strings.Cut(a, "="); named[name] { // its default
				system += "\n" + ins
				break
			}
		}
		if strings.EqualFold(f[0], "ENV") {
			continue
		}
		for _, a := range f[1:] {
			name, _, _ := strings.Cut(a, "=")
			v, set := args[name]
			if set && !strings.HasPrefix(name, "KILD_GIT_") && !strings.HasPrefix(name, "RAILWAY_GIT_") && (commit == "" || !strings.Contains(v, commit)) {
				all += "\nARG " + name + "=" + v
				if named[name] {
					system += "\nARG " + name + "=" + v
				}
			}
		}
	}
	return all, system
}

// Mounts are the cache mounts of a Dockerfile's steps. A step in a RUN of an ONBUILD
// or a base image is not seen: its folder is only not filled beforehand.
func Mounts(text string) (out []bk.CacheMount) {
	for _, ins := range instructions(text) {
		f := strings.Fields(ins)
		if len(f) == 0 || !strings.EqualFold(f[0], "RUN") {
			continue
		}
		for _, a := range f[1:] {
			if !strings.HasPrefix(a, "--") {
				break
			}
			v, ok := strings.CutPrefix(a, "--mount=")
			if !ok {
				continue
			}
			if m, ok := bk.ParseCacheMount(v); ok {
				out = append(out, m)
			}
		}
	}
	return out
}

// instructions joins continuation lines and drops comments and blank lines.
func instructions(text string) []string {
	var out []string
	var cur strings.Builder
	escape := `\`
	for i, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(line)
		if i < 5 && strings.HasPrefix(strings.ToLower(strings.ReplaceAll(t, " ", "")), "#escape=") {
			if _, v, ok := strings.Cut(t, "="); ok && strings.TrimSpace(v) != "" {
				escape = strings.TrimSpace(v)
			}
		}
		if cur.Len() == 0 && (t == "" || strings.HasPrefix(t, "#")) {
			continue
		}
		if cur.Len() > 0 && strings.HasPrefix(t, "#") {
			continue // comments inside a continued instruction
		}
		if strings.HasSuffix(t, escape) {
			cur.WriteString(strings.TrimSuffix(t, escape) + " ")
			continue
		}
		cur.WriteString(t)
		out = append(out, strings.Join(strings.Fields(cur.String()), " "))
		cur.Reset()
	}
	if cur.Len() > 0 {
		out = append(out, strings.TrimSpace(cur.String()))
	}
	return out
}

// command renders CMD/ENTRYPOINT in JSON or shell form as one line.
func command(args string) string {
	var list []string
	if strings.HasPrefix(args, "[") && json.Unmarshal([]byte(args), &list) == nil {
		return strings.Join(list, " ")
	}
	return args
}

func lastSegment(image string) string {
	if i := strings.LastIndex(image, "/"); i >= 0 {
		return image[i+1:]
	}
	return image
}

var langs = []struct{ prefix, lang string }{
	{"node", "node"}, {"bun", "bun"}, {"deno", "deno"}, {"python", "python"}, {"golang", "go"}, {"rust", "rust"}, {"ruby", "ruby"},
	{"php", "php"}, {"openjdk", "java"}, {"eclipse-temurin", "java"}, {"amazoncorretto", "java"}, {"maven", "java"}, {"gradle", "java"},
	{"mcr.microsoft.com/dotnet", "dotnet"}, {"elixir", "elixir"}, {"nginx", "static"}, {"caddy", "static"}, {"httpd", "static"},
}

// language guesses the runtime from the final stage's base image.
func language(image string) (string, string) {
	name, tag, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(image, "docker.io/"), "library/"), ":")
	tag, _, _ = strings.Cut(tag, "@")
	for _, l := range langs {
		if strings.HasPrefix(name, l.prefix) || lastSegment(name) == l.prefix {
			ver, _, _ := strings.Cut(tag, "-")
			if ver == "latest" || ver == "" || ver[0] < '0' || ver[0] > '9' {
				ver = ""
			}
			return l.lang, ver
		}
	}
	return "", ""
}

func secretish(name string) bool {
	u := strings.ToUpper(name)
	for _, s := range []string{"TOKEN", "SECRET", "PASSWORD", "PASSWD", "PRIVATE_KEY", "API_KEY", "APIKEY", "CREDENTIAL"} {
		if strings.Contains(u, s) {
			return true
		}
	}
	return false
}
