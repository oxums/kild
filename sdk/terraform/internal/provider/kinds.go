package provider

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// The settings of every kind as Kild's own forms describe them. Written by
// KILD_UPDATE_TERRAFORM=1 go test ./core/api -run TestTerraformKinds.
//
//go:embed kinds.json
var kindsJSON []byte

// setting is one entry of a kind's settings that is an attribute of its own.
type setting struct{ attr, key string }

// kind is a resource of an environment's document.
type kind struct {
	kind, about string
	source      bool   // runs an image or a repository
	mounts      bool   // has volumes and files
	vars        bool   // has variables
	data        string // what deleting it loses
	sample      string
	settings    []setting
	config      map[string]schema.Attribute
}

var kinds = sync.OnceValue(func() []*kind {
	out := []*kind{
		{kind: "service", about: "A service: a container from an image or a repository.", source: true, mounts: true, vars: true, sample: `resource "kild_service" "api" {
  environment = kild_project.shop.environment_id
  key         = "api"
  repo        = "acme/api"
  replicas    = 2

  variables = {
    LOG_LEVEL    = "info"
    DATABASE_URL = "$${{ db.DATABASE_URL }}" # Kild fills it in; $$ keeps Terraform out of it
  }
  secrets         = { STRIPE_KEY = var.stripe_key } # never in the state
  secrets_version = 1                               # raise it when a secret changes

  volumes    = [{ volume = kild_volume.uploads.key, mount_path = "/data" }]
  depends_on = [kild_database.db] # a reference inside a text is no dependency for Terraform
}`},
		{kind: "function", about: "A function: code Kild starts when a request comes.", source: true, mounts: true, vars: true, sample: `resource "kild_function" "resize" {
  environment = kild_project.shop.environment_id
  key         = "resize"
  repo        = "acme/resize"
}`},
		{kind: "cron", about: "A cron job: a container that runs on a schedule and ends.", source: true, mounts: true, vars: true, sample: `resource "kild_cron" "report" {
  environment   = kild_project.shop.environment_id
  key           = "report"
  image         = "ghcr.io/acme/report:3"
  cron_schedule = "0 6 * * *"
}`},
		{kind: "static", about: "A static site, built from a repository and served without a container.", source: true, vars: true, sample: `resource "kild_static" "docs" {
  environment      = kild_project.shop.environment_id
  key              = "docs"
  repo             = "acme/docs"
  build_command    = "npm run build"
  output_directory = "dist"
}`},
		{kind: "database", about: "A database. Its data is on the volume you attach.", source: true, mounts: true, vars: true, data: "the database, with everything in it that is not on a volume of its own", sample: `resource "kild_volume" "db" {
  environment = kild_project.shop.environment_id
  key         = "db-data"
  size_bytes  = 10 * 1024 * 1024 * 1024
}

resource "kild_database" "db" {
  environment = kild_project.shop.environment_id
  key         = "db"
  template    = "postgres" # its image, variables and a generated password
  volumes     = [{ volume = kild_volume.db.key, mount_path = "/var/lib/postgresql/data" }]
}`},
		{kind: "volume", about: "A volume: disk space that outlives the services using it.", data: "every file on the volume", sample: `resource "kild_volume" "uploads" {
  environment = kild_project.shop.environment_id
  key         = "uploads"
  size_bytes  = 20 * 1024 * 1024 * 1024
}`},
		{kind: "bucket", about: "An S3 bucket on your server.", data: "every object in the bucket", sample: `resource "kild_bucket" "assets" {
  environment = kild_project.shop.environment_id
  key         = "assets"
  public_read = true
}`},
		{kind: "queue", about: "A message queue.", data: "every message in the queue", sample: `resource "kild_queue" "mail" {
  environment  = kild_project.shop.environment_id
  key          = "mail"
  max_attempts = 5
}`},
		{kind: "kv", about: "A key-value store.", data: "every key in the store", sample: `resource "kild_kv" "sessions" {
  environment = kild_project.shop.environment_id
  key         = "sessions"
  default_ttl = 86400
}`},
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(kindsJSON, &raw); err != nil {
		panic(err) // the file is part of the build
	}
	for _, k := range out {
		b := raw[k.kind]
		var same string
		if json.Unmarshal(b, &same) == nil {
			b = raw[same]
		}
		k.attrs(b)
	}
	return out
})

type prop struct {
	Type        any              `json:"type"`
	Title       string           `json:"title"`
	Description string           `json:"description"`
	Default     any              `json:"default"`
	Enum        []any            `json:"enum"`
	Minimum     *json.Number     `json:"minimum"`
	Maximum     *json.Number     `json:"maximum"`
	Items       *prop            `json:"items"`
	Properties  map[string]*prop `json:"properties"`
}

// notHere are settings that are the source, that count something ("Rotate
// tokens"), or that are only for Kild's own demo.
var notHere = []string{"image", "repo", "branch", "tokenGeneration", "simulateCrash", "simulateBuildFailure"}

// attrs makes attributes of the settings that are one value or a list of
// texts; the rest goes through settings. Kild's exporter has the same rule
// (TerraformAttrs in core/iac/terraform.go).
func (k *kind) attrs(raw json.RawMessage) {
	var s struct {
		Properties map[string]*prop `json:"properties"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		panic(err)
	}
	k.config = map[string]schema.Attribute{}
	for _, key := range slices.Sorted(maps.Keys(s.Properties)) {
		p := s.Properties[key]
		if slices.Contains(notHere, key) {
			continue
		}
		d := p.words()
		var a schema.Attribute
		switch p.Type {
		case "string":
			a = schema.StringAttribute{Optional: true, MarkdownDescription: d}
		case "boolean":
			a = schema.BoolAttribute{Optional: true, MarkdownDescription: d}
		case "integer":
			a = schema.Int64Attribute{Optional: true, MarkdownDescription: d}
		case "number":
			a = schema.NumberAttribute{Optional: true, MarkdownDescription: d}
		case "array":
			if p.Items == nil || p.Items.Type != "string" {
				continue
			}
			a = schema.ListAttribute{Optional: true, ElementType: types.StringType, MarkdownDescription: d}
		default:
			continue
		}
		k.settings = append(k.settings, setting{snake(key), key})
		k.config[snake(key)] = a
	}
}

func (p *prop) words() string {
	out := p.Title
	if p.Description != "" {
		out += ". " + p.Description
	}
	out = strings.TrimSuffix(strings.TrimSpace(out), ".") + "."
	if len(p.Enum) > 0 {
		var l []string
		for _, e := range p.Enum {
			l = append(l, fmt.Sprintf("`%v`", e))
		}
		out += " One of " + strings.Join(l, ", ") + "."
	}
	if p.Minimum != nil && p.Maximum != nil {
		out += fmt.Sprintf(" From %s to %s.", *p.Minimum, *p.Maximum)
	}
	if p.Default != nil && p.Default != "" {
		b, _ := json.Marshal(p.Default)
		out += " Default: `" + strings.Trim(string(b), `"`) + "`."
	}
	return out
}

func (k *kind) def() *def {
	keep := []planmodifier.String{stringplanmodifier.UseStateForUnknown()}
	a := map[string]schema.Attribute{
		"environment": schema.StringAttribute{Required: true, PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()}, MarkdownDescription: "The id of its environment (`env_…`), like `kild_project.shop.environment_id`. Another environment makes a new resource there."},
		"key":         schema.StringAttribute{Required: true, Validators: []validator.String{label{}}, MarkdownDescription: "Its key: other services reach it at `<key>.internal`. Can be changed: the resource stays and gets the new hostname."},
		"id":          schema.StringAttribute{Computed: true, PlanModifiers: keep, MarkdownDescription: "The id Kild gave it (`res_…`)."},
		"name":        schema.StringAttribute{Optional: true, MarkdownDescription: "Display name. Default: the key."},
		"group":       schema.StringAttribute{Optional: true, MarkdownDescription: "A label on the canvas."},
		"icon": schema.SingleNestedAttribute{Optional: true, MarkdownDescription: "Its icon.", Attributes: map[string]schema.Attribute{
			"kind":  schema.StringAttribute{Required: true, MarkdownDescription: "`emoji`, `lucide`, `svgl` or `upload`."},
			"value": schema.StringAttribute{Required: true, MarkdownDescription: "The emoji, or the icon's name."},
			"color": schema.StringAttribute{Optional: true, MarkdownDescription: "Its color, like `#7c5cff`."},
		}},
		"bindings": schema.MapAttribute{Optional: true, ElementType: types.StringType, MarkdownDescription: "What runs it, when that is not the usual: `{ backend = kild_component.gvisor.id }`, and for a function `{ runner = … }`. Default: inherited."},
		"settings": schema.DynamicAttribute{Optional: true, MarkdownDescription: "Every other setting, with the names of the [project file](https://github.com/oxums/kild/blob/master/docs/24-iac-file.md): `settings = { release = { strategy = \"canary\" } }`. Only what is written here is managed."},
		"timeouts": timeoutsAttr(),
	}
	if k.source {
		a["image"] = schema.StringAttribute{Optional: true, MarkdownDescription: "The container image. Set this or `repo`."}
		a["repo"] = schema.StringAttribute{Optional: true, MarkdownDescription: "The repository it is built from, like `acme/api` or a Git address."}
		a["branch"] = schema.StringAttribute{Optional: true, MarkdownDescription: "The branch. Default: the repository's own default."}
		a["hosts"] = schema.ListAttribute{Computed: true, ElementType: types.StringType, MarkdownDescription: "The public host names it has, generated ones too."}
	}
	if k.vars {
		a["variables"] = schema.MapAttribute{Optional: true, ElementType: types.StringType, MarkdownDescription: "Variables, in clear in the state. Write a reference as `$${{ db.DATABASE_URL }}`. Variables that are not here are left alone, so others can be set in the dashboard."}
		a["variable_scopes"] = schema.MapAttribute{Optional: true, ElementType: types.StringType, MarkdownDescription: "Variables and secrets that exist only while building (`build`) or only while running (`run`), by name. Default: both."}
		a["shared_variables"] = schema.SetAttribute{Optional: true, ElementType: types.StringType, MarkdownDescription: "The names of the environment's shared variables it gets."}
		a["secrets"] = schema.MapAttribute{Optional: true, WriteOnly: true, ElementType: types.StringType, MarkdownDescription: "Secret variables. Sent to Kild, which encrypts them, and never written to the plan or the state (needs Terraform or OpenTofu 1.11). `null` keeps the value Kild has; `$${{ secret(32) }}` makes one up once. A name taken out of here is deleted in Kild."}
		a["secrets_version"] = schema.Int64Attribute{Optional: true, MarkdownDescription: "Raise this number when a secret's value changes: Terraform cannot see that by itself. New names are sent without it."}
		a["secret_names"] = schema.SetAttribute{Computed: true, ElementType: types.StringType, MarkdownDescription: "The names in `secrets` that Kild has a value for."}
	}
	if k.mounts {
		a["volumes"] = schema.ListNestedAttribute{Optional: true, MarkdownDescription: "The volumes it uses.", NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
			"volume":     schema.StringAttribute{Required: true, MarkdownDescription: "The volume's key, like `kild_volume.data.key`."},
			"mount_path": schema.StringAttribute{Required: true, MarkdownDescription: "Where the service sees it."},
			"read_only":  schema.BoolAttribute{Optional: true, MarkdownDescription: "It can only be read there."},
		}}}
		a["files"] = schema.ListNestedAttribute{Optional: true, MarkdownDescription: "Single files put into the container.", NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
			"path":     schema.StringAttribute{Required: true, MarkdownDescription: "Where the service sees it."},
			"content":  schema.StringAttribute{Optional: true, MarkdownDescription: "What is in it, in clear in the state."},
			"secret":   schema.StringAttribute{Optional: true, MarkdownDescription: "Instead of `content`: the name in `secrets` that holds what is in it. It is encrypted and is not a variable."},
			"variable": schema.StringAttribute{Optional: true, MarkdownDescription: "Instead of `content`: the variable that holds what is in it."},
			"shared":   schema.StringAttribute{Optional: true, MarkdownDescription: "Instead of `content`: the name of a shared file of the environment."},
			"encoding": schema.StringAttribute{Optional: true, MarkdownDescription: "`base64` for content that is not text."},
			"template": schema.BoolAttribute{Optional: true, MarkdownDescription: "Fill in `$${{ … }}` references. Default: `true`."},
			"mode":     schema.Int64Attribute{Optional: true, MarkdownDescription: "Its permissions as a decimal number: `parseint(\"600\", 8)`."},
		}}}
	}
	if k.kind == "database" {
		a["template"] = schema.StringAttribute{Optional: true, MarkdownDescription: "Start from one of Kild's database templates, like `postgres`: its image, settings, variables and a generated password. Used once, when it is made; what you set yourself wins."}
	}
	if k.data != "" {
		a["allow_data_loss"] = schema.BoolAttribute{Optional: true, MarkdownDescription: "Allow Terraform to delete this, with " + k.data + ". Has to be applied before the step that deletes it. Default: `false`."}
	}
	maps.Copy(a, k.config)
	d := &def{name: k.kind, about: k.about, attrs: a, sample: k.sample, imports: "shop/production/" + map[bool]string{true: "db", false: "web"}[k.data != ""] + ", env_…/<key> or res_…",
		create: k.create, read: k.read, update: k.update, remove: k.remove, check: k.check, parse: k.parse}
	return d
}

