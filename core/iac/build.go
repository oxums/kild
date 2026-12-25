package iac

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"sort"
	"strings"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/vars"
)

// Secrets seals and opens one environment's values. owner is the resource id
// (vars.SharedOwner for shared variables and files); name is the variable
// name, or "file:<id>" / "file:<name>" for sealed files, as the API seals them.
type Secrets interface {
	Seal(owner, name, plaintext string) (string, error)
	Open(owner, name, sealed string) (string, error)
}

// Options tunes Build.
type Options struct {
	Secrets Secrets
	// Env holds the values of the local environment variables named by
	// fromEnv (FromEnvNames), sent by the CLI.
	Env map[string]string
	// Lenient skips checks that need a live environment (the pr block:
	// secrets come from the base environment when a preview is made).
	Lenient bool
}

// SecretChange is a secret whose stored value a build replaces.
type SecretChange struct {
	Path string // JSON Pointer in the environment's file form
	Why  string // "«new value from $NAME»" or "«generated»"
}

// keysOf returns id → key (the effective hostname) of every resource.
func keysOf(doc *domain.Document) map[string]string { return domain.EffectiveHostnames(doc) }

// groupKeys returns group id → key: the slug of its name, -2, -3… on a clash in id order.
func groupKeys(doc *domain.Document) map[string]string {
	out := map[string]string{}
	if doc == nil {
		return out
	}
	ids := sortedKeys(doc.VolumeGroups)
	used := map[string]bool{}
	for _, id := range ids {
		base := domain.Slugify(doc.VolumeGroups[id].Name)
		if base == "" {
			base = "group"
		}
		k := base
		for i := 2; used[k]; i++ {
			k = fmt.Sprintf("%s-%d", base, i)
		}
		out[id], used[k] = k, true
	}
	return out
}

// Export is the file form of a document: keys instead of ids, secrets as
// placeholders, defaults omitted. Deterministic.
func Export(doc *domain.Document) *Body {
	b := &Body{}
	if doc == nil {
		return b
	}
	keys, gkeys := keysOf(doc), groupKeys(doc)
	for id, r := range doc.Resources {
		if r == nil {
			continue
		}
		fr := &Resource{Kind: r.Kind, Name: r.Name, Group: r.Group, Bindings: nonEmpty(r.Bindings), SharedVariables: r.SharedVariables, VolumeGroup: gkeys[r.VolumeGroup]}
		if r.Icon != (domain.Icon{}) {
			ic := r.Icon
			fr.Icon = &ic
		}
		if len(r.Variables) > 0 {
			fr.Variables = map[string]Var{}
			for k, v := range r.Variables {
				fr.Variables[k] = exportVar(v)
			}
		}
		for _, va := range r.Volumes {
			key := keys[va.Volume]
			if key == "" {
				key = va.Volume // a dangling id: shown as is, so plan reports it
			}
			fr.Volumes = append(fr.Volumes, Attachment{Volume: key, MountPath: va.MountPath, ReadOnly: va.ReadOnly})
		}
		fr.Spec = specMap(r.Spec)
		for _, f := range r.Files {
			fm := FileMount{Path: f.Path, Encoding: f.Encoding, Sealed: f.Sealed, Variable: f.Variable, Shared: f.Shared, Template: f.Template, Mode: f.Mode}
			if !f.Sealed {
				fm.Content = f.Content
			}
			fr.Files = append(fr.Files, fm)
		}
		if b.Resources == nil {
			b.Resources = map[string]*Resource{}
		}
		b.Resources[keys[id]] = fr
	}
	if len(doc.SharedVariables) > 0 {
		b.SharedVariables = map[string]Var{}
		for k, v := range doc.SharedVariables {
			b.SharedVariables[k] = exportVar(v)
		}
	}
	b.Bindings = nonEmpty(doc.Bindings)
	for id, g := range doc.VolumeGroups {
		if b.VolumeGroups == nil {
			b.VolumeGroups = map[string]VolumeGroup{}
		}
		b.VolumeGroups[gkeys[id]] = VolumeGroup{Name: g.Name, MaxBytes: g.MaxBytes}
	}
	for name, f := range doc.SharedFiles {
		if b.SharedFiles == nil {
			b.SharedFiles = map[string]SharedFile{}
		}
		sf := SharedFile{Encoding: f.Encoding, Sealed: f.Sealed, Template: f.Template}
		if !f.Sealed {
			sf.Content = f.Content
		}
		b.SharedFiles[name] = sf
	}
	return b
}

