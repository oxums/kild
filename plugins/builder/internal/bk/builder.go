package bk

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/layers"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	"github.com/lu2000luk/kild/plugins/builder/internal/runs"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// Frontend is what makes b/dockerfile and b/railpack different.
type Frontend interface {
	Languages() []string
	// Detect inspects a checkout. Matched false: this builder does not fit.
	Detect(ctx context.Context, b *Builder, co *Checkout, src *builderv1.Source) (*builderv1.DetectResponse, error)
	// Prepare returns buildctl's frontend arguments for a checkout and the plan it builds.
	Prepare(ctx context.Context, b *Builder, j *Job) ([]string, *builderv1.Plan, error)
}

// BaseReporter is a Frontend that can name the images a build started FROM
// (BuildResult.base_images, D204).
type BaseReporter interface {
	BaseImages(j *Job) []*builderv1.BaseImage
}

// Gateways is a Frontend that runs as an image (gateway.v0).
type Gateways interface{ Gateways() []string }

func (b *Builder) frontends() []string {
	if g, ok := b.FE.(Gateways); ok {
		return g.Gateways()
	}
	return nil
}

// Job is one build in progress.
type Job struct {
	Req      *builderv1.BuildRequest
	Checkout *Checkout
	Dir      string // scratch directory, removed afterwards
	Tools    Tools
	Log      func(text string) // into the current step
	Emulates string            // the processor its steps are emulated for, "" when they are not
	Mounts   []CacheMount      // the cache mounts of its steps, as far as Prepare can tell
	Recipe   string            // what it is built by: compiled dependencies are for this one only
	System   string            // what of that says which system it is built on; "": all of it
	Syntax   string            // the frontend a Dockerfile names itself (# syntax=), "" for none
}

// Builder implements builder.v1 for a Frontend.
type Builder struct {
	builderv1connect.UnimplementedBuilderServiceHandler
	ID     string
	Env    *sdk.Env
	FE     Frontend
	Conf   func() *Config // the shared part of the current instance config
	Daemon *Daemon
	Runs   *runs.Manager

	mu      sync.Mutex
	running int
	queue   []*int // who waits for a slot, by when it came

	unkept    sync.Map // cache folders that could not be stored: until when it is not tried again
	pureMu    sync.Mutex
	pure      map[string]pureFolder // by where each is
	firstRead sync.Map              // caches whose daemon was started to see what is in them
}

// NewBuilder wires a Builder; call Tune after each Configure.
func NewBuilder(id string, env *sdk.Env, fe Frontend, conf func() *Config) *Builder {
	dir := ""
	if env.StateDir != "" {
		dir = filepath.Join(env.StateDir, "builds")
	}
	return &Builder{ID: id, Env: env, FE: fe, Conf: conf, Daemon: &Daemon{Log: env.Logger}, Runs: runs.New(runs.Options{Dir: dir})}
}

// Tune applies the config's retention settings, and removes what a server that
// was killed left.
func (b *Builder) Tune() {
	c := b.Conf()
	b.Runs.Tune(time.Duration(c.KeepResultsHours)*time.Hour, time.Duration(c.DetachGraceSeconds)*time.Second)
	go b.sweep()
}

// Platforms the builder accepts.
func (b *Builder) Platforms() []string { return b.Conf().platforms() }

func (b *Builder) GetCapabilities(context.Context, *connect.Request[builderv1.GetCapabilitiesRequest]) (*connect.Response[builderv1.GetCapabilitiesResponse], error) {
	problem := b.Conf().limitsProblem(runtime.GOOS)
	return connect.NewResponse(&builderv1.GetCapabilitiesResponse{Capabilities: &builderv1.Capabilities{
		Languages: b.FE.Languages(), Platforms: b.Platforms(), CacheImport: true, CacheExport: true, Secrets: true, Detect: true, Isolation: true,
		Limits: problem == "", LimitsProblem: problem, CacheStore: b.store(),
	}}), nil
}

var secretish = regexp.MustCompile(`(?i)TOKEN|SECRET|PASSWORD|PASSWD|PRIVATE|API_?KEY|CREDENTIAL`)

