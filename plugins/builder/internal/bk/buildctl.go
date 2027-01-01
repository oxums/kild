package bk

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/layers"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

// Solve is one buildctl build.
type Solve struct {
	Frontend  []string // --frontend … --local … --opt … for the builder's frontend
	ImageRef  string   // where to push
	Insecure  bool     // plain-HTTP registry
	Platforms []string
	Emulates  string // the processor its steps are emulated for, "" when they are not
	Syntax    string // the frontend the Dockerfile names itself, "" for none
	// EmulatorHang is how long a step may be silent after its emulator crashed.
	EmulatorHang time.Duration
	BuildArgs    map[string]string
	Secrets      []*builderv1.SecretMount
	Cache        *buildcachev1.CacheDescriptors
	Logins       []*builderv1.RegistryLogin // for the base images
	Dir          string                     // scratch directory for the metadata file
	LoginDir     string                     // where the logins are written, "" for Dir
	// StatusLines logs BuildKit's finished transfers (pulls, pushes, context).
	StatusLines bool
}

// maxProgress is how much a BuildKit in a microVM may report. All of it goes
// through this process, and that BuildKit is not trusted.
const maxProgress = 128 << 20

// MountNamespace is what the names of a build's cache mounts begin with, ""
// when nobody said whose build it is. BuildKit finds such a folder by its name
// alone, so without it every project could read and change those of the others.
// A build with a key of its own has folders of its own (D481).
func MountNamespace(c *buildcachev1.CacheDescriptors) string {
	name := c.GetMountNamespace()
	if k := c.GetOwnKey(); k != "" {
		name += "\x00" + k
	}
	if name == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:8])
}

// ownHost carries a build's own key into the key of every RUN step (D481): the
// Dockerfile frontend puts the name of an extra host there, and not its address.
// The steps see it in /etc/hosts, which is in no layer. Nothing can have a name
// under .invalid (RFC 6761).
func ownHost(key string) string { return "kild-cache-" + key + ".invalid=127.0.0.1" }

var dockersSyntax = regexp.MustCompile(`^(\S+/)?docker/dockerfile(-upstream)?([:@]\S*)?$`)

// knowsKey is false for a frontend that may not put ownHost into its steps.
func knowsKey(syntax string) bool { return syntax == "" || dockersSyntax.MatchString(syntax) }

// SolveResult is what buildctl reported.
type SolveResult struct {
	Digest string // the pushed image's manifest digest
}

