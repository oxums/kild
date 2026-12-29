package functions

// Compiling a function to WebAssembly (D363). A function on f/wasm may be
// source files in one of plugins/function/wasm/presets' languages: Compile
// builds them on the server's builder, in the language's toolchain image
// (toolchains.go), and keeps the component in Kild's registry. The editor's
// Compile (with the unsaved files), a test of the working copy and a deploy all
// come here, so a deploy right after a compile has nothing left to do.
//
// Nothing of a function runs on this host: its code is only ever input of a
// build step in the builder's sandbox. What comes back, the component and what
// the compiler printed, may be crafted, so both are bounded and only parsed.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/plugins/function/wasm/presets"
)

var (
	SetWasmBuildTimeout = config.NewDuration("functions.wasm.build.timeout", 5*time.Minute, config.UnitOf("ms"), config.Range(10_000, 3_600_000), buildGroup,
		config.Desc("Compile timeout", "How long compiling a function to WebAssembly may take, without the first download of the language's toolchain."))
	SetWasmCacheBytes = config.NewInt("functions.wasm.build.cache_bytes", 1<<30, config.UnitOf("B"), config.Range(16<<20, 100<<30), buildGroup, config.IsAdvanced(),
		config.Desc("Compile cache per function", "How large the build cache of one function in one language may get: its dependencies and compiled parts, which make the next compile quick. A larger one is emptied at the next compile. The builder's own limit for all caches together still counts."))
	SetWasmCacheAge = config.NewDuration("functions.wasm.build.cache_age", 14*24*time.Hour, config.UnitOf("ms"), config.Range(3_600_000, 365*24*3_600_000), buildGroup, config.IsAdvanced(),
		config.Desc("Compile cache age", "A function's build cache is emptied when it was started longer ago than this, so that nothing old stays in it for good."))
	SetWasmMemory = config.NewInt("functions.wasm.build.memory_mb", 2048, config.UnitOf("MB"), config.Range(256, 256<<10), buildGroup, config.IsAdvanced(),
		config.Desc("Compile memory", "How much memory compilers plan with: it sets how many parts of a function are compiled at once, and the heap of the Go and JavaScript tools. It is no hard limit; for one, limit the builder itself (Settings → Components). Raise it when a compile says that it ran out of memory."))
	SetWasmLogBytes = config.NewInt("functions.wasm.build.log_bytes", 1<<20, config.UnitOf("B"), config.Range(16<<10, 64<<20), buildGroup, config.IsAdvanced(),
		config.Desc("Compiler output", "How much of what the compiler prints is kept. Errors after that are cut off."))
	SetWasmDiagnostics = config.NewInt("functions.wasm.build.diagnostics", 200, config.Range(1, 10_000), buildGroup, config.IsAdvanced(),
		config.Desc("Compile errors shown", "How many errors and warnings of one compile are shown. The rest is counted."))
)

// Outcomes of a compile.
const (
	CompileOK         = "ok"
	CompileErrors     = "errors"
	CompileFailed     = "failed"
	CompileSuperseded = "superseded"
	CompileCancelled  = "cancelled"
)

// Diagnostic is one message of a compiler, at its place in the function's own files.
type Diagnostic struct {
	File      string `json:"file,omitempty" doc:"The function's file. Empty: it is about none of them."`
	Line      int    `json:"line,omitempty" doc:"From 1."`
	Column    int    `json:"column,omitempty" doc:"From 1, in UTF-16 units as editors count."`
	EndLine   int    `json:"endLine,omitempty"`
	EndColumn int    `json:"endColumn,omitempty" doc:"The first column after it."`
	Severity  string `json:"severity" enum:"error,warning"`
	Code      string `json:"code,omitempty" doc:"The compiler's own code, like E0425."`
	Message   string `json:"message"`
	Hint      string `json:"hint,omitempty" doc:"How to fix it, when the compiler or Kild knows."`
	Generated bool   `json:"generated,omitempty" doc:"The place is in code a tool generated, not in yours."`
}

