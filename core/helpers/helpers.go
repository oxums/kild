// Package helpers downloads the third-party binaries components run (Caddy,
// BuildKit, the Victoria stores) on first use, pinned by sha256 in a
// manifest built into Kild (docs/14-dev-release.md).
//
// Ensure returns the path of a verified binary, downloading it when needed:
// resumable (HTTP Range + If-Range into <dir>/<name>/<version>/<os>-<arch>/.part, across
// restarts), streamed through sha256, extracted (only the named files, no
// path traversal, size-capped), renamed into place atomically, and locked so
// that concurrent callers and processes download once. Every failure is an
// *Error with what happened, why, and the exact fix.
package helpers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

var (
	SetDir = config.NewString("helpers.dir", "",
		config.Desc("Helpers directory", "Where downloaded helper binaries (Caddy, BuildKit, VictoriaMetrics…) are kept. Empty: <data dir>/helpers."),
		config.GroupOf("helpers"))
	SetMirror = config.NewString("helpers.mirror", "",
		config.Desc("Download mirror", "Fetch helpers from this mirror instead of their upstream hosts, for air-gapped or rate-limited installs. "+
			"An http(s) URL or a local directory; files are looked up at <mirror>/<original host>/<original path>, "+
			"e.g. <mirror>/github.com/caddyserver/caddy/releases/download/v2.11.9/caddy_2.11.9_linux_amd64.tar.gz. Checksums are still enforced."),
		config.GroupOf("helpers"))
	SetConnectTimeout = config.NewDuration("helpers.timeout.connect", 30*time.Second,
		config.Desc("Connect timeout", "How long connecting, the TLS handshake and waiting for the response headers may each take."),
		config.UnitOf("ms"), config.Range(1_000, 600_000), config.GroupOf("helpers"))
	SetStallTimeout = config.NewDuration("helpers.timeout.stall", 60*time.Second,
		config.Desc("Stall timeout", "Abort (and resume on the next attempt) when no bytes arrive for this long."),
		config.UnitOf("ms"), config.Range(1_000, 3_600_000), config.GroupOf("helpers"))
	SetRetries = config.NewInt("helpers.retries", 5,
		config.Desc("Retries", "How many times a failed download is retried (resuming where it stopped) before giving up."),
		config.Range(0, 50), config.GroupOf("helpers"))
	SetBackoff = config.NewDuration("helpers.backoff.initial", time.Second,
		config.Desc("Retry backoff", "Wait before the first retry; it doubles each time, with jitter."),
		config.UnitOf("ms"), config.Range(1, 600_000), config.GroupOf("helpers"), config.IsAdvanced())
	SetBackoffMax = config.NewDuration("helpers.backoff.max", 30*time.Second,
		config.Desc("Retry backoff cap", "The longest wait between retries."),
		config.UnitOf("ms"), config.Range(1, 3_600_000), config.GroupOf("helpers"), config.IsAdvanced())
	SetRetryAfterMax = config.NewDuration("helpers.retry_after.max", 2*time.Minute,
		config.Desc("Longest rate-limit wait", "When a server rate limits (HTTP 429) and asks to wait up to this long, wait and retry; longer, fail and say when to retry."),
		config.UnitOf("ms"), config.Range(0, 3_600_000), config.GroupOf("helpers"), config.IsAdvanced())
	SetHeadroom = config.NewInt("helpers.disk.headroom", 64<<20,
		config.Desc("Disk headroom", "Free space to leave on the disk after a download and its extraction."),
		config.UnitOf("bytes"), config.Range(0, 1<<40), config.GroupOf("helpers"), config.IsAdvanced())
	SetMaxExtract = config.NewInt("helpers.extract.max_bytes", 1<<30,
		config.Desc("Largest extracted file", "Refuse archive entries (and raw downloads without a pinned size) bigger than this: a guard against decompression bombs."),
		config.UnitOf("bytes"), config.Range(1<<20, 1<<40), config.GroupOf("helpers"), config.IsAdvanced())
	SetLockWait = config.NewDuration("helpers.lock.wait", 30*time.Minute,
		config.Desc("Lock wait", "How long to wait for another Kild process that is downloading the same helper."),
		config.UnitOf("ms"), config.Range(1_000, 24*3_600_000), config.GroupOf("helpers"), config.IsAdvanced())
	SetLockPoll = config.NewDuration("helpers.lock.poll", 250*time.Millisecond,
		config.Desc("Lock poll interval", "How often to check whether another process released the download lock."),
		config.UnitOf("ms"), config.Range(10, 10_000), config.GroupOf("helpers"), config.IsAdvanced())
)

