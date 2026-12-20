package update

import (
	"errors"
	"io/fs"
	"strings"
	"syscall"

	"github.com/lu2000luk/kild/core/helpers"

	"github.com/lu2000luk/kild/core/initsys"
)

// Code names a failure. Stable: the API, the CLI and the dashboard match on it.
type Code string

const (
	CodeNotLinux        Code = "not_linux"
	CodeNotRoot         Code = "not_root"
	CodeNoSystemd       Code = "no_systemd"
	CodeNotInstalled    Code = "not_installed"
	CodeDevBuild        Code = "dev_build"
	CodeBusy            Code = "update_running"
	CodeInterrupted     Code = "interrupted"
	CodeUpToDate        Code = "up_to_date"
	CodeDowngrade       Code = "downgrade"
	CodeNoRelease       Code = "no_release"
	CodeHeld            Code = "held" // every newer stable release is younger than update.stable_delay
	CodeNetwork         Code = "network"
	CodeChecksum        Code = "checksum_mismatch"
	CodeSignature       Code = "signature_invalid"
	CodeSignatureNeeded Code = "signature_missing"
	CodeBadBinary       Code = "binary_broken"
	CodeDiskFull        Code = "disk_full"
	CodePermission      Code = "permission_denied"
	CodeBackup          Code = "backup_failed"
	CodeRolledBack      Code = "rolled_back"
	CodeRollbackFailed  Code = "rollback_failed"
	CodeNoPrevious      Code = "no_previous"
	CodeNoDashboard     Code = "dashboard_updates_off"
	CodeBadRequest      Code = "bad_request"
	CodeIO              Code = "io"
)

// Error says what happened, why, and how to fix it (Fix holds the exact
// command when there is one).
type Error struct {
	Code Code   `json:"code"`
	What string `json:"what"`
	Why  string `json:"why,omitempty"`
	Fix  string `json:"fix,omitempty"`
	Err  error  `json:"-"`
}

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString(e.What)
	if e.Why != "" {
		b.WriteString(": " + e.Why)
	}
	if e.Fix != "" {
		b.WriteString(". Fix: " + e.Fix)
	}
	return b.String()
}

func (e *Error) Unwrap() error { return e.Err }

// IsCode reports whether err is an update Error with code c.
func IsCode(err error, c Code) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == c
}

// AsError returns err as an *Error, wrapping unknown errors as CodeIO.
func AsError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Code: CodeIO, What: "the update failed", Why: err.Error(), Err: err,
		Fix: "read the log (" + initsys.Host().Logs("kild-update", 50) + "), fix the cause and retry: sudo kild update apply"}
}

// fsErr explains a file system failure while doing something to path.
func fsErr(doing, path string, err error) *Error {
	switch {
	case errors.Is(err, fs.ErrPermission):
		return &Error{Code: CodePermission, Err: err, What: "permission denied while " + doing,
			Why: path + " is not writable by this process (updates replace a root-owned binary and restart system services)",
			Fix: "run it as root: sudo kild update apply"}
	case errors.Is(err, syscall.ENOSPC):
		return &Error{Code: CodeDiskFull, Err: err, What: "the disk filled up while " + doing,
			Why: "no space left on the disk holding " + path,
			Fix: "free space (journalctl --vacuum-size=200M, sudo kild update prune) and retry: sudo kild update apply"}
	case errors.Is(err, syscall.EROFS):
		return &Error{Code: CodePermission, Err: err, What: "cannot write while " + doing,
			Why: path + " is on a read-only file system",
			Fix: "remount it read-write (sudo mount -o remount,rw /) or reinstall to a writable prefix: sh install.sh --prefix /opt/kild"}
	}
	return &Error{Code: CodeIO, Err: err, What: "could not finish " + doing, Why: err.Error(),
		Fix: "check the disk and " + path + ", then retry: sudo kild update apply"}
}

// fromHelpers rewrites a download error from core/helpers for updates: the
// what and why stay, the fix names update commands instead of helper ones.
func fromHelpers(err error, src string) *Error {
	var he *helpers.Error
	if !errors.As(err, &he) {
		return AsError(err)
	}
	e := &Error{Code: CodeNetwork, What: strings.Replace(he.What, "kild ", "the kild release ", 1), Why: he.Why, Err: err}
	switch he.Code {
	case helpers.CodeChecksum:
		e.Code = CodeChecksum
		e.Fix = "retry: sudo kild update apply. If it repeats, the mirror or a proxy serves a different file; check update.base_url (" + src + ") and report it"
	case helpers.CodeDiskFull:
		e.Code, e.Fix = CodeDiskFull, "free space (journalctl --vacuum-size=200M, sudo kild update prune), then retry: sudo kild update apply"
	case helpers.CodePermission:
		e.Code, e.Fix = CodePermission, "run it as root: sudo kild update apply"
	case helpers.CodeNotFound:
		e.Code, e.Fix = CodeNoRelease, "the release has no build for this machine at "+src+"; pick another version (kild update check) or fix update.base_url"
	case helpers.CodeBadArchive:
		e.Code, e.Fix = CodeBadBinary, "the published archive is broken; report it and stay on this version"
	default:
		e.Fix = "check the network and proxy (curl -fsSI " + src + "), then retry: sudo kild update apply. Offline hosts: download the release elsewhere and run sudo kild update apply --file kild_<version>_linux_<arch>.tar.gz"
	}
	return e
}