// String is the diagnostic as compilers print one: main.go:3:5: error: message.
func (d Diagnostic) String() string {
	var b strings.Builder
	if d.File != "" {
		b.WriteString(d.File + ":")
		if d.Line > 0 {
			fmt.Fprintf(&b, "%d:%d:", d.Line, max(d.Column, 1))
		}
		b.WriteByte(' ')
	}
	b.WriteString(d.Severity + ": " + d.Message)
	if d.Code != "" {
		b.WriteString(" [" + d.Code + "]")
	}
	if d.Hint != "" {
		b.WriteString(". " + sentence(d.Hint))
	}
	return b.String()
}

// CompileResult is how a compile ended.
type CompileResult struct {
	ID          string       `json:"id"`
	Outcome     string       `json:"outcome" enum:"ok,errors,failed,superseded,cancelled" doc:"errors: the code does not compile, or the runner cannot run what came out (diagnostics say why). failed: the compile itself did not work (message says why). superseded: a newer compile of the function took its place."`
	Message     string       `json:"message,omitempty" doc:"failed: what happened and how to fix it."`
	Diagnostics []Diagnostic `json:"diagnostics" nullable:"false"`
	More        int          `json:"more,omitempty" doc:"Diagnostics left out (functions.wasm.build.diagnostics)."`
	Artifact    *Artifact    `json:"artifact,omitempty" doc:"ok: the component."`
	Component   *WitView     `json:"component,omitempty" doc:"What the component imports and exports, when there is one."`
	DurationMs  int64        `json:"durationMs"`
	Cached      bool         `json:"cached,omitempty" doc:"Nothing changed since the last compile, so its result is this one's."`
}

// failure is the result as one text, for a deployment or a test that needed it.
func (r *CompileResult) failure() string {
	switch r.Outcome {
	case CompileOK:
		return ""
	case CompileErrors:
		var lines []string
		for _, d := range r.Diagnostics {
			if d.Severity == "error" {
				lines = append(lines, d.String())
			}
		}
		n := len(lines)
		if n > 10 {
			lines = append(lines[:10], fmt.Sprintf("and %d more errors", n-10))
		}
		return "The function does not compile:\n" + strings.Join(lines, "\n") + "\nFix the code in its Code tab, then deploy again."
	case CompileFailed:
		return r.Message
	}
	return "The compile was stopped before it ended. Start it again."
}

// CompileEvent is one step of a compile, as the API streams it.
type CompileEvent struct {
	Type       string         `json:"type" enum:"state,progress,log,result"`
	State      string         `json:"state,omitempty" enum:"waiting,toolchain,building,reading"`
	Text       string         `json:"text,omitempty"`
	DoneBytes  int64          `json:"doneBytes,omitempty"`
	TotalBytes int64          `json:"totalBytes,omitempty"`
	Result     *CompileResult `json:"result,omitempty"`
}

// CompileRequest is one function's files to compile.
type CompileRequest struct {
	ProjectID, EnvID, ResID string
	Caps                    *functionv1.Capabilities // of the runner it is for
	Spec                    *Spec                    // preset, entry and files
	By                      string                   // newer compiles of the same function by the same one replace older ones
	Keep                    bool                     // a deploy: the component goes where deployments keep theirs
}

// compiling is a compile that has the turn of its function and user.
type compiling struct {
	cancel context.CancelCauseFunc
	ended  chan struct{} // closed when it and every one before it are over
}

// compiled is the last good compile of a function.
// shortcut: those of deleted functions stay until Kild restarts, and their one component in the registry until it is removed by hand, as their deployments' do; remove both once deleting a function cleans up its repositories.
type compiled struct {
	key string
	res CompileResult
}

var errSuperseded = errors.New("a newer compile took its place")

// Compiled reports whether sp is source files Kild compiles to a component.
func (sp *Spec) Compiled() bool {
	return !sp.Fetched() && len(sp.Files) > 0 && presets.Of(sp.Preset) != nil
}

// CompileLanguage is the language sp's files are compiled as: its preset, what
// another runner calls the same language, or what the entry's name says.
func CompileLanguage(sp *Spec) string {
	switch sp.Preset {
	case "node", "bun", "deno":
		return "javascript"
	case "":
		for _, l := range presets.Languages {
			if slices.ContainsFunc(l.Ext, func(e string) bool { return strings.HasSuffix(sp.Entry, e) }) {
				return l.ID
			}
		}
	}
	return sp.Preset
}

