package cf

// DNS-free mode (D137): the admin made the wildcard's record themselves
// ("I made the * record myself"), so Kild never creates, changes or deletes
// a DNS record. It keeps the tunnel's ingress rules, publishes only names one
// label under the wildcard, and reads the zone (when the token may) to check
// that the * record is a proxied CNAME to <tunnel>.cfargotunnel.com.
// Sources: Cloudflare Tunnel "DNS records" (a proxied CNAME to
// <UUID>.cfargotunnel.com, only for records in the same account), the
// wildcard DNS records reference (exact records win; the apex is not
// covered), and the API token permissions list (Cloudflare Tunnel Edit is an
// account permission; DNS Read and Zone Read are zone permissions).

import (
	"context"
	"errors"
	"fmt"
	"strings"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// wildcardRecordText is the record the admin creates, in one line to copy.
func wildcardRecordText(wb, target string) string {
	return fmt.Sprintf("*.%s CNAME %s (proxied)", wb, target)
}

// outsideWildcard explains why DNS-free mode can't publish h.
func outsideWildcard(h, wb string) string {
	if wb == "" {
		return fmt.Sprintf("n/cf is in DNS-free mode (\"I made the * record myself\") but has no wildcard, so %s has no DNS record and never reaches the tunnel: set a wildcard in Settings › Networking › Publishing, or turn DNS-free off", h)
	}
	label, _, _ := strings.Cut(h, ".")
	if label == "*" || label == "" {
		label = "app"
	}
	return fmt.Sprintf("%s is not one label under *.%s, and n/cf is in DNS-free mode (\"I made the * record myself\"): Kild makes no DNS record for it, so it would never reach the tunnel. Use a name like %s.%s, or turn DNS-free off in Settings › Networking › Publishing so Kild makes its record",
		h, wb, label, wb)
}

// pointsAt: r is a proxied CNAME to target, so Cloudflare sends its names to the tunnel.
func pointsAt(r record, target string) bool {
	return strings.EqualFold(r.Type, "CNAME") && strings.EqualFold(strings.TrimSuffix(r.Content, "."), target) && r.Proxied
}

// zoneHiddenError: the token sees no zone by that name.
type zoneHiddenError struct{ msg string }

func (e *zoneHiddenError) Error() string { return e.msg }

// zoneHidden: the zone could not be read for lack of permission (not a network error).
func zoneHidden(err error) bool {
	var zh *zoneHiddenError
	return denied(err) || errors.As(err, &zh)
}

// resolveAccount finds the account the tunnel lives in when the token can't
// see the zone: the accountId setting, else the only account the token sees.
func resolveAccount(ctx context.Context, a *api, c *Config, zoneErr error) (string, error) {
	if id := strings.TrimSpace(c.AccountID); id != "" {
		return id, nil
	}
	accs, err := a.accounts(ctx)
	var why string
	switch {
	case err != nil:
		why = "listing its accounts failed too (" + err.Error() + ")"
	case len(accs) == 1:
		return accs[0].ID, nil
	case len(accs) == 0:
		why = "it sees no account"
	default:
		names := make([]string, 0, len(accs))
		for _, ac := range accs {
			names = append(names, ac.Name+" "+ac.ID)
		}
		why = fmt.Sprintf("it sees %d accounts (%s)", len(accs), strings.Join(names, ", "))
	}
	return "", fmt.Errorf("n/cf can't tell which Cloudflare account holds the tunnel: the token can't read the zone %s (%v), and %s. "+
		"Set \"Account ID\" in Settings → Components → n/cf (the 32-character id after dash.cloudflare.com/ in the dashboard's address), or give the token Zone → Zone → Read on %s",
		c.Zone, zoneErr, why, c.Zone)
}

// wildcardVerdict is what Cloudflare shows at the wildcard's name.
type wildcardVerdict struct {
	state string   // ok, missing, wrong, unknown
	why   string   // unknown: why it could not be read; wrong: what is there
	got   []record // the records at the name
}

// judgeWildcard reads the * record out of recs (err: they could not be read).
func judgeWildcard(recs []record, err error, wn, target, zoneWhy string) wildcardVerdict {
	switch {
	case zoneWhy != "":
		return wildcardVerdict{state: "unknown", why: zoneWhy}
	case denied(err):
		return wildcardVerdict{state: "unknown", why: "the token can't read the zone's DNS records (it has no Zone → DNS → Read)"}
	case err != nil:
		return wildcardVerdict{state: "unknown", why: "reading the zone's DNS records failed: " + err.Error()}
	}
	v := wildcardVerdict{state: "missing"}
	for _, r := range recs {
		if strings.EqualFold(strings.TrimSuffix(r.Name, "."), wn) {
			v.got = append(v.got, r)
		}
	}
	if len(v.got) == 0 {
		return v
	}
	if len(v.got) == 1 && pointsAt(v.got[0], target) {
		v.state = "ok"
		return v
	}
	v.state = "wrong"
	var desc []string
	for _, r := range v.got {
		desc = append(desc, fmt.Sprintf("%s → %s (%s)", r.Type, r.Content, map[bool]string{true: "proxied", false: "DNS only"}[r.Proxied]))
	}
	v.why = strings.Join(desc, ", ")
	return v
}

// wildcardRecordProblem says what to do about the * record; nil when it is fine.
func wildcardRecordProblem(v wildcardVerdict, wb, target, zone string) *ingressv1.Problem {
	wn, rec := "*."+wb, wildcardRecordText(wb, target)
	how := fmt.Sprintf("In Cloudflare › DNS › Records, add: Type CNAME, Name %s, Target %s, Proxy status Proxied (Settings › Networking › Publishing shows it with copy buttons).", strings.TrimSuffix(wn, "."+zone), target)
	switch v.state {
	case "missing":
		return &ingressv1.Problem{Code: "wildcard_record_missing", Severity: "error",
			What: fmt.Sprintf("Cloudflare has no %s record", wn),
			Why:  "DNS-free mode: Kild makes no DNS records, so names under the wildcard don't reach the tunnel until you create it.",
			Fix:  how, Command: rec}
	case "wrong":
		why := "Cloudflare sends names under the wildcard where that record points, so they don't reach the tunnel."
		if len(v.got) == 1 && strings.EqualFold(v.got[0].Type, "CNAME") && strings.EqualFold(strings.TrimSuffix(v.got[0].Content, "."), target) {
			why = "A CNAME to cfargotunnel.com works only when proxied (the orange cloud); as DNS only, visitors can't resolve it."
		}
		return &ingressv1.Problem{Code: "wildcard_record_wrong", Severity: "error",
			What: fmt.Sprintf("%s is %s, not the tunnel", wn, v.why),
			Why:  why,
			Fix:  fmt.Sprintf("Edit it in Cloudflare › DNS › Records to Type CNAME, Target %s, Proxied (delete any other record at %s: a CNAME can't share its name).", target, wn), Command: rec}
	case "unknown":
		return &ingressv1.Problem{Code: "wildcard_record_unknown", Severity: "warning",
			What: fmt.Sprintf("Kild can't check the %s record", wn),
			Why:  fmt.Sprintf("Kild couldn't check: %s. Names under the wildcard are published as long as the record is there.", v.why),
			Fix:  fmt.Sprintf("Nothing to do if you created %s. To let Kild check it, give the token Zone → Zone → Read and Zone → DNS → Read on %s (dash.cloudflare.com → My Profile → API Tokens).", rec, zone), Command: rec}
	}
	return nil
}

// recordDue: DNS-free and the * record was missing or wrong, so the loop
// looks again every retrySeconds (the admin may have fixed it since).
func (x *exposure) recordDue() bool {
	if !x.cfg.Get().DNSFree {
		return false
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.wildRecord == "missing" || x.wildRecord == "wrong"
}

// verifyDNS is syncDNS for DNS-free mode: it reads the zone (when it may) and
// writes nothing. zoneWhy: why the zone itself can't be read ("" when it can).
func (x *exposure) verifyDNS(ctx context.Context, a *api, st persisted, cov []string, wb, zoneWhy string) dnsResult {
	c := x.cfg.Get()
	zone := strings.ToLower(strings.Trim(c.Zone, "."))
	wn, target, tag := "*."+wb, st.TunnelID+".cfargotunnel.com", x.tag()
	res := dnsResult{hostErr: map[string]string{}, hostOK: map[string]bool{}, hostNote: map[string]string{}}
	var recs []record
	var err error
	if zoneWhy == "" {
		recs, err = a.records(ctx, st.ZoneID)
	}
	v := judgeWildcard(recs, err, wn, target, zoneWhy)
	res.wildcard = v.state
	if p := wildcardRecordProblem(v, wb, target, zone); p != nil {
		res.problems = append(res.problems, p)
	}
	byName := map[string][]record{}
	var left []string
	for _, r := range recs {
		n := strings.ToLower(strings.TrimSuffix(r.Name, "."))
		byName[n] = append(byName[n], r)
		if r.Comment == tag {
			res.kild++
			if n != wn {
				left = append(left, n)
			}
		}
	}
	res.total = len(recs)
	for _, h := range cov {
		switch v.state {
		case "ok":
			// An exact record wins over the wildcard: one that doesn't point at the tunnel shadows h.
			if ex := byName[h]; h != wn && len(ex) > 0 && (len(ex) != 1 || !pointsAt(ex[0], target)) {
				res.hostErr[h] = fmt.Sprintf("%s has its own %s record, and an exact record wins over the wildcard, so this name never reaches the tunnel: delete it in Cloudflare (DNS › Records), or pick another name", h, ex[0].Type)
				res.problems = append(res.problems, &ingressv1.Problem{Code: "record_shadowed", Severity: "error", Host: h,
					What: fmt.Sprintf("%s has its own %s record", h, ex[0].Type),
					Why:  "An exact DNS record wins over the wildcard, so this name never reaches the tunnel.",
					Fix:  "Delete it in Cloudflare (DNS › Records), or pick another name."})
				continue
			}
			res.hostOK[h] = true
		case "unknown":
			res.hostOK[h] = true // the admin said they made it; Kild just can't look
			res.hostNote[h] = "published; the " + wn + " record is unverified: " + v.why
		default:
			p := wildcardRecordProblem(v, wb, target, zone)
			res.hostErr[h] = p.What + ". " + p.Why + " " + p.Fix
		}
	}
	if len(left) > 0 {
		shown := strings.Join(left[:min(5, len(left))], ", ")
		if len(left) > 5 {
			shown += fmt.Sprintf(" and %d more", len(left)-5)
		}
		res.problems = append(res.problems, &ingressv1.Problem{Code: "kild_records_left", Severity: "warning",
			What: fmt.Sprintf("%d DNS %s Kild made before DNS-free mode %s still in Cloudflare", len(left), map[bool]string{true: "record", false: "records"}[len(left) == 1], map[bool]string{true: "is", false: "are"}[len(left) == 1]),
			Why:  "DNS-free mode never deletes records. They still point at the tunnel, which answers 404 for names outside " + wn + ": " + shown + ".",
			Fix:  "Delete them in Cloudflare (DNS › Records; their comment says \"" + tag + "\"), or turn DNS-free off and Kild removes the ones no route uses."})
	}
	return res
}
