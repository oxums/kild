package scan

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/helpers"
)

// Helper names in core/helpers' manifest.
const (
	HelperSyft  = "syft"
	HelperGrype = "grype"
)

// Exec runs Syft and Grype as child processes. Binaries come from
// core/helpers (pinned, checksummed) and are never downloaded here: the
// tools (tools.go) fetch them when an admin asks or turns scanning on.
//
// The database lives in <dir>/db/<version dir>, named by the pointer file
// <dir>/db/current. An update goes into a fresh directory, is checked with
// `grype db status`, and becomes current by an atomic rename of the pointer;
// only then is the old one removed. Grype's own swap (RemoveAll, then Rename)
// can leave no database at all when it dies in between.
type Exec struct {
	Helpers *helpers.Manager
	Config  *config.Resolver
	Dir     string // <data>/scan
	// FreeSpace reports free bytes on the disk holding a path; nil: the OS.
	FreeSpace func(string) (uint64, error)
	// Run starts a command; nil: exec. Tests replace it.
	Run func(ctx context.Context, name string, args, env []string, stdout io.Writer) error
	// Bin finds a program; nil: core/helpers' cache. Tests replace it.
	Bin func(name string) (string, error)

	update sync.Mutex // one database update at a time (the tools list and the daily job)
	mu     sync.Mutex
	built  time.Time // of the current database; zero: not read yet
	dbDir  string
}

func (x *Exec) bin(name string) (string, error) {
	if x.Bin != nil {
		return x.Bin(name)
	}
	st := x.status(name)
	if !st.Cached {
		if st.Problem != "" {
			return "", fmt.Errorf("%w: %s", ErrUnavailable, st.Problem)
		}
		return "", fmt.Errorf("%w: %s is not downloaded (kild scan tools download %s)", ErrUnavailable, name, name)
	}
	return st.Path, nil
}

func (x *Exec) status(name string) helpers.Status {
	for _, st := range x.Helpers.List() {
		if st.Name == name {
			return st
		}
	}
	return helpers.Status{Name: name, Problem: "this Kild has no " + name + " in its helper manifest"}
}

// Version names the pinned tools.
func (x *Exec) Version() string {
	var parts []string
	for _, n := range []string{HelperSyft, HelperGrype} {
		if st := x.status(n); st.Version != "" {
			parts = append(parts, n+" "+st.Version)
		}
	}
	return strings.Join(parts, ", ")
}

func (x *Exec) run(ctx context.Context, name string, args, env []string, stdout io.Writer) error {
	if x.Run != nil {
		return x.Run(ctx, name, args, env, stdout)
	}
	return runLimited(ctx, name, args, env, stdout, int64(SetMemory.Get(x.Config, config.Instance)))
}