// Phase is a step of Ensure, reported to progress callbacks.
type Phase string

const (
	PhaseCached   Phase = "cached"   // already present and verified
	PhaseWaiting  Phase = "waiting"  // another process is downloading it
	PhaseDownload Phase = "download" // Done/Total bytes
	PhaseRetry    Phase = "retry"    // Attempt, Wait, Err
	PhaseVerify   Phase = "verify"
	PhaseExtract  Phase = "extract"
	PhaseDone     Phase = "done" // Path
)

// Progress is one progress report. Download reports come at most once per
// chunk read; UIs throttle their own redraws.
type Progress struct {
	Helper  string        `json:"helper"`
	Version string        `json:"version"`
	Phase   Phase         `json:"phase"`
	Done    int64         `json:"done,omitempty"`
	Total   int64         `json:"total,omitempty"`   // 0: unknown
	Resumed int64         `json:"resumed,omitempty"` // bytes kept from an earlier attempt
	Attempt int           `json:"attempt,omitempty"`
	Wait    time.Duration `json:"wait,omitempty"`
	Path    string        `json:"path,omitempty"`
	Err     error         `json:"-"`
}

type progressKey struct{}

// WithProgress attaches a progress callback to ctx, for callers sharing one Manager.
func WithProgress(ctx context.Context, fn func(Progress)) context.Context {
	return context.WithValue(ctx, progressKey{}, fn)
}

// Options configure a Manager. Zero values mean the defaults.
type Options struct {
	Config   *config.Resolver // nil: defaults and KILD_* env only
	DataDir  string           // helpers live in <DataDir>/helpers unless helpers.dir is set
	Dir      string           // where helpers live, whatever helpers.dir says ("": as above)
	Manifest *Manifest        // nil: the embedded one
	OS, Arch string           // nil: this host (runtime.GOOS/GOARCH)
	Mirror   func() string    // instead of helpers.mirror where it answers one (nil: never)
	Progress func(Progress)
	// FreeSpace reports free bytes on the disk holding path; nil: ask the OS.
	FreeSpace func(path string) (uint64, error)
}

// Manager fetches and caches helpers. Safe for concurrent use. Settings are
// read on every call, so changes apply without a restart.
type Manager struct {
	opts     Options
	mu       sync.Mutex
	locks    map[string]*sync.Mutex
	verified map[string]fileKey // path → what it looked like when last hashed
}

type fileKey struct {
	size int64
	mod  time.Time
}

// New builds a Manager.
func New(opts Options) *Manager {
	if opts.Config == nil {
		opts.Config = config.NewResolver(nil, nil)
	}
	if opts.Manifest == nil {
		opts.Manifest = Embedded()
	}
	if opts.OS == "" {
		opts.OS = runtime.GOOS
	}
	if opts.Arch == "" {
		opts.Arch = runtime.GOARCH
	}
	if opts.FreeSpace == nil {
		opts.FreeSpace = freeSpace
	}
	return &Manager{opts: opts, locks: map[string]*sync.Mutex{}, verified: map[string]fileKey{}}
}

var (
	defMu sync.Mutex
	def   *Manager
)

// SetDefault installs the Manager the package-level Ensure uses (the server does this at start).
func SetDefault(m *Manager) {
	defMu.Lock()
	def = m
	defMu.Unlock()
}

