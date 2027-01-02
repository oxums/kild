//go:build !usercli

package main

// P3 sources agent's components (docs/29-p3-sources.md), compiled in.
import (
	_ "github.com/oxums/kild/plugins/builder/nixpacks"
	_ "github.com/oxums/kild/plugins/source/git"
	_ "github.com/oxums/kild/plugins/source/gitea"
	_ "github.com/oxums/kild/plugins/source/gitlab"
	_ "github.com/oxums/kild/plugins/storage/hf"
)