// body is what the values say about the resource, as in the project file.
func (k *kind) body(m map[string]any) map[string]any {
	out, src, cfg := map[string]any{}, map[string]any{}, map[string]any{}
	for _, a := range []string{"name", "group", "icon", "bindings"} {
		if m[a] != nil {
			out[a] = clean(m[a])
		}
	}
	if m["shared_variables"] != nil {
		out["sharedVariables"] = anys(strs(m["shared_variables"]))
	}
	for _, a := range []string{"image", "repo", "branch"} {
		if m[a] != nil {
			src[a] = m[a]
		}
	}
	maps.Copy(cfg, obj(clean(m["settings"])))
	for _, s := range k.settings {
		if m[s.attr] != nil {
			cfg[s.key] = m[s.attr]
		}
	}
	spec := map[string]any{}
	if len(src) > 0 {
		spec["source"] = src
	}
	if len(cfg) > 0 {
		spec["config"] = cfg
	}
	if len(spec) > 0 {
		out["spec"] = spec
	}
	vars, scopes := map[string]any{}, obj(m["variable_scopes"])
	for n, v := range obj(m["variables"]) {
		if v != nil { // null is not written, and not the empty text
			vars[n] = map[string]any{"value": v}
		}
	}
	for _, n := range strs(m["secret_names"]) {
		vars[n] = map[string]any{"secret": true}
	}
	for n := range vars {
		if scopes[n] != nil {
			obj(vars[n])["scope"] = scopes[n]
		}
	}
	if len(vars) > 0 {
		out["variables"] = vars
	}
	if l, ok := m["volumes"].([]any); ok {
		mounts := []any{}
		for _, x := range l {
			v := obj(x)
			o := map[string]any{"volume": v["volume"], "mountPath": v["mount_path"]}
			if v["read_only"] == true {
				o["readOnly"] = true
			}
			mounts = append(mounts, o)
		}
		out["volumes"] = mounts
	}
	if l, ok := m["files"].([]any); ok {
		files := []any{}
		for _, x := range l {
			f := obj(clean(x))
			if s := f["secret"]; s != nil {
				delete(f, "secret")
				f["sealed"], f["fromEnv"] = true, s
			}
			files = append(files, f)
		}
		out["files"] = files
	}
	return out
}

