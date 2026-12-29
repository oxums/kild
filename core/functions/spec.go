package functions

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/robfig/cron/v3"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/queue"
	"github.com/lu2000luk/kild/core/store"
)

// Tiers (docs/10): isolate runners (f/deno, f/workerd, f/wasm, f/fake) run the code
// themselves; process runners (f/source, f/oci) plan a container the deploy
// engine builds and runs like a service.
const (
	TierIsolate = "isolate"
	TierProcess = "process"
)

// Aspect is the binding aspect that picks a function's runner (domain.BindingAspects).
const Aspect = "runner"

// Kind is the component kind prefix of runners (f/*).
const Kind = "f"

// Spec is spec.function of a function resource: its code and how it is
// triggered. The code lives in the environment document, so revisions are
// its history and every deployment snapshot carries the code it ran.
type Spec struct {
	Tier              string      `json:"tier,omitempty" doc:"isolate or process: set from the runner when the function is saved."`
	Preset            string      `json:"preset,omitempty" doc:"Process runners that build from files (f/source): node, bun, python, go, rust, php, ruby, java or dotnet."`
	Entry             string      `json:"entry,omitempty" doc:"The file that exports the handlers, e.g. index.ts."`
	Files             []File      `json:"files,omitempty"`
	Artifact          *Artifact   `json:"artifact,omitempty" doc:"f/wasm: the WebAssembly component that is the code, as PUT /v1/functions/{id}/artifact returned it. Kild sets it on a deployment whose source is git, build or oci."`
	Image             string      `json:"image,omitempty" doc:"f/oci: the image to run."`
	Port              int         `json:"port,omitempty" doc:"Process runners: the port the function listens on (0: the runner's default, 8080)."`
	HTTP              HTTP        `json:"http,omitempty"`
	Schedules         []Schedule  `json:"schedules,omitempty"`
	Queues            []Consumer  `json:"queues,omitempty"`
	Limits            Limits      `json:"limits,omitempty"`
	Permissions       Permissions `json:"permissions,omitempty"`
	Telemetry         *Telemetry  `json:"telemetry,omitempty" doc:"Tracing, log correlation and metrics for this function (D130); unset fields follow functions.telemetry.*."`
	CompatibilityDate string      `json:"compatibilityDate,omitempty" doc:"f/workerd: the Workers compatibility date (empty: the runner's)."`
	Source            *Source     `json:"source,omitempty" doc:"Where the code comes from (empty: manual, the files or the component above). git, build and oci fetch it at every deploy (isolate runners: f/deno, f/workerd, f/wasm)."`
	Origin            *Origin     `json:"origin,omitempty" readOnly:"true" doc:"Set by Kild on a deployment's copy of the spec: where its fetched files came from. Ignored when saving."`
}

// File is one file of a function: text, or binary (a .wasm module, data)
// carried as base64 so specs, revisions and snapshots stay JSON (D121).
type File struct {
	Path     string `json:"path" doc:"Relative, slash-separated: index.ts, lib/util.ts."`
	Content  string `json:"content" doc:"The text; with encoding base64, the file's bytes in standard base64."`
	Encoding string `json:"encoding,omitempty" enum:"utf8,base64," doc:"base64: a binary file (e.g. add.wasm), its content base64-encoded. Empty or utf8: text."`
	Digest   string `json:"digest,omitempty" writeOnly:"true" doc:"Instead of content (leave that empty): the digest from fileList of a file this function already has, so its code need not be sent again. Never stored."`
}

// Binary reports a base64 (binary) file.
func (f File) Binary() bool { return f.Encoding == EncodingBase64 }

// Bytes is the file's content as bytes (base64 decoded).
func (f File) Bytes() ([]byte, error) {
	if !f.Binary() {
		return []byte(f.Content), nil
	}
	return base64.StdEncoding.DecodeString(f.Content)
}

// FileOf is a file holding b: text when it is UTF-8 without NUL bytes (a
// .wasm module's header is valid UTF-8), else base64. The web's upload agrees.
func FileOf(p string, b []byte) File {
	if utf8.Valid(b) && bytes.IndexByte(b, 0) < 0 {
		return File{Path: p, Content: string(b)}
	}
	return File{Path: p, Content: base64.StdEncoding.EncodeToString(b), Encoding: EncodingBase64}
}

