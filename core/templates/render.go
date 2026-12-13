package templates

import (
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/dustin/go-humanize"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/vars"
)

// RenderInput is what a render needs besides the template.
type RenderInput struct {
	Values map[string]string `json:"values,omitempty" doc:"Input values by name; missing ones take their defaults."`
	// EnvFiles are file contents by name: ".env" feeds ${VAR} interpolation (as
	// Compose reads it), and each env_file a service names is read from here.
	EnvFiles map[string]string `json:"envFiles,omitempty"`
	// Taken is the resource names already in the environment (a new name never clashes).
	Taken []string `json:"-"`
	// Name renames the first service (quick add); "" keeps the template's.
	Name string `json:"name,omitempty" doc:"Name of the first service; empty keeps the template's."`
	// Skip leaves services out, by key.
	Skip []string `json:"skip,omitempty" doc:"Service keys to leave out."`
	// VolumeSize is the size of a volume whose template names none (bytes).
	VolumeSize int64 `json:"-"`
	// Options gives an input's options from its config entry (Input.Setting).
	Options func(Input) []string `json:"-"`
	// Adopt returns the bundled service for an image (Compose imports): an
	// imported database gets its generated password, exports and explorer.
	Adopt func(image string) (*Template, *Service) `json:"-"`
}

// Plan is what deploying a template stages, in order: services then volumes.
type Plan struct {
	TemplateID string     `json:"templateId"`
	Version    int        `json:"version"`
	Resources  []Resource `json:"resources"`
	Notes      []string   `json:"notes" doc:"What Kild inferred, and what was not carried over."`
}

// Resource is one resource of a plan.
type Resource struct {
	Key       string              `json:"key" doc:"The template's service key, or volume:<name>."`
	Name      string              `json:"name"`
	Kind      domain.ResourceKind `json:"kind"`
	Icon      domain.Icon         `json:"icon,omitzero"`
	Image     string              `json:"image,omitempty"`
	Config    map[string]any      `json:"config,omitempty"`
	Variables map[string]string   `json:"variables,omitempty" doc:"${{ secret(n) }} is generated when staged."`
	Mounts    []PlanMount         `json:"mounts,omitempty"`
	Files     []PlanFile          `json:"files,omitempty" doc:"Single files mounted into the service (from bind mounts whose content is known)."`
	DependsOn []string            `json:"dependsOn,omitempty" doc:"Keys of resources it depends on (layout)."`
	Meta      *Meta               `json:"meta,omitempty"`
}

// PlanFile is a file mount: Content at Path.
type PlanFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// PlanMount attaches a plan volume to a plan service.
type PlanMount struct {
	Volume   string `json:"volume" doc:"Key of the volume resource."`
	Path     string `json:"path"`
	ReadOnly bool   `json:"readOnly,omitempty"`
}

// Meta is what a resource keeps of its template, as spec.template: the
// explorer, pooler, extensions panel, connect action and backups read it.
type Meta struct {
	ID         string      `json:"id"`
	Version    int         `json:"version,omitempty"`
	Service    string      `json:"service,omitempty" doc:"The template's service key."`
	Engine     string      `json:"engine,omitempty"`
	Port       int         `json:"port,omitempty"`
	Pooler     string      `json:"pooler,omitempty"`
	PoolerOf   string      `json:"poolerOf,omitempty" doc:"Set on a pooler: the resource id of the database it pools."`
	Connect    []string    `json:"connect,omitempty"`
	Extensions []Extension `json:"extensions,omitempty"`
	Backup     *Backup     `json:"backup,omitempty"`
}

