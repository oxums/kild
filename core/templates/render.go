package templates

import (
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/hostmem"
	"github.com/oxums/kild/core/vars"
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
	// Options gives an input's options from its config entry (Input.Setting)
	// or its source (fetched with the values chosen so far); nil: none.
	Options func(Input, map[string]string) []string `json:"-"`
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
	Group     string              `json:"group,omitempty" doc:"Canvas group label (x-kild.group)."`
	Image     string              `json:"image,omitempty"`
	Git       *GitBuild           `json:"git,omitempty" doc:"Built from this git repository (a Compose git URL build context) instead of an image."`
	Config    map[string]any      `json:"config,omitempty"`
	Variables map[string]string   `json:"variables,omitempty" doc:"${{ secret(n) }} is generated when staged."`
	Mounts    []PlanMount         `json:"mounts,omitempty"`
	Files     []PlanFile          `json:"files,omitempty" doc:"Single files mounted into the service (from bind mounts whose content is known)."`
	DependsOn []string            `json:"dependsOn,omitempty" doc:"Keys of resources it depends on (layout)."`
	// Conditions is the start order staged as the resource's dependsOn (core/gates).
	Conditions map[string]string `json:"conditions,omitempty" doc:"Start order: dependency key → started, healthy or completed (Compose depends_on conditions)."`
	Domains    []PlanDomain      `json:"domains,omitempty" doc:"Public domains and TCP/UDP proxies it gets (x-kild.domains)."`
	Meta       *Meta             `json:"meta,omitempty"`
	// GPUNote: it is Compose that asks for a GPU, not a Kild template: what comes of that.
	GPUNote string `json:"-"`
}

