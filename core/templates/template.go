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
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/dustin/go-humanize"
	"go.yaml.in/yaml/v3"

	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/gpu"
	"github.com/oxums/kild/core/hostmem"
	"github.com/oxums/kild/core/superuser"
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
	Buckets     []BucketSpec  `json:"buckets,omitempty" doc:"Kild buckets it creates (x-kild.buckets), in key order."`
	Source      string        `json:"source" doc:"The template file."`
	// Generate is x-kild.generate (D81): values made when rendering, used as ${NAME}.
	Generate []Generated `json:"-"`
}

// BucketSpec is a Kild bucket a template creates (top-level x-kild.buckets,
// D79): S3 storage served by Kild's gateway instead of a MinIO service. Its
// services reach it with ${{ key.ENDPOINT }}, ${{ key.BUCKET }},
// ${{ key.ACCESS_KEY_ID }}, ${{ key.SECRET_ACCESS_KEY }} and ${{ key.REGION }}
// (also the AWS_* and S3_BUCKET names), filled in when the bucket is created.
type BucketSpec struct {
	Key        string      `yaml:"-" json:"key"`
	Name       string      `yaml:"name" json:"name,omitempty" doc:"Display name; default the key."`
	Icon       domain.Icon `yaml:"icon" json:"icon,omitzero"`
	PublicRead bool        `yaml:"publicRead" json:"publicRead,omitempty" doc:"Anyone with an object's URL can download it."`
	MaxSize    string      `yaml:"maxSize" json:"maxSize,omitempty" doc:"Uploads past this are refused, like 5GiB. Empty: no limit of its own."`
	When       string      `yaml:"when" json:"when,omitempty" doc:"Create it only when this condition holds."`
}

// Input is a value the person deploying fills in; ${NAME} uses it. Its
// shape follows JSON Schema's form vocabulary (type, enum with labels,
// minimum/maximum, pattern) and react-jsonschema-form's ui hints (group,
// help, placeholder), so the picker can draw it without per-template code.
type Input struct {
	Name        string            `json:"name" yaml:"name"`
	Title       string            `json:"title,omitempty" yaml:"title"`
	Description string            `json:"description,omitempty" yaml:"description" doc:"Help text under the field."`
	Type        string            `json:"type,omitempty" yaml:"type" enum:"string,boolean,number,secret,enum," doc:"string (default), boolean (a switch: true/false), number, secret (masked), enum (options)."`
	Default     string            `json:"default,omitempty" yaml:"default" doc:"May use ${OTHER} inputs (a computed default). On an input with a source, latest is its first option."`
	Options     []string          `json:"options,omitempty" yaml:"-" doc:"Allowed values, first is the default."`
	Labels      map[string]string `json:"labels,omitempty" yaml:"-" doc:"Display label by option value (options written as {value, label})."`
	Setting     string            `json:"setting,omitempty" yaml:"setting" doc:"A config entry holding the options as \"a, b, c\" (first is the default); overrides options."`
	Required    bool              `json:"required,omitempty" yaml:"required" doc:"Must be filled in; a required boolean must be on (an EULA)."`
	Link        string            `json:"link,omitempty" yaml:"link" doc:"A page to read before answering (licence, docs)."`
	Group       string            `json:"group,omitempty" yaml:"group" doc:"Inputs with a group are shown together under it (Advanced…)."`
	Pattern     string            `json:"pattern,omitempty" yaml:"pattern" doc:"A regular expression the whole value must match."`
	Min         *float64          `json:"min,omitempty" yaml:"min"`
	Max         *float64          `json:"max,omitempty" yaml:"max"`
	Unit        string            `json:"unit,omitempty" yaml:"unit" doc:"Shown after a number (GiB, players)."`
	Placeholder string            `json:"placeholder,omitempty" yaml:"placeholder"`
	When        string            `json:"when,omitempty" yaml:"when" doc:"Show and use it only when this condition holds (docs/templates.md#conditions)."`
	Sources     []Source          `json:"sources,omitempty" yaml:"-" doc:"Where its options are fetched from; the first whose when holds is used."`
	Fallback    []string          `json:"fallback,omitempty" yaml:"-" doc:"Options used when the source can't be fetched."`
}

