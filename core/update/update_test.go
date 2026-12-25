package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestMain doubles as a fake cosign: Signer tests point update.cosign.path at
// the test binary with FAKE_COSIGN set.
func TestMain(m *testing.M) {
	switch os.Getenv("FAKE_COSIGN") {
	case "ok":
		fmt.Println("Verified OK")
		os.Exit(0)
	case "fail":
		fmt.Fprintln(os.Stderr, "Error: none of the expected identities matched what was in the certificate")
		os.Exit(1)
	}
	// Hermetic: under a CI runner the test process sits in the runner's own
	// systemd service; tests that want a unit set Checker.unit.
	selfUnit = func() string { return "" }
	os.Exit(m.Run())
}

func TestParseVersion(t *testing.T) {
	order := []string{"0.1.0", "0.2.0-beta", "0.2.0-beta.2", "0.2.0-beta.11", "0.2.0-rc.1", "0.2.0", "0.2.1", "1.0.0-nightly.20261213", "1.0.0"}
	for i := 1; i < len(order); i++ {
		a, ok1 := ParseVersion(order[i-1])
		b, ok2 := ParseVersion(order[i])
		if !ok1 || !ok2 || a.Compare(b) >= 0 || b.Compare(a) <= 0 {
			t.Errorf("%s should sort before %s", order[i-1], order[i])
		}
	}
	for _, bad := range []string{"dev", "dev+abc", "1.2", "1.02.3", "1.2.3-", ""} {
		if _, ok := ParseVersion(bad); ok {
			t.Errorf("%q parsed", bad)
		}
	}
	if v, _ := ParseVersion("v1.2.3+abc"); v.Raw != "1.2.3" || v.Channel() != "stable" {
		t.Errorf("got %+v", v)
	}
	if v, _ := ParseVersion("1.2.3-nightly.5"); v.Channel() != "nightly" {
		t.Error("nightly channel")
	}
	if !channelAllows("beta", "stable") || channelAllows("stable", "beta") || !channelAllows("nightly", "beta") {
		t.Error("channelAllows")
	}
}

func TestParseUnit(t *testing.T) {
	out := "LoadState=loaded\nExecStart={ path=/opt/k/usr/local/bin/kild ; argv[]=/opt/k/usr/local/bin/kild server --data /opt/k/var/lib/kild-ops ; ignore_errors=no ; start_time=[n/a] }\nEnvironment=KILD_PORT=20180 XDG_RUNTIME_DIR=/run/kild-ops-server KILD_UPDATE_BASE_URL=http://127.0.0.1:20181\nUser=kild-ops\n"
	in, err := parseUnit("kild-ops", out)
	if err != nil {
		t.Fatal(err)
	}
	if in.Bin != "/opt/k/usr/local/bin/kild" || in.DataDir != "/opt/k/var/lib/kild-ops" || in.Port != 20180 || in.User != "kild-ops" || in.Env["KILD_UPDATE_BASE_URL"] != "http://127.0.0.1:20181" {
		t.Errorf("got %+v", in)
	}
	if _, err := parseUnit("nope", "LoadState=not-found\n"); !IsCode(err, CodeNotInstalled) {
		t.Errorf("not-found: %v", err)
	}
	if got := unitFromCgroup("0::/system.slice/kild-ops.service\n"); got != "kild-ops" {
		t.Errorf("unitFromCgroup = %q", got)
	}
	if got := unitFromCgroup("0::/user.slice/user-1000.slice/session-2.scope\n"); got != "" {
		t.Errorf("unitFromCgroup = %q", got)
	}
}

// ---- fakes ----

// fakeHost is a systemd host in a temp dir. Binaries are text files whose
// content is what `kild version` prints.
type fakeHost struct {
	mu           sync.Mutex
	t            *testing.T
	in           Install
	running      string // version the server runs, "" when stopped
	failed       bool
	agentRestart int
	bad          map[string]bool // versions whose server never gets healthy
	badAgent     map[string]bool // versions whose agent crash-loops
	migrate      map[string]bool // versions that change kild.db on start
	free         uint64
	calls        []string
	ran          []string // commands of another init system
}

