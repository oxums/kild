// Package index is the component index (D362): a signed list of components
// others publish, with their packages, and everything the server does with it.
//
// One JSON document per index, signed with minisign, the scheme the packages
// use. It holds a number that never goes down, an expiry, the publishers with
// their keys, the components with the SHA-256 of every package, and what was
// revoked. The threat model is a table in docs/04-component-system.md.
//
// What signs what: the index's key vouches for the list, the publisher's key
// signs each package. Neither replaces the other: a package an index lists is
// still refused when its own signature is missing or somebody else's.
package index

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/update"
)

const (
	// DocType is in every index, so a signature over anything else a key signed is never taken for one.
	DocType = "kild-component-index"
	// Format is the version of the document this Kild reads.
	Format = 1
	// FileName and SigName are the two files of an index.
	FileName = "index.json"
	SigName  = "index.json.minisig"
	// OfficialName is reserved for Kild's own index.
	OfficialName = "kild"
)

// Doc is index.json.
type Doc struct {
	Type       string               `json:"type"`
	Format     int                  `json:"format"`
	Name       string               `json:"name"`
	Version    int64                `json:"version"`
	Created    time.Time            `json:"created"`
	Expires    time.Time            `json:"expires"`
	Publishers map[string]Publisher `json:"publishers"`
	Components []Entry              `json:"components"`
	Revoked    []Revocation         `json:"revoked"`
}

// Publisher is who signs packages, and with which key.
type Publisher struct {
	Name string `json:"name"`
	URL  string `json:"url,omitempty"`
	// Key is the minisign public key (RW…). Empty: unsigned packages, which every server refuses unless its admin allows them.
	Key        string      `json:"key,omitempty"`
	KeyChanges []KeyChange `json:"keyChanges,omitempty"`
	steps      []step      // KeyChanges with their signatures checked, once per list
}

// KeyChange is one replaced key, proven by the old key or reviewed by the index.
type KeyChange struct {
	From string `json:"from"`
	To   string `json:"to"`
	// Signature is a .minisig file by From over KeyStatement.
	Signature string `json:"signature,omitempty"`
	// Reviewed says how the index made sure when the old key is lost. Servers show it and never update on their own past it.
	Reviewed string `json:"reviewed,omitempty"`
}

// Entry is one component.
type Entry struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"` // the contract, as in the package's manifest: egress, notify, …
	Name      string    `json:"name"`
	Summary   string    `json:"summary"`
	Publisher string    `json:"publisher"`
	Icon      string    `json:"icon,omitempty"` // a lucide icon name or svgl:<slug>; never an address, so browsing tells nobody
	Homepage  string    `json:"homepage,omitempty"`
	Source    string    `json:"source,omitempty"`
	License   string    `json:"license,omitempty"`
	Replaces  string    `json:"replaces,omitempty"`
	Readme    string    `json:"readme,omitempty"` // plain text
	Tags      []string  `json:"tags,omitempty"`
	Versions  []Version `json:"versions"`
}

// Version is one release of a component.
type Version struct {
	Version     string                 `json:"version"`
	Published   time.Time              `json:"published"`
	Changes     string                 `json:"changes,omitempty"`
	MinKild     string                 `json:"minKild,omitempty"`
	Contracts   map[string]string      `json:"contracts"`
	Stability   string                 `json:"stability,omitempty"`
	Permissions []component.Permission `json:"permissions,omitempty"`
	Needs       []string               `json:"needs,omitempty"` // programs the admin installs first
	// Key signed this version, when that was not the publisher's key of today. build fills it in after a key change.
	Key      string    `json:"key,omitempty"`
	Packages []Package `json:"packages"`
}

// Package is one file of a version.
type Package struct {
	Platforms []string `json:"platforms"` // "linux/amd64", or "wasm" alone: WebAssembly, which fits every platform
	SHA256    string   `json:"sha256"`
	Size      int64    `json:"size"`
	URLs      []string `json:"urls,omitempty"`
}