func presetFiles(sp *Spec) ([]presets.File, error) {
	out := make([]presets.File, 0, len(sp.Files))
	for _, f := range sp.Files {
		b, err := f.Bytes()
		if err != nil {
			return nil, fmt.Errorf("%w: %s is not valid base64: %v", store.ErrInvalid, f.Path, err)
		}
		out = append(out, presets.File{Path: f.Path, Content: b})
	}
	return out, nil
}

func diagnosticsOf(list []presets.Diagnostic) []Diagnostic {
	out := make([]Diagnostic, 0, len(list))
	for _, d := range list {
		out = append(out, Diagnostic(d))
	}
	return out
}

// CheckSource is what can be said about sp's files without compiling them.
func CheckSource(sp *Spec) (errs, warns []string, err error) {
	files, err := presetFiles(sp)
	if err != nil {
		return nil, nil, err
	}
	for _, d := range diagnosticsOf(presets.Check(sp.Preset, sp.Entry, files)) {
		if d.Severity == "error" {
			errs = append(errs, d.String())
		} else {
			warns = append(warns, d.String())
		}
	}
	return errs, warns, nil
}

// Compile compiles in.Spec. emit gets what happens, from one goroutine, the
// result included. Every way it can go wrong is a result.
func (s *Service) Compile(ctx context.Context, in CompileRequest, emit func(CompileEvent)) *CompileResult {
	start := time.Now()
	res := s.compile(ctx, in, emit)
	res.DurationMs = time.Since(start).Milliseconds()
	if res.ID == "" {
		res.ID = domain.NewID("cmp")
	}
	if res.Diagnostics == nil {
		res.Diagnostics = []Diagnostic{}
	}
	emit(CompileEvent{Type: "result", Result: res})
	return res
}

func (s *Service) compile(ctx context.Context, in CompileRequest, emit func(CompileEvent)) *CompileResult {
	failed := func(err error) *CompileResult {
		return &CompileResult{Outcome: CompileFailed, Message: sentence(strings.TrimSuffix(invalid(err), ".")) + "."}
	}
	l := presets.Of(in.Spec.Preset)
	if l == nil {
		return failed(unknownLanguage(in.Spec.Preset))
	}
	if s.Artifacts == nil || s.Images == nil || s.ImageFiles == nil {
		return failed(errRegistryOff)
	}
	files, err := presetFiles(in.Spec)
	if err != nil {
		return failed(err)
	}
	if list := diagnosticsOf(presets.Check(l.ID, in.Spec.Entry, files)); slices.ContainsFunc(list, func(d Diagnostic) bool { return d.Severity == "error" }) {
		return &CompileResult{Outcome: CompileErrors, Diagnostics: list}
	}

	ctx, end := s.compileTurn(ctx, in.ResID+"\x00"+in.By, func() {
		emit(CompileEvent{Type: "state", State: "waiting", Text: "Stopping the compile before this one"})
	})
	defer end()
	stopped := func(err error) *CompileResult {
		switch cause := context.Cause(ctx); {
		case ctx.Err() == nil:
			return failed(err)
		case errors.Is(cause, errSuperseded):
			return &CompileResult{Outcome: CompileSuperseded}
		case errors.Is(cause, errStopping):
			return failed(cause)
		}
		return &CompileResult{Outcome: CompileCancelled}
	}
	if ctx.Err() != nil {
		return stopped(nil)
	}

	announced := false
	tool, err := s.toolchain(ctx, l, func(done, total int64) {
		if !announced {
			announced = true
			emit(CompileEvent{Type: "state", State: "toolchain", Text: "Getting the " + l.Label + " toolchain (once per server)"})
		}
		emit(CompileEvent{Type: "progress", DoneBytes: done, TotalBytes: total})
	})
	if err != nil {
		return stopped(err)
	}

	key := sourceKey(tool, in.Spec.Entry, files)
	if res := s.lastCompile(ctx, in, key); res != nil {
		return res
	}
	id := domain.NewID("cmp")
	emit(CompileEvent{Type: "state", State: "building", Text: "Compiling " + in.Spec.Entry})
	res, err := s.buildComponent(ctx, in, l, id, tool, files, emit)
	if err != nil {
		return stopped(err)
	}
	res.ID = id
	if res.Outcome == CompileOK {
		s.compMu.Lock()
		if s.comps == nil {
			s.comps = map[string]compiled{}
		}
		old := s.comps[in.ResID]
		s.comps[in.ResID] = compiled{key, *res}
		s.compMu.Unlock()
		// One compile per function is kept besides what its deployments run.
		if a := old.res.Artifact; a != nil && a.Manifest != res.Artifact.Manifest {
			if err := s.Images.Delete(ctx, compileRepo(in.ResID), a.Manifest); err != nil && !errors.Is(err, registry.ErrNotFound) {
				s.Log.Debug("could not remove an older compile; the registry's retention will", "function", in.ResID, "err", err)
			}
		}
	}
	return res
}

