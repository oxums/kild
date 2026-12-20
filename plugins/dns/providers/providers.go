// Package providers builds a dns/* provider in process from its component id
// and config, for a router that solves ACME DNS-01 challenges itself
// (plugins/ingress/caddy dns01.go, D201). The core hands the config over the
// component socket; nothing here stores or logs it.
package providers

import (
	"encoding/json"

	"github.com/lu2000luk/kild/plugins/dns/internal/kit"

	// Every provider registers itself with kit.
	_ "github.com/lu2000luk/kild/plugins/dns/cloudflare"
	_ "github.com/lu2000luk/kild/plugins/dns/digitalocean"
	_ "github.com/lu2000luk/kild/plugins/dns/fake"
	_ "github.com/lu2000luk/kild/plugins/dns/hetzner"
	_ "github.com/lu2000luk/kild/plugins/dns/route53"
	_ "github.com/lu2000luk/kild/plugins/dns/rfc2136"
)

// Provider is a DNS provider's client: records are relative to the zone,
// "@" its apex, the zone without a trailing dot.
type Provider = kit.Provider

// Build makes the provider of component id ("dns/cloudflare") from its config.
func Build(id string, config json.RawMessage) (Provider, error) { return kit.Build(id, config) }

// ZoneName is a zone as providers take it: lower case, no trailing dot.
func ZoneName(z string) string { return kit.ZoneName(z) }
