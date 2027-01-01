package domain

import (
	"encoding/json"
	"slices"
	"strings"
)

// A Postgres high-availability group (core/pgha, D360) is made of ordinary
// resources: the database a person made, more members like it, voters and
// proxies. HAPart says which part a resource has. The database's own hostname
// keeps meaning what everybody connects to, so no variable changes; only the
// name its container answers to moves to the proxies.

// Parts of a group.
const (
	HADatabase = "database" // the resource a person made; one of the members
	HAMember   = "member"   // another copy
	HAVoter    = "voter"    // etcd
	HAProxy    = "proxy"    // the database's address: goes to the primary
	HAReader   = "reader"   // <name>-ro: goes to the replicas
	HAVolume   = "volume"   // a volume made for a member or voter
)

// HAPart is a resource's part in a group.
type HAPart struct {
	Of     string          `json:"of"`   // the database's resource id
	Part   string          `json:"part"` // HA*
	Alias  string          `json:"alias,omitempty"`
	Before json.RawMessage `json:"before,omitempty"` // the database: what a way back puts in place again
}

// HABefore is what a group changes on the database's own resource.
type HABefore struct {
	Spec     json.RawMessage `json:"spec,omitempty"`
	Hostname string          `json:"hostname,omitempty"`
}

// HAFilePrefix starts the ids of the files a group mounts.
const HAFilePrefix = "file_ha_"

// NetworkName is what a resource's containers answer to on the private
// network: its hostname, except in a group, where the database's belongs to the proxies.
func NetworkName(doc *Document, id string) string {
	hosts := EffectiveHostnames(doc)
	if r := doc.Resources[id]; r != nil && r.HA != nil {
		switch {
		case r.HA.Part == HAProxy && hosts[r.HA.Of] != "":
			return hosts[r.HA.Of]
		case r.HA.Alias != "":
			return r.HA.Alias
		}
	}
	return hosts[id]
}

// HAParts are the resources of db's group, itself included; none when it is not in one.
func HAParts(doc *Document, db string) []string {
	if doc == nil || !doc.Resources[db].InHA(HADatabase) {
		return nil
	}
	var out []string
	for id, r := range doc.Resources {
		if r != nil && r.HA != nil && r.HA.Of == db {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// InHA reports whether a resource has one of these parts in a group; any part when none is given.
func (r *Resource) InHA(parts ...string) bool {
	return r != nil && r.HA != nil && (len(parts) == 0 || slices.Contains(parts, r.HA.Part))
}

// HAFront is the resource whose containers take a database's connections: the
// group's proxy, or the resource itself.
func HAFront(doc *Document, id string) string {
	if doc == nil || !doc.Resources[id].InHA(HADatabase) {
		return id
	}
	for _, p := range HAParts(doc, id) {
		if doc.Resources[p].HA.Part == HAProxy {
			return p
		}
	}
	return id
}

// HAConfig are the settings of a database (spec.config) that its group decides
// about. The image is one more. Everything else stays the person's to change.
var HAConfig = []string{"startCommand", "healthcheckCommand", "healthcheckTimeout", "restartPolicy", "sleepWhenIdle", "pauseWhenSleeping", "replicas", "placement"}

// WithoutHA is a document as people made it: each group is one database again,
// on its own volume. Copies and project files work with this one. A document without groups
// is returned as it is.
func WithoutHA(doc *Document) *Document {
	if !hasHA(doc) {
		return doc
	}
	doc = doc.Clone()
	data := map[string]bool{} // volumes a database has its data on, whoever made them
	for id, r := range doc.Resources {
		if r.InHA(HADatabase) {
			UnHA(doc, id)
			for _, v := range r.Volumes {
				data[v.Volume] = true
			}
		}
	}
	for id, r := range doc.Resources {
		switch {
		case r == nil || r.HA == nil:
		case data[id]:
			r.HA = nil
		default:
			delete(doc.Resources, id)
		}
	}
	return doc
}

// OnHA carries an edit of WithoutHA(doc) over to doc.
func OnHA(doc, edited *Document) (*Document, error) {
	if !hasHA(doc) {
		return edited, nil
	}
	return ApplyPatches(doc, PatchesBetween(WithoutHA(doc), edited))
}

// HARunning is a document as its containers run it: a database's public
// addresses go to its group's proxy, which knows the primary.
func HARunning(doc *Document) *Document {
	if !hasHA(doc) {
		return doc
	}
	doc = doc.Clone()
	for id, r := range doc.Resources {
		front := HAFront(doc, id)
		if front == id {
			continue
		}
		domains := r.config()["domains"]
		r.setConfig(map[string]any{"domains": nil})
		if domains != nil {
			doc.Resources[front].setConfig(map[string]any{"domains": domains})
		}
	}
	return doc
}

func hasHA(doc *Document) bool {
	if doc != nil {
		for _, r := range doc.Resources {
			if r.InHA() {
				return true
			}
		}
	}
	return false
}

func (r *Resource) config() map[string]any {
	var s struct {
		Config map[string]any `json:"config"`
	}
	_ = json.Unmarshal(r.Spec, &s)
	return s.Config
}

// setConfig changes settings of a resource; nil removes one.
func (r *Resource) setConfig(patch map[string]any) {
	var spec any
	_ = json.Unmarshal(r.Spec, &spec)
	r.Spec, _ = json.Marshal(MergePatch(spec, map[string]any{"config": patch}))
}

// UnHA gives a database's own resource back what its group changed on it.
// What a person changed meanwhile stays.
func UnHA(doc *Document, id string) {
	r := doc.Resources[id]
	var b HABefore
	if r.HA != nil && json.Unmarshal(r.HA.Before, &b) == nil {
		was := &Resource{Spec: b.Spec}
		old, back := was.config(), map[string]any{}
		for _, k := range HAConfig {
			back[k] = old[k]
		}
		r.setConfig(back)
		var src struct {
			Source struct {
				Image any `json:"image"`
			} `json:"source"`
		}
		_ = json.Unmarshal(b.Spec, &src)
		var spec any
		_ = json.Unmarshal(r.Spec, &spec)
		r.Spec, _ = json.Marshal(MergePatch(spec, map[string]any{"source": map[string]any{"image": src.Source.Image}}))
		name := r.Hostname
		if r.Hostname = b.Hostname; EffectiveHostnames(doc)[id] != name { // it was renamed meanwhile: everybody connects to the old address
			r.Hostname = name
		}
	}
	r.Files = slices.DeleteFunc(r.Files, func(f FileMount) bool { return strings.HasPrefix(f.ID, HAFilePrefix) })
	if len(r.Files) == 0 {
		r.Files = nil
	}
	r.HA = nil
}
