//go:build !usercli

package main

import (
	// Built-in fakes: registered with sdk.Register, so `kild conformance c/fake`
	// and dev mode (same package) can run them in-process.
	_ "github.com/lu2000luk/kild/plugins/ai/fake"
	_ "github.com/lu2000luk/kild/plugins/buildcache/fake"
	_ "github.com/lu2000luk/kild/plugins/builder/fake"
	_ "github.com/lu2000luk/kild/plugins/chat/fake"
	_ "github.com/lu2000luk/kild/plugins/container/fake"
	_ "github.com/lu2000luk/kild/plugins/dns/fake"
	_ "github.com/lu2000luk/kild/plugins/egress/fake"
	_ "github.com/lu2000luk/kild/plugins/function/fake"
	_ "github.com/lu2000luk/kild/plugins/ingress/fake"
	_ "github.com/lu2000luk/kild/plugins/kv/fake"
	_ "github.com/lu2000luk/kild/plugins/network/fake"
	_ "github.com/lu2000luk/kild/plugins/queue/fake"
	_ "github.com/lu2000luk/kild/plugins/source/fake"
	_ "github.com/lu2000luk/kild/plugins/storage/fake"
	_ "github.com/lu2000luk/kild/plugins/telemetry/fake"
	_ "github.com/lu2000luk/kild/plugins/volume/fake"
	// Copy-on-write volume drivers: real filesystems, but resolvable by id so
	// `kild conformance v/btrfs` runs them in-process on a Linux host.
	_ "github.com/lu2000luk/kild/plugins/volume/btrfs"
	_ "github.com/lu2000luk/kild/plugins/volume/image"
	_ "github.com/lu2000luk/kild/plugins/volume/zfs"
)