// Run runs buildctl and streams its progress as step events.
func Run(ctx context.Context, t Tools, s Solve, emit func(*builderv1.BuildResponse)) (*SolveResult, error) {
	meta := filepath.Join(s.Dir, "metadata.json")
	args := []string{"--addr", t.Addr, "build", "--progress", "rawjson", "--metadata-file", meta}
	output := "type=image,name=" + s.ImageRef + ",push=true"
	if s.Insecure {
		output += ",registry.insecure=true"
	}
	args = append(args, "--output", output)
	if len(s.Platforms) > 0 {
		args = append(args, "--opt", "platform="+strings.Join(s.Platforms, ","))
	}
	keys := make([]string, 0, len(s.BuildArgs))
	for k := range s.BuildArgs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "--opt", "build-arg:"+k+"="+s.BuildArgs[k])
	}
	// After the service's own arguments: of two with one name BuildKit takes the last.
	args = append(args, s.Frontend...)
	if ns := MountNamespace(s.Cache); ns != "" {
		args = append(args, "--opt", "build-arg:BUILDKIT_CACHE_MOUNT_NS="+ns)
	}
	if k := s.Cache.GetOwnKey(); k != "" && slices.Contains(s.Frontend, "dockerfile.v0") {
		args = append(args, "--opt", "add-hosts="+ownHost(k))
	}
	env := os.Environ()
	for i, sec := range s.Secrets {
		v := fmt.Sprintf("KILD_BUILD_SECRET_%d", i)
		args = append(args, "--secret", "id="+sec.GetId()+",env="+v)
		env = append(env, v+"="+sec.GetValue())
	}
	cache, cacheEnv, done, err := cacheSecrets(ctx, t, s, func(m string) {
		emit(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_Log{Log: &builderv1.BuildLog{Text: m, Stream: "stderr"}}})
	})
	if err != nil {
		return nil, err
	}
	defer done()
	env = append(env, cacheEnv...)
	switch c := cache; {
	case c.GetDisabled() && c.OwnKey == "":
		args = append(args, "--no-cache")
	case c != nil:
		if c.Fresh && !knowsKey(s.Syntax) {
			args = append(args, "--no-cache")
			emit(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_Log{Log: &builderv1.BuildLog{Stream: "stdout", Text: "The Dockerfile names a frontend of its own (" + s.Syntax +
				"), which may not keep this service's cache apart. So every step runs now, and other services with the same steps take over the new result"}}})
		}
		for _, im := range c.Imports {
			if a := cacheAttrs(im, "src"); a != "" {
				args = append(args, "--import-cache", a)
			}
		}
		for _, ex := range c.Exports {
			if a := cacheAttrs(ex, "dest"); a != "" {
				args = append(args, "--export-cache", a)
			}
		}
	}
	run, stop := context.WithCancel(ctx)
	defer stop()
	cmd := exec.CommandContext(run, t.Buildctl, args...) //nolint:gosec // pinned binary; arguments built here
	cmd.Env = env
	group(cmd)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	var plain strings.Builder
	cmd.Stdout = &plain
	logFrom := fileSize(t.Log)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start buildctl: %w", err)
	}
	p := newProgress(emit)
	p.statusLines, p.emulates, p.hang, p.stop = s.StatusLines, s.Emulates, s.EmulatorHang, stop
	out := &io.LimitedReader{R: stderr, N: math.MaxInt64}
	if t.Isolated {
		out.N = maxProgress
	}
	p.read(out, &plain)
	_, _ = io.Copy(io.Discard, out) // what follows a line that was too long: buildctl waits until it is read
	flood := out.N <= 0
	if flood {
		stop()
	}
	werr := cmd.Wait()
	p.finishOpen()
	if flood {
		return nil, connect.NewError(connect.CodeAborted, fmt.Errorf("the build's BuildKit reported more than %s of progress, so the build was stopped to keep Kild's memory free. BuildKit cuts the output of every step at 2 MB, so something in the build changes BuildKit itself: look at what its steps run", size(maxProgress)))
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if p.foreignBase != "" {
		return nil, connect.NewError(connect.CodeAborted, errors.New(p.foreignBase))
	}
	if werr != nil && p.hung.Load() {
		return nil, connect.NewError(connect.CodeAborted, fmt.Errorf("%s. The step did not end after that and said nothing for %s (emulatorHangSeconds), so the build was stopped", emulatorCrash(s.Emulates, ""), s.EmulatorHang))
	}
	if werr != nil {
		msg := strings.TrimSpace(lastLine(plain.String()))
		if p.failed != "" {
			msg = p.failed
		}
		// buildctl only says "exit code: 1" when a container BuildKit runs (the frontend, a RUN) fails
		// to start; the reason is in the daemon's log. Show it in the build log and the error.
		if why := daemonErrors(t.Log, logFrom); len(why) > 0 {
			for _, l := range why {
				p.log("buildkitd", "buildkitd: "+l, "stderr")
			}
			msg += " (buildkitd: " + why[len(why)-1] + ")"
		}
		for _, l := range strings.Split(strings.TrimSpace(plain.String()), "\n") {
			if l = strings.TrimSpace(l); l != "" {
				p.log("buildctl", l, "stderr")
			}
		}
		if !t.Isolated || !strings.Contains(msg, "no space left") { // that disk is the microVM's: the core says how to raise it
			msg = hint(msg)
		}
		if why := missingBase(msg, plain.String(), s.Platforms); why != "" {
			msg = why + " (" + msg + ")"
		}
		if p.cause != "" {
			msg += ". " + p.cause
		}
		return nil, connect.NewError(connect.CodeAborted, errors.New(msg))
	}
	b, err := os.ReadFile(meta)
	if err != nil {
		return nil, fmt.Errorf("buildctl finished but its metadata file is unreadable: %w", err)
	}
	dig, err := pushedDigest(b)
	if err != nil {
		return nil, err
	}
	return &SolveResult{Digest: dig}, nil
}