// Default returns the installed Manager, or one on defaults and KILD_* env.
func Default() *Manager {
	defMu.Lock()
	defer defMu.Unlock()
	if def == nil {
		def = New(Options{DataDir: os.Getenv("KILD_DATA_DIR")})
	}
	return def
}

// Ensure returns the path of helper name's main binary through the default Manager.
func Ensure(ctx context.Context, name string) (string, error) { return Default().Ensure(ctx, name) }

// Platform is the os/arch this Manager downloads for.
func (m *Manager) Platform() string { return m.opts.OS + "/" + m.opts.Arch }

// Dir is the helpers directory.
func (m *Manager) Dir() string {
	if m.opts.Dir != "" {
		return m.opts.Dir
	}
	if d := SetDir.Get(m.opts.Config, config.Instance); d != "" {
		return d
	}
	if m.opts.DataDir != "" {
		return filepath.Join(m.opts.DataDir, "helpers")
	}
	if d, err := os.UserCacheDir(); err == nil {
		return filepath.Join(d, "kild", "helpers")
	}
	return filepath.Join(os.TempDir(), "kild-helpers")
}

// In is a Manager like m that keeps its helpers in dir.
func (m *Manager) In(dir string) *Manager {
	o := m.opts
	o.Dir = dir
	return New(o)
}

// With is a Manager like m for one build that a component's own settings
// name: h is taken as it is, without the helpers.<name>.* override.
func (m *Manager) With(h Helper) (*Manager, error) {
	if !reVersion.MatchString(h.Version) {
		return nil, fmt.Errorf("version %q may only hold letters, digits, '.', '_', '+' and '-' (it names a directory)", h.Version)
	}
	for _, a := range h.Platforms {
		if err := validArtifact(a); err != nil {
			return nil, err
		}
	}
	h.Overridden = true
	o := m.opts
	o.Manifest = &Manifest{Schema: 1, Helpers: []Helper{h}}
	return New(o), nil
}

// Manifest is the manifest without config overrides.
func (m *Manager) Manifest() *Manifest { return m.opts.Manifest }

// resolve finds name's helper with overrides applied, and its artifact for this platform.
func (m *Manager) resolve(name string) (Helper, Artifact, error) {
	h, ok := m.opts.Manifest.Get(name)
	if !ok {
		return h, Artifact{}, &Error{Code: CodeUnknownHelper, Helper: name,
			What: "there is no helper called " + name,
			Why:  "this Kild knows: " + strings.Join(m.opts.Manifest.Names(), ", "),
			Fix:  "kild helpers list"}
	}
	if o, ok := overrides[name]; ok && !h.Overridden {
		r, c := m.opts.Config, config.Instance
		var err error
		if h, err = applyOverride(h, m.Platform(), o.version.Get(r, c), o.url.Get(r, c), o.sha256.Get(r, c)); err != nil {
			return h, Artifact{}, err
		}
	}
	a, ok := h.Platforms[m.Platform()]
	if !ok {
		return h, a, &Error{Code: CodeUnsupported, Helper: name,
			What: name + " " + h.Version + " has no build for " + m.Platform(),
			Why:  "the pinned release only ships " + strings.Join(h.Supported(), ", "),
			Fix: "run Kild on one of those, or point helpers." + name + ".url, .version and .sha256 at a " + m.Platform() +
				" build (env KILD_HELPERS_" + envPart(name) + "_URL, _VERSION, _SHA256)"}
	}
	return h, a, nil
}

// versionDir is <dir>/<name>/<version>/<os>-<arch>: builds for several
// platforms (kild helpers fetch --os/--arch, for offline hosts) live side by side.
func (m *Manager) versionDir(h Helper) string {
	return filepath.Join(m.Dir(), h.Name, h.Version, m.opts.OS+"-"+m.opts.Arch)
}

func (m *Manager) emit(ctx context.Context, p Progress) {
	if m.opts.Progress != nil {
		m.opts.Progress(p)
	}
	if fn, ok := ctx.Value(progressKey{}).(func(Progress)); ok && fn != nil {
		fn(p)
	}
}

