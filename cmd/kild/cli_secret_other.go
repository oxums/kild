//go:build !windows

package main

import (
	"os"
	"strings"
)

// protectToken: on Unix the token is kept as is in the 0600 file, as ssh,
// kubectl and gh do (D183).
func protectToken(tok string) string { return tok }

// unprotectToken: a DPAPI-wrapped token (a cli.json copied from Windows)
// can't be read here: the instance needs kild login again.
func unprotectToken(s string) string {
	if strings.HasPrefix(s, "dpapi:") {
		return ""
	}
	return s
}

// warnLoosePerms warns, as ssh does for keys, when others may read the config.
func warnLoosePerms(path string) {
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm()&0o077 == 0 || flagJSON {
		return
	}
	stderr.step("config", gWarn, path+" can be read by other users ("+fi.Mode().Perm().String()+"); it holds your tokens. Fix: chmod 600 "+path)
}