// fileSecrets are the names in secrets that hold files.
func fileSecrets(m map[string]any) map[string]string { // path → name
	out := map[string]string{}
	l, _ := m["files"].([]any)
	for _, x := range l {
		if s := str(obj(x)["secret"]); s != "" {
			out[str(obj(x)["path"])] = s
		}
	}
	return out
}

// send is the request that brings the server from the state (nil: nothing) to
// the plan, and whether there is anything to send.
func (k *kind) send(o *op) (map[string]any, bool) {
	next := k.body(o.plan)
	secrets, given := map[string]any{}, obj(o.config["secrets"])
	resend := o.state == nil || !reflect.DeepEqual(o.state["secrets_version"], o.plan["secrets_version"])
	had := strs(o.state["secret_names"])
	for _, n := range strs(o.plan["secret_names"]) {
		if v := given[n]; v != nil && (resend || !slices.Contains(had, n)) {
			secrets[n] = v
		}
	}
	oldFiles := fileSecrets(o.state)
	for p, n := range fileSecrets(o.plan) {
		if v := given[n]; v != nil && (resend || oldFiles[p] != n) {
			secrets[n] = v
		}
	}
	files, _ := next["files"].([]any)
	for _, f := range files {
		if n := obj(f)["fromEnv"]; n != nil && secrets[str(n)] == nil {
			delete(obj(f), "fromEnv") // keeps what Kild has
		}
	}
	out := map[string]any{"deploy": o.c.deploy, "managedBy": "terraform"}
	if len(secrets) > 0 {
		out["secrets"] = secrets
	}
	if o.state == nil {
		next["kind"] = k.kind
		out["resource"] = next
		return out, true
	}
	prior := k.body(o.state)
	pf, _ := prior["files"].([]any)
	for _, f := range pf {
		delete(obj(f), "fromEnv")
	}
	changed := len(secrets) > 0 || !reflect.DeepEqual(plain(prior), plain(next))
	patch := patchOf(shared(prior), shared(next))
	for _, at := range []map[string]any{obj(patch["spec"]), patch} {
		for _, n := range []string{"source", "config", "spec", "variables", "bindings"} {
			if m, ok := at[n].(map[string]any); ok && len(m) == 0 {
				delete(at, n)
			}
		}
	}
	for _, v := range obj(patch["variables"]) {
		m := obj(v)
		if m == nil {
			continue
		}
		if m["secret"] == true { // from one to the other leaves nothing of the first behind
			m["value"] = nil
		} else if m["value"] != nil {
			m["secret"] = nil
		}
	}
	out["resource"] = patch
	if o.plan["key"] != o.state["key"] {
		out["key"], changed = o.plan["key"], true
	}
	return out, changed
}