func exportVar(v domain.Variable) Var {
	if vars.IsSealed(v) {
		return Var{Secret: true, Scope: v.Scope}
	}
	return Var{Value: v.Value, Scope: v.Scope}
}

func nonEmpty[V any](m map[string]V) map[string]V {
	if len(m) == 0 {
		return nil
	}
	return m
}

// specMap decodes a spec for the file; an empty spec is nil. An empty source or
// config and an empty list in config are left out: they say nothing, and against
// a file without them they would be a change. An empty object in config stays, as
// does what is deeper: access: {} is open to everyone, whatever the project's
// default, and analytics.presets: [] is none of the default ones.
func specMap(raw json.RawMessage) map[string]any {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if dec.Decode(&m) != nil {
		return nil
	}
	cfg, _ := m["config"].(map[string]any)
	maps.DeleteFunc(cfg, func(_ string, v any) bool { l, ok := v.([]any); return ok && len(l) == 0 })
	maps.DeleteFunc(m, func(_ string, v any) bool { o, ok := v.(map[string]any); return ok && len(o) == 0 })
	if len(m) == 0 {
		return nil
	}
	return m
}

// builder carries one Build.
type builder struct {
	live     *domain.Document
	liveKeys map[string]string // id → key
	o        Options
	problems []Problem
	secrets  []SecretChange
	warnings []string
}

func (b *builder) bad(path, msg, fix string) {
	b.problems = append(b.problems, Problem{Path: path, Message: msg, Fix: fix})
}

