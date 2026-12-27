package index

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
)

// The other side: the repository an index is made from. It is a folder in git
// with one file per component and per publisher, so a change is a pull request
// people can read. `kild components index check` is its CI; build writes
// index.json, which the owner signs by hand with an offline key.

// Settings is settings.json, the index's own data.
type Settings struct {
	Name      string `json:"name"`
	ValidDays int    `json:"validDays"`
}

// Finding is one thing the check has to say about a file.
type Finding struct {
	File    string `json:"file"`
	Warning bool   `json:"warning,omitempty"` // a person should look; it does not fail the check
	Text    string `json:"text"`
}

// CheckOptions are what the check compares with.
type CheckOptions struct {
	Builtins []Named // what Kild has built in: nobody may take or imitate it
	Previous *Doc    // the published index; nil: the first one
	Packages bool    // download every package that is not in Previous and look into it
	Now      time.Time
	// Limits bound a package; Client reads them. Zero: the settings' defaults and the guarded client.
	Client func(*config.Resolver) *http.Client
}

// Load reads the folder into an unsigned index. Findings are what cannot be read or used.
func Load(dir string) (*Doc, Settings, []Finding, error) {
	var set Settings
	if err := readJSON(filepath.Join(dir, "settings.json"), &set); err != nil {
		return nil, set, nil, fmt.Errorf("%s is not an index repository: %w. Start one with kild components index init %s", dir, err, dir)
	}
	d := &Doc{Type: DocType, Format: Format, Name: set.Name, Publishers: map[string]Publisher{}, Components: []Entry{}, Revoked: []Revocation{}}
	var out []Finding
	each := func(sub string, f func(file, id string) error) error {
		root := filepath.Join(dir, sub)
		return filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) && p == root {
				return nil
			}
			if err != nil || e.IsDir() || strings.HasPrefix(e.Name(), ".") { // .gitkeep
				return err
			}
			rel, _ := filepath.Rel(root, p)
			rel = filepath.ToSlash(rel)
			file := sub + "/" + rel
			if path.Ext(rel) != ".json" {
				out = append(out, Finding{File: file, Text: "only .json files belong here"})
			} else if err := f(file, strings.TrimSuffix(rel, ".json")); err != nil {
				out = append(out, Finding{File: file, Text: err.Error()})
			}
			return nil
		})
	}
	err := errors.Join(
		each("publishers", func(file, id string) error {
			var p Publisher
			if !nameRe.MatchString(id) {
				return errors.New("the file name is the publisher's id: small letters, digits and dashes")
			}
			err := readJSON(filepath.Join(dir, file), &p)
			d.Publishers[id] = p
			return err
		}),
		each("components", func(file, id string) error {
			var e Entry
			if err := readJSON(filepath.Join(dir, file), &e); err != nil {
				return err
			}
			if e.ID != id {
				return fmt.Errorf("the id is %q and the file says %q: components/<kind>/<name>.json holds <kind>/<name>", e.ID, id)
			}
			d.Components = append(d.Components, e)
			return nil
		}))
	if e := readJSON(filepath.Join(dir, "revoked.json"), &d.Revoked); e != nil && !errors.Is(e, fs.ErrNotExist) {
		out = append(out, Finding{File: "revoked.json", Text: e.Error()})
	}
	return d, set, out, err
}

func readJSON(file string, into any) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields() // a misspelled field would silently lose a permission
	if err := dec.Decode(into); err != nil {
		return fmt.Errorf("it is not valid: %w", err)
	}
	return nil
}

// inherit says for each published version which key signed it, once its publisher has another one.
func inherit(d, prev *Doc) {
	if prev == nil {
		return
	}
	for i := range d.Components {
		e := &d.Components[i]
		old := prev.entry(e.ID)
		if old == nil || old.Publisher != e.Publisher {
			continue
		}
		p, was := d.Publishers[e.Publisher], prev.Publishers[e.Publisher]
		for j := range e.Versions {
			v := &e.Versions[j]
			if ov := old.version(v.Version); ov != nil && v.Key == "" && canon(was.signer(ov)) != canon(p.Key) {
				v.Key = was.signer(ov)
			}
		}
	}
}