// UnmarshalYAML reads an input: options and fallback are plain strings or
// {value, label}; source is one source or a list of them.
func (in *Input) UnmarshalYAML(n *yaml.Node) error {
	type plain Input
	var raw struct {
		plain    `yaml:",inline"`
		Options  []optionSpec `yaml:"options"`
		Fallback []optionSpec `yaml:"fallback"`
		Source   sourceList   `yaml:"source"`
	}
	if err := n.Decode(&raw); err != nil {
		return err
	}
	*in = Input(raw.plain)
	in.Sources = raw.Source
	add := func(list []optionSpec, to *[]string) {
		for _, o := range list {
			*to = append(*to, o.Value)
			if o.Label != "" && o.Label != o.Value {
				if in.Labels == nil {
					in.Labels = map[string]string{}
				}
				in.Labels[o.Value] = o.Label
			}
		}
	}
	add(raw.Options, &in.Options)
	add(raw.Fallback, &in.Fallback)
	return nil
}

type optionSpec struct{ Value, Label string }

func (o *optionSpec) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		o.Value = n.Value
		return nil
	}
	var v struct {
		Value string `yaml:"value"`
		Label string `yaml:"label"`
	}
	if err := n.Decode(&v); err != nil {
		return err
	}
	o.Value, o.Label = v.Value, v.Label
	return nil
}

type sourceList []Source

func (s *sourceList) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.MappingNode {
		var one Source
		if err := n.Decode(&one); err != nil {
			return err
		}
		*s = []Source{one}
		return nil
	}
	var many []Source
	if err := n.Decode(&many); err != nil {
		return err
	}
	*s = many
	return nil
}

// Input types.
const (
	TypeString  = "string"
	TypeBoolean = "boolean"
	TypeNumber  = "number"
	TypeSecret  = "secret"
	TypeEnum    = "enum"
)

// ServiceInfo summarises one service for the gallery.
type ServiceInfo struct {
	Key     string              `json:"key"`
	Name    string              `json:"name"`
	Kind    domain.ResourceKind `json:"kind"`
	Icon    domain.Icon         `json:"icon,omitzero"`
	Image   string              `json:"image,omitempty"`
	When    string              `json:"when,omitempty" doc:"Included only when this condition holds."`
	Domains []DomainSpec        `json:"domains,omitempty" doc:"Public domains and TCP proxies it gets when added."`
}

// DomainSpec is one public address a template service gets when it is added
// (x-kild.domains): an HTTPS domain (kind http, generated from the service's
// name) or a TCP/UDP proxy (a public port on the router's host).
type DomainSpec struct {
	Kind string `yaml:"kind" json:"kind" enum:"http,tcp,udp"`
	Port int    `yaml:"port" json:"port" doc:"The container port it forwards to."`
	// PublicPort asks for this public port instead of one from the pool (D82): an
	// app that advertises its own port to clients (WebRTC's ICE candidates) needs
	// the public and container ports to be the same.
	PublicPort int    `yaml:"publicPort" json:"publicPort,omitempty" doc:"TCP/UDP only: this public port instead of a free one from the pool."`
	When       string `yaml:"when" json:"when,omitempty" doc:"Only when this condition holds."`
}

