package wasm

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/plugins/function/internal/manifest"
)

const (
	// restartMax is the longest wait between two starts of a process that keeps
	// stopping; the first wait is restartMin, and each is twice the one before.
	restartMin = 250 * time.Millisecond
	restartMax = 30 * time.Second
	// settled is how long a process must live after it has its functions, or
	// one of them is suspected.
	settled = 30 * time.Second
	// closeWait is the most a shutdown waits for running calls: the host gives
	// a component component.stop.timeout (5 s).
	closeWait = 4 * time.Second
)

// fn is a deployed function.
type fn struct {
	m    *functionv1.Manifest
	at   time.Time
	logs *ring
	// bad is the code (codeOf) that stopped the process while it was loaded. It
	// is not loaded again, so that one component cannot keep the others down.
	bad string
}

// Runner keeps one f-wasm process running with every deployed function.
//
// One goroutine (loop) starts and replaces processes. What functions there
// should be is in fns; what a process has is in proc.loaded; load makes them
// equal, whether the process is new, restarted, or the settings changed.
type Runner struct {
	dir  string // the instance's state: functions/, and the process's own directory
	log  *slog.Logger
	arts *artifacts

	ctx      context.Context
	cancel   context.CancelFunc
	kick     chan struct{}
	changes  chan change
	finished chan struct{}

	mu       sync.Mutex
	news     chan struct{} // closed when anything below changes
	cfg      *Config
	fns      map[string]*fn
	cur      *proc // takes the calls
	next     *proc // is being loaded to replace cur
	procs    map[*proc]struct{}
	startErr error // why there is no process
	attempts int   // failed starts
	locks    map[string]*lock
	// The way to Kild's data API (dataapi.go), never saved.
	door   door
	access map[string]access // by function id

	verMu sync.Mutex
	verOf binary
	verIs string
}

type change struct {
	ctx  context.Context
	cfg  *Config
	done chan error
}

type lock struct {
	held  chan struct{}
	users int
}

func newRunner(dir string, log *slog.Logger) *Runner {
	r := &Runner{dir: dir, log: log, kick: make(chan struct{}, 1), changes: make(chan change), finished: make(chan struct{}),
		news: make(chan struct{}), fns: map[string]*fn{}, procs: map[*proc]struct{}{}, locks: map[string]*lock{}, access: map[string]access{}}
	r.ctx, r.cancel = context.WithCancel(context.Background())
	r.cfg, _ = parse(nil) // the defaults, checked by TestSettings
	return r
}

// live is the Runner that uses a state directory: a component that runs inside
// the server and was killed leaves its own behind, and the next one ends it.
var live sync.Map

// configure applies settings. The first call opens the state and returns while
// the process starts: calls wait for it. A later one that needs another process
// returns once that is ready, or with why it is not, and then nothing changed.
func (r *Runner) configure(ctx context.Context, cfg *Config) error {
	if r.arts == nil {
		if err := r.open(cfg); err != nil {
			return err
		}
		go r.loop()
		return nil
	}
	c := change{ctx, cfg, make(chan error, 1)}
	select {
	case r.changes <- c:
		select {
		case err := <-c.done:
			return err
		case <-r.finished:
		}
	case <-ctx.Done():
		return fmt.Errorf("the runner is still loading its functions after the last change, so the new settings were not applied: save them again in a moment (%w)", ctx.Err())
	case <-r.finished:
	}
	return errors.New("the runner is shutting down: start the component and save the settings again")
}

func (r *Runner) processDir() string { return filepath.Join(r.dir, "runner") }

// gvisorDir has the bundles of the processes inside gVisor.
func (r *Runner) gvisorDir() string { return filepath.Join(r.dir, "gvisor") }

