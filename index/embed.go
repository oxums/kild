// Package indexrepo is the repository layout of a component index (D362).
// This folder is what Kild's own index starts from once its repository exists,
// and what `kild components index init` writes for everybody else's.
package indexrepo

import "embed"

// Files is the empty repository. They are named one by one, so this file and a build's output never get in.
//
//go:embed README.md settings.json revoked.json publishers/.gitkeep components/.gitkeep .github/workflows/check.yml
var Files embed.FS