// Render expands the template with in and returns what to stage.
func Render(t *Template, in RenderInput) (*Plan, error) {
	values := maps.Clone(in.Values)
	if values == nil {
		values = map[string]string{}
	}
	for k, v := range t.Defaults(in.Options) {
		if _, ok := values[k]; !ok {
			values[k] = v
		}
	}
	for _, i := range t.Inputs {
		// Fixed options are a closed list; options from a config entry (versions) are suggestions.
		if len(i.Options) > 0 && i.Setting == "" && values[i.Name] != "" && !slices.Contains(i.Options, values[i.Name]) {
			return nil, fmt.Errorf("%s must be one of %s", firstOf(i.Title, i.Name), strings.Join(i.Options, ", "))
		}
	}
	env := map[string]string{}
	if src, ok := in.EnvFiles[".env"]; ok {
		vs, err := ParseDotenv(src, nil)
		if err != nil {
			return nil, fmt.Errorf(".env %w", err)
		}
		for _, v := range vs {
			env[v.Name] = v.Value
		}
	}
	svcs, vols, err := t.expand(values, env, true)
	if err != nil {
		return nil, err
	}
	svcs = slices.DeleteFunc(svcs, func(s Service) bool { return slices.Contains(in.Skip, s.Key) })
	if len(svcs) == 0 {
		return nil, fmt.Errorf("every service is left out: keep at least one")
	}
	p := &Plan{TemplateID: t.ID, Version: t.Version, Notes: []string{}}
	taken := slices.Clone(in.Taken)
	names := map[string]string{} // service key → resource name
	for i := range svcs {
		s := &svcs[i]
		if in.Adopt != nil && s.Ext.Engine == "" && s.Image != "" {
			if bt, bs := in.Adopt(s.Image); bs != nil {
				adopt(s, bt, bs, vols)
				p.Notes = append(p.Notes, fmt.Sprintf("%s runs %s: Kild adds its generated password, connection variables and explorer", s.Key, firstOf(bt.Title, bt.ID)))
			}
		}
		name := s.Name
		if i == 0 && strings.TrimSpace(in.Name) != "" {
			name = strings.TrimSpace(in.Name)
		}
		names[s.Key] = freeName(name, taken)
		taken = append(taken, names[s.Key])
	}
	volRes := map[string]int{} // volume key → index in p.Resources (volumes are appended after services)
	var volumes []Resource
	for _, s := range svcs {
		r := Resource{Key: s.Key, Name: names[s.Key], Kind: s.Kind, Icon: s.Icon, Image: s.Image, Config: map[string]any{}, Variables: map[string]string{}}
		if s.Build != "" && s.Image == "" {
			p.Notes = append(p.Notes, fmt.Sprintf("%s builds from %s: give it a repository after adding", r.Name, s.Build))
		}
		envs := map[string]string{}
		for _, f := range s.EnvFiles {
			src, ok := in.EnvFiles[f]
			if !ok {
				src, ok = in.EnvFiles[path.Base(f)]
			}
			if !ok {
				p.Notes = append(p.Notes, fmt.Sprintf("%s reads %s, which wasn't included: add its variables in the Variables tab", r.Name, f))
				continue
			}
			vs, err := ParseDotenv(src, nil)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", f, err)
			}
			for _, v := range vs {
				envs[v.Name] = v.Value
			}
		}
		for _, v := range s.Env {
			envs[v.Name] = v.Value
		}
		for k, v := range s.Ext.Exports {
			if _, set := envs[k]; !set {
				envs[k] = v
			}
		}
		for k, v := range envs {
			if strings.HasPrefix(strings.ToUpper(k), "KILD_") {
				p.Notes = append(p.Notes, fmt.Sprintf("%s: %s left out (KILD_ names are reserved for the variables Kild adds)", r.Name, k))
				continue
			}
			r.Variables[k] = rewrite(k, v, names)
		}
		if s.Kind == domain.KindService && len(s.Ports) > 0 {
			port := s.Ports[0].Container
			if _, set := r.Variables["PORT"]; !set {
				r.Variables["PORT"] = fmt.Sprint(port)
			}
			if s.Ports[0].Published > 0 {
				p.Notes = append(p.Notes, fmt.Sprintf("%s listens on %d: add a public domain in Settings › Networking to reach it", r.Name, port))
			}
		}
		if len(r.Variables) == 0 {
			r.Variables = nil
		}
		if s.Command != "" {
			r.Config["startCommand"] = s.Command
		}
		if s.Replicas > 1 {
			r.Config["replicas"] = s.Replicas
		}
		if s.CPUs > 0 {
			r.Config["cpuLimit"] = s.CPUs
		}
		if s.Memory > 0 {
			r.Config["memoryLimit"] = s.Memory
		}
		switch pol, n, _ := strings.Cut(s.Restart, ":"); pol {
		case "no":
			r.Config["restartPolicy"] = "never"
		case "always", "unless-stopped":
			r.Config["restartPolicy"] = "always"
		case "on-failure":
			r.Config["restartPolicy"] = "on-failure"
			if n != "" {
				var max int
				if _, err := fmt.Sscan(n, &max); err == nil && max > 0 {
					r.Config["restartMaxRetries"] = max
				}
			}
		}
		if len(r.Config) == 0 {
			r.Config = nil
		}
		for _, d := range s.DependsOn {
			if _, kept := names[d]; kept {
				r.DependsOn = append(r.DependsOn, d)
			}
		}
		for _, m := range s.Mounts {
			if m.Bind {
				if content, ok := bindContent(m, in.EnvFiles); ok {
					r.Files = append(r.Files, PlanFile{Path: m.Target, Content: rewrite("", content, names)}) // references and hosts, as in variables
					continue
				}
				p.Notes = append(p.Notes, fmt.Sprintf("%s: the host path %s isn't carried over (Kild has no host paths); mount a volume at %s, or import the file with it (envFiles[%q]) to mount it as a file", r.Name, m.Source, m.Target, path.Base(m.Source)))
				continue
			}
			key := "volume:" + m.Source
			if m.Source == "" {
				key = "volume:" + s.Key + path.Base(m.Target)
			}
			if i, ok := volRes[key]; ok {
				if volOwner(volumes[i]) != s.Key {
					p.Notes = append(p.Notes, fmt.Sprintf("%s: volume %s is already used by another service; a volume has one writer, so it isn't attached here", r.Name, m.Source))
					continue
				}
			} else {
				vname := freeName(slug(names[s.Key])+"-"+slug(firstOf(m.Source, path.Base(m.Target))), taken)
				taken = append(taken, vname)
				size := in.VolumeSize
				if ve, ok := vols[m.Source]; ok && ve.Size != "" {
					b, _ := humanize.ParseBytes(ve.Size) // checked by expand
					size = int64(b)
				}
				vr := Resource{Key: key, Name: vname, Kind: domain.KindVolume, Icon: domain.Icon{Kind: domain.IconLucide, Value: "hard-drive"}, DependsOn: []string{s.Key}}
				if size > 0 {
					vr.Config = map[string]any{"sizeBytes": size}
				}
				volRes[key] = len(volumes)
				volumes = append(volumes, vr)
			}
			r.Mounts = append(r.Mounts, PlanMount{Volume: key, Path: m.Target, ReadOnly: m.ReadOnly})
		}
		if s.Ext.Engine != "" || s.Ext.Pooler != "" || len(s.Ext.Connect) > 0 || s.Ext.Backup != nil || t.Version > 0 {
			r.Meta = &Meta{ID: t.ID, Version: t.Version, Service: s.Key, Engine: s.Ext.Engine, Port: s.Ext.Port, Pooler: s.Ext.Pooler,
				Connect: s.Ext.Connect, Extensions: s.Ext.Extensions, Backup: s.Ext.Backup}
			if s.Ext.adoptedFrom != "" {
				r.Meta.ID, r.Meta.Version = s.Ext.adoptedFrom, 0
			}
		}
		p.Notes = append(p.Notes, s.Notes...)
		p.Resources = append(p.Resources, r)
	}
	p.Resources = append(p.Resources, volumes...)
	return p, nil
}

