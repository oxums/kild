// Package fake is b/fake: a builder that pretends to build. Detect proposes a
// plan from the source URL, Build streams BuildKit-looking steps and log lines
// paced by config, and ends with one deterministic result. For dev mode, UI
// work and tests.
package fake

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	"github.com/lu2000luk/kild/plugins/builder/internal/runs"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/sim"
)

const ID = "b/fake"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	StepSeconds  float64   `json:"stepSeconds"`
	LinesPerStep int       `json:"linesPerStep"`
	FailRate     float64   `json:"failRate"`
	FailOnStep   string    `json:"failOnStep"`
	Registry     string    `json:"registry"`
	Platforms    []string  `json:"platforms"`
	Chaos        sim.Chaos `json:"chaos"`
}

var instanceSchema = sim.WithChaos(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Fake builder",
  "properties": {
    "registry": {"type": "string", "default": "registry.kild.local", "minLength": 1, "title": "Registry",
      "description": "Where images are pretend-pushed when the request names none.", "x-ui": {"group": "Output", "order": 1}},
    "platforms": {"type": "array", "items": {"type": "string"}, "default": ["linux/amd64", "linux/arm64"], "minItems": 1, "uniqueItems": true,
      "title": "Platforms", "x-ui": {"group": "Output", "order": 2, "widget": "tags"}},
    "stepSeconds": {"type": "number", "default": 1.5, "minimum": 0, "maximum": 600, "title": "Time per step", "x-ui": {"group": "Simulation", "order": 10, "unit": "s"}},
    "linesPerStep": {"type": "integer", "default": 5, "minimum": 1, "maximum": 1000, "title": "Log lines per step", "x-ui": {"group": "Simulation", "order": 11}},
    "failRate": {"type": "number", "default": 0, "minimum": 0, "maximum": 1, "title": "Failure rate",
      "description": "Share of builds that fail on their last step (decided by build id).", "x-ui": {"group": "Simulation", "order": 12}},
    "failOnStep": {"type": "string", "default": "", "title": "Fail on step", "description": "Step id that always fails, e.g. deps. Empty: none.",
      "x-ui": {"group": "Simulation", "order": 13, "advanced": true}}
  }
}`)

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	b := &builder{env: env, chaos: sim.NewChaotic(env), runs: runs.New(runs.Options{Dir: stateSub(env, "builds")})}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "builder", Version: "0.1.0", DisplayName: "Fake builder", Icon: "hammer",
			Description:    "Pretends to build images, with streamed steps and logs. For dev mode, UI work and tests.",
			Contracts:      map[string][]string{"builder": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
		},
		Configure: func(_ context.Context, raw json.RawMessage) error {
			c, err := b.cfg.Set(raw)
			if err != nil {
				return err
			}
			b.chaos.Apply(c.Chaos)
			return nil
		},
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(builderv1connect.NewBuilderServiceHandler(b, opts...))
		},
		Health: b.chaos.Health,
		Close:  b.close,
	}, nil
}

type builder struct {
	builderv1connect.UnimplementedBuilderServiceHandler
	env   *sdk.Env
	cfg   sdk.Config[Config]
	chaos *sim.Chaotic

	runs  *runs.Manager
	cache layerCache
}

func (b *builder) close() {
	b.chaos.Stop()
	b.runs.Close()
}

func stateSub(env *sdk.Env, name string) string {
	if env.StateDir == "" {
		return ""
	}
	return filepath.Join(env.StateDir, name)
}

func (b *builder) GetCapabilities(context.Context, *connect.Request[builderv1.GetCapabilitiesRequest]) (*connect.Response[builderv1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&builderv1.GetCapabilitiesResponse{Capabilities: &builderv1.Capabilities{
		Languages: []string{"node", "python", "go", "static", "dockerfile"}, Platforms: b.cfg.Get().Platforms,
		CacheImport: true, CacheExport: true, Secrets: true, Detect: true, CacheStore: "fake",
	}}), nil
}

var secretish = regexp.MustCompile(`(?i)TOKEN|SECRET|PASSWORD|KEY`)

func (b *builder) validate(req *builderv1.BuildRequest) *componentv1.Diagnostics {
	d := &componentv1.Diagnostics{}
	bad := func(path, code, msg string) {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: path, Code: code, Message: msg})
	}
	if req == nil {
		bad("", "required", "build request is required")
		return d
	}
	switch k := req.GetSource().GetKind().(type) {
	case nil:
		if req.GetSource().GetDockerfileInline() == "" { // an inline Dockerfile builds with an empty context
			bad("/source", "required", "a source is required")
		}
	case *builderv1.Source_Git:
		u := k.Git.GetUrl()
		if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "ssh://") && !strings.HasPrefix(u, "git@") {
			bad("/source/git/url", "scheme", "git URL must be https://, http://, ssh:// or git@")
		}
	case *builderv1.Source_Archive:
		if k.Archive.GetUrl() == "" {
			bad("/source/archive/url", "required", "archive URL is required")
		}
	}
	for i, p := range req.Platforms {
		if !slices.Contains(b.cfg.Get().Platforms, p) {
			bad(fmt.Sprintf("/platforms/%d", i), "unsupported", p+" is not one of "+strings.Join(b.cfg.Get().Platforms, ", "))
		}
	}
	names := make([]string, 0, len(req.BuildArgs))
	for k := range req.BuildArgs {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		if secretish.MatchString(k) {
			d.Warnings = append(d.Warnings, &componentv1.FieldError{Path: "/buildArgs/" + k, Code: "secret",
				Message: "this looks like a secret: pass secrets as secret mounts, never as build arguments"})
		}
	}
	return d
}

func (b *builder) Validate(_ context.Context, req *connect.Request[builderv1.ValidateRequest]) (*connect.Response[builderv1.ValidateResponse], error) {
	return connect.NewResponse(&builderv1.ValidateResponse{Diagnostics: b.validate(req.Msg.Request)}), nil
}

func step(id, name, cmd string) *builderv1.Step {
	return &builderv1.Step{Id: id, Name: name, Command: cmd}
}

// detect picks a plan from the source, with simple heuristics on its URL and config path.
func detect(src *builderv1.Source) *builderv1.Plan {
	url := strings.ToLower(src.GetGit().GetUrl() + src.GetArchive().GetUrl())
	cfg := strings.ToLower(src.GetConfigPath())
	h := hash(url)
	p := &builderv1.Plan{Builder: ID}
	switch {
	case src.GetDockerfileInline() != "": // one step per instruction line, as b/dockerfile shows it
		p.Builder, p.Language, p.Ports = "b/dockerfile", "dockerfile", []uint32{8080}
		for _, l := range strings.Split(src.GetDockerfileInline(), "\n") {
			if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
				p.Steps = append(p.Steps, step(fmt.Sprintf("%d", len(p.Steps)+1), l, ""))
			}
		}
	case strings.Contains(cfg, "dockerfile") || strings.Contains(url, "docker"):
		p.Builder, p.Language, p.StartCommand, p.Ports = "b/dockerfile", "dockerfile", "", []uint32{8080}
		p.Steps = []*builderv1.Step{step("load", "load build definition from "+or(src.GetConfigPath(), "Dockerfile"), ""),
			step("base", "FROM debian:bookworm-slim", ""), step("copy", "COPY . /app", ""), step("run", "RUN make", "make"), step("export", "exporting to image", "")}
	case strings.Contains(url, "node") || strings.Contains(url, "next") || strings.Contains(url, "vite"):
		p.Language, p.LanguageVersion, p.StartCommand, p.Ports = "node", "22", "npm start", []uint32{3000}
		p.Steps = []*builderv1.Step{step("load", "load build definition", ""), step("base", "FROM node:22-alpine", ""),
			step("deps", "RUN npm ci", "npm ci"), step("copy", "COPY . .", ""), step("build", "RUN npm run build", "npm run build"), step("export", "exporting to image", "")}
		if h%3 == 0 {
			p.Warnings = append(p.Warnings, "no lockfile found: installs are not reproducible")
		}
	case strings.Contains(url, "python") || strings.Contains(url, "django") || strings.Contains(url, "flask"):
		p.Language, p.LanguageVersion, p.StartCommand, p.Ports = "python", "3.12", "gunicorn app:app --bind 0.0.0.0:8000", []uint32{8000}
		p.Steps = []*builderv1.Step{step("load", "load build definition", ""), step("base", "FROM python:3.12-slim", ""),
			step("deps", "RUN pip install -r requirements.txt", "pip install -r requirements.txt"), step("copy", "COPY . .", ""), step("export", "exporting to image", "")}
		if h%3 == 0 {
			p.Warnings = append(p.Warnings, "requirements.txt pins no versions")
		}
	case strings.Contains(url, "go"):
		p.Language, p.LanguageVersion, p.StartCommand, p.Ports = "go", "1.26", "/app/server", []uint32{8080}
		p.Steps = []*builderv1.Step{step("load", "load build definition", ""), step("base", "FROM golang:1.26", ""),
			step("deps", "RUN go mod download", "go mod download"), step("copy", "COPY . .", ""), step("build", "RUN go build -o /app/server .", "go build"), step("export", "exporting to image", "")}
	default:
		p.Language, p.StartCommand, p.Ports = "static", "nginx -g 'daemon off;'", []uint32{80}
		p.Steps = []*builderv1.Step{step("load", "load build definition", ""), step("base", "FROM nginx:1.27-alpine", ""),
			step("copy", "COPY . /usr/share/nginx/html", ""), step("export", "exporting to image", "")}
		if h%2 == 0 {
			p.Warnings = append(p.Warnings, "no index.html found at the root")
		}
	}
	return p
}

func (b *builder) Detect(_ context.Context, req *connect.Request[builderv1.DetectRequest]) (*connect.Response[builderv1.DetectResponse], error) {
	if req.Msg.Source.GetKind() == nil && req.Msg.Source.GetDockerfileInline() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("source is required"))
	}
	return connect.NewResponse(&builderv1.DetectResponse{Matched: true, Plan: detect(req.Msg.Source)}), nil
}

func (b *builder) Build(ctx context.Context, req *connect.Request[builderv1.BuildRequest], stream *connect.ServerStream[builderv1.BuildResponse]) error {
	r := req.Msg
	if d := b.validate(r); len(d.Errors) > 0 {
		return connect.NewError(connect.CodeInvalidArgument, errors.New(d.Errors[0].Path+": "+d.Errors[0].Message))
	}
	if r.BuildId == "" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("build_id is required"))
	}
	return b.runs.Build(ctx, r.BuildId, func(ctx context.Context, emit func(*builderv1.BuildResponse)) (*builderv1.BuildResult, error) {
		return b.build(ctx, r, emit)
	}, stream.Send)
}

func (b *builder) build(ctx context.Context, r *builderv1.BuildRequest, emit func(*builderv1.BuildResponse)) (*builderv1.BuildResult, error) {
	c := b.cfg.Get()
	plan := r.Plan
	if len(plan.GetSteps()) == 0 {
		plan = detect(r.Source)
	}
	failLast := c.FailRate > 0 && float64(hash(r.BuildId)%10000)/10000 < c.FailRate
	cache := len(r.GetCache().GetImports()) > 0
	defer func() { b.cache.built(r.CacheOwner, r.BuildId, plan.Steps) }()
	b.env.Logger.Info("build started", "build", r.BuildId, "steps", len(plan.Steps), "cache", cache)
	lines := max(1, c.LinesPerStep)
	pace := time.Duration(c.StepSeconds * float64(time.Second) / float64(lines))
	n := len(plan.Steps)
	for i, s := range plan.Steps {
		started := time.Now()
		emit(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_StepStarted{StepStarted: &builderv1.StepStarted{StepId: s.Id, Name: s.Name}}})
		logf := func(text string) {
			emit(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_Log{Log: &builderv1.BuildLog{StepId: s.Id, Text: text, Stream: "stdout"}}})
		}
		// Steps before the source copy only depend on the base and the lockfile: cached when a cache is imported.
		cached := cache && i < n-1 && (s.Id == "base" || s.Id == "deps" || s.Id == "load")
		logf(fmt.Sprintf("#%d [%d/%d] %s", i+1, i+1, n, s.Name))
		if cached {
			logf(fmt.Sprintf("#%d CACHED", i+1))
		} else {
			for j := 0; j < lines; j++ {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(pace):
				}
				logf(fmt.Sprintf("#%d %s", i+1, line(s, r.BuildId, j)))
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		failed := s.Id == c.FailOnStep || failLast && i == n-1
		fin := &builderv1.StepFinished{StepId: s.Id, Cached: cached, DurationMs: time.Since(started).Milliseconds()}
		if failed {
			fin.Error = fmt.Sprintf("process %q did not complete successfully: exit code: 1", or(s.Command, s.Name))
		}
		emit(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_StepFinished{StepFinished: fin}})
		if failed {
			b.env.Logger.Warn("build failed", "build", r.BuildId, "step", s.Id)
			return nil, connect.NewError(connect.CodeAborted, fmt.Errorf("step %s failed: %s", s.Id, fin.Error))
		}
	}
	sum, _ := proto.MarshalOptions{Deterministic: true}.Marshal(r)
	digest := sha256.Sum256(sum)
	ref := r.ImageRef
	if ref == "" {
		ref = strings.TrimRight(c.Registry, "/") + "/" + r.BuildId
	}
	platforms := r.Platforms
	if len(platforms) == 0 && len(c.Platforms) > 0 {
		platforms = c.Platforms[:1]
	}
	base := "docker.io/library/alpine:latest"
	if v := r.BuildArgs["FAKE_BASE_IMAGE"]; v != "" { // tests point base image watch at their own registry
		base = v
	}
	b.env.Logger.Info("build finished", "build", r.BuildId, "image", ref)
	return &builderv1.BuildResult{
		ImageRef: ref, Digest: "sha256:" + hex.EncodeToString(digest[:]), Platforms: platforms,
		SizeBytes: 20<<20 + binary.BigEndian.Uint64(digest[:8])%(300<<20), StartCommand: plan.StartCommand,
		Ports: plan.Ports, User: "app", Plan: plan,
		BaseImages: []*builderv1.BaseImage{{Ref: base}}, // what base image watch follows (D204)
	}, nil
}

func (b *builder) Cancel(_ context.Context, req *connect.Request[builderv1.CancelRequest]) (*connect.Response[builderv1.CancelResponse], error) {
	return connect.NewResponse(&builderv1.CancelResponse{Cancelled: b.runs.Cancel(req.Msg.BuildId)}), nil
}

var stepLines = map[string][]string{
	"load":   {"transferring dockerfile: %dB done", "load metadata for docker.io/library/base:latest", "transferring context: %d.%dMB done"},
	"base":   {"resolve docker.io/library/base@sha256:%x done", "sha256:%x %d.%dMB / %d.%dMB", "extracting sha256:%x done"},
	"deps":   {"added %d packages, and audited %d packages in %ds", "%d packages are looking for funding", "Downloading %d modules", "Successfully installed %d packages"},
	"copy":   {"DONE 0.%ds"},
	"build":  {"compiling %d modules", "✓ built in %d.%ds", "dist/assets/index-%x.js  %d.%d kB", "warning: %d unused imports"},
	"run":    {"cc -O2 -c main.c -o main.o (%d)", "linking %d objects", "DONE %d.%ds"},
	"export": {"exporting layers 0.%ds done", "writing image sha256:%x done", "pushing layer sha256:%x %d.%dMB", "pushing manifest done"},
}

func line(s *builderv1.Step, buildID string, j int) string {
	ts := stepLines[s.Id]
	if len(ts) == 0 {
		ts = []string{"running %d"}
	}
	h := hash(fmt.Sprintf("%s/%s/%d", buildID, s.Id, j))
	t := ts[j%len(ts)]
	args := make([]any, strings.Count(t, "%"))
	for i := range args {
		args[i] = int((h >> (i * 7)) % 900) // reduce before converting: a uint64 above MaxInt64 turned negative ("DONE 0.-46s")
	}
	return fmt.Sprintf(t, args...)
}

func hash(s string) uint64 { return sim.Seed(s) }

func or(a, b string) string {
	if a == "" {
		return b
	}
	return a
}
