// Package templates is Kild's template format and everything built on it
// (docs/templates.md, docs/08-data-and-storage.md "Template format", D23):
// a template is a standard Compose file with `x-kild` extension blocks, so any
// Compose file is already a template and the big existing catalogues import.
//
//   - Load parses and validates a template (format version, inputs, services).
//   - Render expands it with input values into a Plan: the resources, volumes,
//     variables and attachments to stage, plus notes on what was not carried over.
//   - ParseDotenv reads .env files the way Compose does; Interpolate is Compose's
//     ${VAR:-default} interpolation, which leaves Kild's ${{ … }} references alone.
//   - Catalog is the bundled gallery (the repo's templates/ directory).
//
// Designs used: the Compose specification (services, volumes, interpolation,
// extension fields), Railway templates (generated secrets with ${{ secret() }},
// reference variables ${{ Service.VAR }}, databases exporting DATABASE_URL),
// Render Blueprints (fromDatabase/fromService wiring, generateValue) and the
// Coolify/Dokploy template catalogues (metadata next to a Compose body).
package templates

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/dustin/go-humanize"
	"go.yaml.in/yaml/v3"

	"github.com/lu2000luk/kild/core/domain"
)

// FormatVersion is the x-kild format this binary reads and writes. A template
// without x-kild.version is plain Compose (an import).
const FormatVersion = 1

// Template is a loaded template: its metadata and source. Services are
// expanded per render, because input values change them.
type Template struct {
	ID          string        `json:"id"`
	Version     int           `json:"version" doc:"Format version (x-kild.version); 0 for plain Compose."`
	Title       string        `json:"title"`
	Description string        `json:"description,omitempty"`
	Category    string        `json:"category,omitempty" doc:"database, starter, tool, … (the gallery groups by it)."`
	Tags        []string      `json:"tags,omitempty"`
	Icon        domain.Icon   `json:"icon,omitzero"`
	Docs        string        `json:"docs,omitempty"`
	QuickAdd    bool          `json:"quickAdd,omitempty" doc:"Listed in the Add menu's Database entry."`
	Order       int           `json:"order,omitempty" doc:"Sort key in the gallery and quick add; lower first."`
	Inputs      []Input       `json:"inputs"`
	Services    []ServiceInfo `json:"services" doc:"Its services as written, with the template's defaults."`
	Source      string        `json:"source" doc:"The template file."`
}

// Input is a value the person deploying fills in; ${NAME} uses it.
type Input struct {
	Name        string   `json:"name" yaml:"name"`
	Title       string   `json:"title,omitempty" yaml:"title"`
	Description string   `json:"description,omitempty" yaml:"description"`
	Default     string   `json:"default,omitempty" yaml:"default"`
	Options     []string `json:"options,omitempty" yaml:"options" doc:"Allowed values, first is the default."`
	Setting     string   `json:"setting,omitempty" yaml:"setting" doc:"A config entry holding the options as \"a, b, c\" (first is the default); overrides options."`
	Required    bool     `json:"required,omitempty" yaml:"required"`
}

// ServiceInfo summarises one service for the gallery.
type ServiceInfo struct {
	Key   string              `json:"key"`
	Name  string              `json:"name"`
	Kind  domain.ResourceKind `json:"kind"`
	Icon  domain.Icon         `json:"icon,omitzero"`
	Image string              `json:"image,omitempty"`
}

// Service is one Compose service after interpolation.
type Service struct {
	Key       string
	Name      string
	Kind      domain.ResourceKind
	Icon      domain.Icon
	Image     string
	Build     string // build context, when it builds from source
	Env       []EnvVar
	EnvFiles  []string
	Ports     []Port
	Mounts    []Mount
	DependsOn []string
	Command   string // shell command line (startCommand)
	Restart   string
	Replicas  int
	CPUs      float64
	Memory    int64
	Hostname  string
	Ext       ServiceExt
	Notes     []string
}

// Port is one container port a service listens on.
type Port struct {
	Container int
	Published int
	Protocol  string
}

// Mount is one volume of a service: a named volume, an anonymous one (Source
// ""), or a bind mount of a host path (Bind). A bind becomes a file mount when
// its content is known: Coolify's inline content: key, or a file of that name
// given with the import; otherwise Kild does not carry it over.
type Mount struct {
	Source   string
	Target   string
	ReadOnly bool
	Bind     bool
	Content  *string
}