// Build turns the body of one environment into its document, against the live
// one (nil for a new environment): keys map to the live ids (a key whose kind
// changed is a new resource), secrets placeholders keep the stored values,
// fromEnv and generators seal new ones. Problems are located by JSON Pointer
// in the environment's merged body; the caller adds line numbers.
func Build(body *Body, live *domain.Document, o Options) (*domain.Document, []SecretChange, []string, []Problem) {
	if live == nil {
		live = domain.NewDocument()
	}
	b := &builder{live: live, liveKeys: keysOf(live), o: o}
	doc := domain.NewDocument()
	byKey := map[string]string{} // key → live id
	for id, k := range b.liveKeys {
		byKey[k] = id
	}
	ids := map[string]string{} // file key → id in doc
	for _, key := range sortedKeys(body.Resources) {
		r := body.Resources[key]
		path := pointer("resources", key)
		if !domain.IsDNSLabel(key) {
			b.bad(path, fmt.Sprintf("%q is not a valid resource key: keys are the private hostname (<key>.internal), 1-63 lowercase letters, digits or '-', not starting or ending with '-'.", key),
				"Rename it, e.g. "+domain.HostnameFor(nil, key, "")+".")
			continue
		}
		if r == nil {
			b.bad(path, "The resource is empty.", "Give it at least a kind, or remove the key.")
			continue
		}
		id := byKey[key]
		if lr := live.Resources[id]; id == "" || lr == nil || lr.Kind != r.Kind {
			id = domain.NewID(domain.PrefixResource)
		}
		ids[key] = id
	}
	gids := map[string]string{} // group key → id
	liveGroups := map[string]string{}
	for id, k := range groupKeys(live) {
		liveGroups[k] = id
	}
	for _, key := range sortedKeys(body.VolumeGroups) {
		g := body.VolumeGroups[key]
		id := liveGroups[key]
		if id == "" {
			id = domain.NewID(domain.PrefixVolumeGroup)
		}
		gids[key] = id
		name := g.Name
		if name == "" {
			name = key
		}
		if doc.VolumeGroups == nil {
			doc.VolumeGroups = map[string]domain.VolumeGroup{}
		}
		doc.VolumeGroups[id] = domain.VolumeGroup{Name: name, MaxBytes: g.MaxBytes}
	}
	for key, id := range ids {
		r := body.Resources[key]
		path := pointer("resources", key)
		lr := live.Resources[id]
		dr := &domain.Resource{Kind: r.Kind, Name: strings.TrimSpace(r.Name), Group: r.Group, Bindings: nonEmpty(r.Bindings), SharedVariables: r.SharedVariables}
		if dr.Name == "" {
			dr.Name = key
		}
		if r.Icon != nil {
			dr.Icon = *r.Icon
		}
		if r.VolumeGroup != "" {
			if gid, ok := gids[r.VolumeGroup]; ok {
				dr.VolumeGroup = gid
			} else {
				b.bad(path+"/volumeGroup", fmt.Sprintf("There is no volume group %q in this file.", r.VolumeGroup), "Add it under volumeGroups, or fix the key ("+strings.Join(sortedKeys(body.VolumeGroups), ", ")+").")
			}
		}
		for i, va := range r.Volumes {
			vid, ok := ids[va.Volume]
			if !ok || body.Resources[va.Volume].Kind != domain.KindVolume {
				b.bad(fmt.Sprintf("%s/volumes/%d/volume", path, i), fmt.Sprintf("%q is not a volume resource in this file.", va.Volume), "Use the key of a resource with kind: volume.")
				continue
			}
			dr.Volumes = append(dr.Volumes, domain.VolumeAttachment{Volume: vid, MountPath: va.MountPath, ReadOnly: va.ReadOnly})
		}
		if len(r.Spec) > 0 {
			raw, err := json.Marshal(r.Spec)
			if err != nil {
				b.bad(path+"/spec", err.Error(), "")
			}
			dr.Spec = raw
		}
		var liveVars map[string]domain.Variable
		if lr != nil {
			liveVars = lr.Variables
		}
		if len(r.Variables) > 0 {
			dr.Variables = map[string]domain.Variable{}
			for _, name := range sortedKeys(r.Variables) {
				if v, ok := b.variable(path+"/variables/"+escape(name), id, name, r.Variables[name], liveVars); ok {
					dr.Variables[name] = v
				}
			}
		}
		dr.Files = b.files(path, id, r.Files, lr)
		doc.Resources[id] = dr
	}
	keepDependsOn(live, doc)
	keepRotation(live, doc)
	keepSize(live, doc)
	if len(body.SharedVariables) > 0 {
		doc.SharedVariables = map[string]domain.Variable{}
		for _, name := range sortedKeys(body.SharedVariables) {
			if v, ok := b.variable("/sharedVariables/"+escape(name), vars.SharedOwner, name, body.SharedVariables[name], live.SharedVariables); ok {
				doc.SharedVariables[name] = v
			}
		}
	}
	doc.Bindings = nonEmpty(body.Bindings)
	keepPlan(live, doc)
	for _, name := range sortedKeys(body.SharedFiles) {
		f := body.SharedFiles[name]
		prev, had := live.SharedFiles[name]
		sf := domain.SharedFile{Encoding: f.Encoding, Sealed: f.Sealed, Template: f.Template, Content: f.Content}
		if f.Sealed {
			content, ok := b.sealed("/sharedFiles/"+escape(name), vars.SharedOwner, "file:"+name, f.Content, f.FromEnv, prev.Content, had && prev.Sealed)
			if !ok {
				continue
			}
			sf.Content = content
			if had && prev.Sealed && content == prev.Content {
				sf.Encoding = prev.Encoding
			}
		}
		if doc.SharedFiles == nil {
			doc.SharedFiles = map[string]domain.SharedFile{}
		}
		doc.SharedFiles[name] = sf
	}
	b.hostnames(doc, ids)
	if len(b.problems) == 0 {
		b.validate(doc, ids, gids)
	}
	return doc, b.secrets, b.warnings, b.problems
}

