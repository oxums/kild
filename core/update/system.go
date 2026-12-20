package update

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/initsys"
)

// System is everything the updater does to the host, so tests can fake it.
type System interface {
	Systemctl(ctx context.Context, args ...string) (string, error)
	// Run runs a command of another init system (initsys.Argv) and returns its output.
	Run(ctx context.Context, argv ...string) (string, error)
	// Alive reports whether the kild process recorded in pidFile runs, and its pid.
	Alive(pidFile string) (int, bool)
	// Health asks the server on port for /v1/health and returns its version.
	Health(ctx context.Context, port int) (string, error)
	// Version runs `bin version` and returns the version it prints.
	Version(ctx context.Context, bin string) (string, error)
	FreeSpace(path string) (uint64, error)
	IsRoot() bool
	OS() string
	Owner(user string) (uid, gid int, err error)
}

// Host is the real System.
type Host struct{}

func (h Host) Systemctl(ctx context.Context, args ...string) (string, error) {
	return h.Run(ctx, append([]string{"systemctl"}, args...)...)
}

func (Host) Run(ctx context.Context, argv ...string) (string, error) {
	var out, errb bytes.Buffer
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // the init system's own tools
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = strings.TrimSpace(out.String())
		}
		return out.String(), fmt.Errorf("%s: %w: %s", strings.Join(argv, " "), err, msg)
	}
	return out.String(), nil
}

func (Host) Alive(pidFile string) (int, bool) { return initsys.Alive(pidFile) }

func (Host) Health(ctx context.Context, port int) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/v1/health", port), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	var h struct{ Status, Version string }
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK || h.Status != "ok" {
		return "", fmt.Errorf("health answered %s (status %q)", resp.Status, h.Status)
	}
	return h.Version, nil
}

func (Host) Version(ctx context.Context, bin string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "version").CombinedOutput() //nolint:gosec // our own binary
	s := strings.TrimSpace(string(out))
	if err != nil {
		why := s
		switch {
		case strings.Contains(s, "xec format") || strings.Contains(err.Error(), "exec format"):
			why = "it is built for another CPU or OS (this host is linux/" + runtime.GOARCH + ")"
		case strings.Contains(err.Error(), "permission denied"):
			why = "it cannot be executed: the directory is likely mounted noexec"
		case why == "":
			why = err.Error()
		}
		return "", &Error{Code: CodeBadBinary, Err: err, What: "the new kild binary does not run", Why: why,
			Fix: "use the linux/" + runtime.GOARCH + " build; with a noexec work directory set KILD_UPDATE_WORK_DIR to one that allows exec"}
	}
	// "kild 0.2.0+abc1234 (2026-12-13)"
	f := strings.Fields(s)
	if len(f) < 2 || f[0] != "kild" {
		return "", &Error{Code: CodeBadBinary, What: bin + " is not a kild binary", Why: "`version` printed " + strings.SplitN(s, "\n", 2)[0],
			Fix: "use the kild_<version>_linux_<arch>.tar.gz file from a release"}
	}
	return f[1], nil
}

func (Host) IsRoot() bool { return os.Geteuid() == 0 }
func (Host) OS() string   { return runtime.GOOS }

func (Host) FreeSpace(path string) (uint64, error) { return freeSpace(path) }