// ServiceExt is a service's x-kild block.
type ServiceExt struct {
	Name       string            `yaml:"name" json:"name,omitempty"`
	Kind       string            `yaml:"kind" json:"kind,omitempty" doc:"service (default) or database."`
	Icon       domain.Icon       `yaml:"icon" json:"icon,omitzero"`
	Exports    map[string]string `yaml:"exports" json:"exports,omitempty" doc:"Variables this service offers others: ${{ Name.KEY }}."`
	Connect    []string          `yaml:"connect" json:"connect,omitempty" doc:"Exports a service gets when it is connected to this one (the first is the main one)."`
	Engine     string            `yaml:"engine" json:"engine,omitempty" doc:"postgres, mysql, redis or mongo: turns on the explorer."`
	Port       int               `yaml:"port" json:"port,omitempty" doc:"The port its clients use on the private network."`
	Pooler     string            `yaml:"pooler" json:"pooler,omitempty" doc:"Template id of the connection pooler it offers (pgbouncer)."`
	Extensions []Extension       `yaml:"extensions" json:"extensions,omitempty" doc:"Postgres extensions that need another image."`
	Backup     *Backup           `yaml:"backup" json:"backup,omitempty"`
	Images     []string          `yaml:"images" json:"images,omitempty" doc:"Other image repositories that are the same engine (Compose imports adopt this template for them)."`
	Hidden     bool              `yaml:"hidden" json:"hidden,omitempty"`

	adoptedFrom string // set by adopt: the bundled template it took its metadata from
}

// Extension is a Postgres extension that the default image lacks.
type Extension struct {
	Name  string `yaml:"name" json:"name"`
	Title string `yaml:"title" json:"title,omitempty"`
	Image string `yaml:"image" json:"image" doc:"Image that has it; ${MAJOR} is the Postgres major version."`
}

// Backup is how the backup system dumps and restores this database (core/backup reads it).
type Backup struct {
	Dump    []string `yaml:"dump" json:"dump"`
	Restore []string `yaml:"restore" json:"restore"`
}

// VolumeExt is a top-level volume's x-kild block.
type VolumeExt struct {
	Size   string `yaml:"size"`
	Backup bool   `yaml:"backup"`
}

type fileExt struct {
	Version     int         `yaml:"version"`
	ID          string      `yaml:"id"`
	Title       string      `yaml:"title"`
	Description string      `yaml:"description"`
	Category    string      `yaml:"category"`
	Tags        []string    `yaml:"tags"`
	Icon        domain.Icon `yaml:"icon"`
	Docs        string      `yaml:"docs"`
	QuickAdd    bool        `yaml:"quickAdd"`
	Order       int         `yaml:"order"`
	Inputs      []Input     `yaml:"inputs"`
}

// MaxSize is the largest template source Load accepts.
const MaxSize = 1 << 20

