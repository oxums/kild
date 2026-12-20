// Package rfc2136 is dns/rfc2136: zones on any authoritative server that
// takes dynamic updates (RFC 2136) signed with TSIG (RFC 8945): BIND,
// Knot, PowerDNS, Technitium. Records are read with a zone transfer (AXFR,
// which the server must allow for the key) and written with one UPDATE
// message per set, which the server applies all or nothing.
package rfc2136

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/miekg/dns"

	dnsv1 "github.com/lu2000luk/kild/gen/kild/dns/v1"
	"github.com/lu2000luk/kild/plugins/dns/internal/kit"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "dns/rfc2136"

// Perm is what the key needs on the server.
const Perm = "a TSIG key the server allows to update the zone and to transfer it (BIND: update-policy { grant <key> zonesub ANY; }; allow-transfer { key <key>; };)"

// Config is the instance config.
type Config struct {
	Server    string `json:"server"`
	Zones     string `json:"zones"`
	KeyName   string `json:"keyName"`
	Algorithm string `json:"algorithm"`
	Secret    string `json:"secret"`
	Timeout   int    `json:"timeoutSeconds"`
	Fudge     int    `json:"fudgeSeconds"`
}

var schema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "RFC 2136 (BIND, Knot, PowerDNS)",
  "properties": {
    "server": {"type": "string", "title": "Server", "description": "The primary server's address, e.g. ns1.example.com or 203.0.113.5:53.", "x-ui": {"group": "Server", "order": 1}},
    "zones": {"type": "string", "title": "Zones", "description": "Comma-separated zones this key may update, e.g. example.com, example.org. DNS has no way to list them.", "x-ui": {"group": "Server", "order": 2}},
    "keyName": {"type": "string", "title": "TSIG key name", "description": "As the server names it, e.g. kild-key.", "x-ui": {"group": "Key", "order": 3}},
    "algorithm": {"type": "string", "default": "hmac-sha256", "enum": ["hmac-sha256", "hmac-sha512", "hmac-sha384", "hmac-sha224", "hmac-sha1"], "title": "Algorithm", "x-ui": {"group": "Key", "order": 4}},
    "secret": {"type": "string", "writeOnly": true, "x-secret": true, "title": "TSIG secret", "x-action": "test",
      "description": "The key's base64 secret (tsig-keygen prints it). Stored sealed, never shown again.", "x-ui": {"group": "Key", "order": 5}},
    "fudgeSeconds": {"type": "integer", "default": 300, "minimum": 1, "maximum": 3600, "title": "Clock tolerance",
      "description": "TSIG's fudge: how far apart the two clocks may be (RFC 8945 recommends 300 s).", "x-ui": {"group": "Advanced", "advanced": true, "order": 10, "unit": "s"}},
    "timeoutSeconds": {"type": "integer", "default": 10, "minimum": 1, "maximum": 600, "title": "Timeout", "x-ui": {"group": "Advanced", "advanced": true, "order": 11, "unit": "s"}}
  }
}`)

func init() {
	sdk.Register(ID, kit.Plugin(kit.Spec{ID: ID, DisplayName: "RFC 2136 (BIND, Knot, PowerDNS)", Icon: "server",
		Description: "Records on your own authoritative DNS server through signed dynamic updates.",
		Schema:      schema, New: build}))
}

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	f, _ := sdk.Builtin(ID)
	return f(env)
}

var algorithms = map[string]string{"hmac-sha1": dns.HmacSHA1, "hmac-sha224": dns.HmacSHA224, "hmac-sha256": dns.HmacSHA256,
	"hmac-sha384": dns.HmacSHA384, "hmac-sha512": dns.HmacSHA512}

func build(raw json.RawMessage) (kit.Provider, error) {
	c, err := sdk.Decode[Config](raw)
	if err != nil {
		return nil, err
	}
	p := &provider{server: strings.TrimSpace(c.Server), key: dns.Fqdn(strings.ToLower(strings.TrimSpace(c.KeyName))), secret: strings.TrimSpace(c.Secret),
		timeout: time.Duration(max(c.Timeout, 1)) * time.Second, fudge: uint16(min(max(c.Fudge, 1), 3600))} //nolint:gosec // bounded
	if c.Timeout == 0 {
		p.timeout = 10 * time.Second
	}
	if c.Fudge == 0 {
		p.fudge = 300
	}
	if p.server == "" {
		return nil, errors.New("no server: give the primary server's address, e.g. ns1.example.com or 203.0.113.5:53")
	}
	if _, _, err := net.SplitHostPort(p.server); err != nil {
		p.server = net.JoinHostPort(strings.Trim(p.server, "[]"), "53")
	}
	alg := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(c.Algorithm), "."))
	if alg == "" {
		alg = "hmac-sha256"
	}
	if p.alg = algorithms[alg]; p.alg == "" {
		return nil, fmt.Errorf("unknown TSIG algorithm %q: use hmac-sha256 (or hmac-sha512, hmac-sha384, hmac-sha224, hmac-sha1), as the key was made with", c.Algorithm)
	}
	if p.key == "." || p.secret == "" {
		return nil, errors.New("no TSIG key: give its name and base64 secret (tsig-keygen -a hmac-sha256 kild-key prints both)")
	}
	if _, err := base64.StdEncoding.DecodeString(p.secret); err != nil {
		return nil, errors.New("the TSIG secret is not base64: paste the secret line tsig-keygen printed, without the quotes")
	}
	for z := range strings.SplitSeq(c.Zones, ",") {
		if z = kit.ZoneName(z); z != "" && !slices.Contains(p.zones, z) {
			p.zones = append(p.zones, z)
		}
	}
	if len(p.zones) == 0 {
		return nil, errors.New("no zones: list the zones this key may update, e.g. example.com")
	}
	return p, nil
}

type provider struct {
	server, key, alg, secret string
	zones                    []string
	timeout                  time.Duration
	fudge                    uint16
}

func (p *provider) Caps() *dnsv1.Capabilities {
	return &dnsv1.Capabilities{Provider: "rfc2136", RecordTypes: []string{"A", "AAAA", "CNAME", "TXT", "CAA"}, MinTtlSeconds: 1, AtomicBatch: true,
		Permissions: Perm}
}

func (p *provider) secrets() map[string]string { return map[string]string{p.key: p.secret} }

func (p *provider) sign(m *dns.Msg) {
	m.SetTsig(p.key, p.alg, p.fudge, time.Now().Unix())
}

// fail turns an exchange's outcome into the contract's errors.
func (p *provider) fail(what, zone string, r *dns.Msg, err error) error {
	if errors.Is(err, dns.ErrTime) || r != nil && r.IsTsig() != nil && r.IsTsig().Error == dns.RcodeBadTime {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s at %s refused the key's signature time (TSIG BADTIME): this server's clock and the DNS server's differ by more than %d s; sync both with NTP (timedatectl set-ntp true), then retry",
			what, p.server, p.fudge))
	}
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) || strings.Contains(err.Error(), "connection refused") {
			return connect.NewError(connect.CodeUnavailable, fmt.Errorf("could not reach the DNS server %s (%v): check its address and that TCP port 53 is open to this server; Kild retries by itself", p.server, err))
		}
		if errors.Is(err, dns.ErrSig) || errors.Is(err, dns.ErrSecret) || errors.Is(err, dns.ErrKeyAlg) {
			return connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("the DNS server's answer did not verify with key %s (%v): check the key name, algorithm and secret match the server's", p.key, err))
		}
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("%s at %s failed (%v); Kild retries by itself", what, p.server, err))
	}
	if t := r.IsTsig(); t != nil && (t.Error == dns.RcodeBadKey || t.Error == dns.RcodeBadSig) {
		return connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("the DNS server %s does not accept key %s (%s): check the key name, algorithm (%s) and secret match the server's", p.server, p.key, dns.RcodeToString[int(t.Error)], strings.TrimSuffix(p.alg, ".")))
	}
	switch r.Rcode {
	case dns.RcodeNotAuth:
		return connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("the DNS server %s is not authoritative for %s or does not know key %s (NOTAUTH): check the zone is served there and the key is configured", p.server, zone, p.key))
	case dns.RcodeRefused:
		return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("the DNS server %s refused the %s for %s: it needs %s", p.server, what, zone, Perm))
	case dns.RcodeNotZone, dns.RcodeNameError:
		return connect.NewError(connect.CodeNotFound, fmt.Errorf("the DNS server %s does not serve %s: add it to the zones it serves, or fix this provider's Zones", p.server, zone))
	}
	return connect.NewError(connect.CodeUnavailable, fmt.Errorf("the DNS server %s answered the %s for %s with %s; Kild retries by itself", p.server, what, zone, dns.RcodeToString[r.Rcode]))
}

func (p *provider) exchange(ctx context.Context, what, zone string, m *dns.Msg) error {
	p.sign(m)
	c := &dns.Client{Net: "tcp", Timeout: p.timeout, TsigSecret: p.secrets()}
	r, _, err := c.ExchangeContext(ctx, m, p.server)
	if err != nil || r.Rcode != dns.RcodeSuccess || r.IsTsig() != nil && r.IsTsig().Error != 0 {
		return p.fail(what, zone, r, err)
	}
	return nil
}

func (p *provider) known(zone string) error {
	if !slices.Contains(p.zones, zone) {
		return connect.NewError(connect.CodeNotFound, fmt.Errorf("zone %s is not in this provider's Zones (%s): add it there if the key may update it", zone, strings.Join(p.zones, ", ")))
	}
	return nil
}

// Zones checks each configured zone answers a signed SOA query.
func (p *provider) Zones(ctx context.Context) ([]*dnsv1.Zone, error) {
	out := make([]*dnsv1.Zone, 0, len(p.zones))
	for _, z := range p.zones {
		m := new(dns.Msg).SetQuestion(dns.Fqdn(z), dns.TypeSOA)
		if err := p.exchange(ctx, "SOA query", z, m); err != nil {
			return nil, err
		}
		out = append(out, &dnsv1.Zone{Name: z, Id: z})
	}
	return out, nil
}

func (p *provider) Records(ctx context.Context, zone string) ([]*dnsv1.Record, error) {
	if err := p.known(zone); err != nil {
		return nil, err
	}
	m := new(dns.Msg).SetAxfr(dns.Fqdn(zone))
	p.sign(m)
	t := &dns.Transfer{TsigSecret: p.secrets(), DialTimeout: p.timeout, ReadTimeout: p.timeout, WriteTimeout: p.timeout}
	ch, err := t.In(m, p.server)
	if err != nil {
		return nil, p.fail("zone transfer", zone, nil, err)
	}
	var out []*dnsv1.Record
	seen := map[string]bool{}
	for env := range ch {
		if env.Error != nil {
			if strings.Contains(env.Error.Error(), "bad xfr rcode") {
				return nil, connect.NewError(connect.CodePermissionDenied, fmt.Errorf("the DNS server %s refused a zone transfer of %s (%v): it needs %s", p.server, zone, env.Error, Perm))
			}
			return nil, p.fail("zone transfer", zone, nil, env.Error)
		}
		for _, rr := range env.RR {
			if rr.Header().Rrtype == dns.TypeSOA || rr.Header().Rrtype == dns.TypeTSIG {
				continue
			}
			r := toRecord(rr, zone)
			if k := r.Name + "|" + r.Type + "|" + r.Data; !seen[k] {
				seen[k] = true
				out = append(out, r)
			}
		}
	}
	return out, nil
}

func toRecord(rr dns.RR, zone string) *dnsv1.Record {
	h := rr.Header()
	r := &dnsv1.Record{Name: kit.Relative(h.Name, zone), Type: dns.TypeToString[h.Rrtype], TtlSeconds: h.Ttl}
	switch v := rr.(type) {
	case *dns.TXT:
		var b strings.Builder
		for _, t := range v.Txt { // miekg keeps each string escaped as in a zone file
			b.WriteString(kit.Unquote(`"` + t + `"`))
		}
		r.Data = b.String()
	case *dns.A:
		r.Data = v.A.String()
	case *dns.AAAA:
		r.Data = v.AAAA.String()
	case *dns.CNAME:
		r.Data = v.Target
	default:
		r.Data = strings.TrimSpace(strings.TrimPrefix(rr.String(), h.String()))
	}
	return r
}

func fromRecord(r *dnsv1.Record, zone string) (dns.RR, error) {
	data := r.Data
	if r.Type == "TXT" {
		data = kit.Quote(data)
	}
	ttl := r.TtlSeconds
	if ttl == 0 {
		ttl = 300
	}
	rr, err := dns.NewRR(fmt.Sprintf("%s %d IN %s %s", dns.Fqdn(kit.FQDN(r.Name, zone)), ttl, r.Type, data))
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("record %s %s %q is not valid DNS: %v", r.Name, r.Type, r.Data, err))
	}
	return rr, nil
}

func (p *provider) Set(ctx context.Context, zone string, recs []*dnsv1.Record) error {
	if err := p.known(zone); err != nil {
		return err
	}
	m := new(dns.Msg).SetUpdate(dns.Fqdn(zone))
	keys, want := kit.Group(recs)
	for _, k := range keys {
		var add []dns.RR
		for _, r := range want[k] {
			rr, err := fromRecord(r, zone)
			if err != nil {
				return err
			}
			add = append(add, rr)
		}
		m.RemoveRRset([]dns.RR{&dns.ANY{Hdr: dns.RR_Header{Name: dns.Fqdn(kit.FQDN(k.Name, zone)), Rrtype: dns.StringToType[k.Type], Class: dns.ClassINET}}})
		m.Insert(add)
	}
	return p.exchange(ctx, "update", zone, m)
}

func (p *provider) Delete(ctx context.Context, zone string, recs []*dnsv1.Record) ([]*dnsv1.Record, error) {
	have, err := p.Records(ctx, zone)
	if err != nil {
		return nil, err
	}
	var deleted []*dnsv1.Record
	var rrs []dns.RR
	for _, h := range have {
		for _, f := range recs {
			if kit.Matches(f, h) {
				rr, err := fromRecord(h, zone)
				if err != nil {
					return nil, err
				}
				rrs = append(rrs, rr)
				deleted = append(deleted, h)
				break
			}
		}
	}
	if len(rrs) == 0 {
		return nil, nil
	}
	m := new(dns.Msg).SetUpdate(dns.Fqdn(zone))
	m.Remove(rrs)
	return deleted, p.exchange(ctx, "update", zone, m)
}