// Build turns the folder into the next index.json, to be signed.
func Build(dir string, prev *Doc, now time.Time) ([]byte, *Doc, error) {
	d, set, bad, err := Load(dir)
	if err != nil {
		return nil, nil, err
	}
	inherit(d, prev)
	if len(bad) > 0 {
		return nil, nil, fmt.Errorf("%s: %s", bad[0].File, bad[0].Text)
	}
	d.Version = 1
	if prev != nil {
		d.Version = prev.Version + 1
	}
	d.Created = now.UTC().Truncate(time.Second)
	d.Expires = d.Created.AddDate(0, 0, set.ValidDays)
	b, err := json.MarshalIndent(d, "", " ")
	return append(b, '\n'), d, err
}

// Check reads the folder as a reviewer would. An error is about the check itself, not the content.
func Check(ctx context.Context, dir string, o CheckOptions) ([]Finding, error) {
	d, set, out, err := Load(dir)
	if err != nil {
		return nil, err
	}
	inherit(d, o.Previous)
	bad := func(file, format string, a ...any) {
		out = append(out, Finding{File: file, Text: fmt.Sprintf(format, a...)})
	}
	warn := func(file, format string, a ...any) {
		out = append(out, Finding{File: file, Warning: true, Text: fmt.Sprintf(format, a...)})
	}
	if !nameRe.MatchString(set.Name) || deviceRe.MatchString(set.Name) {
		bad("settings.json", "name %q must be small letters, digits and dashes", set.Name)
	}
	if set.Name != OfficialName && PassesForKild(set.Name) {
		bad("settings.json", "name %q passes for Kild's own index, and servers refuse it. Take one that says whose it is", set.Name)
	}
	if set.ValidDays < 1 || set.ValidDays > 366 {
		bad("settings.json", "validDays is %d; use 1 to 366. It must be longer than the time between two signings", set.ValidDays)
	}

	var names []string // of the publishers before
	for _, id := range slices.Sorted(maps.Keys(d.Publishers)) {
		file, p := "publishers/"+id+".json", d.Publishers[id]
		checkPublisher(file, id, p, o.Previous, bad)
		if i := slices.IndexFunc(names, func(o string) bool { return alike(d.Publishers[o].Name, p.Name) || alike(o, id) }); i >= 0 {
			bad(file, "%s (%q) reads like publishers/%s.json (%q). Two publishers need names people can tell apart", id, p.Name, names[i], d.Publishers[names[i]].Name)
		}
		if PassesForKild(p.Name) || PassesForKild(id) {
			if set.Name == OfficialName { // Kild itself is in there: the reviewer tells who it is
				warn(file, "%s (%q) passes for Kild itself. Make sure that its key is Kild's own", id, p.Name)
			} else {
				bad(file, "%s (%q) would pass for Kild itself. Take another name", id, p.Name)
			}
		}
		names = append(names, id)
	}
	for _, e := range d.Components {
		file := "components/" + e.ID + ".json"
		checkEntry(file, e, d, bad)
		checkKeys(file, e, d, o.Previous, bad)
		if slices.Contains(ids(o.Builtins), e.ID) {
			bad(file, "%s is built into Kild; take another id", e.ID)
		}
		others := ids(o.Builtins)
		var named []Named
		for _, x := range d.Components { // one publisher may name its own things alike
			if x.Publisher != e.Publisher {
				others = append(others, x.ID)
				named = append(named, Named{x.ID, x.Name})
			}
		}
		if other, exact := Lookalike(e.ID, others); exact {
			bad(file, "%s looks like %s, so people would install the wrong one. Take a name that differs in more than look-alike letters and dashes", e.ID, other)
		} else if other != "" {
			warn(file, "%s is one letter away from %s. Make sure it is not meant to be mistaken for it", e.ID, other)
		}
		if other := lookalikeName(e.ID, e.Name, o.Builtins); other != "" {
			bad(file, "its name %q reads like Kild's own %s. Say in the name what is different about this one", e.Name, other)
		} else if other := lookalikeName(e.ID, e.Name, named); other != "" {
			warn(file, "its name %q reads like that of %s, by somebody else. Make sure it is not meant to be mistaken for it", e.Name, other)
		}
		if _, short := split(e.ID); PassesForKild(e.Name) || PassesForKild(short) {
			if set.Name == OfficialName {
				warn(file, "its name (%q, %s) passes for Kild itself. Make sure that its publisher %s is Kild", e.Name, e.ID, e.Publisher)
			} else {
				bad(file, "its name (%q, %s) would pass for Kild itself. Take another one", e.Name, e.ID)
			}
		}
	}
	for i, r := range d.Revoked {
		if (r.Component == "") == (r.Publisher == "") || r.Reason == "" || !slices.Contains(revocationTypes, r.Type) || r.Date.IsZero() {
			bad("revoked.json", "entry %d needs a component or a publisher, a type (%s), a reason and a date", i+1, strings.Join(revocationTypes, ", "))
		}
	}
	if p := o.Previous; p != nil {
		checkHistory(d, p, bad)
	}
	if o.Packages {
		if err := checkPackages(ctx, d, o, bad); err != nil {
			return out, err
		}
	}
	return out, nil
}

