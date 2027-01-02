// Package provider is Kild's provider for Terraform and OpenTofu (D376).
//
// Followed, with where to read about it: HashiCorp's design principles (one
// resource per thing people know, names as in the API's own words,
// https://developer.hashicorp.com/terraform/plugin/best-practices/hashicorp-provider-design-principles),
// write-only arguments for secrets
// (https://developer.hashicorp.com/terraform/plugin/framework/resources/write-only-arguments)
// and S3's force_destroy for data: what allows losing data has to be applied
// before the step that loses it.
package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/ephemeral"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
)

// Address is where the registries will have it.
const Address = "registry.terraform.io/oxums/kild"

type kildProvider struct{ version string }

// New makes the provider for a release.
func New(version string) func() provider.Provider {
	return func() provider.Provider { return &kildProvider{version} }
}

func (p *kildProvider) Metadata(_ context.Context, _ provider.MetadataRequest, r *provider.MetadataResponse) {
	r.TypeName, r.Version = "kild", p.version
}

const (
	defaultPoll    = 2 * time.Second
	defaultRetries = 5
	defaultTimeout = 2 * time.Minute
)

func (p *kildProvider) Schema(_ context.Context, _ provider.SchemaRequest, r *provider.SchemaResponse) {
	r.Schema = schema.Schema{
		MarkdownDescription: "Projects, environments, services, databases and everything else on your own [Kild](https://github.com/oxums/kild) server.",
		Attributes: map[string]schema.Attribute{
			"url":              schema.StringAttribute{Optional: true, MarkdownDescription: "Address of the Kild server, like `https://kild.example.com`. Default: the environment variable `KILD_URL`."},
			"token":            schema.StringAttribute{Optional: true, Sensitive: true, MarkdownDescription: "An API token: `kild tokens create terraform --scope read,create,edit,deploy,manage` (`create` and `manage` only to make and delete projects and environments). Default: the environment variable `KILD_TOKEN`, which keeps it out of your files."},
			"deploy":           schema.BoolAttribute{Optional: true, MarkdownDescription: "Deploy what changed. Default: `true`. With `false` changes are applied to the environment and wait for the next deployment."},
			"wait_for_deploy":  schema.BoolAttribute{Optional: true, MarkdownDescription: "Wait until the deployment of a change serves, and fail with its message when it does not. Default: `true`."},
			"poll_interval_ms": schema.Int64Attribute{Optional: true, MarkdownDescription: "How often to ask how a deployment is doing, in milliseconds. Default: `2000`."},
			"max_retries":      schema.Int64Attribute{Optional: true, MarkdownDescription: "How often a request is sent again when the connection breaks or the server is busy. A repeated change is never made twice. Default: `5`."},
			"request_timeout":  schema.StringAttribute{Optional: true, Validators: []validator.String{duration{}}, MarkdownDescription: "How long one request may take, like `5m`. Default: `2m`."},
		},
	}
}

func (p *kildProvider) Configure(_ context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	cfg := fromTFMap(req.Config.Raw)
	c := &client{agent: "terraform-provider-kild/" + p.version, deploy: true, wait: true, poll: defaultPoll, retries: defaultRetries,
		hc: &http.Client{Timeout: defaultTimeout, CheckRedirect: stay}, envs: map[string]*envRead{}, seen: map[string]bool{}, warned: map[string]bool{}}
	for _, v := range []struct {
		attr, env, fix string
		into           *string
	}{
		{"url", "KILD_URL", "the address of your Kild server, like https://kild.example.com", &c.base},
		{"token", "KILD_TOKEN", "an API token. Make one with: kild tokens create terraform --scope read,create,edit,deploy,manage", &c.token},
	} {
		switch x := cfg[v.attr].(type) {
		case unknown:
			resp.Diagnostics.AddWarning("Kild: "+v.attr+" is known only after the apply",
				"Kild is not asked while planning, so changes made there and wrong settings show up only during the apply. Apply what "+v.attr+" comes from first, or set "+v.env+".")
			return
		case string:
			*v.into = x
		default:
			*v.into = os.Getenv(v.env)
		}
		if *v.into = strings.TrimSpace(*v.into); *v.into == "" {
			resp.Diagnostics.AddError("Kild: "+v.attr+" is not set", "Set the environment variable "+v.env+", or "+v.attr+" in the provider block, to "+v.fix)
		}
	}
	if resp.Diagnostics.HasError() {
		return
	}
	c.base = strings.TrimRight(c.base, "/")
	if u, err := url.Parse(c.base); err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" {
		resp.Diagnostics.AddError("Kild: url is not an address", fmt.Sprintf("%q has to start with https:// (or http://), like https://kild.example.com.", c.base))
		return
	}
	if b, ok := cfg["deploy"].(bool); ok {
		c.deploy = b
	}
	if b, ok := cfg["wait_for_deploy"].(bool); ok {
		c.wait = b
	}
	if n, ok := cfg["poll_interval_ms"].(float64); ok && n > 0 {
		c.poll = time.Duration(n) * time.Millisecond
	}
	if n, ok := cfg["max_retries"].(float64); ok && n >= 0 {
		c.retries = int(n)
	}
	if d, err := time.ParseDuration(str(cfg["request_timeout"])); err == nil && d > 0 {
		c.hc.Timeout = d
	}
	resp.ResourceData, resp.DataSourceData, resp.EphemeralResourceData = c, c, c
}

func (p *kildProvider) Resources(context.Context) []func() resource.Resource {
	var out []func() resource.Resource
	for _, d := range defs() {
		out = append(out, func() resource.Resource { return &res{def: d} })
	}
	return out
}

func (p *kildProvider) DataSources(context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{func() datasource.DataSource { return &lookup{kind: "project"} }, func() datasource.DataSource { return &lookup{kind: "environment"} }}
}

func (p *kildProvider) EphemeralResources(context.Context) []func() ephemeral.EphemeralResource {
	return []func() ephemeral.EphemeralResource{func() ephemeral.EphemeralResource { return &shortToken{} }}
}

func defs() []*def {
	out := []*def{projectDef(), environmentDef()}
	for _, k := range kinds() {
		out = append(out, k.def())
	}
	return append(out, domainDef(), sharedVariableDef(), componentDef(), buildListDef(), tokenDef())
}
