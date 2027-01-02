package update

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/lu2000luk/kild/core/initsys"
)

// repairUnit takes two lines out of the server's service that an older installer
// wrote and that keep builds from working (initsys.UncoverProc). It runs while
// the server is stopped for the update anyway. No version of Kild needs them, so
// they stay out when the update goes back. An update that cannot do it goes on,
// and its log has the command.
func (u *Updater) repairUnit(ctx context.Context) {
	if !u.In.systemd() || u.In.Node {
		return
	}
	name := u.In.Name
	out, err := u.Sys.Systemctl(ctx, "show", name+".service", "--no-pager", "-p", "FragmentPath", "--value")
	file := strings.TrimSpace(out)
	if err != nil || file == "" {
		return
	}
	b, err := os.ReadFile(file) //nolint:gosec // systemd names it
	if err != nil {
		return
	}
	unit, had := initsys.UncoverProc(string(b))
	if !had {
		return
	}
	if err = replaceUnit(file, unit); err == nil {
		_, err = u.Sys.Systemctl(ctx, "daemon-reload")
	}
	if err != nil {
		u.logf(StepSwap, true, "Builds on this server cannot run commands (RUN), because an older installer made %s cover parts of /proc. The update could not change that (%v). Do it once by hand: %s",
			file, err, initsys.UncoverProcCommand(file, name))
		return
	}
	u.logf(StepSwap, false, "Took ProtectKernelTunables and ProtectKernelLogs out of %s: with them no build on this server could run a command", file)
	if out, err = u.Sys.Systemctl(ctx, "show", name+".service", "--no-pager", "-p", "ProtectKernelTunables", "-p", "ProtectKernelLogs", "--value"); err == nil && strings.Contains(out, "yes") {
		u.logf(StepSwap, true, "A setting of yours still covers parts of /proc, so builds on this server cannot run commands (RUN). Find it with: systemctl cat %s", name)
	}
}

// replaceUnit writes a unit file through a temporary one: a server whose service
// is half a file does not start again. A link is left alone, whoever made it
// keeps the file somewhere else.
func replaceUnit(file, unit string) error {
	fi, err := os.Lstat(file)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is a link to a file that something else looks after", file)
	}
	tmp := file + ".kild-tmp"                                                        // systemd reads no file with such an end
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, fi.Mode().Perm()) //nolint:gosec // beside the unit, where only root writes
	if err != nil {
		return err
	}
	if err = f.Chmod(fi.Mode().Perm()); err == nil { // sudo may bring a umask with which only root reads it
		_, err = f.WriteString(unit)
	}
	if serr := f.Sync(); err == nil {
		err = serr
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, file)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}
