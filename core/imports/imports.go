// Package imports turns another platform's project into a Kild template
// (Compose + x-kild, docs/templates.md) plus a report of what could not be
// carried over. Nothing here applies anything: the API renders the result as
// a preview and stages it as a draft changeset the user reviews (D-number in
// docs/29-p3-sources.md).
//
// Order of support, from the brief: Railway, Heroku, CapRover.
package imports

import (
	"bytes"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Unmapped is one thing the import could not carry over, why, and what to do.
type Unmapped struct {
	Item string `json:"item" doc:"What it is, as the other platform names it."`
	Why  string `json:"why" doc:"Why it was not carried over, and how to do it by hand."`
}

// Result is an import: a template to render and stage, and its report.
type Result struct {
	From     string                    `json:"from" enum:"railway,heroku,caprover"`
	Project  string                    `json:"project,omitempty" doc:"The project's name on the other platform, when it has one."`
	Source   string                    `json:"source" doc:"The Kild template (Compose + x-kild). Edit it before staging if you like."`
	EnvFiles map[string]string         `json:"envFiles,omitempty"`
	Config   map[string]map[string]any `json:"config,omitempty" doc:"Service settings Compose has no field for (health check path, pre-deploy command, cron schedule), by service key; merged into the plan."`
	Notes    []string                  `json:"notes" doc:"What was mapped with a caveat."`
	Unmapped []Unmapped                `json:"unmapped" doc:"What could not be mapped, why, and the fix."`
}

// app is the neutral model every importer fills.
type app struct {
	services []*service
	volumes  []string
	res      Result
}

type service struct {
	key, name  string
	image      string
	repo       string // https git URL with optional #ref:dir
	dockerfile string
	inline     string // a Dockerfile's text (CapRover dockerfileLines)
	command    string
	env        map[string]string
	port       int // public HTTP port (a domain); 0: private only
	replicas   int
	mounts     []string // "volume:/path"
	config     map[string]any
}

func (a *app) add(s *service) *service {
	if s.env == nil {
		s.env = map[string]string{}
	}
	s.key = a.uniqueKey(slug(s.key))
	a.services = append(a.services, s)
	return s
}

func (a *app) uniqueKey(k string) string {
	if k == "" {
		k = "app"
	}
	base, n := k, 2
	for a.has(k) {
		k = fmt.Sprintf("%s-%d", base, n)
		n++
	}
	return k
}

func (a *app) has(k string) bool {
	for _, s := range a.services {
		if s.key == k {
			return true
		}
	}
	return false
}

func (a *app) note(format string, args ...any) {
	a.res.Notes = append(a.res.Notes, fmt.Sprintf(format, args...))
}
func (a *app) skip(item, why string) { a.res.Unmapped = append(a.res.Unmapped, Unmapped{item, why}) }

var slugRe = regexp.MustCompile(`[^a-z0-9-]+`)

// slug is a Compose service key: lower-case letters, digits and dashes.
func slug(s string) string {
	return strings.Trim(slugRe.ReplaceAllString(strings.ToLower(strings.TrimSpace(s)), "-"), "-")
}

// databaseImage maps a platform's database image or add-on to the image Kild
// adopts as a bundled database (core/templates Catalog.Adopt), or "".
func databaseImage(s string) string {
	s = strings.ToLower(s)
	for _, db := range []struct{ match, image string }{
		{"postgis", "postgres:17"}, {"postgres", "postgres:17"}, {"timescale", "postgres:17"},
		{"mysql", "mysql:8.4"}, {"mariadb", "mysql:8.4"}, {"jawsdb", "mysql:8.4"}, {"cleardb", "mysql:8.4"},
		{"redis", "redis:7"}, {"valkey", "redis:7"}, {"keyvalue", "redis:7"},
		{"mongo", "mongo:7"},
	} {
		if strings.Contains(s, db.match) {
			return db.image
		}
	}
	return ""
}

// finish writes the template and returns the result.
func (a *app) finish() (*Result, error) {
	if len(a.services) == 0 {
		return nil, fmt.Errorf("nothing to import: no services, processes or apps were found")
	}
	root := &yaml.Node{Kind: yaml.MappingNode}
	svcs := &yaml.Node{Kind: yaml.MappingNode}
	put(root, "services", svcs)
	for _, s := range a.services {
		n := &yaml.Node{Kind: yaml.MappingNode}
		put(svcs, s.key, n)
		switch {
		case s.image != "":
			put(n, "image", str(s.image))
		case s.repo != "":
			b := &yaml.Node{Kind: yaml.MappingNode}
			put(b, "context", str(s.repo))
			if s.dockerfile != "" {
				put(b, "dockerfile", str(s.dockerfile))
			}
			put(n, "build", b)
		case s.inline != "":
			b := &yaml.Node{Kind: yaml.MappingNode}
			put(b, "dockerfile_inline", &yaml.Node{Kind: yaml.ScalarNode, Value: strings.ReplaceAll(s.inline, "$", "$$"), Style: yaml.LiteralStyle})
			put(n, "build", b)
		default:
			put(n, "build", str("."))
			a.skip(s.name+": source", "No repository or image was given, so it is added without a source. Fix: open the service and connect its repository (Settings › Source).")
		}
		if s.command != "" {
			put(n, "command", str(s.command))
		}
		if len(s.env) > 0 {
			env := &yaml.Node{Kind: yaml.MappingNode}
			keys := make([]string, 0, len(s.env))
			for k := range s.env {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				// $$ keeps a literal $ through Compose interpolation; ${{ }} is Kild's own and stays.
				put(env, k, str(escapeDollar(s.env[k])))
			}
			put(n, "environment", env)
		}
		if len(s.mounts) > 0 {
			v := &yaml.Node{Kind: yaml.SequenceNode}
			for _, m := range s.mounts {
				v.Content = append(v.Content, str(m))
			}
			put(n, "volumes", v)
		}
		if s.replicas > 1 {
			d := &yaml.Node{Kind: yaml.MappingNode}
			put(d, "replicas", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: fmt.Sprint(s.replicas)})
			put(n, "deploy", d)
		}
		ext := &yaml.Node{Kind: yaml.MappingNode}
		if s.name != "" && s.name != s.key {
			put(ext, "name", str(s.name))
		}
		if s.port > 0 {
			d := &yaml.Node{Kind: yaml.SequenceNode}
			d.Content = append(d.Content, &yaml.Node{Kind: yaml.MappingNode, Style: yaml.FlowStyle, Content: []*yaml.Node{
				str("port"), {Kind: yaml.ScalarNode, Tag: "!!int", Value: fmt.Sprint(s.port)}}})
			put(ext, "domains", d)
		}
		if len(ext.Content) > 0 {
			put(n, "x-kild", ext)
		}
		if len(s.config) > 0 {
			if a.res.Config == nil {
				a.res.Config = map[string]map[string]any{}
			}
			a.res.Config[s.key] = s.config
		}
	}
	if len(a.volumes) > 0 {
		v := &yaml.Node{Kind: yaml.MappingNode}
		for _, name := range a.volumes {
			put(v, name, &yaml.Node{Kind: yaml.MappingNode})
		}
		put(root, "volumes", v)
	}
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(root); err != nil {
		return nil, err
	}
	a.res.Source = out.String()
	if a.res.Notes == nil {
		a.res.Notes = []string{}
	}
	if a.res.Unmapped == nil {
		a.res.Unmapped = []Unmapped{}
	}
	return &a.res, nil
}

