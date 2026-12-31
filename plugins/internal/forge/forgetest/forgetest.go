// Package forgetest is what the stand-in forges of tests share.
package forgetest

import (
	"crypto/sha1" //nolint:gosec // made-up ids
	"encoding/hex"
	"strings"

	"github.com/lu2000luk/kild/plugins/internal/forge"
)

// Dir is what files, "acme/web:src/run.sh" → git mode, have directly in dir of repo.
func Dir(files map[string]string, repo, dir string) map[string]forge.Entry {
	in := map[string]forge.Entry{}
	for name, mode := range files {
		p, ok := strings.CutPrefix(name, repo+":")
		if ok && dir != "" {
			p, ok = strings.CutPrefix(p, dir+"/")
		}
		if !ok {
			continue
		}
		if first, _, deeper := strings.Cut(p, "/"); deeper {
			p, mode = first, "040000"
		}
		in[p] = forge.Entry{Mode: mode, SHA: ID(strings.TrimPrefix(dir+"/"+p, "/"))}
	}
	return in
}

// ID is the id of a file or folder there.
func ID(path string) string {
	s := sha1.Sum([]byte(path)) //nolint:gosec // made-up ids
	return hex.EncodeToString(s[:])
}
