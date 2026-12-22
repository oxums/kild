package caddy

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/libdns/libdns"

	rules "github.com/lu2000luk/kild/core/router"
	dnsv1 "github.com/lu2000luk/kild/gen/kild/dns/v1"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/plugins/dns/providers"
)

// ACME DNS-01 through a connected dns/* provider (core/dns, D201). The core
// sets TlsPolicy mode DNS01 with the provider's component id and config on
// routes that need it: wildcard custom domains (HTTP-01 cannot prove a
// wildcard), the automatic domains' wildcard, and records behind
// Cloudflare's proxy. Caddy's ACME issuer then writes the _acme-challenge
// TXT record through the dns.providers.kild module below and deletes it once
// the order is done, also when it failed (certmagic's DNS01Solver.CleanUp).

func init() { caddy.RegisterModule(new(KildDNS)) }

// KildDNS is the Caddy module dns.providers.kild: a dns/* provider built in
// process from the config the core sent.
type KildDNS struct {
	Component string          `json:"component"`
	Config    json.RawMessage `json:"config"`

	mu *sync.Mutex // the provider's writes to a zone go one at a time (libdns asks callers to)
	p  providers.Provider
}

func (*KildDNS) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{ID: "dns.providers.kild", New: func() caddy.Module { return new(KildDNS) }}
}

// Provision builds the provider.
func (k *KildDNS) Provision(caddy.Context) error {
	p, err := providers.Build(k.Component, k.Config)
	if err != nil {
		return fmt.Errorf("the DNS-01 provider %s: %w", k.Component, err)
	}
	k.p, k.mu = p, &sync.Mutex{}
	return nil
}

func toKit(r libdns.Record) *dnsv1.Record {
	rr := r.RR()
	ttl := uint32(0)
	if s := rr.TTL.Seconds(); s > 0 {
		ttl = uint32(s)
	}
	return &dnsv1.Record{Name: strings.ToLower(rr.Name), Type: strings.ToUpper(rr.Type), Data: rr.Data, TtlSeconds: ttl}
}

func fromKit(r *dnsv1.Record) libdns.Record {
	rr := libdns.RR{Name: r.GetName(), Type: r.GetType(), Data: r.GetData(), TTL: time.Duration(r.GetTtlSeconds()) * time.Second}
	if v, err := rr.Parse(); err == nil {
		return v
	}
	return rr
}

// AppendRecords adds records beside those already at their name and type:
// a wildcard and its base share one _acme-challenge name, each with its own
// TXT value, at the same time.
func (k *KildDNS) AppendRecords(ctx context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	zone = providers.ZoneName(zone)
	have, err := k.p.Records(ctx, zone)
	if err != nil {
		return nil, err
	}
	var set []*dnsv1.Record
	var added []libdns.Record
	for _, r := range recs {
		n := toKit(r)
		if !slices.ContainsFunc(set, func(x *dnsv1.Record) bool { return x.Name == n.Name && x.Type == n.Type }) {
			for _, h := range have {
				if h.GetName() == n.Name && strings.EqualFold(h.GetType(), n.Type) {
					set = append(set, h)
				}
			}
		}
		set = append(set, n)
		added = append(added, r)
	}
	if err := k.p.Set(ctx, zone, set); err != nil {
		return nil, err
	}
	return added, nil
}

// DeleteRecords deletes exactly the records given (empty fields match any).
func (k *KildDNS) DeleteRecords(ctx context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	in := make([]*dnsv1.Record, len(recs))
	for i, r := range recs {
		in[i] = toKit(r)
	}
	gone, err := k.p.Delete(ctx, providers.ZoneName(zone), in)
	if err != nil {
		return nil, err
	}
	out := make([]libdns.Record, len(gone))
	for i, r := range gone {
		out[i] = fromKit(r)
	}
	return out, nil
}

var (
	_ caddy.Provisioner     = (*KildDNS)(nil)
	_ libdns.RecordAppender = (*KildDNS)(nil)
	_ libdns.RecordDeleter  = (*KildDNS)(nil)
)

// dnsPlan gathers the routes that get certificates through DNS-01: one
// automation policy per provider, and the wildcards to manage by name.
type dnsPlan struct {
	order     []string
	subjects  map[string][]string // provider key → hosts and wildcards
	providers map[string]*ingressv1.TlsPolicy
	wildcards []string
}

// viaDNS01 reports whether the route's certificates come through DNS-01.
func viaDNS01(rt *ingressv1.HttpRoute) bool {
	return rt.GetTls().GetMode() == ingressv1.TlsMode_TLS_MODE_DNS01 && rt.GetTls().GetDnsComponent() != ""
}

// add takes host when its route asks for DNS-01; skip says a wildcard
// certificate covers it, so it gets none of its own.
func (d *dnsPlan) add(rt *ingressv1.HttpRoute, host string) (taken, skip bool) {
	t := rt.GetTls()
	if !viaDNS01(rt) {
		return false, false
	}
	if d.subjects == nil {
		d.subjects, d.providers = map[string][]string{}, map[string]*ingressv1.TlsPolicy{}
	}
	key := t.GetDnsProvider() + "|" + t.GetDnsComponent()
	if _, ok := d.providers[key]; !ok {
		d.order = append(d.order, key)
		d.providers[key] = t
	}
	add := func(s string) {
		if !slices.Contains(d.subjects[key], s) {
			d.subjects[key] = append(d.subjects[key], s)
		}
	}
	for _, w := range t.GetDnsWildcards() {
		add(w)
		if !slices.Contains(d.wildcards, w) {
			d.wildcards = append(d.wildcards, w)
		}
	}
	if rules.Covers(t.GetDnsWildcards(), host) {
		return true, true // tls.certificates.automate manages the wildcard that serves it
	}
	add(host)
	return true, false
}

// policies are the automation policies, the ACME issuer with only the DNS
// challenge on (HTTP-01 and TLS-ALPN-01 would reach a proxy, or cannot
// prove a wildcard).
func (d *dnsPlan) policies(acme obj) []any {
	var out []any
	for _, key := range d.order {
		t := d.providers[key]
		dnsCh := obj{"provider": obj{"name": "kild", "component": t.GetDnsComponent(), "config": json.RawMessage(nonEmpty(t.GetDnsConfigJson()))}}
		if ms := t.GetDnsPropagationTimeoutMs(); ms > 0 {
			dnsCh["propagation_timeout"] = strconv.FormatUint(uint64(ms), 10) + "ms"
		}
		issuer := obj{}
		for k, v := range acme {
			issuer[k] = v
		}
		issuer["challenges"] = obj{"http": obj{"disabled": true}, "tls-alpn": obj{"disabled": true}, "dns": dnsCh}
		out = append(out, obj{"subjects": d.subjects[key], "issuers": []any{issuer}})
	}
	return out
}

func nonEmpty(s string) string {
	if strings.TrimSpace(s) == "" {
		return "{}"
	}
	return s
}