func baseEnv(extra ...string) []string {
	env := []string{"HOME=" + os.TempDir(), "PATH=" + os.Getenv("PATH"), "SYFT_CHECK_FOR_APP_UPDATE=false", "GRYPE_CHECK_FOR_APP_UPDATE=false"}
	for _, k := range []string{"SSL_CERT_FILE", "SSL_CERT_DIR", "TMPDIR"} {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return append(env, extra...)
}

// SBOM runs `syft scan registry:<ref> --platform <p> -o syft-json=<out>`.
func (x *Exec) SBOM(ctx context.Context, img Image, out string) error {
	bin, err := x.bin(HelperSyft)
	if err != nil {
		return err
	}
	env := baseEnv("GOMEMLIMIT=" + strconv.Itoa(SetMemory.Get(x.Config, config.Instance)))
	if img.Insecure {
		env = append(env, "SYFT_REGISTRY_INSECURE_USE_HTTP=true")
	}
	if img.Username != "" {
		host, _, _ := strings.Cut(img.Ref, "/")
		if host == "docker.io" {
			host = "index.docker.io" // what Syft's library calls it, and it wants the exact name
		}
		env = append(env, "SYFT_REGISTRY_AUTH_AUTHORITY="+host, "SYFT_REGISTRY_AUTH_USERNAME="+img.Username, "SYFT_REGISTRY_AUTH_PASSWORD="+img.Password)
	}
	for _, k := range []string{"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "no_proxy"} {
		if v := os.Getenv(k); v != "" { // Syft reads remote registries; follow the server's proxy
			env = append(env, k+"="+v)
		}
	}
	return x.run(ctx, bin, []string{"scan", "registry:" + img.Ref, "--platform", img.Platform, "-q", "-o", "syft-json=" + out}, env, io.Discard)
}

// Formats an SBOM export can take: Syft's own, SPDX and CycloneDX (JSON).
var Formats = map[string]string{"syft": "syft-json", "spdx": "spdx-json", "cyclonedx": "cyclonedx-json"}

// Convert writes a stored bill of materials (syft-json) in format, one of Formats.
func (x *Exec) Convert(ctx context.Context, sbom, format string, w io.Writer) error {
	f, ok := Formats[format]
	if !ok {
		return &Problem{What: "unknown SBOM format " + strconv.Quote(format), Fix: "use format=spdx, cyclonedx or syft"}
	}
	if f == "syft-json" {
		r, err := os.Open(sbom) //nolint:gosec // our own data directory
		if err != nil {
			return err
		}
		defer r.Close() //nolint:errcheck // read only
		_, err = io.Copy(w, r)
		return err
	}
	bin, err := x.bin(HelperSyft)
	if err != nil {
		return err
	}
	return x.run(ctx, bin, []string{"convert", sbom, "-q", "-o", f}, baseEnv("GOMEMLIMIT="+strconv.Itoa(SetMemory.Get(x.Config, config.Instance))), w)
}

// Match runs `grype sbom:<file> -o json` on the current database, offline.
func (x *Exec) Match(ctx context.Context, sbom string) (*Match, error) {
	bin, err := x.bin(HelperGrype)
	if err != nil {
		return nil, err
	}
	dir, ok := x.current()
	if !ok {
		return nil, errNoDB
	}
	// No network during a match: no database update, no update check, and a
	// proxy that goes nowhere for anything else.
	env := baseEnv("GRYPE_DB_CACHE_DIR="+dir, "GRYPE_DB_AUTO_UPDATE=false", "GRYPE_DB_VALIDATE_AGE=false",
		"HTTPS_PROXY=http://127.0.0.1:9", "HTTP_PROXY=http://127.0.0.1:9", "NO_PROXY=",
		"GOMEMLIMIT="+strconv.Itoa(SetMemory.Get(x.Config, config.Instance)))
	var out bytes.Buffer
	if err := x.run(ctx, bin, []string{"sbom:" + sbom, "-q", "-o", "json"}, env, &out); err != nil {
		return nil, err
	}
	return ParseGrype(&out)
}

// current is the database directory in use.
func (x *Exec) current() (string, bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.dbDir != "" {
		return x.dbDir, true
	}
	name, err := os.ReadFile(filepath.Join(x.Dir, "db", "current")) //nolint:gosec // our own directory
	if err != nil {
		return "", false
	}
	dir := filepath.Join(x.Dir, "db", filepath.Base(strings.TrimSpace(string(name))))
	var meta dbMeta
	if b, err := os.ReadFile(filepath.Join(dir, metaName)); err != nil || json.Unmarshal(b, &meta) != nil {
		return "", false
	}
	x.dbDir, x.built = dir, meta.Built
	return dir, true
}

const metaName = "kild-db.json"

type dbMeta struct {
	Built     time.Time `json:"built"`
	Schema    string    `json:"schema"`
	Fetched   time.Time `json:"fetched"`
	SizeBytes int64     `json:"sizeBytes"`
}

// DB reports when the database in use was built.
func (x *Exec) DB() (time.Time, bool) {
	if _, ok := x.current(); !ok {
		return time.Time{}, false
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.built, true
}

// DBInfo is the database in use, for the tools list.
func (x *Exec) DBInfo() (meta dbMeta, path string, ok bool) {
	dir, ok := x.current()
	if !ok {
		return meta, "", false
	}
	b, err := os.ReadFile(filepath.Join(dir, metaName)) //nolint:gosec // our own directory
	if err == nil {
		_ = json.Unmarshal(b, &meta)
	}
	return meta, dir, true
}

// DiskError is a database update skipped for lack of space.
type DiskError struct{ Need, Free uint64 }

func (e *DiskError) Error() string {
	return fmt.Sprintf("the database update needs %s free but the disk has %s", human(int64(e.Need)), human(int64(e.Free))) //nolint:gosec // sizes fit
}

// UpdateDB fetches a new database into a fresh directory and switches to it.
// A cut or corrupt download, a failed check or a full disk keep the old one.
func (x *Exec) UpdateDB(ctx context.Context, progress func(Progress)) error {
	if progress == nil {
		progress = func(Progress) {}
	}
	x.update.Lock()
	defer x.update.Unlock()
	bin, err := x.bin(HelperGrype)
	if err != nil {
		return err
	}
	root := filepath.Join(x.Dir, "db")
	if err := os.MkdirAll(root, 0o750); err != nil {
		return err
	}
	cur, _ := x.current()
	// Half-finished runs (a crash, a kill) leave staging directories: clear them first.
	if ents, err := os.ReadDir(root); err == nil {
		for _, e := range ents {
			if p := filepath.Join(root, e.Name()); e.IsDir() && p != cur {
				_ = os.RemoveAll(p)
			}
		}
	}
	need := uint64(SetDBSpace.Get(x.Config, config.Instance)) //nolint:gosec // range-checked setting
	free := x.FreeSpace
	if free == nil {
		free = helpers.FreeSpace
	}
	if have, err := free(root); err == nil && have < need {
		return &DiskError{Need: need, Free: have}
	}
	stage := filepath.Join(root, "v-"+strconv.FormatInt(time.Now().UnixNano(), 36))
	if err := os.MkdirAll(stage, 0o750); err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(stage)
		}
	}()
	env := baseEnv("GRYPE_DB_CACHE_DIR="+stage, "GRYPE_DB_UPDATE_DOWNLOAD_TIMEOUT="+SetDBDownloadTimeout.Get(x.Config, config.Instance).String())
	if u := strings.TrimSpace(SetDBURL.Get(x.Config, config.Instance)); u != "" {
		env = append(env, "GRYPE_DB_UPDATE_URL="+u)
	}
	for _, k := range []string{"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "no_proxy"} {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	progress(Progress{Phase: "download"})
	if err := x.run(ctx, bin, []string{"db", "update", "-q"}, env, io.Discard); err != nil {
		return err
	}
	progress(Progress{Phase: "check"})
	var st bytes.Buffer
	if err := x.run(ctx, bin, []string{"db", "status", "-o", "json"}, append(env, "GRYPE_DB_VALIDATE_AGE=false"), &st); err != nil {
		return fmt.Errorf("the new database did not pass its check: %w", err)
	}
	var status struct {
		SchemaVersion string `json:"schemaVersion"`
		Built         string `json:"built"`
		Valid         bool   `json:"valid"`
		Error         string `json:"error"`
	}
	if err := json.Unmarshal(st.Bytes(), &status); err != nil || !status.Valid {
		why := status.Error
		if err != nil {
			why = err.Error()
		}
		return fmt.Errorf("the new database did not pass its check (%s); the old one stays", why)
	}
	meta := dbMeta{Schema: status.SchemaVersion, Fetched: time.Now().UTC(), SizeBytes: dirBytes(stage)}
	meta.Built, _ = time.Parse(time.RFC3339, status.Built)
	raw, _ := json.Marshal(meta)
	if err := os.WriteFile(filepath.Join(stage, metaName), raw, 0o640); err != nil {
		return err
	}
	tmp := filepath.Join(root, "current.tmp")
	if err := os.WriteFile(tmp, []byte(filepath.Base(stage)), 0o640); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(root, "current")); err != nil {
		return err
	}
	ok = true
	x.mu.Lock()
	x.dbDir, x.built = stage, meta.Built
	x.mu.Unlock()
	if cur != "" && cur != stage {
		_ = os.RemoveAll(cur)
	}
	return nil
}

