package templates

// Export: an environment's resources as a template file (D215, D287-D290). The
// reverse of Render: every selected service and database becomes a Compose
// service with its x-kild block, its volumes and buckets come along without
// data, references between them stay references, and nothing secret is
// written unless the person exporting chose to keep it.
//
// Designs used (cited in the commit): Railway's "Generate Template from
// Project" (variables, volumes by mount path, ${{ secret() }} for generated
// values, references between services), Render's "Generate Blueprint" (values
// are never exported; a variable to fill in is sync: false), gitleaks'
// generic-api-key rule (Shannon entropy 3.5 with secret-looking keywords) and
// detect-secrets' hex limit (3.0) for flagging literal secrets.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/superuser"
	"github.com/oxums/kild/core/vars"
)

// What to do with a value that is (or looks) secret.
const (
	ChoiceGenerate = "generate" // a new value is generated when the template is deployed
	ChoiceInput    = "input"    // whoever deploys the template types it
	ChoiceKeep     = "keep"     // written into the file as it is (plain values only, with a warning)
)

// Why a value was treated as secret.
const (
	WhySealed    = "sealed"    // a sealed variable or secret file: write-only, never exported
	WhyGenerated = "generated" // generated when its template was deployed
	WhyName      = "name"      // its name looks secret (ui.templates.secret_names)
	WhyEntropy   = "entropy"   // its value looks random
	WhyContent   = "content"   // a file whose content looks like a key
)

// ErrEmptySelection is an export of no resources.
var ErrEmptySelection = errors.New("no resources selected: pick at least one service or database to put in the template")

// ExportOptions shape an export.
type ExportOptions struct {
	// ID, Title, Description and Category are the template's metadata (x-kild);
	// an empty ID is derived from the title.
	ID, Title, Description, Category string
	// Services are the resource ids to export (services, databases, buckets,
	// volumes; volumes attached to an exported service come along anyway).
	Services []string
	// Secrets is the choice per secret value, by SecretFinding.Key; missing
	// ones take the finding's default.
	Secrets map[string]string
	// Pin is "tag" (images as written) or "digest" (image@sha256 from
	// Digests, by resource id, when known).
	Pin     string
	Digests map[string]string
	// SecretWords mark a variable name as secret (ui.templates.secret_names).
	SecretWords []string
	// Defaults is a resource kind's default config: only settings that differ are exported.
	Defaults func(domain.ResourceKind) map[string]any
	// Catalog maps databases back to their bundled template and knows which
	// variables those templates generate; nil: none.
	Catalog *Catalog
}

// ExportNote is one thing the export changed, flagged or left out: what, why and the fix.
type ExportNote struct {
	Kind       string `json:"kind" doc:"dangling_reference, secret_kept, sealed_kept, private_image, digest_unknown, custom_domain, public_port, upload_source, no_source, kind_unsupported, setting_dropped, access_policy, volume_unattached, volume_group, file_binary, depends_dropped, shared_variable."`
	ResourceID string `json:"resourceId,omitempty"`
	Resource   string `json:"resource,omitempty"`
	Key        string `json:"key,omitempty" doc:"The variable, domain, file or setting concerned."`
	Detail     string `json:"detail" doc:"What happened, why, and what to do."`
}

// SecretFinding is one value the export treats as secret, and what it did with it.
type SecretFinding struct {
	Key        string   `json:"key" doc:"Pass it in secrets: <resource id>/<NAME>, shared/<NAME> or <resource id>/file:<path>."`
	ResourceID string   `json:"resourceId,omitempty"`
	Resource   string   `json:"resource,omitempty"`
	Name       string   `json:"name" doc:"The variable, or the file's path."`
	Why        string   `json:"why" enum:"sealed,generated,name,entropy,content"`
	Choice     string   `json:"choice" enum:"generate,input,keep"`
	Choices    []string `json:"choices" doc:"What may be chosen; keep is never offered for sealed values (they are write-only)."`
	Input      string   `json:"input,omitempty" doc:"The input it became, when choice is input."`
	Length     int      `json:"length,omitempty" doc:"Plain values: its length (the value itself is never returned)."`
}

// Exported is the result of an export.
type Exported struct {
	Source   string            `json:"source" doc:"The template file (Compose with x-kild)."`
	Keys     map[string]string `json:"keys" doc:"Template key by resource id."`
	Warnings []ExportNote      `json:"warnings" doc:"What was changed or needs a look."`
	Omitted  []ExportNote      `json:"omitted" doc:"What is not in the template, and why."`
	Secrets  []SecretFinding   `json:"secrets"`
	Pin      string            `json:"pin" enum:"tag,digest" doc:"How images were pinned: the request's pin, else templates.export.pin."`
}

// ConfigKeys are the service settings a template carries as they are
// (x-kild.config): plain values that mean the same in any environment.
// Everything else is either a Compose field, environment-specific (domains,
// access policies, release analyses naming saved queries) or set after deploying.
var ConfigKeys = []string{
	"healthcheckPath", "healthcheckTimeout", "livenessChecks", "livenessInterval", "livenessThreshold",
	"drainingSeconds", "autoDeploy", "waitForCi", "watchPaths", "builder", "staticDir", "skipBuilds", "buildCache",
	"volumeOwner", "architecture", "ingressLimit", "egressLimit", "workflows",
	"imageUpdates", "imageUpdateTrack", "imageUpdatePattern", "imageUpdateSkip", "imageUpdateSoak", "imageUpdateRollback",
}

// composeConfig are the settings that become Compose fields, x-kild fields of their own, or Render's own keys.
var composeConfig = []string{"startCommand", "replicas", "cpuLimit", "memoryLimit", "healthcheckCommand", "runAsUser",
	"restartPolicy", "restartMaxRetries", "superuserSetup", "gpu", "rootDirectory", "dockerfilePath", "dockerfileInline", "domains", "sizeBytes", "publicRead", "maxBytes"}

type exporter struct {
	o        ExportOptions
	doc      *domain.Document
	out      *Exported
	keys     map[string]string // resource id → template key (exported ones)
	byNS     map[string]string // lower(name) and hostname → resource id
	hosts    map[string]string // resource id → hostname
	inputs   []Input
	inputBy  map[string]string // finding key → input name
	names    map[string]bool   // input and generate names taken
	generate []Generated
	findings map[string]*SecretFinding
	defaults map[domain.ResourceKind]map[string]any
}

