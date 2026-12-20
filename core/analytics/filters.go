package analytics

import (
	"fmt"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
)

// Counting modes (D38).
const (
	CountAllExceptExcluded = "all-except-excluded"
	CountOnlyAllowlisted   = "only-allowlisted"
)

// Rule kinds.
const (
	KindUA      = "ua"       // user agent contains (case-insensitive)
	KindUAExact = "ua-exact" // user agent is (case-insensitive)
	KindUARegex = "ua-regex" // user agent matches (RE2, so linear time)
	KindIP      = "ip"
	KindCIDR    = "cidr"
	KindASN     = "asn" // needs a GeoIP ASN database
)

// Rule is one entry of a list.
type Rule struct {
	Kind  string `json:"kind" enum:"ua,ua-exact,ua-regex,ip,cidr,asn"`
	Value string `json:"value"`
	Note  string `json:"note,omitempty" doc:"Why it is there, shown next to it."`
}

// PresetRef is a preset a service uses, at the version it agreed to.
type PresetRef struct {
	ID      string `json:"id"`
	Version string `json:"version,omitempty" doc:"Empty: always today's version."`
}

// Config is a service's config.analytics, staged with the environment like
// any other setting (D38). Absent: the default presets
// (analytics.filters.default_presets) and every other request counted.
type Config struct {
	Count       string      `json:"count,omitempty" enum:"all-except-excluded,only-allowlisted," doc:"all-except-excluded (default) counts everything the exclude list does not match; only-allowlisted counts only what always-count matches."`
	Exclude     []Rule      `json:"exclude,omitempty" doc:"Requests matching any of these are not counted."`
	AlwaysCount []Rule      `json:"alwaysCount,omitempty" doc:"Requests matching any of these are counted even when an exclude rule or preset matches."`
	Presets     []PresetRef `json:"presets,omitempty" doc:"Presets that exclude. Absent: analytics.filters.default_presets; an empty list: none."`
	Off         bool        `json:"off,omitempty" doc:"Stop counting this service (stored rollups stay)."`
}

// Guess picks a rule kind for what someone typed: an address, a range, an
// AS number (AS13335), /regex/, else a user-agent substring.
func Guess(v string) Rule {
	v = strings.TrimSpace(v)
	switch {
	case v == "":
		return Rule{Kind: KindUA}
	case strings.Contains(v, "/") && isPrefix(v):
		return Rule{Kind: KindCIDR, Value: v}
	case isAddr(v):
		return Rule{Kind: KindIP, Value: v}
	case len(v) > 2 && strings.EqualFold(v[:2], "as") && isUint(v[2:]):
		return Rule{Kind: KindASN, Value: v[2:]}
	case len(v) > 2 && v[0] == '/' && v[len(v)-1] == '/':
		return Rule{Kind: KindUARegex, Value: v[1 : len(v)-1]}
	}
	return Rule{Kind: KindUA, Value: v}
}

func isPrefix(v string) bool { _, err := netip.ParsePrefix(v); return err == nil }
func isAddr(v string) bool   { _, err := netip.ParseAddr(v); return err == nil }
func isUint(v string) bool   { _, err := strconv.ParseUint(v, 10, 32); return err == nil }

// Limits bound a config (analytics.filters.*).
type Limits struct {
	MaxRules     int
	MaxRuleBytes int
}