func (h *fakeHost) Systemctl(_ context.Context, args ...string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, strings.Join(args, " "))
	switch args[0] {
	case "is-active":
		if h.running != "" {
			return "active\n", nil
		}
		return "inactive\n", errors.New("inactive")
	case "stop":
		h.running = ""
	case "reset-failed":
		h.failed = false
	case "start":
		v := h.versionOf(h.in.Bin)
		h.running, h.failed = v, false
		if h.migrate[v] {
			_ = os.WriteFile(filepath.Join(h.in.DataDir, "kild.db"), []byte("migrated by "+v), 0o600)
		}
	case "restart":
		if args[1] == h.in.AgentUnit() && h.badAgent[h.versionOf(h.in.Bin)] {
			h.agentRestart += 3
		}
	case "show":
		if args[1] == h.in.AgentUnit() {
			if args[len(args)-1] != "--value" { // ActiveState + NRestarts
				state := "active"
				if h.badAgent[h.versionOf(h.in.Bin)] {
					state = "activating"
				}
				return fmt.Sprintf("ActiveState=%s\nNRestarts=%d\n", state, h.agentRestart), nil
			}
			return fmt.Sprintf("%d\n", h.agentRestart), nil
		}
		if h.failed {
			return "failed\n", nil
		}
		return "active\n", nil
	}
	return "", nil
}

// Run is another init system's start/stop/restart: the same state machine,
// reached through initsys.Argv (rc-service <unit> <verb>, sv -w 30 <verb>
// <dir>/<unit>, <dir>/<unit> <verb>).
func (h *fakeHost) Run(ctx context.Context, argv ...string) (string, error) {
	h.mu.Lock()
	h.ran = append(h.ran, strings.Join(argv, " "))
	h.mu.Unlock()
	verb, unit := argv[len(argv)-1], filepath.Base(argv[0])
	switch argv[0] {
	case "rc-service":
		unit = argv[1]
	case "sv":
		verb, unit = argv[3], filepath.Base(argv[4])
	}
	return h.Systemctl(ctx, verb, unit)
}

// Alive is the pid file a launcher writes: the server's while it runs, the
// agent's with a pid that changes on every look while it crash-loops.
func (h *fakeHost) Alive(pidFile string) (int, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if filepath.Base(pidFile) != h.in.AgentUnit()+".pid" {
		return 100, h.running != ""
	}
	if h.badAgent[h.versionOf(h.in.Bin)] {
		h.agentRestart++
	}
	return 200 + h.agentRestart, true
}

func (h *fakeHost) versionOf(bin string) string {
	b, _ := os.ReadFile(bin)
	return strings.TrimPrefix(strings.TrimSpace(string(b)), "kild ")
}

func (h *fakeHost) Health(context.Context, int) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.running == "" || h.bad[h.running] {
		return "", errors.New("connection refused")
	}
	return h.running + "+abc1234", nil
}

func (h *fakeHost) Version(_ context.Context, bin string) (string, error) {
	v := h.versionOf(bin)
	if v == "" {
		return "", &Error{Code: CodeBadBinary, What: "does not run"}
	}
	return v, nil
}

func (h *fakeHost) FreeSpace(string) (uint64, error) {
	if h.free == 0 {
		return 1 << 40, nil
	}
	return h.free, nil
}
func (h *fakeHost) IsRoot() bool                   { return true }
func (h *fakeHost) OS() string                     { return "linux" }
func (h *fakeHost) Owner(string) (int, int, error) { return -1, -1, nil }
func (h *fakeHost) called(s string) bool           { return strings.Contains(strings.Join(h.calls, "\n"), s) }
func (h *fakeHost) setFree(n uint64)               { h.free = n }
func (h *fakeHost) content(p string) string        { b, _ := os.ReadFile(p); return string(b) }
func (h *fakeHost) write(p, s string)              { _ = os.WriteFile(p, []byte(s), 0o755) }
func (h *fakeHost) running_() string               { h.mu.Lock(); defer h.mu.Unlock(); return h.running }

