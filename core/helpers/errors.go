package helpers

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// Code says which kind of failure an Error is. Stable: UIs and APIs match on it.
type Code string

const (
	CodeUnknownHelper Code = "unknown_helper"
	CodeUnsupported   Code = "unsupported_platform"
	CodeBadOverride   Code = "bad_override"
	CodeChecksum      Code = "checksum_mismatch"
	CodeOffline       Code = "offline"
	CodeDNS           Code = "dns"
	CodeTLS           Code = "tls"
	CodeTimeout       Code = "timeout"
	CodeNotFound      Code = "http_not_found"
	CodeForbidden     Code = "http_forbidden"
	CodeRateLimited   Code = "http_rate_limited"
	CodeHTTP          Code = "http_status"  // 5xx or 408: retried
	CodeHTTPRefused   Code = "http_refused" // any other 4xx
	CodeDiskFull      Code = "disk_full"
	CodePermission    Code = "permission_denied"
	CodeBadArchive    Code = "bad_archive"
	CodeLockTimeout   Code = "lock_timeout"
	CodeCorruptCache  Code = "corrupt_cache"
	CodeTooLarge      Code = "too_large"
	CodeIO            Code = "io"
)

// Error is a helper failure that says what happened, why, and how to fix it.
type Error struct {
	Code       Code
	Helper     string
	What       string
	Why        string
	Fix        string
	RetryAfter time.Duration // CodeRateLimited: how long the server asked us to wait
	Err        error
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

// IsCode reports whether err is a helpers Error with code c.
func IsCode(err error, c Code) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == c
}

// retryable reports whether trying again may succeed.
func retryable(err error) bool {
	var e *Error
	if !errors.As(err, &e) {
		return false
	}
	switch e.Code {
	case CodeOffline, CodeTimeout, CodeRateLimited, CodeIO:
		return true
	case CodeHTTP:
		return true // 5xx and 408 only; see statusError
	}
	return false
}

func proxyHint() string {
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		if v := os.Getenv(k); v != "" {
			shown := " is set" // not a password in it
			if u, err := url.Parse(v); err == nil && u.Host != "" {
				shown = "=" + u.Host
			}
			return " (through the proxy " + k + shown + ")"
		}
	}
	return ""
}

func airgapFix(dir string) string {
	return "check the connection and retry: kild helpers fetch <name>. Offline host: copy the files from a machine with internet into " + dir +
		" (kild helpers fetch --all on that machine, then copy its helpers directory), or set helpers.mirror to a reachable mirror"
}

// netError turns a transport failure into an Error.
func netError(name, host, dir string, err error) *Error {
	var dnsErr *net.DNSError
	var certErr *tls.CertificateVerificationError
	var unknownAuth x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var netErr net.Error
	switch {
	case errors.As(err, &dnsErr):
		return &Error{Code: CodeDNS, Helper: name, Err: err,
			What: "could not look up " + host,
			Why:  "DNS failed (" + dnsErr.Err + "): the host has no internet, no DNS server, or the name is blocked" + proxyHint(),
			Fix:  "check /etc/resolv.conf and run: getent hosts " + host + "; then " + airgapFix(dir)}
	case errors.As(err, &certErr), errors.As(err, &unknownAuth), errors.As(err, &hostErr):
		return &Error{Code: CodeTLS, Helper: name, Err: err,
			What: "the TLS certificate of " + host + " was not trusted",
			Why:  err.Error() + ": a proxy that inspects TLS, a missing CA bundle, or a wrong system clock",
			Fix:  "install the CA certificates (apt install ca-certificates), check the clock (timedatectl), or add the proxy's CA to the system trust store"}
	case errors.Is(err, syscall.ECONNREFUSED), errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH):
		return &Error{Code: CodeOffline, Helper: name, Err: err,
			What: "could not connect to " + host,
			Why:  err.Error() + proxyHint(),
			Fix:  airgapFix(dir)}
	case errors.As(err, &netErr) && netErr.Timeout():
		return &Error{Code: CodeTimeout, Helper: name, Err: err,
			What: "the connection to " + host + " timed out",
			Why:  "no answer in time: a slow or blocked network, or a firewall dropping traffic" + proxyHint(),
			Fix:  "retry; on a slow link raise helpers.timeout.connect or helpers.timeout.stall. " + airgapFix(dir)}
	}
	return &Error{Code: CodeOffline, Helper: name, Err: err,
		What: "the download from " + host + " failed",
		Why:  err.Error() + proxyHint(),
		Fix:  airgapFix(dir)}
}