var kildRef = regexp.MustCompile(`\$\{\{[^}]*\}\}`)

// escapeDollar doubles every $ outside ${{ … }} references.
func escapeDollar(v string) string {
	var b strings.Builder
	last := 0
	for _, m := range kildRef.FindAllStringIndex(v, -1) {
		b.WriteString(strings.ReplaceAll(v[last:m[0]], "$", "$$"))
		b.WriteString(v[m[0]:m[1]])
		last = m[1]
	}
	b.WriteString(strings.ReplaceAll(v[last:], "$", "$$"))
	return b.String()
}

func put(m *yaml.Node, k string, v *yaml.Node) {
	m.Content = append(m.Content, str(k), v)
}

func str(s string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s} }

// gitURL makes a Compose git build context: https URL, #ref and :dir optional.
func gitURL(repo, ref, dir string) string {
	if repo == "" {
		return ""
	}
	if !strings.Contains(repo, "://") && !strings.HasPrefix(repo, "git@") {
		repo = "https://github.com/" + strings.TrimSuffix(repo, ".git")
	}
	if !strings.HasSuffix(repo, ".git") {
		repo += ".git"
	}
	dir = strings.Trim(dir, "/")
	if ref == "" && dir == "" {
		return repo
	}
	if dir != "" {
		return repo + "#" + ref + ":" + dir
	}
	return repo + "#" + ref
}
