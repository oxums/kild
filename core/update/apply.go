package update

import (
	"archive/tar"
	"compress/gzip"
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
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/helpers"
)

// Updater applies and rolls back updates of one install. It runs as root
// (`sudo kild update`, or the <name>-update.service oneshot the dashboard
// triggers; under OpenRC, runit and SysVinit the <name>-update watcher, see Watch). Design and sources: docs/14-dev-release.md › Upgrades.
//
// An update: resolve the version → download SHA256SUMS, verify its signature
// → download the archive and check its sha256 → stage the new binary and run
// it once → stop the server and copy the database (the backup point) → swap
// the binary, keeping the old one as kild.previous → start the server and wait
// for /v1/health to report the new version → restart the agent and watch it
// stay up → done. A failure after the swap rolls back automatically.
//
// The server goes first, then the agent: the control plane is upgraded before
// the nodes, as k3s and the Kubernetes version-skew policy require (an agent
// may lag the server, never lead it). Workloads keep running throughout: the
// agent's unit uses KillMode=process, and the other init systems signal only
// the agent's own process.
type Updater struct {
	In      Install
	Sys     System
	Source  *Source
	Signer  Signer
	Arch    string
	OnState func(*State) // progress, for the CLI
	Now     func() time.Time

	data   *dataDir
	cfg    *config.Resolver
	rec    Record
	st     *State
	unlock func()
}

// Plan says what to install.
type Plan struct {
	Version        string // "": the newest release on Channel
	Channel        string
	File           string // a local release archive or binary (offline hosts)
	SHA256         string // File's expected sha256 when no SHA256SUMS sits next to it
	AllowDowngrade bool
	Force          bool // reinstall the same version, or update a development build
	DryRun         bool // resolve, download and verify, change nothing
	RequestedBy    string
	Request        *Request
}

// Open checks the host, finds the install called name and takes the update
// lock. Close releases it.
func Open(ctx context.Context, sys System, name string, req *Request) (*Updater, error) {
	if sys.OS() != "linux" {
		return nil, &Error{Code: CodeNotLinux, What: "kild updates itself only on Linux",
			Why: "this is " + sys.OS() + "; Kild servers run on Linux (Windows builds are for development)",
			Fix: "on a development machine rebuild instead: just build"}
	}
	if !sys.IsRoot() {
		return nil, &Error{Code: CodeNotRoot, What: "updating kild needs root",
			Why: "it replaces the root-owned binary and restarts system services",
			Fix: "run it with sudo: " + SudoKild("update") + "   (or use Settings › Updates in the dashboard)"}
	}
	in, err := Discover(ctx, sys, name)
	if err != nil {
		return nil, err
	}
	u := &Updater{In: in, Sys: sys, Source: NewSource(), Signer: NewSigner(), Arch: runtime.GOARCH, Now: time.Now, cfg: runConfig(req)}
	if err := os.MkdirAll(in.WorkDir, 0o700); err != nil {
		return nil, fsErr("creating the work directory", in.WorkDir, err)
	}
	if u.unlock, err = lockFile(filepath.Join(in.WorkDir, "lock")); err != nil {
		return nil, err
	}
	uid, gid, err := sys.Owner(in.User)
	if err != nil {
		u.unlock()
		return nil, &Error{Code: CodeNotInstalled, Err: err, What: "the service user " + in.User + " does not exist",
			Why: "the " + in.Name + " service runs as it", Fix: "rerun the installer to recreate it: sh install.sh --name " + in.Name}
	}
	if u.data, err = openDataDir(in.DataDir, uid, gid); err != nil {
		u.unlock()
		return nil, err
	}
	if u.rec, err = loadRecord(in.WorkDir); err != nil {
		u.Close()
		return nil, fsErr("reading the updater state", filepath.Join(in.WorkDir, "state.json"), err)
	}
	return u, nil
}

// Close releases the lock.
func (u *Updater) Close() {
	if u.data != nil {
		_ = u.data.Close()
	}
	if u.unlock != nil {
		u.unlock()
	}
}

// Record is the current run and history.
func (u *Updater) Record() Record { return u.rec }

// TakeRequest reads and removes the dashboard's request; nil when there is none.
func (u *Updater) TakeRequest() (*Request, error) {
	b, err := u.data.read(requestFile, 64<<10)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	_ = u.data.remove(requestFile) // taken: a bad request must not retrigger the path unit
	if err != nil {
		return nil, fsErr("reading the update request", filepath.Join(u.In.DataDir, requestFile), err)
	}
	var r Request
	if err := json.Unmarshal(b, &r); err != nil || (r.Action != "update" && r.Action != "rollback") {
		return nil, &Error{Code: CodeBadRequest, What: "the dashboard's update request is not valid", Why: fmt.Sprint(err),
			Fix: "start the update again from Settings › Updates, or run: sudo kild update"}
	}
	if r.Version != "" {
		if _, ok := ParseVersion(r.Version); !ok {
			return nil, &Error{Code: CodeBadRequest, What: "the requested version " + r.Version + " is not a version",
				Fix: "start the update again from Settings › Updates"}
		}
	}
	u.cfg = runConfig(&r)
	return &r, nil
}

