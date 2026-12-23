//go:build !usercli

package main

// DNS providers (D201): dns/cloudflare, dns/route53, dns/hetzner,
// dns/digitalocean and dns/rfc2136. Each registers itself in init. dns/fake
// is in conformance_builtin.go with the other fakes.
import (
	_ "github.com/lu2000luk/kild/plugins/dns/cloudflare"
	_ "github.com/lu2000luk/kild/plugins/dns/digitalocean"
	_ "github.com/lu2000luk/kild/plugins/dns/hetzner"
	_ "github.com/lu2000luk/kild/plugins/dns/rfc2136"
	_ "github.com/lu2000luk/kild/plugins/dns/route53"
)
