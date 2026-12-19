package cf

// The wildcard for generated names (D126): one proxied `*` CNAME and one
// wildcard ingress rule serve every name one label under it, so a new
// generated name needs no Cloudflare call. Sources: Cloudflare's wildcard DNS
// records reference (exact records win over the wildcard), Universal SSL
// limitations (first-level names only), the certificate_packs list API, and
// the tokens/verify APIs (user and account-owned tokens).

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"time"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/plugins/ingress/internal/base"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const (
	defaultAPIBase    = "https://api.cloudflare.com/client/v4"
	defaultRecordWarn = 150
	defaultRTTWarn    = 150
	defaultCertMins   = 60
)

// Names that never resolve on the internet, so Cloudflare cannot publish them.
var internalSuffixes = []string{"localhost", "internal", "local", "lan", "home.arpa"}

const tokenFix = "Create a token at dash.cloudflare.com → My Profile → API Tokens with Zone:Read, DNS:Edit, Cloudflare Tunnel:Edit (and SSL and Certificates:Read to check certificates), then paste it in Settings › Networking › Publishing."

// tokenFixDNSFree is tokenFix for DNS-free mode (D137): Kild writes no DNS, so the tunnel permission is enough.
const tokenFixDNSFree = "Create a token at dash.cloudflare.com → My Profile → API Tokens with Account → Cloudflare Tunnel → Edit (add Zone → Zone → Read and Zone → DNS → Read so Kild can check the * record, and SSL and Certificates → Read for the certificate), then paste it in Settings › Networking › Publishing."

func tokenFixFor(c *Config) string {
	if c.DNSFree {
		return tokenFixDNSFree
	}
	return tokenFix
}

// wildcardBase is the name the wildcard sits on: "*.apps.example.com" and a
// bare "apps.example.com" both give "apps.example.com"; "" gives "".
func wildcardBase(w string) string {
	w = strings.ToLower(strings.Trim(strings.TrimSpace(w), "."))
	return strings.TrimPrefix(w, "*.")
}

// covered: h is exactly one label under the wildcard base wb (or the
// wildcard itself), so the wildcard's record and rule serve it.
func covered(h, wb string) bool {
	if wb == "" {
		return false
	}
	if h == "*."+wb {
		return true
	}
	l, ok := strings.CutSuffix(h, "."+wb)
	return ok && l != "" && !strings.ContainsAny(l, ".*")
}

func zoneOr(zone string) string {
	if z := strings.ToLower(strings.Trim(zone, ".")); z != "" {
		return z
	}
	return "example.com"
}

// checkWildcard validates the wildcard setting; code is "" when it is fine.
func checkWildcard(w, zone string) (code, msg string) {
	if strings.TrimSpace(w) == "" {
		return "", ""
	}
	b, z := wildcardBase(w), zoneOr(zone)
	if strings.Contains(b, "*") || !base.ValidHost(b) {
		return "wildcard_shape", fmt.Sprintf("%q is not a wildcard Cloudflare accepts: Cloudflare and cloudflared take a wildcard only as the first label (*.apps.example.com), not apps.*.example.com or *.*.example.com. Use one like *.apps.%s", strings.TrimSpace(w), z)
	}
	for _, sfx := range internalSuffixes {
		if b == sfx || strings.HasSuffix(b, "."+sfx) {
			return "wildcard_outside_zone", fmt.Sprintf("*.%s ends in .%s, a name that never resolves on the internet, so Cloudflare cannot publish it: use a name under your Cloudflare zone, like *.apps.%s", b, sfx, z)
		}
	}
	if zone != "" && !base.HostUnder(b, zone) {
		return "wildcard_outside_zone", fmt.Sprintf("*.%s is not under %s, the zone this tunnel manages: use *.<something>.%s (or *.%s), or add another n/cf instance for that domain", b, z, z, z)
	}
	return "", ""
}

func quotaFix(wb string) string {
	if wb == "" {
		return "Set a wildcard in Settings › Networking › Publishing (one record for every generated name), or delete DNS records you don't use in Cloudflare (DNS › Records)."
	}
	return fmt.Sprintf("Delete DNS records you don't use in Cloudflare (DNS › Records); names one label under *.%s share one record.", wb)
}

