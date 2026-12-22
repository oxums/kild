package main

// `kild update` in user mode updates the CLI binary itself (D177). Instance
// mode keeps the host updater in update.go. The release lookup, SHA256SUMS,
// the cosign check and the download (resumed, verified, disk-checked) are
// core/update's Source and Signer and core/helpers' Manager, the same code the
// host updater runs. Researched designs: gh and flyctl refuse to self-update a
// package-manager install and print that manager's command; rustup and deno
// upgrade swap the running binary by renaming it away first (Windows allows
// renaming a running .exe, not overwriting it); Caddy `caddy upgrade` keeps the
// old binary and checks the new one runs before the swap; gh's daily "new
// release" notice goes to stderr on a TTY only and never in CI.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/helpers"
	upd "github.com/lu2000luk/kild/core/update"
)

// installMethodFile sits next to a binary that an install script put there
// (install.sh --cli, install.ps1): {"method":"script","channel":..,"baseUrl":..}.
// It tells self-update the install is its own to replace, and where from.
const installMethodFile = ".kild-install.json"

type installMethod struct {
	Method  string `json:"method"` // script, or a package manager's name
	Channel string `json:"channel,omitempty"`
	BaseURL string `json:"baseUrl,omitempty"`
}

func readInstallMethod(binDir string) installMethod {
	var m installMethod
	if raw, err := os.ReadFile(filepath.Join(binDir, installMethodFile)); err == nil { //nolint:gosec // next to our own binary
		_ = json.Unmarshal(raw, &m)
	}
	return m
}

// cliSetting is a CLI setting: its environment twin, else cli.json
// "settings", else def. Keys: update.channel, cli.update_check,
// cli.update_check_interval.
func cliSetting(key, def string) string {
	if v := os.Getenv("KILD_" + strings.ToUpper(strings.NewReplacer(".", "_", "-", "_").Replace(key))); v != "" {
		return v
	}
	if cfg, err := loadConfig(); err == nil {
		if v := cfg.Settings[key]; v != "" {
			return v
		}
	}
	return def
}