// volOwner is the service a plan volume was made for.
func volOwner(v Resource) string {
	if len(v.DependsOn) > 0 {
		return v.DependsOn[0]
	}
	return ""
}

// adopt fills an imported service's gaps from the bundled service of the same
// engine: variables it doesn't set (a generated password), exports, explorer
// and backup metadata, its kind and icon, and a data volume when it has none.
func adopt(s *Service, bt *Template, bs *Service, vols map[string]VolumeExt) {
	have := map[string]bool{}
	for _, v := range s.Env {
		have[v.Name] = true
	}
	for _, v := range bs.Env {
		if !have[v.Name] {
			s.Env = append(s.Env, v)
		}
	}
	exports := s.Ext.Exports
	s.Ext = bs.Ext
	s.Ext.Exports = maps.Clone(bs.Ext.Exports)
	maps.Copy(s.Ext.Exports, exports)
	s.Ext.Name = ""
	s.Ext.adoptedFrom = bt.ID
	s.Kind = bs.Kind
	if s.Command == "" {
		s.Command = bs.Command // Redis takes its password on the command line
	} else if strings.Contains(bs.Command, "requirepass") && !strings.Contains(s.Command, "requirepass") {
		s.Notes = append(s.Notes, fmt.Sprintf(`%s: its REDIS_URL has a password; add --requirepass "$REDIS_PASSWORD" to its command, or clients will fail to log in`, s.Key))
	}
	if s.Icon.Kind == "" {
		s.Icon = bs.Icon
	}
	if len(s.Mounts) == 0 {
		for _, m := range bs.Mounts {
			if !m.Bind {
				src := s.Key + "-" + firstOf(m.Source, "data")
				s.Mounts = append(s.Mounts, Mount{Source: src, Target: m.Target})
				if _, ok := vols[src]; !ok {
					vols[src] = VolumeExt{Backup: true}
				}
			}
		}
	}
}