func (b *Builder) validate(req *builderv1.BuildRequest) *componentv1.Diagnostics {
	d := &componentv1.Diagnostics{}
	bad := func(path, code, msg string) {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: path, Code: code, Message: msg})
	}
	if req == nil {
		bad("", "required", "a build request is required")
		return d
	}
	if p, msg := ValidateSource(b.Conf(), req.GetSource()); p != "" {
		bad(p, "invalid", msg)
	}
	ok := b.Platforms()
	for i, p := range req.Platforms {
		if !slices.Contains(ok, p) {
			bad(fmt.Sprintf("/platforms/%d", i), "unsupported", b.Conf().notBuilt(p))
		}
	}
	if req.Isolation != nil && !strings.HasPrefix(req.Isolation.Address, "unix:///") {
		bad("/isolation/address", "invalid", fmt.Sprintf("%q is not the address of a unix socket (unix:///...)", req.Isolation.Address))
	}
	if r := req.Resources; req.Isolation == nil && r.GetCgroup() == "" && (r.GetCpuMillis() > 0 || r.GetMemoryBytes() > 0) {
		bad("/resources/cgroup", "required", "a build with limits needs the cgroup that has them")
	}
	if req.ImageRef != "" {
		if _, _, _, err := SplitRef(req.ImageRef); err != nil {
			bad("/imageRef", "invalid", err.Error())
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
				Message: "this looks like a secret: build arguments end up in the image history, so pass it as a secret mount instead"})
		}
	}
	for i, s := range req.Secrets {
		if s.GetId() == "" {
			bad(fmt.Sprintf("/secrets/%d/id", i), "required", "a secret mount needs an id")
		}
	}
	return d
}

func (b *Builder) Validate(_ context.Context, req *connect.Request[builderv1.ValidateRequest]) (*connect.Response[builderv1.ValidateResponse], error) {
	return connect.NewResponse(&builderv1.ValidateResponse{Diagnostics: b.validate(req.Msg.Request)}), nil
}

// scratch makes a fresh directory under the work directory, and done removes
// it. The registry logins of a build are in there, so a server that is killed
// must not leave it for good: sweep removes it when nobody has its lock.
func (b *Builder) scratch(kind string) (dir string, done func(), err error) {
	base := filepath.Join(b.Conf().workDir(b.Env.StateDir), kind)
	if err := os.MkdirAll(base, 0o750); err != nil {
		return "", nil, fmt.Errorf("create %s: %w", base, diskHint(err))
	}
	f, err := os.CreateTemp(base, scratchPrefix+"*"+scratchLock)
	if err != nil {
		return "", nil, fmt.Errorf("create a build folder in %s: %w", base, diskHint(err))
	}
	_ = f.Close()
	dir = strings.TrimSuffix(f.Name(), scratchLock)
	release, err := tryLock(f.Name())
	if release == nil {
		if runtime.GOOS == "linux" {
			_ = os.Remove(f.Name())
			return "", nil, err
		}
		release = func() {} // no locks here, so sweep gets none either and removes nothing
	}
	done = func() {
		_ = os.RemoveAll(dir)
		_ = os.Remove(f.Name())
		release()
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		done()
		return "", nil, fmt.Errorf("create %s: %w", dir, diskHint(err))
	}
	return dir, done, nil
}

// The names of what scratch makes. workDir can be a disk with folders of
// somebody's own, so sweep touches nothing else.
const scratchPrefix, scratchLock = "kild-", ".lock"

// sweep removes the directories of scratch that no process uses any more.
func (b *Builder) sweep() {
	for _, kind := range []string{"builds", "detect"} {
		base := filepath.Join(b.Conf().workDir(b.Env.StateDir), kind)
		es, _ := os.ReadDir(base)
		for _, e := range es {
			lock := filepath.Join(base, e.Name())
			dir, ok := strings.CutSuffix(lock, scratchLock)
			if !ok || !strings.HasPrefix(e.Name(), scratchPrefix) {
				continue
			}
			if _, err := os.Lstat(dir); err != nil { // being made: the lock comes first
				continue
			}
			release, err := tryLock(lock)
			if release == nil {
				if err != nil && runtime.GOOS == "linux" {
					b.Env.Logger.Warn("could not see whether a build folder is still in use", "folder", dir, "err", err)
				}
				continue
			}
			if err := os.RemoveAll(dir); err != nil {
				b.Env.Logger.Warn("could not remove the folder of a build that was cut off. Registry logins may be in it: remove it by hand", "folder", dir, "err", err)
			} else {
				_ = os.Remove(lock)
			}
			release()
		}
	}
}