// ---- run bookkeeping ----

func (u *Updater) begin(action, from, to, by string) {
	now := u.Now().UTC()
	u.st = &State{ID: domain.NewID("upd"), Action: action, From: from, To: to, Step: StepPreflight, Phase: PhaseRunning,
		PID: os.Getpid(), RequestedBy: by, StartedAt: now, UpdatedAt: now, Log: []LogLine{}}
	u.rec.Run = u.st
	u.save()
}

func (u *Updater) logf(step Step, warn bool, format string, a ...any) {
	u.st.Step = step
	u.st.Log = append(u.st.Log, LogLine{At: u.Now().UTC(), Step: step, Msg: fmt.Sprintf(format, a...), Warn: warn})
	u.save()
}

// save writes the root copy and the server's mirror. Failing to mirror only
// costs the dashboard its progress view, so it is not fatal.
func (u *Updater) save() {
	if u.st != nil {
		u.st.UpdatedAt = u.Now().UTC()
	}
	_ = saveRecord(u.In.WorkDir, u.rec)
	if u.data != nil && u.data.mkdir(dirName, 0o750) == nil {
		_ = u.data.writeJSON(statusFile, u.rec)
	}
	if u.OnState != nil && u.st != nil {
		u.OnState(u.st)
	}
}

func (u *Updater) finish(phase Phase, e *Error) *State {
	st := u.st
	st.Phase, st.Error, st.FinishedAt = phase, e, u.Now().UTC()
	if phase == PhaseDone {
		st.Step = StepDone
	}
	st.Progress = nil
	u.rec.History = append([]Summary{st.summary()}, u.rec.History...)
	if len(u.rec.History) > historyMax {
		u.rec.History = u.rec.History[:historyMax]
	}
	u.save()
	return st
}

// fail ends a run that stopped before the swap: nothing stays changed, and a
// server stopped for the backup is started again.
func (u *Updater) fail(ctx context.Context, err error) (*State, error) {
	e := AsError(err)
	if u.st.ServerStopped {
		if _, serr := u.ctl(ctx, "start", u.In.Name); serr == nil {
			u.logf(u.st.Step, false, "Started %s again on kild %s", u.In.Name, u.st.From)
		}
	}
	return u.finish(PhaseFailed, e), e
}

func (u *Updater) installed(ctx context.Context) (string, error) {
	v, err := u.Sys.Version(ctx, u.In.Bin)
	if err != nil {
		return "", &Error{Code: CodeNotInstalled, Err: err, What: "the installed kild at " + u.In.Bin + " does not run", Why: err.Error(),
			Fix: "reinstall it: sh install.sh --name " + u.In.Name + " --force"}
	}
	return stripBuild(v), nil
}

func stripBuild(v string) string { s, _, _ := strings.Cut(v, "+"); return s }

// ---- recovery of an interrupted run ----

// Recover finishes a run that was killed (power loss, OOM, Ctrl+C): before
// the swap nothing changed, so the server is started again; after it, the
// installed binary decides — the new one is health-checked and kept or
// rolled back, the old one means the swap never happened.
func (u *Updater) Recover(ctx context.Context) {
	r := u.rec.Run
	if r == nil || r.Phase != PhaseRunning || r.PID == os.Getpid() {
		return
	}
	u.st = r
	u.logf(r.Step, true, "A previous %s (process %d) stopped during %q at %s; finishing it now", r.Action, r.PID, r.Step, r.UpdatedAt.Format(time.RFC3339))
	r.PID = os.Getpid()
	interrupted := &Error{Code: CodeInterrupted, What: "the previous " + r.Action + " was interrupted during " + string(r.Step),
		Why: "the process stopped before it finished (killed, out of memory or a reboot)", Fix: "nothing was lost; retry: sudo kild update"}
	sha, _ := fileSHA(u.In.Bin)
	if r.Action == "update" && stepIndex(r.Step) >= stepIndex(StepSwap) && sha != "" && sha == r.NewSHA {
		if err := u.verifyNew(ctx, r.To); err != nil {
			_, _ = u.rollback(ctx, err)
			return
		}
		u.logf(StepDone, false, "kild %s is healthy: the interrupted update is complete", r.To)
		u.finish(PhaseDone, nil)
		return
	}
	if r.ServerStopped || stepIndex(r.Step) >= stepIndex(StepSwap) {
		_, _ = u.ctl(ctx, "reset-failed", u.In.Name)
		_, _ = u.ctl(ctx, "start", u.In.Name)
		if err := u.waitHealth(ctx, ""); err == nil {
			u.logf(r.Step, false, "%s is running again", u.In.Name)
		}
	}
	u.finish(PhaseFailed, interrupted)
}

var stepOrder = []Step{StepPreflight, StepDownload, StepVerify, StepStage, StepBackup, StepSwap, StepServer, StepAgent, StepRollback, StepDone}

func stepIndex(s Step) int { return slices.Index(stepOrder, s) }

// ---- apply ----

