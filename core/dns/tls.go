package dns

import (
	"context"
	"maps"
	"strings"

	"github.com/lu2000luk/kild/core/config"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// tlsEntry: a host whose certificate comes through DNS-01 at a provider.
type tlsEntry struct {
	instance string
	wildcard string // "*.apps.example.com": one certificate for the hosts under it
}

// setTLS keeps which hosts need DNS-01, after each pass: wildcard custom
// domains (HTTP-01 cannot prove a wildcard), the automatic domains' base,
// and proxied records (the HTTP and TLS-ALPN challenges reach the proxy).
// It asks the routers for new tables when that changed.
func (s *Service) setTLS(wants []*Want) {
	next := map[string]tlsEntry{}
	for _, w := range wants {
		if w.Zone == nil || w.State != "" || len(w.Records) == 0 {
			continue
		}
		switch {
		case strings.HasPrefix(w.Host, "*."):
			next[w.Host] = tlsEntry{w.Zone.Instance, w.Host}
		case w.Records[0].Proxied:
			next[w.Host] = tlsEntry{instance: w.Zone.Instance}
		}
	}
	s.zmu.Lock()
	same := maps.Equal(s.tls, next)
	s.tls = next
	s.zmu.Unlock()
	if !same && s.Resync != nil {
		s.Resync()
	}
}

// Decorate sets the DNS-01 challenge on routes whose hosts need it (the
// deploy.DNSRoutes seam). An uploaded certificate or TLS off wins.
func (s *Service) Decorate(_ context.Context, tables map[string]*ingressv1.RouteSnapshot) {
	s.zmu.Lock()
	tls := s.tls
	s.zmu.Unlock()
	if len(tls) == 0 || !Flag.On(s.Config, config.Instance) {
		return
	}
	timeout := uint32(SetPropagation.Get(s.Config, config.Instance).Milliseconds())
	for _, t := range tables {
		for _, rt := range t.GetHttpRoutes() {
			if m := rt.GetTls().GetMode(); m == ingressv1.TlsMode_TLS_MODE_PROVIDED || m == ingressv1.TlsMode_TLS_MODE_OFF {
				continue
			}
			e, ok := entryFor(tls, rt.GetHosts())
			if !ok {
				continue
			}
			comp, cfg, err := s.Components.Config(e.instance)
			if err != nil {
				s.Log.Warn("dns: provider config for DNS-01", "instance", e.instance, "err", err)
				continue
			}
			p := &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_DNS01, DnsProvider: e.instance, DnsComponent: comp,
				DnsConfigJson: string(cfg), DnsPropagationTimeoutMs: timeout}
			if e.wildcard != "" {
				p.DnsWildcards = []string{e.wildcard}
			}
			rt.Tls = p
		}
	}
}

// entryFor finds the DNS-01 entry of a route's hosts: the host itself, or
// a wildcard one label above it.
func entryFor(tls map[string]tlsEntry, hosts []string) (tlsEntry, bool) {
	for _, h := range hosts {
		h = Canon(h)
		if e, ok := tls[h]; ok {
			return e, true
		}
		if _, parent, ok := strings.Cut(strings.TrimPrefix(h, "*."), "."); ok {
			if e, ok := tls["*."+parent]; ok {
				return e, true
			}
		}
	}
	return tlsEntry{}, false
}
