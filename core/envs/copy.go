// Package envs holds the environment features on top of documents and
// changesets (docs/11-platform-core.md "Environments and staged changes"):
// duplicating an environment, syncing two environments, and protected
// environments whose changes need approval. The document transforms here are
// pure, so core/previews reuses them for PR environments.
//
// Designs followed (cited in the P2 report):
//   - Railway environments: a duplicate arrives as staged changes, and sync
//     shows new / edited / removed services and stages the chosen ones.
//   - Render preview environments and Heroku review apps: values that belong
//     to one environment (domains, secrets) are never copied blindly; the
//     copy says what it left out so nothing breaks silently.
//   - GitHub environments' required reviewers: a protected environment can
//     require a second person to approve a change before it is applied, and
//     the author cannot approve their own change.
package envs

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/lu2000luk/kild/core/build"
	"github.com/lu2000luk/kild/core/dns"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/vars"
	"github.com/oklog/ulid/v2"
)

// Note kinds: what a copy left out or changed, for the user to review.
const (
	NoteSealed       = "sealed_variable"   // a sealed value is bound to its environment and cannot be copied
	NoteSecret       = "secret_variable"   // fork previews: a plain variable whose name looks secret was dropped (D15)
	NoteReference    = "reference_dropped" // a variable referenced a value that was not copied, so it was dropped too
	NoteCustomDomain = "custom_domain"     // custom domains belong to one environment
	NoteTCPProxy     = "tcp_proxy"         // TCP proxy ports are unique per server
	NoteDomain       = "domain_renamed"    // a generated domain got a new host
	NoteEmpty        = "starts_empty"      // volumes and databases start without data (D16)
	NoteBranch       = "branch_kept"       // sync keeps the target's branch
)

// Note is one thing a copy or sync did not carry over as-is.
type Note struct {
	ResourceID string `json:"resourceId,omitempty"`
	Resource   string `json:"resource,omitempty" doc:"The resource's name; empty for shared variables."`
	Kind       string `json:"kind" enum:"sealed_variable,secret_variable,reference_dropped,custom_domain,tcp_proxy,domain_renamed,starts_empty,branch_kept,database_branched,branch_failed"`
	Key        string `json:"key,omitempty" doc:"The variable or domain concerned."`
	Detail     string `json:"detail" doc:"One sentence: what happened and what to do about it."`
}

// CopyOptions shape a copy of a document into another environment.
type CopyOptions struct {
	// DomainSuffix is appended to the first label of every generated domain
	// ("web-x7k2.kild.localhost" → "web-x7k2-staging.kild.localhost"), so
	// the copy never answers on the original's hosts. Required unless
	// KeepDomains.
	DomainSuffix string
	// DomainZone, when set, also moves generated domains under this zone
	// ("web-pr-12.preview.example.dev"): previews use a separate zone that
	// shares no cookies with production.
	DomainZone string
	// NotHost is the dashboard's name, which no generated domain may become: what
	// answers there is sent people's session cookies.
	NotHost string
	// Repo limits Branch and AutoDeploy to services following this
	// repository (any spelling, see build.SameRepo); "" = every repository service.
	Repo string
	// Branch makes those services follow this branch ("" = unchanged).
	Branch string
	// AutoDeploy forces their deploy-on-push on or off (nil = unchanged).
	AutoDeploy *bool
	// Fork drops plain variables whose names match SecretNames, and every
	// value that references them (D15: fork previews get no secrets).
	Fork        bool
	SecretNames *regexp.Regexp
	// BuildCache binds every resource's build cache to this component instance ("" = unchanged).
	BuildCache string
}

