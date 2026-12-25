package index

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/update"
)

// List is every index and every component in them.
type List struct {
	Sources    []Source `json:"sources" nullable:"false"`
	Items      []Item   `json:"items" nullable:"false"`
	Error      string   `json:"error,omitempty" doc:"component.index.urls cannot be used, and why."`
	Platform   string   `json:"platform" doc:"This server's os/arch."`
	RunsAsRoot bool     `json:"runsAsRoot" doc:"The kild server runs as root, so every component does too, whatever it declares."`
	AutoUpdate bool     `json:"autoUpdate" doc:"component.index.auto_update."`
	Unsigned   bool     `json:"allowUnsigned" doc:"component.packages.allow_unsigned."`
}

// Item is one component of one index. The same id in two indexes is two items.
type Item struct {
	ID            string         `json:"id" doc:"The component id, e.g. e/hello."`
	Index         string         `json:"index" doc:"The index it is from."`
	Official      bool           `json:"official" doc:"From Kild's own index."`
	Kind          string         `json:"kind" doc:"The contract it implements, e.g. egress."`
	Name          string         `json:"name"`
	Summary       string         `json:"summary"`
	Icon          string         `json:"icon,omitempty" doc:"A lucide icon name or svgl:<slug>. Never an address."`
	Publisher     string         `json:"publisher"`
	PublisherURL  string         `json:"publisherUrl,omitempty"`
	KeyID         string         `json:"keyId,omitempty" doc:"The key latest must be signed with. Empty: it is unsigned."`
	Tier          component.Tier `json:"tier" doc:"official: Kild's release key. verified: a publisher the index vouches for. community: unsigned, nobody does."`
	Homepage      string         `json:"homepage,omitempty"`
	Source        string         `json:"source,omitempty"`
	License       string         `json:"license,omitempty"`
	Replaces      string         `json:"replaces,omitempty" doc:"What it replaces, in the publisher's words."`
	Tags          []string       `json:"tags" nullable:"false"`
	Latest        *VersionView   `json:"latest,omitempty" doc:"The version to install: the newest that runs here, else the newest with why it does not."`
	Installed     *InstalledView `json:"installed,omitempty"`
	Update        bool           `json:"update" doc:"latest is newer than what is installed and can be installed."`
	Builtin       bool           `json:"builtin,omitempty" doc:"This Kild already has it built in; it cannot be installed."`
	AlsoIn        []string       `json:"alsoIn" nullable:"false" doc:"Other indexes that offer the same id. They are never merged."`
	Lookalike     string         `json:"lookalike,omitempty" doc:"A built-in or official component whose name this one could be mistaken for."`
	NotKild       bool           `json:"notKild,omitempty" doc:"It is not Kild's, and its name, its publisher's or its index's sounds as if it were."`
	Gone          bool           `json:"gone,omitempty" doc:"Installed, and no longer in its index (or the index was removed)."`
	Operation     *Operation     `json:"operation,omitempty" doc:"The installation that runs now, or how the last one ended."`
	KeyChanged    string         `json:"keyChanged,omitempty" doc:"keyChanged of latest."`
	NewestVersion string         `json:"newestVersion,omitempty" doc:"The newest version in the index, when it is not latest."`
}

// VersionView is one version as this server sees it.
type VersionView struct {
	Version     string                 `json:"version"`
	Published   time.Time              `json:"published"`
	Changes     string                 `json:"changes,omitempty"`
	Stability   string                 `json:"stability,omitempty"`
	MinKild     string                 `json:"minKild,omitempty"`
	Platforms   []string               `json:"platforms" nullable:"false"`
	Size        int64                  `json:"size,omitempty" doc:"Bytes to download for this server."`
	SHA256      string                 `json:"sha256,omitempty"`
	Permissions []component.Permission `json:"permissions" nullable:"false" doc:"What it says it does outside its own folder, the riskiest first. Declared and signed by the publisher. When platforms has wasm, Kild holds it to this list, otherwise it is not enforced."`
	New         []component.Permission `json:"newPermissions" nullable:"false" doc:"What it asks for beyond the installed version."`
	Needs       []string               `json:"needs" nullable:"false" doc:"Programs to install on the server first."`
	Blocked     string                 `json:"blocked,omitempty" doc:"Why it cannot be installed here, and what to do. Empty: it can."`
	BlockedTag  string                 `json:"blockedTag,omitempty" doc:"The same in two or three words, for a card."`
	Revoked     *Revocation            `json:"revoked,omitempty"`
	KeyID       string                 `json:"keyId,omitempty" doc:"The key its package must be signed with. Empty: it is unsigned."`
	Tier        component.Tier         `json:"tier" doc:"official, verified or community, by that key."`
	KeyChanged  string                 `json:"keyChanged,omitempty" doc:"It is signed with another key than the installed version, and the old key did not sign that change: how the index made sure it is the same publisher."`
	Consent     string                 `json:"consent,omitempty" doc:"Send it back when installing: it stands for exactly this package, key and list of permissions."`
	Installed   bool                   `json:"installed,omitempty"`
}