// pushedDigest reads the image's digest from buildctl's metadata file. A
// BuildKit in a microVM is not trusted, and the digest becomes part of URLs and
// image references, so anything else is refused.
func pushedDigest(b []byte) (string, error) {
	var md map[string]any
	if err := json.Unmarshal(b, &md); err != nil {
		return "", fmt.Errorf("buildctl finished but its metadata file is unreadable: %w", err)
	}
	dig, _ := md["containerimage.digest"].(string)
	if dig == "" {
		return "", errors.New("buildctl finished but reported no image digest; was the image pushed?")
	}
	if !digestRe.MatchString(dig) {
		return "", fmt.Errorf("BuildKit reported %.80q as the image's digest, which is not one, so the image is not used. Deploy again; if it stays, look for a build step that changes BuildKit itself", dig)
	}
	return dig, nil
}

// cacheAttrs renders a cache ref for buildctl. A local import whose directory
// holds no cache yet is skipped: BuildKit would fail the import.
func cacheAttrs(r *buildcachev1.CacheRef, dirKey string) string {
	if r.GetType() == "" {
		return ""
	}
	if r.Type == "local" && dirKey == "src" {
		if _, err := os.Stat(filepath.Join(r.Attrs["src"], "index.json")); err != nil {
			return ""
		}
	}
	parts := []string{"type=" + r.Type}
	keys := make([]string, 0, len(r.Attrs))
	for k := range r.Attrs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		parts = append(parts, k+"="+r.Attrs[k])
	}
	if r.Type == "local" && dirKey == "dest" && r.Attrs["mode"] == "" {
		parts = append(parts, "mode=max") // cache every stage, not only the final one
	}
	return strings.Join(parts, ",")
}

func fileSize(path string) int64 {
	if path == "" {
		return 0
	}
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return st.Size()
}

// daemonErrors returns the error lines the daemon logged after offset from,
// the runtime's own message ("runc run failed: ... sethostname: ...") last.
func daemonErrors(path string, from int64) []string {
	if path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return nil
	}
	b, _ := io.ReadAll(io.LimitReader(f, 1<<20))
	var wrappers, causes []string
	for _, l := range strings.Split(string(b), "\n") {
		switch l = strings.TrimSpace(l); {
		case strings.Contains(l, "run failed") || strings.Contains(l, "container init"):
			causes = append(causes, l)
		case strings.Contains(l, "Control/Solve returned error"): // what buildctl says, with trace ids
		case strings.Contains(l, "level=error") || strings.Contains(l, "level=fatal"):
			wrappers = append(wrappers, l)
		}
	}
	out := append(wrappers, causes...) // the runtime's own message last: it goes into the error
	return out[max(0, len(out)-8):]
}

// hint adds the fix to well-known BuildKit failures.
func hint(msg string) string {
	switch {
	case strings.Contains(msg, "sethostname: operation not permitted"):
		return msg + ". The build container may not set its hostname: the kild service runs with ProtectHostname=yes, which blocks it for rootless BuildKit too. " +
			"Remove it (sudo systemctl edit kild, add [Service] ProtectHostname=no, then sudo systemctl restart kild), or rerun the installer, whose unit leaves it off"
	case strings.Contains(msg, "failed to read dockerfile") || strings.Contains(msg, "no such file or directory") && strings.Contains(msg, "Dockerfile"):
		return msg + ". Check the service's Dockerfile path (relative to its root directory)"
	case strings.Contains(msg, "pull access denied") || strings.Contains(msg, "not found: manifest unknown"):
		return msg + ". A base image does not exist or needs credentials: check the FROM lines"
	case strings.Contains(msg, "connection refused") && strings.Contains(msg, "push"):
		return msg + ". The registry refused the push: is the embedded registry running (registry.enabled, registry.listen)?"
	case strings.Contains(msg, "server gave HTTP response to HTTPS client"):
		return msg + ". The registry speaks plain HTTP: turn registryInsecure on"
	case strings.Contains(msg, "is not an allowed gateway source"):
		return msg + ". The first line of the Dockerfile (# syntax=) names a frontend that could go around the build's limits. Use docker/dockerfile there, or build without a limit (builder.limits.cpu, builder.limits.memory)"
	case strings.Contains(msg, "no space left"):
		return msg + ". The build host's disk is full: prune build caches or set workDir to a larger disk"
	case strings.Contains(msg, "context canceled"):
		return msg
	}
	return msg
}

