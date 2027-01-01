package pgha

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/domain"
)

// composer writes a group into an environment's document. It has no store, no
// clock and no network: what goes in decides what comes out.
type composer struct {
	g    *Group
	s    *Shape
	k    *keys
	t    Tuning
	now  time.Time
	life time.Duration // of certificates
	// seal turns a secret into what the document may hold.
	seal func(owner, name, text string) (string, error)
}

// ahead adds what can start while the database still serves as before: the
// shape's voters and, for a new group, the read-only address. The latter has
// nowhere to go yet, but its machines have the proxy's image then.
func (c *composer) ahead(doc *domain.Document) error {
	db := doc.Resources[c.g.ResourceID]
	if db == nil {
		return errGone
	}
	if doc.Resources[c.g.Reader] == nil {
		c.proxy(doc, db, c.g.Reader, domain.HAReader, db.Name+" read-only address", c.g.Name+"-ro")
	}
	for i, v := range c.s.Voters {
		if doc.Resources[v.ID] != nil {
			continue
		}
		vol := &domain.Resource{Kind: domain.KindVolume, Name: c.name(doc, fmt.Sprintf("%s voter %d data", db.Name, i+1)), Group: db.Group, Spec: spec(nil, obj{}),
			HA: &domain.HAPart{Of: c.g.ResourceID, Part: domain.HAVolume}}
		doc.Resources[v.Volume] = vol
		// No health check of the deployment's: a voter is healthy once the others are there, and they may be started after it.
		r := &domain.Resource{Kind: domain.KindService, Name: c.name(doc, fmt.Sprintf("%s voter %d", db.Name, i+1)), Hostname: v.Name, Group: db.Group, Icon: domain.Icon{Kind: "lucide", Value: "vote"},
			Variables: values(voterEnv(c.g, c.s, v, c.t)), Volumes: []domain.VolumeAttachment{{Volume: v.Volume, MountPath: voterDir}},
			Spec: spec(obj{"image": c.t.VoterImage}, obj{"memoryLimit": c.t.VoterMemory, "restartPolicy": "always", "placement": on(v.Node)}),
			HA:   &domain.HAPart{Of: c.g.ResourceID, Part: domain.HAVoter}}
		doc.Resources[v.ID] = r
		if err := c.identity(r, v, ""); err != nil {
			return err
		}
	}
	return nil
}

// compose makes the document say what the shape says. What only an older shape
// has stays until the new one works (prune).
func (c *composer) compose(doc *domain.Document) error {
	if err := c.ahead(doc); err != nil {
		return err
	}
	db := doc.Resources[c.g.ResourceID]
	hostname := domain.EffectiveHostnames(doc)[c.g.ResourceID]
	if db.HA == nil {
		before, _ := json.Marshal(domain.HABefore{Spec: db.Spec, Hostname: db.Hostname})
		db.HA = &domain.HAPart{Of: c.g.ResourceID, Part: domain.HADatabase, Before: before}
	}
	db.Hostname = hostname // named: it must not change with a rename, since the proxies answer to it
	if len(db.Volumes) == 0 {
		return fmt.Errorf("%s has no volume", db.Name)
	}
	mount := db.Volumes[0].MountPath
	for i, p := range c.s.Members {
		r, dir := db, dataDirOf(c.s, c.g.ResourceID, p.ID, mount)
		if p.ID != c.g.ResourceID {
			if r = doc.Resources[p.ID]; r == nil {
				r = c.member(doc, db, p, i, mount)
			}
			r.Variables["PGDATA"] = domain.Variable{Value: dir}
			if doc.Resources[p.Volume] == nil {
				doc.Resources[p.Volume] = c.volume(doc, db, i)
			}
		}
		r.Volumes[0].Volume = p.Volume
		r.HA.Alias = p.Name
		// The health check is Patroni's: a member that copies its data for an hour is not a failed start.
		patch(r, obj{"source": obj{"image": c.s.Image}, "config": obj{"startCommand": nil, "healthcheckCommand": "kild-ha-health", "healthcheckTimeout": secs(c.t.StartTimeout), "restartPolicy": "always",
			"sleepWhenIdle": nil, "pauseWhenSleeping": nil, "replicas": nil, "placement": on(p.Node)}})
		if err := c.identity(r, p, dir); err != nil {
			return err
		}
	}
	for _, x := range []struct {
		id, part, name string
		host           string
	}{{c.g.Proxy, domain.HAProxy, db.Name + " address", c.g.Name + "-address"}, {c.g.Reader, domain.HAReader, db.Name + " read-only address", c.g.Name + "-ro"}} {
		c.proxy(doc, db, x.id, x.part, x.name, x.host)
	}
	return nil
}

