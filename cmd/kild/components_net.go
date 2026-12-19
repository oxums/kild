//go:build !usercli

package main

// The networking components (OXU-634), built in so the server and
// `kild conformance net/bridge` / `kild conformance n/caddy` can run them in-process.
import (
	_ "github.com/lu2000luk/kild/plugins/egress/gateway" // D89
	_ "github.com/lu2000luk/kild/plugins/egress/ts"      // D89
	_ "github.com/lu2000luk/kild/plugins/ingress/caddy"
	_ "github.com/lu2000luk/kild/plugins/ingress/cf"      // D88
	_ "github.com/lu2000luk/kild/plugins/ingress/envoy"   // D97
	_ "github.com/lu2000luk/kild/plugins/ingress/nginx"   // D97
	_ "github.com/lu2000luk/kild/plugins/ingress/traefik" // D97
	_ "github.com/lu2000luk/kild/plugins/ingress/ts"      // D88
	_ "github.com/lu2000luk/kild/plugins/network/bridge"
)