func (r *Runner) open(cfg *Config) error {
	if r.dir == "" {
		return errors.New("f/wasm needs a state directory for its functions and got none: run it through kild, which gives each component one")
	}
	abs, err := filepath.Abs(r.dir)
	if err != nil {
		return err
	}
	r.dir = abs
	if old, ok := live.Swap(abs, r); ok && old != r {
		old.(*Runner).close()
	}
	bad := func(err error) error {
		return fmt.Errorf("the runner's state directory %s cannot be used: %w. Make it writable for Kild's user, then restart this component", abs, err)
	}
	for _, d := range []string{abs, filepath.Join(abs, "functions"), r.processDir()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return bad(err)
		}
		if err := os.Chmod(d, 0o700); err != nil { //nolint:gosec // a directory needs its x bit
			return bad(err)
		}
	}
	stale, _ := filepath.Glob(filepath.Join(r.processDir(), "*.sock"))
	for _, s := range stale {
		_ = os.Remove(s)
	}
	_ = os.RemoveAll(r.gvisorDir()) // of a server that was killed
	arts, err := openArtifacts(r.processDir())
	if err != nil {
		return bad(err)
	}
	r.mu.Lock()
	r.arts, r.cfg = arts, cfg
	r.mu.Unlock()
	r.restore()
	return nil
}