// prune takes out what the shape does not have, and says which volumes have no use any more.
func prune(doc *domain.Document, g *Group) waste {
	keep := map[string]bool{g.ResourceID: true, g.Proxy: true, g.Reader: true}
	for _, p := range slices.Concat(g.Members, g.Voters) {
		keep[p.ID], keep[p.Volume] = true, true
	}
	return drop(doc, g.ResourceID, func(id string) bool { return !keep[id] })
}

func drop(doc *domain.Document, db string, which func(id string) bool) waste {
	left, had := waste{}, map[string]string{}
	for id, r := range doc.Resources {
		if r.InHA(domain.HAMember, domain.HAVoter) && len(r.Volumes) > 0 {
			had[r.Volumes[0].Volume] = id
		}
	}
	for _, id := range slices.Sorted(maps.Keys(doc.Resources)) {
		if r := doc.Resources[id]; r != nil && r.HA != nil && r.HA.Of == db && r.HA.Part != domain.HADatabase && which(id) {
			if r.HA.Part == domain.HAVolume {
				left[id] = had[id]
			}
			delete(doc.Resources, id)
		}
	}
	return left
}

// dissolve makes the database one container again, on the volume of the
// member that has the data. Before a conversion got that far it only takes the voters away.
func dissolve(doc *domain.Document, g *Group, from Part, dataDir string) (waste, error) {
	left := waste{}
	db := doc.Resources[g.ResourceID]
	if db == nil {
		return nil, errGone
	}
	if db.HA != nil {
		domain.UnHA(doc, g.ResourceID)
		if old := db.Volumes[0].Volume; from.Volume != "" && old != from.Volume && doc.Resources[from.Volume] != nil {
			left = keepData(doc, old, from.Volume)
			db.Volumes[0].Volume = from.Volume
			if m := doc.Resources[from.ID]; m != nil { // what keeps that volume's data
				db.Bindings = maps.Clone(m.Bindings)
			}
			if dataDir != g.DataDir {
				if db.Variables == nil {
					db.Variables = map[string]domain.Variable{}
				}
				db.Variables["PGDATA"] = domain.Variable{Value: dataDir}
			}
		}
	}
	maps.Copy(left, drop(doc, g.ResourceID, func(string) bool { return true }))
	return left, nil
}

// keepData has volume now take the place of old, which the database had:
// the name people know goes with the data. It says what has no use any more.
func keepData(doc *domain.Document, old, now string) waste {
	was, data := doc.Resources[old], doc.Resources[now]
	if old == now || was == nil || data == nil {
		return waste{}
	}
	data.HA, data.Name = nil, was.Name
	delete(doc.Resources, old)
	return waste{old: ""}
}

func (c *composer) member(doc *domain.Document, db *domain.Resource, p Part, i int, mount string) *domain.Resource {
	vs := map[string]domain.Variable{}
	for _, k := range []string{"POSTGRES_USER", "POSTGRES_PASSWORD", "POSTGRES_DB"} {
		if _, ok := db.Variables[k]; ok {
			vs[k] = domain.Variable{Value: "${{ " + db.Name + "." + k + " }}"}
		}
	}
	r := &domain.Resource{Kind: db.Kind, Name: c.name(doc, fmt.Sprintf("%s %d", db.Name, i+1)), Hostname: p.Name, Group: db.Group, Icon: db.Icon, Bindings: db.Bindings, Variables: vs,
		SharedVariables: slices.Clone(db.SharedVariables), Volumes: []domain.VolumeAttachment{{Volume: p.Volume, MountPath: mount}}, Spec: limits(db.Spec), HA: &domain.HAPart{Of: c.g.ResourceID, Part: domain.HAMember}}
	doc.Resources[p.ID] = r
	return r
}