// Validate lists what is wrong with a config, each with what to do. ruleKinds
// a router or database cannot serve are still accepted: an ASN rule without
// an ASN database matches nothing, and the page says so.
func (c Config) Validate(l Limits) []string {
	var errs []string
	switch c.Count {
	case "", CountAllExceptExcluded, CountOnlyAllowlisted:
	default:
		errs = append(errs, fmt.Sprintf("config.analytics.count: %q is not a mode; use all-except-excluded or only-allowlisted", c.Count))
	}
	if n := len(c.Exclude) + len(c.AlwaysCount); l.MaxRules > 0 && n > l.MaxRules {
		errs = append(errs, fmt.Sprintf("config.analytics: %d rules, more than analytics.filters.max_rules (%d); use a preset, a CIDR range or one regular expression for many entries, or raise the setting", n, l.MaxRules))
	}
	for list, rules := range map[string][]Rule{"exclude": c.Exclude, "alwaysCount": c.AlwaysCount} {
		for i, r := range rules {
			if err := r.check(l); err != "" {
				errs = append(errs, fmt.Sprintf("config.analytics.%s[%d]: %s", list, i, err))
			}
		}
	}
	for i, p := range c.Presets {
		if _, ok := presetAt(p.ID, ""); !ok {
			errs = append(errs, fmt.Sprintf("config.analytics.presets[%d]: no preset %q; GET /v1/analytics/presets lists them", i, p.ID))
		}
	}
	return errs
}

func (r Rule) check(l Limits) string {
	if strings.TrimSpace(r.Value) == "" {
		return "the value is empty"
	}
	if l.MaxRuleBytes > 0 && len(r.Value) > l.MaxRuleBytes {
		return fmt.Sprintf("%d bytes, longer than analytics.filters.max_rule_bytes (%d)", len(r.Value), l.MaxRuleBytes)
	}
	switch r.Kind {
	case KindUA, KindUAExact:
	case KindUARegex:
		if _, err := regexp.Compile("(?i)" + r.Value); err != nil {
			return fmt.Sprintf("not a regular expression (RE2 syntax): %v", err)
		}
	case KindIP:
		if !isAddr(r.Value) {
			return fmt.Sprintf("%q is not an address (203.0.113.7 or 2001:db8::1)", r.Value)
		}
	case KindCIDR:
		if !isPrefix(r.Value) {
			return fmt.Sprintf("%q is not a range (203.0.113.0/24 or 2001:db8::/48)", r.Value)
		}
	case KindASN:
		if !isUint(strings.TrimPrefix(strings.ToUpper(r.Value), "AS")) {
			return fmt.Sprintf("%q is not an AS number (13335 or AS13335)", r.Value)
		}
	default:
		return fmt.Sprintf("%q is not a rule kind; use ua, ua-exact, ua-regex, ip, cidr or asn", r.Kind)
	}
	return ""
}

// Labels say what matched: a preset id, or "rule:<kind>:<value>" for an own rule.
func ruleLabel(r Rule) string { return "rule:" + r.Kind + ":" + r.Value }

// set is one compiled list.
type set struct {
	ac     *automaton
	exact  map[string]string // lowercased user agent → label
	res    []*regexp.Regexp
	reLbl  []string
	ranges *trie
	asn    map[uint32]string
	empty  string // label when the user agent is empty
	hasASN bool
}

func (s *set) add(label string, uas, exact []string, ranges []netip.Prefix, emptyUA bool, b *acBuilder) {
	for _, u := range uas {
		b.add(strings.ToLower(u), label)
	}
	for _, u := range exact {
		if _, dup := s.exact[strings.ToLower(u)]; !dup {
			s.exact[strings.ToLower(u)] = label
		}
	}
	for _, p := range ranges {
		s.ranges.insert(p, label)
	}
	if emptyUA && s.empty == "" {
		s.empty = label
	}
}

func (s *set) addRule(r Rule, b *acBuilder) {
	lb := ruleLabel(r)
	switch r.Kind {
	case KindUA:
		b.add(strings.ToLower(r.Value), lb)
	case KindUAExact:
		s.add(lb, nil, []string{r.Value}, nil, false, b)
	case KindUARegex:
		if re, err := regexp.Compile("(?i)" + r.Value); err == nil {
			s.res, s.reLbl = append(s.res, re), append(s.reLbl, lb)
		}
	case KindIP:
		if a, err := netip.ParseAddr(r.Value); err == nil {
			s.ranges.insert(netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()), lb)
		}
	case KindCIDR:
		if p, err := netip.ParsePrefix(r.Value); err == nil {
			s.ranges.insert(p.Masked(), lb)
		}
	case KindASN:
		if n, err := strconv.ParseUint(strings.TrimPrefix(strings.ToUpper(r.Value), "AS"), 10, 32); err == nil {
			s.asn[uint32(n)] = lb
			s.hasASN = true
		}
	}
}

