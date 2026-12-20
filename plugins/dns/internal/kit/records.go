package kit

import (
	"strings"

	dnsv1 "github.com/lu2000luk/kild/gen/kild/dns/v1"
)

// Key is a record's (name, type): what Set replaces as one.
type Key struct{ Name, Type string }

// KeyOf is r's key, canonical.
func KeyOf(r *dnsv1.Record) Key {
	return Key{strings.ToLower(r.GetName()), strings.ToUpper(r.GetType())}
}

// Group splits records by key, keeping the order keys first appear in.
func Group(recs []*dnsv1.Record) ([]Key, map[Key][]*dnsv1.Record) {
	var keys []Key
	m := map[Key][]*dnsv1.Record{}
	for _, r := range recs {
		k := KeyOf(r)
		if _, ok := m[k]; !ok {
			keys = append(keys, k)
		}
		m[k] = append(m[k], r)
	}
	return keys, m
}

// Matches reports whether have is deleted by the filter f: name and type
// equal, data and TTL equal when f sets them (libdns DeleteRecords).
func Matches(f, have *dnsv1.Record) bool {
	return KeyOf(f) == KeyOf(have) &&
		(f.GetData() == "" || SameData(f.GetType(), f.GetData(), have.GetData())) &&
		(f.GetTtlSeconds() == 0 || f.GetTtlSeconds() == have.GetTtlSeconds())
}

// SameData compares record data the way DNS does: host names without case
// or a trailing dot, everything else exactly.
func SameData(typ, a, b string) bool {
	switch strings.ToUpper(typ) {
	case "CNAME", "ALIAS", "ANAME", "NS", "MX", "SRV":
		return strings.EqualFold(strings.TrimSuffix(a, "."), strings.TrimSuffix(b, "."))
	case "AAAA":
		return strings.EqualFold(a, b)
	}
	return a == b
}

// FQDN is a relative name made absolute in zone, without a trailing dot.
func FQDN(name, zone string) string {
	if name == "@" || name == "" {
		return zone
	}
	return name + "." + zone
}

// Relative is an absolute name (with or without its dot) made relative to zone.
func Relative(fqdn, zone string) string {
	fqdn = strings.TrimSuffix(strings.ToLower(fqdn), ".")
	zone = ZoneName(zone)
	if fqdn == zone {
		return "@"
	}
	return strings.TrimSuffix(fqdn, "."+zone)
}

// Quote is TXT data in zone-file form ("…" with \" and \\ escaped), split
// into 255-byte strings as RFC 1035 requires; Unquote reverses it.
func Quote(s string) string {
	var b strings.Builder
	for len(s) > 0 || b.Len() == 0 {
		n := min(len(s), 255)
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteByte('"')
		b.WriteString(strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s[:n]))
		b.WriteByte('"')
		s = s[n:]
	}
	return b.String()
}

// Unquote reads TXT data in zone-file form back into its text; data that is
// not quoted comes back as it is.
func Unquote(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, `"`) {
		return s
	}
	var b strings.Builder
	in, esc := false, false
	for _, c := range s {
		switch {
		case esc:
			b.WriteRune(c)
			esc = false
		case c == '\\' && in:
			esc = true
		case c == '"':
			in = !in
		case in:
			b.WriteRune(c)
		}
	}
	return b.String()
}