// Copy returns a copy of src for another environment, and what it left out.
// It keeps resource ids: call Rekey first when the copy is stored.
func Copy(src *domain.Document, o CopyOptions) (*domain.Document, []Note) {
	doc := domain.WithoutHA(src).Clone()
	var notes []Note
	ids := sortedIDs(doc)

	// 1. Values that cannot or must not travel.
	droppedShared := map[string]bool{}
	for _, k := range sortedKeys(doc.SharedVariables) {
		v := doc.SharedVariables[k]
		if kind, why := dropVar(k, v, o); kind != "" {
			delete(doc.SharedVariables, k)
			droppedShared[k] = true
			notes = append(notes, Note{Kind: kind, Key: k, Detail: "Shared variable " + k + " " + why})
		}
	}
	droppedVar := map[string]map[string]bool{} // resource id → keys
	for _, id := range ids {
		r := doc.Resources[id]
		if closeOutside(r) {
			for _, k := range outsideValues {
				mark(droppedVar, id, k) // what reads them goes with them, below
			}
			notes = append(notes, Note{ResourceID: id, Resource: r.Name, Kind: NoteTCPProxy, Key: r.Name,
				Detail: "The connection string of " + r.Name + " is not reachable from outside in the copy. Turn that on in its Settings, under Connection string, if you need it."})
		}
		for _, k := range sortedKeys(r.Variables) {
			if kind, why := dropVar(k, r.Variables[k], o); kind != "" {
				delete(r.Variables, k)
				mark(droppedVar, id, k)
				notes = append(notes, Note{ResourceID: id, Resource: r.Name, Kind: kind, Key: k, Detail: k + " " + why})
			}
		}
	}
	// 2. Values built from dropped ones would leak or break: drop them too, until nothing changes.
	for changed := true; changed; {
		changed = false
		byNS := nsIndex(doc)
		for _, id := range ids {
			r := doc.Resources[id]
			for _, k := range sortedKeys(r.Variables) {
				v := r.Variables[k]
				if vars.IsSealed(v) {
					continue
				}
				for _, ref := range vars.Parse(v.Value) {
					if ref.Key == "" {
						continue
					}
					hit := false
					switch ref.NS {
					case "shared":
						hit = droppedShared[ref.Key]
					case "":
						hit = droppedVar[id][ref.Key]
					default:
						hit = droppedVar[byNS[strings.ToLower(ref.NS)]][ref.Key]
					}
					if hit {
						delete(r.Variables, k)
						mark(droppedVar, id, k)
						notes = append(notes, Note{ResourceID: id, Resource: r.Name, Kind: NoteReference, Key: k,
							Detail: fmt.Sprintf("%s was not copied because it references ${{ %s }}, which was not copied. Set it in the new environment.", k, ref.Raw)})
						changed = true
						break
					}
				}
			}
		}
	}
	for _, id := range ids {
		r := doc.Resources[id]
		if len(droppedShared) > 0 && len(r.SharedVariables) > 0 {
			keep := r.SharedVariables[:0]
			for _, k := range r.SharedVariables {
				if !droppedShared[k] {
					keep = append(keep, k)
				}
			}
			r.SharedVariables = keep
		}
		if len(r.Variables) == 0 {
			r.Variables = nil
		}
		if len(r.SharedVariables) == 0 {
			r.SharedVariables = nil
		}
		if o.BuildCache != "" {
			if r.Bindings == nil {
				r.Bindings = map[string]string{}
			}
			r.Bindings["buildCache"] = o.BuildCache
		}
		switch r.Kind {
		case domain.KindVolume:
			notes = append(notes, Note{ResourceID: id, Resource: r.Name, Kind: NoteEmpty, Detail: r.Name + " starts empty: volume data is not copied."})
		case domain.KindDatabase:
			notes = append(notes, Note{ResourceID: id, Resource: r.Name, Kind: NoteEmpty, Detail: r.Name + " starts empty: database data is not copied (D16)."})
		case domain.KindVM:
			notes = append(notes, Note{ResourceID: id, Resource: r.Name, Kind: NoteEmpty, Detail: r.Name + " is made anew from its system: what is on the machine's disk is not copied (D368)."})
		}
		// 3. The spec: domains, branch, deploy-on-push.
		sp, ok := specMap(r)
		if !ok {
			continue
		}
		if src, _ := sp["source"].(map[string]any); src != nil && repoOf(src) != "" && (o.Repo == "" || build.SameRepo(repoOf(src), o.Repo)) {
			if o.Branch != "" {
				src["branch"] = o.Branch
			}
			if o.AutoDeploy != nil {
				cfgOf(sp)["autoDeploy"] = *o.AutoDeploy
			}
		}
		if cfg, _ := sp["config"].(map[string]any); cfg != nil {
			if list, _ := cfg["domains"].([]any); list != nil {
				var keep []any
				for _, x := range list {
					d, _ := x.(map[string]any)
					host, _ := d["host"].(string)
					switch d["kind"] {
					case "generated":
						nh := RenameHost(host, o.DomainSuffix, o.DomainZone)
						if o.NotHost != "" && dns.Canon(nh) == dns.Canon(o.NotHost) {
							nh = RenameHost(nh, "2", "")
						}
						d["host"] = nh
						keep = append(keep, d)
						if nh != host {
							notes = append(notes, Note{ResourceID: id, Resource: r.Name, Kind: NoteDomain, Key: nh, Detail: r.Name + " answers on " + nh + " (the original keeps " + host + ")."})
						}
					case "custom", "tunnel": // a tunnel's name leads to one service, too
						notes = append(notes, Note{ResourceID: id, Resource: r.Name, Kind: NoteCustomDomain, Key: host,
							Detail: "Custom domain " + host + " stays with the original environment. Add another one in " + r.Name + "'s Settings › Networking."})
					case "tcp", "udp": // a copied public port would clash with the original's, and the router serves only one of them
						what := map[any]string{"tcp": "TCP proxy", "udp": "UDP port"}[d["kind"]]
						notes = append(notes, Note{ResourceID: id, Resource: r.Name, Kind: NoteTCPProxy, Key: host,
							Detail: "The " + what + " was not copied (public ports are unique per server). Add one in " + r.Name + "'s Settings › Networking."})
					default:
						keep = append(keep, d)
					}
				}
				if len(keep) == 0 {
					delete(cfg, "domains")
				} else {
					cfg["domains"] = keep
				}
			}
		}
		r.Spec, _ = json.Marshal(sp)
	}
	return doc, notes
}

