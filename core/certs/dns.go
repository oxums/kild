// Package certs holds what the core and routers share about public domains
// and certificates: the custom-domain DNS check, and where certificates live.
//
// A custom domain is ready when it resolves to the service's generated
// domain: a CNAME to it (Railway, Render and Vercel ask for the same), or, at
// a zone apex where a CNAME is not allowed (RFC 1912 §2.4), an ALIAS/ANAME or
// plain A/AAAA records that give the same addresses as the generated domain.
package certs

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
)

// Resolver is the part of *net.Resolver the check needs.
type Resolver interface {
	LookupCNAME(ctx context.Context, host string) (string, error)
	LookupHost(ctx context.Context, host string) ([]string, error)
}

// DNSStatus is the outcome of a check.
type DNSStatus struct {
	Ready bool `json:"ready" doc:"The domain points at the target."`
	// Message says what is missing and how to fix it; empty when ready.
	Message string `json:"message,omitempty" doc:"What is wrong and the record to create."`
	// Found is what the domain resolves to today (a CNAME target or addresses).
	Found []string `json:"found,omitempty" doc:"What the domain resolves to now."`
}

func canon(h string) string { return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".") }

// CheckDNS reports whether host points at target.
func CheckDNS(ctx context.Context, r Resolver, host, target string, also ...string) DNSStatus {
	host, target = canon(host), canon(target)
	if host == "" || target == "" {
		return DNSStatus{Message: "both the domain and its target are needed"}
	}
	if host == target {
		return DNSStatus{Ready: true}
	}
	record := fmt.Sprintf("add a CNAME record %s → %s (at a zone apex, use ALIAS or ANAME, which most DNS providers offer)", host, target)

	// CNAME: Go follows the chain to the canonical name, so compare canonical names.
	hostCanon, herr := r.LookupCNAME(ctx, host)
	if herr == nil && canon(hostCanon) != host {
		if canon(hostCanon) == target {
			return DNSStatus{Ready: true, Found: []string{target}}
		}
		if tc, err := r.LookupCNAME(ctx, target); err == nil && canon(tc) == canon(hostCanon) {
			return DNSStatus{Ready: true, Found: []string{canon(hostCanon)}}
		}
	}

	// ALIAS/ANAME or A/AAAA: every address of the host must be one of the target's.
	hostAddrs, err := r.LookupHost(ctx, host)
	if err != nil {
		var de *net.DNSError
		if errors.As(err, &de) && de.IsNotFound {
			return DNSStatus{Message: fmt.Sprintf("%s has no DNS record yet: %s. New records can take a few minutes to appear", host, record)}
		}
		return DNSStatus{Message: fmt.Sprintf("could not look up %s (%v): check the server's DNS, then try again", host, err)}
	}
	targetAddrs, err := r.LookupHost(ctx, target)
	if err != nil {
		return DNSStatus{Found: hostAddrs, Message: fmt.Sprintf("could not look up the target %s (%v): point a wildcard DNS record for the generated-domain base at this server", target, err)}
	}
	targetAddrs = slices.Concat(targetAddrs, also)
	slices.Sort(hostAddrs)
	if len(hostAddrs) > 0 && !slices.ContainsFunc(hostAddrs, func(a string) bool { return !slices.Contains(targetAddrs, a) }) {
		return DNSStatus{Ready: true, Found: hostAddrs}
	}
	found := hostAddrs
	if herr == nil && canon(hostCanon) != host {
		found = []string{canon(hostCanon)}
	}
	return DNSStatus{Found: found, Message: fmt.Sprintf("%s points to %s, not to %s (%s): %s",
		host, strings.Join(found, ", "), target, strings.Join(targetAddrs, ", "), strings.Replace(record, "add a", "change it to a", 1))}
}