// compileTurn makes this the running compile of key: the one before it is told
// to stop, and has when this returns. end gives the turn back.
func (s *Service) compileTurn(ctx context.Context, key string, waiting func()) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	me := &compiling{cancel: cancel, ended: make(chan struct{})}
	s.compMu.Lock()
	if s.turns == nil {
		s.turns = map[string]*compiling{}
	}
	before := s.turns[key]
	s.turns[key] = me
	s.compMu.Unlock()
	if before != nil {
		before.cancel(errSuperseded)
		select {
		case <-before.ended:
		default:
			waiting()
			select {
			case <-before.ended:
			case <-ctx.Done():
			}
		}
	}
	return ctx, func() {
		cancel(nil)
		s.compMu.Lock()
		if s.turns[key] == me {
			delete(s.turns, key)
		}
		s.compMu.Unlock()
		if before == nil {
			close(me.ended)
			return
		}
		go func() { // replaced while it waited itself: the next one waits for both
			<-before.ended
			close(me.ended)
		}()
	}
}

// sourceKey names what goes into a compile: the same key gives the same component.
func sourceKey(tool, entry string, files []presets.File) string {
	h := sha256.New()
	add := func(b []byte) {
		_, _ = fmt.Fprintf(h, "%d:", len(b)) // hash writes never fail
		h.Write(b)
	}
	add([]byte(tool))
	add([]byte(entry))
	files = slices.Clone(files)
	slices.SortFunc(files, func(a, b presets.File) int { return strings.Compare(a.Path, b.Path) })
	for _, f := range files {
		add([]byte(f.Path))
		add(f.Content)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// compileRepo is where the editor's compiles are kept: apart from what
// deployments run, so that compiling often never pushes a rollback out of the
// registry's retention.
func compileRepo(resID string) string { return "function-compiles/" + resID }

// lastCompile is the function's last compile when nothing changed since; nil: compile.
func (s *Service) lastCompile(ctx context.Context, in CompileRequest, key string) *CompileResult {
	s.compMu.Lock()
	c, ok := s.comps[in.ResID]
	s.compMu.Unlock()
	if !ok || c.key != key {
		return nil
	}
	a, f, err := s.OpenArtifact(ctx, in.ProjectID, in.ResID, c.res.Artifact)
	if err != nil {
		return nil // removed meanwhile
	}
	defer func() { _ = f.Close() }() // read-only
	res := c.res
	if in.Keep {
		if a, err = s.Upload(ctx, in.Caps, in.ResID, f, a.Name); err != nil {
			return nil
		}
	}
	res.Artifact, res.Cached = a, true
	return &res
}

// buildComponent is the build itself. An error is trouble with the build; what is wrong with the code is in the result.
func (s *Service) buildComponent(ctx context.Context, in CompileRequest, l *presets.Language, id, tool string, files []presets.File, emit func(CompileEvent)) (*CompileResult, error) {
	set := func(i config.IntSetting) int { return i.Get(s.Config, config.Instance) }
	timeout, logBytes, limit := SetWasmBuildTimeout.Get(s.Config, config.Instance), int64(set(SetWasmLogBytes)), s.ArtifactLimit(in.Caps)
	// The key is as hard to guess as the function's trigger token, and unlike the
	// function's id it is in no URL: another project's build cannot name this cache.
	sum := sha256.Sum256([]byte("kild-compile-cache\x00" + s.Token(in.EnvID, in.ResID)))
	dockerfile, err := presets.Build(l.ID, presets.Options{Toolchain: tool, Entry: in.Spec.Entry, Files: files, CacheKey: hex.EncodeToString(sum[:16]),
		CacheBytes: int64(set(SetWasmCacheBytes)), CacheAge: SetWasmCacheAge.Get(s.Config, config.Instance), MemoryMB: set(SetWasmMemory), LogBytes: logBytes, Try: id})
	if err != nil {
		return nil, err
	}
	src := make([]deploy.FunctionFile, 0, len(in.Spec.Files))
	for _, f := range in.Spec.Files {
		src = append(src, deploy.FunctionFile{Path: f.Path, Content: f.Content, Encoding: f.Encoding})
	}
	// The time starts with the build's first step: before that it waits for
	// other builds, which the code is not to blame for.
	bctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var clock *time.Timer
	defer func() {
		if clock != nil {
			clock.Stop()
		}
	}()
	repo := "kild/compiles/" + in.ResID
	var last string
	var sent int64
	waited := false
	image, err := s.Engine.BuildFiles(bctx, deploy.FilesBuild{ID: id, Dockerfile: dockerfile, Files: src, Repo: repo, Tag: id, Project: in.ProjectID, Environment: in.EnvID, Reads: []string{tool}}, func(ev *builderv1.BuildResponse) {
		if ev.GetStepStarted() != nil && clock == nil {
			clock = time.AfterFunc(timeout, func() { cancel(context.DeadlineExceeded) })
			if waited {
				emit(CompileEvent{Type: "state", State: "building", Text: "Compiling " + in.Spec.Entry})
			}
		}
		t := clean(ev.GetLog().GetText())
		if t == "" {
			return
		}
		last = tail(last+"\n"+t, 600)
		if clock == nil && !waited {
			waited = true
			emit(CompileEvent{Type: "state", State: "waiting", Text: sentence(t)})
			return
		}
		if sent += int64(len(t)); sent-int64(len(t)) >= logBytes {
			return
		}
		if sent >= logBytes {
			t += "\n[the rest of the output is left out here: functions.wasm.build.log_bytes]"
		}
		emit(CompileEvent{Type: "log", Text: t})
	})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return nil, fmt.Errorf("compiling took longer than %s, so it was stopped: the first compile of a function gets its dependencies, so try once more; if it stays slow, use fewer of them, or raise functions.wasm.build.timeout", timeout)
		}
		if last != "" && ctx.Err() == nil {
			err = fmt.Errorf("%w (it ended with: %s)", err, strings.Join(strings.Fields(last), " "))
		}
		if ctx.Err() == nil && strings.Contains(strings.ToLower(err.Error()), "no space left on device") {
			err = fmt.Errorf("%w. %s, then compile again", err, diskFull)
		}
		return nil, fmt.Errorf("the build did not work: %w", err)
	}
	defer func() { // it was only the way here
		ctx := context.WithoutCancel(ctx)
		err := s.Images.Delete(ctx, repo, id)
		// By digest it goes for good, and with it every tag it has: not while
		// another compile of the function may have made, and still read, the same one.
		if tags, terr := s.Images.Tags(ctx, repo); err == nil && terr == nil && len(tags) == 0 {
			_, digest, _ := strings.Cut(image, "@")
			err = s.Images.Delete(ctx, repo, digest)
		}
		if err != nil && !errors.Is(err, registry.ErrNotFound) {
			s.Log.Debug("could not remove a compile's image; the registry's retention will", "image", image, "err", err)
		}
	}()

	emit(CompileEvent{Type: "state", State: "reading", Text: "Checking the component"})
	const small = 64 // the exit status
	rctx, done := context.WithTimeout(ctx, SetSourceReadTimeout.Get(s.Config, config.Instance))
	defer done()
	got, _, _, err := s.ImageFiles(rctx, image, "/kild-function", runtime.GOARCH, registry.FileLimits{MaxBytes: int(limit + logBytes + small), MaxFiles: 3})
	switch {
	case errors.Is(err, registry.ErrTooLarge):
		return &CompileResult{Outcome: CompileErrors, Diagnostics: []Diagnostic{tooLarge(l, limit)}}, nil
	case err != nil:
		return nil, fmt.Errorf("the compiled function could not be read back from Kild's registry: %w", err)
	}
	var wasm, out, code []byte
	for _, f := range got {
		switch f.Path {
		case "app.wasm":
			wasm = f.Content
		case "out":
			out = f.Content
		case "code":
			code = f.Content
		}
	}
	bad := strings.TrimSpace(string(code)) != "0" || len(wasm) == 0
	list, more := presets.Diagnostics(l.ID, out, files, bad, set(SetWasmMemory), set(SetWasmDiagnostics))
	res := &CompileResult{Outcome: CompileErrors, Diagnostics: diagnosticsOf(list), More: more}
	if bad {
		return res, nil
	}
	problem := func(msg, hint string) (*CompileResult, error) {
		res.Diagnostics = append([]Diagnostic{{Severity: "error", Message: msg, Hint: hint}}, res.Diagnostics...)
		return res, nil
	}
	if int64(len(wasm)) > limit {
		res.Diagnostics = append([]Diagnostic{tooLarge(l, limit)}, res.Diagnostics...)
		return res, nil
	}
	if res.Component, err = s.inspect(in.Caps, bytes.NewReader(wasm)); err != nil {
		return problem(invalid(err), "")
	}
	if res.Component.Missing > 0 {
		for _, im := range slices.Backward(res.Component.Imports) {
			if im.State == WitMissing {
				_, _ = problem(im.Name+" ("+im.Label+") is something this runner does not have; it probably comes from "+im.Cause, im.Fix)
			}
		}
		return res, nil
	}
	if !res.Component.answers() {
		return problem("the code compiles, but the component answers nothing: it exports no HTTP handler", "start from the language's starter (a new function has it) and keep the part that hands the handler to WASI")
	}
	to := compileRepo(in.ResID)
	if in.Keep {
		to = artifactRepo(in.ResID)
	}
	w, err := s.Artifacts.PushWasm(ctx, to, bytes.NewReader(wasm), limit, "app.wasm")
	if err != nil {
		return nil, s.artifactErr(err, limit)
	}
	res.Outcome, res.Artifact = CompileOK, artifactOf(w)
	return res, nil
}

