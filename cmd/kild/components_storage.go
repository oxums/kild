//go:build !usercli

package main

// Bucket storage components (docs/24-p2-storage.md), compiled in.
import (
	_ "github.com/oxums/kild/plugins/storage/local"
	_ "github.com/oxums/kild/plugins/storage/r2"
	_ "github.com/oxums/kild/plugins/storage/s3"
)