// volume is a copy of what the database's volume resource says, without its data.
func (c *composer) volume(doc *domain.Document, db *domain.Resource, i int) *domain.Resource {
	v := &domain.Resource{Kind: domain.KindVolume, Name: c.name(doc, fmt.Sprintf("%s %d data", db.Name, i+1)), Group: db.Group, Spec: spec(nil, obj{}), HA: &domain.HAPart{Of: c.g.ResourceID, Part: domain.HAVolume}}
	for _, m := range c.s.Members {
		if o := doc.Resources[m.Volume]; o != nil {
			v.Spec, v.Icon, v.Bindings = slices.Clone(o.Spec), o.Icon, o.Bindings
			break
		}
	}
	return v
}

func (c *composer) proxy(doc *domain.Document, db *domain.Resource, id, part, name, hostname string) {
	r := doc.Resources[id]
	if r == nil {
		if _, taken := hostnames(doc)[hostname]; taken {
			hostname += "-" + strings.ToLower(id[len(id)-4:])
		}
		r = &domain.Resource{Kind: domain.KindService, Name: c.name(doc, name), Hostname: hostname, Group: db.Group, Icon: domain.Icon{Kind: "lucide", Value: "waypoints"}, HA: &domain.HAPart{Of: c.g.ResourceID, Part: part}}
		doc.Resources[id] = r
	}
	r.Variables = values(map[string]string{"PORT": strconv.Itoa(proxyBeat)})
	r.Spec = spec(obj{"image": c.t.ProxyImage}, obj{"memoryLimit": c.t.ProxyMemory, "replicas": c.s.Proxies, "healthcheckPath": "/health", "restartPolicy": "always", "placement": obj{"spread": "spread"}})
	no := false
	// No live reload: a proxy with an old configuration must not go on where Kild can't reach it.
	r.Files = []domain.FileMount{
		{ID: domain.HAFilePrefix + "proxy", Path: proxyDir + "/haproxy.cfg", Content: proxy(c.s, c.t, part == domain.HAReader), Template: &no},
		{ID: domain.HAFilePrefix + "ca", Path: proxyDir + "/ca.crt", Content: string(c.k.CA), Template: &no},
	}
}

// identity gives a member (dataDir set) or a voter its certificate, and a member its configuration.
func (c *composer) identity(r *domain.Resource, p Part, dataDir string) error {
	cert, key, err := c.k.leaf(p.Name, c.now, c.life)
	if err != nil {
		return err
	}
	no := false
	add := func(id, name, text string, secret bool) error {
		f := domain.FileMount{ID: domain.HAFilePrefix + id, Path: confDir + "/" + name, Content: text, Template: &no}
		if dataDir != "" { // etcd reads its certificate again by itself; Patroni is told
			f.OnChange, f.ReloadSignal = "signal", "SIGHUP"
		} else {
			f.OnChange, f.ReloadSignal = "signal", "SIGURG" // ignored by default: the file is written, nothing else happens
		}
		if secret {
			if f.Content, err = c.seal(p.ID, "file:"+f.ID, text); err != nil {
				return err
			}
			f.Sealed = true
		}
		r.Files = append(r.Files, f)
		return nil
	}
	r.Files = slices.DeleteFunc(r.Files, func(f domain.FileMount) bool { return strings.HasPrefix(f.ID, domain.HAFilePrefix) })
	if err := add("ca", "ca.crt", string(c.k.CA), false); err != nil {
		return err
	}
	if err := add("cert", "tls.crt", string(cert), false); err != nil {
		return err
	}
	if err := add("key", "tls.key", string(key), true); err != nil {
		return err
	}
	if dataDir == "" {
		return nil
	}
	conf, err := patroni(c.g, c.s, p, c.k, c.t, dataDir)
	if err != nil {
		return err
	}
	return add("conf", "patroni.yml", string(conf), true)
}

