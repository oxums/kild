//go:build !usercli

package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// SetupLinkFile is where the server leaves the one-time setup link while no
// owner exists, so the installer (and `kild status`) can print it without
// scraping logs. Readable by the server's user only: the token makes an owner.
const SetupLinkFile = "setup-link"

// writeSetupLink writes base/setup?token=… to <data>/setup-link, or removes the
// file when token is empty (setup already done).
func writeSetupLink(dataDir, base, token string) error {
	p := filepath.Join(dataDir, SetupLinkFile)
	if token == "" {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, []byte(base+"/setup?token="+token+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// readSetupToken returns the token from <data>/setup-link, or "" when there is none.
func readSetupToken(dataDir string) string {
	b, err := os.ReadFile(filepath.Join(dataDir, SetupLinkFile))
	if err != nil {
		return ""
	}
	_, tok, _ := strings.Cut(strings.TrimSpace(string(b)), "?token=")
	return tok
}