var (
	missingBaseRe = regexp.MustCompile(`metadata for (\S+): (?:.*: )?no match for platform`)
	sourceLineRe  = regexp.MustCompile(`(?m)^ *(\d+) \| >>> (.+)$`) // how buildctl prints the failing instruction
)

// missingBase explains a FROM whose image has no build for the platform, with
// the Dockerfile's line when buildctl printed it; "" for any other failure.
func missingBase(msg, out string, platforms []string) string {
	m := missingBaseRe.FindStringSubmatch(msg)
	if m == nil {
		return ""
	}
	arch := runtime.GOARCH
	if len(platforms) > 0 {
		_, arch, _ = strings.Cut(platforms[0], "/")
	}
	where := "A base image of the build"
	if l := sourceLineRe.FindStringSubmatch(out); l != nil {
		where = "Dockerfile line " + l[1] + ", " + strings.TrimSpace(l[2])
	}
	image := strings.TrimPrefix(strings.TrimPrefix(m[1], "docker.io/"), "library/")
	return fmt.Sprintf("%s: %s has no %s build. Start FROM an image that has one, or set the service's architecture to one that this image has", where, image, arch)
}

// causeOf recognises output lines whose cause the final BuildKit error hides
// ("process ... did not complete successfully").
func causeOf(line string) string {
	switch {
	case strings.HasPrefix(line, "runc run failed: "): // the step never started
		return line
	case strings.Contains(line, "feature `edition2024` is required"):
		return "A dependency needs Rust 1.85 or newer (edition 2024), and the build used an older Rust: Railpack picks the oldest Rust for Cargo.toml's edition when nothing pins a version. " +
			"Set the service variable RAILPACK_RUST_VERSION (e.g. 1.90), or add rust-version = \"1.90\" under [package] in Cargo.toml, and deploy again"
	}
	return ""
}

// ---- rawjson progress → step events ----

// The JSON form of BuildKit's client.SolveStatus (field names match case-insensitively).
type solveStatus struct {
	Vertexes []struct {
		Digest    string
		Name      string
		Started   *time.Time
		Completed *time.Time
		Cached    bool
		Error     string
	}
	Statuses []struct {
		ID        string
		Vertex    string
		Name      string
		Total     int64
		Current   int64
		Completed *time.Time
	}
	Logs []struct {
		Vertex string
		Stream int
		Data   []byte
	}
	Warnings []struct {
		Vertex string
		Short  []byte
	}
}

type vertex struct {
	started, finished bool
	start             time.Time
	partial           string              // log text without its newline yet
	layers            map[string][2]int64 // the image layers it downloads: bytes so far, and of how many
	told              time.Time           // when its progress was last sent
	there             bool                // a base image reported as already there
	crashed           bool                // the emulator said that a program of it crashed
	silent            *time.Timer         // since then, until its next word
}

// progressEvery is how often a step's downloads are reported at most.
const progressEvery = 250 * time.Millisecond

type progress struct {
	emit        func(*builderv1.BuildResponse)
	vs          map[string]*vertex
	order       []string
	failed      string
	statuses    map[string]bool
	statusLines bool
	cause       string // the fix for a well-known failure spotted in the build's output
	emulates    string // Solve.Emulates
	foreignBase string // why a base image cannot be used, which stop ended the build for
	hang        time.Duration
	hung        atomic.Bool // a step never ended after a crash, which stop ended the build for
	stop        func()
}

