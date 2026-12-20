package update

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/initsys"
)

// Service control (D194). Under systemd it is systemctl, call for call what it
// was before other init systems were supported. Under OpenRC, runit and
// SysVinit start, stop and restart go through initsys.Argv, and "is it
// running" is the pid file the service's launcher writes before it execs
// kild, the same for all three, so no status output is parsed.

// ctl runs verb (start, stop, restart, reset-failed) on unit.
func (u *Updater) ctl(ctx context.Context, verb, unit string) (string, error) {
	if u.In.systemd() {
		return u.Sys.Systemctl(ctx, verb, unit)
	}
	if verb == "reset-failed" {
		return "", nil // only systemd keeps a failed state to clear
	}
	return u.Sys.Run(ctx, u.In.Init.Argv(verb, unit, u.In.SvcDir)...)
}

func (u *Updater) active(ctx context.Context, unit string) bool {
	if u.In.systemd() {
		out, _ := u.Sys.Systemctl(ctx, "is-active", unit)
		return strings.TrimSpace(out) == "active"
	}
	_, ok := u.Sys.Alive(initsys.PIDFile(unit))
	return ok
}

// failed: systemd gave up on unit. The other init systems restart forever
// (or, SysVinit's loop, every few seconds), so there the health timeout decides.
func (u *Updater) failed(ctx context.Context, unit string) bool {
	if !u.In.systemd() {
		return false
	}
	out, _ := u.Sys.Systemctl(ctx, "show", unit, "-p", "ActiveState", "--value")
	return strings.TrimSpace(out) == "failed"
}

// agentMark is what must not change while the agent settles: systemd's
// restart counter, read before the restart; elsewhere the pid of the process
// the restart started, read after it (the launcher writes it within
// milliseconds; wait is how long to give it).
func (u *Updater) agentMark(ctx context.Context, beforeRestart bool) string {
	if u.In.systemd() {
		out, _ := u.Sys.Systemctl(ctx, "show", u.In.AgentUnit(), "-p", "NRestarts", "--value")
		return out
	}
	if beforeRestart {
		return ""
	}
	for range 20 {
		if pid, ok := u.Sys.Alive(initsys.PIDFile(u.In.AgentUnit())); ok {
			return strconv.Itoa(pid)
		}
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(100 * time.Millisecond):
		}
	}
	return ""
}

// agentUnsettled says why the agent did not stay up since mark, "" when it did.
func (u *Updater) agentUnsettled(ctx context.Context, mark string) string {
	if !u.In.systemd() {
		pid, ok := u.Sys.Alive(initsys.PIDFile(u.In.AgentUnit()))
		switch {
		case !ok:
			return "it is not running"
		case strconv.Itoa(pid) != mark:
			return fmt.Sprintf("it was restarted by %s (pid %s, now %d)", u.In.Init.Label(), cmpOr(mark, "unknown"), pid)
		}
		return ""
	}
	out, _ := u.Sys.Systemctl(ctx, "show", u.In.AgentUnit(), "-p", "ActiveState", "-p", "NRestarts")
	props := map[string]string{}
	for line := range strings.SplitSeq(out, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			props[k] = v
		}
	}
	if props["ActiveState"] != "active" || strings.TrimSpace(props["NRestarts"]) != strings.TrimSpace(mark) {
		return fmt.Sprintf("it is %q and restarted %s times (was %s)", props["ActiveState"], props["NRestarts"], strings.TrimSpace(mark))
	}
	return ""
}

func cmpOr(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// RequestPath is the file the server writes to ask root for an update.
func RequestPath(dataDir string) string {
	return filepath.Join(dataDir, filepath.FromSlash(requestFile))
}

// Watch stands in for systemd's path unit under OpenRC, runit and SysVinit
// (the <name>-update service runs `kild update apply --request --watch` as
// root): whenever the dashboard's request file exists it calls apply, then
// removes the file, so a run that died before taking the request is not
// repeated forever. It polls (update.watch.interval): inotify would save a
// stat every two seconds and cost a dependency on the kernel's watch limits.
// It returns when ctx ends.
func Watch(ctx context.Context, dataDir string, apply func()) error {
	req := RequestPath(dataDir)
	every := SetWatchInterval.Get(trustedConfig(), config.Instance)
	for {
		if _, err := os.Lstat(req); err == nil {
			apply()
			_ = os.Remove(req)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(every):
		}
	}
}