// keepDependsOn carries over which resources wait for which: the file form has no
// place for it, so it says nothing about it. What waits for a resource that is
// gone no longer does.
func keepDependsOn(live, doc *domain.Document) {
	for id, r := range doc.Resources {
		lr := live.Resources[id]
		if lr == nil {
			continue
		}
		r.DependsOn = nil
		for _, d := range lr.DependsOn {
			if doc.Resources[d.Service] != nil {
				r.DependsOn = append(r.DependsOn, d)
			}
		}
	}
}

// keepRotation never takes back "Rotate tokens" of a queue or key-value store:
// with a lower generation the tokens that were meant to die work again.
func keepRotation(live, doc *domain.Document) {
	for id, r := range doc.Resources {
		lr := live.Resources[id]
		if lr == nil || r.Kind != domain.KindQueue && r.Kind != domain.KindKV {
			continue
		}
		var was, now struct {
			Config struct{ TokenGeneration int64 }
		}
		if json.Unmarshal(lr.Spec, &was) != nil || json.Unmarshal(r.Spec, &now) != nil && len(r.Spec) > 0 || was.Config.TokenGeneration <= now.Config.TokenGeneration {
			continue
		}
		setConfig(r, "tokenGeneration", was.Config.TokenGeneration)
	}
}

// keepSize keeps the size of a volume that says none, or gives it its size group's
// when it leaves that. Volumes only grow: without a size the driver would pick one,
// however much is on it, and the same change again would be one to a smaller size.
func keepSize(live, doc *domain.Document) {
	size := func(r *domain.Resource) any {
		cfg, _ := specMap(r.Spec)["config"].(map[string]any)
		return cfg["sizeBytes"]
	}
	for id, r := range doc.Resources {
		lr := live.Resources[id]
		if lr == nil || r.Kind != domain.KindVolume || r.VolumeGroup != "" || size(r) != nil {
			continue
		}
		was := size(lr)
		if g, ok := live.VolumeGroups[lr.VolumeGroup]; ok {
			was = g.MaxBytes
		}
		if was != nil {
			setConfig(r, "sizeBytes", was)
		}
	}
}

func setConfig(r *domain.Resource, key string, v any) {
	spec := map[string]any{}
	_ = json.Unmarshal(r.Spec, &spec)
	cfg, _ := spec["config"].(map[string]any)
	if cfg == nil {
		cfg = map[string]any{}
	}
	cfg[key], spec["config"] = v, cfg
	r.Spec, _ = json.Marshal(spec)
}

func escape(s string) string { return strings.NewReplacer("~", "~0", "/", "~1").Replace(s) }

// variable converts one variable; ok false when it has a problem.
func (b *builder) variable(path, owner, name string, v Var, live map[string]domain.Variable) (domain.Variable, bool) {
	if err := vars.ValidateName(name); err != nil {
		b.bad(path, err.Error(), "")
		return domain.Variable{}, false
	}
	if !v.Secret {
		if v.FromEnv != "" {
			b.bad(path, "fromEnv is only for secrets.", "Add `secret: true`, or write the value.")
			return domain.Variable{}, false
		}
		for _, ref := range vars.Parse(v.Value) {
			if ref.Func != "" {
				b.bad(path, fmt.Sprintf("${{ %s }} generates a value, so a plain variable would change on every apply.", ref.Raw),
					"Make it a secret, generated once and then kept: `{ secret: true, value: \"${{ "+ref.Raw+" }}\" }`.")
				return domain.Variable{}, false
			}
		}
		return domain.Variable{Value: v.Value, Scope: v.Scope}, true
	}
	prev, had := live[name]
	had = had && vars.IsSealed(prev)
	if had && prev.SecretRef != "" && v.FromEnv == "" { // kept as stored
		prev.Scope = v.Scope
		return prev, true
	}
	val, ok := b.sealed(path, owner, name, v.Value, v.FromEnv, prev.Value, had)
	if !ok {
		return domain.Variable{}, false
	}
	out := domain.Variable{Value: val, Sealed: true, Scope: v.Scope}
	if had {
		out.Rotation = prev.Rotation // the file form has no place for it
	}
	return out, true
}