// Export turns the selected resources of doc into a template. It never
// writes a sealed value, and writes a plain secret only when its choice is
// keep. The result always loads (it is checked with Load before returning).
func Export(doc *domain.Document, o ExportOptions) (*Exported, error) {
	if len(o.Services) == 0 {
		return nil, ErrEmptySelection
	}
	x := &exporter{o: o, doc: doc, out: &Exported{Keys: map[string]string{}, Warnings: []ExportNote{}, Omitted: []ExportNote{}, Secrets: []SecretFinding{}},
		keys: map[string]string{}, byNS: map[string]string{}, inputBy: map[string]string{}, names: map[string]bool{}, findings: map[string]*SecretFinding{}}
	x.hosts = domain.EffectiveHostnames(doc)
	for id, r := range doc.Resources {
		if r != nil {
			x.byNS[strings.ToLower(r.Name)] = id
		}
	}
	for id, h := range x.hosts {
		if _, ok := x.byNS[h]; !ok {
			x.byNS[h] = id
		}
	}

	// 1. What goes in: services and databases, buckets, volumes.
	var svcs, buckets, vols []string
	seen := map[string]bool{}
	for _, id := range o.Services {
		r := doc.Resources[id]
		if r == nil {
			return nil, fmt.Errorf("resource %s is not in this environment: pick resources from its canvas", id)
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		switch r.Kind {
		case domain.KindService, domain.KindDatabase:
			if why := x.unsourced(r); why != "" {
				x.omit(ExportNote{Kind: why, ResourceID: id, Resource: r.Name, Detail: x.sourceDetail(why, r)})
				continue
			}
			svcs = append(svcs, id)
		case domain.KindBucket:
			buckets = append(buckets, id)
		case domain.KindVolume:
			vols = append(vols, id)
		default:
			x.omit(ExportNote{Kind: "kind_unsupported", ResourceID: id, Resource: r.Name, Detail: unsupportedDetail(r)})
		}
	}
	if len(svcs) == 0 {
		return nil, errors.New("nothing to put in a template: a template needs at least one service or database with an image or a git repository; add one to the selection")
	}
	// Services first, databases after (the first service is the one a template's quick add names), each by name.
	slices.SortStableFunc(svcs, func(a, b string) int {
		ra, rb := doc.Resources[a], doc.Resources[b]
		if (ra.Kind == domain.KindDatabase) != (rb.Kind == domain.KindDatabase) {
			if ra.Kind == domain.KindDatabase {
				return 1
			}
			return -1
		}
		return strings.Compare(strings.ToLower(ra.Name), strings.ToLower(rb.Name))
	})
	taken := map[string]bool{}
	for _, id := range append(slices.Clone(svcs), buckets...) {
		x.keys[id] = uniqueKey(x.hosts[id], taken)
	}
	volKeys := map[string]bool{}
	attached := map[string]bool{}
	for _, id := range svcs {
		for _, a := range doc.Resources[id].Volumes {
			if v := doc.Resources[a.Volume]; v != nil && v.Kind == domain.KindVolume && x.keys[a.Volume] == "" {
				x.keys[a.Volume] = uniqueKey(x.hosts[a.Volume], volKeys)
			}
			attached[a.Volume] = true
		}
	}
	for _, id := range vols {
		if !attached[id] {
			x.omit(ExportNote{Kind: "volume_unattached", ResourceID: id, Resource: doc.Resources[id].Name,
				Detail: "A template volume belongs to the service that mounts it, and no selected service mounts " + doc.Resources[id].Name + ". Select the service that uses it, or add the volume after deploying."})
		}
	}
	maps.Copy(x.out.Keys, x.keys)

	// 2. Encode.
	services := mapping()
	for _, id := range svcs {
		n, err := x.service(id)
		if err != nil {
			return nil, err
		}
		add(services, x.keys[id], n)
	}
	root := mapping()
	add(root, "services", services)
	if vn := x.volumes(svcs); vn != nil {
		add(root, "volumes", vn)
	}
	add(root, "x-kild", x.meta(svcs, buckets))

	var buf bytes.Buffer
	buf.WriteString("# Made by Kild from an environment (Save as template). Format: docs/templates.md.\n")
	buf.WriteString("# Secrets are inputs or generated when deployed; nothing sealed is in this file.\n")
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{root}}); err != nil {
		return nil, err
	}
	_ = enc.Close()
	x.out.Source = buf.String()
	x.out.Pin = "tag"
	if x.o.Pin == "digest" {
		x.out.Pin = "digest"
	}
	for _, k := range slices.Sorted(maps.Keys(x.findings)) {
		x.out.Secrets = append(x.out.Secrets, *x.findings[k])
	}
	if _, err := Load([]byte(x.out.Source), "export"); err != nil {
		return nil, fmt.Errorf("the exported template doesn't load (%w); this is a bug: report it with the environment's resource kinds", err)
	}
	return x.out, nil
}

func (x *exporter) omit(n ExportNote) { x.out.Omitted = append(x.out.Omitted, n) }
func (x *exporter) warn(n ExportNote) { x.out.Warnings = append(x.out.Warnings, n) }

// unsourced says why a service can't be exported ("" when it can): an upload
// has no address anyone else can build from, and a service with no source has nothing to run.
func (x *exporter) unsourced(r *domain.Resource) string {
	src := specOf(r).Source
	switch {
	case src.Image != "":
		return ""
	case src.Repo != "" && !isGitRepo(src.Repo):
		return "upload_source"
	case src.Repo != "":
		return ""
	}
	return "no_source"
}

func (x *exporter) sourceDetail(why string, r *domain.Resource) string {
	if why == "upload_source" {
		return r.Name + " runs code uploaded from a folder (kild up), which exists only on this server, so the template can't build it. Push the code to a git repository and connect it in " + r.Name + "'s Settings › Source, then export again."
	}
	return r.Name + " has no image or repository yet, so there is nothing to run. Give it a source in Settings › Source, then export again."
}

// isGitRepo: host/owner/name or a URL; an upload's name has no host.
func isGitRepo(repo string) bool {
	if strings.Contains(repo, "://") || strings.HasPrefix(repo, "git@") {
		return true
	}
	host, _, _ := strings.Cut(repo, "/")
	return strings.Contains(host, ".") && strings.Count(repo, "/") >= 2
}