// File encodings.
const (
	EncodingUTF8   = "utf8"
	EncodingBase64 = "base64"
)

// HTTP is the HTTP trigger.
type HTTP struct {
	Public bool `json:"public" doc:"Anyone may call /fn/{id}/…, without signing in. Off: only signed-in members and API tokens that may deploy, at /v1/functions/{id}/invoke/…."`
}

// Schedule is a cron trigger.
type Schedule struct {
	Cron     string `json:"cron" doc:"Five fields (minute hour day month weekday) or @hourly, @daily…"`
	Timezone string `json:"timezone,omitempty" doc:"IANA name, e.g. Europe/Rome. Empty: functions.schedule.timezone."`
	Missed   string `json:"missed,omitempty" enum:"skip,once" doc:"A firing missed while Kild was down: skip it (default) or run it once."`
}

// Consumer is a queue trigger.
type Consumer struct {
	Queue             string `json:"queue" doc:"Queue name in this environment."`
	BatchSize         int    `json:"batchSize,omitempty" doc:"Messages per invocation (0: functions.queue.batch_size)."`
	VisibilityTimeout int    `json:"visibilityTimeoutMs,omitempty" doc:"How long a batch is hidden from other consumers while it runs (0: queue.default.visibility_timeout)."`
}

// Limits bound one invocation.
type Limits struct {
	TimeoutMs   int   `json:"timeoutMs,omitempty" doc:"How long one invocation may run, up to functions.invoke.max_timeout and the runner's own limit (0: functions.invoke.timeout)."`
	MemoryMb    int   `json:"memoryMb,omitempty"`
	Concurrency int   `json:"concurrency,omitempty"`
	Fuel        int64 `json:"fuel,omitempty" doc:"f/wasm: how many WebAssembly instructions one invocation may run (0: the runner's fuelDefault, off unless an admin set it). The same input always uses the same fuel, so it stops runaway work the same way on every server; counting makes the function slower."`
	Reuse       bool  `json:"reuse,omitempty" doc:"f/wasm: answer the next invocation with the instance of the last one instead of a fresh one. Faster, but memory from one request is visible to the next. Never shared with another function or version."`
}

// Permissions are what an isolate may touch (f/deno enforces all four).
type Permissions struct {
	Net   []string `json:"net,omitempty" doc:"Hosts it may connect to (host or host:port); * for any. Empty: the runner's default, within the project's egress policy."`
	Env   []string `json:"env,omitempty" doc:"Extra environment variables it may read beyond its own."`
	Read  []string `json:"read,omitempty"`
	Write []string `json:"write,omitempty"`
}

// CodeOf gives r the code that a deployment of it ran, which its source may
// not have any more.
func CodeOf(r, ran *domain.Resource) error {
	sp, was := Of(r), Of(ran)
	sp.Entry, sp.Files, sp.Artifact, sp.Origin = was.Entry, was.Files, was.Artifact, was.Origin
	return Put(r, sp)
}

// Of reads a function resource's spec.function (zero when it has none).
func Of(r *domain.Resource) *Spec {
	var w struct {
		Function *Spec `json:"function"`
	}
	if r != nil && len(r.Spec) > 0 {
		_ = json.Unmarshal(r.Spec, &w)
	}
	if w.Function == nil {
		return &Spec{}
	}
	return w.Function
}

// Put writes sp as r's spec.function, keeping the rest of the spec.
func Put(r *domain.Resource, sp *Spec) error {
	m := map[string]json.RawMessage{}
	if len(r.Spec) > 0 {
		if err := json.Unmarshal(r.Spec, &m); err != nil {
			return fmt.Errorf("the resource's spec is not a JSON object: %w", err)
		}
	}
	raw, err := json.Marshal(sp)
	if err != nil {
		return err
	}
	m["function"] = raw
	r.Spec, err = json.Marshal(m)
	return err
}

var parser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

// ParseCron parses a schedule's cron expression.
func ParseCron(expr string) (cron.Schedule, error) {
	sc, err := parser.Parse(strings.TrimSpace(expr))
	if err != nil {
		return nil, fmt.Errorf("%w: the schedule %q is not valid (%v). Use five fields (minute hour day month weekday), e.g. \"*/5 * * * *\" for every five minutes, or @hourly / @daily", store.ErrInvalid, expr, err)
	}
	return sc, nil
}