// shared makes the parts that others may write to as well present, so that
// taking all of mine away never takes theirs.
func shared(body map[string]any) map[string]any {
	part := func(m map[string]any, name string) map[string]any {
		if m[name] == nil {
			m[name] = map[string]any{}
		}
		return obj(m[name])
	}
	part(body, "variables")
	part(body, "bindings")
	spec := part(body, "spec")
	part(spec, "source")
	part(spec, "config")
	return body
}

func (k *kind) path(env, key any) string {
	return "/v1/environments/" + url.PathEscape(str(env)) + "/iac/resources/" + url.PathEscape(str(key))
}

// change sends a request made by send.
func (k *kind) change(ctx context.Context, o *op, body map[string]any, dry bool) (*result, error) {
	if dry {
		body["dryRun"] = true
	}
	r := &result{}
	if o.state == nil {
		if err := k.fill(ctx, o, body); err != nil {
			return nil, err
		}
		return r, o.c.do(ctx, http.MethodPut, k.path(o.plan["environment"], o.plan["key"]), body, r, "If-None-Match: *")
	}
	return r, o.c.do(ctx, http.MethodPatch, k.path(o.state["environment"], o.state["key"]), body, r)
}

// fill puts a database template under what is written.
func (k *kind) fill(ctx context.Context, o *op, body map[string]any) error {
	id := str(o.plan["template"])
	if id == "" {
		return nil
	}
	t, err := o.c.template(ctx, id)
	if err != nil {
		return err
	}
	res := obj(body["resource"])
	if len(t.Volumes) > 0 && o.plan["volumes"] == nil {
		v, key := t.Volumes[0], str(o.plan["key"])
		return &apiError{Title: key + " has nowhere to keep its data", Detail: fmt.Sprintf("The template %s keeps its data at %s, and no volume is attached there: without one the data is gone after the next deployment. Add this, and volumes = [{ volume = kild_volume.%s.key, mount_path = %q }] to kild_database.\n\nresource \"kild_volume\" %q {\n  environment = %q\n  key         = %q\n}\n\nTo do without a volume on purpose, set volumes = [].",
			id, v.MountPath, strings.ReplaceAll(key, "-", "_"), v.MountPath, strings.ReplaceAll(key, "-", "_"), str(o.plan["environment"]), key+"-"+v.Name)}
	}
	base := map[string]any{"spec": map[string]any{"config": t.Config, "template": t.Meta}, "variables": t.Variables}
	if t.Icon != nil {
		base["icon"] = t.Icon
	}
	spec := obj(res["spec"])
	if len(obj(spec["source"])) == 0 {
		obj(base["spec"])["source"] = map[string]any{"image": t.Image}
	}
	body["resource"] = under(plain(base), plain(res))
	return nil
}

