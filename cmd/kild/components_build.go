//go:build !usercli

package main

// Build and source components (docs/21-p1-build.md), compiled in.
import (
	_ "github.com/oxums/kild/plugins/buildcache/local"
	_ "github.com/oxums/kild/plugins/buildcache/none"
	_ "github.com/oxums/kild/plugins/buildcache/registry"
	_ "github.com/oxums/kild/plugins/buildcache/s3"
	_ "github.com/oxums/kild/plugins/builder/dockerfile"
	_ "github.com/oxums/kild/plugins/builder/fj"
	_ "github.com/oxums/kild/plugins/builder/gh"
	_ "github.com/oxums/kild/plugins/builder/gl"
	_ "github.com/oxums/kild/plugins/builder/railpack"
	_ "github.com/oxums/kild/plugins/source/github"
	_ "github.com/oxums/kild/plugins/source/upload"
)
