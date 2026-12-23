// Package rustsdk holds the Rust component project that `kild components new --lang rust` writes (D366).
package rustsdk

import "embed"

// Template is the hello component. The files are named one by one, so a build's output never gets in.
//
//go:embed template/.gitattributes template/.gitignore template/Cargo.toml template/README.md template/manifest.yaml template/pack.sh template/src/main.rs
var Template embed.FS