// Service is one Compose service after interpolation.
type Service struct {
	Key   string
	Name  string
	Kind  domain.ResourceKind
	Icon  domain.Icon
	Image string
	Build string // build context, when it builds from source
	// Git is where it builds from when build.context is a git URL
	// (Compose's https://host/org/repo.git#ref:subdir); nil for a local context.
	Git       *GitBuild
	Env       []EnvVar
	EnvFiles  []string
	Ports     []Port
	Mounts    []Mount
	DependsOn []string
	// Conditions is depends_on's condition by service key: started, healthy
	// or completed (Compose's service_started, service_healthy,
	// service_completed_successfully; the list form means started).
	Conditions map[string]string
	Command    string // shell command line (startCommand)
	// Healthcheck is the healthcheck test as a shell command ("" none).
	Healthcheck string
	User        string // Compose user: (config runAsUser)
	Restart     string
	Replicas    int
	CPUs        float64
	Memory      int64
	Hostname    string
	Ext         ServiceExt
	Notes       []string
	GPU         *gpu.Request // of each replica
	GPUNote     string       // it is Compose that asks for it: what comes of that

	// DockerfileInline is Compose's build.dockerfile_inline: the Dockerfile
	// built instead of the repository's, or with an empty context without one.
	DockerfileInline string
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
	Engine     string            `yaml:"engine" json:"engine,omitempty" doc:"postgres, mysql, redis, mongo, couchdb or qdrant: turns on the explorer."`
	Port       int               `yaml:"port" json:"port,omitempty" doc:"The port its clients use on the private network."`
	Pooler     string            `yaml:"pooler" json:"pooler,omitempty" doc:"Template id of the connection pooler it offers (pgbouncer)."`
	Extensions []Extension       `yaml:"extensions" json:"extensions,omitempty" doc:"Postgres extensions that need another image."`
	Backup     *Backup           `yaml:"backup" json:"backup,omitempty"`
	Images     []string          `yaml:"images" json:"images,omitempty" doc:"Other image repositories that are the same engine (Compose imports adopt this template for them)."`
	ImageNotes map[string]string `yaml:"imageNotes" json:"imageNotes,omitempty" doc:"What each image repository adds, by repository: shown when switching a database's image."`
	Hidden     bool              `yaml:"hidden" json:"hidden,omitempty"`
	Domains    []DomainSpec      `yaml:"domains" json:"domains,omitempty" doc:"Public domains and TCP proxies created with it."`
	When       string            `yaml:"when" json:"when,omitempty" doc:"Include the service only when this condition holds."`
	// Superuser is how to get into the app the first time (D77): stored as config.superuserSetup.
	Superuser *superuser.Setup `yaml:"superuser" json:"superuser,omitempty" doc:"How to get into the app the first time: a setup link or the admin login, from variables, logs or a command."`
	// Group is the canvas group the resource joins (D290).
	Group string `yaml:"group" json:"group,omitempty" doc:"Canvas group label of the resource it creates."`
	// GPU is what each replica gets for itself (gpu.go, D381).
	GPU *GPUExt `yaml:"gpu" json:"gpu,omitempty" doc:"GPUs of each replica. Only in a project that may use them."`
	// Config is service settings carried as they are (ConfigKeys, D290): what an export keeps that Compose has no field for.
	Config map[string]any `yaml:"config" json:"config,omitempty" doc:"Service settings set as written (healthcheckPath, autoDeploy, watchPaths…; the list is ConfigKeys)."`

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
	Version     int                   `yaml:"version"`
	ID          string                `yaml:"id"`
	Title       string                `yaml:"title"`
	Description string                `yaml:"description"`
	Category    string                `yaml:"category"`
	Tags        []string              `yaml:"tags"`
	Icon        domain.Icon           `yaml:"icon"`
	Docs        string                `yaml:"docs"`
	QuickAdd    bool                  `yaml:"quickAdd"`
	Order       int                   `yaml:"order"`
	Inputs      []Input               `yaml:"inputs"`
	Buckets     map[string]BucketSpec `yaml:"buckets"`
	Generate    []Generated           `yaml:"generate"`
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
	for i := range t.Inputs {
		if err := checkInput(&t.Inputs[i], seen); err != nil {
			return nil, fmt.Errorf("x-kild.inputs: %w", err)
		}
		seen[t.Inputs[i].Name] = true
	}
	if err := checkGenerate(ext.Generate, t.Inputs); err != nil {
		return nil, err
	}
	t.Generate = ext.Generate
	svcs, _, err := t.expand(nil, nil, false) // validates every service with the defaults
	if err != nil {
		return nil, err
	}
	keys := map[string]bool{}
	for _, s := range svcs {
		t.Services = append(t.Services, ServiceInfo{Key: s.Key, Name: s.Name, Kind: s.Kind, Icon: s.Icon, Image: s.Image, When: s.Ext.When, Domains: s.Ext.Domains})
		keys[s.Key] = true
	}
	for _, key := range slices.Sorted(maps.Keys(ext.Buckets)) {
		b := ext.Buckets[key]
		b.Key = key
		switch {
		case !domain.IsDNSLabel(strings.ToLower(key)) && !validName(key):
			return nil, fmt.Errorf("x-kild.buckets.%s: use letters, digits, - and _ in bucket keys", key)
		case keys[key]:
			return nil, fmt.Errorf("x-kild.buckets.%s: a service has the same key; give the bucket another one, as ${{ %s.ENDPOINT }} must name one thing", key, key)
		}
		if b.MaxSize != "" {
			if _, ok := hostmem.ParseSize(b.MaxSize); !ok {
				return nil, fmt.Errorf("x-kild.buckets.%s.maxSize %q: write a size like 5GiB", key, b.MaxSize)
			}
		}
		if err := CheckCondition(b.When); err != nil {
			return nil, fmt.Errorf("x-kild.buckets.%s.when: %w", key, err)
		}
		t.Buckets = append(t.Buckets, b)
	}
	if t.Title == "" {
		t.Title = t.Services[0].Name
	}
	return t, nil
}