func newProgress(emit func(*builderv1.BuildResponse)) *progress {
	return &progress{emit: emit, vs: map[string]*vertex{}, statuses: map[string]bool{}}
}

func stepID(digest string) string {
	digest = strings.TrimPrefix(digest, "sha256:")
	if len(digest) > 12 {
		return digest[:12]
	}
	return digest
}

// read consumes buildctl's stderr; lines that are not progress JSON go to plain.
func (p *progress) read(r io.Reader, plain *strings.Builder) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		line := sc.Bytes()
		var s solveStatus
		if len(line) == 0 || line[0] != '{' || json.Unmarshal(line, &s) != nil {
			plain.Write(line)
			plain.WriteByte('\n')
			continue
		}
		p.apply(&s)
	}
}

func (p *progress) vertex(d string) *vertex {
	v := p.vs[d]
	if v == nil {
		v = &vertex{}
		p.vs[d] = v
		p.order = append(p.order, d)
	}
	return v
}

func (p *progress) start(d, name string, at time.Time) {
	v := p.vertex(d)
	if v.started {
		return
	}
	v.started, v.start = true, at
	p.emit(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_StepStarted{StepStarted: &builderv1.StepStarted{StepId: stepID(d), Name: name}}})
}

func (p *progress) log(d, text, stream string) {
	if p.cause == "" {
		p.cause = causeOf(text)
	}
	if v := p.vs[d]; v != nil && p.emulates != "" {
		p.watch(v, strings.Contains(text, qemuCrash))
	}
	p.emit(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_Log{Log: &builderv1.BuildLog{StepId: stepID(d), Text: text, Stream: stream}}})
}

// watch ends a build whose step hangs after a crash. QEMU ends itself with the
// signal that its program got and waits for that. The first process of a
// container, which a RUN's only program is, gets no such signal from itself
// (pid_namespaces(7)), so it waits for ever, and says nothing more. A step that
// says something or ends got over the crash of one of its programs.
func (p *progress) watch(v *vertex, crash bool) {
	if v.silent != nil {
		v.silent.Stop()
	}
	if crash && !v.finished && p.hang > 0 {
		v.silent = time.AfterFunc(p.hang, func() { p.hung.Store(true); p.stop() })
	}
}

