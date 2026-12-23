package provider

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// def is one resource: its attributes and what it does with plain values.
type def struct {
	name  string // after kild_
	about string // the first line of its page
	attrs map[string]schema.Attribute
	// sample is an example for the documentation, and imports what an import id looks like.
	sample, imports string

	create func(context.Context, *op) error
	read   func(context.Context, *op) error // errGone: it is not there any more
	update func(context.Context, *op) error
	remove func(context.Context, *op) error
	// check runs while planning a change (op.plan set) or a removal (op.plan nil).
	check func(context.Context, *op) error
	// parse gives the attributes that an import id names.
	parse func(context.Context, *client, string) (map[string]any, error)
}

// op is one call of one of these. Values are as fromTF makes them.
type op struct {
	c                   *client
	plan, state, config map[string]any
	set                 map[string]any // attributes to write back
	diags               *diag.Diagnostics
	importing           bool // read: nothing but what the import id named is known
}

func (o *op) warn(title, detail string) { o.diags.AddWarning(title, detail) }

var errGone = errors.New("gone")

// lost says once what an empty state could mean: Kild does not tell those who
// may not see something that it is there.
func (o *op) lost(what, id string) {
	if o.c.first("lost/" + id) {
		o.warn(what+" is gone", fmt.Sprintf("%s has no %s that this token can see, so Terraform would make it and everything in it anew. If it should be there, do not apply: check that KILD_URL is the right server and that the owner of the token still has access.", o.c.base, id))
	}
}

type res struct {
	*def
	c *client
}

var _ interface {
	resource.ResourceWithConfigure
	resource.ResourceWithImportState
	resource.ResourceWithModifyPlan
} = (*res)(nil)

func (r *res) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = "kild_" + r.name
}

func (r *res) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{MarkdownDescription: r.about, Attributes: r.attrs}
}

func (r *res) Configure(_ context.Context, req resource.ConfigureRequest, _ *resource.ConfigureResponse) {
	r.c, _ = req.ProviderData.(*client)
}

const (
	writeTime  = 20 * time.Minute
	deleteTime = 10 * time.Minute
)

// limit is the time this resource's timeouts give a step.
func limit(ctx context.Context, vals map[string]any, step string, def time.Duration) (context.Context, context.CancelFunc) {
	if d, err := time.ParseDuration(str(obj(vals["timeouts"])[step])); err == nil && d > 0 {
		def = d
	}
	return context.WithTimeout(ctx, def)
}

func fail(d *diag.Diagnostics, err error) {
	var e *apiError
	if errors.As(err, &e) {
		d.AddError(e.Title, e.Detail)
		return
	}
	d.AddError("Kild", err.Error())
}

// finish makes the state after a write: the plan, and what only the server knew.
func finish(raw tftypes.Value, set map[string]any) (tftypes.Value, error) {
	all := map[string]any{}
	for k, v := range fromTFMap(raw) {
		if _, ok := v.(unknown); ok {
			all[k] = nil // Terraform wants every value known once it is made
		}
	}
	for k, v := range set {
		all[k] = v
	}
	return with(raw, all)
}

func (r *res) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	o := &op{c: r.c, plan: fromTFMap(req.Plan.Raw), config: fromTFMap(req.Config.Raw), set: map[string]any{}, diags: &resp.Diagnostics}
	ctx, cancel := limit(ctx, o.plan, "create", writeTime)
	defer cancel()
	err := r.create(ctx, o)
	if isCode(err, "deploy_failed") {
		e := err.(*apiError) //nolint:errorlint // isCode found it
		e.Detail += fmt.Sprintf("\n\nIt is made, but Terraform marks it as tainted and would delete it and make it again. To keep it, correct what is wrong and run this before the next apply:\n  terraform untaint kild_%s.<its name>", r.name)
	}
	if err != nil {
		fail(&resp.Diagnostics, err)
	}
	if _, made := o.set["id"]; !made {
		return
	}
	// Also when its deployment failed: it is there, and must not be lost.
	raw, err := finish(req.Plan.Raw, o.set)
	if err != nil {
		fail(&resp.Diagnostics, err)
		return
	}
	resp.State.Raw = raw
}