func unsupportedDetail(r *domain.Resource) string {
	what := map[domain.ResourceKind]string{
		domain.KindFunction: "functions keep their code in Kild, not in an image a template can name",
		domain.KindSandbox:  "sandboxes are made on demand by programs, not deployed from a file",
		domain.KindCron:     "templates describe services and databases; a cron job is added on the canvas (Add › Cron job)",
		domain.KindStatic:   "a static site's files are uploaded or built into Kild, and a template carries no files",
		domain.KindQueue:    "templates don't describe queues yet; add one on the canvas (Add › Queue) after deploying",
		domain.KindVM:       "templates don't describe virtual machines yet; add one on the canvas (Add › Virtual machine) after deploying",
		domain.KindKV:       "templates don't describe key-value stores yet; add one on the canvas (Add › Key-value) after deploying",
	}[r.Kind]
	if what == "" {
		what = "templates describe services, databases, volumes and buckets only"
	}
	return fmt.Sprintf("%s (%s) isn't in the template: %s.", r.Name, r.Kind, what)
}

// uniqueKey is base, or base-2, base-3… (edge case: two names that make the same key).
func uniqueKey(base string, taken map[string]bool) string {
	base = strings.Trim(domain.Slugify(base), "-")
	if base == "" {
		base = "service"
	}
	if len(base) > 59 {
		base = strings.TrimRight(base[:59], "-")
	}
	k := base
	for i := 2; taken[k]; i++ {
		k = fmt.Sprintf("%s-%d", base, i)
	}
	taken[k] = true
	return k
}

// ---- one service ----

type spec struct {
	Source struct {
		Image  string `json:"image"`
		Repo   string `json:"repo"`
		Branch string `json:"branch"`
	} `json:"source"`
	Config   map[string]any `json:"config"`
	Template *Meta          `json:"template"`
}

func specOf(r *domain.Resource) spec {
	var s spec
	if len(r.Spec) > 0 {
		_ = json.Unmarshal(r.Spec, &s) // a malformed spec reads as empty, as everywhere
	}
	if s.Config == nil {
		s.Config = map[string]any{}
	}
	return s
}