// match is the first label that matches (lua: lowercased user agent), or "".
func (s *set) match(lua string, addr netip.Addr, asn uint32) string {
	if lua == "" && s.empty != "" {
		return s.empty
	}
	if l, ok := s.exact[lua]; ok {
		return l
	}
	if l := s.ac.first(lua); l != "" {
		return l
	}
	if addr.IsValid() {
		if l := s.ranges.lookup(addr); l != "" {
			return l
		}
	}
	if asn != 0 {
		if l, ok := s.asn[asn]; ok {
			return l
		}
	}
	for i, re := range s.res {
		if re.MatchString(lua) {
			return s.reLbl[i]
		}
	}
	return ""
}

// Matcher is a compiled config. Safe for concurrent use.
type Matcher struct {
	only           bool
	exclude, allow set
	Updates        []PresetUpdate // presets the service holds at an older version
	NeedsASN       bool           // an ASN rule is set (looked up only then)
	Off            bool
}

// Verdict is what the filters say about one request.
type Verdict struct {
	Count bool
	By    string // the label that decided: a preset id or rule:…; "not-allowlisted"; "" when nothing matched
}

// Compile builds a matcher. Presets nil means defaults (the setting's value,
// passed by the caller). Rules that fail to compile are skipped (Validate
// refuses them when staged).
func Compile(c Config, defaults []string) *Matcher {
	m := &Matcher{only: c.Count == CountOnlyAllowlisted, Off: c.Off}
	refs := c.Presets
	if refs == nil {
		for _, id := range defaults {
			refs = append(refs, PresetRef{ID: id})
		}
	}
	build := func(s *set, rules []Rule, presets []PresetRef) {
		*s = set{exact: map[string]string{}, ranges: &trie{}, asn: map[uint32]string{}}
		b := &acBuilder{}
		for _, r := range rules { // own rules first: they win the label
			s.addRule(r, b)
		}
		for _, ref := range presets {
			p, ok := presetAt(ref.ID, ref.Version)
			if !ok {
				continue
			}
			s.add(p.ID, p.UserAgents, p.Exact, prefixes(p.Ranges), p.EmptyUA, b)
		}
		s.ac = b.build()
	}
	build(&m.exclude, c.Exclude, refs)
	build(&m.allow, c.AlwaysCount, nil)
	m.NeedsASN = m.exclude.hasASN || m.allow.hasASN
	for _, ref := range refs {
		if u := presetUpdate(ref.ID, ref.Version); u != nil {
			m.Updates = append(m.Updates, *u)
		}
	}
	return m
}

// Match decides one request (ua as sent; addr may be invalid; asn 0 when unknown).
// Always count beats exclude (D38).
func (m *Matcher) Match(ua string, addr netip.Addr, asn uint32) Verdict {
	lua := strings.ToLower(ua)
	if l := m.allow.match(lua, addr, asn); l != "" {
		return Verdict{Count: true, By: l}
	}
	if m.only {
		return Verdict{By: "not-allowlisted"}
	}
	if l := m.exclude.match(lua, addr, asn); l != "" {
		return Verdict{By: l}
	}
	return Verdict{Count: true}
}

// ---- Aho-Corasick over lowercased bytes, early exit on the first match ----

type acBuilder struct {
	pats   []string
	labels []string
}

func (b *acBuilder) add(p, label string) {
	if p != "" {
		b.pats, b.labels = append(b.pats, p), append(b.labels, label)
	}
}