// Apply installs p's version. A CodeUpToDate error means there was nothing to do.
func (u *Updater) Apply(ctx context.Context, p Plan) (*State, error) {
	u.Recover(ctx)
	cur, err := u.installed(ctx)
	if err != nil {
		return nil, err
	}
	u.begin("update", cur, p.Version, p.RequestedBy)
	cfg := u.cfg

	// resolve + download + verify
	var newBin, ver string
	if p.File != "" {
		u.logf(StepDownload, false, "Using the local file %s", p.File)
		newBin, ver, err = u.local(ctx, p)
	} else {
		newBin, ver, err = u.fetch(ctx, p, cur)
	}
	if err != nil {
		return u.fail(ctx, err)
	}
	u.st.To = ver
	if err := u.compare(cur, ver, p); err != nil {
		return u.fail(ctx, err)
	}

	// stage
	u.logf(StepStage, false, "Staging kild %s next to %s", ver, u.In.Bin)
	if err := u.diskCheck(cfg); err != nil {
		return u.fail(ctx, err)
	}
	staged := filepath.Join(u.In.BinDir(), ".kild.new")
	if err := copyBin(newBin, staged); err != nil {
		return u.fail(ctx, fsErr("staging the new binary", staged, err))
	}
	got, err := u.Sys.Version(ctx, staged)
	if err != nil {
		_ = os.Remove(staged)
		return u.fail(ctx, err)
	}
	if stripBuild(got) != ver {
		_ = os.Remove(staged)
		return u.fail(ctx, &Error{Code: CodeBadBinary, What: "the release says " + ver + " but its binary reports " + got,
			Why: "the archive does not hold the version it is named after", Fix: "report it; pick another version: sudo kild update --version <version>"})
	}
	u.st.OldSHA, _ = fileSHA(u.In.Bin)
	u.st.NewSHA, _ = fileSHA(staged)
	if p.DryRun {
		_ = os.Remove(staged)
		u.logf(StepDone, false, "Dry run: kild %s is downloaded and verified; nothing was changed", ver)
		return u.finish(PhaseDone, nil), nil
	}

	// backup point
	u.logf(StepBackup, false, "Stopping %s for a consistent database copy (workloads keep running)", u.In.Name)
	if u.active(ctx, u.In.Name) {
		if _, err := u.ctl(ctx, "stop", u.In.Name); err != nil {
			_ = os.Remove(staged)
			return u.fail(ctx, &Error{Code: CodeIO, Err: err, What: "could not stop " + u.In.Name, Why: err.Error(),
				Fix: "check it: " + u.In.Init.Hint("status", u.In.Name) + "; then retry: sudo kild update"})
		}
		u.st.ServerStopped = true
	}
	snap, err := u.snapshot(cur, "")
	if err != nil {
		_ = os.Remove(staged)
		return u.fail(ctx, err)
	}
	u.st.Snapshot = snap
	if snap != "" {
		u.logf(StepBackup, false, "Database copy: %s", filepath.Join(u.In.DataDir, snap))
	} else {
		u.logf(StepBackup, false, "No database yet: nothing to copy")
	}

	// swap
	u.logf(StepSwap, false, "Replacing %s (kild %s kept as %s)", u.In.Bin, cur, u.In.Previous())
	// The older kild.previous waits aside until the new version is healthy, so a
	// failed update that rolls back still leaves the earlier rollback target.
	keep := u.In.Previous() + ".keep"
	_ = os.Remove(keep)
	if err := os.Rename(u.In.Previous(), keep); err != nil && !errors.Is(err, fs.ErrNotExist) {
		_ = os.Remove(staged)
		return u.fail(ctx, fsErr("setting the previous binary aside", u.In.Previous(), err))
	}
	if err := copyBin(u.In.Bin, u.In.Previous()); err != nil {
		_ = os.Remove(staged)
		_ = os.Rename(keep, u.In.Previous())
		return u.fail(ctx, fsErr("keeping the previous binary", u.In.Previous(), err))
	}
	if err := os.Rename(staged, u.In.Bin); err != nil {
		_ = os.Remove(staged)
		return u.fail(ctx, fsErr("replacing the binary", u.In.Bin, err))
	}
	u.save()
	u.repairUnit(ctx)

	if err := u.verifyNew(ctx, ver); err != nil {
		return u.rollback(ctx, err)
	}
	_ = os.Remove(keep)
	u.Prune(cfg, cur, ver)
	u.logf(StepDone, false, "kild %s is installed and healthy", ver)
	return u.finish(PhaseDone, nil), nil
}