// statusError turns an unexpected HTTP status into an Error.
func statusError(name, rawURL string, resp *http.Response, retryAfter time.Duration) *Error {
	code := resp.StatusCode
	e := &Error{Helper: name, What: fmt.Sprintf("the server answered %s for %s", resp.Status, rawURL)}
	switch {
	case code == http.StatusNotFound:
		e.Code, e.Why = CodeNotFound, "the file is not there: the release was moved or removed, or a mirror lacks it"
		e.Fix = "if helpers.mirror is set, copy the file to the mirror at that path; if you set a helpers." + name + ".url override, check it; else update Kild (the pinned release may be gone)"
	case code == http.StatusForbidden || code == http.StatusUnauthorized:
		e.Code, e.Why = CodeForbidden, "access denied: GitHub's anonymous rate limit, a proxy or firewall policy, or a private mirror needing credentials"
		e.Fix = "wait a few minutes and retry, ask the network admin to allow " + hostOf(rawURL) + ", or set helpers.mirror to a mirror you can reach"
	case code == http.StatusTooManyRequests:
		e.Code, e.RetryAfter = CodeRateLimited, retryAfter
		e.Why = "rate limited by the server"
		if retryAfter > 0 {
			e.Why += fmt.Sprintf("; it asked to wait %s", retryAfter.Round(time.Second))
		}
		e.Fix = "retry after that time (kild helpers fetch " + name + "), or set helpers.mirror to a mirror you control"
	case code >= 500 || code == http.StatusRequestTimeout:
		e.Code, e.Why = CodeHTTP, "the server had a temporary problem"
		e.Fix = "retry in a minute; raise helpers.retries to retry longer"
	default:
		e.Code, e.Why = CodeHTTPRefused, "the server refused the request"
		e.Fix = "check helpers.mirror and the helpers." + name + ".url override"
	}
	return e
}

// fsError turns a filesystem failure under the helpers directory into an Error.
func fsError(name, dir, doing string, err error) *Error {
	switch {
	case errors.Is(err, fs.ErrPermission):
		fix := "sudo chown -R $(id -u):$(id -g) " + dir + " && chmod -R u+rwX " + dir
		if runtime.GOOS == "windows" {
			fix = "icacls \"" + dir + "\" /grant %USERNAME%:F /T"
		}
		return &Error{Code: CodePermission, Helper: name, Err: err,
			What: "permission denied while " + doing,
			Why:  "Kild cannot write " + dir + ": it belongs to another user (often root after a sudo run)",
			Fix:  fix + ", or set helpers.dir (env KILD_HELPERS_DIR) to a directory Kild may write"}
	case isDiskFull(err):
		return diskFullError(name, dir, 0, 0, err)
	}
	return &Error{Code: CodeIO, Helper: name, Err: err,
		What: "could not finish " + doing,
		Why:  err.Error(),
		Fix:  "check the disk and " + dir + ", then retry"}
}

func isDiskFull(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, errDiskFullWindows)
}

func diskFullError(name, dir string, need, free uint64, err error) *Error {
	why := "the disk holding " + dir + " is full"
	if need > 0 {
		why = fmt.Sprintf("it needs %s but the disk holding %s has %s free", humanBytes(int64(need)), dir, humanBytes(int64(free))) //nolint:gosec // sizes are far below 2^63
	}
	return &Error{Code: CodeDiskFull, Helper: name, Err: err,
		What: "not enough disk space to download " + name,
		Why:  why,
		Fix:  "free space (kild helpers prune, journalctl --vacuum-size=200M, docker system prune) or set helpers.dir (env KILD_HELPERS_DIR) to a bigger disk"}
}

func hostOf(raw string) string {
	if i := strings.Index(raw, "://"); i >= 0 {
		raw = raw[i+3:]
	}
	if i := strings.IndexAny(raw, "/?#"); i >= 0 {
		raw = raw[:i]
	}
	return raw
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// HumanBytes formats a byte count for people: 17.2 MiB.
func HumanBytes(n int64) string { return humanBytes(n) }
