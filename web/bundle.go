// Package web holds the built dashboard for `kild server` to serve.
//
// The bundle is embedded only when the binary is built with `-tags webembed`
// after `bun run build` (web/dist must exist then). Without the tag the
// package compiles on a fresh clone and Bundle returns nil, so the server runs
// API-only (development uses the Vite server instead).
package web

import "io/fs"

var bundle fs.FS

// Bundle returns the dashboard files (index.html at the root), or nil.
func Bundle() fs.FS { return bundle }