// InstalledView is what is installed of a component.
type InstalledView struct {
	Version   string      `json:"version"`
	File      string      `json:"file" doc:"Its file in the drop-in folder; DELETE /v1/component-packages/{file} uninstalls it."`
	Pinned    bool        `json:"pinned" doc:"Stays on this version: no automatic updates."`
	At        time.Time   `json:"at"`
	Instances int         `json:"instances"`
	Previous  string      `json:"previous,omitempty" doc:"The version before, kept on this server to go back to."`
	PrevGone  bool        `json:"previousRevoked,omitempty" doc:"previous was withdrawn too: do not go back to it."`
	Revoked   *Revocation `json:"revoked,omitempty" doc:"The installed version was withdrawn."`
	Failed    *Failure    `json:"failed,omitempty" doc:"The last update that did not work; Kild went back."`
	Error     string      `json:"error,omitempty" doc:"Why the installed package is not loaded now."`
	Index     string      `json:"index" doc:"The index it was installed from. Updates come only from there."`
}

// Failure is an update that was undone.
type Failure struct {
	Version string    `json:"version"`
	Error   string    `json:"error"`
	At      time.Time `json:"at"`
}

// Detail is one component with everything there is to read.
type Detail struct {
	Item
	Readme   string        `json:"readme,omitempty" doc:"Plain text."`
	Versions []VersionView `json:"versions" nullable:"false"`
}

// LeavesSandbox is in VersionView.New when the installed version is WebAssembly, which Kild holds to
// its permissions, and this one is a program, which it cannot. No manifest can declare it.
const LeavesSandbox = "unsandboxed"

// look is what a view needs to know about this server, read once per request.
type look struct {
	installed map[string]*Installed
	packages  map[string]component.PackageStatus // by component id
	builtins  []string
	known     []Named // the built-in ones with the names on their cards
	unsigned  bool
	official  []component.MinisignKey
}

func (s *Service) look(ctx context.Context) (look, error) {
	in, err := s.installed(ctx)
	if err != nil {
		return look{}, err
	}
	l := look{installed: map[string]*Installed{}, packages: map[string]component.PackageStatus{}}
	for _, i := range in {
		l.installed[i.ID] = i
	}
	for _, p := range s.o.Host.Packages() {
		if have, ok := l.packages[p.ID]; p.ID != "" && (!ok || have.State != component.PackageLoaded) {
			l.packages[p.ID] = p
		}
	}
	for _, d := range s.o.Host.Definitions() {
		if d.Package == nil {
			l.builtins = append(l.builtins, d.ID)
		}
	}
	names := s.builtinNames(ctx, l.builtins)
	for _, id := range l.builtins {
		l.known = append(l.known, Named{id, names[id]})
	}
	l.unsigned, _ = s.o.Host.PackagePolicy()
	l.official, _ = component.ParseMinisignKeys(component.OfficialKeys)
	return l, nil
}

// List returns what can be browsed. It opens no connection.
func (s *Service) List(ctx context.Context) (List, error) {
	out := List{Sources: []Source{}, Items: []Item{}, Platform: component.Platform(), RunsAsRoot: os.Geteuid() == 0,
		AutoUpdate: setAuto.Get(s.o.Config, config.Instance)}
	lk, err := s.look(ctx)
	if err != nil {
		return out, err
	}
	out.Unsigned = lk.unsigned
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bad != nil {
		out.Error = s.bad.Error()
	}
	shown := map[string]bool{}
	for _, l := range s.sources {
		out.Sources = append(out.Sources, s.source(l))
		if l.doc == nil {
			continue
		}
		for i := range l.doc.Components {
			e := &l.doc.Components[i]
			it := s.item(lk, l, e)
			if it.Installed != nil && it.Installed.Index == it.Index {
				shown[e.ID] = true
			}
			out.Items = append(out.Items, it)
		}
	}
	for id, in := range lk.installed {
		if !shown[id] && in.Version != "" { // its index was removed or dropped it: still there, still to be seen
			out.Items = append(out.Items, s.gone(lk, in))
		}
	}
	slices.SortFunc(out.Items, func(a, b Item) int {
		return cmp.Or(strings.Compare(a.Kind, b.Kind), strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)), strings.Compare(a.Index, b.Index))
	})
	return out, nil
}