// under is b over a.
func under(a, b any) any {
	am, aok := a.(map[string]any)
	bm, bok := b.(map[string]any)
	if !aok || !bok {
		if b == nil {
			return a
		}
		return b
	}
	out := maps.Clone(am)
	for k, v := range bm {
		out[k] = under(am[k], v)
	}
	return out
}

func hostsOf(resource map[string]any) []any {
	out := []any{}
	l, _ := obj(obj(resource["spec"])["config"])["domains"].([]any)
	for _, d := range l {
		if m := obj(d); str(m["host"]) != "" && m["kind"] != "tcp" && m["kind"] != "udp" {
			out = append(out, m["host"])
		}
	}
	return out
}

// done takes over what only the answer knows.
func (k *kind) done(o *op, r *result) {
	if r.State == nil {
		return
	}
	o.set["id"] = r.State.ID
	if _, open := o.plan["hosts"].(unknown); k.source && open {
		o.set["hosts"] = hostsOf(r.State.Resource)
	}
}

func (o *op) notices(what string, r *result) {
	for _, w := range r.Warnings {
		o.warn("Kild: "+what, w)
	}
}

func (k *kind) create(ctx context.Context, o *op) error {
	env, key := str(o.plan["environment"]), str(o.plan["key"])
	body, _ := k.send(o)
	defer o.c.forget(env)
	r, err := k.change(ctx, o, body, false)
	if isCode(err, "already_exists") {
		return k.exists(o, err)
	}
	if err != nil {
		return err
	}
	k.done(o, r)
	o.notices(key, r)
	return o.c.follow(ctx, o, env, key, r)
}

func (k *kind) exists(o *op, err error) error {
	env, key := str(o.plan["environment"]), str(o.plan["key"])
	e := err.(*apiError) //nolint:errorlint // isCode found it
	return &apiError{Code: e.Code, Title: key + " already exists", Detail: fmt.Sprintf("%s\nTo manage the one that is there:\n  terraform import kild_%s.<its name> %s/%s\nIf an earlier apply made it and its deployment failed, take the mark away that makes Terraform replace it:\n  terraform untaint kild_%s.<its name>", e.Detail, k.kind, env, key, k.kind)}
}

func (k *kind) update(ctx context.Context, o *op) error {
	env, key := str(o.plan["environment"]), str(o.plan["key"])
	body, changed := k.send(o)
	if !changed { // allow_data_loss, timeouts: Terraform's own business
		if _, open := o.plan["hosts"].(unknown); open {
			o.set["hosts"] = o.state["hosts"]
		}
		return nil
	}
	defer o.c.forget(env)
	r, err := k.change(ctx, o, body, false)
	if err != nil {
		return err
	}
	k.done(o, r)
	o.notices(key, r)
	return o.c.follow(ctx, o, env, key, r)
}

func (k *kind) guard(o *op, how string) error {
	if k.data == "" || o.state["allow_data_loss"] == true {
		return nil
	}
	key := str(o.state["key"])
	return &apiError{Title: "Data would be lost", Detail: fmt.Sprintf("%s kild_%s %q, and with it %s. Nothing was deleted.\nTo allow that, set allow_data_loss = true on it and apply, then do this again. To stop managing it and keep it, remove it from the state:\n  terraform state rm kild_%s.<its name>\nIf it is marked as tainted, take the mark away instead:\n  terraform untaint kild_%s.<its name>", how, k.kind, key, k.data, k.kind, k.kind)}
}

func (k *kind) remove(ctx context.Context, o *op) error {
	if err := k.guard(o, "This would delete"); err != nil {
		return err
	}
	env, key := str(o.state["environment"]), str(o.state["key"])
	defer o.c.forget(env)
	r := &result{}
	if err := o.c.do(ctx, http.MethodDelete, fmt.Sprintf("%s?confirmDestructive=true&deploy=%t", k.path(env, key), o.c.deploy), nil, r); err != nil {
		return err
	}
	o.notices(key, r)
	return nil
}

func (k *kind) read(ctx context.Context, o *op) error {
	env, err := o.c.environment(ctx, str(o.state["environment"]))
	if isGone(err) {
		o.lost("The environment of "+str(o.state["key"]), str(o.state["environment"]))
		return errGone
	}
	if err != nil {
		return err
	}
	i := slices.IndexFunc(env.Resources, func(s state) bool {
		if o.importing {
			return s.Key == o.state["key"]
		}
		return s.ID == o.state["id"] // its key may have changed
	})
	if i < 0 {
		return errGone
	}
	s := env.Resources[i]
	if kk := str(s.Resource["kind"]); kk != k.kind {
		return &apiError{Title: "Another kind of resource", Detail: fmt.Sprintf("%s is a %s, not a %s. Use kild_%s.", s.Key, kk, k.kind, kk)}
	}
	k.observe(o, s)
	return nil
}

