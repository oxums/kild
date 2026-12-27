package templates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Source is where an input's options come from (x-kild.inputs[].source): a
// JSON document the server fetches, caches and reads a list out of. A source
// is fetched by the Kild server, so it is a trust boundary (SSRF): see
// FetchPolicy and docs/templates.md "Sources and security".
type Source struct {
	URL     string            `yaml:"url" json:"url" doc:"An https address; ${INPUT} is filled with that input's value (URL-escaped)."`
	Path    string            `yaml:"path" json:"path,omitempty" doc:"Where the list is in the JSON, as dot-separated keys; * takes every value of an object or array (versions.*). Empty: the document itself."`
	Value   string            `yaml:"value" json:"value,omitempty" doc:"In a list of objects, the field that is an option's value (id)."`
	Label   string            `yaml:"label" json:"label,omitempty" doc:"In a list of objects, the field shown as its label."`
	Filter  map[string]string `yaml:"filter" json:"filter,omitempty" doc:"Keep only objects whose fields have these values (type: release)."`
	Match   string            `yaml:"match" json:"match,omitempty" doc:"Keep only values matching this regular expression."`
	Depends []string          `yaml:"depends" json:"depends,omitempty" doc:"Inputs its URL uses: the options are fetched again when they change."`
	Sort    string            `yaml:"sort" json:"sort,omitempty" enum:"semver-desc,semver-asc,alpha,alpha-desc,none," doc:"Order of the options; none keeps the document's."`
	Limit   int               `yaml:"limit" json:"limit,omitempty" doc:"Keep the first n options after sorting."`
	When    string            `yaml:"when" json:"when,omitempty" doc:"Use this source only when the condition holds (a list of sources picks the first)."`
}

var sortModes = []string{"", "semver-desc", "semver-asc", "alpha", "alpha-desc", "none"}

func (s Source) check() error {
	if s.URL == "" {
		return errors.New("url is required")
	}
	if !strings.HasPrefix(s.URL, "https://") && !strings.HasPrefix(s.URL, "http://") {
		return fmt.Errorf("url %q must be an https:// address", s.URL)
	}
	if !slices.Contains(sortModes, s.Sort) {
		return fmt.Errorf("sort %q is not one of semver-desc, semver-asc, alpha, alpha-desc, none", s.Sort)
	}
	if s.Match != "" {
		if _, err := regexp.Compile(s.Match); err != nil {
			return fmt.Errorf("match is not a valid regular expression: %w", err)
		}
	}
	if s.Limit < 0 {
		return errors.New("limit can't be negative")
	}
	return CheckCondition(s.When)
}

// FetchPolicy is what a fetch may do. The API builds it from the
// templates.sources.* settings and the template's origin. It follows the
// OWASP SSRF Prevention Cheat Sheet: an allow-list of hosts for untrusted
// templates, https only, the resolved address checked at connect time (so
// DNS rebinding can't slip a private address past a check made earlier),
// every redirect checked again, no proxy, a timeout and a size cap.
type FetchPolicy struct {
	Trusted      bool          // a bundled template: any public host
	AllowedHosts []string      // hosts an imported template may use (exact, or *.example.com)
	AllowPrivate bool          // also private, loopback and link-local addresses (tests, labs)
	AllowHTTP    bool          // also plain http
	Timeout      time.Duration // whole request
	MaxBytes     int64         // response body cap
	TTL          time.Duration // how long a fetched document is reused
	ErrorTTL     time.Duration // how long a failure is remembered (no refetch storm when upstream is down)
	MaxOptions   int           // hard cap on options, whatever the template's limit
	UserAgent    string        // some APIs (PaperMC Fill) refuse generic agents
}

// Options is an input's options as the picker shows them.
type Options struct {
	Options   []string          `json:"options"`
	Labels    map[string]string `json:"labels,omitempty"`
	Fallback  bool              `json:"fallback,omitempty" doc:"The source couldn't be used: these are the template's fallback options."`
	Reason    string            `json:"reason,omitempty" doc:"Why the fallback is shown: what happened and how to fix it."`
	URL       string            `json:"url,omitempty" doc:"The address fetched."`
	FetchedAt time.Time         `json:"fetchedAt,omitzero"`
}

// Fetcher fetches and caches sources. The zero value is ready; Transport
// replaces the network (tests).
type Fetcher struct {
	Transport http.RoundTripper

	mu    sync.Mutex
	cache map[string]fetched
}

type fetched struct {
	doc any
	err error
	at  time.Time
}

// maxCache bounds the cache; past it the oldest half is dropped.
const maxCache = 256