// Load parses and checks a template. id names it when it has no x-kild.id
// (a pasted Compose file: "compose").
func Load(src []byte, id string) (*Template, error) {
	if len(src) > MaxSize {
		return nil, fmt.Errorf("the file is %s; templates are at most %s", humanize.IBytes(uint64(len(src))), humanize.IBytes(MaxSize))
	}
	root, err := parseRoot(src)
	if err != nil {
		return nil, err
	}
	var ext fileExt
	if n := field(root, "x-kild"); n != nil {
		if err := n.Decode(&ext); err != nil {
			return nil, fmt.Errorf("x-kild: %w", yamlErr(err))
		}
	}
	if ext.Version > FormatVersion {
		return nil, fmt.Errorf("x-kild.version %d is newer than this Kild understands (%d): update Kild, or write the template for version %d", ext.Version, FormatVersion, FormatVersion)
	}
	if ext.Version < 0 {
		return nil, fmt.Errorf("x-kild.version must be %d", FormatVersion)
	}
	t := &Template{ID: firstOf(ext.ID, id), Version: ext.Version, Title: ext.Title, Description: ext.Description, Category: ext.Category,
		Tags: ext.Tags, Icon: ext.Icon, Docs: ext.Docs, QuickAdd: ext.QuickAdd, Order: ext.Order, Inputs: ext.Inputs, Source: string(src)}
	if t.Inputs == nil {
		t.Inputs = []Input{}
	}
	if name := field(root, "name"); t.Title == "" && name != nil {
		t.Title = name.Value
	}
	seen := map[string]bool{}
	for _, in := range t.Inputs {
		if !validName(in.Name) {
			return nil, fmt.Errorf("x-kild.inputs: %q is not a valid input name (letters, digits and _)", in.Name)
		}
		if seen[in.Name] {
			return nil, fmt.Errorf("x-kild.inputs: %s is declared twice", in.Name)
		}
		seen[in.Name] = true
		if len(in.Options) > 0 && in.Default != "" && !slices.Contains(in.Options, in.Default) {
			return nil, fmt.Errorf("x-kild.inputs: %s defaults to %q, which is not one of its options %v", in.Name, in.Default, in.Options)
		}
	}
	svcs, _, err := t.expand(nil, nil, false) // validates every service with the defaults
	if err != nil {
		return nil, err
	}
	for _, s := range svcs {
		t.Services = append(t.Services, ServiceInfo{Key: s.Key, Name: s.Name, Kind: s.Kind, Icon: s.Icon, Image: s.Image})
	}
	if t.Title == "" {
		t.Title = t.Services[0].Name
	}
	return t, nil
}

// Defaults is every input's default value (an input's Setting is applied by the caller through options).
func (t *Template) Defaults(options func(Input) []string) map[string]string {
	out := map[string]string{}
	for _, in := range t.Inputs {
		opts := in.Options
		if options != nil {
			if o := options(in); len(o) > 0 { // a setting's list: its first entry is the default
				out[in.Name] = o[0]
				continue
			}
		}
		switch {
		case in.Default != "" && (len(opts) == 0 || slices.Contains(opts, in.Default)):
			out[in.Name] = in.Default
		case len(opts) > 0:
			out[in.Name] = opts[0]
		}
	}
	return out
}

func parseRoot(src []byte) (*yaml.Node, error) {
	var doc yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(src))
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("not valid YAML: %w", yamlErr(err))
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("a template is a YAML mapping with a services: section")
	}
	return doc.Content[0], nil
}