// sealed decides a secret's stored ciphertext: the live one when kept or
// unchanged, else a new one from fromEnv or a generator.
func (b *builder) sealed(path, owner, name, generator, fromEnv, liveSealed string, had bool) (string, bool) {
	if generator != "" {
		refs := vars.Parse(generator)
		fn := false
		for _, r := range refs {
			fn = fn || r.Func != ""
		}
		if !fn {
			b.bad(path, "A secret's value is never written in the file.", "Remove `value` and either keep the stored value (`secret: true`), read it from your environment (`fromEnv: NAME`), or generate it once (`value: \"${{ secret(32) }}\"`).")
			return "", false
		}
	}
	if fromEnv != "" {
		plain, ok := b.o.Env[fromEnv]
		switch {
		case ok && plain == "":
			b.bad(path, fmt.Sprintf("$%s is set but empty.", fromEnv), fmt.Sprintf("Export a value before running kild: export %s=…", fromEnv))
			return "", false
		case ok:
			if had && b.o.Secrets != nil {
				if cur, err := b.o.Secrets.Open(owner, name, liveSealed); err == nil && cur == plain {
					return liveSealed, true
				}
			}
			out, err := b.seal(owner, name, plain)
			if err != nil {
				b.bad(path, err.Error(), "")
				return "", false
			}
			b.secrets = append(b.secrets, SecretChange{Path: path, Why: "«new value from $" + fromEnv + "»"})
			return out, true
		case had:
			b.warnings = append(b.warnings, fmt.Sprintf("%s: $%s is not set here, so the stored secret is kept.", Dotted(path), fromEnv))
			return liveSealed, true
		case b.o.Lenient:
			return "", true
		}
		b.bad(path, fmt.Sprintf("This secret has no stored value and $%s is not set.", fromEnv), fmt.Sprintf("Export it before running kild: export %s=…", fromEnv))
		return "", false
	}
	if had {
		return liveSealed, true
	}
	if generator != "" {
		plain, err := vars.ExpandFunctions(generator)
		if err != nil {
			b.bad(path, err.Error(), "")
			return "", false
		}
		out, err := b.seal(owner, name, plain)
		if err != nil {
			b.bad(path, err.Error(), "")
			return "", false
		}
		b.secrets = append(b.secrets, SecretChange{Path: path, Why: "«generated»"})
		return out, true
	}
	if b.o.Lenient {
		return "", true
	}
	b.bad(path, "This secret has no stored value to keep.", "Read it from your environment with `fromEnv: NAME` (and export NAME=… before kild apply), generate it with `value: \"${{ secret(32) }}\"`, or set it in the dashboard first.")
	return "", false
}

func (b *builder) seal(owner, name, plain string) (string, error) {
	if b.o.Secrets == nil {
		return "«sealed»", nil
	}
	return b.o.Secrets.Seal(owner, name, plain)
}

// filePath is what a file is matched by: /etc//app.conf is stored as /etc/app.conf.
func filePath(p string) string { return path.Clean(strings.TrimSpace(p)) }