// observe takes over what the server says about the values that are managed:
// those in the state, and after an import all of them.
func (k *kind) observe(o *op, s state) {
	all, r := o.importing, s.Resource
	see := func(attr string, server any) {
		mine := o.state[attr]
		if mine == nil && !all || mine != nil && contained(mine, server) {
			return
		}
		o.set[attr] = server
	}
	o.set["id"], o.set["key"] = s.ID, s.Key
	if all && r["name"] == s.Key {
		r = maps.Clone(r)
		delete(r, "name") // the default, which nobody writes down
	}
	spec := obj(r["spec"])
	src, cfg := obj(spec["source"]), obj(spec["config"])
	for _, a := range []string{"name", "group", "icon"} {
		see(a, r[a])
	}
	if k.source {
		for _, a := range []string{"image", "repo", "branch"} {
			see(a, src[a])
		}
		o.set["hosts"] = hostsOf(r)
	}
	bindings := pick(obj(r["bindings"]), obj(o.state["bindings"]), all)
	delete(bindings, "volumeDriver") // Kild keeps it by itself: which driver has a volume's data
	see("bindings", some(bindings))
	own := map[string]bool{}
	for _, st := range k.settings {
		own[st.key] = true
		see(st.attr, cfg[st.key])
	}
	rest := map[string]any{}
	for key, v := range cfg {
		if !own[key] && !(all && slices.Contains(notHere, key)) {
			rest[key] = v
		}
	}
	if l, ok := rest["domains"].([]any); ok {
		mine, _ := obj(o.state["settings"])["domains"].([]any)
		rest["domains"] = spelled(l, mine)
	}
	see("settings", some(pick(rest, obj(o.state["settings"]), all)))
	if k.vars {
		k.observeVars(o, r, all, see)
	}
	if !k.mounts {
		return
	}
	if l, ok := r["volumes"].([]any); ok || o.state["volumes"] != nil {
		out := []any{}
		for _, x := range l {
			v := obj(x)
			m := map[string]any{"volume": v["volume"], "mount_path": v["mountPath"]}
			if v["readOnly"] == true {
				m["read_only"] = true
			}
			out = append(out, m)
		}
		if mine, _ := o.state["volumes"].([]any); all || o.state["volumes"] != nil && !sameMounts(mine, out) {
			o.set["volumes"] = out
		}
	}
	if l, ok := r["files"].([]any); ok || o.state["files"] != nil {
		names, out := fileSecrets(o.state), []any{}
		for _, x := range l {
			f := maps.Clone(obj(x))
			if f["sealed"] == true {
				if f["secret"] = names[str(f["path"])]; f["secret"] == "" {
					f["secret"] = fileSecret(str(f["path"]))
				}
			}
			out = append(out, f)
		}
		mine, _ := o.state["files"].([]any)
		if len(mine) == len(out) {
			for i := range mine { // /etc//a is /etc/a
				if p := str(obj(mine[i])["path"]); path.Clean(p) == obj(out[i])["path"] {
					obj(out[i])["path"] = p
				}
			}
		}
		see("files", out)
	}
}

// spelled is domains with the host names as mine has them: Kild keeps
// Shop.Example.com as shop.example.com.
func spelled(domains, mine []any) []any {
	out := slices.Clone(domains)
	for i := range min(len(out), len(mine)) {
		if h := str(obj(mine[i])["host"]); h != "" && canonHost(h) == obj(out[i])["host"] {
			d := maps.Clone(obj(out[i])) // others read the server's
			d["host"], out[i] = h, d
		}
	}
	return out
}

func sameMounts(a, b []any) bool {
	norm := func(l []any) any {
		out := make([]any, len(l))
		for i := range l {
			m := maps.Clone(obj(l[i]))
			if m["read_only"] != true {
				delete(m, "read_only")
			}
			m["mount_path"] = path.Clean(str(m["mount_path"]))
			out[i] = m
		}
		return out
	}
	return reflect.DeepEqual(norm(a), norm(b))
}

func (k *kind) observeVars(o *op, r map[string]any, all bool, see func(string, any)) {
	plainVars, scopes, secrets := map[string]any{}, map[string]any{}, []string{}
	for n, v := range obj(r["variables"]) {
		m := obj(v)
		if m == nil {
			m = map[string]any{"value": v}
		}
		if m["scope"] != nil {
			scopes[n] = m["scope"]
		}
		if m["secret"] == true {
			secrets = append(secrets, n)
		} else {
			plainVars[n] = str(m["value"])
		}
	}
	mine := strs(o.state["secret_names"])
	if !all {
		secrets = slices.DeleteFunc(secrets, func(n string) bool { return !slices.Contains(mine, n) })
	}
	slices.Sort(secrets)
	if all || !slices.Equal(mine, secrets) {
		o.set["secret_names"] = anys(secrets)
	}
	see("variables", some(pick(plainVars, obj(o.state["variables"]), all)))
	see("variable_scopes", some(pick(scopes, obj(o.state["variable_scopes"]), all)))
	if sv := r["sharedVariables"]; !slices.Equal(strs(o.state["shared_variables"]), strs(sv)) && (all || o.state["shared_variables"] != nil) {
		o.set["shared_variables"] = anys(strs(sv))
	}
}