// releaseServer publishes versions in the install.sh layout.
func releaseServer(t *testing.T, stable string, versions ...string) (*httptest.Server, map[string][]byte) {
	t.Helper()
	files := map[string][]byte{"/stable.txt": []byte(stable + "\n")}
	for _, v := range versions {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		body := []byte("kild " + v + "\n")
		_ = tw.WriteHeader(&tar.Header{Name: "kild", Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg})
		_, _ = tw.Write(body)
		_ = tw.WriteHeader(&tar.Header{Name: "README.md", Mode: 0o644, Size: 2, Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte("hi"))
		_ = tw.Close()
		_ = gz.Close()
		name := ArchiveName(v, "amd64")
		sum := sha256.Sum256(buf.Bytes())
		files["/v"+v+"/"+name] = buf.Bytes()
		files["/v"+v+"/SHA256SUMS"] = []byte(hex.EncodeToString(sum[:]) + "  " + name + "\n")
		files["/v"+v+"/NOTES.md"] = []byte("## " + v + "\n- things")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	return srv, files
}

func newTestUpdater(t *testing.T, base string, installed string) (*Updater, *fakeHost) {
	t.Helper()
	root := t.TempDir()
	in := Install{Name: "kild-t", Bin: filepath.Join(root, "bin", "kild"), DataDir: filepath.Join(root, "data"), Port: 20199, User: "kild-t",
		Agent: true, WorkDir: filepath.Join(root, "data-update")}
	for _, d := range []string{filepath.Dir(in.Bin), in.DataDir, in.WorkDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	h := &fakeHost{t: t, in: in, bad: map[string]bool{}, badAgent: map[string]bool{}, migrate: map[string]bool{}}
	h.write(in.Bin, "kild "+installed+"\n")
	_ = os.WriteFile(filepath.Join(in.DataDir, "kild.db"), []byte("original data"), 0o600)
	h.running = installed
	d, err := openDataDir(in.DataDir, -1, -1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	t.Setenv("KILD_UPDATE_HEALTH_TIMEOUT", "1500ms")
	t.Setenv("KILD_UPDATE_AGENT_SETTLE", "1000ms")
	t.Setenv("KILD_HELPERS_RETRIES", "0")
	u := &Updater{In: in, Sys: h, Source: &Source{Base: base, Client: http.DefaultClient}, Signer: Signer{Mode: "off"},
		Arch: "amd64", Now: time.Now, cfg: runConfig(nil), data: d}
	return u, h
}

// ---- apply ----

func TestApplyHappyPath(t *testing.T) {
	srv, _ := releaseServer(t, "0.3.0", "0.3.0")
	u, h := newTestUpdater(t, srv.URL, "0.2.0")
	st, err := u.Apply(context.Background(), Plan{Channel: "stable", RequestedBy: "usr_1"})
	if err != nil {
		t.Fatalf("apply: %v\n%+v", err, st.Log)
	}
	if st.Phase != PhaseDone || st.From != "0.2.0" || st.To != "0.3.0" {
		t.Fatalf("state %+v", st)
	}
	if got := h.content(u.In.Bin); got != "kild 0.3.0\n" {
		t.Errorf("binary = %q", got)
	}
	if got := h.content(u.In.Previous()); got != "kild 0.2.0\n" {
		t.Errorf("previous = %q", got)
	}
	if st.Snapshot == "" || h.content(filepath.Join(u.In.DataDir, st.Snapshot)) != "original data" {
		t.Errorf("snapshot %q", st.Snapshot)
	}
	if !st.ServerHealthy || !st.AgentRestart || h.running_() != "0.3.0" {
		t.Errorf("server/agent: %+v running=%s", st, h.running_())
	}
	// Server before agent: the agent restarts only after the new server is healthy.
	if i, j := strings.Index(strings.Join(h.calls, "|"), "start kild-t"), strings.Index(strings.Join(h.calls, "|"), "restart kild-t-agent"); i < 0 || j < i {
		t.Errorf("order: %v", h.calls)
	}
	var mirror Record
	if err := u.data.readJSON(statusFile, &mirror); err != nil || mirror.Run == nil || mirror.Run.Phase != PhaseDone || len(mirror.History) != 1 {
		t.Errorf("status mirror: %v %+v", err, mirror)
	}
	// Running it again: nothing to do.
	if _, err := u.Apply(context.Background(), Plan{Channel: "stable"}); !IsCode(err, CodeUpToDate) {
		t.Errorf("second apply: %v", err)
	}
}

func TestApplyHealthFailureRollsBackAndRestoresDB(t *testing.T) {
	srv, _ := releaseServer(t, "0.3.0", "0.3.0")
	u, h := newTestUpdater(t, srv.URL, "0.2.0")
	h.bad["0.3.0"], h.migrate["0.3.0"] = true, true
	// An earlier update left 0.1.0 as the rollback target: a failed update must not overwrite it.
	if err := os.WriteFile(u.In.Previous(), []byte("kild 0.1.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := u.Apply(context.Background(), Plan{Channel: "stable"})
	if !IsCode(err, CodeRolledBack) || st.Phase != PhaseRolledBack {
		t.Fatalf("want rolled back, got %v %+v", err, st)
	}
	if got := h.content(u.In.Previous()); got != "kild 0.1.0\n" {
		t.Errorf("kild.previous = %q, want the earlier rollback target kept", got)
	}
	if got := h.content(u.In.Bin); got != "kild 0.2.0\n" {
		t.Errorf("binary = %q", got)
	}
	if got := h.content(filepath.Join(u.In.DataDir, "kild.db")); got != "original data" {
		t.Errorf("db = %q (want the pre-update copy back)", got)
	}
	if h.running_() != "0.2.0" {
		t.Errorf("running %q", h.running_())
	}
	if e := AsError(err); !strings.Contains(e.What, "0.2.0 is back") || e.Fix == "" {
		t.Errorf("message: %+v", e)
	}
}

func TestApplyAgentFailureRollsBackKeepsDB(t *testing.T) {
	srv, _ := releaseServer(t, "0.3.0", "0.3.0")
	u, h := newTestUpdater(t, srv.URL, "0.2.0")
	h.badAgent["0.3.0"], h.migrate["0.3.0"] = true, true
	st, err := u.Apply(context.Background(), Plan{Channel: "stable"})
	if !IsCode(err, CodeRolledBack) {
		t.Fatalf("want rolled back, got %v", err)
	}
	if !st.ServerHealthy || h.content(u.In.Bin) != "kild 0.2.0\n" {
		t.Errorf("state %+v", st)
	}
	// The new server served requests, so its writes stay (migrations are additive).
	if got := h.content(filepath.Join(u.In.DataDir, "kild.db")); got != "migrated by 0.3.0" {
		t.Errorf("db = %q", got)
	}
}

func TestApplyRefusals(t *testing.T) {
	srv, files := releaseServer(t, "0.3.0", "0.3.0", "0.1.0")
	u, h := newTestUpdater(t, srv.URL, "0.2.0")
	if _, err := u.Apply(context.Background(), Plan{Version: "0.1.0"}); !IsCode(err, CodeDowngrade) || !strings.Contains(AsError(err).Fix, "kild update rollback") {
		t.Errorf("downgrade: %v", err)
	}
	h.setFree(1 << 20)
	if _, err := u.Apply(context.Background(), Plan{Version: "0.3.0"}); !IsCode(err, CodeDiskFull) {
		t.Errorf("disk: %v", err)
	}
	h.setFree(0)
	files["/v0.3.0/SHA256SUMS"] = []byte(strings.Repeat("0", 64) + "  " + ArchiveName("0.3.0", "amd64") + "\n")
	st, err := u.Apply(context.Background(), Plan{Version: "0.3.0"})
	if !IsCode(err, CodeChecksum) || st.Phase != PhaseFailed {
		t.Errorf("checksum: %v", err)
	}
	if h.content(u.In.Bin) != "kild 0.2.0\n" || h.called("stop") {
		t.Errorf("a failed download must change nothing: %v", h.calls)
	}
	h.write(u.In.Bin, "kild dev+abc\n")
	if _, err := u.Apply(context.Background(), Plan{Version: "0.3.0"}); !IsCode(err, CodeDevBuild) {
		t.Errorf("dev build: %v", err)
	}
	if len(u.rec.History) != 4 {
		t.Errorf("history %d", len(u.rec.History))
	}
}

// TestUpdateWithoutPlatform: a release without a file for this CPU says so, and the running version stays.
func TestUpdateWithoutPlatform(t *testing.T) {
	srv, _ := releaseServer(t, "0.3.0", "0.3.0")
	u, h := newTestUpdater(t, srv.URL, "0.2.0")
	u.Arch = "riscv64"
	st, err := u.Apply(context.Background(), Plan{Version: "0.3.0"})
	if !IsCode(err, CodeChecksum) || !strings.Contains(err.Error(), "no build for linux/riscv64") || !strings.Contains(err.Error(), "keeps running") {
		t.Fatalf("%v", err)
	}
	if st.Phase != PhaseFailed || h.content(u.In.Bin) != "kild 0.2.0\n" || h.called("stop") {
		t.Fatalf("it must leave the running version alone: %+v %v", st, h.calls)
	}
}

func TestRecoverInterrupted(t *testing.T) {
	srv, _ := releaseServer(t, "0.3.0", "0.3.0")
	u, h := newTestUpdater(t, srv.URL, "0.3.0")
	sha, _ := fileSHA(u.In.Bin)
	// Killed right after the swap: the new binary is in place, never checked.
	u.rec.Run = &State{ID: "upd_x", Action: "update", From: "0.2.0", To: "0.3.0", Step: StepSwap, Phase: PhaseRunning, PID: -1, NewSHA: sha, ServerStopped: true}
	h.running = ""
	u.Recover(context.Background())
	if st := u.rec.Run; st.Phase != PhaseDone || h.running_() != "0.3.0" {
		t.Fatalf("after swap: %+v", st)
	}
	// Killed during the backup: the server is started again, nothing else.
	u.rec.Run = &State{ID: "upd_y", Action: "update", From: "0.3.0", To: "0.4.0", Step: StepBackup, Phase: PhaseRunning, PID: -1, ServerStopped: true}
	h.running = ""
	u.Recover(context.Background())
	if st := u.rec.Run; st.Phase != PhaseFailed || !IsCode(st.Error, CodeInterrupted) || h.running_() != "0.3.0" {
		t.Fatalf("before swap: %+v running=%s", st, h.running_())
	}
}

func TestManualRollback(t *testing.T) {
	srv, _ := releaseServer(t, "0.3.0", "0.3.0")
	u, h := newTestUpdater(t, srv.URL, "0.2.0")
	if _, err := u.Rollback(context.Background(), false, ""); !IsCode(err, CodeNoPrevious) {
		t.Fatalf("no previous: %v", err)
	}
	if _, err := u.Apply(context.Background(), Plan{Channel: "stable"}); err != nil {
		t.Fatal(err)
	}
	h.write(filepath.Join(u.In.DataDir, "kild.db"), "written by 0.3.0")
	st, err := u.Rollback(context.Background(), true, "usr_1")
	if err != nil || st.Phase != PhaseDone {
		t.Fatalf("rollback: %v %+v", err, st)
	}
	if h.content(u.In.Bin) != "kild 0.2.0\n" || h.content(u.In.Previous()) != "kild 0.3.0\n" {
		t.Errorf("not swapped")
	}
	if h.content(filepath.Join(u.In.DataDir, "kild.db")) != "original data" {
		t.Errorf("db not restored")
	}
	entries, _ := os.ReadDir(filepath.Join(u.In.DataDir, "backups"))
	aside := false
	for _, e := range entries {
		aside = aside || strings.Contains(e.Name(), "before-rollback")
	}
	if !aside {
		t.Errorf("the current database must be copied aside first: %v", entries)
	}
}

func TestPruneKeepsNewest(t *testing.T) {
	srv, _ := releaseServer(t, "0.3.0", "0.3.0")
	u, h := newTestUpdater(t, srv.URL, "0.2.0")
	t.Setenv("KILD_UPDATE_BACKUPS_KEEP", "2")
	_ = os.MkdirAll(filepath.Join(u.In.DataDir, "backups"), 0o700)
	for i := range 4 {
		p := filepath.Join(u.In.DataDir, "backups", fmt.Sprintf("kild-0.1.%d-x.db", i))
		h.write(p, "x")
		_ = os.Chtimes(p, time.Now(), time.Now().Add(time.Duration(i)*time.Hour))
	}
	removed := u.Prune(runConfig(nil))
	if len(removed) != 2 || !strings.Contains(strings.Join(removed, " "), "0.1.0") {
		t.Errorf("removed %v", removed)
	}
}

func TestLocalFile(t *testing.T) {
	srv, files := releaseServer(t, "0.3.0", "0.3.0")
	u, h := newTestUpdater(t, srv.URL, "0.2.0")
	dir := t.TempDir()
	name := ArchiveName("0.3.0", "amd64")
	_ = os.WriteFile(filepath.Join(dir, name), files["/v0.3.0/"+name], 0o644)
	if _, err := u.Apply(context.Background(), Plan{File: filepath.Join(dir, name), SHA256: strings.Repeat("a", 64)}); !IsCode(err, CodeChecksum) {
		t.Errorf("bad sha: %v", err)
	}
	_ = os.WriteFile(filepath.Join(dir, "SHA256SUMS"), files["/v0.3.0/SHA256SUMS"], 0o644)
	st, err := u.Apply(context.Background(), Plan{File: filepath.Join(dir, name)})
	if err != nil || h.content(u.In.Bin) != "kild 0.3.0\n" {
		t.Fatalf("local: %v %+v", err, st)
	}
}

// ---- signature ----

func TestSigner(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte("x"), 0o600)
	if _, err := (Signer{Mode: "require"}).Verify(context.Background(), dir); !IsCode(err, CodeSignatureNeeded) {
		t.Errorf("unsigned + require: %v", err)
	}
	if r, err := (Signer{Mode: "auto"}).Verify(context.Background(), dir); err != nil || r.Warning == "" {
		t.Errorf("unsigned + auto: %v %+v", err, r)
	}
	_ = os.WriteFile(filepath.Join(dir, "SHA256SUMS.sigstore.json"), []byte("{}"), 0o600)
	if r, err := (Signer{Mode: "auto", Cosign: "kild-no-such-cosign"}).Verify(context.Background(), dir); err != nil || r.Warning == "" {
		t.Errorf("no cosign + auto: %v", err)
	}
	if _, err := (Signer{Mode: "require", Cosign: "kild-no-such-cosign"}).Verify(context.Background(), dir); !IsCode(err, CodeSignatureNeeded) {
		t.Errorf("no cosign + require: %v", err)
	}
	t.Setenv("FAKE_COSIGN", "fail")
	_, err := (Signer{Mode: "auto", Cosign: os.Args[0]}).Verify(context.Background(), dir)
	if !IsCode(err, CodeSignature) || !strings.Contains(err.Error(), "identities") {
		t.Errorf("bad signature: %v", err)
	}
	t.Setenv("FAKE_COSIGN", "ok")
	if r, err := (Signer{Mode: "require", Cosign: os.Args[0]}).Verify(context.Background(), dir); err != nil || !r.Verified {
		t.Errorf("good signature: %v", err)
	}
}

// ---- source ----

func TestSourceChannels(t *testing.T) {
	srv, files := releaseServer(t, "0.3.0", "0.3.0")
	files["/beta.txt"] = []byte("0.4.0-rc.1\n")
	s := &Source{Base: srv.URL, Client: http.DefaultClient}
	if r, err := s.Latest(context.Background(), "stable"); err != nil || r.Version != "0.3.0" || !strings.Contains(r.Notes, "things") {
		t.Errorf("stable: %v %+v", err, r)
	}
	if r, _ := s.Latest(context.Background(), "beta"); r.Version != "0.4.0-rc.1" {
		t.Errorf("beta: %+v", r)
	}
	files["/stable.txt"] = []byte("0.5.0\n") // a newer stable wins on beta too
	if r, _ := s.Latest(context.Background(), "beta"); r.Version != "0.5.0" {
		t.Errorf("beta after stable: %+v", r)
	}
	if r, _ := s.Latest(context.Background(), "nightly"); r.Version != "0.5.0" {
		t.Errorf("nightly falls back: %+v", r)
	}
	delete(files, "/stable.txt")
	delete(files, "/beta.txt")
	if _, err := s.Latest(context.Background(), "stable"); !IsCode(err, CodeNoRelease) {
		t.Errorf("none: %v", err)
	}
}

func TestSourceGitHub(t *testing.T) {
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/limited/repos/o/r/releases" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`[{"tag_name":"v0.4.0-beta.1","prerelease":true},{"tag_name":"v0.3.0","body":"notes"},{"tag_name":"v0.9.0","draft":true}]`))
	}))
	defer gh.Close()
	s := &Source{Repo: "o/r", API: gh.URL, Client: http.DefaultClient}
	if r, err := s.Latest(context.Background(), "stable"); err != nil || r.Version != "0.3.0" || r.Notes != "notes" {
		t.Errorf("stable: %v %+v", err, r)
	}
	if r, _ := s.Latest(context.Background(), "beta"); r.Version != "0.4.0-beta.1" {
		t.Errorf("beta: %+v", r)
	}
	s.API = gh.URL + "/limited"
	if _, err := s.Latest(context.Background(), "stable"); err == nil || !strings.Contains(err.Error(), "rate limit") {
		t.Errorf("rate limit: %v", err)
	}
}

func TestChangelog(t *testing.T) {
	srv, _ := releaseServer(t, "0.3.0", "0.3.0")
	c := &Checker{Version: "0.3.0+abc1234", Source: &Source{Base: srv.URL, Client: http.DefaultClient}}
	if r, err := c.Changelog(context.Background(), ""); err != nil || r.Version != "0.3.0" || !strings.Contains(r.Notes, "things") || r.URL == "" {
		t.Errorf("running: %v %+v", err, r)
	}
	if _, err := c.Changelog(context.Background(), "0.9.0"); !IsCode(err, CodeNoRelease) {
		t.Errorf("missing: %v", err)
	}
	c.Version = "dev"
	if _, err := c.Changelog(context.Background(), ""); !IsCode(err, CodeBadRequest) {
		t.Errorf("dev: %v", err)
	}
}

// ---- checker ----

func TestCheckerRequest(t *testing.T) {
	srv, _ := releaseServer(t, "0.3.0", "0.3.0")
	data := t.TempDir()
	var notified []string
	var mu sync.Mutex
	h := &fakeHost{}
	c := &Checker{Cfg: runConfig(nil), DataDir: data, Version: "0.2.0", Source: &Source{Base: srv.URL, Client: http.DefaultClient}, Sys: h,
		OnAvailable: func(_ context.Context, r Release) { mu.Lock(); notified = append(notified, r.Version); mu.Unlock() }}
	for range 2 {
		if _, err := c.Check(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	if len(notified) != 1 {
		t.Errorf("notified %v (want once per version)", notified)
	}
	mu.Unlock()
	st := c.Status(context.Background())
	if !st.Available || st.Latest.Version != "0.3.0" || st.Dashboard.Enabled {
		t.Errorf("status %+v", st)
	}
	if _, err := c.Request(context.Background(), "update", "", false, "usr_1"); !IsCode(err, CodeNoDashboard) {
		t.Errorf("no unit: %v", err)
	}
	c.unit = "kild-t" // as if under systemd, with kild-t-update.path active (the fake answers "active")
	st, err := c.Request(context.Background(), "update", "", false, "usr_1")
	if err != nil || st.Pending == nil || st.Pending.Version != "0.3.0" {
		t.Fatalf("request: %v %+v", err, st.Pending)
	}
	if _, err := c.Request(context.Background(), "update", "", false, "usr_1"); !IsCode(err, CodeBusy) {
		t.Errorf("second request: %v", err)
	}
	// Root picks it up.
	u, _ := newTestUpdater(t, srv.URL, "0.2.0")
	d, _ := openDataDir(data, -1, -1)
	defer func() { _ = d.Close() }()
	u.data = d
	req, err := u.TakeRequest()
	if err != nil || req == nil || req.Version != "0.3.0" || req.Settings[SetHealthTimeout.Key] == nil {
		t.Fatalf("take: %v %+v", err, req)
	}
	if again, _ := u.TakeRequest(); again != nil {
		t.Error("a request is taken once")
	}
}

// AutoStart runs before Check returns (so the status a "Check now" answers with
// already shows the update it started), once per version.
func TestCheckerAutoStartBeforeReturn(t *testing.T) {
	srv, _ := releaseServer(t, "0.3.0", "0.3.0")
	var started []string
	c := &Checker{Cfg: runConfig(nil), DataDir: t.TempDir(), Version: "0.2.0", Source: &Source{Base: srv.URL, Client: http.DefaultClient}, Sys: &fakeHost{},
		AutoStart: func(_ context.Context, r Release) { started = append(started, r.Version) }}
	for range 2 {
		if _, err := c.Check(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(started) != 1 || started[0] != "0.3.0" {
			t.Fatalf("started %v right after Check (want [0.3.0], once)", started)
		}
	}
}