// Ensure returns the path of helper name's main binary, downloading and
// verifying it first when it is missing or corrupt. Its other files (buildctl
// next to buildkitd) are in the same directory.
func (m *Manager) Ensure(ctx context.Context, name string) (string, error) {
	h, a, err := m.resolve(name)
	if err != nil {
		return "", err
	}
	dir := m.versionDir(h)
	main := filepath.Join(dir, path.Base(a.Files[0]))
	ev := Progress{Helper: h.Name, Version: h.Version}

	mu := m.keyLock(dir)
	mu.Lock()
	defer mu.Unlock()
	if m.cached(a, dir, true) == nil {
		ev.Phase, ev.Path = PhaseCached, main
		m.emit(ctx, ev)
		return main, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // binaries must be readable by the services that run them
		return "", fsError(name, m.Dir(), "creating "+dir, err)
	}
	release, err := m.fileLock(ctx, h, dir)
	if err != nil {
		return "", err
	}
	defer release()
	if m.cached(a, dir, true) == nil { // another process finished it while we waited
		ev.Phase, ev.Path = PhaseCached, main
		m.emit(ctx, ev)
		return main, nil
	}
	_ = os.Remove(filepath.Join(dir, stampName)) // stale or corrupt: not complete until install rewrites it
	part, err := m.download(ctx, h, a, dir)
	if err != nil {
		return "", err
	}
	ev.Phase = PhaseExtract
	m.emit(ctx, ev)
	if err := m.install(h, a, dir, part); err != nil {
		return "", err
	}
	_ = os.Remove(part) // raw installs renamed it already; a leftover only costs disk
	_ = os.Remove(part + ".json")
	ev.Phase, ev.Path = PhaseDone, main
	m.emit(ctx, ev)
	return main, nil
}

func (m *Manager) keyLock(key string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.locks[key]
	if !ok {
		l = &sync.Mutex{}
		m.locks[key] = l
	}
	return l
}

// fileLock holds <dir>/.lock so other processes wait for this download.
func (m *Manager) fileLock(ctx context.Context, h Helper, dir string) (func(), error) {
	p := filepath.Join(dir, ".lock")
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE, 0o644) //nolint:gosec // path is built from validated manifest fields
	if err != nil {
		return nil, fsError(h.Name, m.Dir(), "creating "+p, err)
	}
	wait := SetLockWait.Get(m.opts.Config, config.Instance)
	poll := SetLockPoll.Get(m.opts.Config, config.Instance)
	deadline := time.Now().Add(wait)
	told := false
	for {
		ok, err := TryLock(f)
		if err != nil {
			_ = f.Close()
			return nil, fsError(h.Name, m.Dir(), "locking "+p, err)
		}
		if ok {
			return func() { _ = Unlock(f); _ = f.Close() }, nil
		}
		if !told {
			told = true
			m.emit(ctx, Progress{Helper: h.Name, Version: h.Version, Phase: PhaseWaiting})
		}
		if time.Now().After(deadline) {
			_ = f.Close()
			return nil, &Error{Code: CodeLockTimeout, Helper: h.Name,
				What: "gave up waiting for another Kild process downloading " + h.Name,
				Why:  "it still held " + p + " after " + wait.String() + " (a very slow download, or a process stuck)",
				Fix:  "find it with: lsof " + p + " (or fuser " + p + "), stop it if stuck, then retry; or raise helpers.lock.wait"}
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(poll):
		}
	}
}

// ---- the installed state ----

const stampName = ".kild-helper.json"

// stamp is written last, atomically: its presence means the install is complete.
type stamp struct {
	Name      string      `json:"name"`
	Version   string      `json:"version"`
	SHA256    string      `json:"sha256"` // of the download
	URL       string      `json:"url"`
	Files     []stampFile `json:"files"`
	FetchedAt time.Time   `json:"fetched_at"`
}

type stampFile struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