// Rekey returns a copy of doc whose resources have the ids idFor gives
// (called in id order, so new ids made with domain.NewID keep the old
// order and derived hostnames stay the same), with volume attachments
// following, and the old → new id map. Resource ids are unique across
// environments (routes like /v1/resources/{id}/logs name one), so every
// copy into another environment is rekeyed.
func Rekey(doc *domain.Document, idFor func(oldID string, r *domain.Resource) string) (*domain.Document, map[string]string) {
	out := domain.WithoutHA(doc).Clone() // the parts of a high-availability group belong to its own environment
	ids := sortedIDs(out)
	m := make(map[string]string, len(ids))
	for _, id := range ids {
		m[id] = idFor(id, out.Resources[id])
	}
	res := make(map[string]*domain.Resource, len(ids))
	for _, id := range ids {
		r := out.Resources[id]
		for i := range r.Volumes {
			if n, ok := m[r.Volumes[i].Volume]; ok {
				r.Volumes[i].Volume = n
			}
		}
		res[m[id]] = r
	}
	out.Resources = res
	return out, m
}

// FreshIDs is an idFor for Rekey that gives every resource a new id.
func FreshIDs(string, *domain.Resource) string { return domain.NewID(domain.PrefixResource) }

// StableID is a new resource id derived from an old one and a salt (the
// target environment): the same inputs give the same id, so a sync preview's
// ids still name the same new resources when a picked subset is applied.
func StableID(oldID, salt string) string {
	sum := sha256.Sum256([]byte(oldID + "\x00" + salt))
	var u ulid.ULID
	t, _ := domain.IDTime(oldID)
	_ = u.SetTime(ulid.Timestamp(t))
	copy(u[6:], sum[:10])
	return domain.PrefixResource + "_" + strings.ToLower(u.String())
}