// fetch resolves the version and downloads and verifies it.
func (u *Updater) fetch(ctx context.Context, p Plan, cur string) (string, string, error) {
	ver := strings.TrimPrefix(p.Version, "v")
	if ver == "" {
		ch := p.Channel
		if ch == "" {
			ch = "stable"
		}
		u.logf(StepDownload, false, "Looking for the newest %s release at %s", ch, u.Source.DownloadBase())
		rel, err := u.Source.Latest(ctx, ch)
		if err != nil {
			return "", "", err
		}
		ver = rel.Version
	}
	u.st.To = ver
	if err := u.compare(cur, ver, p); err != nil {
		return "", "", err // before downloading anything
	}
	dir := filepath.Join(u.In.WorkDir, "v"+ver)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", fsErr("creating "+dir, dir, err)
	}
	u.logf(StepVerify, false, "Fetching SHA256SUMS for kild %s", ver)
	sums, raw, err := u.Source.Sums(ctx, ver)
	if err != nil {
		return "", "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), raw, 0o600); err != nil {
		return "", "", fsErr("saving SHA256SUMS", dir, err)
	}
	for _, s := range []string{".sigstore.json", ".sig", ".pem"} {
		_ = os.Remove(filepath.Join(dir, "SHA256SUMS"+s))
		if b, err := u.Source.fetch(ctx, u.Source.Dir(ver)+"/SHA256SUMS"+s, 1<<20); err == nil {
			_ = os.WriteFile(filepath.Join(dir, "SHA256SUMS"+s), b, 0o600)
		}
	}
	if err := u.verifySig(ctx, dir); err != nil {
		return "", "", err
	}
	archive := ArchiveName(ver, u.Arch)
	sum, ok := sums[archive]
	if !ok {
		return "", "", &Error{Code: CodeChecksum, What: "kild " + ver + " has no build for linux/" + u.Arch + " (its SHA256SUMS has no line for " + archive + "). Nothing was changed: the installed version keeps running",
			Why: "the release was made without this architecture, or the checksum list belongs to another release",
			Fix: "wait for the next release, pick another version (kild update check), or check update.base_url"}
	}
	url := u.Source.Dir(ver) + "/" + archive
	u.logf(StepDownload, false, "Downloading %s", url)
	var last time.Time
	m := helpers.New(helpers.Options{DataDir: u.In.WorkDir, OS: "linux", Arch: u.Arch,
		Manifest: &helpers.Manifest{Schema: 1, Helpers: []helpers.Helper{{Name: "kild", Version: ver,
			Platforms: map[string]helpers.Artifact{"linux/" + u.Arch: {URL: url, SHA256: sum, Archive: helpers.TarGz, Files: []string{"kild"}}}}}},
		Progress: func(pr helpers.Progress) {
			if pr.Phase == helpers.PhaseDownload && time.Since(last) > 500*time.Millisecond {
				last = time.Now()
				u.st.Progress = &Progress{Done: pr.Done, Total: pr.Total}
				u.save()
			}
		}})
	bin, err := m.Ensure(ctx, "kild")
	u.st.Progress = nil
	if err != nil {
		return "", "", fromHelpers(err, url)
	}
	u.logf(StepVerify, false, "sha256 %s… matches SHA256SUMS", sum[:16])
	return bin, ver, nil
}

func (u *Updater) verifySig(ctx context.Context, dir string) error {
	res, err := u.Signer.Verify(ctx, dir)
	if err != nil {
		return err
	}
	switch {
	case res.Verified:
		u.st.Signature = "verified"
		u.logf(StepVerify, false, "Signature verified (cosign)")
	case u.Signer.Mode == "off":
		u.st.Signature = "off"
		u.logf(StepVerify, true, "%s", res.Warning)
	default:
		u.st.Signature = "unchecked"
		u.logf(StepVerify, true, "%s", res.Warning)
	}
	return nil
}

// local verifies an archive or binary given with --file.
func (u *Updater) local(ctx context.Context, p Plan) (string, string, error) {
	f, err := filepath.Abs(p.File)
	if err != nil {
		return "", "", err
	}
	if _, err := os.Stat(f); err != nil {
		return "", "", &Error{Code: CodeBadRequest, Err: err, What: "no file at " + f,
			Why: "--file must point to a kild_<version>_linux_<arch>.tar.gz or a kild binary", Fix: "check the path: ls -l " + f}
	}
	sum, err := fileSHA(f)
	if err != nil {
		return "", "", fsErr("reading "+f, f, err)
	}
	sumsPath := filepath.Join(filepath.Dir(f), "SHA256SUMS")
	switch {
	case p.SHA256 != "":
		if !strings.EqualFold(p.SHA256, sum) {
			return "", "", checksumErr(f, p.SHA256, sum)
		}
		u.logf(StepVerify, false, "sha256 matches --sha256")
	case exists(sumsPath):
		raw, err := os.ReadFile(sumsPath) //nolint:gosec // given by root
		if err != nil {
			return "", "", fsErr("reading "+sumsPath, sumsPath, err)
		}
		want, ok := ParseSums(raw)[filepath.Base(f)]
		if !ok {
			return "", "", &Error{Code: CodeChecksum, What: "SHA256SUMS next to the file has no line for " + filepath.Base(f),
				Why: "the checksum list belongs to another release, or the file was renamed", Fix: "pass the hash: sudo kild update --file " + f + " --sha256 <sha256>"}
		}
		if want != sum {
			return "", "", checksumErr(f, want, sum)
		}
		u.logf(StepVerify, false, "sha256 matches SHA256SUMS next to it")
		if err := u.verifySig(ctx, filepath.Dir(f)); err != nil {
			return "", "", err
		}
	default:
		if u.Signer.Mode == "require" {
			return "", "", &Error{Code: CodeSignatureNeeded, What: "cannot verify " + f, Why: "update.signature=require needs SHA256SUMS and its signature next to the file",
				Fix: "put the release's SHA256SUMS and SHA256SUMS.sigstore.json next to it"}
		}
		u.st.Signature = "unchecked"
		u.logf(StepVerify, true, "Not verified: no SHA256SUMS next to %s and no --sha256 (you vouch for this file)", filepath.Base(f))
	}
	dir := filepath.Join(u.In.WorkDir, "local-"+sum[:12])
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", fsErr("creating "+dir, dir, err)
	}
	bin := filepath.Join(dir, "kild")
	if strings.HasSuffix(f, ".tar.gz") || strings.HasSuffix(f, ".tgz") {
		err = extractKild(f, bin)
	} else {
		err = copyBin(f, bin)
	}
	if err != nil {
		return "", "", err
	}
	v, err := u.Sys.Version(ctx, bin)
	if err != nil {
		return "", "", err
	}
	return bin, stripBuild(v), nil
}