func readStamp(dir string) (stamp, error) {
	var s stamp
	b, err := os.ReadFile(filepath.Join(dir, stampName)) //nolint:gosec // our own directory
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(b, &s)
}

// cached checks the install in dir against a; nil means usable. deep re-hashes
// files not hashed by this process yet (or changed since).
func (m *Manager) cached(a Artifact, dir string, deep bool) error {
	s, err := readStamp(dir)
	if err != nil {
		return err
	}
	if s.SHA256 != a.SHA256 {
		return errors.New("installed from a different download (" + s.SHA256 + ")")
	}
	for _, want := range a.Files {
		var sf *stampFile
		for i := range s.Files {
			if s.Files[i].Name == path.Base(want) {
				sf = &s.Files[i]
			}
		}
		if sf == nil {
			return errors.New(path.Base(want) + " is not in the install record")
		}
		p := filepath.Join(dir, sf.Name)
		fi, err := os.Stat(p)
		if err != nil {
			return err
		}
		if fi.Size() != sf.Size {
			return errors.New(sf.Name + " changed size")
		}
		if !deep {
			continue
		}
		k := fileKey{fi.Size(), fi.ModTime()}
		m.mu.Lock()
		seen, ok := m.verified[p]
		m.mu.Unlock()
		if ok && seen == k {
			continue
		}
		sum, _, err := hashFile(p)
		if err != nil {
			return err
		}
		if sum != sf.SHA256 {
			return errors.New(sf.Name + " does not match its recorded sha256 (corrupted or modified)")
		}
		m.remember(p, fi)
	}
	return nil
}

func (m *Manager) remember(p string, fi fs.FileInfo) {
	m.mu.Lock()
	m.verified[p] = fileKey{fi.Size(), fi.ModTime()}
	m.mu.Unlock()
}

func hashFile(p string) (string, int64, error) {
	f, err := os.Open(p) //nolint:gosec // our own directory
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), n, err
}

// Status is what List and Verify report about one helper.
type Status struct {
	Name        string   `json:"name"`
	Version     string   `json:"version"`
	Description string   `json:"description"`
	Platform    string   `json:"platform"`
	Supported   bool     `json:"supported"`
	Platforms   []string `json:"platforms"`
	Overridden  bool     `json:"overridden,omitempty"`
	Cached      bool     `json:"cached"`
	Size        int64    `json:"size"`              // installed bytes, or the download size when not cached
	Partial     int64    `json:"partial,omitempty"` // bytes of an unfinished download
	Path        string   `json:"path"`              // the main binary (where it will be when not cached)
	Problem     string   `json:"problem,omitempty"`
}

// List reports every helper (cheap: sizes only, no hashing).
func (m *Manager) List() []Status {
	out := make([]Status, 0, len(m.opts.Manifest.Helpers))
	for _, name := range m.opts.Manifest.Names() {
		out = append(out, m.status(name, false))
	}
	return out
}

// Status reports one helper (cheap: sizes only, no hashing).
func (m *Manager) Status(name string) Status { return m.status(name, false) }

// Supports reports whether helper name has a build for this platform, pinned
// or named by the settings. A mistake in those settings is for Ensure to tell.
func (m *Manager) Supports(name string) bool {
	_, _, err := m.resolve(name)
	var he *Error
	return err == nil || errors.As(err, &he) && he.Code == CodeBadOverride
}

// Verify re-hashes helper name's installed files. A helper that is not
// downloaded is not an error (Cached is false); a corrupt one is.
func (m *Manager) Verify(name string) (Status, error) {
	h, a, err := m.resolve(name)
	if err != nil {
		return m.status(name, false), err
	}
	dir := m.versionDir(h)
	if _, err := os.Stat(filepath.Join(dir, stampName)); errors.Is(err, fs.ErrNotExist) {
		return m.status(name, false), nil
	}
	m.mu.Lock()
	for _, f := range a.Files { // force a fresh hash
		delete(m.verified, filepath.Join(dir, path.Base(f)))
	}
	m.mu.Unlock()
	if err := m.cached(a, dir, true); err != nil {
		st := m.status(name, false)
		return st, &Error{Code: CodeCorruptCache, Helper: name, Err: err,
			What: name + " " + h.Version + " in " + dir + " failed verification",
			Why:  err.Error() + ": disk corruption, an interrupted copy, or someone replaced the file",
			Fix:  "kild helpers fetch " + name + " (downloads it again)"}
	}
	return m.status(name, false), nil
}