// MatchByName is an idFor for Rekey that maps each resource to the target's
// resource with the same name (case-insensitive), or else to StableID(old,
// salt): how sync pairs up the resources of two environments.
func MatchByName(target *domain.Document, salt string) func(string, *domain.Resource) string {
	byName := map[string]string{}
	for id, r := range target.Resources {
		if r != nil {
			byName[strings.ToLower(strings.TrimSpace(r.Name))] = id
		}
	}
	return func(old string, r *domain.Resource) string {
		if id, ok := byName[strings.ToLower(strings.TrimSpace(r.Name))]; ok {
			return id
		}
		return StableID(old, salt)
	}
}

// dropVar says whether a variable stays behind, as a note kind and a reason.
func dropVar(key string, v domain.Variable, o CopyOptions) (string, string) {
	if vars.IsSealed(v) {
		return NoteSealed, "is sealed: sealed values are encrypted for their own environment and are never copied. Set it again in the new environment."
	}
	if o.Fork && o.SecretNames != nil && o.SecretNames.MatchString(key) {
		return NoteSecret, "looks like a secret, and previews of pull requests from forks get no secrets (D15). Values built from it are dropped too."
	}
	return "", ""
}

// RenameHost gives a generated domain a new first label (suffix appended)
// and optionally a new zone. Labels stay within 63 characters.
func RenameHost(host, suffix, zone string) string {
	label, rest, _ := strings.Cut(host, ".")
	if suffix != "" {
		suffix = domain.Slugify(suffix)
		max := 63 - len(suffix) - 1
		if len(label) > max {
			label = strings.TrimRight(label[:max], "-")
		}
		if label == "" {
			label = suffix
		} else {
			label += "-" + suffix
		}
	}
	if zone != "" {
		rest = strings.Trim(zone, ".")
	}
	if rest == "" {
		return label
	}
	return label + "." + rest
}

func repoOf(src map[string]any) string { s, _ := src["repo"].(string); return s }

func mark(m map[string]map[string]bool, id, key string) {
	if m[id] == nil {
		m[id] = map[string]bool{}
	}
	m[id][key] = true
}

// nsIndex maps a reference namespace (resource name or hostname, lowercased) to the resource id.
func nsIndex(doc *domain.Document) map[string]string {
	out := map[string]string{}
	for id, h := range domain.EffectiveHostnames(doc) {
		out[strings.ToLower(h)] = id
	}
	for id, r := range doc.Resources {
		out[strings.ToLower(r.Name)] = id
	}
	return out
}

// outsideValues are what a connection string offers while it is reachable from outside (vars.PlatformDefs).
var outsideValues = []string{"REDIS_PUBLIC_URL", "SQS_PUBLIC_QUEUE_URL"}

// closeOutside takes the outside address off a connection string, and reports
// whether it had one: a copy never opens itself to the internet (D317).
func closeOutside(r *domain.Resource) bool {
	sp, _ := specMap(r)
	cfg, _ := sp["config"].(map[string]any)
	cs, _ := cfg["compat"].(map[string]any)
	if cs["public"] != true {
		return false
	}
	delete(cs, "public")
	r.Spec, _ = json.Marshal(sp)
	return true
}

// readsOutside reports whether a variable reads an outside address.
func readsOutside(v domain.Variable) bool {
	return !vars.IsSealed(v) && slices.ContainsFunc(vars.Parse(v.Value), func(r vars.Ref) bool { return slices.Contains(outsideValues, r.Key) })
}

func specMap(r *domain.Resource) (map[string]any, bool) {
	if len(r.Spec) == 0 {
		return nil, false
	}
	var sp map[string]any
	if json.Unmarshal(r.Spec, &sp) != nil || sp == nil {
		return nil, false
	}
	return sp, true
}

func cfgOf(sp map[string]any) map[string]any {
	cfg, _ := sp["config"].(map[string]any)
	if cfg == nil {
		cfg = map[string]any{}
		sp["config"] = cfg
	}
	return cfg
}

func sortedIDs(doc *domain.Document) []string {
	ids := make([]string, 0, len(doc.Resources))
	for id, r := range doc.Resources {
		if r != nil {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