func foreignWildcardProblem(wn string, foreign []record) *ingressv1.Problem {
	var desc []string
	for _, r := range foreign {
		desc = append(desc, r.Type+" → "+r.Content)
	}
	return &ingressv1.Problem{Code: "wildcard_record_foreign", Severity: "warning",
		What:    fmt.Sprintf("Cloudflare has a %s record Kild didn't make (%s)", wn, strings.Join(desc, ", ")),
		Why:     "Kild never changes records it didn't make, so each name under it gets its own DNS record instead of sharing the wildcard (Free zones allow 200 records).",
		Fix:     "Replace it in Settings › Networking › Publishing (the confirm dialog shows the record), or delete it in Cloudflare (DNS › Records).",
		Command: "replaceWildcardRecord"}
}

func appendOnce(ps []*ingressv1.Problem, p *ingressv1.Problem) []*ingressv1.Problem {
	for _, q := range ps {
		if q.Code == p.Code {
			return ps
		}
	}
	return append(ps, p)
}

func apiFor(c *Config) *api {
	return newAPI(cmp.Or(c.APIBase, defaultAPIBase), c.APIToken, time.Duration(max(1, cmp.Or(c.TimeoutSeconds, 20)))*time.Second)
}

// ---- certificate (owner decision D5) ----

// certCheck is what Cloudflare said about the wildcard's certificate.
type certCheck struct {
	base  string    // the wildcard base it is about
	state string    // ok, missing, unknown
	why   string    // for unknown: why it could not be checked
	at    time.Time // zero: check again at the next chance
	// noZone: checked without the zone (DNS-free, tunnel-only token); look again once the zone is visible
	noZone bool
}

func lookupCert(ctx context.Context, a *api, zoneID, wb string) certCheck {
	if zoneID == "" {
		return certCheck{base: wb, at: time.Now(), state: "unknown", noZone: true, why: "the token can't see the zone (no Zone → Zone → Read), so Kild can't list its certificates"}
	}
	packs, err := a.certPacks(ctx, zoneID)
	cc := certCheck{base: wb, at: time.Now()}
	switch {
	case err == nil:
		cc.state = "missing"
		for _, p := range packs {
			for _, h := range p.Hosts {
				if p.Status == "active" && strings.EqualFold(h, "*."+wb) {
					cc.state = "ok"
				}
			}
		}
	case denied(err):
		cc.state, cc.why = "unknown", "the token lacks Zone → SSL and Certificates → Read, so Kild can't list the zone's certificates"
	default:
		cc.state, cc.why, cc.at = "unknown", err.Error(), time.Time{}
	}
	return cc
}

// certState is the state ExposureStatus reports for c's wildcard.
func certState(cc certCheck, c *Config) string {
	st := cc.state
	if cc.base != wildcardBase(c.Wildcard) || st == "" {
		st = "unknown"
	}
	if st == "unknown" && c.HaveCertificate {
		return "override"
	}
	return st
}