func (m *Manager) status(name string, deep bool) Status {
	st := Status{Name: name, Platform: m.Platform()}
	h, a, err := m.resolve(name)
	st.Version, st.Description, st.Overridden, st.Platforms = h.Version, h.Description, h.Overridden, h.Supported()
	if err != nil {
		st.Problem = err.Error()
		return st
	}
	st.Supported = true
	dir := m.versionDir(h)
	st.Path = filepath.Join(dir, path.Base(a.Files[0]))
	st.Size = a.Size
	if m.cached(a, dir, deep) == nil {
		st.Cached = true
		st.Size = 0
		for _, f := range a.Files {
			if fi, err := os.Stat(filepath.Join(dir, path.Base(f))); err == nil {
				st.Size += fi.Size()
			}
		}
	} else if fi, err := os.Stat(filepath.Join(dir, ".part")); err == nil {
		st.Partial = fi.Size()
	}
	return st
}

// Pruned is a directory Prune removed (or would remove).
type Pruned struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// Prune removes helper versions the manifest (with overrides) no longer names,
// and directories of helpers it does not know. dryRun only lists them.
// Directories another process is downloading into, or runs a program from, are skipped. The second needs a kernel that
// keeps a running program from being written to: Linux does, except from 6.11 to 6.12.1. Windows refuses the removal itself.
func (m *Manager) Prune(dryRun bool) ([]Pruned, error) {
	keep := map[string]bool{}
	for _, pinned := range m.opts.Manifest.Helpers {
		h, _, _ := m.resolve(pinned.Name) // with a valid override, keep both versions
		keep[pinned.Name] = true
		keep[filepath.Join(pinned.Name, pinned.Version)] = true
		keep[filepath.Join(h.Name, h.Version)] = true
	}
	root := m.Dir()
	names, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fsError("", root, "reading "+root, err)
	}
	var out []Pruned
	var cands []string
	for _, n := range names {
		if !n.IsDir() {
			continue
		}
		if !keep[n.Name()] {
			cands = append(cands, n.Name())
			continue
		}
		vers, err := os.ReadDir(filepath.Join(root, n.Name()))
		if err != nil {
			return out, fsError(n.Name(), root, "reading "+n.Name(), err)
		}
		for _, v := range vers {
			if rel := filepath.Join(n.Name(), v.Name()); v.IsDir() && !keep[rel] {
				cands = append(cands, rel)
			}
		}
	}
	sort.Strings(cands)
	for _, rel := range cands {
		p := filepath.Join(root, rel)
		if m.busy(p) {
			continue
		}
		pr := Pruned{Path: p, Size: dirSize(p)}
		if !dryRun {
			if err := os.RemoveAll(p); err != nil {
				return out, fsError("", root, "removing "+p, err)
			}
		}
		out = append(out, pr)
	}
	return out, nil
}

// busy reports whether a process holds a download lock anywhere under dir.
func (m *Manager) busy(dir string) bool {
	held := false
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || held || !d.Type().IsRegular() {
			return nil
		}
		f, err := os.OpenFile(p, os.O_RDWR, 0) //nolint:gosec // our own directory
		if err != nil {
			held = errors.Is(err, syscall.ETXTBSY) // Linux: a program that runs. A component's settings may name a version nobody pins any more
			return nil
		}
		defer func() { _ = f.Close() }()
		if d.Name() != ".lock" {
			return nil
		}
		ok, err := TryLock(f)
		if ok {
			_ = Unlock(f)
		}
		held = err == nil && !ok
		return nil
	})
	return held
}

func dirSize(root string) int64 {
	var n int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}