func writeFile(path string, b []byte) error {
	if err := os.WriteFile(path+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// ---- the process ----

// changed wakes everybody in until. r.mu is held.
func (r *Runner) changed() {
	close(r.news)
	r.news = make(chan struct{})
}

// until waits until ok, called with r.mu held, says yes.
func (r *Runner) until(ctx context.Context, ok func() bool) error {
	for {
		r.mu.Lock()
		yes, news := ok(), r.news
		r.mu.Unlock()
		if yes {
			return nil
		}
		select {
		case <-news:
		case <-ctx.Done():
			return ctx.Err()
		case <-r.ctx.Done():
			return errors.New("the runner is shutting down: try again in a moment")
		}
	}
}

func (r *Runner) wake() {
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

func (r *Runner) settings() *Config {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cfg
}

// store is where the components are; nil before the first configure.
func (r *Runner) store() *artifacts {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.arts
}

func (r *Runner) engineOf(cfg *Config) engine {
	total := cfg.MaxMemoryTotal
	if total == 0 {
		total = max(halfMemory("/proc/meminfo"), cfg.MemoryBytes)
	}
	return engine{StateDir: r.processDir(), MaxAgeMs: cfg.SignatureMaxAgeMs, PoolSlots: cfg.PoolSlots, MemoryBytes: cfg.MemoryBytes,
		MaxMemoryTotal: total, ProjectShare: cfg.ProjectShare, TableElements: cfg.TableElements, EpochTickMs: cfg.EpochTickMs, CompileJobs: cfg.CompileJobs, CacheBytes: cfg.CacheBytes,
		LogLinesPerCall: cfg.LogLinesPerCall, LogLineBytes: cfg.LogLineBytes, OutboundConcurrency: cfg.OutboundConcurrency,
		ConnectTimeoutMs: cfg.ConnectTimeoutMs, DrainMs: cfg.DrainMs, PoolWaitMs: cfg.PoolWaitMs, ReuseIdleMs: cfg.ReuseIdleMs,
		ReuseMaxRequests: cfg.ReuseMaxRequests, ReuseMemoryPercent: cfg.ReuseMemoryPercent, Wasi03: cfg.Wasi03, Sandbox: cfg.Sandbox, Gvisor: cfg.Gvisor}
}

// stale is why p must be replaced to run with cfg ("" when it need not).
func (r *Runner) stale(p *proc, cfg *Config) string {
	switch bin, err := statBinary(cfg.Binary); {
	case p == nil:
		return "it is not running"
	case p.engine != r.engineOf(cfg):
		return "its settings changed"
	case err == nil && !p.bin.same(bin): // a binary that was removed is no reason to stop
		return "its binary changed"
	case !sameFiles(p.dns, statAll(dnsFiles)):
		return "this server's DNS files were replaced"
	}
	return ""
}

// loop starts the process, replaces it when it must be, and restarts it when
// it stops, with growing waits.
func (r *Runner) loop() {
	defer close(r.finished)
	var (
		fails     int
		careful   bool // load one function at a time
		notBefore time.Time
		started   *proc // ready, not loaded yet
		said      string
	)
	failed := func(what string, err error) {
		notBefore = time.Now().Add(min(restartMin<<min(fails, 16), restartMax))
		fails++
		if text := what + ": " + err.Error(); text != said && r.ctx.Err() == nil { // not the same line every time
			said = text
			r.log.Error(what, "err", err)
		}
	}
	for r.ctx.Err() == nil {
		cfg := r.settings()
		r.mu.Lock()
		cur := r.cur
		if cur != nil && !cur.loadedAt.IsZero() && time.Since(cur.loadedAt) > settled {
			fails, careful, said = 0, false, ""
		}
		r.mu.Unlock()

		why := ""
		if started == nil {
			if why = r.stale(cur, cfg); why != "" && !time.Now().Before(notBefore) {
				p, err := r.launch(r.ctx, cfg)
				if err != nil {
					r.mu.Lock()
					r.attempts++
					if r.cur == nil {
						r.startErr = err
					}
					r.changed()
					r.mu.Unlock()
					failed("the function runner did not start", err)
				} else if started = p; cur != nil {
					r.log.Info("replacing the function runner", "why", why)
				}
			}
		}
		p := started
		if p == nil {
			p = cur
		}
		started = nil
		if p != nil {
			r.tell(p, cfg)
			if r.load(p, careful) == nil {
				cur, why = p, r.stale(p, cfg)
			} else if r.ctx.Err() == nil {
				<-p.done
				careful = true
				failed("the function runner stopped while it loaded the functions", errors.New(p.exit))
				cur, why = r.current(), "it stopped"
			}
		}
		r.sweep()

		wait := ms(cfg.HostCheckMs)
		if why != "" {
			wait = min(wait, max(time.Until(notBefore), 0))
		}
		var ended chan struct{}
		if cur != nil {
			ended = cur.done
		}
		select {
		case <-r.ctx.Done():
		case <-time.After(wait):
		case <-r.kick:
			notBefore = time.Time{}
		case <-ended:
			if cur.loadedAt.IsZero() || time.Since(cur.loadedAt) < settled {
				careful = true
				failed("the function runner stopped", errors.New(cur.exit))
			} else {
				r.log.Error("the function runner stopped: starting it again", "err", cur.exit)
			}
		case c := <-r.changes:
			if cur = r.current(); cur == nil || cur.engine == r.engineOf(c.cfg) && c.cfg.Binary == cfg.Binary {
				notBefore = time.Time{}
			} else {
				p, err := r.launch(c.ctx, c.cfg)
				if err != nil {
					c.done <- fmt.Errorf("the runner did not start with the new settings, so it goes on with the old ones: %w", err)
					continue
				}
				started = p
			}
			r.mu.Lock()
			r.cfg = c.cfg
			r.mu.Unlock()
			c.done <- nil
		}
	}
}

func (r *Runner) current() *proc {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cur
}

// launch starts a process with cfg, inside gVisor where that is wanted. "auto"
// goes on without gVisor when it does not start in it.
func (r *Runner) launch(ctx context.Context, cfg *Config) (*proc, error) {
	runsc, err := gvisorFor(cfg.Gvisor)
	if err != nil {
		return nil, err
	}
	bctx, cancel := ctx, context.CancelFunc(func() {})
	if _, err := findBinary(cfg.Binary); err == nil { // an older f-wasm serves while the new one downloads
		bctx, cancel = context.WithTimeout(ctx, ms(cfg.StartTimeoutMs))
	}
	getBinary(bctx, cfg.Binary) // outside the time a start may take
	cancel()
	p, err := r.start(ctx, cfg, runsc)
	if err != nil && runsc != "" && ctx.Err() == nil && r.ctx.Err() == nil {
		if cfg.Gvisor == "auto" {
			r.log.Warn("the function runner did not start inside gVisor, so it runs without: set gvisor to off in the runner's settings to stop trying, or to on to insist", "err", err)
			return r.start(ctx, cfg, "")
		}
		return nil, fmt.Errorf("the function runner did not start inside gVisor (%s): %w. Try `%s do true` as Kild's user on this server; or set gvisor to auto or off in the runner's settings", runsc, err, runsc)
	}
	return p, err
}

// start starts a process. Without one that serves it takes the calls at once,
// each as soon as its function is loaded.
func (r *Runner) start(ctx context.Context, cfg *Config, runsc string) (*proc, error) {
	ctx, cancel := context.WithTimeout(ctx, ms(cfg.StartTimeoutMs))
	defer cancel()
	stop := context.AfterFunc(r.ctx, cancel)
	defer stop()
	bin, err := statBinary(cfg.Binary)
	if err != nil {
		return nil, err
	}
	rules, err := nodeRules(cfg)
	if err != nil {
		return nil, err
	}
	name := rand.Text()[:10]
	at, cleanup, err := socketIn(r.processDir(), name+".sock")
	if err != nil {
		return nil, err
	}
	p := &proc{engine: r.engineOf(cfg), bin: bin, dns: statAll(dnsFiles), log: r.log, loaded: map[string]string{}, failed: map[string]failure{}, access: map[string]access{}}
	key := make([]byte, 32)
	_, _ = rand.Read(key) // never fails (crypto/rand)
	h := hello{p.engine, hex.EncodeToString(key), at, rules}
	cmd := exec.Command(bin.path) //nolint:gosec // the configured runner binary
	if runsc != "" {
		cleanup() // no socket: it listens on loopback
		if cmd, cleanup, err = wrap(runsc, bin.path, filepath.Join(r.gvisorDir(), strings.ToLower(name)), &h); err != nil {
			cleanup()
			return nil, err
		}
		p.gvisor = true
	}
	err = spawn(ctx, p, cmd, h, cleanup, r.on, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		p.gone = true
		delete(r.procs, p)
		if r.next == p {
			r.next = nil
		}
		if r.cur == p {
			r.cur, r.next = r.next, nil
		}
		r.changed()
	})
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	if !p.gone {
		r.procs[p] = struct{}{} // first, so that it misses no later token
	}
	r.mu.Unlock()
	if r.giveAccess(p) != nil { // before anybody can give it a function
		p.kill()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if p.gone {
		return nil, fmt.Errorf("f-wasm stopped right after it was ready (%s)", p.exit)
	}
	if r.cur == nil {
		r.cur = p
	} else {
		r.next = p
	}
	r.startErr = nil
	r.changed()
	r.log.Info("the function runner is ready", "version", p.version, "address", p.endpoint.Address)
	return p, nil
}

// tell sends this server's network rules to p, changed or not, which also
// shows whether p still answers.
func (r *Runner) tell(p *proc, cfg *Config) {
	p.nodeMu.Lock()
	defer p.nodeMu.Unlock()
	rules, err := nodeRules(cfg)
	if err != nil {
		r.log.Warn("the runner keeps its old network rules", "err", err)
		return
	}
	_ = r.order(p, command{Op: "node", Node: &rules})
}

// order has p do what takes no time. A process that does not answer hangs, and
// is ended so that loop starts another.
func (r *Runner) order(p *proc, c command) error {
	limit := ms(r.settings().StartTimeoutMs)
	ctx, cancel := context.WithTimeout(r.ctx, limit)
	defer cancel()
	err := p.call(ctx, c, "")
	if errors.Is(err, context.DeadlineExceeded) {
		r.log.Error("the function runner hangs: ending it to start another", "waited", limit)
		p.kill()
		return errGone
	}
	return err
}

// load makes p run the functions r.fns says, then has it take the calls. An
// error means p stopped.
func (r *Runner) load(p *proc, careful bool) error {
	for {
		var todo, extra []string
		r.mu.Lock()
		if p.gone || r.ctx.Err() != nil {
			r.mu.Unlock()
			return errGone
		}
		for id, f := range r.fns {
			if r.wants(p, f) {
				todo = append(todo, id)
			}
		}
		if len(todo) == 0 {
			for id := range p.loaded {
				if r.fns[id] == nil { // removed while p was being loaded
					extra = append(extra, id)
					delete(p.loaded, id)
				}
			}
			if r.cur != p {
				go r.retire(r.cur)
				r.cur, r.next = p, nil
			}
			if p.loadedAt.IsZero() {
				p.loadedAt = time.Now()
			}
			r.changed()
		}
		slots := make(chan struct{}, r.cfg.CompileJobs)
		r.mu.Unlock()
		if len(todo) == 0 {
			for _, id := range extra {
				_ = r.unload(p, id)
			}
			return nil
		}
		if careful {
			slots = make(chan struct{}, 1)
		}
		var all sync.WaitGroup
		for _, id := range todo {
			slots <- struct{}{}
			all.Go(func() {
				defer func() { <-slots }()
				r.loadOne(p, id)
			})
		}
		all.Wait()
	}
}

// wants reports whether p should be given f. r.mu is held.
func (r *Runner) wants(p *proc, f *fn) bool {
	_, h := r.spec(f.m)
	return f.bad != codeOf(f.m) && p.loaded[f.m.FunctionId] != h && p.failed[f.m.FunctionId].hash != h
}

func (r *Runner) loadOne(p *proc, id string) {
	unlock, err := r.lockFn(r.ctx, id)
	if err != nil {
		return
	}
	defer unlock()
	r.mu.Lock()
	f := r.fns[id]
	if f == nil || p.gone || !r.wants(p, f) {
		r.mu.Unlock()
		return
	}
	s, h := r.spec(f.m)
	r.mu.Unlock()
	err = p.call(r.ctx, command{Op: "deploy", Function: s}, id)
	r.spoiled(p, id, f.m)

	r.mu.Lock()
	defer r.mu.Unlock()
	var why refused
	switch {
	case err == nil:
		p.loaded[id] = h
		delete(p.failed, id)
	case errors.As(err, &why):
		p.failed[id] = failure{h, string(why)}
		r.log.Warn("a function does not load", "function", id, "err", why)
	case errors.Is(err, errGone) && len(p.lost) == 1 && r.cur == nil:
		// Nothing else was being loaded, and no other process runs it.
		f.bad = codeOf(f.m)
		r.save(f)
		r.log.Error("a function stopped the runner and is not loaded again", "function", id)
	}
	r.changed()
}

// retire ends a process that was replaced, once nothing uses it.
func (r *Runner) retire(p *proc) {
	limit := ms(p.engine.DrainMs)
	r.mu.Lock()
	p.retired, p.idle = true, make(chan struct{})
	if p.calls == 0 {
		close(p.idle)
	}
	r.mu.Unlock()
	select {
	case <-p.idle:
	case <-p.done:
	case <-time.After(limit):
	}
	p.stop(limit + 5*time.Second) // it counts limit itself
}

func (r *Runner) release(p *proc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p.calls--; p.calls == 0 && p.retired {
		close(p.idle)
	}
}

func (r *Runner) close() {
	r.cancel()
	if r.store() == nil {
		return // never configured: nothing runs
	}
	<-r.finished
	live.CompareAndDelete(r.dir, r)
	r.mu.Lock()
	procs := make([]*proc, 0, len(r.procs))
	for p := range r.procs {
		procs = append(procs, p)
	}
	r.mu.Unlock()
	var all sync.WaitGroup
	for _, p := range procs {
		all.Go(func() { p.stop(min(ms(p.engine.DrainMs), closeWait)) })
	}
	all.Wait()
	_ = r.arts.root.Close()
}

// ---- functions ----

// lockFn lets one change of a function happen at a time.
func (r *Runner) lockFn(ctx context.Context, id string) (func(), error) {
	r.mu.Lock()
	l := r.locks[id]
	if l == nil {
		l = &lock{held: make(chan struct{}, 1)}
		r.locks[id] = l
	}
	l.users++
	r.mu.Unlock()
	leave := func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if l.users--; l.users == 0 {
			delete(r.locks, id)
		}
	}
	select {
	case l.held <- struct{}{}:
		return func() { <-l.held; leave() }, nil
	case <-ctx.Done():
		leave()
		return nil, ctx.Err()
	}
}

// codeOf names a function's code, whatever its variables and policy.
func codeOf(m *functionv1.Manifest) string { return m.Version + " " + m.Artifact.GetDigest() }

// spec is what the runner gets for m, and its hash: equal hashes, nothing to
// do. r.mu is held.
func (r *Runner) spec(m *functionv1.Manifest) (*spec, string) {
	env := manifest.Env(m)
	delete(env, "KILD_TELEMETRY") // for the runtimes that send telemetry themselves
	l, e := m.GetLimits(), m.GetEgress()
	s := &spec{ID: m.FunctionId, Project: m.ProjectId, Version: m.Version, Path: r.arts.path(m.Artifact.GetDigest()), Digest: m.Artifact.GetDigest(), Env: env,
		// Restored functions may be over settings that were lowered since.
		MemoryBytes:  min(cmp.Or(l.GetMemoryBytes(), r.cfg.MemoryBytes), r.cfg.MemoryBytes),
		TimeoutMs:    min(cmp.Or(l.GetTimeoutMs(), r.cfg.DefaultTimeoutMs), r.cfg.MaxTimeoutMs),
		Concurrency:  cmp.Or(l.GetConcurrency(), r.cfg.DefaultConcurrency),
		Fuel:         cmp.Or(l.GetFuel(), r.cfg.FuelDefault),
		Reuse:        l.GetReuse(),
		Precompiled:  m.Artifact.GetNative(),
		TriggerToken: m.TriggerToken,
		Egress:       egress{Allowlist: e.GetAllowlist(), Cidrs: []string{}, Domains: []string{}, Device: e.GetDevice()}}
	for _, c := range e.GetAllowCidrs() {
		if p, err := prefix(c); err == nil { // validate refused the others
			s.Egress.Cidrs = append(s.Egress.Cidrs, p.String())
		}
	}
	for _, d := range e.GetAllowDomains() {
		s.Egress.Domains = append(s.Egress.Domains, domain(d))
	}
	hosts := m.GetPermissions().GetNet()
	if len(hosts) == 0 {
		hosts = r.cfg.EgressDefault
	}
	if !slices.Contains(hosts, "*") {
		s.Egress.Net = append([]string{}, hosts...)
	}
	b, _ := json.Marshal(s) // strings and numbers; map keys are sorted
	sum := sha256.Sum256(b)
	s.Compiled = r.compiledSpec(m.Artifact.GetCompiled()) // not in the hash: it changes nothing about what runs
	return s, string(sum[:])
}

func domain(d string) string { return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(d)), ".") }