// certProblem says what is wrong with the wildcard's certificate; nil: nothing.
// An error means the names under the wildcard are not published as working.
func certProblem(cc certCheck, c *Config) *ingressv1.Problem {
	wb := wildcardBase(c.Wildcard)
	if wb == "" {
		return nil
	}
	zone := strings.ToLower(strings.Trim(c.Zone, "."))
	deep := wb != zone
	switch certState(cc, c) {
	case "missing":
		if !deep {
			return &ingressv1.Problem{Code: "wildcard_cert", Severity: "warning",
				What: fmt.Sprintf("No active Cloudflare certificate covers *.%s yet", wb),
				Why:  "Universal SSL normally covers it; it may be turned off or still being issued, and until it is active browsers get a certificate error.",
				Fix:  "In Cloudflare › SSL/TLS › Edge Certificates, turn on Universal SSL or wait until it shows Active, then Check again."}
		}
		return &ingressv1.Problem{Code: "wildcard_cert", Severity: "error",
			What: fmt.Sprintf("*.%s is more than one level below %s, and no active Cloudflare certificate covers it", wb, zone),
			Why:  fmt.Sprintf("Cloudflare's free Universal certificate covers only *.%s, so browsers get a certificate error (typically ERR_SSL_VERSION_OR_CIPHER_MISMATCH) on every name there.", zone),
			Fix:  fmt.Sprintf("Use *.%s, or in Cloudflare › SSL/TLS › Edge Certificates order an advanced certificate for *.%s or turn on Total TLS (both need Advanced Certificate Manager), then Check again.", zone, wb)}
	case "unknown":
		why := cmp.Or(cc.why, "it has not been checked yet")
		p := &ingressv1.Problem{Code: "wildcard_cert_unknown", Severity: "warning",
			What:    fmt.Sprintf("Couldn't check the certificate for *.%s", wb),
			Why:     "Kild couldn't check: " + why + ".",
			Fix:     fmt.Sprintf("Give the token Zone → SSL and Certificates → Read (dash.cloudflare.com → My Profile → API Tokens), or confirm you have a certificate for *.%s with \"I have a certificate\" in Settings › Networking › Publishing.", wb),
			Command: "haveCertificate"}
		if deep {
			p.Severity = "error"
			p.Why += fmt.Sprintf(" *.%s is more than one level below %s, which Cloudflare's free Universal certificate does not cover, so Kild publishes names there only once a certificate is confirmed.", wb, zone)
		}
		return p
	}
	return nil
}