func tooLarge(l *presets.Language, limit int64) Diagnostic {
	return Diagnostic{Severity: "error", Message: fmt.Sprintf("the compiled component is over %s, the most a function may have", mib(limit)),
		Hint: "use fewer or smaller " + l.Label + " packages, or raise functions.artifact.max_bytes and the runner's maxArtifactBytes"}
}

func mib(n int64) string { return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20)) }

var ansi = regexp.MustCompile(`\x1b\[[0-9;:?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(\x07|\x1b\\)?`)

// clean is text from a build without what a terminal or a page would act on.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || r == '\x1b' || unicode.IsPrint(r) {
			return r
		}
		return -1
	}, strings.ToValidUTF8(s, "\uFFFD"))
	return strings.TrimRight(strings.ReplaceAll(ansi.ReplaceAllString(s, ""), "\x1b", ""), "\n")
}

// tail is the last n bytes of s, from a whole line where there is one.
func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[len(s)-n:]
	if _, rest, ok := strings.Cut(s, "\n"); ok {
		s = rest
	}
	return strings.ToValidUTF8(s, "")
}

// repoSource is the source files a repository has for f/wasm, to compile; nil
// when it holds a component already, or nothing Kild compiles.
func (s *Service) repoSource(sp *Spec, got []registry.ImageFile) *Spec {
	if sp.Source.Kind != SourceGit || slices.ContainsFunc(got, func(f registry.ImageFile) bool { return strings.HasSuffix(strings.ToLower(f.Path), ".wasm") }) {
		return nil
	}
	out := &Spec{}
	for _, f := range got {
		out.Files = append(out.Files, FileOf(f.Path, f.Content))
	}
	names := []string{"src/lib.rs", "main.go", "app.py"}
	for _, l := range presets.Languages {
		entry, _ := presets.Starter("", l.ID)
		names = append(names, entry)
	}
	entry, err := pickEntry(out.Files, sp.Source.Entry, append(names, strings.Split(SetSourceEntries.Get(s.Config, config.Instance), ",")...))
	if err != nil {
		return nil
	}
	out.Entry = entry
	if out.Preset = CompileLanguage(out); out.Preset == "" {
		return nil
	}
	return out
}