// OptionsFor is in's options with values (for ${INPUT} in the URL and the
// sources' when): the first matching source's list, else in.Fallback with
// the reason. ok is false when the input has no source.
func (f *Fetcher) OptionsFor(ctx context.Context, in Input, values map[string]string, pol FetchPolicy) (Options, bool) {
	if len(in.Sources) == 0 {
		return Options{}, false
	}
	lookup := func(n string) (string, bool) { v, ok := values[n]; return v, ok }
	fallback := func(reason string) Options {
		o := Options{Options: slices.Clone(in.Fallback), Labels: in.Labels, Fallback: true, Reason: reason}
		if len(o.Options) == 0 {
			o.Reason += " This template has no fallback list: type the value yourself."
		}
		return o
	}
	var src *Source
	for i := range in.Sources {
		if Holds(in.Sources[i].When, lookup) {
			src = &in.Sources[i]
			break
		}
	}
	if src == nil {
		return fallback("No source of this input applies to the values chosen."), true
	}
	raw, err := Interpolate(src.URL, func(n string) (string, bool) {
		v, ok := values[n]
		return url.PathEscape(v), ok
	})
	if err != nil {
		return fallback(err.Error()), true
	}
	doc, at, err := f.get(ctx, raw, pol)
	if err != nil {
		return fallback(err.Error()), true
	}
	opts, labels, err := src.extract(doc, pol.MaxOptions)
	if err != nil {
		return fallback(fmt.Sprintf("%s answered, but %v. The template's source (path, value, filter) needs fixing.", hostOf(raw), err)), true
	}
	if len(opts) == 0 {
		return fallback(fmt.Sprintf("%s answered with no options matching the template's path, filter and match.", hostOf(raw))), true
	}
	return Options{Options: opts, Labels: labels, URL: raw, FetchedAt: at}, true
}

func hostOf(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}
	return raw
}

// get is the JSON document at raw, from the cache when fresh.
func (f *Fetcher) get(ctx context.Context, raw string, pol FetchPolicy) (any, time.Time, error) {
	if err := checkURL(raw, pol); err != nil {
		return nil, time.Time{}, err
	}
	f.mu.Lock()
	if c, ok := f.cache[raw]; ok {
		ttl := pol.TTL
		if c.err != nil {
			ttl = pol.ErrorTTL
		}
		if time.Since(c.at) < ttl {
			f.mu.Unlock()
			return c.doc, c.at, c.err
		}
	}
	f.mu.Unlock()
	doc, err := f.fetch(ctx, raw, pol)
	if ctx.Err() != nil {
		return nil, time.Time{}, err // the caller went away: don't remember its cancellation as the source's failure
	}
	now := time.Now()
	f.mu.Lock()
	if f.cache == nil {
		f.cache = map[string]fetched{}
	}
	if len(f.cache) >= maxCache {
		f.trim()
	}
	f.cache[raw] = fetched{doc: doc, err: err, at: now}
	f.mu.Unlock()
	return doc, now, err
}

// trim drops the older half of the cache (f.mu held).
func (f *Fetcher) trim() {
	type kv struct {
		k  string
		at time.Time
	}
	all := make([]kv, 0, len(f.cache))
	for k, v := range f.cache {
		all = append(all, kv{k, v.at})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].at.Before(all[j].at) })
	for _, e := range all[:len(all)/2] {
		delete(f.cache, e.k)
	}
}

// checkURL refuses an address the policy doesn't allow, saying which setting allows it.
func checkURL(raw string, pol FetchPolicy) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%q is not a URL", raw)
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !pol.AllowHTTP) {
		return fmt.Errorf("%s is not https: template sources are fetched over https only (templates.sources.allow_http turns plain http on, for labs)", raw)
	}
	if u.User != nil {
		return fmt.Errorf("%s carries credentials; a source URL can't", u.Host)
	}
	if !pol.Trusted && !hostAllowed(u.Hostname(), pol.AllowedHosts) {
		return fmt.Errorf("%s is not in templates.sources.allowed_hosts, so an imported template can't fetch from it. An admin can add it in Settings › Instance (kild config set templates.sources.allowed_hosts %q)", u.Hostname(), u.Hostname())
	}
	return nil
}

func hostAllowed(host string, allowed []string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, a := range allowed {
		a = strings.ToLower(strings.TrimSpace(a))
		if a == host || strings.HasPrefix(a, "*.") && strings.HasSuffix(host, a[1:]) {
			return true
		}
	}
	return false
}