// checkInput normalises one input (its type) and refuses what can't work,
// naming the field to fix. seen holds the inputs declared before it.
func checkInput(in *Input, seen map[string]bool) error {
	if !validName(in.Name) {
		return fmt.Errorf("%q is not a valid input name (letters, digits and _)", in.Name)
	}
	if seen[in.Name] {
		return fmt.Errorf("%s is declared twice", in.Name)
	}
	if in.Type == "" {
		in.Type = TypeString
		if len(in.Options) > 0 || len(in.Sources) > 0 || in.Setting != "" {
			in.Type = TypeEnum
		}
	}
	switch in.Type {
	case TypeString, TypeSecret, TypeEnum:
	case TypeBoolean:
		if in.Default == "" {
			in.Default = "false"
		}
		if in.Default != "true" && in.Default != "false" {
			return fmt.Errorf("%s is a boolean: its default is true or false, not %q", in.Name, in.Default)
		}
	case TypeNumber:
		if in.Min != nil && in.Max != nil && *in.Min > *in.Max {
			return fmt.Errorf("%s: min %v is above max %v", in.Name, *in.Min, *in.Max)
		}
		if in.Default != "" && !strings.Contains(in.Default, "${") {
			if err := checkValue(*in, in.Default); err != nil {
				return fmt.Errorf("%s's default: %w", in.Name, err)
			}
		}
	default:
		return fmt.Errorf("%s: type %q is not one of string, boolean, number, secret, enum", in.Name, in.Type)
	}
	if in.Pattern != "" {
		if _, err := regexp.Compile(in.Pattern); err != nil {
			return fmt.Errorf("%s: pattern is not a valid regular expression: %w", in.Name, err)
		}
	}
	if in.Link != "" && !strings.HasPrefix(in.Link, "https://") && !strings.HasPrefix(in.Link, "http://") {
		return fmt.Errorf("%s: link %q must be an http(s) address", in.Name, in.Link)
	}
	if err := CheckCondition(in.When); err != nil {
		return fmt.Errorf("%s: when: %w", in.Name, err)
	}
	if len(in.Options) > 0 && in.Default != "" && !strings.Contains(in.Default, "${") && !slices.Contains(in.Options, in.Default) {
		return fmt.Errorf("%s defaults to %q, which is not one of its options %v", in.Name, in.Default, in.Options)
	}
	for j, s := range in.Sources {
		if err := s.check(); err != nil {
			return fmt.Errorf("%s: source[%d]: %w", in.Name, j, err)
		}
		for _, d := range s.Depends {
			if !seen[d] {
				return fmt.Errorf("%s: source depends on %s, which isn't an input declared before it", in.Name, d)
			}
		}
	}
	return nil
}

// checkValue says why v isn't a valid value of in ("" values are checked by required).
func checkValue(in Input, v string) error {
	switch in.Type {
	case TypeBoolean:
		if v != "true" && v != "false" {
			return fmt.Errorf("is on or off (true or false), not %q", v)
		}
	case TypeNumber:
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return fmt.Errorf("must be a number, not %q", v)
		}
		if in.Min != nil && f < *in.Min {
			return fmt.Errorf("must be at least %v%s", *in.Min, unitSuffix(in.Unit))
		}
		if in.Max != nil && f > *in.Max {
			return fmt.Errorf("must be at most %v%s", *in.Max, unitSuffix(in.Unit))
		}
	}
	if in.Pattern != "" {
		if re, err := regexp.Compile(`^(?:` + in.Pattern + `)$`); err == nil && !re.MatchString(v) {
			return fmt.Errorf("must match %s", in.Pattern)
		}
	}
	return nil
}

func unitSuffix(u string) string {
	if u == "" {
		return ""
	}
	return " " + u
}

// Defaults is every input's default value (an input's Setting is applied by the caller through options).
func (t *Template) Defaults(options func(Input, map[string]string) []string) map[string]string {
	return t.Resolve(nil, options)
}