// CheckDB asks Grype whether a newer database exists (`grype db check`, exit 100: yes).
func (x *Exec) CheckDB(ctx context.Context) (bool, error) {
	bin, err := x.bin(HelperGrype)
	if err != nil {
		return false, err
	}
	dir, ok := x.current()
	if !ok {
		return true, nil
	}
	env := baseEnv("GRYPE_DB_CACHE_DIR=" + dir)
	if u := strings.TrimSpace(SetDBURL.Get(x.Config, config.Instance)); u != "" {
		env = append(env, "GRYPE_DB_UPDATE_URL="+u)
	}
	err = x.run(ctx, bin, []string{"db", "check", "-q"}, env, io.Discard)
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 100 {
		return true, nil
	}
	var re *RunError
	if errors.As(err, &re) && re.Code == 100 {
		return true, nil
	}
	return false, err
}

// RemoveDB deletes the database (scans become unavailable until the next update).
func (x *Exec) RemoveDB() error {
	x.update.Lock() // not under an update in progress
	defer x.update.Unlock()
	x.mu.Lock()
	x.dbDir, x.built = "", time.Time{}
	x.mu.Unlock()
	return os.RemoveAll(filepath.Join(x.Dir, "db"))
}

func dirBytes(root string) int64 {
	var n int64
	_ = filepath.Walk(root, func(_ string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			n += fi.Size()
		}
		return nil
	})
	return n
}

