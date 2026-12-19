//go:build !usercli

package main

// P3 sources agent's components (docs/29-p3-sources.md), compiled in.
import (
	_ "github.com/lu2000luk/kild/plugins/builder/nixpacks"
	_ "github.com/lu2000luk/kild/plugins/source/git"
	_ "github.com/lu2000luk/kild/plugins/source/gitea"
	_ "github.com/lu2000luk/kild/plugins/source/gitlab"
	_ "github.com/lu2000luk/kild/plugins/storage/hf"
)
