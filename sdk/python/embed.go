// Package pythonsdk holds the Python component project that `kild components new --lang python` writes (D366).
package pythonsdk

import "embed"

// Template is the hello component. The files are named one by one, so a build's output never gets in.
//
//go:embed template/.gitattributes template/.gitignore template/README.md template/main.py template/manifest.yaml template/pack.sh template/pyproject.toml
var Template embed.FS
