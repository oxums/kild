package victoria

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lu2000luk/kild/core/helpers"
)

// binary is one Victoria program o/victoria runs.
type binary struct {
	name    string // "victoria-logs", also its name in core/helpers
	repo    string // GitHub repository under VictoriaMetrics
	exe     string // the file inside the tarball
	version string
	sha256  string // of the tarball; "" = use the pinned one
}

// release is an archive a Kild release trusted, and the program in it ("" when
// core/helpers installed it, which keeps the program's checksum itself).
type release struct{ archive, program string }

// released are the builds o/victoria downloaded itself, before core/helpers
// did it (D378): the program a server has from then is used as long as its
// checksum matches, so nobody downloads it again.
//
// A server keeps the versions it was set up with (they are in the component's
// settings), and core/helpers/manifest.json pins only the newest. So the
// archives of every pinned version are here too, and none is ever removed:
// TestPinnedIsReleased fails when a raised version was not added.
var released = map[string]release{
	"victoria-logs-linux-amd64-v1.56.0.tar.gz":       {"6b6dd5d6a19ea0402d1919a5326061b17203612b6d393574c4458920d179a69f", "9e4f12c107b9efa3a513493985f9ed4906d78f3e4e6d5387224b7a14415027eb"},
	"victoria-logs-linux-arm64-v1.56.0.tar.gz":       {"1d710c5b883408179bc849cfa9e34438de7655ed5e9760b1171aa050f7c8eb3e", "293f85ec3a1c317b7c616e6c80dc05d99768786b15b04c657294a1f589d76c2b"},
	"victoria-logs-linux-riscv64-v1.56.0.tar.gz":     {"9787100aec8325c10d381b6ee0e6ba555b8b7f7d9c007e9dfb90530ccc479c8c", ""},
	"victoria-metrics-linux-amd64-v1.158.0.tar.gz":   {"e79ed8a7f4c83d5ec11f14e701120ed79d6724a8d613b82c3bcc1505edb0c311", "5018ff8b29c76a9cb798ddee9d0e7f191679c2b41498973039252a10381e2737"},
	"victoria-metrics-linux-arm64-v1.158.0.tar.gz":   {"e3ae7b253a1b949e3e37c8eec70b97e7d767e9a09974a83b28e2ec72381729aa", "b7351f0d95384ff09e1865777d18c25054578755c9caa83196583775c0f35bf9"},
	"victoria-metrics-linux-riscv64-v1.158.0.tar.gz": {"048e437688888d82345cd6868da11305b67ca9eb4920cf0d4e05d9627b8311fc", ""},
	"victoria-traces-linux-amd64-v0.13.0.tar.gz":     {"789e006d076f3c8b99de7bb1d0277024a7db776db0294d1c27fcc5422d98c4bc", "8e17299c9917c0fecb0e3dcd965156ccd220352f8ae314acd83389b7b0167cd5"},
	"victoria-traces-linux-arm64-v0.13.0.tar.gz":     {"210bc863666865ba9a4ff0a19901318042da0c474d248fec69ca71c07b1e5f7a", "ad366eb01e24afaea3e0de704d25f3b5ba83d87b8a467e6b34a9827d65664fbb"},
	"victoria-traces-linux-riscv64-v0.13.0.tar.gz":   {"25b8dbc9d174c26a6678eee7fbd3bfff6573577aeeec1c44f055b03cf7c6b069", ""},
}

// programs are what o/victoria runs, by the settings c.
func programs(c *Config) (logs, metrics, traces binary) {
	return binary{name: "victoria-logs", repo: "VictoriaLogs", exe: "victoria-logs-prod", version: c.LogsVersion, sha256: c.LogsSha256},
		binary{name: "victoria-metrics", repo: "VictoriaMetrics", exe: "victoria-metrics-prod", version: c.MetricsVersion, sha256: c.MetricsSha256},
		binary{name: "victoria-traces", repo: "VictoriaTraces", exe: "victoria-traces-prod", version: c.TracesVersion, sha256: c.TracesSha256}
}

// platformError says why this host cannot run the stores ("" = it can): one of
// them has no build for it, and the settings c name none either.
func platformError(m *helpers.Manager, c *Config) string {
	var missing []string
	for _, b := range []struct {
		name, sum string
		off       bool
	}{{"victoria-logs", c.LogsSha256, false}, {"victoria-metrics", c.MetricsSha256, false}, {"victoria-traces", c.TracesSha256, !c.Traces}} {
		if !b.off && b.sum == "" && !m.Supports(b.name) {
			missing = append(missing, b.name)
		}
	}
	if len(missing) == 0 {
		return ""
	}
	host := m.Platform()
	if !strings.HasPrefix(host, "linux/") {
		return "o/victoria runs VictoriaLogs and VictoriaMetrics on Linux; this host is " + host + ". Use o/fake for development on this machine."
	}
	return "o/victoria cannot run on this server: there is no " + host + " build of " + strings.Join(missing, ", ") + ". " +
		"Kild runs without it, and then keeps no logs, metrics and traces. If you have builds of your own, name each in helpers." + strings.Join(missing, ".url, helpers.") + ".url, with the .version and .sha256 next to it."
}

// installer finds the programs, and downloads what is missing through
// core/helpers. progress is shown in health while it runs.
type installer struct {
	m        *helpers.Manager
	dir      string // where earlier releases kept them, and a version of the admin's own is kept
	ownDir   bool   // binDir is set: everything is kept there
	urlTmpl  string // {repo} {version} {asset}
	timeout  time.Duration
	log      *slog.Logger
	progress atomic.Value // string
}