// field returns the value node of key in a mapping node, or nil.
func field(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// interpolateNode expands Compose variables in every scalar value below n
// (mapping keys stay as written, as Compose does).
func interpolateNode(n *yaml.Node, lookup func(string) (string, bool), path string) error {
	switch n.Kind {
	case yaml.ScalarNode:
		if n.Tag == "!!str" || n.Tag == "" || n.Style != 0 {
			v, err := Interpolate(n.Value, lookup)
			if err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			if v != n.Value && n.Style == 0 {
				n.Tag = "" // re-resolve: "${REPLICAS}" that became "2" is a number now
			}
			n.Value = v
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			if err := interpolateNode(n.Content[i+1], lookup, path+"."+n.Content[i].Value); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		for i, c := range n.Content {
			if err := interpolateNode(c, lookup, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case yaml.AliasNode:
		return fmt.Errorf("%s: YAML aliases (*name) are not supported in templates; write the value out", path)
	}
	return nil
}

// expand interpolates the services with values (input defaults filling the
// gaps, then envFiles' .env) and decodes them. strict refuses missing
// required inputs.
func (t *Template) expand(values, env map[string]string, strict bool) ([]Service, map[string]VolumeExt, error) {
	root, err := parseRoot([]byte(t.Source))
	if err != nil {
		return nil, nil, err
	}
	defs := t.Defaults(nil)
	required := map[string]bool{}
	for _, in := range t.Inputs {
		required[in.Name] = in.Required
	}
	lookup := func(name string) (string, bool) {
		if v, ok := values[name]; ok {
			return v, true
		}
		if v, ok := defs[name]; ok {
			return v, true
		}
		if v, ok := env[name]; ok {
			return v, true
		}
		if required[name] && !strict {
			return "placeholder", true // Load checks shape before anyone has typed the value
		}
		return "", false
	}
	if strict {
		for _, in := range t.Inputs {
			if v, _ := lookup(in.Name); in.Required && strings.TrimSpace(v) == "" {
				return nil, nil, fmt.Errorf("%s is required: fill it in", firstOf(in.Title, in.Name))
			}
		}
	}
	sn := field(root, "services")
	if sn == nil || sn.Kind != yaml.MappingNode || len(sn.Content) == 0 {
		return nil, nil, errors.New("no services: a template needs a services: section with at least one service")
	}
	if err := interpolateNode(sn, lookup, "services"); err != nil {
		return nil, nil, err
	}
	vols := map[string]VolumeExt{}
	if vn := field(root, "volumes"); vn != nil && vn.Kind == yaml.MappingNode {
		if err := interpolateNode(vn, lookup, "volumes"); err != nil {
			return nil, nil, err
		}
		for i := 0; i+1 < len(vn.Content); i += 2 {
			var v struct {
				Ext VolumeExt `yaml:"x-kild"`
			}
			if vn.Content[i+1].Kind == yaml.MappingNode {
				if err := vn.Content[i+1].Decode(&v); err != nil {
					return nil, nil, fmt.Errorf("volumes.%s: %w", vn.Content[i].Value, yamlErr(err))
				}
			}
			if v.Ext.Size != "" {
				if _, err := humanize.ParseBytes(v.Ext.Size); err != nil {
					return nil, nil, fmt.Errorf("volumes.%s.x-kild.size %q: write a size like 5GiB", vn.Content[i].Value, v.Ext.Size)
				}
			}
			vols[vn.Content[i].Value] = v.Ext
		}
	}
	var out []Service
	keys := map[string]bool{}
	for i := 0; i+1 < len(sn.Content); i += 2 {
		key := sn.Content[i].Value
		keys[key] = true
		s, err := decodeService(key, sn.Content[i+1])
		if err != nil {
			return nil, nil, err
		}
		out = append(out, s)
	}
	for _, s := range out {
		for _, d := range s.DependsOn {
			if !keys[d] {
				return nil, nil, fmt.Errorf("services.%s.depends_on: there is no service %q", s.Key, d)
			}
		}
	}
	return out, vols, nil
}

var knownServiceKeys = []string{"image", "build", "environment", "env_file", "ports", "expose", "volumes", "depends_on", "command", "entrypoint",
	"restart", "hostname", "deploy", "x-kild", "container_name", "healthcheck"}

func decodeService(key string, n *yaml.Node) (Service, error) {
	if !domain.IsDNSLabel(strings.ToLower(key)) && !validName(key) {
		return Service{}, fmt.Errorf("services.%s: use letters, digits, - and _ in service names", key)
	}
	if n.Kind != yaml.MappingNode {
		return Service{}, fmt.Errorf("services.%s: expected a mapping (image:, environment:, …)", key)
	}
	var raw struct {
		Image       string     `yaml:"image"`
		Build       buildSpec  `yaml:"build"`
		Environment envSpec    `yaml:"environment"`
		EnvFile     envFiles   `yaml:"env_file"`
		Ports       []portSpec `yaml:"ports"`
		Expose      []string   `yaml:"expose"`
		Volumes     []mountSpec
		DependsOn   dependsSpec `yaml:"depends_on"`
		Command     commandSpec `yaml:"command"`
		Entrypoint  commandSpec `yaml:"entrypoint"`
		Restart     string      `yaml:"restart"`
		Hostname    string      `yaml:"hostname"`
		Deploy      struct {
			Replicas  *int `yaml:"replicas"`
			Resources struct {
				Limits struct {
					CPUs   string `yaml:"cpus"`
					Memory string `yaml:"memory"`
				} `yaml:"limits"`
			} `yaml:"resources"`
		} `yaml:"deploy"`
		Ext ServiceExt `yaml:"x-kild"`
	}
	if err := n.Decode(&raw); err != nil {
		return Service{}, fmt.Errorf("services.%s: %w", key, yamlErr(err))
	}
	s := Service{Key: key, Name: firstOf(raw.Ext.Name, key), Image: strings.TrimSpace(raw.Image), Build: raw.Build.Context,
		Env: raw.Environment.vars, EnvFiles: raw.EnvFile, DependsOn: raw.DependsOn, Restart: raw.Restart, Hostname: raw.Hostname, Ext: raw.Ext, Icon: raw.Ext.Icon}
	switch raw.Ext.Kind {
	case "", "service":
		s.Kind = domain.KindService
	case "database":
		s.Kind = domain.KindDatabase
	default:
		return s, fmt.Errorf("services.%s.x-kild.kind %q: use service or database", key, raw.Ext.Kind)
	}
	if s.Image == "" && s.Build == "" {
		return s, fmt.Errorf("services.%s: give it an image or a build", key)
	}
	switch raw.Ext.Engine {
	case "", "postgres", "mysql", "redis", "mongo":
	default:
		return s, fmt.Errorf("services.%s.x-kild.engine %q: use postgres, mysql, redis or mongo", key, raw.Ext.Engine)
	}
	for _, p := range raw.Ports {
		s.Ports = append(s.Ports, p.Port)
	}
	for _, e := range raw.Expose {
		if c, err := strconv.Atoi(strings.Split(e, "/")[0]); err == nil {
			s.Ports = append(s.Ports, Port{Container: c, Protocol: "tcp"})
		}
	}
	for _, m := range raw.Volumes {
		s.Mounts = append(s.Mounts, m.Mount)
	}
	// command keeps the image's entrypoint in Compose; Kild's start command
	// replaces both, so an entrypoint override goes in front of it.
	s.Command = strings.TrimSpace(strings.Join(slices.DeleteFunc([]string{raw.Entrypoint.line, raw.Command.line}, func(x string) bool { return x == "" }), " "))
	if raw.Deploy.Replicas != nil {
		s.Replicas = *raw.Deploy.Replicas
	}
	if c := raw.Deploy.Resources.Limits.CPUs; c != "" {
		f, err := strconv.ParseFloat(c, 64)
		if err != nil || f <= 0 {
			return s, fmt.Errorf("services.%s.deploy.resources.limits.cpus %q: write a number like 0.5", key, c)
		}
		s.CPUs = f
	}
	if m := raw.Deploy.Resources.Limits.Memory; m != "" {
		b, err := parseComposeBytes(m)
		if err != nil {
			return s, fmt.Errorf("services.%s.deploy.resources.limits.memory %q: write a size like 512M or 1G", key, m)
		}
		s.Memory = b
	}
	var ignored []string
	for i := 0; i+1 < len(n.Content); i += 2 {
		if k := n.Content[i].Value; !slices.Contains(knownServiceKeys, k) && !strings.HasPrefix(k, "x-") {
			ignored = append(ignored, k)
		}
	}
	if len(ignored) > 0 {
		s.Notes = append(s.Notes, fmt.Sprintf("%s: not carried over: %s", key, strings.Join(ignored, ", ")))
	}
	if field(n, "healthcheck") != nil {
		s.Notes = append(s.Notes, fmt.Sprintf("%s: its healthcheck is not carried over; set a health check path in Settings for HTTP services", key))
	}
	return s, nil
}

// parseComposeBytes reads Compose byte values: 512m, 1g, 1.5GB, 2048 (bytes).
func parseComposeBytes(s string) (int64, error) {
	t := strings.ToLower(strings.TrimSpace(s))
	if n, err := strconv.ParseInt(t, 10, 64); err == nil {
		return n, nil
	}
	if strings.HasSuffix(t, "b") && !strings.HasSuffix(t, "ib") {
		t = strings.TrimSuffix(t, "b")
	}
	if last := t[len(t)-1]; last == 'k' || last == 'm' || last == 'g' || last == 't' {
		t += "ib" // Compose's units are binary
	}
	n, err := humanize.ParseBytes(t)
	return int64(n), err
}

type buildSpec struct{ Context string }

func (b *buildSpec) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		b.Context = n.Value
		return nil
	}
	var v struct {
		Context string `yaml:"context"`
	}
	if err := n.Decode(&v); err != nil {
		return err
	}
	b.Context = firstOf(v.Context, ".")
	return nil
}

type envSpec struct{ vars []EnvVar }

func (e *envSpec) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			v := n.Content[i+1]
			val := v.Value
			if v.Tag == "!!null" {
				val = ""
			}
			e.vars = append(e.vars, EnvVar{Name: n.Content[i].Value, Value: val})
		}
	case yaml.SequenceNode:
		for _, c := range n.Content {
			name, val, _ := strings.Cut(c.Value, "=")
			e.vars = append(e.vars, EnvVar{Name: strings.TrimSpace(name), Value: val})
		}
	default:
		return fmt.Errorf("line %d: environment is a mapping (KEY: value) or a list (- KEY=value)", n.Line)
	}
	for _, v := range e.vars {
		if !validName(v.Name) {
			return fmt.Errorf("line %d: %q is not a valid variable name", n.Line, v.Name)
		}
	}
	return nil
}