// RunError is a child process that failed: its exit code and the end of its stderr.
type RunError struct {
	Name   string
	Code   int
	Stderr string
}

func (e *RunError) Error() string {
	msg := fmt.Sprintf("%s exited with code %d", filepath.Base(e.Name), e.Code)
	if e.Stderr != "" {
		msg += ": " + e.Stderr
	}
	return msg
}

// runLimited runs a command, killing it when its own memory (anonymous
// resident pages, not the database file it maps) goes over limit.
func runLimited(ctx context.Context, name string, args, env []string, stdout io.Writer, limit int64) error {
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // a pinned, checksummed helper binary
	cmd.Env, cmd.Stdout = env, stdout
	var stderr tail
	cmd.Stderr = &stderr
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("%w: starting %s: %v", ErrUnavailable, filepath.Base(name), err)
	}
	over := make(chan int64, 1)
	stop := make(chan struct{})
	if runtime.GOOS == "linux" && limit > 0 {
		go watchMemory(cmd.Process.Pid, limit, over, stop, func() { _ = cmd.Process.Kill() })
	}
	err := cmd.Wait()
	close(stop)
	select {
	case used := <-over:
		return fmt.Errorf("%w: %s used %s", ErrMemory, filepath.Base(name), human(used))
	default:
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return &RunError{Name: name, Code: ee.ExitCode(), Stderr: stderr.String()}
		}
		return err
	}
	return nil
}

func watchMemory(pid int, limit int64, over chan<- int64, stop <-chan struct{}, kill func()) {
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		if used := rssAnon(pid); used > limit {
			over <- used
			kill()
			return
		}
	}
}

// rssAnon reads RssAnon from /proc/<pid>/status, in bytes (0 when unknown).
func rssAnon(pid int) int64 {
	f, err := os.Open("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return 0
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "RssAnon:"); ok {
			kb, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(v), " kB"), 10, 64)
			return kb * 1024
		}
	}
	return 0
}

// tail keeps the last 2 KiB written to it.
type tail struct {
	mu sync.Mutex
	b  []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > 2048 {
		t.b = t.b[len(t.b)-2048:]
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.b))
}