// pick is what the server says about the names I have, or about all of them.
func pick(server, mine map[string]any, all bool) map[string]any {
	if all {
		return maps.Clone(server)
	}
	out := map[string]any{}
	for n, v := range mine {
		if x, ok := server[n]; ok {
			if nested := obj(v); nested != nil && obj(x) != nil {
				x = pick(obj(x), nested, false)
			}
			out[n] = x
		}
	}
	return out
}

func some(m map[string]any) any {
	if len(m) == 0 {
		return nil
	}
	return m
}

var notName = regexp.MustCompile(`[^A-Z0-9]+`)

// fileSecret is the name an imported secret file gets in secrets, the same as in Kild's export.
func fileSecret(path string) string {
	return "FILE_" + strings.Trim(notName.ReplaceAllString(strings.ToUpper(path), "_"), "_")
}

// looksSecret are names of variables whose value should not be in a state file.
var looksSecret = regexp.MustCompile(`(?i)(PASSWORD|PASSWD|SECRET|TOKEN|PRIVATE_KEY|API_?KEY|ACCESS_KEY)$`)

func (k *kind) check(ctx context.Context, o *op) error {
	if o.plan == nil {
		return k.guard(o, "This plan deletes")
	}
	env, key := str(o.plan["environment"]), str(o.plan["key"])
	replace := o.state != nil && o.plan["environment"] != o.state["environment"]
	if replace {
		if err := k.guard(o, "Another environment makes a new resource there. This plan deletes"); err != nil {
			return err
		}
	}
	if o.state != nil && o.plan["template"] != nil && o.state["template"] != nil && o.plan["template"] != o.state["template"] {
		return &apiError{Title: "The template of a database cannot change", Detail: fmt.Sprintf("%s was made from %v. A template is used once; change image and variables instead, or make another database and move the data.", key, o.state["template"])}
	}
	if err := k.ownNames(o); err != nil {
		return err
	}
	if err := k.scoped(o); err != nil {
		return err
	}
	if k.vars {
		k.planSecrets(o)
	}
	if k.source { // unknown when they may change
		_, open := o.plan["settings"].(unknown)
		if !open && o.state != nil && !replace && reflect.DeepEqual(clean(obj(o.plan["settings"])["domains"]), clean(obj(o.state["settings"])["domains"])) {
			o.set["hosts"] = o.state["hosts"]
		} else {
			o.set["hosts"] = unknown{}
		}
	}
	if env != "" && key != "" && o.c != nil {
		o.c.plan(env, key)
		if n := str(o.plan["name"]); n != "" {
			o.c.plan(env, n)
		}
	}
	if o.c == nil || replace {
		return nil
	}
	return k.dryRun(ctx, o, env, key)
}

// ownNames refuses in settings what is an attribute.
func (k *kind) ownNames(o *op) error {
	s := obj(o.config["settings"])
	for _, st := range k.settings {
		if s[st.key] != nil {
			return &apiError{Title: "A setting with a place of its own", Detail: fmt.Sprintf("settings has %s of %v. Write it as %s = … next to settings.", st.key, o.plan["key"], st.attr)}
		}
	}
	if d := o.config["settings"]; d != nil && s == nil && !hasUnknown(d) {
		return &apiError{Title: "settings is not an object", Detail: "Write it as settings = { name = value }."}
	}
	return nil
}

// scoped refuses a scope for a variable that is not there, and a name that is
// a variable and a secret at once: Kild has no place for either.
func (k *kind) scoped(o *op) error {
	vars, secrets := o.config["variables"], o.config["secrets"]
	if _, open := vars.(unknown); open {
		return nil
	}
	if _, open := secrets.(unknown); open {
		return nil
	}
	files := slices.Collect(maps.Values(fileSecrets(o.config)))
	for _, n := range slices.Sorted(maps.Keys(obj(secrets))) {
		if obj(vars)[n] != nil && !slices.Contains(files, n) && !namesOpen(o.config["files"]) {
			return &apiError{Title: "A variable and a secret at once", Detail: fmt.Sprintf("%v has %s in variables and in secrets. Take it out of variables, where its value is in the state in clear, or out of secrets.", o.plan["key"], n)}
		}
	}
	for _, n := range slices.Sorted(maps.Keys(obj(o.config["variable_scopes"]))) {
		if _, secret := obj(secrets)[n]; obj(vars)[n] == nil && !secret {
			return &apiError{Title: "A scope without a variable", Detail: fmt.Sprintf("variable_scopes of %v has %s, which is in neither variables nor secrets. Correct the name, or take it out.", o.plan["key"], n)}
		}
	}
	return nil
}

