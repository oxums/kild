//go:build !usercli

package main

import (
	// Built-in fakes: registered with sdk.Register, so `kild conformance c/fake`
	// and dev mode (same package) can run them in-process.
	_ "github.com/oxums/kild/plugins/ai/fake"
	_ "github.com/oxums/kild/plugins/buildcache/fake"
	_ "github.com/oxums/kild/plugins/builder/fake"
	_ "github.com/oxums/kild/plugins/chat/fake"
	_ "github.com/oxums/kild/plugins/container/fake"
	_ "github.com/oxums/kild/plugins/dns/fake"
	_ "github.com/oxums/kild/plugins/egress/fake"
	_ "github.com/oxums/kild/plugins/function/fake"
	_ "github.com/oxums/kild/plugins/ingress/fake"
	_ "github.com/oxums/kild/plugins/kv/fake"
	_ "github.com/oxums/kild/plugins/network/fake"
	_ "github.com/oxums/kild/plugins/queue/fake"
	_ "github.com/oxums/kild/plugins/source/fake"
	_ "github.com/oxums/kild/plugins/storage/fake"
	_ "github.com/oxums/kild/plugins/telemetry/fake"
	_ "github.com/oxums/kild/plugins/volume/fake"
	// Copy-on-write volume drivers: real filesystems, but resolvable by id so
	// `kild conformance v/btrfs` runs them in-process on a Linux host.
	_ "github.com/oxums/kild/plugins/volume/btrfs"
	_ "github.com/oxums/kild/plugins/volume/image"
	_ "github.com/oxums/kild/plugins/volume/zfs"
)