func (b *Builder) Detect(ctx context.Context, req *connect.Request[builderv1.DetectRequest]) (*connect.Response[builderv1.DetectResponse], error) {
	src := req.Msg.Source
	if p, msg := ValidateSource(b.Conf(), src); p != "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s: %s", p, msg))
	}
	dir, done, err := b.scratch("detect")
	if err != nil {
		return nil, err
	}
	defer done()
	co, err := Fetch(ctx, b.Conf(), src, filepath.Join(dir, "src"), func(string) {})
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	res, err := b.FE.Detect(context.WithValue(ctx, optionsKey{}, req.Msg.Options), b, co, src)
	if err != nil {
		return nil, err
	}
	if res.Plan != nil {
		res.Plan.Builder = b.ID
	}
	return connect.NewResponse(res), nil
}

func (b *Builder) Build(ctx context.Context, req *connect.Request[builderv1.BuildRequest], stream *connect.ServerStream[builderv1.BuildResponse]) error {
	r := req.Msg
	if r.BuildId == "" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("build_id is required"))
	}
	if d := b.validate(r); len(d.Errors) > 0 {
		return connect.NewError(connect.CodeInvalidArgument, errors.New(d.Errors[0].Path+": "+d.Errors[0].Message))
	}
	return b.Runs.Build(ctx, r.BuildId, func(ctx context.Context, emit func(*builderv1.BuildResponse)) (*builderv1.BuildResult, error) {
		return b.build(ctx, r, emit)
	}, stream.Send)
}

func (b *Builder) Cancel(_ context.Context, req *connect.Request[builderv1.CancelRequest]) (*connect.Response[builderv1.CancelResponse], error) {
	return connect.NewResponse(&builderv1.CancelResponse{Cancelled: b.Runs.Cancel(req.Msg.BuildId)}), nil
}

// slot waits for a free build slot (maxParallel), first come first served, and
// returns its release. waiting hears the place in the queue whenever it changes:
// 1 is the next, 0 that the wait is over. With no wait it hears nothing.
func (b *Builder) slot(ctx context.Context, waiting func(place, running int)) (func(), error) {
	me, said := new(int), 0
	b.mu.Lock()
	b.queue = append(b.queue, me)
	b.mu.Unlock()
	for {
		b.mu.Lock()
		at, n := slices.Index(b.queue, me), b.running
		mine := n+at < max(1, b.Conf().MaxParallel) // also those before it get one
		if mine || ctx.Err() != nil {
			b.queue = slices.Delete(b.queue, at, at+1)
		}
		if ctx.Err() != nil {
			b.mu.Unlock()
			return nil, ctx.Err()
		}
		if mine {
			b.running++
		}
		b.mu.Unlock()
		if mine {
			if said > 0 {
				waiting(0, n)
			}
			return func() { b.mu.Lock(); b.running--; b.mu.Unlock() }, nil
		}
		if at+1 != said {
			said = at + 1
			waiting(said, n)
		}
		select {
		case <-ctx.Done():
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// step runs f as one named step with its own StepStarted/StepFinished.
func step(emit func(*builderv1.BuildResponse), id, name string, f func(log func(string)) error) error {
	start := time.Now()
	emit(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_StepStarted{StepStarted: &builderv1.StepStarted{StepId: id, Name: name}}})
	err := f(func(text string) {
		emit(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_Log{Log: &builderv1.BuildLog{StepId: id, Text: text, Stream: "stdout"}}})
	})
	fin := &builderv1.StepFinished{StepId: id, DurationMs: time.Since(start).Milliseconds()}
	if err != nil {
		fin.Error = err.Error()
	}
	emit(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_StepFinished{StepFinished: fin}})
	return err
}

const minFreeBytes = 1 << 30