// planSecrets plans the names of the secrets, which is all a plan may show of them.
func (k *kind) planSecrets(o *op) {
	cfg := o.config["secrets"]
	if _, open := cfg.(unknown); open || namesOpen(o.plan["files"]) {
		o.set["secret_names"] = unknown{}
		return
	}
	files := map[string]bool{}
	for _, n := range fileSecrets(o.plan) {
		files[n] = true
	}
	names := []string{}
	for n := range obj(cfg) {
		if !files[n] {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	o.set["secret_names"], o.plan["secret_names"] = anys(names), anys(names)
	gone := strs(o.state["secret_names"])
	gone = slices.DeleteFunc(gone, func(n string) bool { return slices.Contains(names, n) || obj(o.plan["variables"])[n] != nil })
	if len(gone) > 0 {
		o.warn("Secrets will be deleted", fmt.Sprintf("secrets of %v does not have %s, so applying this deletes them in Kild, and their values cannot be read back. To keep one, write its name with null: secrets = { %s = null }", o.plan["key"], strings.Join(gone, ", "), gone[0]))
	}
	for _, n := range slices.Sorted(maps.Keys(obj(o.plan["variables"]))) {
		v := str(obj(o.plan["variables"])[n])
		if looksSecret.MatchString(n) && v != "" && !strings.Contains(v, "${{") {
			o.warn(n+" is stored in clear", fmt.Sprintf("variables of %v has %s, and variables are written to the plan and the state as they are. Move it to secrets if nobody else should read it.", o.plan["key"], n))
		}
	}
}

// namesOpen: it is not known yet which secrets hold files, so neither is which
// ones are variables. Terraform plans again during the apply and refuses a plan
// that says something else than the first one.
func namesOpen(files any) bool {
	l, _ := files.([]any)
	return files == unknown{} || slices.ContainsFunc(l, func(f any) bool { return f == unknown{} || obj(f)["secret"] == unknown{} })
}

// dryRun asks the server what the change would do, so that a wrong setting
// fails while planning, with the text the dashboard shows.
func (k *kind) dryRun(ctx context.Context, o *op, env, key string) error {
	for _, m := range []map[string]any{o.plan, o.config} {
		for a, v := range m {
			if (a != "id" && a != "hosts") && hasUnknown(v) {
				return nil // known only during the apply
			}
		}
	}
	body, changed := k.send(o)
	if !changed {
		return nil
	}
	r, err := k.change(ctx, o, body, true)
	if isCode(err, "already_exists") { // a tainted one is planned as if it were not there
		e := k.exists(o, err).(*apiError) //nolint:errorlint // made there
		o.warn(e.Title, e.Detail)
		return nil
	}
	if isCode(err, "domain_taken", "port_taken") {
		moving(o, err)
		return nil
	}
	if err != nil {
		return err
	}
	o.foretell(ctx, env, key, r)
	return nil
}

// foretell says while planning what the server answered to a dry run.
func (o *op) foretell(ctx context.Context, env, what string, r *result) {
	o.notices(what, r)
	for _, m := range r.Missing {
		name := m.Name
		switch {
		case m.Kind == "sharedVariable" || strings.HasPrefix(strings.ToLower(name), "shared."):
			name = "shared/" + strings.TrimPrefix(strings.TrimPrefix(name, "shared."), "SHARED.")
		case m.Kind == "reference":
			name, _, _ = strings.Cut(name, ".")
		}
		if !o.c.planned(env, name) {
			o.warn(what+" names something that is not there yet", m.Message+" If this configuration makes it, add that resource to depends_on, or the apply can fail: Terraform does not see a reference inside a text.")
		}
	}
	if a := r.Approval; a != nil && o.c.first("approval/"+env) {
		o.warn("Changes here need an approval", fmt.Sprintf("Applying this asks for it and stops. %s can approve it under Change requests: %s\nThen apply again.", a.Who, a.URL))
	}
	if e, err := o.c.environment(ctx, env); err == nil && e.fileManages() && o.c.first("file/"+env) {
		o.warn("A project file manages this environment too", "It was last changed with kild apply on "+e.ProjectFile.Format(time.RFC1123)+". The next kild apply deletes what the file does not list, and that is everything Terraform makes. Keep each environment in one of the two: leave it out of the file, or run kild pull and commit.")
	}
}

// moving: a domain or a public port that another service still has while planning
// is free by the time of the apply when Terraform takes it away there first.
func moving(o *op, err error) {
	e := err.(*apiError) //nolint:errorlint // isCode found it
	o.warn(e.Title, e.Detail+"\nIf this apply takes it away there, that is fine. Else it fails here.")
}

func (k *kind) parse(ctx context.Context, c *client, id string) (map[string]any, error) {
	parts := strings.Split(id, "/")
	switch {
	case len(parts) == 2 && strings.HasPrefix(parts[0], "env_"):
		return map[string]any{"environment": parts[0], "key": parts[1]}, nil
	case len(parts) == 3:
		env, err := c.findEnvironment(ctx, parts[0], parts[1])
		if err != nil {
			return nil, err
		}
		return map[string]any{"environment": env.ID, "key": parts[2]}, nil
	case len(parts) == 1 && strings.HasPrefix(id, "res_"):
		envs, err := c.allEnvironments(ctx)
		if err != nil {
			return nil, err
		}
		for _, e := range envs {
			env, err := c.environment(ctx, e.ID)
			if isGone(err) || isCode(err, "forbidden") {
				continue
			}
			if err != nil {
				return nil, err
			}
			for _, s := range env.Resources {
				if s.ID == id {
					return map[string]any{"environment": e.ID, "key": s.Key}, nil
				}
			}
		}
		return nil, &apiError{Title: "Nothing to import", Detail: "No environment that this token can read has a resource " + id + "."}
	}
	return nil, &apiError{Title: "Not an import id", Detail: fmt.Sprintf("%q is not an import id of kild_%s. Write project/environment/key, like shop/production/web, or env_…/web, or res_….", id, k.kind)}
}