var hostish = regexp.MustCompile(`(?i)(HOST|ADDR|SERVER|URL|URI|DSN|ENDPOINT)`)

// rewrite turns a Compose value into a Kild one: ${{ key.VAR }} naming a
// template service points at its resource name, and another service's name
// used as a host (db, db:5432, user@db:5432, http://db/…) becomes
// ${{ Name.KILD_PRIVATE_DOMAIN }}, which also draws the wire (D42).
func rewrite(name, v string, names map[string]string) string {
	refs := vars.Parse(v)
	for i := len(refs) - 1; i >= 0; i-- {
		r := refs[i]
		for key, n := range names {
			if r.NS != "" && strings.EqualFold(r.NS, key) && n != key {
				v = v[:r.Start] + "${{ " + n + "." + r.Key + " }}" + v[r.End:]
				break
			}
		}
	}
	for key, n := range names {
		host := "${{ " + n + ".KILD_PRIVATE_DOMAIN }}"
		if v == key && hostish.MatchString(name) {
			return host
		}
		re := regexp.MustCompile(`(^|@|//)` + regexp.QuoteMeta(key) + `(:\d+|/|\?|$)`)
		v = re.ReplaceAllStringFunc(v, func(m string) string {
			sm := re.FindStringSubmatch(m)
			if sm[1] == "" && sm[2] == "" && !hostish.MatchString(name) { // a bare word: only in a host-like variable
				return m
			}
			if sm[1] == "" && sm[2] == "/" { // "db/…" at the start is a path, not a host
				return m
			}
			return sm[1] + host + sm[2]
		})
	}
	return v
}

// freeName is base, or base-2, base-3… when taken (case-insensitive).
func freeName(base string, taken []string) string {
	t := map[string]bool{}
	for _, n := range taken {
		t[strings.ToLower(n)] = true
	}
	if !t[strings.ToLower(base)] {
		return base
	}
	for i := 2; ; i++ {
		if n := fmt.Sprintf("%s-%d", base, i); !t[strings.ToLower(n)] {
			return n
		}
	}
}

var notSlug = regexp.MustCompile(`[^a-z0-9]+`)

func slug(s string) string {
	return strings.Trim(notSlug.ReplaceAllString(strings.ToLower(s), "-"), "-")
}

// bindContent is a bind mount's file content: inline (Coolify), or a file
// given with the import under the source's path or base name (Dokploy's
// ../files/<name> mounts arrive this way).
func bindContent(m Mount, files map[string]string) (string, bool) {
	if m.Content != nil {
		return *m.Content, true
	}
	src := strings.TrimPrefix(path.Clean(m.Source), "./")
	for _, k := range []string{m.Source, src, strings.TrimPrefix(src, "../files/"), path.Base(src)} {
		if k == ".env" {
			continue
		}
		if c, ok := files[k]; ok {
			return c, true
		}
	}
	return "", false
}