// certDue: the wildcard's certificate should be looked up again.
func (x *exposure) certDue() bool {
	c := x.cfg.Get()
	wb := wildcardBase(c.Wildcard)
	if wb == "" {
		return false
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	every := time.Duration(max(1, cmp.Or(c.CertCheckMins, defaultCertMins))) * time.Minute
	return x.cert.base != wb || x.cert.at.IsZero() || time.Since(x.cert.at) >= every || x.cert.noZone && x.st.ZoneID != ""
}

func (x *exposure) checkCert(ctx context.Context, a *api, zoneID, wb string) {
	cc := lookupCert(ctx, a, zoneID, wb)
	x.mu.Lock()
	x.cert = cc
	x.mu.Unlock()
}

// certHostError is the error every covered host carries while the wildcard's
// certificate is not verified (or confirmed); "" when it is fine.
func (x *exposure) certHostError() string {
	x.mu.Lock()
	cc := x.cert
	x.mu.Unlock()
	if p := certProblem(cc, x.cfg.Get()); p != nil && p.Severity == "error" {
		return p.What + ". " + p.Why + " " + p.Fix
	}
	return ""
}

// ExposureStatus is base.ExposureStatuser. GetStatus calls it holding base's
// lock: take only x.mu.
func (x *exposure) ExposureStatus() *ingressv1.ExposureStatus {
	c := x.cfg.Get()
	x.mu.Lock()
	defer x.mu.Unlock()
	es := &ingressv1.ExposureStatus{DnsRecords: uint32(max(0, x.recTotal)), DnsRecordsKild: uint32(max(0, x.recKild))}
	if x.st.TunnelID != "" {
		es.RecordTarget = x.st.TunnelID + ".cfargotunnel.com"
	}
	if c.DNSFree {
		es.WildcardRecord = cmp.Or(x.wildRecord, "unknown")
	}
	if wb := wildcardBase(c.Wildcard); wb != "" {
		es.Wildcard, es.Certificate, es.GeneratedBases = "*."+wb, certState(x.cert, c), []string{wb}
		if p := certProblem(x.cert, c); p != nil {
			es.Problems = append(es.Problems, p)
		}
	}
	es.Problems = append(es.Problems, x.dnsProblems...)
	if c.Connector == "process" {
		es.Tunnel = x.conn.health()
		if p := rttProblem(es.Tunnel, c); p != nil {
			es.Problems = append(es.Problems, p)
		}
	}
	return es
}

// rttProblem warns when the tunnel's round trip to the edge is over rttWarnMillis (D168).
func rttProblem(h *ingressv1.TunnelHealth, c *Config) *ingressv1.Problem {
	limit := cmp.Or(c.RTTWarnMillis, defaultRTTWarn)
	if h == nil || h.RttMs <= float64(limit) {
		return nil
	}
	where := "Cloudflare's edge"
	if len(h.Locations) > 0 {
		where += " (" + strings.Join(h.Locations, ", ") + ")"
	}
	return &ingressv1.Problem{Code: "tunnel_rtt", Severity: "warning",
		What: fmt.Sprintf("The tunnel's round trip to %s is %.0f ms, over %d ms", where, h.RttMs, limit),
		Why: fmt.Sprintf("Every request through the tunnel crosses this leg, so it adds at least this much. cloudflared measures it over QUIC (%d packets lost so far): "+
			"a network that shapes or drops UDP, or a distant edge location, raises it.", h.LostPackets),
		Fix: "Set Tunnel protocol to http2 in n/cf's settings and compare the requests' timing (the Server-Timing header; see the guide on slow requests behind Cloudflare Tunnel). " +
			"The warning level is n/cf's \"Warn at tunnel round trip\" (rttWarnMillis).",
		Command: "protocol"}
}

// ---- Test (the dry-run checks; reads only, changes nothing) ----

type steps struct {
	out  []*componentv1.TestStep
	last time.Time
}

func (s *steps) add(id, state, what, why, fix, command string) {
	now := time.Now()
	s.out = append(s.out, &componentv1.TestStep{Id: id, State: state, Ok: state != "error", Name: what, Message: why, Fix: fix, Command: command, DurationMs: now.Sub(s.last).Milliseconds()})
	s.last = now
}

func (s *steps) skip(why string, ids ...string) {
	for _, id := range ids {
		s.add(id, "skipped", testNames[id], why, "", "")
	}
}

var testNames = map[string]string{
	"token": "API token", "zone": "Zone", "tunnel": "Tunnel permission", "wildcard_shape": "Wildcard",
	"wildcard_record": "Wildcard DNS record", "exact_records": "Records under the wildcard", "certificate": "Certificate",
	"records": "DNS record count", "cloudflared": "cloudflared",
}

func (x *exposure) test(ctx context.Context, raw json.RawMessage) *componentv1.TestConfigResponse {
	c, err := sdk.Decode[Config](raw)
	if err != nil {
		return &componentv1.TestConfigResponse{Message: err.Error()}
	}
	a := apiFor(&c)
	s := &steps{last: time.Now()}
	wb := wildcardBase(c.Wildcard)
	zoneName := strings.ToLower(strings.Trim(c.Zone, "."))

	// token: user tokens verify at /user/tokens/verify; account-owned ones
	// only at /accounts/{id}/tokens/verify, so try that once the zone names the account.
	var z zone
	var zerr, accErr error
	looked := false
	// account resolves the tunnel's account when the token can't see the zone (DNS-free only).
	account := func() {
		if zerr != nil && c.DNSFree && zoneHidden(zerr) && z.Account.ID == "" {
			z.Account.ID, accErr = resolveAccount(ctx, a, &c, zerr)
		}
	}
	tv, terr := a.verifyToken(ctx, "/user/tokens/verify")
	if terr != nil && zoneName != "" {
		z, zerr = a.zone(ctx, zoneName)
		looked = true
		account()
		if z.Account.ID != "" {
			tv, terr = a.verifyToken(ctx, "/accounts/"+z.Account.ID+"/tokens/verify")
		}
	}
	switch {
	case c.APIToken == "":
		s.add("token", "error", "No API token", "n/cf needs a Cloudflare API token to manage the tunnel and DNS.", tokenFixFor(&c), "")
	case terr != nil:
		s.add("token", "error", "Cloudflare does not accept the API token", terr.Error(), tokenFixFor(&c), "")
	case tv.Status != "active":
		s.add("token", "error", "The API token is "+tv.Status, fmt.Sprintf("Cloudflare says this API token is %s (GET /user/tokens/verify).", tv.Status), tokenFixFor(&c), "")
	default:
		s.add("token", "ok", "The API token is active", "", "", "")
	}
	rest := []string{"zone", "tunnel", "wildcard_shape", "wildcard_record", "exact_records", "certificate", "records"}
	if s.out[0].State == "error" {
		s.skip("Needs a working API token.", rest...)
		x.testCloudflared(s, &c)
		return summary(s)
	}

	if !looked && zoneName != "" {
		z, zerr = a.zone(ctx, zoneName)
		account()
	}
	zoneVisible := zoneName != "" && zerr == nil
	switch {
	case zoneName == "":
		s.add("zone", "error", "No zone set", "n/cf publishes names under one Cloudflare zone, like example.com.", "Set \"Zone\" in Settings › Networking › Publishing (or Settings › Components › n/cf).", "zone")
	case zerr != nil && accErr != nil:
		s.add("zone", "error", "Kild can't find the Cloudflare account", accErr.Error(), "Set \"Account ID\" (Settings › Components › n/cf), or give the token Zone → Zone → Read on "+zoneName+".", "accountId")
	case zerr != nil && z.Account.ID != "":
		s.add("zone", "warn", "The token can't see the zone "+zoneName,
			"DNS-free mode needs no zone permission: Kild makes no DNS records and found the account ("+z.Account.ID+"). It just can't check the * record or the certificate.",
			"To let Kild check them, give the token Zone → Zone → Read and Zone → DNS → Read on "+zoneName+".", "")
	case zerr != nil:
		s.add("zone", "error", "Cloudflare doesn't show the zone "+zoneName, zerr.Error(), "Add the domain to Cloudflare, or give the token Zone → Zone → Read on it.", "")
	default:
		s.add("zone", "ok", "Zone "+zoneName+" is visible", "", "", "")
	}
	if s.out[1].State == "error" {
		s.skip(map[bool]string{true: "Needs the account.", false: "Needs the zone."}[c.DNSFree], rest[1:]...)
		x.testCloudflared(s, &c)
		return summary(s)
	}

	if err := a.listTunnels(ctx, z.Account.ID); err != nil {
		s.add("tunnel", "error", "The token can't manage Cloudflare Tunnels", err.Error(), "Give the token Account → Cloudflare Tunnel → Edit (dash.cloudflare.com → My Profile → API Tokens).", "")
	} else {
		s.add("tunnel", "ok", "The token can manage Cloudflare Tunnels", "", "", "")
	}

	shapeOK := false
	if wb == "" && c.DNSFree {
		s.add("wildcard_shape", "error", "DNS-free mode needs a wildcard", "Kild publishes only names under the * record you made, and none is set.", "Set a wildcard like *.apps."+zoneName+", or turn DNS-free off so Kild makes a record per name.", "wildcard")
	} else if wb == "" {
		s.add("wildcard_shape", "skipped", "No wildcard set", "Each name gets its own DNS record, and every record counts against the zone's quota (200 on Free).", "Set a wildcard like *.apps."+zoneName+" or *."+zoneName+" to publish generated names with one record.", "wildcard")
	} else if code, msg := checkWildcard(c.Wildcard, c.Zone); code != "" {
		s.add("wildcard_shape", "error", "The wildcard can't be used", msg, "Use *."+zoneName+" or *.<name>."+zoneName+".", "wildcard")
	} else {
		shapeOK = true
		s.add("wildcard_shape", "ok", "*."+wb+" is a wildcard Cloudflare accepts", "", "", "")
	}

	var recs []record
	rerr := errors.New("the token can't see the zone")
	if zoneVisible {
		recs, rerr = a.records(ctx, z.ID)
	}
	switch {
	case !shapeOK:
		s.skip("Needs a valid wildcard.", "wildcard_record", "exact_records")
	case c.DNSFree:
		zoneWhy := ""
		if !zoneVisible {
			zoneWhy = "the token can't see the zone " + zoneName + " (no Zone → Zone → Read)"
		}
		x.testDNSFree(s, &c, recs, rerr, wb, zoneWhy)
	case rerr != nil:
		s.add("wildcard_record", "error", "Couldn't read the zone's DNS records", rerr.Error(), "Give the token Zone → DNS → Edit on "+zoneName+".", "")
		s.skip("Needs the zone's DNS records.", "exact_records")
	default:
		x.testRecords(s, &c, recs, wb)
	}

	if !shapeOK {
		s.skip("Needs a valid wildcard.", "certificate")
	} else {
		cc := lookupCert(ctx, a, z.ID, wb)
		switch p := certProblem(cc, &c); {
		case p != nil:
			s.add("certificate", map[string]string{"error": "error", "warning": "warn"}[p.Severity], p.What, p.Why, p.Fix, p.Command)
		case certState(cc, &c) == "override":
			s.add("certificate", "ok", "You confirmed a certificate for *."+wb, "The token can't list certificates, so Kild relies on \"I have a certificate\".", "", "haveCertificate")
		default:
			s.add("certificate", "ok", "An active Cloudflare certificate covers *."+wb, "", "", "")
		}
	}

	if c.DNSFree {
		s.add("records", "skipped", "Kild adds no DNS records", "DNS-free mode: the zone's record quota is yours to manage.", "", "")
	} else if rerr != nil {
		s.skip("Needs the zone's DNS records.", "records")
	} else if warn := cmp.Or(c.RecordWarn, defaultRecordWarn); len(recs) >= warn {
		s.add("records", "warn", fmt.Sprintf("The zone holds %d DNS records", len(recs)), fmt.Sprintf("That is at or above the warning level (%d); Cloudflare caps records per zone (200 on Free, 3,500 on Pro and above), and at the cap no new name can be published.", warn), quotaFix(wb), "recordWarn")
	} else {
		s.add("records", "ok", fmt.Sprintf("The zone holds %d DNS records", len(recs)), fmt.Sprintf("Below the warning level (%d).", warn), "", "")
	}
	x.testCloudflared(s, &c)
	return summary(s)
}

func (x *exposure) testRecords(s *steps, c *Config, recs []record, wb string) {
	tag, wn := x.tag(), "*."+wb
	x.mu.Lock()
	target := x.st.TunnelID + ".cfargotunnel.com"
	known := x.st.TunnelID != ""
	x.mu.Unlock()
	var foreign []record
	mine := false
	shadow := map[string]bool{}
	for _, r := range recs {
		n := strings.ToLower(r.Name)
		switch {
		case n == wn && (r.Comment == tag || known && pointsAt(r, target)):
			mine = true
		case n == wn:
			foreign = append(foreign, r)
		case covered(n, wb) && r.Comment != tag:
			shadow[n] = true
		}
	}
	switch {
	case len(foreign) > 0 && c.ReplaceWildcard:
		p := foreignWildcardProblem(wn, foreign)
		s.add("wildcard_record", "warn", p.What, "\"Replace a wildcard record Kild didn't make\" is on, so Kild turns it into the tunnel's record when it publishes.", "Turn it off in Settings › Networking › Publishing to keep the record.", "replaceWildcardRecord")
	case len(foreign) > 0:
		p := foreignWildcardProblem(wn, foreign)
		s.add("wildcard_record", "warn", p.What, p.Why, p.Fix, p.Command)
	case mine:
		s.add("wildcard_record", "ok", "Kild's "+wn+" record exists", "", "", "")
	default:
		s.add("wildcard_record", "ok", "No record at "+wn+" yet", "Kild creates it when it publishes.", "", "")
	}
	if len(shadow) == 0 {
		s.add("exact_records", "ok", "No record Kild didn't make sits under "+wn, "", "", "")
		return
	}
	names := make([]string, 0, len(shadow))
	for n := range shadow {
		names = append(names, n)
	}
	sort.Strings(names)
	shown := strings.Join(names[:min(5, len(names))], ", ")
	if len(names) > 5 {
		shown += fmt.Sprintf(" and %d more", len(names)-5)
	}
	s.add("exact_records", "warn", fmt.Sprintf("%d names under %s have records Kild didn't make", len(names), wn),
		"An exact record wins over the wildcard, so these names never reach the tunnel: "+shown+".",
		"Delete the ones Kild should serve in Cloudflare (DNS › Records); a generated name that lands on one of them shows this error on its domain.", "")
}

// testDNSFree is testRecords for DNS-free mode: it checks the record the admin made.
func (x *exposure) testDNSFree(s *steps, c *Config, recs []record, err error, wb, zoneWhy string) {
	x.mu.Lock()
	tunnelID := x.st.TunnelID
	x.mu.Unlock()
	wn := "*." + wb
	if tunnelID == "" {
		s.add("wildcard_record", "ok", "The tunnel is made when you save", "Then Settings › Networking › Publishing shows the exact "+wn+" record to create (a proxied CNAME to <tunnel id>.cfargotunnel.com).", "", "")
		s.skip("Needs the tunnel.", "exact_records")
		return
	}
	target := tunnelID + ".cfargotunnel.com"
	v := judgeWildcard(recs, err, wn, target, zoneWhy)
	zone := strings.ToLower(strings.Trim(c.Zone, "."))
	if p := wildcardRecordProblem(v, wb, target, zone); p != nil {
		// A warning, not an error: the record can come after this is saved.
		s.add("wildcard_record", "warn", p.What, p.Why, p.Fix, p.Command)
	} else {
		s.add("wildcard_record", "ok", wn+" points at the tunnel", wildcardRecordText(wb, target), "", "")
	}
	if v.state == "unknown" {
		s.skip("Needs the zone's DNS records.", "exact_records")
		return
	}
	var shadow []string
	for _, r := range recs {
		if n := strings.ToLower(r.Name); n != wn && covered(n, wb) && !pointsAt(r, target) {
			shadow = append(shadow, n)
		}
	}
	if len(shadow) == 0 {
		s.add("exact_records", "ok", "No record under "+wn+" bypasses the tunnel", "", "", "")
		return
	}
	sort.Strings(shadow)
	shown := strings.Join(shadow[:min(5, len(shadow))], ", ")
	if len(shadow) > 5 {
		shown += fmt.Sprintf(" and %d more", len(shadow)-5)
	}
	s.add("exact_records", "warn", fmt.Sprintf("%d names under %s have their own records", len(shadow), wn),
		"An exact record wins over the wildcard, so these names never reach the tunnel: "+shown+".",
		"Delete the ones Kild should serve in Cloudflare (DNS › Records).", "")
}

func (x *exposure) testCloudflared(s *steps, c *Config) {
	if c.Connector == "external" {
		s.add("cloudflared", "skipped", "You run cloudflared yourself", "Connector is external, so Kild doesn't start it.", "", "")
		return
	}
	path := cmp.Or(c.Cloudflared, "cloudflared")
	if p, err := exec.LookPath(path); err != nil {
		s.add("cloudflared", "error", "cloudflared is not installed", fmt.Sprintf("%q was not found on this host, and Kild runs it to connect the tunnel.", path),
			hostreq.Cloudflared.Fix()+"; or set \"cloudflared command\" to its full path, or set Connector to external and run it yourself.", "")
	} else {
		s.add("cloudflared", "ok", "cloudflared is installed", p, "", "")
	}
}

func summary(s *steps) *componentv1.TestConfigResponse {
	var errs, warns []string
	for _, st := range s.out {
		switch st.State {
		case "error":
			errs = append(errs, st.Name)
		case "warn":
			warns = append(warns, st.Name)
		}
	}
	res := &componentv1.TestConfigResponse{Ok: len(errs) == 0, Steps: s.out}
	switch {
	case len(errs) > 0:
		res.Message = fmt.Sprintf("%d of %d checks failed: %s", len(errs), len(s.out), errs[0])
	case len(warns) > 0:
		res.Message = fmt.Sprintf("Ready, with %d warning(s): %s", len(warns), warns[0])
	default:
		res.Message = "Ready: every check passed"
	}
	return res
}