// name is base, or base with a number when something else has that name.
func (c *composer) name(doc *domain.Document, base string) string {
	taken := map[string]bool{}
	for _, r := range doc.Resources {
		if r != nil {
			taken[strings.ToLower(r.Name)] = true
		}
	}
	n := base
	for i := 2; taken[strings.ToLower(n)]; i++ {
		n = fmt.Sprintf("%s (%d)", base, i)
	}
	return n
}

// hostnames are the names in use on the environment's network.
func hostnames(doc *domain.Document) map[string]string {
	out := map[string]string{}
	for id, h := range domain.EffectiveHostnames(doc) {
		out[h] = id
	}
	for id, r := range doc.Resources {
		if r != nil && r.HA != nil && r.HA.Alias != "" {
			out[r.HA.Alias] = id
		}
	}
	return out
}

func spec(source, config obj) json.RawMessage {
	m := obj{"config": config}
	if source != nil {
		m["source"] = source
	}
	b, _ := json.Marshal(m)
	return b
}

func patch(r *domain.Resource, p obj) {
	var cur, want any
	_ = json.Unmarshal(r.Spec, &cur)
	b, _ := json.Marshal(p) // through JSON, so that both sides are the same kinds of value
	_ = json.Unmarshal(b, &want)
	r.Spec, _ = json.Marshal(domain.MergePatch(cur, want))
}

var limitKeys = []string{"cpuLimit", "memoryLimit", "memorySwap", "ingressLimit", "egressLimit", "architecture", "runAsUser", "volumeOwner"}

// limits is what another member takes over from the database's settings.
func limits(raw json.RawMessage) json.RawMessage {
	var s struct {
		Config map[string]any `json:"config"`
	}
	_ = json.Unmarshal(raw, &s)
	c := obj{}
	for _, k := range limitKeys {
		if v, ok := s.Config[k]; ok {
			c[k] = v
		}
	}
	return spec(obj{}, c)
}

// on keeps a part on its machine; nothing is said while the server is the only one.
func on(node string) any {
	if node == "" {
		return nil
	}
	return obj{"nodes": []string{node}}
}

func values(m map[string]string) map[string]domain.Variable {
	out := map[string]domain.Variable{}
	for k, v := range m {
		out[k] = domain.Variable{Value: v}
	}
	return out
}

// parts makes the members and voters of a new shape. have are the members that
// go on, the seed first; the names of voters carry the shape's number, so that one of an older
// shape is never found under them.
func parts(doc *domain.Document, g *Group, s *Shape, l *Layout, have []Part) {
	taken := hostnames(doc)
	free := func(n string) string {
		for i := 2; ; i++ {
			if id, ok := taken[n]; !ok || id == g.ResourceID {
				return n
			}
			n = fmt.Sprintf("%s-%d", n, i)
		}
	}
	s.Members = nil
	for i, node := range l.Members {
		if i < len(have) {
			p := have[i]
			p.Node = node
			s.Members = append(s.Members, p)
			continue
		}
		n := 1
		for ; slices.ContainsFunc(append(slices.Clone(have), s.Members...), func(p Part) bool { return p.Name == fmt.Sprintf("%s-%d", g.Name, n) }); n++ {
		}
		p := Part{ID: newID(), Name: free(fmt.Sprintf("%s-%d", g.Name, n)), Volume: newID(), Node: node}
		s.Members = append(s.Members, p)
	}
	s.Voters = nil
	for i, node := range l.Voters {
		s.Voters = append(s.Voters, Part{ID: newID(), Name: free(fmt.Sprintf("%s-g%d-voter-%d", g.Name, s.Gen, i+1)), Volume: newID(), Node: node})
	}
	s.Level, s.Proxies = l.Level, l.Proxies
}

// shortName keeps names of parts inside a DNS label.
func shortName(hostname string) string {
	return strings.Trim(hostname[:min(len(hostname), 40)], "-")
}

// memoryLimit is what a database may use, 0 without a limit.
func memoryLimit(r *domain.Resource) int64 {
	var s struct {
		Config struct {
			MemoryLimit float64 `json:"memoryLimit"`
		} `json:"config"`
	}
	if r != nil {
		_ = json.Unmarshal(r.Spec, &s)
	}
	return int64(max(0, s.Config.MemoryLimit))
}