func checkPublisher(file, id string, p Publisher, prev *Doc, bad func(string, string, ...any)) {
	switch {
	case p.Name == "":
		bad(file, "a name is missing")
	case !readable(p.Name):
		bad(file, "the name shows nothing people could read: it needs letters or digits")
	case p.Name != line(p.Name, 80):
		bad(file, "the name holds control or invisible characters or is longer than 80")
	case foreign(p.Name):
		bad(file, "name %q mixes in letters of another alphabet, which can look like Latin ones", p.Name)
	}
	if p.URL != "" && httpsURL(p.URL) == "" {
		bad(file, "url must be an https address")
	}
	if p.Key == "" {
		bad(file, "a key is missing: the one-line public key from minisign.pub, made with minisign -G -E")
		return
	}
	if _, err := component.ParseMinisignKey(p.Key); err != nil {
		bad(file, "key: %v", err)
		return
	}
	if len(p.KeyChanges) > maxKeyChanges {
		bad(file, "keyChanges has %d entries and servers read %d", len(p.KeyChanges), maxKeyChanges)
	}
	for i, c := range p.KeyChanges {
		switch {
		case canon(c.From) == "" || canon(c.To) == "":
			bad(file, "keyChanges[%d]: from and to must be public keys (RW…)", i)
		case !c.signed(id) && c.Reviewed == "":
			bad(file, "keyChanges[%d] is neither signed by the old key nor reviewed", i)
		}
	}
	if prev == nil {
		return
	}
	if old, ok := prev.Publishers[id]; ok && old.Key != "" {
		if _, ok := p.leads(id, old.Key, p.Key); !ok {
			bad(file, "the key changed without proof. Add a keyChanges entry with a signature by the old key over the statement from kild components index key-change, or say under reviewed how you made sure it is the same publisher")
		}
	}
}

// checkKeys: a key that was replaced signs nothing new. Whoever has it now may not be the publisher.
func checkKeys(file string, e Entry, d, prev *Doc, bad func(string, string, ...any)) {
	p := d.Publishers[e.Publisher]
	for _, v := range e.Versions {
		if v.Key == "" || canon(v.Key) == canon(p.Key) {
			continue
		}
		if _, ok := p.leads(e.Publisher, v.Key, p.Key); !ok {
			bad(file, "version %s: its key is not one %s used before (keyChanges in publishers/%s.json)", v.Version, e.Publisher, e.Publisher)
			continue
		}
		var old *Entry
		if prev != nil {
			old = prev.entry(e.ID)
		}
		if prev != nil && (old == nil || old.version(v.Version) == nil) {
			bad(file, "version %s is new and signed with a key that was replaced. Sign it with today's key", v.Version)
		}
	}
}

func foreign(name string) bool {
	return strings.ContainsFunc(name, func(r rune) bool { return unicode.IsLetter(r) && !unicode.Is(unicode.Latin, r) })
}