// compileFetched is fetched for source files: the deployment gets out, with the component sp compiles to.
func (s *Service) compileFetched(ctx context.Context, caps *functionv1.Capabilities, snap *deploy.Snapshot, p *deploy.FetchPlan, sp *Spec, out Spec) (*domain.Resource, []string, string) {
	log := func(lines ...string) { s.Logs(p.ResourceID, p.DeploymentID, "build", lines...) }
	res := s.Compile(ctx, CompileRequest{ProjectID: snap.ProjectID, EnvID: p.EnvironmentID, ResID: p.ResourceID, Caps: caps, Spec: sp, By: "deploy:" + p.DeploymentID, Keep: true}, func(ev CompileEvent) {
		if ev.Text != "" {
			log(strings.Split(ev.Text, "\n")...)
		}
	})
	for _, d := range res.Diagnostics {
		log(d.String())
	}
	if msg := res.failure(); msg != "" {
		return nil, nil, msg
	}
	out.Artifact = res.Artifact
	how := fmt.Sprintf("compiled in %.1f s", float64(res.DurationMs)/1000)
	if res.Cached {
		how = "nothing changed since the last compile"
	}
	return withSpec(snap.Resource, &out, []string{fmt.Sprintf("the component is %s (%s, %s)", res.Artifact.Digest, mib(res.Artifact.Size), how)})
}