func (b *Builder) build(ctx context.Context, r *builderv1.BuildRequest, emit func(*builderv1.BuildResponse)) (*builderv1.BuildResult, error) {
	c := b.Conf()
	told := false
	release, err := b.slot(ctx, func(place, running int) {
		if !told {
			told = true
			emit(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_Log{Log: &builderv1.BuildLog{Text: fmt.Sprintf("waiting for a build slot (%d running, maxParallel %d)", running, b.Conf().MaxParallel), Stream: "stdout"}}})
		}
		emit(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_Waiting{Waiting: &builderv1.Waiting{Place: uint32(place)}}}) //nolint:gosec // a place in a queue
	})
	if err != nil {
		return nil, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, c.buildTimeout(r.GetResources().GetTimeoutMs())) // of the build, not of its wait
	defer cancel()
	b.Env.Logger.Info("build started", "build", r.BuildId)
	dir, done, err := b.scratch("builds")
	if err != nil {
		return nil, err
	}
	defer done()
	if free, err := freeBytes(dir); err == nil && free < minFreeBytes {
		return nil, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("only %s free under %s; builds need at least %s. Free space, prune build caches, or set workDir to a larger disk", size(int64(free)), dir, size(minFreeBytes))) //nolint:gosec // free fits
	}
	j := &Job{Req: r, Dir: dir, Emulates: c.emulates(r.Platforms)}
	inFlight := func() {} // marks this build on the shared daemon, so a settings change never restarts it mid-build
	run := layers.Build{ID: r.BuildId, Owner: layers.Owner(r.CacheOwner), Start: time.Now(), Key: r.Cache.GetOwnKey()}
	defer func() {
		switch {
		case run.End.IsZero() || j.Tools.State == "": // it never got to BuildKit, or there is nothing to remember
			inFlight()
		case r.GetResources().GetCgroup() != "": // its daemon ends with it
			b.remember(j.Tools, run, r.Cache.GetDropBefore())
			if r.Cache.GetClear() {
				b.clearAfter(j.Tools, run)
			}
			inFlight()
		default:
			go func() {
				b.remember(j.Tools, run, r.Cache.GetDropBefore())
				inFlight()
				if r.Cache.GetClear() {
					b.clearAfter(j.Tools, run)
				}
			}()
		}
	}()
	// BuildKit first: while it can't start, a retried build never fetches the source again.
	if err := step(emit, "buildkit", "connect to BuildKit", func(log func(string)) error {
		if r.Isolation != nil {
			t, err := b.Daemon.Isolated(ctx, c, b.Env.StateDir, r.Isolation)
			if j.Tools = t; err == nil {
				log("BuildKit " + helperBuildKit.Version + " in the build's own microVM")
			}
			if t.Note != "" {
				log(t.Note)
			}
			return err
		}
		if !filesThere(filepath.Join(c.workDir(b.Env.StateDir), "helpers", helperBuildKit.Name+"@"+helperBuildKit.Version), helperBuildKit.Files) {
			log("fetching BuildKit " + helperBuildKit.Version + ", once for this machine")
		}
		if j.Emulates != "" {
			if err := b.Daemon.Emulators(ctx, c, b.Env.StateDir, j.Emulates, log); err != nil {
				return err
			}
		}
		if res := r.GetResources(); res.GetCgroup() != "" {
			t, done, err := b.Daemon.Limited(ctx, c, b.Env.StateDir, res, r.CachePolicy, b.frontends(), func(pid int) {
				emit(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_Hold{Hold: &builderv1.Hold{Pid: uint32(pid)}}}) //nolint:gosec // a pid
			})
			j.Tools, inFlight = t, done
			if err == nil {
				log("BuildKit " + helperBuildKit.Version + ", started for this build alone")
			}
			return err
		}
		t, done, err := b.Daemon.Ensure(ctx, c, b.Env.StateDir, r.CachePolicy, &run)
		j.Tools, inFlight = t, done
		if err == nil {
			log("BuildKit " + helperBuildKit.Version + " at " + t.Addr)
		}
		if t.Note != "" {
			log(t.Note)
		}
		return err
	}); err != nil {
		return nil, wrap(ctx, connect.CodeUnavailable, err)
	}
	if err := step(emit, "source", "fetch source", func(log func(string)) error {
		co, err := Fetch(ctx, c, r.Source, filepath.Join(dir, "src"), log)
		j.Checkout = co
		return err
	}); err != nil {
		return nil, wrap(ctx, connect.CodeFailedPrecondition, err)
	}
	var files map[string]string
	if r.CacheOwner != "" {
		files = c.fingerprint(j.Checkout) // before the plan, which may write files
	}
	var frontend []string
	var plan *builderv1.Plan
	if err := step(emit, "plan", "prepare build plan", func(log func(string)) error {
		j.Log = log
		var err error
		frontend, plan, err = b.FE.Prepare(ctx, b, j)
		return err
	}); err != nil {
		return nil, wrap(ctx, connect.CodeFailedPrecondition, err)
	}
	ref := r.ImageRef
	if ref == "" {
		ref = strings.TrimRight(c.Registry, "/") + "/kild/builds:" + r.BuildId
	}
	reg, repo, _, err := SplitRef(ref)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	logins := ""
	if c.SecretDir != "" {
		logins = filepath.Join(c.SecretDir, filepath.Base(dir))
		defer func() { _ = os.RemoveAll(logins) }()
	}
	run.Start, run.Open = time.Now(), !knowsKey(j.Syntax)
	keep := b.keeper(j)
	if keep != nil {
		run.Steps = append(run.Steps, keep.steps()...)
		defer keep.ended()
		keep.fill(ctx, emit)
	}
	solved, err := Run(ctx, j.Tools, Solve{LoginDir: logins, Frontend: frontend, ImageRef: ref, Insecure: c.RegistryInsecure, Platforms: r.Platforms, Emulates: j.Emulates, Syntax: j.Syntax, EmulatorHang: time.Duration(c.EmulatorHangSeconds) * time.Second,
		BuildArgs: r.BuildArgs, Secrets: r.Secrets, Cache: r.Cache, Logins: r.RegistryLogins, Dir: dir, StatusLines: c.StatusLines}, func(ev *builderv1.BuildResponse) {
		if s := ev.GetStepStarted(); s != nil {
			run.Steps = append(run.Steps, s.Name)
		}
		emit(ev)
	})
	if keep != nil && err == nil {
		keep.keep(ctx, emit)
	} else if keep != nil {
		keep.heal(ctx, emit)
	}
	run.End = time.Now()
	if err != nil {
		return nil, wrap(ctx, connect.CodeAborted, err)
	}
	res := &builderv1.BuildResult{ImageRef: ref, Digest: solved.Digest, Plan: plan, StartCommand: plan.GetStartCommand(), Ports: plan.GetPorts(), Platforms: r.Platforms}
	if c.SecretDir != "" {
		// A node's build may upload its image and reads nothing back: the server looks at what it has.
		b.Env.Logger.Debug("the server inspects the image", "build", r.BuildId)
	} else if img, err := Inspect(ctx, reg, repo, solved.Digest, c.RegistryInsecure); err != nil {
		b.Env.Logger.Warn("could not inspect the pushed image", "build", r.BuildId, "err", err)
	} else {
		res.SizeBytes, res.User = img.Size, img.User
		if len(img.Platforms) > 0 {
			res.Platforms = img.Platforms
		}
		if res.StartCommand == "" {
			res.StartCommand = img.StartCommand
		}
		if len(img.Ports) > 0 {
			res.Ports = img.Ports
		}
	}
	if len(res.Platforms) == 0 {
		res.Platforms = []string{"linux/" + runtime.GOARCH}
	}
	if br, ok := b.FE.(BaseReporter); ok {
		res.BaseImages = br.BaseImages(j)
	}
	if err := compareSource(c.workDir(b.Env.StateDir), r.CacheOwner, files, res); err != nil {
		b.Env.Logger.Warn("could not remember which files this build had, so the next one cannot say what changed", "build", r.BuildId, "err", diskHint(err))
	}
	b.Env.Logger.Info("build finished", "build", r.BuildId, "image", ref, "digest", solved.Digest)
	return res, nil
}

// wrap gives an error a code unless it is a cancel or already has one.
func wrap(ctx context.Context, code connect.Code, err error) error {
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return connect.NewError(connect.CodeDeadlineExceeded, fmt.Errorf("the build ran out of time (buildTimeoutSeconds or the request's timeout): %w", err))
		}
		return ctx.Err()
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return err
	}
	return connect.NewError(code, err)
}

// RandID is a short random hex id.
func RandID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

type optionsKey struct{}

// DetectOptions are the Detect request's builder options, for a frontend's Detect.
func DetectOptions(ctx context.Context) map[string]string {
	m, _ := ctx.Value(optionsKey{}).(map[string]string)
	return m
}