// PlanDomain is one public address a plan service gets. Render fills kind
// and port; the server fills host (a generated <name>-<random>.<base>, or the
// proxy host), the public port once staged, and pending when it can't be served yet.
type PlanDomain struct {
	Kind       string `json:"kind" enum:"http,tcp,udp"`
	Port       int    `json:"port" doc:"The container port it forwards to."`
	Host       string `json:"host,omitempty"`
	PublicPort int    `json:"publicPort,omitempty" doc:"TCP/UDP: the public port, assigned when staged."`
	Pending    string `json:"pending,omitempty" doc:"Why it isn't served yet, and the setting that fixes it."`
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
	values := t.Resolve(in.Values, in.Options)
	gen, err := generate(t.Generate)
	if err != nil {
		return nil, err
	}
	maps.Copy(values, gen) // x-kild.generate (D81): never an input, so nothing to override
	lookup := func(n string) (string, bool) { v, ok := values[n]; return v, ok }
	for _, i := range t.Inputs {
		// Fixed options are a closed list; options from a config entry (versions) or a source are suggestions.
		if len(i.Options) > 0 && i.Setting == "" && len(i.Sources) == 0 && values[i.Name] != "" && !slices.Contains(i.Options, values[i.Name]) && Holds(i.When, lookup) {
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
		if in.Adopt != nil && s.Ext.Engine == "" && s.Kind != domain.KindDatabase && s.Image != "" { // a database it declares itself is kept as written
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
	bucketNames := map[string]string{} // bucket key → resource name (x-kild.buckets: references only, never hosts)
	var buckets []Resource
	for _, b := range t.Buckets {
		if !Holds(b.When, lookup) {
			continue
		}
		name := freeName(firstOf(b.Name, b.Key), taken)
		taken = append(taken, name)
		bucketNames[b.Key] = name
		br := Resource{Key: "bucket:" + b.Key, Name: name, Kind: domain.KindBucket, Icon: b.Icon, Config: map[string]any{}}
		if b.PublicRead {
			br.Config["publicRead"] = true
		}
		if b.MaxSize != "" {
			n, _ := hostmem.ParseSize(b.MaxSize) // checked by Load
			br.Config["maxBytes"] = int64(n)
		}
		if len(br.Config) == 0 {
			br.Config = nil
		}
		buckets = append(buckets, br)
	}
	volRes := map[string]int{} // volume key → index in p.Resources (volumes are appended after services)
	var volumes []Resource
	for _, s := range svcs {
		r := Resource{Key: s.Key, Name: names[s.Key], Kind: s.Kind, Icon: s.Icon, Group: s.Ext.Group, Image: s.Image, Config: maps.Clone(s.Ext.Config), Variables: map[string]string{}}
		if r.Config == nil {
			r.Config = map[string]any{} // x-kild.config first: the Compose fields below win
		}
		switch {
		case s.Git != nil:
			r.Git = s.Git
			if s.Git.Dir != "" {
				r.Config["rootDirectory"] = s.Git.Dir
			}
			if s.Git.Dockerfile != "" && s.Git.Dockerfile != "Dockerfile" {
				r.Config["builder"], r.Config["dockerfilePath"] = "dockerfile", s.Git.Dockerfile
			}
			p.Notes = append(p.Notes, fmt.Sprintf("%s builds from %s%s. A public repository clones without setup; a private one needs a source provider that can read it: connect GitHub (Settings › Components › g/github) and install the Kild GitHub App on that repository", r.Name, s.Git.Repo, gitWhere(s.Git)))
		case s.DockerfileInline != "":
			p.Notes = append(p.Notes, fmt.Sprintf("%s builds from its inline Dockerfile with no repository (an empty build context), so a COPY of local files finds none; give it a repository in its Source settings if the build needs files", r.Name))
		case s.Build != "" && s.Image == "":
			p.Notes = append(p.Notes, fmt.Sprintf("%s builds from %s: give it a repository after adding (or write build.context as a git URL: https://github.com/org/repo.git#branch:folder)", r.Name, s.Build))
		}
		if s.DockerfileInline != "" { // replaces the repository's Dockerfile (D72)
			r.Config["builder"], r.Config["dockerfileInline"] = "dockerfile", s.DockerfileInline
			delete(r.Config, "dockerfilePath")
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
			r.Variables[k] = rewrite(k, v, names, bucketNames)
		}
		for _, d := range s.Ext.Domains {
			r.Domains = append(r.Domains, PlanDomain{Kind: d.Kind, Port: d.Port, PublicPort: d.PublicPort})
		}
		if s.Kind == domain.KindService {
			// PORT is the first HTTP domain's port, else the first port; a domain on another port gets it as its targetPort when staged (D73).
			port := 0
			for _, d := range r.Domains {
				if d.Kind == "http" && port == 0 {
					port = d.Port
				}
			}
			if port == 0 && len(s.Ports) > 0 {
				port = s.Ports[0].Container
			}
			if _, set := r.Variables["PORT"]; !set && port > 0 {
				r.Variables["PORT"] = fmt.Sprint(port)
			}
			if len(s.Ports) > 0 && s.Ports[0].Published > 0 && len(r.Domains) == 0 {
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
		if s.GPU != nil {
			r.Config["gpu"], r.GPUNote = normJSON(s.GPU), s.GPUNote
		}
		if s.Healthcheck != "" {
			r.Config["healthcheckCommand"] = s.Healthcheck
		}
		if s.User != "" {
			r.Config["runAsUser"] = s.User
		}
		if s.Ext.Superuser != nil {
			r.Config["superuserSetup"] = s.Ext.Superuser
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
				if c := s.Conditions[d]; c != "" {
					if r.Conditions == nil {
						r.Conditions = map[string]string{}
					}
					r.Conditions[d] = c
				}
			}
		}
		for _, m := range s.Mounts {
			if m.Bind {
				if content, ok := bindContent(m, in.EnvFiles); ok {
					r.Files = append(r.Files, PlanFile{Path: m.Target, Content: rewrite("", content, names, bucketNames)}) // references and hosts, as in variables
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
					b, _ := hostmem.ParseSize(ve.Size) // checked by expand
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
	p.Resources = append(p.Resources, buckets...)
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
	own := s.Ext
	s.Ext = bs.Ext
	s.Ext.Exports = maps.Clone(bs.Ext.Exports)
	maps.Copy(s.Ext.Exports, own.Exports)
	s.Ext.Name = ""
	// What the service says of itself wins over the bundled template's (an exported template, D290).
	s.Ext.Group, s.Ext.Config = own.Group, own.Config
	if len(own.Domains) > 0 {
		s.Ext.Domains = own.Domains
	}
	if own.Superuser != nil {
		s.Ext.Superuser = own.Superuser
	}
	s.Ext.adoptedFrom = bt.ID
	s.Kind = bs.Kind
	if s.Healthcheck == "" {
		s.Healthcheck = bs.Healthcheck // so depends_on: service_healthy waits for it to take connections
	}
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
// template service or bucket points at its resource name, and another
// service's name used as a host (db, db:5432, user@db:5432, http://db/…)
// becomes ${{ Name.KILD_PRIVATE_DOMAIN }}, which also draws the wire (D42).
func rewrite(name, v string, names, buckets map[string]string) string {
	refs := vars.Parse(v)
	for i := len(refs) - 1; i >= 0; i-- {
		r := refs[i]
		for _, m := range []map[string]string{names, buckets} {
			if n, ok := lookupFold(m, r.NS); ok && r.NS != "" && n != r.NS {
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

// lookupFold finds key in m case-insensitively.
func lookupFold(m map[string]string, key string) (string, bool) {
	for k, v := range m {
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return "", false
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

// gitWhere is " (branch main, folder api)" for a note.
func gitWhere(g *GitBuild) string {
	var parts []string
	switch {
	case strings.HasPrefix(g.Ref, "refs/tags/"):
		parts = append(parts, "tag "+strings.TrimPrefix(g.Ref, "refs/tags/"))
	case g.Ref != "":
		parts = append(parts, "ref "+g.Ref)
	}
	if g.Dir != "" {
		parts = append(parts, "folder "+g.Dir)
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}
