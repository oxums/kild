package update

import (
	"os"
	"path/filepath"
	"strings"
)

// SudoKild is the command that runs this kild with sudo, e.g. SudoKild("update").
// sudo searches its own secure_path, not the caller's PATH, and Fedora and RHEL
// leave /usr/local/bin (install.sh's default) out of it ("sudo: kild: command
// not found"), so a binary outside the directories every secure_path has is
// named by its full path.
func SudoKild(args string) string { return sudoKild(executable(), args) }

func executable() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return exe
}

func sudoKild(exe, args string) string {
	switch filepath.ToSlash(filepath.Dir(exe)) {
	case "", ".", "/usr/bin", "/bin", "/usr/sbin", "/sbin":
		return strings.TrimSpace("sudo kild " + args)
	}
	exe = filepath.ToSlash(exe)
	if strings.ContainsAny(exe, " '\"$`\\") {
		exe = "'" + strings.ReplaceAll(exe, "'", `'\''`) + "'"
	}
	return strings.TrimSpace("sudo " + exe + " " + args)
}