func checkEntry(file string, e Entry, d *Doc, bad func(string, string, ...any)) {
	c := e
	c.Tags = slices.Clone(e.Tags)
	c.Versions = nil
	clean(&c)
	switch {
	case e.Name != "" && !readable(e.Name):
		bad(file, "the name shows nothing people could read: it needs letters or digits")
	case !idRe.MatchString(e.ID):
		bad(file, "id %q must be <kind>/<name> in small letters, digits and dashes", e.ID)
	case c.Name != e.Name || c.Summary != e.Summary || c.License != e.License || c.Replaces != e.Replaces || c.Readme != strings.TrimSpace(e.Readme) || !slices.Equal(c.Tags, e.Tags):
		bad(file, "name, summary, license, replaces, readme or tags hold control characters, line breaks or invisible characters, or are too long (name 60, summary 200)")
	case e.Summary == "":
		bad(file, "a summary is missing: one line that says what it does")
	case foreign(e.Name):
		bad(file, "name %q mixes in letters of another alphabet, which can look like Latin ones", e.Name)
	case c.Homepage != e.Homepage || c.Source != e.Source:
		bad(file, "homepage and source must be https addresses")
	case c.Icon != e.Icon:
		bad(file, "icon %q must be the name of a lucide icon or svgl:<slug>, never an address", e.Icon)
	}
	if !component.KnownKind(e.Kind) {
		bad(file, "kind %q is not one this Kild knows (%s). Copy it from the manifest; if it is newer than this Kild, update Kild and check again", truncate(e.Kind, 40), strings.Join(component.Kinds(), ", "))
	}
	if _, ok := d.Publishers[e.Publisher]; !ok {
		bad(file, "there is no publishers/%s.json", e.Publisher)
	}
	if len(e.Versions) == 0 {
		bad(file, "it has no version")
	}
	seen := map[string]bool{}
	for _, v := range e.Versions {
		at := "version " + v.Version + ": "
		if !validVersion(v.Version) || seen[v.Version] {
			bad(file, "%sit must be a semantic version like 1.2.3, once", at)
		}
		seen[v.Version] = true
		if v.Published.IsZero() {
			bad(file, "%spublished is missing", at)
		}
		if v.MinKild != "" && !validVersion(v.MinKild) {
			bad(file, "%sminKild %q is not a version like 0.14.0", at, v.MinKild)
		}
		if err := component.CheckPermissions(v.Permissions); err != nil {
			bad(file, "%s%v", at, err)
		}
		if len(v.Contracts) == 0 {
			bad(file, "%scontracts is missing; copy it from the manifest", at)
		}
		if len(v.Packages) == 0 {
			bad(file, "%sit has no package", at)
		}
		for _, p := range v.Packages {
			ok := shaRe.MatchString(p.SHA256) && p.Size > 0 && len(p.Platforms) > 0 && len(p.URLs) > 0 && len(p.URLs) <= maxURLs
			for _, x := range p.Platforms {
				ok = ok && platformRe.MatchString(x)
			}
			ok = ok && (!p.wasm() || len(p.Platforms) == 1)
			for _, u := range p.URLs {
				ok = ok && httpsURL(u) != ""
			}
			if !ok {
				bad(file, "%sa package needs platforms (linux/amd64, or wasm alone for WebAssembly), a sha256 in small letters, a size in bytes and one to %d https addresses", at, maxURLs)
			}
		}
	}
}

