// Package templates holds Kild's bundled templates (D23): one Compose file
// with x-kild metadata per template. core/templates loads and checks them;
// the format is documented in docs/templates.md.
package templates

import "embed"

// FS is every bundled template file (*.yaml).
//
//go:embed *.yaml
var FS embed.FS
