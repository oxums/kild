package deploy

import "strings"

// Wildcard cover (D153): a custom domain one label under a
// publisher's base (router: ui.forms.domains.base, n/cf: its wildcard, n/ts:
// the tailnet) is already answered by that publisher's wildcard DNS record
// and certificate, so it needs no DNS record of its own and is served at
// once, like a generated name. One label only: a wildcard certificate covers
// exactly one label (RFC 6125 §6.4.3, CA/B Baseline Requirements), Cloudflare
// Universal SSL likewise, and claimRoutes hands an exposure only names one
// label under its base. The apex itself is never covered (a * record does not
// match it, RFC 4592 §2.2.1).

// CanonHost is host as Kild compares names: lower case, no spaces, no trailing dot.
func CanonHost(h string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
}

// ValidLabel reports a DNS label Kild makes names of: letters, digits and
// dashes, not at either end, 1 to 63 characters (RFC 1035 §2.3.1, RFC 1123).
func ValidLabel(l string) bool {
	if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
		return false
	}
	for _, c := range l {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

// WildcardCover is the publisher whose wildcard answers host (ok false when
// none does). When several have the base, an enabled exposure wins over the
// router, the first in order, as claimRoutes routes it.
func WildcardCover(pubs []Publisher, host string) (Publisher, bool) {
	label, rest, ok := strings.Cut(CanonHost(host), ".")
	if !ok || !ValidLabel(label) {
		return Publisher{}, false
	}
	var router *Publisher
	for i, p := range pubs {
		if p.Base == "" || CanonHost(p.Base) != rest {
			continue
		}
		if p.Kind != PublishRouter {
			if p.Enabled && !internalSuffix(rest) {
				return p, true
			}
			continue
		}
		if router == nil {
			router = &pubs[i]
		}
	}
	if router != nil {
		return *router, true
	}
	return Publisher{}, false
}

// CoverNote says why host is not covered although it sits under a
// publisher's base: the apex, or more than one label deep. "" otherwise.
func CoverNote(pubs []Publisher, host string) string {
	h := CanonHost(host)
	for _, p := range pubs {
		b := CanonHost(p.Base)
		switch {
		case b == "":
		case h == b:
			return h + " is the wildcard's own apex: *." + b + " does not cover it, so it needs its own DNS record (A, or ALIAS/ANAME) like any custom domain."
		case strings.HasSuffix(h, "."+b) && strings.Contains(strings.TrimSuffix(h, "."+b), "."):
			return h + " is more than one level under *." + b + ": a wildcard certificate covers one level only (RFC 6125), so it needs its own DNS record. " +
				"Use a single label, like " + strings.ReplaceAll(strings.TrimSuffix(h, "."+b), ".", "-") + "." + b + ", to be served at once."
		}
	}
	return ""
}