// Revocation withdraws versions of a component, or everything of a publisher.
type Revocation struct {
	Component string    `json:"component,omitempty"`
	Publisher string    `json:"publisher,omitempty"`
	Versions  []string  `json:"versions,omitempty"` // empty: all
	Type      string    `json:"type" enum:"malware,vulnerability,withdrawn" doc:"malware: it was harmful on purpose. vulnerability: it has a known hole. withdrawn: the publisher took it back."`
	Reason    string    `json:"reason"`
	Date      time.Time `json:"date"`
	Fixed     string    `json:"fixed,omitempty" doc:"The version that fixes it."`
	URL       string    `json:"url,omitempty"`
}

// KeyStatement is what the old key signs to hand over to the new one.
func KeyStatement(publisher, from, to string) []byte {
	return fmt.Appendf(nil, "kild publisher key\npublisher: %s\nfrom: %s\nto: %s\n", publisher, from, to)
}

var (
	idRe       = regexp.MustCompile(`^[a-z][a-z0-9]{0,15}/[a-z0-9][a-z0-9-]{0,47}$`)
	nameRe     = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	shaRe      = regexp.MustCompile(`^[0-9a-f]{64}$`)
	iconRe     = regexp.MustCompile(`^(svgl:)?[a-z0-9][a-z0-9_-]{0,63}$`)
	versionRe  = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]{1,40})?$`)
	platformRe = regexp.MustCompile(`^((linux|darwin|windows)/[a-z0-9]{2,16}|wasm)$`)
	// deviceRe: a name Windows opens a device for; index names become file names.
	deviceRe = regexp.MustCompile(`^(con|prn|aux|nul|com[0-9]|lpt[0-9])$`)
)

// Verify checks the signature over the bytes first and only then reads them:
// a parser never sees what nobody signed (go-tuf CVE-2026-23991 crashed there).
func Verify(key component.MinisignKey, data, sig []byte) (*Doc, error) {
	if _, _, err := component.VerifyMinisign([]component.MinisignKey{key}, data, sig); err != nil {
		return nil, fmt.Errorf("its signature is not from key %s: %w", key.KeyID(), err)
	}
	return parse(data)
}

func parse(data []byte) (*Doc, error) {
	var d Doc
	if err := json.Unmarshal(data, &d); err != nil {
		return nil, fmt.Errorf("it is not valid JSON: %w", err)
	}
	switch {
	case d.Type != DocType:
		return nil, fmt.Errorf("it is signed, but it is not a component index (type %q)", truncate(d.Type, 40))
	case d.Format > Format:
		return nil, fmt.Errorf("it uses format %d and this Kild reads up to %d. Update Kild", d.Format, Format)
	case d.Format < 1:
		return nil, errors.New("it has no format number")
	case !nameRe.MatchString(d.Name) || deviceRe.MatchString(d.Name):
		return nil, fmt.Errorf("its name %q is not valid: small letters, digits and dashes", truncate(d.Name, 40))
	case d.Version < 1:
		return nil, errors.New("it has no version number")
	case d.Created.IsZero() || !d.Expires.After(d.Created):
		return nil, errors.New("it has no usable creation and expiry time")
	}
	for name, p := range d.Publishers {
		if k, err := component.ParseMinisignKey(p.Key); err == nil {
			p.Key = k.String()
		} // an unreadable key stays and blocks its publisher's packages
		p.Name, p.URL = called(p.Name, 80), httpsURL(p.URL)
		p.KeyChanges = p.KeyChanges[:min(len(p.KeyChanges), maxKeyChanges)]
		for i := range p.KeyChanges {
			p.KeyChanges[i].Reviewed = line(p.KeyChanges[i].Reviewed, 500)
		}
		p.steps = nonNil(p.changes(name))
		d.Publishers[name] = p
	}
	// One bad entry is left out; it does not take the others with it.
	seen := map[string]bool{}
	d.Components = slices.DeleteFunc(d.Components, func(e Entry) bool {
		_, known := d.Publishers[e.Publisher]
		bad := !idRe.MatchString(e.ID) || !known || !nameRe.MatchString(e.Publisher) || len(e.Versions) == 0 || seen[e.ID]
		seen[e.ID] = true
		return bad
	})
	for i := range d.Components {
		clean(&d.Components[i])
	}
	for i := range d.Revoked {
		r := &d.Revoked[i]
		r.Reason, r.URL, r.Fixed = line(r.Reason, 1000), httpsURL(r.URL), line(r.Fixed, 64)
		if !slices.Contains(revocationTypes, r.Type) {
			r.Type = "withdrawn"
		}
	}
	return &d, nil
}

// What one entry may hold: each key change costs a signature check, each address a download attempt.
const (
	maxKeyChanges = 32
	maxURLs       = 5
)

var revocationTypes = []string{"malware", "vulnerability", "withdrawn"}

// clean makes an entry safe to show: plain text of a sane length, https links, no picture from anywhere.
func clean(e *Entry) {
	e.Kind, e.Name, e.Summary = line(e.Kind, 32), called(e.Name, 60), line(e.Summary, 200)
	e.License, e.Replaces, e.Readme = line(e.License, 60), line(e.Replaces, 200), text(e.Readme, 60_000)
	e.Homepage, e.Source = httpsURL(e.Homepage), httpsURL(e.Source)
	if !iconRe.MatchString(e.Icon) {
		e.Icon = ""
	}
	if e.Name == "" {
		e.Name = e.ID
	}
	e.Tags = e.Tags[:min(len(e.Tags), 10)]
	for i := range e.Tags {
		e.Tags[i] = line(e.Tags[i], 30)
	}
	seen := map[string]bool{}
	e.Versions = slices.DeleteFunc(e.Versions, func(v Version) bool {
		dup := seen[v.Version]
		seen[v.Version] = true
		return dup || !validVersion(v.Version)
	})
	for i := range e.Versions {
		v := &e.Versions[i]
		v.Changes, v.MinKild, v.Stability = text(v.Changes, 4000), line(v.MinKild, 64), line(v.Stability, 32)
		v.Needs = v.Needs[:min(len(v.Needs), 20)]
		for j := range v.Needs {
			v.Needs[j] = line(v.Needs[j], 100)
		}
		for j := range v.Permissions {
			p := &v.Permissions[j]
			p.Name, p.Why = line(p.Name, 40), line(p.Why, 300)
			for k := range p.Values {
				p.Values[k] = line(p.Values[k], 200)
			}
		}
		v.Packages = slices.DeleteFunc(v.Packages, func(p Package) bool { return !shaRe.MatchString(p.SHA256) || p.Size <= 0 })
		for j := range v.Packages {
			p := &v.Packages[j]
			p.URLs = p.URLs[:min(len(p.URLs), maxURLs)]
			p.Platforms = slices.DeleteFunc(p.Platforms, func(x string) bool { return !platformRe.MatchString(x) })
		}
		for name, c := range v.Contracts { // it is in the message that says why the version does not fit
			v.Contracts[name] = line(c, 60)
		}
	}
	slices.SortStableFunc(e.Versions, func(a, b Version) int { return compare(b.Version, a.Version) }) // newest first
}

// validVersion: a plain semantic version. Build metadata is out, or two releases could be equal.
func validVersion(v string) bool {
	_, ok := update.ParseVersion(v)
	return ok && versionRe.MatchString(v)
}

// compare orders two versions; both are known to parse.
func compare(a, b string) int {
	x, _ := update.ParseVersion(a)
	y, _ := update.ParseVersion(b)
	return x.Compare(y)
}

// text keeps letters, spaces and line breaks. Out go control characters and
// the invisible ones that reorder text ("Trojan Source", CVE-2021-42574) or
// look like nothing at all. Variation selectors stay: emoji need them.
func text(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if r == utf8.RuneError || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Co, r) || blank(r) || r == '\u2028' || r == '\u2029' {
			return -1
		}
		return r
	}, s)
	return truncate(strings.TrimSpace(s), n)
}

// line is text on one line.
func line(s string, n int) string {
	return truncate(strings.Join(strings.Fields(text(s, n*4)), " "), n)
}

// called is a name for people, or "" when it has no letter or digit to call it by: the id is shown then.
func called(s string, n int) string {
	if s = line(s, n); readable(s) {
		return s
	}
	return ""
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// httpsURL is raw when it is a plain https address, else "".
func httpsURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || len(raw) > 1000 {
		return ""
	}
	return u.String()
}

// signer is the key v's packages must be signed with. Every version has exactly one, so what
// is shown and agreed to is what is checked. Empty: unsigned.
func (p Publisher) signer(v *Version) string { return cmp.Or(v.Key, p.Key) }

// canon is a key in its one spelling, or "" when it is none.
func canon(key string) string {
	k, err := component.ParseMinisignKey(key)
	if err != nil {
		return ""
	}
	return k.String()
}

func (c KeyChange) signed(publisher string) bool {
	from, err := component.ParseMinisignKey(c.From)
	if err != nil {
		return false
	}
	_, _, err = component.VerifyMinisign([]component.MinisignKey{from}, KeyStatement(publisher, c.From, c.To), []byte(c.Signature))
	return err == nil
}

// step is one usable key change. reviewed is empty when the old key signed it.
type step struct{ from, to, reviewed string }

func (p Publisher) changes(id string) (out []step) {
	for _, c := range p.KeyChanges {
		s := step{canon(c.From), canon(c.To), c.Reviewed}
		if c.signed(id) {
			s.reviewed = ""
		} else if c.Reviewed == "" {
			continue
		}
		out = append(out, s)
	}
	return out
}

// leads reports whether the key from handed over to the key to, step by step. It only goes
// forward: anybody can sign that their own key was followed by a known one, so a change that
// ends at an installed key proves nothing about where it started. reviewed is the index's
// words for a step the old key did not sign; a way without such a step is preferred.
func (p Publisher) leads(id, from, to string) (reviewed string, ok bool) {
	from, to = canon(from), canon(to)
	if from == "" || to == "" {
		return "", false
	}
	all := p.steps
	if all == nil {
		all = p.changes(id)
	}
	signed := slices.DeleteFunc(slices.Clone(all), func(s step) bool { return s.reviewed != "" })
	for _, steps := range [][]step{signed, all} {
		words := map[string]string{from: ""}
		for queue := []string{from}; len(queue) > 0; queue = queue[1:] {
			if queue[0] == to {
				return words[to], true
			}
			for _, s := range steps {
				if _, seen := words[s.to]; s.from == queue[0] && !seen {
					words[s.to] = cmp.Or(s.reviewed, words[s.from])
					queue = append(queue, s.to)
				}
			}
		}
	}
	return "", false
}

// revocation finds what withdraws version of e.
func (d *Doc) revocation(id, publisher, version string) *Revocation {
	for i, r := range d.Revoked {
		if (r.Component != "" && r.Component == id || r.Component == "" && r.Publisher != "" && r.Publisher == publisher) &&
			(len(r.Versions) == 0 || slices.Contains(r.Versions, version) || slices.Contains(r.Versions, "*")) {
			return &d.Revoked[i]
		}
	}
	return nil
}

func (d *Doc) entry(id string) *Entry {
	if i := slices.IndexFunc(d.Components, func(e Entry) bool { return e.ID == id }); i >= 0 {
		return &d.Components[i]
	}
	return nil
}

func (e *Entry) version(v string) *Version {
	if i := slices.IndexFunc(e.Versions, func(x Version) bool { return x.Version == v }); i >= 0 {
		return &e.Versions[i]
	}
	return nil
}

// pkg is the version's file for platform. One in WebAssembly fits all of them and comes before a
// build for platform: a version that has one is shown as sandboxed, so that is what has to be installed.
func (v *Version) pkg(platform string) *Package {
	for _, fits := range []func(Package) bool{func(p Package) bool { return p.wasm() }, func(p Package) bool { return slices.Contains(p.Platforms, platform) }} {
		if i := slices.IndexFunc(v.Packages, fits); i >= 0 {
			return &v.Packages[i]
		}
	}
	return nil
}

func (p *Package) wasm() bool { return slices.Contains(p.Platforms, component.WasmPlatform) }