// files converts mounted files, matched to the live ones by path (keeping
// their ids, which sealed contents are bound to).
func (b *builder) files(path, resID string, in []FileMount, lr *domain.Resource) []domain.FileMount {
	liveByPath := map[string]domain.FileMount{}
	if lr != nil {
		for _, f := range lr.Files {
			liveByPath[filePath(f.Path)] = f
		}
	}
	var out []domain.FileMount
	seen := map[string]bool{}
	for i, f := range in {
		p := fmt.Sprintf("%s/files/%d", path, i)
		at := filePath(f.Path)
		if seen[at] {
			b.bad(p+"/path", fmt.Sprintf("%s is mounted twice.", at), "Keep one entry per path.")
			continue
		}
		seen[at] = true
		prev, had := liveByPath[at]
		id := prev.ID
		if !had {
			id = domain.NewID("file")
		}
		fm := domain.FileMount{ID: id, Path: f.Path, Content: f.Content, Encoding: f.Encoding, Sealed: f.Sealed, Variable: f.Variable, Shared: f.Shared, Template: f.Template, Mode: f.Mode,
			OnChange: prev.OnChange, ReloadSignal: prev.ReloadSignal, ReloadCommand: prev.ReloadCommand} // the last three have no place in the file form
		if f.Sealed {
			content, ok := b.sealed(p, resID, "file:"+id, f.Content, f.FromEnv, prev.Content, had && prev.Sealed)
			if !ok {
				continue
			}
			fm.Content = content
			if had && prev.Sealed && content == prev.Content {
				fm.Encoding = prev.Encoding
			}
		} else if f.FromEnv != "" {
			b.bad(p, "fromEnv is only for sealed files.", "Add `sealed: true`, or write the content.")
			continue
		}
		out = append(out, fm)
	}
	return out
}

// hostnames sets each resource's Hostname so its effective hostname is its
// key, leaving it automatic (empty: follows the name) where it already was or
// where the name derives the key anyway.
func (b *builder) hostnames(doc *domain.Document, ids map[string]string) {
	keyOf := map[string]string{}
	for k, id := range ids {
		keyOf[id] = k
		r := doc.Resources[id]
		if r == nil {
			continue
		}
		r.Hostname = k
		lr := b.live.Resources[id]
		if (lr != nil && lr.Hostname == "" && b.liveKeys[id] == k) || (lr == nil && domain.HostnameFor(nil, r.Name, "") == k) {
			r.Hostname = ""
		}
	}
	for range len(ids) + 1 { // each pass only turns automatic names explicit, so this ends
		changed := false
		for id, h := range domain.EffectiveHostnames(doc) {
			if r := doc.Resources[id]; r != nil && h != keyOf[id] && r.Hostname == "" {
				r.Hostname, changed = keyOf[id], true
			}
		}
		if !changed {
			return
		}
	}
}

// validate runs the document's own checks and the reference cycle check, and
// reports them with keys instead of ids.
func (b *builder) validate(doc *domain.Document, ids, gids map[string]string) {
	var pairs []string
	for k, id := range ids {
		pairs = append(pairs, id, k)
	}
	for k, id := range gids {
		pairs = append(pairs, id, k)
	}
	rep := strings.NewReplacer(pairs...)
	if err := doc.Validate(); err != nil {
		for _, line := range strings.Split(err.Error(), "\n") {
			path := ""
			if rest, ok := strings.CutPrefix(line, "resource "); ok {
				if id, _, ok := strings.Cut(rest, ":"); ok {
					for k, rid := range ids {
						if rid == id {
							path = pointer("resources", k)
						}
					}
				}
			}
			b.bad(path, upper(rep.Replace(line))+".", "")
		}
	}
	if cyc := vars.Cycle(doc); len(cyc) > 0 {
		b.bad("", "Variable references form a cycle: "+rep.Replace(strings.Join(cyc, " → "))+".", "Break the loop: one of these variables must not reference the next.")
	}
}

func upper(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func jsonValue(v any) any {
	raw, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(raw, &out)
	return out
}