// Get returns one component. index may be empty when only one has it.
func (s *Service) Get(ctx context.Context, id, index string) (Detail, error) {
	lk, err := s.look(ctx)
	if err != nil {
		return Detail{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	l, e, err := s.find(lk, id, index)
	if err != nil {
		if in := lk.installed[id]; in != nil && in.Version != "" && (index == "" || index == in.Index) {
			return Detail{Item: s.gone(lk, in), Versions: []VersionView{}}, nil
		}
		return Detail{}, err
	}
	out := Detail{Item: s.item(lk, l, e), Readme: e.Readme, Versions: []VersionView{}}
	for i := range e.Versions {
		out.Versions = append(out.Versions, s.version(lk, l, e, &e.Versions[i]))
	}
	return out, nil
}

// find is the entry of id; without an index, the installed one's or the only one.
func (s *Service) find(lk look, id, index string) (*loaded, *Entry, error) {
	if in := lk.installed[id]; index == "" && in != nil {
		index = in.Index
	}
	var in []string
	var src *loaded
	var entry *Entry
	for _, l := range s.sources {
		if l.doc == nil || index != "" && l.rec.Name != index {
			continue
		}
		if e := l.doc.entry(id); e != nil {
			src, entry = l, e
			in = append(in, l.rec.Name)
		}
	}
	switch {
	case len(in) == 1:
		return src, entry, nil
	case len(in) > 1:
		return nil, nil, refuse(http.StatusConflict, "which_index", "Which one?", "%s is in %s. They may be two different programs: say which index you mean (index=%s).", id, strings.Join(in, " and "), in[0])
	case !slices.ContainsFunc(s.sources, func(l *loaded) bool { return l.doc != nil }):
		own := ""
		if OfficialURL == "" {
			own = "Kild's own index is not published yet. "
		}
		return nil, nil, refuse(http.StatusNotFound, "no_index", "No component index yet", own+"No list in component.index.urls was read, so there is nothing to look for %s in. Add one: kild config set component.index.urls \"https://example.com/index.json RW…\", then kild components refresh, which says what is wrong with it. With the component's .kpkg file you need no index: kild components packages add <file>.", id)
	case index != "":
		return nil, nil, refuse(http.StatusNotFound, "not_found", "Not in the index", "The index %s has no component %s. GET /v1/component-index lists what there is.", index, id)
	}
	return nil, nil, refuse(http.StatusNotFound, "not_found", "Not in the index", "No index has a component %s. GET /v1/component-index lists what there is; kild components browse does too.", id)
}

func (s *Service) item(lk look, l *loaded, e *Entry) Item {
	p := l.doc.Publishers[e.Publisher]
	it := Item{ID: e.ID, Index: l.rec.Name, Official: l.src.Official, Kind: e.Kind, Name: e.Name, Summary: e.Summary, Icon: e.Icon,
		Publisher: cmp.Or(p.Name, e.Publisher), PublisherURL: p.URL, Tier: tier(p.Key, lk.official), Homepage: e.Homepage, Source: e.Source, License: e.License,
		Replaces: e.Replaces, Tags: nonNil(e.Tags), AlsoIn: []string{}, Builtin: slices.Contains(lk.builtins, e.ID)}
	near := slices.Clone(lk.known)
	for _, o := range s.sources {
		if o != l && o.doc != nil && o.doc.entry(e.ID) != nil {
			it.AlsoIn = append(it.AlsoIn, o.rec.Name)
		}
		if o != l && o.doc != nil && o.src.Official {
			for i := range o.doc.Components {
				near = append(near, Named{o.doc.Components[i].ID, o.doc.Components[i].Name})
			}
		}
	}
	if !it.Builtin {
		if it.Lookalike, _ = Lookalike(e.ID, ids(near)); it.Lookalike == "" && !l.src.Official {
			it.Lookalike = lookalikeName(e.ID, e.Name, near)
		}
	}
	in := lk.installed[e.ID]
	it.Installed = s.installedView(lk, in)
	if v := s.latest(lk, l, e); v != nil {
		it.Latest, it.KeyID, it.KeyChanged, it.Tier = v, v.KeyID, v.KeyChanged, v.Tier
		if newest := e.Versions[0].Version; newest != v.Version {
			it.NewestVersion = newest
		}
		it.Update = in != nil && in.Index == l.rec.Name && in.Version != "" && v.Blocked == "" && compare(v.Version, in.Version) > 0
	}
	it.NotKild = !l.src.Official && it.Tier != component.TierOfficial && (PassesForKild(it.Publisher) || PassesForKild(e.Name) || PassesForKild(l.rec.Name))
	if r := s.ops[e.ID]; r != nil && r.op.Index == l.rec.Name {
		op := r.op
		it.Operation = &op
	}
	return it
}

// gone is an installed component no index lists.
func (s *Service) gone(lk look, in *Installed) Item {
	it := Item{ID: in.ID, Index: in.Index, Kind: in.Kind, Name: cmp.Or(in.Name, in.ID), Publisher: in.Publisher, Icon: in.Icon, Tier: lk.packages[in.ID].Tier,
		Tags: []string{}, AlsoIn: []string{}, Gone: true, Installed: s.installedView(lk, in), Summary: lk.packages[in.ID].Description}
	if it.Tier == "" {
		it.Tier = component.TierCommunity
	}
	for _, l := range s.sources {
		if l.doc != nil && l.doc.entry(in.ID) != nil {
			it.AlsoIn = append(it.AlsoIn, l.rec.Name)
		}
	}
	if r := s.ops[in.ID]; r != nil {
		op := r.op
		it.Operation = &op
	}
	return it
}

func (s *Service) installedView(lk look, in *Installed) *InstalledView {
	if in == nil || in.Version == "" { // empty: the first installation is still running
		return nil
	}
	p := lk.packages[in.ID]
	v := &InstalledView{Version: in.Version, File: in.File, Pinned: in.Pinned, At: in.At, Instances: p.Instances, Failed: in.Failed, Index: in.Index, Revoked: s.revoked(in)}
	if in.Previous != nil {
		v.Previous, v.PrevGone = in.Previous.Version, s.revocation(in, in.Previous.Version) != nil
	}
	switch {
	case p.File == "":
		v.Error = in.File + " is no longer in the drop-in folder. Install it again."
	case p.State != component.PackageLoaded:
		v.Error = p.Error
	case p.SHA256 != in.SHA256 && in.Pending == nil:
		v.Error = in.File + " was replaced by hand since it was installed from the index. Install it again to get back to the index's version."
	}
	return v
}

func (s *Service) revoked(in *Installed) *Revocation { return s.revocation(in, in.Version) }

func (s *Service) revocation(in *Installed, version string) *Revocation {
	i := slices.IndexFunc(s.sources, func(l *loaded) bool { return l.doc != nil && l.src.id() == in.Source })
	if i < 0 { // the index has a new key; its warnings are still wanted
		i = slices.IndexFunc(s.sources, func(l *loaded) bool { return l.doc != nil && l.rec.Name == in.Index })
	}
	if i < 0 {
		return nil
	}
	return s.sources[i].doc.revocation(in.ID, in.PublisherID, version)
}

// builtinNames are the names on the cards of what Kild has built in, asked once: asking builds each component.
func (s *Service) builtinNames(ctx context.Context, ids []string) map[string]string {
	s.namesOnce.Do(func() {
		s.names = make(map[string]string, len(ids))
		var mu sync.Mutex
		var wg sync.WaitGroup
		for _, id := range ids {
			wg.Go(func() {
				if info, err := s.o.Host.Describe(context.WithoutCancel(ctx), id); err == nil { // else its id is compared
					mu.Lock()
					s.names[id] = info.DisplayName
					mu.Unlock()
				}
			})
		}
		wg.Wait()
	})
	return s.names
}

func tier(key string, official []component.MinisignKey) component.Tier {
	switch key = canon(key); {
	case key == "":
		return component.TierCommunity
	case slices.ContainsFunc(official, func(o component.MinisignKey) bool { return o.String() == key }):
		return component.TierOfficial
	}
	return component.TierVerified
}

// follows reports whether v may replace the installed release: the same key signed it, or one that key handed
// over to. The release from before is always a way back. reviewed: see leads.
func follows(in *Installed, p Publisher, publisher string, v *Version) (reviewed string, ok bool) {
	key := p.signer(v)
	if in.Key == "" || canon(in.Key) == canon(key) { // one that was unsigned may start to sign
		return "", true
	}
	if pkg := v.pkg(component.Platform()); in.Previous != nil && pkg != nil && pkg.SHA256 == in.Previous.SHA256 {
		return "", true
	}
	return p.leads(publisher, in.Key, key)
}

// latest is the version to offer: the newest release that runs here, then the
// newest prerelease that does, then the newest of all with why it does not.
func (s *Service) latest(lk look, l *loaded, e *Entry) *VersionView {
	var pre, first *VersionView
	for i := range e.Versions {
		v := s.version(lk, l, e, &e.Versions[i])
		parsed, _ := update.ParseVersion(v.Version)
		switch {
		case v.Blocked == "" && !parsed.Prerelease():
			return &v
		case v.Blocked == "" && pre == nil:
			pre = &v
		case first == nil:
			first = &v
		}
	}
	return cmp.Or(pre, first)
}

func (s *Service) version(lk look, l *loaded, e *Entry, v *Version) VersionView {
	out := VersionView{Version: v.Version, Published: v.Published, Changes: v.Changes, Stability: v.Stability, MinKild: v.MinKild, Platforms: []string{},
		Permissions: riskiest(v.Permissions), New: []component.Permission{}, Needs: nonNil(v.Needs), Revoked: l.doc.revocation(e.ID, e.Publisher, v.Version)}
	for _, p := range v.Packages {
		out.Platforms = append(out.Platforms, p.Platforms...)
	}
	in := lk.installed[e.ID]
	if in != nil && in.Version != "" {
		out.New = nonNil(component.MorePermissions(in.Permissions, out.Permissions))
		out.Installed = in.Index == l.rec.Name && in.Version == v.Version
	}
	pkg := v.pkg(component.Platform())
	if in != nil && in.Version != "" && pkg != nil && !pkg.wasm() && (in.Sandboxed || lk.packages[e.ID].Mode == component.ModeWasm) {
		// The same list means less from now on: nothing holds the new version to it.
		out.New = append([]component.Permission{{Name: LeavesSandbox}}, out.New...)
	}
	out.BlockedTag, out.Blocked = s.blocked(lk, l, e, v, in)
	pub := l.doc.Publishers[e.Publisher]
	out.Tier = tier(pub.signer(v), lk.official)
	if k, err := component.ParseMinisignKey(pub.signer(v)); err == nil {
		out.KeyID = k.KeyID()
	}
	if in != nil && in.Version != "" && in.Index == l.rec.Name {
		out.KeyChanged, _ = follows(in, pub, e.Publisher, v)
	}
	if pkg != nil {
		out.Size, out.SHA256 = pkg.Size, pkg.SHA256
		out.Consent = consent(l.rec.Name, e.ID, v.Version, pkg.SHA256, pub.signer(v), v.Permissions)
	}
	return out
}

// blocked says why v cannot be installed here: a tag for the card and the whole story.
func (s *Service) blocked(lk look, l *loaded, e *Entry, v *Version, in *Installed) (tag, why string) {
	p := l.doc.Publishers[e.Publisher]
	key := p.signer(v)
	have, isPackage := lk.packages[e.ID]
	switch kild, ok := update.ParseVersion(s.o.Version); {
	case slices.Contains(lk.builtins, e.ID):
		return "Included", "This Kild has " + e.ID + " built in. There is nothing to install."
	case in != nil && in.Version != "" && in.Index != l.rec.Name:
		return "From " + in.Index, fmt.Sprintf("%s is installed from the index %s, and the one here may be another program. Uninstall it first: kild components uninstall %s", e.ID, in.Index, e.ID)
	case in == nil && isPackage && have.State != component.PackageRejected:
		return "Added by hand", fmt.Sprintf("%s is already here as %s in the drop-in folder, added by hand. Remove that file first (Settings, Components, Drop-in packages), then install it from the index.", e.ID, have.File)
	case l.doc.revocation(e.ID, e.Publisher, v.Version) != nil:
		return "Withdrawn", "This version was withdrawn: " + l.doc.revocation(e.ID, e.Publisher, v.Version).Reason
	case v.MinKild != "" && ok && older(kild, v.MinKild):
		return "Needs Kild " + v.MinKild, fmt.Sprintf("It needs Kild %s and this is %s. Update Kild first: kild update", v.MinKild, s.o.Version)
	case v.pkg(component.Platform()) == nil:
		_, arch, _ := strings.Cut(component.Platform(), "/")
		return "Not built for " + arch, fmt.Sprintf("Its publisher has no build for this server (%s). It exists for %s. Ask the publisher for one%s.", component.Platform(), platforms(v), at(e.Source))
	case v.pkg(component.Platform()).Size > s.o.Host.PackageMaxBytes():
		return "Too large", fmt.Sprintf("Its package is larger than %d bytes, the limit of component.packages.max_bytes. Raise that setting if you want it.", s.o.Host.PackageMaxBytes())
	case key == "" && !lk.unsigned:
		return "Not signed", "Its publisher does not sign its packages, so nobody can tell whether one was changed on the way. An admin can allow that with component.packages.allow_unsigned (dangerous)."
	case key != "" && canon(key) == "":
		return "Unusable key", fmt.Sprintf("The index lists a key for %s that this Kild cannot read. It must be a minisign Ed25519 key (made with minisign -G -E). Tell the owner of the index.", cmp.Or(p.Name, e.Publisher))
	}
	if !component.KnownKind(e.Kind) {
		return "Unknown kind", fmt.Sprintf("It is a component of the kind %q, which this Kild (%s) does not know. A newer Kild may: kild update. If Kild is up to date, the entry is wrong: tell its publisher%s.", e.Kind, s.o.Version, at(e.Source))
	}
	if err := component.CheckContracts(e.Kind, v.Contracts); err != nil {
		return "Needs another Kild", fmt.Sprintf("It does not fit this Kild: it %s. Look for another version of it, or update Kild.", strings.TrimPrefix(err.Error(), "component "))
	}
	if in != nil && in.Version != "" {
		reviewed, ok := follows(in, p, e.Publisher, v)
		if in.Source != l.src.id() && (!ok || reviewed != "" || in.Key == "") {
			// Same name, other key. A package the same publisher signed is the same program whoever lists it; anything else may not be.
			return "Another index", fmt.Sprintf("%s was installed from an index that is also called %s and has another key. This one may be somebody else's, and nothing proves that its %s is the same program. Your version keeps running. If the owner of the index replaced its key, ask them, then uninstall it and install it again.", e.ID, in.Index, e.ID)
		}
		if !ok && compare(v.Version, in.Version) < 0 {
			if _, earlier := p.leads(e.Publisher, key, in.Key); earlier {
				return "Earlier key", fmt.Sprintf("Version %s was signed with a key that %s has replaced since. Whoever has the old key could have made it, so across a key change Kild goes back only to the version it ran before. To use this one anyway, uninstall %s and install it again.", v.Version, cmp.Or(p.Name, e.Publisher), e.ID)
			}
		}
		if !ok {
			return "Key changed", fmt.Sprintf("Version %s is signed with another key than the one you installed with, and nothing proves it is still the same publisher: the old key did not hand over to it, and the index did not review it. Your version keeps running. Ask %s%s before you do anything; if it is right, uninstall and install again.", v.Version, cmp.Or(p.Name, e.Publisher), at(e.Source))
		}
	}
	return "", ""
}

func older(have update.Version, min string) bool {
	m, ok := update.ParseVersion(min)
	return ok && have.Compare(m) < 0
}

func platforms(v *Version) string {
	var out []string
	for _, p := range v.Packages {
		out = append(out, p.Platforms...)
	}
	return cmp.Or(strings.Join(out, ", "), "no platform at all")
}

func at(url string) string {
	if url == "" {
		return ""
	}
	return " (" + url + ")"
}

// riskiest sorts permissions as they are shown; one this Kild does not know comes first.
func riskiest(ps []component.Permission) []component.Permission {
	out := nonNil(slices.Clone(ps))
	slices.SortStableFunc(out, func(a, b component.Permission) int {
		return slices.Index(component.PermissionNames, a.Name) - slices.Index(component.PermissionNames, b.Name)
	})
	return out
}

// consent stands for exactly what an admin was shown.
func consent(index, id, version, sha, key string, ps []component.Permission) string {
	b, _ := json.Marshal([]any{index, id, version, sha, key, ps})
	return fullHash(b)[:32]
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// installed reads every record.
func (s *Service) installed(ctx context.Context) ([]*Installed, error) {
	var out []*Installed
	for after := ""; ; {
		page, next, err := s.o.Store.ListRecords(ctx, kindInstalled, after)
		if err != nil {
			return nil, err
		}
		for _, r := range page {
			in := &Installed{}
			if err := json.Unmarshal(r.Data, in); err != nil {
				return nil, fmt.Errorf("the record of %s is damaged: %w", r.ID, err)
			}
			in.ID = r.ID
			out = append(out, in)
		}
		if after = next; next == "" {
			return out, nil
		}
	}
}