// Resolve is values with every missing input filled with its default, in
// declaration order: a default may use earlier inputs (${OTHER}), "latest"
// (or no default) on an input with options is its first option, and
// options(in, values so far) gives options from a setting or a source.
func (t *Template) Resolve(values map[string]string, options func(Input, map[string]string) []string) map[string]string {
	out := maps.Clone(values)
	if out == nil {
		out = map[string]string{}
	}
	for _, in := range t.Inputs {
		if _, ok := out[in.Name]; ok {
			continue
		}
		opts := in.Options
		fromHook := false
		if options != nil {
			if o := options(in, out); len(o) > 0 {
				opts, fromHook = o, true
			}
		}
		def := in.Default
		if strings.Contains(def, "${") {
			def, _ = Interpolate(def, func(n string) (string, bool) { v, ok := out[n]; return v, ok })
		}
		switch {
		case fromHook && in.Setting != "" && len(in.Sources) == 0: // a setting's list: its first entry is the default
			out[in.Name] = opts[0]
		case def != "" && !strings.EqualFold(def, "latest") && (len(opts) == 0 || slices.Contains(opts, def) || fromHook):
			out[in.Name] = def
		case len(opts) > 0:
			out[in.Name] = opts[0]
		case def != "":
			out[in.Name] = def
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
			if n.Content[i].Value == "when" && strings.Contains(path, "x-kild") {
				continue // a condition is evaluated on its own, with the raw ${NAME}s (Holds)
			}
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
	for _, g := range t.Generate {
		required[g.Name] = true // Render passes the generated value; Load checks shape with a placeholder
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
			if !Holds(in.When, lookup) {
				continue // hidden: its default still feeds ${NAME}, but nobody is asked for it
			}
			v, _ := lookup(in.Name)
			label := firstOf(in.Title, in.Name)
			switch {
			case in.Required && in.Type == TypeBoolean && v != "true":
				return nil, nil, fmt.Errorf("%s must be turned on to continue", label)
			case in.Required && strings.TrimSpace(v) == "":
				return nil, nil, fmt.Errorf("%s is required: fill it in", label)
			case v != "":
				if err := checkValue(in, v); err != nil {
					return nil, nil, fmt.Errorf("%s %w", label, err)
				}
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
				if _, ok := hostmem.ParseSize(v.Ext.Size); !ok {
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
		if err := CheckCondition(s.Ext.When); err != nil {
			return nil, nil, fmt.Errorf("services.%s.x-kild.when: %w", key, err)
		}
		for j, d := range s.Ext.Domains {
			if err := CheckCondition(d.When); err != nil {
				return nil, nil, fmt.Errorf("services.%s.x-kild.domains[%d].when: %w", key, j, err)
			}
		}
		if su := s.Ext.Superuser; su != nil {
			if err := CheckCondition(su.When); err != nil {
				return nil, nil, fmt.Errorf("services.%s.x-kild.superuser.when: %w", key, err)
			}
		}
		if g := s.Ext.GPU; g != nil {
			if err := CheckCondition(g.When); err != nil {
				return nil, nil, fmt.Errorf("services.%s.x-kild.gpu.when: %w", key, err)
			}
		}
		if strict {
			if !Holds(s.Ext.When, lookup) {
				continue
			}
			if g := s.Ext.GPU; g != nil && Holds(g.When, lookup) {
				if s.GPU, err = g.request(key); err != nil {
					return nil, nil, err
				}
			}
			s.Ext.Domains = slices.DeleteFunc(slices.Clone(s.Ext.Domains), func(d DomainSpec) bool { return !Holds(d.When, lookup) })
			if s.Ext.Superuser != nil && !Holds(s.Ext.Superuser.When, lookup) {
				s.Ext.Superuser = nil
			}
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil, nil, errors.New("every service's x-kild.when is false with these values: change an input so at least one service is included")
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
	"restart", "hostname", "user", "deploy", "x-kild", "container_name", "healthcheck", "gpus"}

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
		DependsOn   dependsSpec    `yaml:"depends_on"`
		Command     commandSpec    `yaml:"command"`
		Entrypoint  commandSpec    `yaml:"entrypoint"`
		Restart     string         `yaml:"restart"`
		Hostname    string         `yaml:"hostname"`
		User        string         `yaml:"user"`
		Healthcheck healthSpec     `yaml:"healthcheck"`
		GPUs        composeDevices `yaml:"gpus"`
		Runtime     string         `yaml:"runtime"`
		Devices     yaml.Node      `yaml:"devices"`
		Deploy      struct {
			Replicas  *int `yaml:"replicas"`
			Resources struct {
				Limits struct {
					CPUs   string `yaml:"cpus"`
					Memory string `yaml:"memory"`
				} `yaml:"limits"`
				Reservations struct {
					Devices composeDevices `yaml:"devices"`
				} `yaml:"reservations"`
			} `yaml:"resources"`
		} `yaml:"deploy"`
		Ext ServiceExt `yaml:"x-kild"`
	}
	if err := n.Decode(&raw); err != nil {
		return Service{}, fmt.Errorf("services.%s: %w", key, yamlErr(err))
	}
	s := Service{Key: key, Name: firstOf(raw.Ext.Name, key), Image: strings.TrimSpace(raw.Image), Build: strings.TrimSpace(raw.Build.Context),
		Env: raw.Environment.vars, EnvFiles: raw.EnvFile, DependsOn: raw.DependsOn.names, Conditions: raw.DependsOn.cond, Restart: raw.Restart, Hostname: raw.Hostname,
		Ext: raw.Ext, Icon: raw.Ext.Icon, Healthcheck: raw.Healthcheck.cmd, User: strings.TrimSpace(raw.User)}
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
	for _, k := range slices.Sorted(maps.Keys(raw.Ext.Config)) {
		if !slices.Contains(ConfigKeys, k) {
			return s, fmt.Errorf("services.%s.x-kild.config.%s: a template can't set this setting; set it after deploying, or use one of %s", key, k, strings.Join(ConfigKeys, ", "))
		}
		if !plainSetting(normJSON(raw.Ext.Config[k])) {
			return s, fmt.Errorf("services.%s.x-kild.config.%s: write a plain value or a list of them", key, k)
		}
	}
	if raw.Build.Inline != "" && strings.TrimSpace(raw.Build.Dockerfile) != "" {
		return s, fmt.Errorf("services.%s.build: give dockerfile or dockerfile_inline, not both", key)
	}
	g, git := ParseGitContext(s.Build)
	if git {
		g.Dockerfile = strings.TrimPrefix(path.Clean("/"+strings.TrimSpace(raw.Build.Dockerfile)), "/")
		s.Git = &g
	}
	s.DockerfileInline = raw.Build.Inline
	if git || s.DockerfileInline != "" {
		if s.Image != "" {
			from := "its inline Dockerfile"
			if git {
				from = g.Repo
			}
			s.Notes = append(s.Notes, fmt.Sprintf("%s: builds from %s, so the image name %s isn't used", key, from, s.Image))
			s.Image = ""
		}
		for _, a := range raw.Build.Args { // build args are variables: Kild passes a service's variables to its build
			if !slices.ContainsFunc(s.Env, func(e EnvVar) bool { return e.Name == a.Name }) {
				s.Env = append(s.Env, a)
			}
		}
	}
	switch raw.Ext.Engine {
	case "", "postgres", "mysql", "redis", "mongo", "couchdb", "qdrant":
	default:
		return s, fmt.Errorf("services.%s.x-kild.engine %q: use postgres, mysql, redis, mongo, couchdb or qdrant", key, raw.Ext.Engine)
	}
	for _, p := range raw.Ports {
		s.Ports = append(s.Ports, p.Port)
	}
	for i := range s.Ext.Domains {
		d := &s.Ext.Domains[i]
		switch d.Kind {
		case "", "http", "https":
			d.Kind = "http"
		case "tcp", "udp":
		default:
			return s, fmt.Errorf("services.%s.x-kild.domains[%d].kind %q: use http (a domain), tcp or udp (a public port)", key, i, d.Kind)
		}
		if d.Port == 0 && d.Kind == "http" && len(raw.Ports)+len(raw.Expose) > 0 {
			d.Port = firstPort(raw.Ports, raw.Expose)
		}
		if d.Port < 1 || d.Port > 65535 {
			return s, fmt.Errorf("services.%s.x-kild.domains[%d]: give the container port it forwards to (port: 1–65535)", key, i)
		}
		switch {
		case d.PublicPort != 0 && d.Kind == "http":
			return s, fmt.Errorf("services.%s.x-kild.domains[%d].publicPort: only tcp and udp ports have one; an http domain is served on 443", key, i)
		case d.PublicPort < 0 || d.PublicPort > 65535:
			return s, fmt.Errorf("services.%s.x-kild.domains[%d].publicPort %d: use 1–65535, or leave it out for a free port from the pool", key, i, d.PublicPort)
		}
		if s.Kind == domain.KindDatabase {
			return s, fmt.Errorf("services.%s.x-kild.domains: a database is reached on the private network and gets no public address; remove its domains (a client app can expose it if it must)", key)
		}
	}
	if su := s.Ext.Superuser; su != nil {
		path := "services." + key + ".x-kild.superuser"
		if err := su.Check(path); err != nil {
			return s, err
		}
		for i, src := range su.From { // a misspelt variable would only show as "not set" after deploying
			if src.Env == nil {
				continue
			}
			for _, name := range []string{src.Env.User, src.Env.Password, src.Env.URL} {
				if name != "" && !slices.ContainsFunc(s.Env, func(e EnvVar) bool { return e.Name == name }) && s.Ext.Exports[name] == "" {
					return s, fmt.Errorf("%s.from[%d].env: %s is not in the service's environment: add it there, or name one that is", path, i, name)
				}
			}
		}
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
	known := knownServiceKeys
	if s.Kind == domain.KindService && raw.Ext.GPU == nil {
		var devices []string
		_ = raw.Devices.Decode(&devices) // another form of it is not carried over, as before
		var all bool
		if s.GPU, all = composeGPU(raw.GPUs, raw.Deploy.Resources.Reservations.Devices, raw.Runtime, devices); s.GPU != nil {
			s.GPUNote = fmt.Sprintf("%s: each replica gets %d of the GPUs for itself", key, s.GPU.Count)
			if all {
				s.GPUNote += "; to give it more of them, raise GPUs per replica in its Settings, Resources"
			}
			known = append(slices.Clone(known), "runtime", "devices")
		}
	}
	var ignored []string
	for i := 0; i+1 < len(n.Content); i += 2 {
		if k := n.Content[i].Value; !slices.Contains(known, k) && !strings.HasPrefix(k, "x-") {
			ignored = append(ignored, k)
		}
	}
	if len(ignored) > 0 {
		s.Notes = append(s.Notes, fmt.Sprintf("%s: not carried over: %s", key, strings.Join(ignored, ", ")))
	}
	if field(n, "healthcheck") != nil && raw.Healthcheck.cmd == "" && !raw.Healthcheck.disabled {
		s.Notes = append(s.Notes, fmt.Sprintf("%s: its healthcheck has no test Kild can run; set a health check path or command in Settings", key))
	}
	return s, nil
}

func firstPort(ports []portSpec, expose []string) int {
	if len(ports) > 0 {
		return ports[0].Container
	}
	c, _ := strconv.Atoi(strings.Split(expose[0], "/")[0])
	return c
}

// healthSpec is Compose's healthcheck: test as a list (["CMD", …] or
// ["CMD-SHELL", "…"]) or a string, or disable. It becomes the service's
// health command (config healthcheckCommand), run in the container.
type healthSpec struct {
	cmd      string
	disabled bool
}

func (h *healthSpec) UnmarshalYAML(n *yaml.Node) error {
	var v struct {
		Test    yaml.Node `yaml:"test"`
		Disable bool      `yaml:"disable"`
	}
	if err := n.Decode(&v); err != nil {
		return err
	}
	h.disabled = v.Disable
	switch v.Test.Kind {
	case yaml.ScalarNode:
		h.cmd = strings.TrimSpace(v.Test.Value)
	case yaml.SequenceNode:
		var parts []string
		if err := v.Test.Decode(&parts); err != nil {
			return err
		}
		if len(parts) == 0 {
			return nil
		}
		switch parts[0] {
		case "NONE":
			h.disabled = true
		case "CMD-SHELL":
			h.cmd = strings.TrimSpace(strings.Join(parts[1:], " "))
		case "CMD":
			for i, p := range parts[1:] {
				parts[i+1] = shellQuote(p)
			}
			h.cmd = strings.Join(parts[1:], " ")
		default:
			return fmt.Errorf("line %d: healthcheck test starts with CMD, CMD-SHELL or NONE", n.Line)
		}
	}
	if h.disabled {
		h.cmd = ""
	}
	return nil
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

type buildSpec struct {
	Context, Dockerfile string
	Args                []EnvVar
	Inline              string // dockerfile_inline
}

func (b *buildSpec) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		b.Context = n.Value
		return nil
	}
	var v struct {
		Context    string  `yaml:"context"`
		Dockerfile string  `yaml:"dockerfile"`
		Inline     string  `yaml:"dockerfile_inline"`
		Args       envSpec `yaml:"args"`
	}
	if err := n.Decode(&v); err != nil {
		return err
	}
	b.Context, b.Dockerfile, b.Args, b.Inline = firstOf(v.Context, "."), v.Dockerfile, v.Args.vars, v.Inline
	return nil
}

// GitBuild is a service built from a git repository (Compose's git URL build context).
type GitBuild struct {
	// Repo is host/owner/name, as Kild's source providers name it (github.com/pocketbase/pocketbase).
	Repo string `json:"repo"`
	// Ref is the branch; refs/tags/… for a tag (a ref like v1.2 is read as a tag), or a commit.
	Ref string `json:"ref,omitempty"`
	// Dir is the folder inside the repository that is the build context.
	Dir string `json:"dir,omitempty"`
	// Dockerfile is relative to Dir ("" the builder's default: a Dockerfile if there is one, else Railpack).
	Dockerfile string `json:"dockerfile,omitempty"`
}

var (
	gitSCP    = regexp.MustCompile(`^(?:[A-Za-z0-9._-]+@)?([A-Za-z0-9.-]+\.[A-Za-z]{2,}):([^/].*)$`) // git@github.com:org/repo.git
	gitTagRef = regexp.MustCompile(`^v?\d+\.\d+`)
	gitSHA    = regexp.MustCompile(`^[0-9a-fA-F]{7,40}$`)
	gitForges = []string{"github.com/", "gitlab.com/", "bitbucket.org/", "codeberg.org/"}
)

// ParseGitContext reads a build context that is a git repository, as Docker
// does: a git://, git@ or ssh:// address, an http(s) URL ending in .git or
// on a known forge, or github.com/…; #ref:subdir picks the ref and folder.
func ParseGitContext(ctx string) (GitBuild, bool) {
	ctx = strings.TrimSpace(ctx)
	frag := ""
	if i := strings.IndexByte(ctx, '#'); i >= 0 {
		ctx, frag = ctx[:i], ctx[i+1:]
	}
	addr := ""
	switch {
	case strings.HasPrefix(ctx, "git://"), strings.HasPrefix(ctx, "ssh://"):
		addr = ctx[strings.Index(ctx, "://")+3:]
		if at := strings.IndexByte(addr, '@'); at >= 0 && at < strings.IndexByte(addr+"/", '/') {
			addr = addr[at+1:]
		}
	case strings.HasPrefix(ctx, "https://"), strings.HasPrefix(ctx, "http://"):
		rest := ctx[strings.Index(ctx, "://")+3:]
		if at := strings.IndexByte(rest, '@'); at >= 0 && at < strings.IndexByte(rest+"/", '/') {
			rest = rest[at+1:] // credentials in a URL are dropped: a private repository goes through a source provider
		}
		if !strings.HasSuffix(rest, ".git") && !slices.ContainsFunc(gitForges, func(f string) bool { return strings.HasPrefix(rest, f) }) {
			return GitBuild{}, false // a remote tarball, which Kild doesn't build from
		}
		addr = rest
	case strings.HasPrefix(ctx, "github.com/"):
		addr = ctx
	default:
		m := gitSCP.FindStringSubmatch(ctx)
		if m == nil {
			return GitBuild{}, false
		}
		addr = m[1] + "/" + m[2]
	}
	addr = strings.TrimSuffix(strings.TrimSuffix(strings.Trim(addr, "/"), ".git"), "/")
	if strings.Count(addr, "/") < 2 {
		return GitBuild{}, false
	}
	if i := strings.IndexByte(addr, ':'); i >= 0 { // a port (host:2222/org/repo): source providers name repos without one
		if j := strings.IndexByte(addr, '/'); j > i {
			addr = addr[:i] + addr[j:]
		}
	}
	ref, dir, _ := strings.Cut(frag, ":")
	ref, dir = strings.TrimSpace(ref), strings.Trim(path.Clean("/"+strings.TrimSpace(dir)), "/")
	if ref != "" && !strings.HasPrefix(ref, "refs/") && !gitSHA.MatchString(ref) && gitTagRef.MatchString(ref) {
		ref = "refs/tags/" + ref
	}
	return GitBuild{Repo: addr, Ref: ref, Dir: dir}, true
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
			Type     string  `yaml:"type"`
			Source   string  `yaml:"source"`
			Target   string  `yaml:"target"`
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

type dependsSpec struct {
	names []string
	cond  map[string]string
}

// Compose's depends_on conditions → Kild's (domain.Dependency).
var composeConditions = map[string]string{"": "started", "service_started": "started", "service_healthy": "healthy", "service_completed_successfully": "completed"}

func (d *dependsSpec) UnmarshalYAML(n *yaml.Node) error {
	d.cond = map[string]string{}
	switch n.Kind {
	case yaml.SequenceNode:
		for _, c := range n.Content {
			d.names = append(d.names, c.Value)
			d.cond[c.Value] = "started"
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			name := n.Content[i].Value
			var v struct {
				Condition string `yaml:"condition"`
			}
			if n.Content[i+1].Kind == yaml.MappingNode {
				if err := n.Content[i+1].Decode(&v); err != nil {
					return err
				}
			}
			c, ok := composeConditions[v.Condition]
			if !ok {
				return fmt.Errorf("line %d: depends_on %s: condition %q is not service_started, service_healthy or service_completed_successfully", n.Line, name, v.Condition)
			}
			d.names = append(d.names, name)
			d.cond[name] = c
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