// packageManager names the manager that owns exe and its upgrade command, or
// "" when self-update may replace it. exists stats a path (a parameter for tests).
func packageManager(exe string, m installMethod, exists func(string) bool) (name, cmd string) {
	byName := map[string]string{
		"winget": "winget upgrade kild",
		"scoop":  "scoop update kild",
		"brew":   "brew upgrade kild",
		"deb":    "sudo apt-get install --only-upgrade kild",
		"rpm":    "sudo dnf upgrade kild",
	}
	if m.Method == "script" {
		return "", ""
	}
	if c, ok := byName[m.Method]; ok {
		return m.Method, c
	}
	p := strings.ReplaceAll(strings.ToLower(exe), `\`, "/") // Windows paths too, on any OS
	switch {
	case strings.Contains(p, "/winget/packages/") || strings.Contains(p, "/microsoft/winget/links/"):
		return "winget", byName["winget"]
	case strings.Contains(p, "/scoop/apps/") || strings.Contains(p, "/scoop/shims/"):
		return "scoop", byName["scoop"]
	case strings.Contains(p, "/cellar/") || strings.Contains(p, "/homebrew/") || strings.Contains(p, "/linuxbrew/"):
		return "brew", byName["brew"]
	case strings.HasPrefix(p, "/nix/store/"):
		return "nix", "update it through your Nix configuration (nix profile upgrade, or your flake)"
	case p == "/usr/bin/kild" && exists("/var/lib/dpkg/info/kild.list"):
		return "deb", byName["deb"]
	case p == "/usr/bin/kild" && (exists("/var/lib/rpm") || exists("/usr/lib/sysimage/rpm")):
		return "rpm", byName["rpm"]
	}
	return "", ""
}

// releaseArchive is the archive self-update fetches: the same flavour as this
// binary. The full linux binary stays full; everything else is the client build.
func releaseArchive(version, goos, goarch string, slim bool) (archive, binary string) {
	if goos == "linux" && !slim {
		return upd.ArchiveName(version, goarch), "kild"
	}
	ext, bin := ".tar.gz", "kild"
	if goos == "windows" {
		ext, bin = ".zip", "kild.exe"
	}
	return "kild-cli_" + version + "_" + goos + "_" + goarch + ext, bin
}

// previousPath is the kept copy of the binary before the last self-update.
func previousPath(exe string) string {
	if strings.EqualFold(filepath.Ext(exe), ".exe") {
		return filepath.Join(filepath.Dir(exe), "kild.previous.exe")
	}
	return filepath.Join(filepath.Dir(exe), "kild.previous")
}

func selfExe() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", &cliError{What: "Can't find this kild binary", Why: err.Error(), Fix: "Reinstall the CLI:", Cmd: cliInstallCmd(), Code: "self_unknown"}
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return exe, nil
}

// cliInstallCmd is the one-line CLI install for this OS.
func cliInstallCmd() string {
	if runtime.GOOS == "windows" {
		return "irm https://cdn.lu2000luk.com/kild/install.ps1 | iex"
	}
	return "curl -fsSL https://cdn.lu2000luk.com/kild/install.sh | sh -s -- --cli"
}

// selfChannel: --channel, else update.channel, else the install's, else the
// running version's channel (a beta build follows beta), else stable.
func selfChannel(flag string, m installMethod) string {
	if flag != "" {
		return flag
	}
	if v := cliSetting("update.channel", m.Channel); v != "" {
		return v
	}
	if v, ok := upd.ParseVersion(currentVersion()); ok {
		return v.Channel()
	}
	return "stable"
}

func currentVersion() string { return strings.SplitN(versionString(), "+", 2)[0] }

// selfSource is core/update's Source; the install's base URL counts when
// KILD_UPDATE_BASE_URL is not set.
func selfSource(m installMethod) *upd.Source {
	src := upd.NewSource()
	if os.Getenv("KILD_UPDATE_BASE_URL") == "" && m.BaseURL != "" {
		src.Base = strings.TrimRight(m.BaseURL, "/")
	}
	return src
}

// selfCacheDir holds downloads and the notice state: <user cache>/kild.
func selfCacheDir() string {
	d, err := os.UserCacheDir()
	if err != nil {
		d = os.TempDir()
	}
	return filepath.Join(d, "kild")
}

// guardSelfUpdate refuses when self-update must not replace exe, with the fix.
func guardSelfUpdate(exe string, m installMethod) error {
	if name, cmd := packageManager(exe, m, func(p string) bool { _, err := os.Stat(p); return err == nil }); name != "" {
		e := &cliError{What: "kild was installed with " + name, Why: exe + " belongs to " + name + ", which would undo or fight a self-update.",
			Fix: "Update it with " + name + ":", Cmd: cmd, Code: "package_manager"}
		if name == "nix" {
			e.Fix, e.Cmd = upperFirst(cmd)+".", ""
		}
		return e
	}
	if r, err := detectMode(); err == nil {
		if r.Node != nil {
			r.Local = append(r.Local, *r.Node)
		}
		for _, in := range r.Local {
			if in.Bin != "" && sameFile(in.Bin, exe) {
				return &cliError{What: "This kild binary runs the local instance " + in.Name,
					Why: "Replacing it from user mode would skip the server's database copy, restart and rollback.",
					Fix: "Update the host, which updates this binary too:", Cmd: upd.SudoKild("update --mode instance"), Code: "instance_binary"}
			}
		}
	}
	return nil
}

func sameFile(a, b string) bool {
	sa, err1 := os.Stat(a)
	sb, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(sa, sb)
}

// writableDir checks that the binary's directory takes a new file.
func writableDir(dir string) error {
	f, err := os.CreateTemp(dir, ".kild-write-test-*")
	if err != nil {
		fix, cmd := "Run it as the user who installed kild, or with the rights to write there:", upd.SudoKild("update")
		if runtime.GOOS == "windows" {
			fix, cmd = "Reinstall the CLI in your own folder (no administrator needed):", cliInstallCmd()
		}
		return &cliError{What: "Can't write to " + dir, Why: err.Error(), Fix: fix, Cmd: cmd, Code: "permission"}
	}
	name := f.Name()
	_ = f.Close()
	return os.Remove(name)
}

type selfPlan struct {
	Version        string
	Channel        string
	Force          bool
	AllowDowngrade bool
	DryRun         bool
}

func runSelfUpdate(ctx context.Context, p selfPlan) error {
	exe, err := selfExe()
	if err != nil {
		return err
	}
	m := readInstallMethod(filepath.Dir(exe))
	if err := guardSelfUpdate(exe, m); err != nil {
		return err
	}
	if err := writableDir(filepath.Dir(exe)); err != nil {
		return err
	}
	if !flagJSON {
		stderr.brand("Update the kild CLI")
	}
	src, channel, cur := selfSource(m), selfChannel(p.Channel, m), currentVersion()
	ver := strings.TrimPrefix(p.Version, "v")
	if ver == "" {
		sp := stderr.spin("check", "Asking "+src.DownloadBase()+" for the newest "+channel+" release…")
		rel, err := src.Latest(ctx, channel)
		sp.end(gNone, "")
		if err != nil {
			return updErr(err)
		}
		ver = rel.Version
	}
	if err := compareSelf(cur, ver, p); err != nil {
		if errors.Is(err, errUpToDate) {
			if flagJSON {
				return printJSON(map[string]any{"updated": false, "version": cur, "channel": channel})
			}
			stderr.step("update", gOK, fmt.Sprintf("kild %s is the newest %s release", cur, channel))
			return nil
		}
		return err
	}

	archive, binName := releaseArchive(ver, runtime.GOOS, runtime.GOARCH, slimBuild)
	work := filepath.Join(selfCacheDir(), "self-update")
	dir := filepath.Join(work, "v"+ver)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return &cliError{What: "Can't create " + dir, Why: err.Error(), Fix: "Free disk space or fix the folder's permissions, then retry:", Cmd: "kild update", Code: "permission"}
	}
	sums, raw, err := src.Sums(ctx, ver)
	if err != nil {
		return updErr(err)
	}
	sum, ok := sums[archive]
	if !ok {
		return &cliError{What: "kild " + ver + " has no build for " + osName(runtime.GOOS) + " " + runtime.GOARCH,
			Why: "Its SHA256SUMS has no line for " + archive + ".", Fix: "Pick another version, or report the missing build:", Cmd: "kild update check", Code: "no_build"}
	}
	if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), raw, 0o600); err != nil {
		return err
	}
	if err := verifySums(ctx, src, ver, dir); err != nil {
		return err
	}

	url := src.Dir(ver) + "/" + archive
	sp := stderr.spin("download", "Downloading "+archive+"…")
	kind := helpers.TarGz
	if strings.HasSuffix(archive, ".zip") {
		kind = helpers.Zip
	}
	mgr := helpers.New(helpers.Options{DataDir: work, OS: runtime.GOOS, Arch: runtime.GOARCH,
		Manifest: &helpers.Manifest{Schema: 1, Helpers: []helpers.Helper{{Name: "kild", Version: ver,
			Platforms: map[string]helpers.Artifact{runtime.GOOS + "/" + runtime.GOARCH: {URL: url, SHA256: sum, Archive: kind, Files: []string{binName}}}}}},
		Progress: func(pr helpers.Progress) {
			if pr.Phase == helpers.PhaseDownload && pr.Total > 0 {
				sp.set(fmt.Sprintf("Downloading %s… %d%%", archive, pr.Done*100/pr.Total))
			}
		}})
	newBin, err := mgr.Ensure(ctx, "kild")
	sp.end(gNone, "")
	if err != nil {
		var he *helpers.Error
		if errors.As(err, &he) {
			return &cliError{What: upperFirst(he.What), Why: upperFirst(he.Why), Fix: upperFirst(he.Fix), Code: string(he.Code), err: err}
		}
		return err
	}
	stderr.step("verify", gOK, "sha256 "+sum[:16]+"… matches SHA256SUMS")
	got, err := (upd.Host{}).Version(ctx, newBin)
	if err != nil {
		return updErr(err)
	}
	if strings.SplitN(got, "+", 2)[0] != ver {
		return &cliError{What: "The downloaded kild reports version " + got, Why: "The release says " + ver + ".", Fix: "Retry later; if it repeats, report it.", Code: "version_mismatch"}
	}
	if p.DryRun {
		if flagJSON {
			return printJSON(map[string]any{"updated": false, "dryRun": true, "from": cur, "to": ver})
		}
		stderr.step("dry run", gOK, "kild "+ver+" downloaded and verified; nothing changed")
		return nil
	}
	if err := swapIn(exe, newBin); err != nil {
		return err
	}
	saveNoticeState(func(s *noticeState) { s.Latest, s.Channel = ver, channel })
	if flagJSON {
		return printJSON(map[string]any{"updated": true, "from": cur, "to": ver, "channel": channel, "previous": previousPath(exe)})
	}
	stderr.step("update", gOK, fmt.Sprintf("Updated kild %s → %s", cur, ver))
	stderr.step("", gNone, stderr.paint(rDim, "Changed your mind? ")+stderr.paint(rAccent, "kild update rollback"))
	return nil
}

var errUpToDate = errors.New("up to date")

func compareSelf(cur, ver string, p selfPlan) error {
	tv, ok := upd.ParseVersion(ver)
	if !ok {
		return &cliError{What: "Not a version: " + ver, Why: "Versions look like 0.4.2 or 0.5.0-beta.1.", Fix: "For example:", Cmd: "kild update --version 0.4.2", Code: "usage"}
	}
	cv, cok := upd.ParseVersion(cur)
	switch {
	case !cok && !p.Force:
		return &cliError{What: "This is a development build (" + cur + ")", Why: "Self-update would replace it with a release.",
			Fix: "Do it anyway:", Cmd: "kild update --force", Code: "dev_build"}
	case !cok:
		return nil
	case tv.Compare(cv) == 0 && !p.Force:
		return errUpToDate
	case tv.Compare(cv) < 0 && !p.AllowDowngrade:
		if p.Version == "" {
			return errUpToDate // the channel's newest is older (e.g. a beta build on stable)
		}
		return &cliError{What: "kild " + ver + " is older than this one (" + cur + ")", Why: "Self-update does not go back unless asked.",
			Fix: "Go back on purpose:", Cmd: "kild update --version " + ver + " --allow-downgrade", Code: "downgrade"}
	}
	return nil
}

// verifySums checks the SHA256SUMS signature next to it when the release has
// one (cosign; unchecked with a warning where cosign is not installed).
func verifySums(ctx context.Context, src *upd.Source, ver, dir string) error {
	for _, s := range []string{".sigstore.json", ".sig", ".pem"} {
		p := filepath.Join(dir, "SHA256SUMS"+s)
		_ = os.Remove(p)
		if b, err := fetchSmall(ctx, src, src.Dir(ver)+"/SHA256SUMS"+s); err == nil {
			_ = os.WriteFile(p, b, 0o600)
		}
	}
	res, err := upd.NewSigner().Verify(ctx, dir)
	if err != nil {
		return updErr(err)
	}
	if res.Verified {
		stderr.step("verify", gOK, "Signature verified (cosign)")
	} else if res.Warning != "" {
		stderr.step("verify", gWarn, upperFirst(res.Warning))
	}
	return nil
}

func fetchSmall(ctx context.Context, src *upd.Source, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	res, err := src.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, res.Status)
	}
	return io.ReadAll(io.LimitReader(res.Body, 1<<20))
}

// swapIn replaces exe with newBin, keeping the old one as previousPath(exe).
// The running binary is renamed away first: Windows allows renaming a running
// .exe but not overwriting it. Any failure puts the old binary back.
func swapIn(exe, newBin string) error {
	prev, staged := previousPath(exe), exe+".new"
	if err := copyExecutable(newBin, staged); err != nil {
		_ = os.Remove(staged)
		return &cliError{What: "Can't write the new kild next to the old one", Why: err.Error(), Fix: "Free disk space in " + filepath.Dir(exe) + ", then retry:", Cmd: "kild update", Code: "write_failed"}
	}
	if err := os.Remove(prev); err != nil && !errors.Is(err, os.ErrNotExist) {
		_ = os.Remove(staged)
		return &cliError{What: "Can't remove the old " + filepath.Base(prev), Why: err.Error(), Fix: "Close other kild windows (one may still run it), delete " + prev + ", then retry:", Cmd: "kild update", Code: "write_failed"}
	}
	if err := os.Rename(exe, prev); err != nil {
		_ = os.Remove(staged)
		return &cliError{What: "Can't move the running kild aside", Why: err.Error(), Fix: "Close other programs using " + exe + ", then retry:", Cmd: "kild update", Code: "write_failed"}
	}
	if err := os.Rename(staged, exe); err != nil {
		if rerr := os.Rename(prev, exe); rerr != nil {
			return &cliError{What: "The update failed halfway", Why: err.Error() + "; putting the old binary back also failed: " + rerr.Error(),
				Fix: "Rename " + prev + " back to " + filepath.Base(exe) + " by hand, or reinstall:", Cmd: cliInstallCmd(), Code: "write_failed"}
		}
		_ = os.Remove(staged)
		return &cliError{What: "Can't put the new kild in place", Why: err.Error() + " (the old one is back)", Fix: "Retry:", Cmd: "kild update", Code: "write_failed"}
	}
	return nil
}

func copyExecutable(src, dst string) error {
	in, err := os.Open(src) //nolint:gosec // our verified download
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755) //nolint:gosec // binaries are executable
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// runSelfRollback swaps the binary with the copy kept by the last update.
func runSelfRollback(ctx context.Context) error {
	exe, err := selfExe()
	if err != nil {
		return err
	}
	if err := guardSelfUpdate(exe, readInstallMethod(filepath.Dir(exe))); err != nil {
		return err
	}
	prev := previousPath(exe)
	if _, err := os.Stat(prev); err != nil {
		return &cliError{What: "There is no previous version to go back to", Why: prev + " does not exist: kild update keeps one only after it updated.",
			Fix: "Install a version on purpose:", Cmd: "kild update --version <version> --allow-downgrade", Code: "no_previous"}
	}
	old, err := (upd.Host{}).Version(ctx, prev)
	if err != nil {
		return updErr(err)
	}
	cur := currentVersion()
	// Three renames: the running binary aside, the previous one in, then the
	// running one becomes the new previous (a second rollback rolls forward).
	tmp := exe + ".rollback"
	_ = os.Remove(tmp)
	if err := os.Rename(exe, tmp); err != nil {
		return &cliError{What: "Can't move the running kild aside", Why: err.Error(), Fix: "Close other programs using " + exe + ", then retry:", Cmd: "kild update rollback", Code: "write_failed"}
	}
	if err := os.Rename(prev, exe); err != nil {
		_ = os.Rename(tmp, exe)
		return &cliError{What: "Can't put the previous kild back", Why: err.Error(), Fix: "Retry:", Cmd: "kild update rollback", Code: "write_failed"}
	}
	if err := os.Rename(tmp, prev); err != nil {
		stderr.step("rollback", gWarn, "Rolled back, but "+tmp+" could not become "+filepath.Base(prev)+": "+err.Error())
	}
	if flagJSON {
		return printJSON(map[string]any{"rolledBack": true, "from": cur, "to": old})
	}
	stderr.step("rollback", gOK, fmt.Sprintf("Back on kild %s (was %s); kild update rollback again returns to %s", old, cur, cur))
	return nil
}

// runSelfCheck is `kild update check` in user mode.
func runSelfCheck(ctx context.Context, channelFlag string) error {
	exe, err := selfExe()
	if err != nil {
		return err
	}
	m := readInstallMethod(filepath.Dir(exe))
	src, channel, cur := selfSource(m), selfChannel(channelFlag, m), currentVersion()
	if !flagJSON {
		stderr.brand("Update check")
	}
	sp := stderr.spin("check", "Asking "+src.DownloadBase()+" for the newest "+channel+" release…")
	rel, err := src.Latest(ctx, channel)
	sp.end(gNone, "")
	if err != nil {
		return updErr(err)
	}
	saveNoticeState(func(s *noticeState) { s.CheckedAt, s.Latest, s.Channel = time.Now(), rel.Version, channel })
	tv, _ := upd.ParseVersion(rel.Version)
	cv, cok := upd.ParseVersion(cur)
	newer := cok && tv.Compare(cv) > 0
	if flagJSON {
		return printJSON(map[string]any{"current": cur, "channel": channel, "latest": rel, "available": newer, "updateCommand": selfUpdateCmd(exe, m)})
	}
	switch {
	case !cok:
		stderr.step("check", gWarn, fmt.Sprintf("This is a development build (%s); the newest %s release is %s", cur, channel, rel.Version))
	case newer:
		stderr.step("check", gActive, fmt.Sprintf("kild %s is available (you run %s, %s channel)", rel.Version, cur, channel))
		if rel.Notes != "" {
			stderr.panel("What's new in "+rel.Version, notesLines(rel.Notes, 12))
		}
		stderr.step("next", gNone, stderr.paint(rAccent, selfUpdateCmd(exe, m)))
	default:
		stderr.step("check", gOK, fmt.Sprintf("kild %s is the newest %s release", cur, channel))
	}
	return nil
}

// selfUpdateCmd is the command that updates this binary.
func selfUpdateCmd(exe string, m installMethod) string {
	if _, cmd := packageManager(exe, m, func(p string) bool { _, err := os.Stat(p); return err == nil }); cmd != "" {
		return cmd
	}
	if !inUserMode() {
		return upd.SudoKild("update")
	}
	return "kild update"
}

// ---- the daily "new version" notice ----

// noticeState is <user cache>/kild/update-check.json.
type noticeState struct {
	CheckedAt  time.Time `json:"checkedAt"`
	NotifiedAt time.Time `json:"notifiedAt"`
	Channel    string    `json:"channel"`
	Latest     string    `json:"latest"`
}

func noticePath() string { return filepath.Join(selfCacheDir(), "update-check.json") }

func loadNoticeState() noticeState {
	var s noticeState
	if raw, err := os.ReadFile(noticePath()); err == nil {
		_ = json.Unmarshal(raw, &s)
	}
	return s
}

func saveNoticeState(change func(*noticeState)) {
	s := loadNoticeState()
	change(&s)
	raw, _ := json.Marshal(s)
	if os.MkdirAll(filepath.Dir(noticePath()), 0o700) == nil {
		tmp := noticePath() + "." + strconv.Itoa(os.Getpid())
		if os.WriteFile(tmp, raw, 0o600) == nil {
			_ = os.Rename(tmp, noticePath())
		}
	}
}

// noticeWanted: a person at a terminal, not CI, not --json, the setting on, a
// release build, and not a command that updates or completes.
func noticeWanted(args []string) bool {
	if flagJSON || !stderr.tty || os.Getenv("CI") != "" {
		return false
	}
	if on, err := strconv.ParseBool(cliSetting("cli.update_check", "true")); err == nil && !on {
		return false
	}
	if _, ok := upd.ParseVersion(currentVersion()); !ok {
		return false
	}
	for _, a := range args {
		if a == "update" || a == "completion" || a == "install" || strings.HasPrefix(a, "__complete") {
			return false
		}
	}
	return true
}

func noticeInterval() time.Duration {
	d, err := time.ParseDuration(cliSetting("cli.update_check_interval", "24h"))
	if err != nil || d <= 0 {
		return 24 * time.Hour
	}
	return d
}

var noticeOn bool

func init() {
	// Before a command runs: refresh the cached newest version in the
	// background when it is older than cli.update_check_interval. The attempt
	// time is saved first, so an offline machine tries once per interval.
	cobra.OnInitialize(func() {
		if noticeOn = noticeWanted(os.Args[1:]); !noticeOn {
			return
		}
		s := loadNoticeState()
		if time.Since(s.CheckedAt) < noticeInterval() {
			return
		}
		saveNoticeState(func(s *noticeState) { s.CheckedAt = time.Now() })
		go func() {
			exe, _ := selfExe()
			m := readInstallMethod(filepath.Dir(exe))
			channel := selfChannel("", m)
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if rel, err := selfSource(m).Latest(ctx, channel); err == nil {
				saveNoticeState(func(s *noticeState) { s.Latest, s.Channel = rel.Version, channel })
			}
		}()
	})
	// After it ran: one stderr line, at most once per interval.
	cobra.OnFinalize(func() {
		if !noticeOn {
			return
		}
		s := loadNoticeState()
		lv, ok1 := upd.ParseVersion(s.Latest)
		cv, ok2 := upd.ParseVersion(currentVersion())
		if !ok1 || !ok2 || lv.Compare(cv) <= 0 || time.Since(s.NotifiedAt) < noticeInterval() {
			return
		}
		saveNoticeState(func(s *noticeState) { s.NotifiedAt = time.Now() })
		exe, _ := selfExe()
		stderr.step("update", gActive, fmt.Sprintf("kild %s is available (you run %s): ", s.Latest, cv.String())+
			stderr.paint(rAccent, selfUpdateCmd(exe, readInstallMethod(filepath.Dir(exe)))))
	})
}