// automaton is a DFA over byte classes (the bytes that appear in a pattern
// get a class each, every other byte shares class 0), so its table stays
// small: states × classes.
type automaton struct {
	class  [256]uint8
	n      int     // classes
	next   []int32 // state*n + class
	out    []int32 // label index of a match ending here (through fail links); -1 none
	labels []string
}

func (b *acBuilder) build() *automaton {
	a := &automaton{n: 1, labels: b.labels}
	for _, p := range b.pats {
		for i := 0; i < len(p); i++ {
			if a.class[p[i]] == 0 {
				a.class[p[i]] = uint8(a.n)
				a.n++
			}
		}
	}
	// Trie.
	goTo := [][]int32{make([]int32, a.n)}
	out := []int32{-1}
	for pi, p := range b.pats {
		s := int32(0)
		for i := 0; i < len(p); i++ {
			c := a.class[p[i]]
			if goTo[s][c] == 0 {
				goTo = append(goTo, make([]int32, a.n))
				out = append(out, -1)
				goTo[s][c] = int32(len(goTo) - 1)
			}
			s = goTo[s][c]
		}
		if out[s] < 0 {
			out[s] = int32(pi)
		}
	}
	// Breadth-first: fail links folded into a full transition table.
	fail := make([]int32, len(goTo))
	queue := []int32{}
	for c := 1; c < a.n; c++ {
		if s := goTo[0][c]; s != 0 {
			queue = append(queue, s)
		}
	}
	for len(queue) > 0 {
		s := queue[0]
		queue = queue[1:]
		if out[s] < 0 {
			out[s] = out[fail[s]]
		}
		for c := 1; c < a.n; c++ {
			t := goTo[s][c]
			if t == 0 {
				goTo[s][c] = goTo[fail[s]][c]
				continue
			}
			fail[t] = goTo[fail[s]][c]
			queue = append(queue, t)
		}
	}
	a.next = make([]int32, len(goTo)*a.n)
	for s, row := range goTo {
		copy(a.next[s*a.n:], row)
	}
	a.out = out
	return a
}

func (a *automaton) first(s string) string {
	if a == nil || len(a.labels) == 0 {
		return ""
	}
	st := int32(0)
	for i := 0; i < len(s); i++ {
		st = a.next[int(st)*a.n+int(a.class[s[i]])]
		if o := a.out[st]; o >= 0 {
			return a.labels[o]
		}
	}
	return ""
}

// ---- binary prefix trie over 128 bits (IPv4 as IPv4-mapped IPv6) ----

type trie struct {
	nodes []tnode
}

type tnode struct {
	child [2]int32
	label string
}

// bitsOf: an IPv4 address as ::ffff:a.b.c.d.
func bitsOf(a netip.Addr) [16]byte { return a.As16() }

func (t *trie) insert(p netip.Prefix, label string) {
	if len(t.nodes) == 0 {
		t.nodes = []tnode{{}}
	}
	a := p.Addr()
	n := p.Bits()
	if a.Is4() {
		n += 96
	}
	b := bitsOf(a)
	cur := int32(0)
	for i := 0; i < n; i++ {
		bit := b[i/8] >> (7 - i%8) & 1
		if t.nodes[cur].child[bit] == 0 {
			t.nodes = append(t.nodes, tnode{})
			t.nodes[cur].child[bit] = int32(len(t.nodes) - 1)
		}
		cur = t.nodes[cur].child[bit]
	}
	if t.nodes[cur].label == "" {
		t.nodes[cur].label = label
	}
}

// lookup is the label of the shortest stored prefix that holds a.
func (t *trie) lookup(a netip.Addr) string {
	if len(t.nodes) == 0 {
		return ""
	}
	a = a.Unmap()
	b := bitsOf(a)
	cur := int32(0)
	for i := 0; i < 128; i++ {
		if l := t.nodes[cur].label; l != "" {
			return l
		}
		cur = t.nodes[cur].child[b[i/8]>>(7-i%8)&1]
		if cur == 0 {
			return ""
		}
	}
	return t.nodes[cur].label
}
