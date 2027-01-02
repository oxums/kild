package initsys

import "strings"

// Older installers gave the server two settings that cover parts of /proc, and
// where parts are covered the kernel gives a build step no /proc of its own, so
// every RUN failed (D415). These lines are the installer's, letter for letter: what
// somebody wrote another way, or into a drop-in, is a decision of theirs.
const unitHead = "# Kild server:"

var coversProc = []string{"ProtectKernelTunables=yes", "ProtectKernelLogs=yes"}

// UncoverProc is the systemd unit of a server without those lines. had: it is
// one of install.sh, and they were in it.
func UncoverProc(unit string) (_ string, had bool) {
	if !strings.HasPrefix(unit, unitHead) {
		return unit, false
	}
	var out strings.Builder
	for line := range strings.Lines(unit) {
		if l := strings.TrimRight(line, "\r\n"); l == coversProc[0] || l == coversProc[1] {
			had = true
			continue
		}
		out.WriteString(line)
	}
	return out.String(), had
}

// UncoverProcCommand does the same by hand, also where the unit is a link, and
// restarts the server name with it.
func UncoverProcCommand(file, name string) string {
	return `sudo sed -i --follow-symlinks '/^ProtectKernel\(Tunables\|Logs\)=yes$/d' ` + file + " && sudo systemctl daemon-reload && sudo systemctl restart " + name
}
