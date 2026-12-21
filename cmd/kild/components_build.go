//go:build !usercli

package main

// Build and source components (docs/21-p1-build.md), compiled in.
import (
	_ "github.com/lu2000luk/kild/plugins/buildcache/local"
	_ "github.com/lu2000luk/kild/plugins/buildcache/none"
	_ "github.com/lu2000luk/kild/plugins/buildcache/registry"
	_ "github.com/lu2000luk/kild/plugins/buildcache/s3"
	_ "github.com/lu2000luk/kild/plugins/builder/dockerfile"
	_ "github.com/lu2000luk/kild/plugins/builder/fj"
	_ "github.com/lu2000luk/kild/plugins/builder/gh"
	_ "github.com/lu2000luk/kild/plugins/builder/gl"
	_ "github.com/lu2000luk/kild/plugins/builder/railpack"
	_ "github.com/lu2000luk/kild/plugins/source/github"
	_ "github.com/lu2000luk/kild/plugins/source/upload"
)