// checkHistory: what was published stays true. A version's bytes never change, a warning is never taken back in silence.
func checkHistory(d, prev *Doc, bad func(string, string, ...any)) {
	if d.Name != prev.Name {
		bad("settings.json", "the name was %s; servers refuse an index that changes its name", prev.Name)
	}
	for _, old := range prev.Components {
		file := "components/" + old.ID + ".json"
		e := d.entry(old.ID)
		if e == nil {
			continue // removed: installed ones keep running and say so
		}
		if e.Publisher != old.Publisher {
			bad(file, "the publisher was %s. Handing a component to somebody else is how good ones turn bad: it needs a new id", old.Publisher)
		}
		for _, ov := range old.Versions {
			v := e.version(ov.Version)
			if v == nil {
				continue
			}
			for _, op := range ov.Packages {
				i := slices.IndexFunc(v.Packages, func(p Package) bool { return p.SHA256 == op.SHA256 })
				if i < 0 {
					bad(file, "version %s: its package %s is gone or was replaced. A published version never changes; release a new one", ov.Version, truncate(op.SHA256, 12))
				} else if np := v.Packages[i]; np.Size != op.Size || !slices.Equal(np.Platforms, op.Platforms) {
					bad(file, "version %s: the size or platforms of package %s changed, and the file did not", ov.Version, truncate(op.SHA256, 12))
				}
			}
			// Known packages are not downloaded again, so what they were checked against stays.
			if !maps.Equal(v.Contracts, ov.Contracts) || len(component.MorePermissions(v.Permissions, ov.Permissions))+len(component.MorePermissions(ov.Permissions, v.Permissions)) > 0 {
				bad(file, "version %s: its permissions or contracts changed. A published version never changes; release a new one", ov.Version)
			}
			if canon(d.Publishers[e.Publisher].signer(v)) != canon(prev.Publishers[old.Publisher].signer(&ov)) {
				bad(file, "version %s: it was signed with another key. Leave key out; build fills it in", ov.Version)
			}
		}
	}
	for _, r := range prev.Revoked {
		if !slices.ContainsFunc(d.Revoked, func(n Revocation) bool {
			return n.Component == r.Component && n.Publisher == r.Publisher &&
				(len(n.Versions) == 0 || len(r.Versions) > 0 && !slices.ContainsFunc(r.Versions, func(v string) bool { return !slices.Contains(n.Versions, v) }))
		}) {
			bad("revoked.json", "the revocation of %s %s is gone. Servers would stop warning about it", cmp.Or(r.Component, r.Publisher), strings.Join(r.Versions, ", "))
		}
	}
}

func checkPackages(ctx context.Context, d *Doc, o CheckOptions, bad func(string, string, ...any)) error {
	tmp, err := os.MkdirTemp("", "kild-index-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	s := &Service{o: Options{Config: config.NewResolver(nil, nil), Client: o.Client}, dir: tmp}
	if s.o.Client == nil {
		s.o.Client = client
	}
	known := map[string]bool{}
	if o.Previous != nil {
		for _, e := range o.Previous.Components {
			for _, v := range e.Versions {
				for _, p := range v.Packages {
					known[e.ID+" "+v.Version+" "+p.SHA256] = true
				}
			}
		}
	}
	for _, e := range d.Components {
		for _, v := range e.Versions {
			for _, p := range v.Packages {
				if known[e.ID+" "+v.Version+" "+p.SHA256] || !shaRe.MatchString(p.SHA256) || p.Size <= 0 {
					continue
				}
				if p.Size > component.DefaultPackageLimits().MaxBytes {
					bad("components/"+e.ID+".json", "version %s: a package of %d bytes is more than servers accept by default", v.Version, p.Size)
					continue
				}
				if err := s.checkPublished(ctx, filepath.Join(tmp, "p"+component.PackageExt), e, v, p, d.Publishers[e.Publisher]); err != nil {
					bad("components/"+e.ID+".json", "version %s: %v", v.Version, err)
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
			}
		}
	}
	return nil
}

func (s *Service) checkPublished(ctx context.Context, file string, e Entry, v Version, p Package, pub Publisher) error {
	if err := s.download(ctx, p.URLs, &p, file, func(int64) {}); err != nil {
		return err
	}
	c, err := component.CheckPackageFile(file, s.dir, component.DefaultPackageLimits(), false)
	if err != nil {
		return err
	}
	if _, err := Match(c, e, v, pub); err != nil {
		return err
	}
	if err := component.CheckPermissions(c.Manifest.Permissions); err != nil {
		return fmt.Errorf("the package's manifest: %w", err)
	}
	if more := component.MorePermissions(c.Manifest.Permissions, v.Permissions); len(more) > 0 {
		return fmt.Errorf("the index shows permissions the package does not ask for: %s", Describe(more))
	}
	if !maps.Equal(c.Manifest.Contracts, v.Contracts) {
		return errors.New("contracts differ from the package's manifest")
	}
	for _, x := range p.Platforms {
		if _, ok := c.Manifest.Run.Binaries[x]; !ok {
			return fmt.Errorf("it holds no build for %s", x)
		}
	}
	return nil
}