// ---- restart survival ----

type saved struct {
	Manifest     json.RawMessage `json:"manifest"`
	DeployedAtMs int64           `json:"deployedAtMs"`
	Bad          string          `json:"bad,omitempty"`
}

func (r *Runner) fileOf(id string) string {
	sum := sha256.Sum256([]byte(id)) // any id is a file name this way
	return filepath.Join(r.dir, "functions", hex.EncodeToString(sum[:16])+".json")
}

// save keeps f for the next start (0600: it holds the function's secrets).
func (r *Runner) save(f *fn) {
	m, err := protojson.Marshal(f.m)
	if err == nil {
		var b []byte
		if b, err = json.Marshal(saved{m, f.at.UnixMilli(), f.bad}); err == nil {
			err = writeFile(r.fileOf(f.m.FunctionId), b)
		}
	}
	if err != nil {
		_ = os.Remove(r.fileOf(f.m.FunctionId)) // an older version, with an older egress policy, must not come back
		r.log.Warn("could not save a function: it runs, but Kild must deploy it again after a restart. Check that the disk has room", "function", f.m.FunctionId, "err", err)
	}
}

func (r *Runner) restore() {
	files, _ := filepath.Glob(filepath.Join(r.dir, "functions", "*.json"))
	for _, p := range files {
		b, err := os.ReadFile(p) //nolint:gosec // written by save
		var s saved
		m := &functionv1.Manifest{}
		if err == nil {
			err = json.Unmarshal(b, &s)
		}
		if err == nil {
			err = protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(s.Manifest, m)
		}
		if err != nil || m.FunctionId == "" {
			r.log.Warn("a saved function cannot be read: deploy it again", "file", p, "err", err)
			continue
		}
		r.mu.Lock()
		r.fns[m.FunctionId] = &fn{m: m, at: time.UnixMilli(s.DeployedAtMs), bad: s.Bad, logs: newRing()}
		r.mu.Unlock()
	}
}

// sweep removes the components no function uses.
func (r *Runner) sweep() {
	used := map[string]bool{}
	r.mu.Lock()
	for _, f := range r.fns {
		used[f.m.Artifact.GetDigest()] = true
		used[f.m.Artifact.GetCompiled().GetDigest()] = true
	}
	r.mu.Unlock()
	r.arts.sweep(used, artifactGrace)
}

// ---- logs ----

// on takes a process's log events.
func (r *Runner) on(e event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f := r.fns[e.Function]
	if f == nil {
		return
	}
	switch e.Event {
	case "log":
		f.logs.add(&functionv1.LogLine{TimeMs: e.Time, Level: e.Level, Text: e.Text, FunctionId: e.Function, TraceId: e.Trace, SpanId: e.Span}, e.Invocation, r.cfg.LogLines)
	case "dropped":
		text := fmt.Sprintf("%d log lines of this function were lost: more was printed at once than Kild could read. Print less.", e.Lines)
		f.logs.add(&functionv1.LogLine{TimeMs: time.Now().UnixMilli(), Level: "warn", Text: text, FunctionId: e.Function}, "", r.cfg.LogLines)
	}
}
