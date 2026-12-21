package caddy

import (
	caddyv2 "github.com/caddyserver/caddy/v2"

	"github.com/lu2000luk/kild/core/router/waf" // also registers the gate's waf check
)

// The WAF in n/caddy (D217, D297): Coraza with the OWASP Core Rule Set runs
// as the gate's waf check in the kild_gate handler's checks phase (after
// the router rules, before the access check), so there is still one hook.
// n/caddy is the only router that declares Capabilities.waf: the check
// reads the request body, which the template routers never see.
//
// Provision compiles the route's rule set while Caddy loads a new config,
// before it serves: a reload never makes in-flight or new requests wait for
// the compile, and a rule set that does not compile fails the load, so
// Caddy keeps serving the previous config and ApplyRoutes reports why.

var _ caddyv2.Provisioner = (*gateHandler)(nil)

// Provision prepares the waf check of a checks-phase handler.
func (h *gateHandler) Provision(caddyv2.Context) error {
	if h.Phase != "checks" {
		return nil
	}
	return waf.Prepare(h.Config)
}