// compiledCopy is r with its files compiled, for a test of them; r itself when there is nothing to compile.
func (s *Service) compiledCopy(ctx context.Context, caps *functionv1.Capabilities, projectID, envID, resID string, r *domain.Resource) (*domain.Resource, error) {
	sp := Of(r)
	if !caps.GetArtifacts() || sp.Artifact != nil || !sp.Compiled() {
		return r, nil
	}
	// A test is one silent request, too short for a toolchain's download.
	if l := presets.Of(sp.Preset); s.Images != nil {
		pins, err := s.pins(ctx)
		if err != nil {
			return nil, err
		}
		if _, err := s.ready(ctx, pins, l); errors.Is(err, registry.ErrNotFound) {
			s.getToolchain(l)
			return nil, fmt.Errorf("%w: the %s toolchain is not on this server yet, so Kild is getting it now (once per server). Compile shows how far it is; test again when it is there", store.ErrInvalid, l.Label)
		}
	}
	res := s.Compile(ctx, CompileRequest{ProjectID: projectID, EnvID: envID, ResID: resID, Caps: caps, Spec: sp, By: "test:" + store.Actor(ctx)}, func(CompileEvent) {})
	if msg := res.failure(); msg != "" {
		return nil, fmt.Errorf("%w: %s", store.ErrInvalid, msg)
	}
	out := *sp
	out.Artifact = res.Artifact
	nr, _, fail := withSpec(r, &out, nil)
	if fail != "" {
		return nil, errors.New(fail)
	}
	return nr, nil
}

// CompiledStarter is a new f/wasm function called name in a language Kild compiles.
func CompiledStarter(name, language string) (*Spec, error) {
	sp := &Spec{HTTP: HTTP{}, Schedules: []Schedule{}, Queues: []Consumer{}, Preset: language}
	if sp.Preset = CompileLanguage(sp); presets.Of(sp.Preset) == nil {
		return nil, unknownLanguage(language)
	}
	entry, files := presets.Starter(name, sp.Preset)
	sp.Entry = entry
	for _, f := range files {
		sp.Files = append(sp.Files, FileOf(f.Path, f.Content))
	}
	return sp, nil
}