type envFiles []string

func (e *envFiles) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		*e = []string{n.Value}
		return nil
	}
	for _, c := range n.Content {
		if c.Kind == yaml.MappingNode {
			if p := field(c, "path"); p != nil {
				*e = append(*e, p.Value)
			}
			continue
		}
		*e = append(*e, c.Value)
	}
	return nil
}

type portSpec struct{ Port }

func (p *portSpec) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.MappingNode {
		var v struct {
			Target    int    `yaml:"target"`
			Published string `yaml:"published"`
			Protocol  string `yaml:"protocol"`
		}
		if err := n.Decode(&v); err != nil {
			return err
		}
		pub, _ := strconv.Atoi(strings.Split(v.Published, "-")[0])
		p.Port = Port{Container: v.Target, Published: pub, Protocol: firstOf(v.Protocol, "tcp")}
		return nil
	}
	// [[ip:]host:]container[/proto]; ranges keep their first port.
	spec, proto, _ := strings.Cut(n.Value, "/")
	parts := strings.Split(spec, ":")
	c, err := strconv.Atoi(strings.Split(parts[len(parts)-1], "-")[0])
	if err != nil {
		return fmt.Errorf("line %d: port %q: write it as 8080:80 or 80", n.Line, n.Value)
	}
	p.Port = Port{Container: c, Protocol: firstOf(proto, "tcp")}
	if len(parts) >= 2 {
		p.Published, _ = strconv.Atoi(strings.Split(parts[len(parts)-2], "-")[0])
	}
	return nil
}