func (x *exporter) service(id string) (*yaml.Node, error) {
	r := x.doc.Resources[id]
	sp := specOf(r)
	cfg := sp.Config
	n := mapping()
	ext := mapping()
	key := x.keys[id]
	if r.Name != key {
		add(ext, "name", str(r.Name))
	}

	// Source: an image (pinned), or a git repository.
	adopted := false
	switch {
	case sp.Source.Image != "":
		img := x.pin(id, r, sp.Source.Image)
		add(n, "image", lit(img))
		if r.Kind == domain.KindDatabase && x.o.Catalog != nil {
			if bt, _ := x.o.Catalog.Adopt(sp.Source.Image); bt != nil && (sp.Template == nil || sp.Template.ID == bt.ID || x.o.Catalog.Get(sp.Template.ID) == nil) {
				adopted = true // Render adopts it again: kind, explorer, exports and backups from the bundled template
			}
		}
	default:
		ctx := "https://" + strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(sp.Source.Repo, "https://"), "http://"), ".git") + ".git"
		if strings.Contains(sp.Source.Repo, "://") && !strings.HasPrefix(sp.Source.Repo, "http") || strings.HasPrefix(sp.Source.Repo, "git@") {
			ctx = sp.Source.Repo
		}
		frag := sp.Source.Branch
		if dir, _ := cfg["rootDirectory"].(string); strings.Trim(dir, "/ ") != "" {
			frag += ":" + strings.Trim(dir, "/ ")
		}
		if frag != "" {
			ctx += "#" + frag
		}
		b := mapping()
		add(b, "context", lit(ctx))
		inline, _ := cfg["dockerfileInline"].(string)
		if p, _ := cfg["dockerfilePath"].(string); p != "" && p != "Dockerfile" && inline == "" {
			add(b, "dockerfile", lit(p))
		}
		if inline != "" {
			add(b, "dockerfile_inline", lit(inline))
		}
		add(n, "build", b)
	}

	// Variables, then the shared variables it attaches (a template has no shared variables).
	env := mapping()
	for _, name := range slices.Sorted(maps.Keys(r.Variables)) {
		if strings.HasPrefix(strings.ToUpper(name), "KILD_") {
			continue // Render leaves KILD_ names out: Kild adds them
		}
		if v, ok := x.value(id, r, name, r.Variables[name]); ok {
			add(env, name, v)
		}
	}
	for _, name := range r.SharedVariables {
		if _, own := r.Variables[name]; own {
			continue
		}
		sv, ok := x.doc.SharedVariables[name]
		if !ok {
			continue
		}
		if v, ok := x.value("", nil, name, sv); ok {
			add(env, name, v)
			x.warn(ExportNote{Kind: "shared_variable", ResourceID: id, Resource: r.Name, Key: name,
				Detail: "Shared variable " + name + " is written into " + r.Name + "'s own variables: templates have no shared variables. After deploying, move it back with Variables › Share if several services need it."})
		}
	}
	if len(env.Content) > 0 {
		add(n, "environment", env)
	}

	// Volumes and files.
	var mounts []*yaml.Node
	for _, a := range r.Volumes {
		vk := x.keys[a.Volume]
		if vk == "" {
			continue
		}
		m := vk + ":" + a.MountPath
		if a.ReadOnly {
			m += ":ro"
		}
		mounts = append(mounts, lit(m))
		if v := x.doc.Resources[a.Volume]; v != nil && v.VolumeGroup != "" {
			x.omit(ExportNote{Kind: "volume_group", ResourceID: a.Volume, Resource: v.Name, Key: v.VolumeGroup,
				Detail: v.Name + " shares a size group in this environment; templates size each volume on its own, so it gets the group's size. Put it back in a group in Settings › Volumes after deploying."})
		}
	}
	for _, f := range r.Files {
		if fm := x.file(id, r, f); fm != nil {
			mounts = append(mounts, fm)
		}
	}
	if len(mounts) > 0 {
		add(n, "volumes", seq(mounts...))
	}

	// depends_on, by the dependencies that are exported.
	if len(r.DependsOn) > 0 {
		deps := mapping()
		for _, d := range r.DependsOn {
			dk := x.keys[d.Service]
			if dk == "" || x.doc.Resources[d.Service] == nil || x.doc.Resources[d.Service].Kind == domain.KindBucket {
				name := d.Service
				if dr := x.doc.Resources[d.Service]; dr != nil {
					name = dr.Name
				}
				x.warn(ExportNote{Kind: "depends_dropped", ResourceID: id, Resource: r.Name, Key: name,
					Detail: r.Name + " waits for " + name + " here, which isn't in the template, so the template doesn't wait for it. Add " + name + " to the selection to keep the start order."})
				continue
			}
			cond := map[string]string{"started": "service_started", "healthy": "service_healthy", "completed": "service_completed_successfully", "": "service_healthy"}[d.Condition]
			add(deps, dk, mapping("condition", lit(cond)))
		}
		if len(deps.Content) > 0 {
			add(n, "depends_on", deps)
		}
	}

	// Settings that are Compose fields.
	if s, _ := cfg["startCommand"].(string); s != "" {
		add(n, "command", lit(s))
	}
	if s, _ := cfg["healthcheckCommand"].(string); s != "" {
		add(n, "healthcheck", mapping("test", seq(str("CMD-SHELL"), lit(s))))
	}
	if s, _ := cfg["runAsUser"].(string); s != "" {
		add(n, "user", lit(s))
	}
	switch p, _ := cfg["restartPolicy"].(string); p {
	case "never":
		add(n, "restart", str("no"))
	case "always":
		add(n, "restart", str("always"))
	case "on-failure":
		if m := num(cfg["restartMaxRetries"]); m > 0 {
			add(n, "restart", str(fmt.Sprintf("on-failure:%d", int(m))))
		} else if x.differs(r.Kind, cfg, "restartPolicy") {
			add(n, "restart", str("on-failure"))
		}
	}
	deploy := mapping()
	if rep := num(cfg["replicas"]); rep > 1 {
		add(deploy, "replicas", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(int(rep))})
	}
	limits := mapping()
	if c := num(cfg["cpuLimit"]); c > 0 {
		add(limits, "cpus", str(strconv.FormatFloat(c, 'f', -1, 64)))
	}
	if m := num(cfg["memoryLimit"]); m > 0 {
		add(limits, "memory", str(strconv.FormatInt(int64(m), 10)))
	}
	if len(limits.Content) > 0 {
		add(deploy, "resources", mapping("limits", limits))
	}
	if len(deploy.Content) > 0 {
		add(n, "deploy", deploy)
	}

	// x-kild: kind, icon, group, domains, superuser, carried settings.
	if r.Kind == domain.KindDatabase && !adopted {
		add(ext, "kind", str("database"))
		if m := sp.Template; m != nil {
			if m.Engine != "" {
				add(ext, "engine", str(m.Engine))
			}
			if m.Port > 0 {
				add(ext, "port", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(m.Port)})
			}
			if len(m.Connect) > 0 {
				add(ext, "connect", encode(m.Connect))
			}
			if m.Backup != nil {
				add(ext, "backup", escapeNode(encode(m.Backup)))
			}
		}
	}
	if r.Icon.Kind != "" && r.Icon.Kind != domain.IconUpload { // an uploaded icon is an asset of this instance
		add(ext, "icon", encode(r.Icon))
	}
	if r.Group != "" {
		add(ext, "group", str(r.Group))
	}
	if d := x.domains(id, r, cfg); d != nil {
		add(ext, "domains", d)
	}
	if raw, ok := cfg["superuserSetup"]; ok && raw != nil {
		var su superuser.Setup
		if b, err := json.Marshal(raw); err == nil && json.Unmarshal(b, &su) == nil && su.Kind != "" {
			add(ext, "superuser", escapeNode(encode(su)))
		}
	}
	if g := gpuNode(cfg["gpu"]); g != nil {
		add(ext, "gpu", g)
	}
	carried := mapping()
	var dropped []string
	for _, k := range slices.Sorted(maps.Keys(cfg)) {
		if slices.Contains(composeConfig, k) || !x.differs(r.Kind, cfg, k) {
			continue
		}
		switch {
		case k == "access":
			x.omit(ExportNote{Kind: "access_policy", ResourceID: id, Resource: r.Name, Key: "access",
				Detail: r.Name + "'s access policy isn't in the template: it names this server's people, domains and sign-in providers, and its password and machine tokens are never exported. " + r.Name + " starts public: set its policy in Settings › Access right after deploying."})
		case slices.Contains(ConfigKeys, k) && plainSetting(cfg[k]):
			add(carried, k, escapeNode(encode(cfg[k])))
		default:
			dropped = append(dropped, k)
		}
	}
	if len(carried.Content) > 0 {
		add(ext, "config", carried)
	}
	if len(dropped) > 0 {
		x.omit(ExportNote{Kind: "setting_dropped", ResourceID: id, Resource: r.Name, Key: strings.Join(dropped, ", "),
			Detail: fmt.Sprintf("%s's settings %s aren't in the template: they are specific to this environment or not something a template describes. Set them again in %s's Settings after deploying.", r.Name, strings.Join(dropped, ", "), r.Name)})
	}
	if len(ext.Content) > 0 {
		add(n, "x-kild", ext)
	}
	return n, nil
}

// plainSetting: a scalar or a list of scalars (what x-kild.config accepts).
func plainSetting(v any) bool {
	switch t := v.(type) {
	case string, bool, float64, int, int64:
		return true
	case []any:
		for _, e := range t {
			if !plainSetting(e) {
				return false
			}
			if _, isList := e.([]any); isList {
				return false
			}
		}
		return true
	}
	return false
}

// differs: the setting is not its kind's default.
func (x *exporter) differs(k domain.ResourceKind, cfg map[string]any, key string) bool {
	v, ok := cfg[key]
	if !ok || v == nil {
		return false
	}
	if x.o.Defaults == nil {
		return true
	}
	if x.defaults == nil {
		x.defaults = map[domain.ResourceKind]map[string]any{}
	}
	defs, ok := x.defaults[k]
	if !ok {
		defs = x.o.Defaults(k)
		x.defaults[k] = defs
	}
	def, has := defs[key]
	if !has {
		return !isZero(v)
	}
	return !reflect.DeepEqual(normJSON(v), normJSON(def))
}

func isZero(v any) bool {
	switch t := v.(type) {
	case string:
		return t == ""
	case bool:
		return !t
	case float64:
		return t == 0
	case []any:
		return len(t) == 0
	case map[string]any:
		return len(t) == 0
	}
	return v == nil
}