func (r *res) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	o := &op{c: r.c, state: fromTFMap(req.State.Raw), set: map[string]any{}, diags: &resp.Diagnostics}
	o.importing = o.state["id"] == nil
	if r.c == nil && !o.importing {
		return // Configure warned; the state stays as it is
	}
	switch err := r.read(ctx, o); {
	case errors.Is(err, errGone) && o.importing:
		resp.Diagnostics.AddError("Nothing to import", "There is no "+strings.TrimSpace(strings.ReplaceAll(r.name, "_", " ")+" "+firstOf(o.state, "host", "key", "name"))+" there. An import id looks like this: "+r.imports)
	case errors.Is(err, errGone):
		if r.name == "project" || r.name == "environment" {
			o.lost(strings.ToUpper(r.name[:1])+r.name[1:]+" "+str(o.state["name"]), str(o.state["id"]))
		}
		resp.State.RemoveResource(ctx)
	case err != nil:
		fail(&resp.Diagnostics, err)
	default:
		raw, err := with(req.State.Raw, o.set)
		if err != nil {
			fail(&resp.Diagnostics, err)
			return
		}
		resp.State.Raw = raw
	}
}

func (r *res) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	o := &op{c: r.c, plan: fromTFMap(req.Plan.Raw), state: fromTFMap(req.State.Raw), config: fromTFMap(req.Config.Raw), set: map[string]any{}, diags: &resp.Diagnostics}
	ctx, cancel := limit(ctx, o.plan, "update", writeTime)
	defer cancel()
	if err := r.update(ctx, o); err != nil {
		fail(&resp.Diagnostics, err)
		if !isCode(err, "deploy_failed") { // nothing was changed: the state stays as it was
			return
		}
	}
	raw, err := finish(req.Plan.Raw, o.set)
	if err != nil {
		fail(&resp.Diagnostics, err)
		return
	}
	resp.State.Raw = raw
}

func (r *res) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	o := &op{c: r.c, state: fromTFMap(req.State.Raw), set: map[string]any{}, diags: &resp.Diagnostics}
	ctx, cancel := limit(ctx, o.state, "delete", deleteTime)
	defer cancel()
	if err := r.remove(ctx, o); err != nil && !isGone(err) {
		fail(&resp.Diagnostics, err)
	}
}

func (r *res) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if r.check == nil {
		return
	}
	o := &op{c: r.c, plan: fromTFMap(req.Plan.Raw), state: fromTFMap(req.State.Raw), config: fromTFMap(req.Config.Raw), set: map[string]any{}, diags: &resp.Diagnostics}
	if err := r.check(ctx, o); err != nil {
		fail(&resp.Diagnostics, err)
		return
	}
	if o.plan != nil && len(o.set) > 0 {
		raw, err := with(resp.Plan.Raw, o.set)
		if err != nil {
			fail(&resp.Diagnostics, err)
			return
		}
		resp.Plan.Raw = raw
	}
}

func (r *res) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	set, err := r.parse(ctx, r.c, req.ID)
	if err != nil {
		fail(&resp.Diagnostics, err)
		return
	}
	raw, err := with(resp.State.Raw, set)
	if err != nil {
		fail(&resp.Diagnostics, err)
		return
	}
	resp.State.Raw = raw
}

// firstOf is the first of these that is known.
func firstOf(m map[string]any, attrs ...string) string {
	for _, a := range attrs {
		if s := str(m[a]); s != "" {
			return s
		}
	}
	return ""
}

func timeoutsAttr() schema.Attribute {
	d := func(what, def string) schema.Attribute {
		return schema.StringAttribute{Optional: true, Validators: []validator.String{duration{}}, MarkdownDescription: what + " Default: `" + def + "`."}
	}
	return schema.SingleNestedAttribute{Optional: true, MarkdownDescription: "How long each step may take, deployment included, like `30m`.", Attributes: map[string]schema.Attribute{
		"create": d("Making it.", "20m"), "update": d("Changing it.", "20m"), "delete": d("Deleting it.", "10m"),
	}}
}

type duration struct{}

func (duration) Description(context.Context) string               { return "a time like 90s, 30m or 1h30m" }
func (d duration) MarkdownDescription(ctx context.Context) string { return d.Description(ctx) }
func (d duration) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if t, err := time.ParseDuration(req.ConfigValue.ValueString()); err != nil || t <= 0 {
		resp.Diagnostics.AddAttributeError(req.Path, "Not a time", fmt.Sprintf("%q is not %s.", req.ConfigValue.ValueString(), d.Description(ctx)))
	}
}

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

type label struct{}

func (label) Description(context.Context) string {
	return "1 to 63 lowercase letters, digits or dashes, without a dash at either end"
}
func (l label) MarkdownDescription(ctx context.Context) string { return l.Description(ctx) }
func (l label) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if v := req.ConfigValue; !v.IsNull() && !v.IsUnknown() && !dnsLabel.MatchString(v.ValueString()) {
		resp.Diagnostics.AddAttributeError(req.Path, "Not a key", fmt.Sprintf("%q becomes a private hostname, so it has to be %s.", v.ValueString(), l.Description(ctx)))
	}
}

func snake(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('_')
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return b.String()
}