func (in *installer) platform() (goos, arch string) {
	goos, arch, _ = strings.Cut(in.m.Platform(), "/")
	return goos, arch
}

func (in *installer) asset(b binary) string {
	goos, arch := in.platform()
	return fmt.Sprintf("%s-%s-%s-%s.tar.gz", b.name, goos, arch, b.version)
}

// path is where earlier releases put a program: one directory per version.
func (in *installer) path(b binary) string {
	goos, arch := in.platform()
	return filepath.Join(in.dir, fmt.Sprintf("%s-%s-%s-%s", b.name, b.version, goos, arch), b.exe)
}

// kept is the program an earlier release of Kild (or the admin) put into
// binDir, "" when there is none to use.
func (in *installer) kept(b binary) string {
	p := in.path(b)
	st, err := os.Stat(p)
	if err != nil || !st.Mode().IsRegular() || runtime.GOOS != "windows" && st.Mode()&0o111 == 0 {
		return ""
	}
	known, ok := released[in.asset(b)]
	if !ok || known.program == "" || b.sha256 != "" && b.sha256 != known.archive {
		return p // a version of the admin's own: checked when it was downloaded, or put there by hand
	}
	sum, err := fileSum(p)
	if err == nil && sum == known.program {
		return p
	}
	in.log.Warn("not using a program that an earlier release downloaded: it is not the released one any more, so it is downloaded again", "file", p, "sha256", sum, "want", known.program, "err", err)
	return ""
}

func fileSum(p string) (string, error) {
	f, err := os.Open(p) //nolint:gosec // our own directory
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }() // read side
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// manager is where b comes from: core/helpers as it is, or the build the
// component's own version, checksum and address settings name.
func (in *installer) manager(b binary) (*helpers.Manager, error) {
	pin, _ := in.m.Manifest().Get(b.name)
	art, pinned := pin.Platforms[in.m.Platform()]
	pinned = pinned && b.version == "v"+pin.Version
	if b.version == "v"+pin.Version && b.sha256 == "" && in.urlTmpl == defaultURL {
		if in.ownDir {
			return in.m.In(in.dir), nil
		}
		return in.m, nil
	}
	sum := b.sha256
	switch {
	case sum != "":
		sum = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(sum)), "sha256:")
	case pinned:
		sum = art.SHA256
	default:
		sum = released[in.asset(b)].archive
	}
	at := in.m.In(in.dir)
	if b.sha256 == "" && !in.ownDir && in.urlTmpl == defaultURL {
		at = in.m // a version an earlier release pinned: its program is with the other helpers
	}
	setting := strings.TrimPrefix(b.name, "victoria-")
	if sum == "" {
		return nil, fmt.Errorf("%s is not pinned in this Kild release, so its checksum is unknown: set the %sSha256 setting to the sha256 listed in %s_checksums.txt of that release (or pick the default version)",
			in.asset(b), setting, strings.TrimSuffix(in.asset(b), ".tar.gz"))
	}
	own, err := at.With(helpers.Helper{Name: b.name, Version: strings.TrimPrefix(b.version, "v"), ChecksumSource: "component settings",
		Platforms: map[string]helpers.Artifact{in.m.Platform(): {
			URL:    strings.NewReplacer("{repo}", b.repo, "{version}", b.version, "{asset}", in.asset(b)).Replace(in.urlTmpl),
			SHA256: sum, Archive: helpers.TarGz, Files: []string{b.exe}}}})
	if err != nil {
		return nil, fmt.Errorf("the settings %sVersion, %sSha256 and downloadURL name no usable download of %s: %w", setting, setting, b.name, err)
	}
	return own, nil
}

// ensure returns the program's path, downloading and verifying it first if needed.
func (in *installer) ensure(ctx context.Context, b binary) (string, error) {
	if p := in.kept(b); p != "" {
		return p, nil
	}
	m, err := in.manager(b)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(helpers.WithProgress(ctx, in.show), in.timeout)
	defer cancel()
	p, err := m.Ensure(ctx, b.name)
	if errors.Is(err, context.DeadlineExceeded) {
		return "", fmt.Errorf("downloading %s %s took longer than downloadTimeoutSeconds (%s). What it got is kept, and the next start goes on from there: restart the component, or raise downloadTimeoutSeconds", b.name, b.version, in.timeout)
	}
	return p, err
}

// show turns a download's progress into the sentence health shows.
func (in *installer) show(p helpers.Progress) {
	what := p.Helper + " " + p.Version
	switch p.Phase {
	case helpers.PhaseWaiting:
		in.progress.Store("waiting for another Kild process that is downloading " + what)
	case helpers.PhaseDownload:
		if p.Total > 0 {
			in.progress.Store(fmt.Sprintf("downloading %s %d%%", what, p.Done*100/p.Total))
		} else {
			in.progress.Store(fmt.Sprintf("downloading %s %d MB", what, p.Done>>20))
		}
	case helpers.PhaseRetry:
		in.progress.Store(fmt.Sprintf("downloading %s: trying again in %s (%v)", what, p.Wait.Round(time.Second), p.Err))
	case helpers.PhaseVerify, helpers.PhaseExtract:
		in.progress.Store("unpacking " + what)
	}
}