func normJSON(v any) any {
	b, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

func num(v any) float64 {
	switch t := v.(type) {
	case float64:
		return t
	case int:
		return float64(t)
	case int64:
		return float64(t)
	case json.Number:
		f, _ := t.Float64()
		return f
	}
	return 0
}

// pin writes an image as the export's pin asks, warning about private registries.
func (x *exporter) pin(id string, r *domain.Resource, img string) string {
	if host := registryHost(img); host != "" {
		x.warn(ExportNote{Kind: "private_image", ResourceID: id, Resource: r.Name, Key: img,
			Detail: fmt.Sprintf("%s's image is on %s. A template never carries registry logins: if the image is private, whoever deploys it needs a login for %s on their server (Settings → Registries).", r.Name, host, host)})
	}
	if x.o.Pin != "digest" || strings.Contains(img, "@") {
		return img
	}
	if d := x.o.Digests[id]; strings.HasPrefix(d, "sha256:") {
		return img + "@" + d
	}
	x.warn(ExportNote{Kind: "digest_unknown", ResourceID: id, Resource: r.Name, Key: img,
		Detail: r.Name + " hasn't been deployed yet, so its image digest is unknown and it is pinned by tag. Deploy it, then export again to pin the digest."})
	return img
}

// registryHost is an image's registry when it isn't Docker Hub ("" for Hub images).
func registryHost(img string) string {
	first, rest, ok := strings.Cut(img, "/")
	if !ok || rest == "" || !strings.ContainsAny(first, ".:") && first != "localhost" {
		return ""
	}
	switch strings.ToLower(first) {
	case "docker.io", "index.docker.io", "registry-1.docker.io":
		return ""
	}
	return first
}

// domains: generated domains stay (as x-kild.domains, a new host is made
// when deployed), custom ones and tunnel exposures are this environment's
// and are left out, TCP/UDP proxies keep their container port but not their public port.
func (x *exporter) domains(id string, r *domain.Resource, cfg map[string]any) *yaml.Node {
	list, _ := cfg["domains"].([]any)
	if len(list) == 0 {
		return nil
	}
	port := 0
	if v, ok := r.Variables["PORT"]; ok && !vars.IsSealed(v) {
		port, _ = strconv.Atoi(strings.TrimSpace(v.Value))
	}
	out := seq()
	for _, raw := range list {
		d, _ := raw.(map[string]any)
		host, _ := d["host"].(string)
		kind, _ := d["kind"].(string)
		exposure, _ := d["exposure"].(string)
		p := int(num(d["targetPort"]))
		if p == 0 {
			p = int(num(d["port"]))
		}
		switch {
		case exposure != "" || kind == "custom":
			x.omit(ExportNote{Kind: "custom_domain", ResourceID: id, Resource: r.Name, Key: host,
				Detail: fmt.Sprintf("The domain %s belongs to this environment, so it isn't in the template. Add a domain in %s's Settings › Networking after deploying.", firstOf(host, "published through a tunnel"), r.Name)})
		case kind == "generated":
			if p == 0 {
				p = port
			}
			if p == 0 {
				x.warn(ExportNote{Kind: "custom_domain", ResourceID: id, Resource: r.Name, Key: host,
					Detail: r.Name + "'s domain " + host + " has no port and the service sets no PORT, so the template can't say where it goes. Set PORT on " + r.Name + " and export again."})
				continue
			}
			out.Content = append(out.Content, mapping("kind", str("http"), "port", intNode(p)))
		case kind == "tcp" || kind == "udp":
			pp := int(num(d["port"]))
			if pp == 0 {
				continue
			}
			out.Content = append(out.Content, mapping("kind", str(kind), "port", intNode(pp)))
			if shut, _ := d["closed"].(bool); shut {
				x.warn(ExportNote{Kind: "public_port", ResourceID: id, Resource: r.Name, Key: strconv.Itoa(pp),
					Detail: fmt.Sprintf("%s's TCP port %d is closed here, reached through HTTP addresses only. In the template it is an open port: close it again after deploying.", r.Name, pp)})
			}
			if pub := int(num(d["publicPort"])); pub > 0 {
				x.warn(ExportNote{Kind: "public_port", ResourceID: id, Resource: r.Name, Key: strconv.Itoa(pub),
					Detail: fmt.Sprintf("%s's %s proxy gets a free public port when deployed, not %d: public ports are unique per server.", r.Name, strings.ToUpper(kind), pub)})
			}
		}
	}
	if len(out.Content) == 0 {
		return nil
	}
	return out
}

// ---- values ----

// value is one variable as it goes in the template. owner is the resource id ("" shared).
func (x *exporter) value(owner string, r *domain.Resource, name string, v domain.Variable) (*yaml.Node, bool) {
	fkey, resName := "shared/"+name, ""
	if owner != "" {
		fkey, resName = owner+"/"+name, r.Name
	}
	if vars.IsSealed(v) {
		f := x.finding(fkey, owner, resName, name, WhySealed, ChoiceInput, []string{ChoiceInput, ChoiceGenerate}, 0)
		if x.o.Secrets[fkey] == ChoiceKeep {
			x.warn(ExportNote{Kind: "sealed_kept", ResourceID: owner, Resource: resName, Key: name,
				Detail: name + " is sealed: sealed values are write-only and are never exported, so it became an input. Choose input or generate for it."})
		}
		if f.Choice == ChoiceGenerate {
			return raw("${{ secret(32) }}"), true
		}
		return raw("${" + x.input(f, TypeSecret, true, "Sealed in the original environment: paste the value, or a new one.") + "}"), true
	}
	val := v.Value
	if gen, ok := x.generated(owner, r, name); ok {
		f := x.finding(fkey, owner, resName, name, WhyGenerated, ChoiceGenerate, []string{ChoiceGenerate, ChoiceInput, ChoiceKeep}, len(val))
		return x.secretAs(f, val, gen), true
	}
	if len(vars.Parse(val)) > 0 {
		return x.refs(owner, resName, name, val), true
	}
	why := ""
	switch {
	case LooksSecret(name, x.o.SecretWords) && val != "":
		why = WhyName
	case looksRandom(val):
		why = WhyEntropy
	}
	if why == "" {
		return lit(val), true
	}
	def := ChoiceInput
	if looksRandom(val) {
		def = ChoiceGenerate // a long random value was most likely generated: make a new one
	}
	f := x.finding(fkey, owner, resName, name, why, def, []string{ChoiceGenerate, ChoiceInput, ChoiceKeep}, len(val))
	return x.secretAs(f, val, secretExpr(val)), true
}

// secretAs writes a secret value as its finding's choice says.
func (x *exporter) secretAs(f *SecretFinding, val, gen string) *yaml.Node {
	switch f.Choice {
	case ChoiceKeep:
		x.warn(ExportNote{Kind: "secret_kept", ResourceID: f.ResourceID, Resource: f.Resource, Key: f.Name,
			Detail: f.Name + " is written into the template as it is, because you chose keep. Anyone with the file can read it: share it only with people who may know it."})
		return lit(val)
	case ChoiceInput:
		return raw("${" + x.input(f, TypeSecret, true, "") + "}")
	}
	return raw(gen)
}

// finding records (once) a secret value and resolves its choice.
func (x *exporter) finding(key, owner, res, name, why, def string, choices []string, length int) *SecretFinding {
	if f := x.findings[key]; f != nil {
		return f
	}
	choice := def
	if c := x.o.Secrets[key]; slices.Contains(choices, c) {
		choice = c
	}
	f := &SecretFinding{Key: key, ResourceID: owner, Resource: res, Name: name, Why: why, Choice: choice, Choices: choices, Length: length}
	x.findings[key] = f
	return f
}

// input declares (once per finding) the input a value became and returns its name.
func (x *exporter) input(f *SecretFinding, typ string, required bool, help string) string {
	if n := x.inputBy[f.Key]; n != "" {
		return n
	}
	base := f.Name
	if f.ResourceID != "" {
		base = strings.ToUpper(strings.ReplaceAll(x.keys[f.ResourceID], "-", "_")) + "_" + f.Name
	}
	base = inputName(base)
	n := base
	for i := 2; x.names[n]; i++ {
		n = fmt.Sprintf("%s_%d", base, i)
	}
	x.names[n] = true
	x.inputBy[f.Key] = n
	f.Input = n
	title := f.Name
	if f.Resource != "" {
		title = f.Resource + " " + f.Name
	}
	desc := help
	if desc == "" {
		desc = map[string]string{WhyName: "Its name looks secret, so its value wasn't exported.", WhyEntropy: "Its value looked random, so it wasn't exported.",
			WhyGenerated: "Generated in the original environment.", WhyContent: "The file looked like a key, so its content wasn't exported."}[f.Why]
	}
	x.inputs = append(x.inputs, Input{Name: n, Title: title, Description: desc, Type: typ, Required: required})
	return n
}

var notName = regexp.MustCompile(`[^A-Za-z0-9_]+`)

func inputName(s string) string {
	s = strings.Trim(notName.ReplaceAllString(s, "_"), "_")
	if s == "" || !isNameStart(s[0]) {
		s = "V_" + s
	}
	return s
}

// refs rewrites a value's references: a namespace naming an exported resource
// becomes its key (Render maps it to the new name); one naming a resource that
// isn't exported makes the whole value an input (edge case: a dangling reference).
func (x *exporter) refs(owner, resName, name, val string) *yaml.Node {
	refs := vars.Parse(val)
	var b strings.Builder
	last := 0
	for _, ref := range refs {
		b.WriteString(composeEscape(val[last:ref.Start]))
		last = ref.End
		ns := ref.NS
		switch {
		case ref.Func != "": // functions are expanded when staged; one left over is kept as written
			b.WriteString("${{ " + ref.Raw + " }}")
			continue
		case ns == "":
			b.WriteString("${{ " + ref.Raw + " }}")
			continue
		case strings.EqualFold(ns, "shared"):
			sv, ok := x.doc.SharedVariables[ref.Key]
			if !ok {
				return x.dangling(owner, resName, name, val, ref.Raw)
			}
			// A shared value used inside another value: an input when secret, else written in.
			if vars.IsSealed(sv) || LooksSecret(ref.Key, x.o.SecretWords) || looksRandom(sv.Value) {
				f := x.finding("shared/"+ref.Key, "", "", ref.Key, map[bool]string{true: WhySealed, false: WhyName}[vars.IsSealed(sv)], ChoiceInput, []string{ChoiceInput}, 0)
				b.WriteString("${" + x.input(f, TypeSecret, true, "A shared variable of the original environment.") + "}")
			} else {
				b.WriteString(composeEscape(sv.Value))
			}
			continue
		}
		target := x.byNS[strings.ToLower(ns)]
		key := x.keys[target]
		if key == "" || x.doc.Resources[target].Kind == domain.KindVolume {
			return x.dangling(owner, resName, name, val, ref.Raw)
		}
		b.WriteString("${{ " + key + "." + ref.Key + " }}")
	}
	b.WriteString(composeEscape(val[last:]))
	return raw(b.String())
}

func (x *exporter) dangling(owner, resName, name, val, ref string) *yaml.Node {
	fkey := owner + "/" + name
	if owner == "" {
		fkey = "shared/" + name
	}
	ns, _, _ := strings.Cut(ref, ".")
	f := &SecretFinding{Key: fkey, ResourceID: owner, Resource: resName, Name: name}
	in := x.input(f, TypeString, true, fmt.Sprintf("Was %s here, and %s isn't in this template. Give it the value it should have.", ellipsis(val, 80), strings.TrimSpace(ns)))
	x.warn(ExportNote{Kind: "dangling_reference", ResourceID: owner, Resource: resName, Key: name,
		Detail: fmt.Sprintf("%s refers to %s, which isn't in the template, so it became the input %s. Add %s to the selection to keep the reference.", name, "${{ "+ref+" }}", in, strings.TrimSpace(ns))})
	return raw("${" + in + "}")
}

func ellipsis(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// generated is the template expression that made a variable, when the
// resource came from a bundled template that generates it (${{ secret() }}
// or an x-kild.generate value).
func (x *exporter) generated(owner string, r *domain.Resource, name string) (string, bool) {
	if r == nil || x.o.Catalog == nil {
		return "", false
	}
	m := specOf(r).Template
	if m == nil {
		return "", false
	}
	t := x.o.Catalog.Get(m.ID)
	svc := m.Service
	if t == nil || svc == "" {
		return "", false
	}
	envs, err := rawEnv(t, svc)
	if err != nil {
		return "", false
	}
	expr, ok := envs[name]
	if !ok {
		return "", false
	}
	refs := vars.Parse(expr)
	fn := slices.ContainsFunc(refs, func(r vars.Ref) bool { return r.Func != "" })
	gens := map[string]Generated{}
	for _, g := range t.Generate {
		gens[g.Name] = g
	}
	used := composeNames(expr)
	for _, u := range used {
		if _, ok := gens[u]; !ok {
			return "", false // it uses one of the template's inputs: not a generated value
		}
	}
	if !fn && len(used) == 0 {
		return "", false
	}
	for _, u := range used {
		x.addGenerated(t, u)
	}
	return expr, true
}

// addGenerated copies a generate entry (and those it is made from) into the export.
func (x *exporter) addGenerated(t *Template, name string) {
	if slices.ContainsFunc(x.generate, func(g Generated) bool { return g.Name == name }) {
		return
	}
	for _, g := range t.Generate {
		if g.Name != name {
			continue
		}
		if g.JWT != nil {
			x.addGenerated(t, g.JWT.Key)
		}
		if g.PublicOf != "" {
			x.addGenerated(t, g.PublicOf)
		}
		x.generate = append(x.generate, g)
		x.names[g.Name] = true
	}
}

var composeRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)|\$([A-Za-z_][A-Za-z0-9_]*)`)

// composeNames are the ${NAME} and $NAME a value interpolates (not $$ or ${{ }}).
func composeNames(s string) []string {
	var out []string
	for i := 0; i < len(s); i++ {
		if s[i] != '$' {
			continue
		}
		if strings.HasPrefix(s[i:], "$$") {
			i++
			continue
		}
		if strings.HasPrefix(s[i:], "${{") {
			if end := strings.Index(s[i:], "}}"); end > 0 {
				i += end + 1
			}
			continue
		}
		if m := composeRef.FindStringSubmatch(s[i:]); m != nil && strings.HasPrefix(s[i:], m[0]) {
			out = append(out, m[1]+m[2])
		}
	}
	return out
}

// rawEnv is a template service's environment as written, before interpolation.
func rawEnv(t *Template, key string) (map[string]string, error) {
	root, err := parseRoot([]byte(t.Source))
	if err != nil {
		return nil, err
	}
	sn := field(field(root, "services"), key)
	en := field(sn, "environment")
	if en == nil {
		return map[string]string{}, nil
	}
	var e envSpec
	if err := en.Decode(&e); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, v := range e.vars {
		out[v.Name] = v.Value
	}
	return out, nil
}

// file is a file mount as a Compose bind with its content (Coolify's form,
// which Render reads), or nil when it can't be carried.
func (x *exporter) file(id string, r *domain.Resource, f domain.FileMount) *yaml.Node {
	content, sealed, binary := f.Content, f.Sealed, f.Encoding == "base64"
	switch {
	case f.Variable != "":
		content, sealed, binary = "${{ "+f.Variable+" }}", false, false
	case f.Shared != "":
		sf, ok := x.doc.SharedFiles[f.Shared]
		if !ok {
			return nil
		}
		content, sealed, binary = sf.Content, sf.Sealed, sf.Encoding == "base64"
	}
	if binary {
		x.omit(ExportNote{Kind: "file_binary", ResourceID: id, Resource: r.Name, Key: f.Path,
			Detail: "The uploaded file " + f.Path + " is binary, and a template carries text only. Upload it again in " + r.Name + "'s Files tab after deploying."})
		return nil
	}
	fkey := id + "/file:" + f.Path
	var body *yaml.Node
	switch {
	case sealed:
		fi := x.finding(fkey, id, r.Name, f.Path, WhySealed, ChoiceInput, []string{ChoiceInput}, 0)
		body = raw("${" + x.input(fi, TypeSecret, true, "The content of "+f.Path+" (a secret file).") + "}")
	case f.Variable == "" && looksKey(content):
		fi := x.finding(fkey, id, r.Name, f.Path, WhyContent, ChoiceInput, []string{ChoiceInput, ChoiceKeep}, len(content))
		if fi.Choice == ChoiceKeep {
			body = x.secretAs(fi, content, "")
		} else {
			body = raw("${" + x.input(fi, TypeSecret, true, "The content of "+f.Path+".") + "}")
		}
	case f.Variable != "":
		body = raw(content)
	default:
		body = lit(content)
	}
	return mapping("type", str("bind"), "source", lit("./files"+f.Path), "target", lit(f.Path), "content", body)
}

var keyBlock = regexp.MustCompile(`-----BEGIN [A-Z ]*(PRIVATE KEY|SECRET)`)

// looksKey: a PEM private key, or a single random token.
func looksKey(s string) bool {
	return keyBlock.MatchString(s) || looksRandom(strings.TrimSpace(s))
}

// LooksSecret is web/src/templates/logic.ts looksSecret: a part of the name
// is one of words, or ends in a long one (MYSQLPASSWORD, not BYPASS).
func LooksSecret(name string, words []string) bool {
	parts := strings.FieldsFunc(strings.ToUpper(name), func(r rune) bool { return (r < 'A' || r > 'Z') && (r < '0' || r > '9') })
	for _, p := range parts {
		for _, w := range words {
			w = strings.ToUpper(strings.TrimSpace(w))
			if w != "" && (p == w || len(w) >= 6 && strings.HasSuffix(p, w)) {
				return true
			}
		}
	}
	return false
}

// looksRandom: a long token of letters and digits whose Shannon entropy is
// that of a generated value (gitleaks' 3.5 bits; 3.0 for hex, as detect-secrets).
func looksRandom(s string) bool {
	if len(s) < 16 || len(s) > 4096 || strings.ContainsAny(s, " \t\r\n") || strings.Contains(s, "://") || strings.Contains(s, "${{") || strings.HasPrefix(s, "/") {
		return false
	}
	var letters, digits bool
	hex := true
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9':
			digits = true
		case c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F':
			letters = true
		case c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z':
			letters, hex = true, false
		default:
			hex = false
		}
	}
	if !letters || !digits {
		return false
	}
	if hex {
		return entropy(s) >= 3.0
	}
	return entropy(s) >= 3.5
}

func entropy(s string) float64 {
	counts := map[rune]float64{}
	n := 0.0
	for _, c := range s {
		counts[c]++
		n++
	}
	h := 0.0
	for _, c := range counts {
		p := c / n
		h -= p * math.Log2(p)
	}
	return h
}

// secretExpr generates a value like v: the same length, hex stays hex.
func secretExpr(v string) string {
	n := min(max(len(v), 8), 4096)
	hex := v != ""
	for _, c := range strings.ToLower(v) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			hex = false
			break
		}
	}
	if hex {
		return fmt.Sprintf(`${{ secret(%d, "0123456789abcdef") }}`, n)
	}
	return fmt.Sprintf("${{ secret(%d) }}", n)
}

// composeEscape writes s so Compose interpolation reads it back as s: $ is
// doubled, except in ${{ … }} references, which interpolation keeps.
func composeEscape(s string) string {
	if !strings.Contains(s, "$") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '$' {
			b.WriteByte(s[i])
			continue
		}
		if strings.HasPrefix(s[i:], "${{") {
			if end := strings.Index(s[i+3:], "}}"); end >= 0 && !strings.Contains(s[i+3:i+3+end], "$") {
				b.WriteString(s[i : i+3+end+2])
				i += 3 + end + 1
				continue
			}
		}
		b.WriteString("$$")
	}
	return b.String()
}

// ---- volumes, buckets, metadata ----

func (x *exporter) volumes(svcs []string) *yaml.Node {
	out := mapping()
	done := map[string]bool{}
	for _, id := range svcs {
		for _, a := range x.doc.Resources[id].Volumes {
			k := x.keys[a.Volume]
			if k == "" || done[k] {
				continue
			}
			done[k] = true
			v := x.doc.Resources[a.Volume]
			ext := mapping()
			size := num(specOf(v).Config["sizeBytes"])
			if g, ok := x.doc.VolumeGroups[v.VolumeGroup]; ok && v.VolumeGroup != "" {
				size = float64(g.MaxBytes)
			}
			if size > 0 {
				add(ext, "size", str(strconv.FormatInt(int64(size), 10)))
			}
			if len(ext.Content) > 0 {
				add(out, k, mapping("x-kild", ext))
			} else {
				add(out, k, &yaml.Node{Kind: yaml.MappingNode, Style: yaml.FlowStyle})
			}
		}
	}
	if len(out.Content) == 0 {
		return nil
	}
	return out
}

func (x *exporter) meta(svcs, buckets []string) *yaml.Node {
	m := mapping("version", intNode(FormatVersion))
	title := strings.TrimSpace(x.o.Title)
	if title == "" {
		title = x.doc.Resources[svcs[0]].Name
	}
	id := strings.TrimSpace(x.o.ID)
	if id == "" {
		id = domain.Slugify(title)
	}
	if id == "" {
		id = "template"
	}
	add(m, "id", str(id))
	add(m, "title", str(title))
	if d := strings.TrimSpace(x.o.Description); d != "" {
		add(m, "description", str(d))
	}
	add(m, "category", str(firstOf(strings.TrimSpace(x.o.Category), "starter")))
	if ic := x.doc.Resources[svcs[0]].Icon; ic.Kind != "" && ic.Kind != domain.IconUpload {
		add(m, "icon", encode(ic))
	}
	if len(x.inputs) > 0 {
		add(m, "inputs", encode(x.inputs))
	}
	if len(x.generate) > 0 {
		add(m, "generate", encode(x.generate))
	}
	if len(buckets) > 0 {
		bn := mapping()
		for _, id := range buckets {
			r := x.doc.Resources[id]
			cfg := specOf(r).Config
			b := mapping("name", str(r.Name))
			if r.Icon.Kind != "" && r.Icon.Kind != domain.IconUpload {
				add(b, "icon", encode(r.Icon))
			}
			if pr, _ := cfg["publicRead"].(bool); pr {
				add(b, "publicRead", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "true"})
			}
			if mb := num(cfg["maxBytes"]); mb > 0 {
				add(b, "maxSize", str(strconv.FormatInt(int64(mb), 10)))
			}
			add(bn, x.keys[id], b)
		}
		add(m, "buckets", bn)
	}
	return m
}

// ---- YAML nodes ----

func mapping(kv ...any) *yaml.Node {
	n := &yaml.Node{Kind: yaml.MappingNode}
	for i := 0; i+1 < len(kv); i += 2 {
		add(n, kv[i].(string), kv[i+1].(*yaml.Node))
	}
	return n
}

func add(m *yaml.Node, k string, v *yaml.Node) {
	m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: k}, v)
}

func seq(items ...*yaml.Node) *yaml.Node {
	return &yaml.Node{Kind: yaml.SequenceNode, Content: items}
}

// str is a string written as it is (no Compose escaping): keys, kinds, ids.
func str(s string) *yaml.Node { return yscalar(s) }

// lit is a literal value: Compose interpolation must read it back unchanged.
func lit(s string) *yaml.Node { return yscalar(composeEscape(s)) }

// raw is a value that is already template syntax (${INPUT}, ${{ secret() }}).
func raw(s string) *yaml.Node { return yscalar(s) }

func intNode(i int) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(i)}
}

func yscalar(s string) *yaml.Node {
	n := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s}
	if strings.Contains(s, "\n") && !hasTrailingSpace(s) && !strings.ContainsAny(s, "\t\r") {
		n.Style = yaml.LiteralStyle // multi-line text as a block; the encoder quotes the rest as needed
	}
	return n
}

func hasTrailingSpace(s string) bool {
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimRight(l, " ") != l {
			return true
		}
	}
	return false
}

// encode is v as a YAML node through its JSON form (its json tags, empty
// fields left out), in block style with multi-line text as literal blocks.
func encode(v any) *yaml.Node {
	b, err := json.Marshal(v)
	if err != nil {
		return yscalar(fmt.Sprint(v))
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(b, &doc); err != nil || len(doc.Content) == 0 {
		return yscalar(string(b))
	}
	return blockStyle(doc.Content[0])
}

func blockStyle(n *yaml.Node) *yaml.Node {
	n.Style = 0
	if n.Kind == yaml.ScalarNode && n.Tag == "!!str" {
		n.Style = yscalar(n.Value).Style
	}
	if (n.Kind == yaml.MappingNode || n.Kind == yaml.SequenceNode) && len(n.Content) == 0 {
		n.Style = yaml.FlowStyle
	}
	for _, c := range n.Content {
		blockStyle(c)
	}
	return n
}

// escapeNode makes every string under n read back unchanged after Compose interpolation.
func escapeNode(n *yaml.Node) *yaml.Node {
	if n.Kind == yaml.ScalarNode && (n.Tag == "!!str" || n.Tag == "") {
		n.Value = composeEscape(n.Value)
	}
	for i, c := range n.Content {
		if n.Kind == yaml.MappingNode && i%2 == 0 {
			continue // keys stay
		}
		escapeNode(c)
	}
	return n
}