func checksumErr(f, want, got string) *Error {
	return &Error{Code: CodeChecksum, What: "checksum mismatch for " + filepath.Base(f) + ": it is not the published file",
		Why: "expected sha256 " + want + ", got " + got + " (a truncated copy, a different release, or tampering)",
		Fix: "copy the file again and compare: sha256sum " + f}
}

// compare refuses no-op updates, downgrades and development builds unless asked.
func (u *Updater) compare(cur, ver string, p Plan) error {
	tv, ok := ParseVersion(ver)
	if !ok && !p.Force {
		return &Error{Code: CodeBadBinary, What: ver + " is not a release version", Why: "only release builds can be compared and updated to",
			Fix: "install a release, or insist: sudo kild update --file <file> --force"}
	}
	cv, cok := ParseVersion(cur)
	if !cok && !p.Force {
		return &Error{Code: CodeDevBuild, What: "the installed kild is a development build (" + cur + ")",
			Why: "its version cannot be compared with releases", Fix: "replace it anyway: sudo kild update --force --version " + ver}
	}
	if !ok || !cok {
		return nil
	}
	switch c := tv.Compare(cv); {
	case c == 0 && !p.Force:
		return &Error{Code: CodeUpToDate, What: "kild " + cur + " is already installed", Why: "it is the newest release on this channel",
			Fix: "nothing to do; reinstall it with: sudo kild update --force"}
	case c < 0 && !p.AllowDowngrade:
		return &Error{Code: CodeDowngrade, What: "kild " + ver + " is older than the installed " + cur,
			Why: "an older kild may not understand data a newer one wrote, so downgrades are refused",
			Fix: "go back to the version before the last update instead: sudo kild update rollback. To downgrade anyway (a database copy is taken first): sudo kild update --version " + ver + " --allow-downgrade"}
	}
	return nil
}

// diskCheck makes sure the binary copies and the database copy fit.
func (u *Updater) diskCheck(cfg *config.Resolver) error {
	head := uint64(SetDiskHeadroom.Get(cfg, config.Instance)) //nolint:gosec // range-checked setting
	binSize := uint64(0)
	if fi, err := os.Stat(u.In.Bin); err == nil {
		binSize = uint64(fi.Size()) //nolint:gosec // file sizes are positive
	}
	dbSize := uint64(u.data.size("kild.db") + u.data.size("kild.db-wal")) //nolint:gosec // file sizes are positive
	for _, c := range []struct {
		dir  string
		need uint64
		what string
	}{{u.In.BinDir(), 2*binSize + head, "the new binary and the kept copy"}, {u.In.DataDir, dbSize + head, "the database copy"}} {
		free, err := u.Sys.FreeSpace(c.dir)
		if err != nil || free >= c.need {
			continue
		}
		return &Error{Code: CodeDiskFull, What: "not enough disk space to update",
			Why: fmt.Sprintf("%s need %s on the disk holding %s, which has %s free (update.disk.headroom keeps %s spare)", c.what,
				helpers.HumanBytes(int64(c.need)), c.dir, helpers.HumanBytes(int64(free)), helpers.HumanBytes(int64(head))), //nolint:gosec // sizes are far below 2^63
			Fix: "free space (journalctl --vacuum-size=200M; old copies: sudo kild update prune; df -h " + c.dir + "), then retry: sudo kild update"}
	}
	return nil
}

// snapshot copies kild.db (and its WAL) to backups/kild-<ver>-<time><suffix>.db.
func (u *Updater) snapshot(ver, suffix string) (string, error) {
	if !u.data.exists("kild.db") {
		return "", nil
	}
	if err := u.data.mkdir(backupDir, 0o700); err != nil {
		return "", &Error{Code: CodeBackup, Err: err, What: "could not create the backup directory", Why: err.Error(), Fix: "check " + u.In.DataDir + ", then retry: sudo kild update"}
	}
	name := path.Join(backupDir, fmt.Sprintf("kild-%s-%s%s.db", ver, u.Now().UTC().Format("20060102T150405Z"), suffix))
	for _, ext := range []string{"", "-wal", "-shm"} {
		if ext != "" && !u.data.exists("kild.db"+ext) {
			continue
		}
		if err := u.data.copyFile("kild.db"+ext, name+ext, 0o600); err != nil {
			e := fsErr("copying the database", filepath.Join(u.In.DataDir, "kild.db"+ext), err)
			e.Code, e.What = CodeBackup, "the database copy failed, so nothing was changed: "+e.What
			for _, x := range []string{"", "-wal", "-shm"} {
				_ = u.data.remove(name + x)
			}
			return "", e
		}
	}
	return name, nil
}