// Check validates what the core relies on; runners check the code itself
// (their Validate). maxBytes bounds the files (functions.files.max_bytes).
func (sp *Spec) Check(maxBytes int) error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{store.ErrInvalid}, a...)...)
	}
	total, seen := 0, map[string]bool{}
	for i, f := range sp.Files {
		if f.Path == "" || strings.HasPrefix(f.Path, "/") || strings.Contains(f.Path, `\`) || path.Clean(f.Path) != f.Path || strings.HasPrefix(f.Path, "../") {
			return bad("files[%d]: %q is not a clean relative path: write it like lib/util.ts (no leading /, no ..)", i, f.Path)
		}
		if seen[f.Path] {
			return bad("files[%d]: %s is there twice; keep one", i, f.Path)
		}
		if f.Digest != "" { // the function endpoints put the content in its place (core/api fillFiles)
			return bad("files[%d]: %s has a digest and no content; a digest only works when you save, stage or check a function that has the file already: send the content", i, f.Path)
		}
		seen[f.Path] = true
		switch f.Encoding {
		case "", EncodingUTF8:
			total += len(f.Content)
		case EncodingBase64:
			b, err := f.Bytes()
			if err != nil {
				return bad("files[%d]: %s says it is base64 but is not valid standard base64 (%v): send the file's bytes base64-encoded, or leave encoding empty for text", i, f.Path, err)
			}
			total += len(b)
		default:
			return bad("files[%d]: encoding %q is not utf8 or base64", i, f.Encoding)
		}
	}
	if maxBytes > 0 && total > maxBytes {
		return bad("the files add up to %d bytes, over the %d-byte limit (functions.files.max_bytes): move large assets to a bucket, or raise the setting", total, maxBytes)
	}
	if err := sp.checkSource(); err != nil {
		return err
	}
	if sp.Artifact != nil && len(sp.Files) > 0 {
		return bad("the function has files and a WebAssembly component: keep one of them (files, which f/wasm compiles, or artifact, a component that is ready and runs only on f/wasm)")
	}
	if len(sp.Files) > 0 && !seen[sp.Entry] {
		return bad("the entry file %q is not among the files: pick one of them as the entry", sp.Entry)
	}
	for _, f := range sp.Files {
		if f.Path == sp.Entry && f.Binary() {
			return bad("the entry file %s is binary: the entry is the code that exports the handlers (index.ts, worker.js); import the binary file from it", f.Path)
		}
	}
	for i, s := range sp.Schedules {
		if _, err := ParseCron(s.Cron); err != nil {
			return fmt.Errorf("schedules[%d]: %w", i, err)
		}
		if s.Missed != "" && s.Missed != "skip" && s.Missed != "once" {
			return bad("schedules[%d].missed: %q is not skip or once", i, s.Missed)
		}
		if _, err := location(s.Timezone, ""); err != nil {
			return fmt.Errorf("schedules[%d]: %w", i, err)
		}
	}
	queues := map[string]bool{}
	for i, c := range sp.Queues {
		if err := queue.ValidName(c.Queue); err != nil {
			return fmt.Errorf("queues[%d]: %w", i, err)
		}
		if queues[c.Queue] {
			return bad("queues[%d]: the function already consumes %s; keep one", i, c.Queue)
		}
		queues[c.Queue] = true
		if c.BatchSize < 0 || c.BatchSize > 1000 || c.VisibilityTimeout < 0 {
			return bad("queues[%d]: batchSize must be 0–1000 and visibilityTimeoutMs 0 or more", i)
		}
	}
	if t := sp.Telemetry; t != nil && t.SampleRatio != nil && (*t.SampleRatio < 0 || *t.SampleRatio > 1) {
		return bad("telemetry.sampleRatio: %g is not between 0 and 1 (1 keeps every trace, 0.1 one in ten)", *t.SampleRatio)
	}
	if sp.Limits.TimeoutMs < 0 || sp.Limits.MemoryMb < 0 || sp.Limits.Concurrency < 0 || sp.Limits.Fuel < 0 || sp.Port < 0 || sp.Port > 65535 {
		return bad("limits and port must be positive (0: the runner's default)")
	}
	return nil
}