type mountSpec struct{ Mount }

func (m *mountSpec) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.MappingNode {
		var v struct {
			Type     string `yaml:"type"`
			Source   string `yaml:"source"`
			Target   string `yaml:"target"`
			ReadOnly bool    `yaml:"read_only"`
			Content  *string `yaml:"content"` // Coolify: the file's text
		}
		if err := n.Decode(&v); err != nil {
			return err
		}
		m.Mount = Mount{Source: v.Source, Target: v.Target, ReadOnly: v.ReadOnly, Bind: v.Type == "bind", Content: v.Content}
	} else {
		parts := strings.Split(n.Value, ":")
		switch len(parts) {
		case 1:
			m.Mount = Mount{Target: parts[0]}
		default:
			m.Mount = Mount{Source: parts[0], Target: parts[1], ReadOnly: len(parts) > 2 && strings.Contains(parts[2], "ro")}
		}
		m.Bind = strings.ContainsAny(m.Source, "/.~$")
	}
	if !strings.HasPrefix(m.Target, "/") {
		return fmt.Errorf("line %d: volume %q: the container path must be absolute (start with /)", n.Line, n.Value)
	}
	return nil
}

type dependsSpec []string

func (d *dependsSpec) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.SequenceNode:
		for _, c := range n.Content {
			*d = append(*d, c.Value)
		}
	case yaml.MappingNode:
		for i := 0; i < len(n.Content); i += 2 {
			*d = append(*d, n.Content[i].Value)
		}
	default:
		return fmt.Errorf("line %d: depends_on is a list of service names", n.Line)
	}
	return nil
}

type commandSpec struct{ line string }

func (c *commandSpec) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		c.line = strings.TrimSpace(n.Value)
		return nil
	}
	var parts []string
	if err := n.Decode(&parts); err != nil {
		return err
	}
	for i, p := range parts {
		parts[i] = shellQuote(p)
	}
	c.line = strings.Join(parts, " ")
	return nil
}

// shellQuote quotes one argument for /bin/sh when it needs it.
func shellQuote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n\"'\\$`#&|;<>()*?[]{}~!") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// yamlErr strips yaml.v3's "yaml: " prefix.
func yamlErr(err error) error {
	return errors.New(strings.TrimPrefix(err.Error(), "yaml: "))
}

func firstOf(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
