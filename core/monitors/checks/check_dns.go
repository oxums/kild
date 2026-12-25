package checks

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// runDNS looks a name up and compares the answer. NXDOMAIN, a timeout and a
// wrong value each get their own words and reason.
func runDNS(ctx context.Context, s Spec, o Options, timeout time.Duration) Result {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	r, by := net.DefaultResolver, "the system resolver"
	var local atomic.Bool // the resolver wraps dial errors in its own text, so remember a refused local dial here
	if s.Resolver != "" {
		addr, err := resolverAddr(s.Resolver)
		if err != nil {
			return Result{Value: -1, Reason: "error", Message: err.Error()}
		}
		by = addr
		d := o.dialer(timeout)
		r = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			c, err := d.DialContext(ctx, network, addr)
			if errors.Is(err, ErrLocal) {
				local.Store(true)
			}
			return c, err
		}}
	}
	start := time.Now()
	vals, err := lookup(ctx, r, s.Record, s.Host)
	el := time.Since(start)
	if err != nil {
		var de *net.DNSError
		switch {
		case errors.Is(err, ErrLocal) || local.Load():
			return Result{Value: -1, Reason: "local", Message: fmt.Sprintf("Kild did not ask the resolver %s: it is a local address, and checks of local addresses are off (%s).", by, o.hint())}
		case errors.As(err, &de) && de.IsNotFound:
			return Result{Value: ms(el), Reason: "nxdomain", Message: fmt.Sprintf("%s has no %s record: %s says the name does not exist (NXDOMAIN) or holds no record of that type.", s.Host, s.Record, by)}
		case errors.As(err, &de) && de.IsTimeout, errors.Is(err, context.DeadlineExceeded):
			return Result{Value: -1, Reason: "timeout", Message: fmt.Sprintf("No answer from %s for %s %s within %s.", by, s.Host, s.Record, round(timeout))}
		}
		if o.Refuse != nil { // Go's own words name this server's resolver
			return Result{Value: -1, Reason: "error", Message: fmt.Sprintf("Looking up %s %s with %s failed.", s.Host, s.Record, by)}
		}
		return Result{Value: -1, Reason: "error", Message: fmt.Sprintf("Looking up %s %s with %s failed: %v", s.Host, s.Record, by, err)}
	}
	list := strings.Join(vals, ", ")
	if len(vals) == 0 {
		return Result{Value: ms(el), Reason: "nxdomain", Message: fmt.Sprintf("%s has no %s record (%s answered with none).", s.Host, s.Record, by)}
	}
	if s.Expect != "" && !matches(s.Record, vals, s.Expect) {
		return Result{Value: ms(el), Reason: "mismatch", Message: fmt.Sprintf("%s %s is %s; expected %s.", s.Host, s.Record, list, s.Expect)}
	}
	return Result{Up: true, Value: ms(el), Message: fmt.Sprintf("%s %s is %s (%s, %s).", s.Host, s.Record, list, by, round(el))}
}

func lookup(ctx context.Context, r *net.Resolver, record, host string) ([]string, error) {
	var out []string
	switch record {
	case "A", "AAAA":
		nw := map[string]string{"A": "ip4", "AAAA": "ip6"}[record]
		ips, err := r.LookupNetIP(ctx, nw, host)
		for _, ip := range ips {
			out = append(out, ip.Unmap().String())
		}
		return out, err
	case "CNAME":
		c, err := r.LookupCNAME(ctx, host)
		if err == nil && normName(c) != normName(host) {
			out = append(out, normName(c))
		}
		return out, err
	case "MX":
		mx, err := r.LookupMX(ctx, host)
		for _, m := range mx {
			out = append(out, strconv.Itoa(int(m.Pref))+" "+normName(m.Host))
		}
		return out, err
	case "NS":
		ns, err := r.LookupNS(ctx, host)
		for _, n := range ns {
			out = append(out, normName(n.Host))
		}
		return out, err
	case "TXT":
		return r.LookupTXT(ctx, host)
	}
	return nil, fmt.Errorf("record type %q is not supported", record)
}

func normName(n string) string { return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(n), ".")) }

// matches: TXT values contain the expectation; MX matches the host alone or
// with its preference; everything else is equal, names compared without case
// or a final dot.
func matches(record string, vals []string, want string) bool {
	w := normName(want)
	for _, v := range vals {
		switch record {
		case "TXT":
			if strings.Contains(v, want) {
				return true
			}
		case "MX":
			_, host, _ := strings.Cut(v, " ")
			if v == w || host == w {
				return true
			}
		default:
			if normName(v) == w {
				return true
			}
		}
	}
	return false
}