// blockedAddr is an address a fetch must not reach unless AllowPrivate:
// loopback, private (RFC 1918, fc00::/7), link-local (cloud metadata lives at
// 169.254.169.254), unspecified, multicast, CGNAT and other special ranges.
func blockedAddr(a netip.Addr) bool {
	a = a.Unmap().WithZone("") // no prefix contains an address with a zone
	if a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() || a.IsInterfaceLocalMulticast() ||
		a.IsMulticast() || a.IsUnspecified() {
		return true
	}
	for _, p := range specialRanges {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

var specialRanges = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("168.63.129.16/32"), // Azure's host service
}

const maxRedirects = 3

func (f *Fetcher) client(pol FetchPolicy) *http.Client {
	rt := f.Transport
	if rt == nil {
		d := &net.Dialer{Timeout: pol.Timeout, Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			a, err := netip.ParseAddr(host)
			if err != nil {
				return err
			}
			if !pol.AllowPrivate && blockedAddr(a) {
				return fmt.Errorf("it resolves to %s, a private or local address, which template sources may not reach (templates.sources.allow_private)", a)
			}
			return nil
		}}
		rt = &http.Transport{Proxy: nil, DialContext: d.DialContext, TLSHandshakeTimeout: pol.Timeout, ResponseHeaderTimeout: pol.Timeout,
			MaxResponseHeaderBytes: 64 << 10, ForceAttemptHTTP2: true}
	}
	return &http.Client{Transport: rt, Timeout: pol.Timeout, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return fmt.Errorf("more than %d redirects", maxRedirects)
		}
		return checkURL(req.URL.String(), pol)
	}}
}

func (f *Fetcher) fetch(ctx context.Context, raw string, pol FetchPolicy) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, pol.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if pol.UserAgent != "" {
		req.Header.Set("User-Agent", pol.UserAgent)
	}
	res, err := f.client(pol).Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("%s didn't answer within %s (templates.sources.timeout); it may be down, or this server has no internet access", hostOf(raw), pol.Timeout)
		}
		return nil, fmt.Errorf("couldn't fetch %s: %v. Check this server's internet access and DNS", hostOf(raw), err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %s", hostOf(raw), res.Status)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, pol.MaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", hostOf(raw), err)
	}
	if int64(len(body)) > pol.MaxBytes {
		return nil, fmt.Errorf("%s sent more than %d bytes, the cap (templates.sources.max_bytes)", hostOf(raw), pol.MaxBytes)
	}
	var doc any
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("%s didn't send JSON: %v", hostOf(raw), err)
	}
	return doc, nil
}

// extract reads the options out of doc: walk path, take each item's value
// and label, filter, match, de-duplicate, sort and cut to limit.
func (s Source) extract(doc any, maxOptions int) ([]string, map[string]string, error) {
	items := []any{doc}
	if s.Path != "" {
		for _, seg := range strings.Split(s.Path, ".") {
			var next []any
			for _, it := range items {
				switch v := it.(type) {
				case map[string]any:
					if seg == "*" {
						keys := make([]string, 0, len(v))
						for k := range v {
							keys = append(keys, k)
						}
						sort.Slice(keys, func(i, j int) bool { return CompareVersions(keys[i], keys[j]) > 0 }) // newest group first
						for _, k := range keys {
							next = append(next, v[k])
						}
					} else if x, ok := v[seg]; ok {
						next = append(next, x)
					}
				case []any:
					if seg == "*" {
						next = append(next, v...)
					} else if n, err := strconv.Atoi(seg); err == nil && n >= 0 && n < len(v) {
						next = append(next, v[n])
					}
				}
			}
			if len(next) == 0 {
				return nil, nil, fmt.Errorf("its JSON has nothing at %q (stopped at %q)", s.Path, seg)
			}
			items = next
		}
	}
	var flat []any
	var flatten func(any)
	flatten = func(x any) {
		if arr, ok := x.([]any); ok {
			for _, y := range arr {
				flatten(y)
			}
			return
		}
		flat = append(flat, x)
	}
	for _, it := range items {
		flatten(it)
	}
	var re *regexp.Regexp
	if s.Match != "" {
		re = regexp.MustCompile(s.Match) // checked by Load
	}
	var out []string
	labels := map[string]string{}
	seen := map[string]bool{}
	for _, it := range flat {
		val, label := "", ""
		switch v := it.(type) {
		case map[string]any:
			if s.Value == "" {
				return nil, nil, fmt.Errorf("its list holds objects; name the field to use with value")
			}
			keep := true
			for k, want := range s.Filter {
				if scalar(v[k]) != want {
					keep = false
				}
			}
			if !keep {
				continue
			}
			val, label = scalar(v[s.Value]), scalar(v[s.Label])
		default:
			val = scalar(v)
		}
		if val == "" || seen[val] || re != nil && !re.MatchString(val) {
			continue
		}
		seen[val] = true
		out = append(out, val)
		if label != "" && label != val {
			labels[val] = label
		}
	}
	switch s.Sort {
	case "semver-desc":
		sort.SliceStable(out, func(i, j int) bool { return CompareVersions(out[i], out[j]) > 0 })
	case "semver-asc":
		sort.SliceStable(out, func(i, j int) bool { return CompareVersions(out[i], out[j]) < 0 })
	case "alpha":
		sort.Strings(out)
	case "alpha-desc":
		sort.Sort(sort.Reverse(sort.StringSlice(out)))
	}
	limit := s.Limit
	if maxOptions > 0 && (limit == 0 || limit > maxOptions) {
		limit = maxOptions
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	if len(labels) == 0 {
		labels = nil
	}
	return out, labels, nil
}

func scalar(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	}
	return ""
}