func (p *progress) apply(s *solveStatus) {
	for _, l := range s.Logs { // first: the end of its step can be in the same message
		if v := p.vertex(l.Vertex); p.emulates != "" && strings.Contains(v.partial+string(l.Data), qemuCrash) {
			v.crashed = true
		}
	}
	for _, vx := range s.Vertexes {
		if vx.Started != nil || vx.Cached {
			at := time.Now()
			if vx.Started != nil {
				at = *vx.Started
			}
			p.start(vx.Digest, vx.Name, at)
		}
		if vx.Error != "" && !p.vertex(vx.Digest).started {
			p.start(vx.Digest, vx.Name, time.Now()) // failed before it started: still the failing step
		}
		v := p.vertex(vx.Digest)
		if (vx.Completed != nil || vx.Error != "") && !v.finished && v.started {
			v.finished = true
			p.watch(v, false)
			p.flush(vx.Digest, v)
			end := time.Now()
			if vx.Completed != nil {
				end = *vx.Completed
			}
			if vx.Cached {
				p.log(vx.Digest, "CACHED", "stdout")
			}
			// BuildKit never says CACHED of a step without inputs: it looks the image up again
			// each time. Whether anything of it had to be downloaded is what people mean.
			v.there = !vx.Cached && vx.Error == "" && len(v.layers) == 0 && strings.HasPrefix(layers.Parse(vx.Name).Command, "FROM ")
			fin := &builderv1.StepFinished{StepId: stepID(vx.Digest), Cached: vx.Cached || v.there, DurationMs: max(0, end.Sub(v.start).Milliseconds()), Error: vx.Error}
			if vx.Error != "" && p.failed == "" && !strings.Contains(vx.Error, "context canceled") {
				p.failed = vx.Name + ": " + vx.Error
				if v.crashed {
					p.cause = emulatorCrash(p.emulates, vx.Error)
				}
			}
			p.emit(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_StepFinished{StepFinished: fin}})
		}
	}
	for _, l := range s.Logs {
		v := p.vertex(l.Vertex)
		stream := "stdout"
		if l.Stream == 2 {
			stream = "stderr"
		}
		text := v.partial + string(l.Data)
		lines := strings.Split(text, "\n")
		v.partial = lines[len(lines)-1]
		for _, ln := range lines[:len(lines)-1] {
			p.log(l.Vertex, strings.TrimRight(ln, "\r"), stream)
		}
	}
	moved := map[string]bool{}
	for _, st := range s.Statuses {
		if v := p.vertex(st.Vertex); st.Total > 0 && strings.HasPrefix(st.ID, "sha256:") { // a layer; "extracting sha256:..." and others are no downloads
			if v.layers == nil {
				v.layers = map[string][2]int64{}
			}
			v.layers[st.ID], moved[st.Vertex] = [2]int64{min(st.Current, st.Total), st.Total}, true
		}
	}
	for d := range moved {
		p.download(d)
	}
	for _, vx := range s.Vertexes { // the image was not there after all: BuildKit runs the step a second time
		if v := p.vs[vx.Digest]; v.there && len(v.layers) > 0 && vx.Completed != nil {
			v.there = false
			at := v.start
			if vx.Started != nil {
				at = *vx.Started
			}
			p.emit(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_StepFinished{StepFinished: &builderv1.StepFinished{
				StepId: stepID(vx.Digest), DurationMs: max(0, vx.Completed.Sub(at).Milliseconds()), Error: vx.Error}}})
		}
	}
	for _, st := range s.Statuses {
		if !p.statusLines || st.Completed == nil || p.statuses[st.Vertex+st.ID] {
			continue
		}
		p.statuses[st.Vertex+st.ID] = true
		line := st.ID
		if st.Total > 0 {
			line += fmt.Sprintf(" %s done", size(st.Total))
		} else {
			line += " done"
		}
		p.log(st.Vertex, line, "stdout")
	}
	for _, w := range s.Warnings {
		p.log(w.Vertex, "WARNING: "+string(w.Short), "stderr")
		if why := foreignBase(string(w.Short)); why != "" && p.emulates != "" && p.foreignBase == "" { // before anything runs
			p.foreignBase = why
			p.stop()
		}
	}
}

// download reports how much of a step's image layers is here.
func (p *progress) download(d string) {
	v := p.vs[d]
	out := &builderv1.StepProgress{StepId: stepID(d)}
	for _, l := range v.layers {
		out.CurrentBytes, out.TotalBytes = out.CurrentBytes+l[0], out.TotalBytes+l[1]
	}
	if !v.started || v.finished || time.Since(v.told) < progressEvery && out.CurrentBytes < out.TotalBytes {
		return
	}
	v.told = time.Now()
	p.emit(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_Progress{Progress: out}})
}

func (p *progress) flush(d string, v *vertex) {
	if v.partial != "" {
		p.log(d, v.partial, "stdout")
		v.partial = ""
	}
}

// finishOpen closes steps BuildKit never reported as finished (a cancel or a crash),
// so every StepStarted has its StepFinished.
func (p *progress) finishOpen() {
	for _, d := range p.order {
		v := p.vs[d]
		if v.started && !v.finished {
			v.finished = true
			p.watch(v, false)
			p.flush(d, v)
			p.emit(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_StepFinished{StepFinished: &builderv1.StepFinished{
				StepId: stepID(d), DurationMs: time.Since(v.start).Milliseconds(), Error: "interrupted"}}})
		}
	}
}

func size(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2fGB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1fMB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1fkB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%dB", n)
}
