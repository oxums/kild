// Package scripts embeds the server installer, so `kild install` runs the very
// script of its own release: offline, and never a second copy of its logic.
package scripts

import _ "embed"

// InstallSh is scripts/install.sh.
//
//go:embed install.sh
var InstallSh []byte