// restore puts snapshot rel back as kild.db.
func (u *Updater) restore(rel string) error {
	for _, ext := range []string{"-wal", "-shm"} {
		if err := u.data.remove("kild.db" + ext); err != nil {
			return err
		}
	}
	for _, ext := range []string{"", "-wal", "-shm"} {
		if ext != "" && !u.data.exists(rel+ext) {
			continue
		}
		if err := u.data.copyFile(rel+ext, "kild.db"+ext, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// verifyNew starts the server on the new binary, then restarts the agent.
func (u *Updater) verifyNew(ctx context.Context, ver string) error {
	u.logf(StepServer, false, "Starting %s on kild %s", u.In.Name, ver)
	_, _ = u.ctl(ctx, "reset-failed", u.In.Name)
	if _, err := u.ctl(ctx, "start", u.In.Name); err != nil {
		return &Error{Code: CodeIO, Err: err, What: u.In.Init.Label() + " could not start " + u.In.Name, Why: err.Error()}
	}
	if err := u.waitHealth(ctx, ver); err != nil {
		return err
	}
	u.st.ServerHealthy = true
	if u.In.Node {
		u.logf(StepAgent, false, "%s is running on kild %s", u.In.Name, ver)
		return nil
	}
	u.logf(StepServer, false, "Healthy: kild %s answers on :%d", ver, u.In.Port)
	if !u.In.Agent {
		u.logf(StepAgent, false, "No agent unit on this host: skipped")
		return nil
	}
	before := u.agentMark(ctx, true)
	u.logf(StepAgent, false, "Restarting %s on kild %s (workloads keep running)", u.In.AgentUnit(), ver)
	if _, err := u.ctl(ctx, "restart", u.In.AgentUnit()); err != nil {
		return &Error{Code: CodeIO, Err: err, What: u.In.Init.Label() + " could not restart " + u.In.AgentUnit(), Why: err.Error()}
	}
	u.st.AgentRestart = true
	if !u.In.systemd() {
		before = u.agentMark(ctx, false)
	}
	settle := SetAgentSettle.Get(u.cfg, config.Instance)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(settle):
	}
	if why := u.agentUnsettled(ctx, before); why != "" {
		return &Error{Code: CodeIO, What: u.In.AgentUnit() + " did not stay up on kild " + ver,
			Why: "after " + settle.String() + " " + why, Fix: "read why: " + u.In.Init.Logs(u.In.AgentUnit(), 50)}
	}
	u.logf(StepAgent, false, "%s is running on kild %s", u.In.AgentUnit(), ver)
	return nil
}

// waitHealth polls /v1/health until it reports want ("": any version), the
// unit fails, or update.health.timeout passes.
func (u *Updater) waitHealth(ctx context.Context, want string) error {
	if u.In.Node {
		return u.waitNode(ctx, want)
	}
	timeout := SetHealthTimeout.Get(u.cfg, config.Instance)
	deadline := u.Now().Add(timeout)
	var last string
	for {
		v, err := u.Sys.Health(ctx, u.In.Port)
		switch {
		case err == nil && (want == "" || stripBuild(v) == want):
			return nil
		case err == nil:
			last = "it reports version " + v + ", expected " + want
		default:
			last = err.Error()
		}
		if u.failed(ctx, u.In.Name) {
			return &Error{Code: CodeIO, What: "kild " + want + " crashed on start", Why: u.In.Name + ".service failed (" + last + ")",
				Fix: "read why: " + u.In.Init.Logs(u.In.Name, 100)}
		}
		if !u.Now().Before(deadline) {
			return &Error{Code: CodeIO, What: "kild " + want + " did not become healthy within " + timeout.String(), Why: last,
				Fix: "read why: " + u.In.Init.Logs(u.In.Name, 100) + "; a slow host can wait longer: KILD_UPDATE_HEALTH_TIMEOUT=180s"}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// waitNode is waitHealth on a machine without a server: nothing answers a health
// check there, so the agent has to stay up for update.agent.settle instead.
func (u *Updater) waitNode(ctx context.Context, want string) error {
	settle := SetAgentSettle.Get(u.cfg, config.Instance)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(settle):
	}
	if !u.active(ctx, u.In.Name) {
		return &Error{Code: CodeIO, What: u.In.Name + " did not stay up on kild " + want, Why: "it is not running " + settle.String() + " after its start",
			Fix: "read why: " + u.In.Init.Logs(u.In.Name, 50)}
	}
	return nil
}

// rollback puts the previous binary back after a failed verifyNew.
func (u *Updater) rollback(ctx context.Context, cause error) (*State, error) {
	c := AsError(cause)
	st := u.st
	u.logf(StepRollback, true, "%s: rolling back to kild %s", c.What, st.From)
	_, _ = u.ctl(ctx, "stop", u.In.Name)
	if err := copyBin(u.In.Previous(), u.In.Bin); err != nil {
		e := fsErr("restoring the previous binary", u.In.Bin, err)
		e.Code, e.What = CodeRollbackFailed, "the update failed and the previous binary could not be put back: "+e.What
		e.Fix = "put it back by hand: sudo cp -p " + u.In.Previous() + " " + u.In.Bin + " && " + u.In.Init.Restart(u.In.Name)
		return u.finish(PhaseFailed, e), e
	}
	if _, err := os.Stat(u.In.Previous() + ".keep"); err == nil {
		_ = os.Rename(u.In.Previous()+".keep", u.In.Previous()) // the rollback target from before this run
	}
	if !st.ServerHealthy && st.Snapshot != "" && SetRestoreDB.Get(u.cfg, config.Instance) {
		if err := u.restore(st.Snapshot); err != nil {
			u.logf(StepRollback, true, "Could not restore the database copy %s: %v (the previous version reads the new schema)", st.Snapshot, err)
		} else {
			u.logf(StepRollback, false, "Database restored from %s", st.Snapshot)
		}
	}
	if st.AgentRestart {
		_, _ = u.ctl(ctx, "restart", u.In.AgentUnit())
	}
	_, _ = u.ctl(ctx, "reset-failed", u.In.Name)
	_, _ = u.ctl(ctx, "start", u.In.Name)
	if err := u.waitHealth(ctx, st.From); err != nil {
		e := &Error{Code: CodeRollbackFailed, Err: err, What: "the update to " + st.To + " failed and kild " + st.From + " does not start either",
			Why: "both versions failed the health check, so the cause is likely the host or the data, not the binary (" + AsError(err).Why + ")",
			Fix: "read the logs (" + u.In.Init.Logs(u.In.Name, 100) + "); to put the pre-update database back: " + u.In.Init.Hint("stop", u.In.Name) +
				" && sudo cp -p " + filepath.Join(u.In.DataDir, st.Snapshot) + " " + filepath.Join(u.In.DataDir, "kild.db") + " && " + u.In.Init.Hint("start", u.In.Name)}
		return u.finish(PhaseFailed, e), e
	}
	u.logf(StepRollback, false, "kild %s is back and healthy", st.From)
	e := &Error{Code: CodeRolledBack, Err: cause, What: "the update to " + st.To + " failed, so kild " + st.From + " is back",
		Why: c.What + ": " + c.Why, Fix: "nothing was lost. Read why (" + u.In.Init.Logs(u.In.Name, 100) + "), report it, and retry later: sudo kild update"}
	return u.finish(PhaseRolledBack, e), e
}

// ---- manual rollback ----

// Rollback swaps kild.previous and the installed binary (so a second rollback
// rolls forward again). restoreDB also puts back the database copy taken
// before the last update, after copying the current database aside.
func (u *Updater) Rollback(ctx context.Context, restoreDB bool, by string) (*State, error) {
	u.Recover(ctx)
	if _, err := os.Stat(u.In.Previous()); err != nil {
		return nil, &Error{Code: CodeNoPrevious, What: "there is no previous version to roll back to",
			Why: u.In.Previous() + " does not exist (no update has been installed on this host yet)", Fix: "install a specific version instead: sudo kild update --version <version> --allow-downgrade"}
	}
	cur, err := u.installed(ctx)
	if err != nil {
		return nil, err
	}
	prev, err := u.Sys.Version(ctx, u.In.Previous())
	if err != nil {
		return nil, err
	}
	prev = stripBuild(prev)
	if a, _ := fileSHA(u.In.Bin); a != "" {
		if b, _ := fileSHA(u.In.Previous()); a == b {
			return nil, &Error{Code: CodeNoPrevious, What: "there is no other version to roll back to",
				Why: u.In.Previous() + " is the same build as the running kild " + cur, Fix: "install a specific version instead: sudo kild update --version <version> --allow-downgrade"}
		}
	}
	u.begin("rollback", cur, prev, by)
	var snap string
	if restoreDB {
		for _, h := range u.rec.History {
			if h.Action == "update" && h.Phase == PhaseDone && h.To == cur && h.From == prev {
				snap = h.Snapshot
				break
			}
		}
		if snap == "" {
			return u.fail(ctx, &Error{Code: CodeNoPrevious, What: "no database copy from before the update to " + cur + " was found",
				Why: "the updater's history has no copy for it (made by an older installer, or pruned)", Fix: "roll back the binary only: sudo kild update rollback"})
		}
	}
	u.logf(StepBackup, false, "Stopping %s", u.In.Name)
	_, _ = u.ctl(ctx, "stop", u.In.Name)
	u.st.ServerStopped = true
	if restoreDB {
		aside, err := u.snapshot(cur, "-before-rollback")
		if err != nil {
			return u.fail(ctx, err)
		}
		u.logf(StepBackup, false, "Current database copied to %s", aside)
	}
	u.logf(StepSwap, false, "Swapping kild %s and kild %s", cur, prev)
	if err := swapFiles(u.In.Bin, u.In.Previous()); err != nil {
		return u.fail(ctx, fsErr("swapping the binaries", u.In.Bin, err))
	}
	if restoreDB {
		if err := u.restore(snap); err != nil {
			_ = swapFiles(u.In.Bin, u.In.Previous())
			return u.fail(ctx, fsErr("restoring the database copy", filepath.Join(u.In.DataDir, snap), err))
		}
		u.logf(StepSwap, false, "Database restored from %s", snap)
	}
	if err := u.verifyNew(ctx, prev); err != nil {
		c := AsError(err)
		u.logf(StepRollback, true, "%s: putting kild %s back", c.What, cur)
		_, _ = u.ctl(ctx, "stop", u.In.Name)
		_ = swapFiles(u.In.Bin, u.In.Previous())
		_, _ = u.ctl(ctx, "restart", u.In.AgentUnit())
		_, _ = u.ctl(ctx, "reset-failed", u.In.Name)
		_, _ = u.ctl(ctx, "start", u.In.Name)
		e := &Error{Code: CodeRolledBack, Err: err, What: "kild " + prev + " did not start, so kild " + cur + " is back", Why: c.What + ": " + c.Why,
			Fix: "read why: " + u.In.Init.Logs(u.In.Name, 100)}
		return u.finish(PhaseRolledBack, e), e
	}
	u.logf(StepDone, false, "kild %s is back and healthy (kild %s kept as %s)", prev, cur, u.In.Previous())
	return u.finish(PhaseDone, nil), nil
}

// ---- cleanup ----

// Prune removes cached downloads of versions not in keep and all but the
// newest update.backups.keep database copies. It returns what it removed.
func (u *Updater) Prune(cfg *config.Resolver, keep ...string) []string {
	var removed []string
	for _, pat := range []string{filepath.Join(u.In.WorkDir, "v*"), filepath.Join(u.In.WorkDir, "helpers", "kild", "*"), filepath.Join(u.In.WorkDir, "local-*")} {
		matches, _ := filepath.Glob(pat)
		for _, m := range matches {
			v := strings.TrimPrefix(filepath.Base(m), "v")
			if slices.Contains(keep, v) {
				continue
			}
			if os.RemoveAll(m) == nil {
				removed = append(removed, m)
			}
		}
	}
	d, err := u.data.root.Open(backupDir)
	if err != nil {
		return removed
	}
	entries, _ := d.ReadDir(-1)
	_ = d.Close()
	type snap struct {
		name string
		mod  time.Time
	}
	var snaps []snap
	for _, e := range entries {
		n := e.Name()
		if !strings.HasPrefix(n, "kild-") || !strings.HasSuffix(n, ".db") || !e.Type().IsRegular() {
			continue
		}
		if fi, err := e.Info(); err == nil {
			snaps = append(snaps, snap{n, fi.ModTime()})
		}
	}
	sort.Slice(snaps, func(i, j int) bool { return snaps[i].mod.After(snaps[j].mod) })
	n := SetKeepBackups.Get(cfg, config.Instance)
	for i, s := range snaps {
		rel := path.Join(backupDir, s.name)
		if i < n || (u.st != nil && rel == u.st.Snapshot) {
			continue
		}
		for _, ext := range []string{"", "-wal", "-shm"} {
			_ = u.data.remove(rel + ext)
		}
		removed = append(removed, filepath.Join(u.In.DataDir, rel))
	}
	return removed
}

// ---- files ----

// copyBin copies src to dst through a temp file renamed into place (0755).
func copyBin(src, dst string) error {
	in, err := os.Open(src) //nolint:gosec // root-owned paths
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	tmp := dst + "." + strconv.Itoa(os.Getpid()) + ".tmp"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755) //nolint:gosec // binaries are world-executable
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if serr := out.Sync(); err == nil {
		err = serr
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// swapFiles exchanges a and b.
func swapFiles(a, b string) error {
	tmp := a + ".swap"
	if err := copyBin(a, tmp); err != nil {
		return err
	}
	if err := os.Rename(b, a); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, b)
}

func fileSHA(p string) (string, error) {
	f, err := os.Open(p) //nolint:gosec // root-owned paths
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// extractKild takes the kild binary from a release archive.
func extractKild(archive, dst string) error {
	bad := func(why string) error {
		return &Error{Code: CodeBadBinary, What: filepath.Base(archive) + " is not a usable kild release archive", Why: why,
			Fix: "use the kild_<version>_linux_<arch>.tar.gz file from a release"}
	}
	f, err := os.Open(archive) //nolint:gosec // given by root
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return bad(err.Error())
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return bad("it has no kild binary at its root")
		}
		if err != nil {
			return bad(err.Error())
		}
		if strings.TrimPrefix(h.Name, "./") != "kild" {
			continue
		}
		if h.Typeflag != tar.TypeReg || h.Size > 1<<30 {
			return bad("its kild entry is not a regular file of a sane size")
		}
		tmp := dst + ".tmp"
		out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755) //nolint:gosec // binaries are world-executable
		if err != nil {
			return err
		}
		_, err = io.Copy(out, io.LimitReader(tr, h.Size))
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			_ = os.Remove(tmp)
			return err
		}
		return os.Rename(tmp, dst)
	}
}
