package provider

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	dschema "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/ephemeral"
	eschema "github.com/hashicorp/terraform-plugin-framework/ephemeral/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func text(req bool, about string, mods ...planmodifier.String) schema.StringAttribute {
	return schema.StringAttribute{Required: req, Optional: !req, MarkdownDescription: about, PlanModifiers: mods}
}

func computed(about string) schema.StringAttribute {
	return schema.StringAttribute{Computed: true, MarkdownDescription: about, PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}}
}

var anew = stringplanmodifier.RequiresReplace()

const dataLoss = "Allow Terraform to delete it while something is still in it. Has to be applied before the step that deletes it. Default: `false`."

type project struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	WorkspaceID string `json:"workspaceId"`
}

type environmentRow struct {
	ID         string         `json:"id"`
	ProjectID  string         `json:"projectId"`
	Name       string         `json:"name"`
	Protected  bool           `json:"protected"`
	Protection map[string]any `json:"protection"`
}

func (c *client) projects(ctx context.Context) ([]project, error) {
	var out []project
	for after := ""; ; {
		var l struct {
			Projects []project `json:"projects"`
			Next     string    `json:"next"`
		}
		if err := c.do(ctx, http.MethodGet, "/v1/projects?limit=100&after="+url.QueryEscape(after), nil, &l); err != nil {
			return nil, err
		}
		if out = append(out, l.Projects...); l.Next == "" {
			return out, nil
		}
		after = l.Next
	}
}

// findProject takes a name or an id.
func (c *client) findProject(ctx context.Context, name string) (*project, error) {
	if strings.HasPrefix(name, "prj_") {
		p := &project{}
		return p, c.do(ctx, http.MethodGet, "/v1/projects/"+url.PathEscape(name), nil, p)
	}
	l, err := c.projects(ctx)
	if err != nil {
		return nil, err
	}
	l = slices.DeleteFunc(l, func(p project) bool { return !strings.EqualFold(p.Name, name) })
	switch len(l) {
	case 0:
		return nil, &apiError{Status: http.StatusNotFound, Title: "No such project", Detail: fmt.Sprintf("This token reaches no project named %q. kild projects list shows the ones there are.", name)}
	case 1:
		return &l[0], nil
	}
	return nil, &apiError{Title: "Two projects of that name", Detail: fmt.Sprintf("Several workspaces have a project named %q. Use the id: %s or %s.", name, l[0].ID, l[1].ID)}
}

func (c *client) environments(ctx context.Context, project string) ([]environmentRow, error) {
	var l []environmentRow
	return l, c.do(ctx, http.MethodGet, "/v1/projects/"+url.PathEscape(project)+"/environments", nil, &l)
}

func (c *client) findEnvironment(ctx context.Context, project, name string) (*environmentRow, error) {
	p, err := c.findProject(ctx, project)
	if err != nil {
		return nil, err
	}
	l, err := c.environments(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	var names []string
	for i := range l {
		if l[i].Name == name || l[i].ID == name {
			return &l[i], nil
		}
		names = append(names, l[i].Name)
	}
	return nil, &apiError{Status: http.StatusNotFound, Title: "No such environment", Detail: fmt.Sprintf("Project %s has no environment %q. It has: %s.", p.Name, name, strings.Join(names, ", "))}
}

func (c *client) allEnvironments(ctx context.Context) ([]environmentRow, error) {
	ps, err := c.projects(ctx)
	if err != nil {
		return nil, err
	}
	var out []environmentRow
	for _, p := range ps {
		l, err := c.environments(ctx, p.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, l...)
	}
	return out, nil
}

// empty refuses to delete an environment with something in it. Resources that
// Terraform manages are gone by then, because they name the environment.
func (c *client) empty(ctx context.Context, what string, o *op, envs ...string) error {
	if o.state["allow_data_loss"] == true {
		return nil
	}
	for _, id := range envs {
		c.forget(id)
		env, err := c.environment(ctx, id)
		if isGone(err) {
			continue
		}
		if err != nil {
			return err
		}
		var keys []string
		for _, r := range env.Resources {
			keys = append(keys, r.Key)
		}
		for _, n := range slices.Sorted(maps.Keys(env.SharedVariables)) {
			keys = append(keys, "the shared variable "+n)
		}
		if len(keys) > 0 {
			return &apiError{Title: "Data would be lost", Detail: fmt.Sprintf("%s still has %s, which Terraform does not manage. Nothing was deleted. Delete those in Kild first, or set allow_data_loss = true on it, apply, and do this again.", what, strings.Join(keys, ", "))}
		}
	}
	return nil
}

func projectDef() *def {
	read := func(ctx context.Context, o *op) error {
		id := str(o.state["id"])
		if o.importing {
			p, err := o.c.findProject(ctx, str(o.state["name"]))
			if isGone(err) {
				return errGone
			} else if err != nil {
				return err
			}
			id = p.ID
		}
		p := &project{}
		if err := o.c.do(ctx, http.MethodGet, "/v1/projects/"+url.PathEscape(id), nil, p); isGone(err) {
			return errGone
		} else if err != nil {
			return err
		}
		o.set["id"], o.set["name"], o.set["workspace"] = p.ID, p.Name, p.WorkspaceID
		if (o.importing || o.state["description"] != nil) && p.Description != str(o.state["description"]) {
			o.set["description"] = p.Description
		}
		envs, err := o.c.environments(ctx, id)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(envs, func(e environmentRow) bool { return e.ID == o.state["environment_id"] })
		if i < 0 && o.importing && len(envs) > 0 {
			i = 0 // the oldest
		}
		if i < 0 { // never another one in its place: a plan would rename it and fill it
			o.warn("The first environment of "+p.Name+" is gone", fmt.Sprintf("%v (%v) was deleted in Kild, and Terraform cannot make the first environment of a project again. To go on with the oldest one that is left:\n  terraform state rm kild_project.<its name>\n  terraform import kild_project.<its name> %s", o.state["environment"], o.state["environment_id"], p.ID))
			return nil
		}
		o.set["environment_id"], o.set["environment"] = envs[i].ID, envs[i].Name
		observeProtection(o, envs[i])
		return nil
	}
	return &def{name: "project", about: "A project, with its first environment.", imports: "shop or prj_…",
		sample: `resource "kild_project" "shop" {
  name = "shop"
}

# kild_project.shop.environment_id is its production environment.`,
		attrs: map[string]schema.Attribute{
			"id":          computed("The id Kild gave it (`prj_…`)."),
			"name":        text(true, "Its name."),
			"description": text(false, "What it is."),
			"workspace": schema.StringAttribute{Optional: true, Computed: true, PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplaceIfConfigured(), stringplanmodifier.UseStateForUnknown()},
				MarkdownDescription: "The id of its workspace. Default: your personal one. Another workspace makes a new project."},
			"environment": schema.StringAttribute{Optional: true, Computed: true, PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
				MarkdownDescription: "The name of its first environment. Default: `production`. Changing it renames that environment."},
			"environment_id":  computed("The id of its first environment (`env_…`). More of them are `kild_environment`."),
			"protected":       schema.BoolAttribute{Optional: true, MarkdownDescription: "Only some people may change its first environment. " + protectedWords},
			"protection":      schema.DynamicAttribute{Optional: true, MarkdownDescription: protectionWords},
			"allow_data_loss": schema.BoolAttribute{Optional: true, MarkdownDescription: dataLoss},
			"timeouts":        timeoutsAttr(),
		},
		create: func(ctx context.Context, o *op) error {
			body := map[string]any{"name": o.plan["name"]}
			for a, k := range map[string]string{"description": "description", "workspace": "workspaceId", "environment": "environment"} {
				if s := str(o.plan[a]); s != "" {
					body[k] = s
				}
			}
			var out struct {
				Project     project        `json:"project"`
				Environment environmentRow `json:"environment"`
			}
			if err := o.c.do(ctx, http.MethodPost, "/v1/projects", body, &out); err != nil {
				return err
			}
			o.set["id"], o.set["workspace"], o.set["environment_id"], o.set["environment"] = out.Project.ID, out.Project.WorkspaceID, out.Environment.ID, out.Environment.Name
			if b := protect(o); len(b) > 0 {
				return o.c.do(ctx, http.MethodPatch, "/v1/environments/"+out.Environment.ID, b, nil)
			}
			return nil
		},
		read: read,
		update: func(ctx context.Context, o *op) error {
			b := map[string]any{}
			if o.plan["name"] != o.state["name"] {
				b["name"] = o.plan["name"]
			}
			if o.plan["description"] != o.state["description"] {
				b["description"] = str(o.plan["description"])
			}
			if len(b) > 0 {
				if err := o.c.do(ctx, http.MethodPatch, "/v1/projects/"+str(o.state["id"]), b, nil); err != nil {
					return err
				}
			}
			b = protect(o)
			if n := str(o.plan["environment"]); n != "" && n != str(o.state["environment"]) {
				b["name"] = n
			}
			if len(b) == 0 {
				return nil
			}
			return o.c.do(ctx, http.MethodPatch, "/v1/environments/"+str(o.state["environment_id"]), b, nil)
		},
		remove: func(ctx context.Context, o *op) error {
			id := str(o.state["id"])
			envs, err := o.c.environments(ctx, id)
			if err != nil {
				return err
			}
			var ids []string
			for _, e := range envs {
				ids = append(ids, e.ID)
			}
			if err := o.c.empty(ctx, "Project "+str(o.state["name"]), o, ids...); err != nil {
				return err
			}
			return o.c.do(ctx, http.MethodDelete, "/v1/projects/"+id+"?confirm="+url.QueryEscape(str(o.state["name"])), nil, nil)
		},
		parse: func(_ context.Context, _ *client, id string) (map[string]any, error) {
			return map[string]any{"name": id}, nil
		},
	}
}

const protectedWords = "Default: `false`. Protection that was turned on in the dashboard and is not written here stays."

const protectionWords = "Who may change it while it is protected: `{ roles = [\"editor\"], users = [], requireApproval = true }`. " +
	"With `requireApproval`, a token whose owner cannot approve gets its changes only after somebody did."

// protect is what changes about the protection of an environment. Nothing when
// nothing does: that part needs the manage scope.
func protect(o *op) map[string]any {
	m := map[string]any{}
	on, was := o.plan["protected"], o.state["protected"]
	if (on == true) != (was == true) || o.state != nil && on != nil && was == nil { // the last: it was not looked at before
		m["protected"] = on == true
	}
	if p := obj(clean(o.plan["protection"])); !reflect.DeepEqual(p, obj(clean(o.state["protection"]))) {
		if m["protection"] = p; p == nil {
			m["protection"] = map[string]any{}
		}
	}
	return m
}

// observeProtection sees only what the configuration sets: protection that
// somebody turned on in the dashboard must not go with the next apply.
func observeProtection(o *op, e environmentRow) {
	if (o.importing || o.state["protected"] != nil) && e.Protected != (o.state["protected"] == true) {
		o.set["protected"] = e.Protected
	}
	mine := map[string]any{} // Kild leaves out what is false or empty
	for k, v := range obj(o.state["protection"]) {
		if l, list := v.([]any); v != false && !(list && len(l) == 0) {
			mine[k] = v
		}
	}
	if o.state["protection"] != nil && !contained(mine, any(e.Protection)) || o.importing && len(e.Protection) > 0 {
		o.set["protection"] = some(e.Protection)
	}
}

func environmentDef() *def {
	return &def{name: "environment", about: "Another environment of a project. The first one comes with `kild_project`.", imports: "shop/staging or env_…",
		sample: `resource "kild_environment" "staging" {
  project = kild_project.shop.id
  name    = "staging"
}`,
		attrs: map[string]schema.Attribute{
			"id":              computed("The id Kild gave it (`env_…`)."),
			"project":         text(true, "The id of its project (`prj_…`). Another project makes a new environment there.", anew),
			"name":            text(true, "Its name."),
			"protected":       schema.BoolAttribute{Optional: true, MarkdownDescription: "Only some people may change it. " + protectedWords},
			"protection":      schema.DynamicAttribute{Optional: true, MarkdownDescription: protectionWords},
			"allow_data_loss": schema.BoolAttribute{Optional: true, MarkdownDescription: dataLoss},
			"timeouts":        timeoutsAttr(),
		},
		create: func(ctx context.Context, o *op) error {
			var e environmentRow
			if err := o.c.do(ctx, http.MethodPost, "/v1/projects/"+url.PathEscape(str(o.plan["project"]))+"/environments", map[string]any{"name": o.plan["name"]}, &e); err != nil {
				return err
			}
			o.set["id"] = e.ID
			if b := protect(o); len(b) > 0 {
				return o.c.do(ctx, http.MethodPatch, "/v1/environments/"+e.ID, b, nil)
			}
			return nil
		},
		read: func(ctx context.Context, o *op) error {
			var e environmentRow
			id := str(o.state["id"])
			if o.importing {
				id = str(o.state["name"])
			}
			if err := o.c.do(ctx, http.MethodGet, "/v1/environments/"+url.PathEscape(id), nil, &e); isGone(err) {
				return errGone
			} else if err != nil {
				return err
			}
			o.set["id"], o.set["project"], o.set["name"] = e.ID, e.ProjectID, e.Name
			observeProtection(o, e)
			return nil
		},
		update: func(ctx context.Context, o *op) error {
			b := protect(o)
			if o.plan["name"] != o.state["name"] {
				b["name"] = o.plan["name"]
			}
			if len(b) == 0 { // allow_data_loss, timeouts: Terraform's own business
				return nil
			}
			return o.c.do(ctx, http.MethodPatch, "/v1/environments/"+str(o.state["id"]), b, nil)
		},
		remove: func(ctx context.Context, o *op) error {
			if err := o.c.empty(ctx, "Environment "+str(o.state["name"]), o, str(o.state["id"])); err != nil {
				return err
			}
			return o.c.do(ctx, http.MethodDelete, "/v1/environments/"+str(o.state["id"])+"?confirm="+url.QueryEscape(str(o.state["name"])), nil, nil)
		},
		parse: func(ctx context.Context, c *client, id string) (map[string]any, error) {
			if p, n, ok := strings.Cut(id, "/"); ok {
				e, err := c.findEnvironment(ctx, p, n)
				if err != nil {
					return nil, err
				}
				id = e.ID
			}
			return map[string]any{"name": id}, nil // read finds it by this
		},
	}
}

func sharedVariableDef() *def {
	path := func(m map[string]any) string {
		return "/v1/environments/" + url.PathEscape(str(m["environment"])) + "/iac/shared-variables/" + url.PathEscape(str(m["name"]))
	}
	send := func(o *op, dry bool) map[string]any {
		b := map[string]any{"deploy": o.c.deploy, "managedBy": "terraform", "scope": str(o.plan["scope"]), "value": str(o.plan["value"])}
		if o.plan["secret"] == true {
			b["secret"], b["value"] = true, ""
			if o.state == nil || o.state["secret"] != true || !reflect.DeepEqual(o.state["secret_version"], o.plan["secret_version"]) {
				b["value"] = str(o.config["secret_value"])
			}
		}
		if dry {
			b["dryRun"] = true
		}
		return b
	}
	put := func(ctx context.Context, o *op, dry bool) (*result, error) {
		r, header := &result{}, []string{}
		if o.state == nil {
			header = append(header, "If-None-Match: *")
		}
		err := o.c.do(ctx, http.MethodPut, path(o.plan), send(o, dry), r, header...)
		if isCode(err, "already_exists") {
			e := err.(*apiError) //nolint:errorlint // isCode found it
			e.Title = str(o.plan["name"]) + " already exists"
			e.Detail += fmt.Sprintf("\nTo manage the one that is there:\n  terraform import kild_shared_variable.<its name> %s/%s\nIf an earlier apply made it and a deployment failed, take the mark away that makes Terraform replace it:\n  terraform untaint kild_shared_variable.<its name>", str(o.plan["environment"]), str(o.plan["name"]))
		}
		return r, err
	}
	write := func(ctx context.Context, o *op) error {
		defer o.c.forget(str(o.plan["environment"]))
		r, err := put(ctx, o, false)
		if err != nil {
			return err
		}
		o.set["id"] = str(o.plan["environment"]) + "/" + str(o.plan["name"])
		o.notices(str(o.plan["name"]), r)
		return o.c.follow(ctx, o, str(o.plan["environment"]), str(o.plan["name"]), r)
	}
	return &def{name: "shared_variable", about: "A variable that several services of an environment can use.", imports: "shop/production/API_URL or env_…/API_URL",
		sample: `resource "kild_shared_variable" "region" {
  environment = kild_project.shop.environment_id
  name        = "REGION"
  value       = "eu"
}

resource "kild_shared_variable" "stripe" {
  environment    = kild_project.shop.environment_id
  name           = "STRIPE_KEY"
  secret         = true
  secret_value   = var.stripe_key # never in the state
  secret_version = 1              # raise it when the value changes
}`,
		attrs: map[string]schema.Attribute{
			"id":             computed("`<environment>/<name>`."),
			"environment":    text(true, "The id of its environment (`env_…`).", anew),
			"name":           text(true, "Its name. Another name makes a new variable.", anew),
			"value":          text(false, "Its value, in clear in the state."),
			"secret":         schema.BoolAttribute{Optional: true, MarkdownDescription: "Encrypt it. Set `secret_value` and not `value` then."},
			"secret_value":   schema.StringAttribute{Optional: true, WriteOnly: true, MarkdownDescription: "The value of a secret: sent to Kild and never written to the plan or the state (needs Terraform or OpenTofu 1.11)."},
			"secret_version": schema.Int64Attribute{Optional: true, MarkdownDescription: "Raise this number when `secret_value` changes: Terraform cannot see that by itself."},
			"scope":          text(false, "`build` or `run`: exists only then. Default: both."),
			"timeouts":       timeoutsAttr(),
		},
		create: write,
		update: write,
		read: func(ctx context.Context, o *op) error {
			env, err := o.c.environment(ctx, str(o.state["environment"]))
			if isGone(err) {
				o.lost("The environment of "+str(o.state["name"]), str(o.state["environment"]))
				return errGone
			} else if err != nil {
				return err
			}
			v, ok := env.SharedVariables[str(o.state["name"])]
			if !ok {
				return errGone
			}
			m := obj(v)
			if m == nil {
				m = map[string]any{"value": v}
			}
			o.set["id"] = str(o.state["environment"]) + "/" + str(o.state["name"])
			if secret := m["secret"] == true; secret != (o.state["secret"] == true) {
				o.set["secret"] = secret
			}
			if m["secret"] == true {
				o.set["value"] = nil
			} else if o.importing || str(o.state["value"]) != str(m["value"]) {
				o.set["value"] = str(m["value"])
			}
			if str(m["scope"]) != str(o.state["scope"]) {
				o.set["scope"] = m["scope"]
			}
			return nil
		},
		remove: func(ctx context.Context, o *op) error {
			defer o.c.forget(str(o.state["environment"]))
			return o.c.do(ctx, http.MethodDelete, fmt.Sprintf("%s?deploy=%t", path(o.state), o.c.deploy), nil, nil)
		},
		check: func(ctx context.Context, o *op) error {
			if o.plan == nil {
				return nil
			}
			name := str(o.plan["name"])
			switch secret := o.plan["secret"] == true; {
			case secret && o.plan["value"] != nil:
				return &apiError{Title: "A secret in clear", Detail: name + " is a secret and has value, which would be in the state in clear. Put it into secret_value."}
			case !secret && o.config["secret_value"] != nil:
				return &apiError{Title: "Not marked as a secret", Detail: name + " has secret_value. Add secret = true, or use value."}
			}
			if o.c == nil || str(o.plan["environment"]) == "" {
				return nil
			}
			o.c.plan(str(o.plan["environment"]), "shared/"+name)
			if hasUnknown(o.config) || o.state != nil && reflect.DeepEqual(clean(o.plan), clean(o.state)) {
				return nil
			}
			r, err := put(ctx, o, true)
			if isCode(err, "already_exists") { // a tainted one is planned as if it were not there
				e := err.(*apiError) //nolint:errorlint // isCode found it
				o.warn(e.Title, e.Detail)
				return nil
			}
			if err != nil {
				return err
			}
			o.foretell(ctx, str(o.plan["environment"]), name, r)
			return nil
		},
		parse: func(ctx context.Context, c *client, id string) (map[string]any, error) {
			i := strings.LastIndex(id, "/")
			if i < 0 {
				return nil, &apiError{Title: "Not an import id", Detail: fmt.Sprintf("%q is not one. Write project/environment/NAME, like shop/production/API_URL.", id)}
			}
			env := id[:i]
			if p, n, ok := strings.Cut(env, "/"); ok {
				e, err := c.findEnvironment(ctx, p, n)
				if err != nil {
					return nil, err
				}
				env = e.ID
			}
			return map[string]any{"environment": env, "name": id[i+1:]}, nil
		},
	}
}

// canonHost is a host name as Kild keeps it.
func canonHost(h any) string { return strings.TrimSuffix(strings.ToLower(str(h)), ".") }

func domainDef() *def {
	path := func(m map[string]any) string {
		return "/v1/environments/" + url.PathEscape(str(m["environment"])) + "/iac/resources/" + url.PathEscape(str(m["service"]))
	}
	find := func(ctx context.Context, o *op, m map[string]any) (map[string]any, error) {
		env, err := o.c.environment(ctx, str(m["environment"]))
		if err != nil {
			return nil, err
		}
		for _, r := range env.Resources {
			if r.Key != m["service"] {
				continue
			}
			l, _ := obj(obj(r.Resource["spec"])["config"])["domains"].([]any)
			for _, d := range l {
				if canonHost(obj(d)["host"]) == canonHost(m["host"]) {
					return obj(d), nil
				}
			}
		}
		return nil, nil
	}
	body := func(o *op, domain any) map[string]any {
		return map[string]any{"deploy": o.c.deploy, "domains": map[string]any{canonHost(o.plan["host"]): domain}}
	}
	made := func(o *op) map[string]any {
		d := map[string]any{"kind": "custom"}
		for a, k := range map[string]string{"kind": "kind", "port": "targetPort", "exposure": "exposure"} {
			if o.plan[a] != nil {
				d[k] = o.plan[a]
			}
		}
		return d
	}
	write := func(ctx context.Context, o *op) error {
		defer o.c.forget(str(o.plan["environment"]))
		r := &result{}
		if err := o.c.do(ctx, http.MethodPatch, path(o.plan), body(o, made(o)), r); err != nil {
			return err
		}
		o.set["id"] = fmt.Sprintf("%s/%s/%s", o.plan["environment"], o.plan["service"], o.plan["host"])
		o.notices(str(o.plan["host"]), r)
		return o.c.follow(ctx, o, str(o.plan["environment"]), str(o.plan["service"]), r)
	}
	// taken: its service has it already, and set up in another way.
	taken := func(ctx context.Context, o *op) error {
		d, err := find(ctx, o, o.plan)
		if err != nil || d == nil {
			return err
		}
		mine, same := made(o), true
		for _, k := range []string{"kind", "targetPort", "exposure"} {
			same = same && contained(mine[k], d[k]) && contained(d[k], mine[k])
		}
		if same { // the service got another key, or an answer was lost
			return nil
		}
		return &apiError{Code: "already_exists", Title: "The domain already exists", Detail: fmt.Sprintf("%s already leads to %s, so nothing was changed. To manage it here:\n  terraform import kild_domain.<its name> %s/%s/%s", o.plan["host"], o.plan["service"], o.plan["environment"], o.plan["service"], o.plan["host"])}
	}
	return &def{name: "domain", about: "A domain of a service or a static site. Do not list the domains of the same service in its `settings` as well.", imports: "shop/production/web/shop.example.com or env_…/web/shop.example.com",
		sample: `resource "kild_domain" "shop" {
  environment = kild_project.shop.environment_id
  service     = kild_service.api.key
  host        = "shop.example.com"
  port        = 8080
}`,
		attrs: map[string]schema.Attribute{
			"id":          computed("`<environment>/<service>/<host>`."),
			"environment": text(true, "The id of its environment (`env_…`).", anew),
			"service":     text(true, "The key of the service or static site, like `kild_service.api.key`.", anew),
			"host":        text(true, "The host name. Another one makes a new domain.", anew),
			"port":        schema.Int64Attribute{Optional: true, MarkdownDescription: "The port inside the service it leads to. Default: the service's `PORT`."},
			"kind":        text(false, "`custom`, or `tunnel` for a domain that a tunnel publishes. Default: `custom`."),
			"exposure":    text(false, "For `tunnel`: the id of the tunnel's component instance."),
			"timeouts":    timeoutsAttr(),
		},
		create: func(ctx context.Context, o *op) error {
			o.c.forget(str(o.plan["environment"]))
			if err := taken(ctx, o); err != nil {
				return err
			}
			return write(ctx, o)
		},
		update: write,
		read: func(ctx context.Context, o *op) error {
			d, err := find(ctx, o, o.state)
			if isGone(err) {
				o.lost("The environment of "+str(o.state["host"]), str(o.state["environment"]))
				return errGone
			} else if err == nil && d == nil {
				return errGone
			} else if err != nil {
				return err
			}
			o.set["id"] = fmt.Sprintf("%s/%s/%s", o.state["environment"], o.state["service"], o.state["host"])
			for a, k := range map[string]string{"port": "targetPort", "exposure": "exposure"} {
				if v := d[k]; !reflect.DeepEqual(v, o.state[a]) && (v != nil && v != 0.0 || o.state[a] != nil && o.state[a] != 0.0) {
					o.set[a] = v
				}
			}
			if k := str(d["kind"]); k != "custom" && k != str(o.state["kind"]) || o.state["kind"] != nil && k != o.state["kind"] {
				o.set["kind"] = d["kind"]
			}
			return nil
		},
		remove: func(ctx context.Context, o *op) error {
			defer o.c.forget(str(o.state["environment"]))
			o.plan = o.state
			return o.c.do(ctx, http.MethodPatch, path(o.state), body(o, nil), nil)
		},
		check: func(ctx context.Context, o *op) error {
			if o.plan == nil || o.c == nil || hasUnknown(o.config) || o.state != nil && reflect.DeepEqual(clean(o.plan), clean(o.state)) {
				return nil
			}
			if o.state == nil {
				if err := taken(ctx, o); isCode(err, "already_exists") {
					o.warn("The domain already exists", err.(*apiError).Detail) //nolint:errorlint // isCode found it
					return nil
				}
			}
			b, r := body(o, made(o)), &result{}
			b["dryRun"] = true
			err := o.c.do(ctx, http.MethodPatch, path(o.plan), b, r)
			switch {
			case isCode(err, "domain_taken"):
				moving(o, err)
				return nil
			case isGone(err): // the service may come first
				return nil
			case err != nil:
				return err
			}
			o.foretell(ctx, str(o.plan["environment"]), str(o.plan["host"]), r)
			return nil
		},
		parse: func(ctx context.Context, c *client, id string) (map[string]any, error) {
			p := strings.Split(id, "/")
			if len(p) == 4 {
				e, err := c.findEnvironment(ctx, p[0], p[1])
				if err != nil {
					return nil, err
				}
				p = []string{e.ID, p[2], p[3]}
			}
			if len(p) != 3 {
				return nil, &apiError{Title: "Not an import id", Detail: fmt.Sprintf("%q is not one. Write project/environment/service/host, like shop/production/web/shop.example.com.", id)}
			}
			return map[string]any{"environment": p[0], "service": p[1], "host": p[2]}, nil
		},
	}
}

func componentDef() *def {
	type view struct {
		ID         string         `json:"id"` // agent:… when the kild agent runs it, which picks the name itself
		Component  string         `json:"component"`
		Name       string         `json:"name"`
		Config     map[string]any `json:"config"`
		SecretsSet []string       `json:"secretsSet"`
	}
	// secrets are those to send, and those to clear (nil), by name.
	secrets := func(o *op) map[string]any {
		out := map[string]any{}
		had := strs(o.state["secret_names"])
		resend := o.state == nil || !reflect.DeepEqual(o.state["secrets_version"], o.plan["secrets_version"])
		for n, v := range obj(o.config["secrets"]) {
			if v != nil && (resend || !slices.Contains(had, n)) {
				out[n] = v
			}
		}
		for _, n := range had {
			if !slices.Contains(strs(o.plan["secret_names"]), n) {
				out[n] = nil
			}
		}
		return out
	}
	// put sets a secret, which may be inside an object: auth/password.
	put := func(cfg map[string]any, name string, v any) {
		parts := strings.Split(name, "/")
		for _, p := range parts[:len(parts)-1] {
			if obj(cfg[p]) == nil {
				cfg[p] = map[string]any{}
			}
			cfg = obj(cfg[p])
		}
		cfg[parts[len(parts)-1]] = v
	}
	get := func(ctx context.Context, o *op, id string) (view, error) {
		var d struct {
			Instance view `json:"instance"`
		}
		err := o.c.do(ctx, http.MethodGet, "/v1/components/"+url.PathEscape(id), nil, &d)
		return d.Instance, err
	}
	onAgent := func(id any) bool { return strings.HasPrefix(str(id), "agent:") }
	return &def{name: "component", about: "An instance of a component: a proxy, a DNS provider, a volume driver and so on. Needs a token of an instance admin.", imports: "its id, the last part of its page's address in Settings › Components",
		sample: `resource "kild_component" "dns" {
  component       = "dns/cloudflare"
  name            = "Cloudflare"
  secrets         = { apiToken = var.cloudflare_token } # never in the state
  secrets_version = 1
}`,
		attrs: map[string]schema.Attribute{
			"id":              computed("Its id, for `bindings`."),
			"component":       text(true, "The component, like `dns/cloudflare`: Settings › Components › Add shows them all. Another component makes a new instance.", anew),
			"name":            text(true, "Its name. The kild agent names the ones it runs (`c/gvisor`, `v/zfs` and others that need root) itself."),
			"config":          schema.DynamicAttribute{Optional: true, MarkdownDescription: "Its settings, as an object, in clear in the state. Only what is written here is managed."},
			"secrets":         schema.MapAttribute{Optional: true, WriteOnly: true, ElementType: types.StringType, MarkdownDescription: "Its secret settings by name (`auth/password` for one inside an object): sent to Kild, which encrypts them, and never written to the plan or the state (needs Terraform or OpenTofu 1.11)."},
			"secrets_version": schema.Int64Attribute{Optional: true, MarkdownDescription: "Raise this number when a secret's value changes."},
			"secret_names":    schema.SetAttribute{Computed: true, ElementType: types.StringType, MarkdownDescription: "The names in `secrets` that Kild has a value for."},
			"timeouts":        timeoutsAttr(),
		},
		create: func(ctx context.Context, o *op) error {
			cfg := map[string]any{}
			maps.Copy(cfg, obj(clean(o.plan["config"])))
			for n, x := range secrets(o) {
				put(cfg, n, x)
			}
			var v view
			if err := o.c.do(ctx, http.MethodPost, "/v1/components", map[string]any{"component": o.plan["component"], "name": o.plan["name"], "config": cfg}, &v); err != nil {
				return err
			}
			o.set["id"] = v.ID
			return nil
		},
		read: func(ctx context.Context, o *op) error {
			id := str(o.state["id"])
			if o.importing {
				id = str(o.state["name"])
			}
			v, err := get(ctx, o, id)
			if isGone(err) {
				return errGone
			} else if err != nil {
				return err
			}
			o.set["id"], o.set["component"] = v.ID, v.Component
			if o.importing || !onAgent(v.ID) {
				o.set["name"] = v.Name
			}
			if mine := o.state["config"]; o.importing || mine != nil && !contained(mine, any(v.Config)) {
				o.set["config"] = some(v.Config)
			}
			mine, set := strs(o.state["secret_names"]), []string{}
			for _, at := range v.SecretsSet { // JSON pointers
				set = append(set, strings.TrimPrefix(at, "/"))
			}
			if !o.importing {
				set = slices.DeleteFunc(set, func(n string) bool { return !slices.Contains(mine, n) })
			}
			if slices.Sort(set); o.importing || !slices.Equal(set, mine) {
				o.set["secret_names"] = anys(set)
			}
			return nil
		},
		update: func(ctx context.Context, o *op) error {
			at := "/v1/components/" + url.PathEscape(str(o.state["id"]))
			if o.plan["name"] != o.state["name"] && !onAgent(o.state["id"]) {
				if err := o.c.do(ctx, http.MethodPatch, at, map[string]any{"name": o.plan["name"]}, nil); err != nil {
					return err
				}
			}
			was, now, send := obj(clean(o.state["config"])), obj(clean(o.plan["config"])), secrets(o)
			if len(send) == 0 && reflect.DeepEqual(plain(was), plain(now)) {
				return nil
			}
			v, err := get(ctx, o, str(o.state["id"])) // the settings are replaced whole, and some may be somebody else's
			if err != nil {
				return err
			}
			cfg := applied(v.Config, patchOf(was, now))
			for n, x := range send {
				put(cfg, n, x)
			}
			return o.c.do(ctx, http.MethodPut, at+"/config", map[string]any{"config": cfg}, nil)
		},
		remove: func(ctx context.Context, o *op) error {
			id := str(o.state["id"])
			v, err := get(ctx, o, id)
			if err != nil {
				return err
			}
			return o.c.do(ctx, http.MethodDelete, "/v1/components/"+url.PathEscape(id)+"?confirm="+url.QueryEscape(v.Name), nil, nil)
		},
		check: func(_ context.Context, o *op) error {
			if o.plan == nil {
				return nil
			}
			if hasUnknown(o.config["secrets"]) && obj(o.config["secrets"]) == nil {
				o.set["secret_names"] = unknown{}
				return nil
			}
			had, names := strs(o.state["secret_names"]), []string{}
			for n, v := range obj(o.config["secrets"]) {
				if v != nil || slices.Contains(had, n) { // null keeps a value, and there may be none
					names = append(names, n)
				}
			}
			slices.Sort(names)
			o.set["secret_names"] = anys(names)
			return nil
		},
		parse: func(_ context.Context, _ *client, id string) (map[string]any, error) {
			return map[string]any{"name": id}, nil
		},
	}
}

func tokenBody(m map[string]any) map[string]any {
	b := map[string]any{"type": "pat", "name": m["name"], "scopes": strs(m["scopes"])}
	for a, k := range map[string]string{"type": "type", "project": "projectId", "environment": "environmentId", "expires_at": "expiresAt"} {
		if s := str(m[a]); s != "" {
			b[k] = s
		}
	}
	return b
}

type tokenRow struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	RevokedAt string    `json:"revokedAt"`
	ExpiresAt time.Time `json:"expiresAt"`

	Type, EnvironmentID, ProjectID, LastUsedAt string
}

// unused finds tokens like the one in the plan that work and that nobody ever used: the secret of one is
// in no state when the run that made it was cut off.
func unused(l []tokenRow, plan map[string]any) (ids []string) {
	body := tokenBody(plan)
	until, _ := time.Parse(time.RFC3339, str(plan["expires_at"]))
	for _, t := range l {
		if t.Name == body["name"] && t.Type == body["type"] && t.EnvironmentID == str(plan["environment"]) && (t.ProjectID == str(plan["project"]) || str(plan["project"]) == "") &&
			t.RevokedAt == "" && t.LastUsedAt == "" && t.ExpiresAt.Equal(until) && time.Now().Before(t.ExpiresAt) {
			ids = append(ids, t.ID)
		}
	}
	return ids
}

// works: it has not run out, as far as the state says.
func works(token map[string]any) bool {
	at, err := time.Parse(time.RFC3339, str(token["expires_at"]))
	return err != nil || time.Now().Before(at)
}

const tokenNeeds = " Making tokens needs a personal token with every scope in the provider, and a new one cannot live longer than that one."

func tokenDef() *def {
	return &def{name: "token", about: "An API token that stays. Its secret is in the state: whoever reads the state can use it. For a token that only this run needs, use the ephemeral resource of the same name." + tokenNeeds, imports: "nothing: the secret of a token is shown only once",
		sample: `resource "kild_token" "ci" {
  type        = "dep"
  name        = "ci"
  environment = kild_project.shop.environment_id
  expires_at  = "2027-06-01T00:00:00Z"
}`,
		attrs: map[string]schema.Attribute{
			"id":          computed("Its id (`tok_…`)."),
			"name":        text(true, "What it is for."),
			"type":        text(false, "`pat`: a personal token. `prj`: of a project or one of its environments. `dep`: may only read and deploy one environment. Default: `pat`.", anew),
			"project":     text(false, "For `prj`: the id of the project.", anew),
			"environment": text(false, "For `prj` and `dep`: the id of the environment.", anew),
			"scopes": schema.SetAttribute{Optional: true, ElementType: types.StringType, PlanModifiers: []planmodifier.Set{setplanmodifier.RequiresReplace()},
				MarkdownDescription: "What it may do, like `[\"read\", \"deploy\"]`. Default: everything its type allows."},
			"expires_at": text(true, "When it ends, like `2027-06-01T00:00:00Z`. Another time makes a new token.", anew),
			"secret": schema.StringAttribute{Computed: true, Sensitive: true, PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
				MarkdownDescription: "The token itself. **It is in the state in clear.**"},
			"timeouts": timeoutsAttr(),
		},
		create: func(ctx context.Context, o *op) error {
			var out struct {
				Token  tokenRow `json:"token"`
				Secret string   `json:"secret"`
			}
			var have []tokenRow
			if err := o.c.do(ctx, http.MethodGet, "/v1/me/tokens", nil, &have); err != nil {
				return err
			}
			if err := o.c.do(ctx, http.MethodPost, "/v1/me/tokens", tokenBody(o.plan), &out); err != nil {
				return err
			}
			if ids := unused(have, o.plan); len(ids) > 0 { // left as it is: another kild_token may be just like this one
				o.warn(fmt.Sprintf("There was a token %v like this one already", o.plan["name"]), fmt.Sprintf("It has the same name, place and end, and nobody ever used it. It may be from an apply that was cut off before its secret reached the state. If no other kild_token is just like this one, end it: kild tokens revoke %s", strings.Join(ids, " ")))
			}
			o.set["id"], o.set["secret"] = out.Token.ID, out.Secret
			return nil
		},
		read: func(ctx context.Context, o *op) error {
			var l []tokenRow
			if err := o.c.do(ctx, http.MethodGet, "/v1/me/tokens", nil, &l); err != nil {
				return err
			}
			for _, t := range l {
				if t.ID != o.state["id"] {
					continue
				}
				if t.RevokedAt != "" || !time.Now().Before(t.ExpiresAt) {
					return errGone // the next plan makes another
				}
				o.set["name"] = t.Name
				return nil
			}
			if !works(o.state) {
				return errGone
			}
			// Made anew for everybody who applies, the ones before would go on working unseen.
			o.warn(fmt.Sprintf("The token %v belongs to somebody else", o.state["name"]), fmt.Sprintf("Kild shows a token only to its owner, and whoever owns KILD_TOKEN has no token %v. It is left as it is. Run this configuration with the KILD_TOKEN of one person everywhere, best of a user made for it. If that token is gone for good, make another: terraform apply -replace=kild_token.<its name>", o.state["id"]))
			return nil
		},
		update: func(ctx context.Context, o *op) error {
			return o.c.do(ctx, http.MethodPatch, "/v1/me/tokens/"+str(o.state["id"]), map[string]any{"name": o.plan["name"]}, nil)
		},
		remove: func(ctx context.Context, o *op) error {
			err := o.c.do(ctx, http.MethodDelete, "/v1/me/tokens/"+str(o.state["id"]), nil, nil)
			if isGone(err) && works(o.state) {
				o.warn(fmt.Sprintf("The token %v was not revoked", o.state["name"]), fmt.Sprintf("Whoever owns KILD_TOKEN has no token %v that still works. If it is somebody else's, it works until %v. They can end it now: kild tokens revoke %v", o.state["id"], o.state["expires_at"], o.state["id"]))
			}
			return err
		},
		parse: func(context.Context, *client, string) (map[string]any, error) {
			return nil, &apiError{Title: "A token cannot be imported", Detail: "Kild shows the secret of a token only once, when it is made. Make a new one with this resource and revoke the old one: kild tokens revoke <token>"}
		},
	}
}

// shortToken is a token for one run: made when Terraform opens it, revoked when it is done.
type shortToken struct{ c *client }

var _ interface {
	ephemeral.EphemeralResourceWithConfigure
	ephemeral.EphemeralResourceWithClose
} = (*shortToken)(nil)

func (*shortToken) Metadata(_ context.Context, _ ephemeral.MetadataRequest, r *ephemeral.MetadataResponse) {
	r.TypeName = "kild_token"
}

const shortTokenSample = `ephemeral "kild_token" "run" {
  type        = "dep"
  name        = "terraform run"
  environment = kild_project.shop.environment_id
}`

func (*shortToken) Schema(_ context.Context, _ ephemeral.SchemaRequest, r *ephemeral.SchemaResponse) {
	t := func(req bool, about string) eschema.StringAttribute {
		return eschema.StringAttribute{Required: req, Optional: !req, MarkdownDescription: about}
	}
	life := t(false, "How long it works if it is not revoked, like `2h`. Default: `1h`.")
	life.Validators = append(life.Validators, duration{})
	r.Schema = eschema.Schema{MarkdownDescription: "An API token for one run (Terraform 1.10, OpenTofu 1.11 or newer): never in a plan or a state, and revoked at the end." + tokenNeeds, Attributes: map[string]eschema.Attribute{
		"name": t(true, "What it is for."), "type": t(false, "`pat`, `prj` or `dep`. Default: `pat`."),
		"project": t(false, "For `prj`: the id of the project."), "environment": t(false, "For `prj` and `dep`: the id of the environment."),
		"scopes":   eschema.SetAttribute{Optional: true, ElementType: types.StringType, MarkdownDescription: "What it may do. Default: everything its type allows."},
		"lifetime": life,
		"id":       eschema.StringAttribute{Computed: true, MarkdownDescription: "Its id."},
		"secret":   eschema.StringAttribute{Computed: true, Sensitive: true, MarkdownDescription: "The token itself."},
	}}
}

func (t *shortToken) Configure(_ context.Context, req ephemeral.ConfigureRequest, _ *ephemeral.ConfigureResponse) {
	t.c, _ = req.ProviderData.(*client)
}

func (t *shortToken) Open(ctx context.Context, req ephemeral.OpenRequest, resp *ephemeral.OpenResponse) {
	m := fromTFMap(req.Config.Raw)
	life := time.Hour
	if d, err := time.ParseDuration(str(m["lifetime"])); err == nil && d > 0 {
		life = d
	}
	m["expires_at"] = time.Now().Add(life).UTC().Format(time.RFC3339)
	var out struct {
		Token  tokenRow `json:"token"`
		Secret string   `json:"secret"`
	}
	if err := t.c.do(ctx, http.MethodPost, "/v1/me/tokens", tokenBody(m), &out); err != nil {
		fail(&resp.Diagnostics, err)
		return
	}
	id, _ := json.Marshal(out.Token.ID)
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, "id", id)...)
	raw, err := with(req.Config.Raw, map[string]any{"id": out.Token.ID, "secret": out.Secret})
	if err != nil {
		fail(&resp.Diagnostics, err)
		return
	}
	resp.Result.Raw = raw
}

func (t *shortToken) Close(ctx context.Context, req ephemeral.CloseRequest, resp *ephemeral.CloseResponse) {
	b, d := req.Private.GetKey(ctx, "id")
	resp.Diagnostics.Append(d...)
	var id string
	if json.Unmarshal(b, &id) != nil || id == "" {
		return
	}
	if err := t.c.do(ctx, http.MethodDelete, "/v1/me/tokens/"+id, nil, nil); err != nil && !isGone(err) {
		fail(&resp.Diagnostics, err)
	}
}

// lookup finds a project or an environment that Terraform does not manage.
type lookup struct {
	kind string
	c    *client
}

var _ datasource.DataSourceWithConfigure = (*lookup)(nil)

func (l *lookup) Metadata(_ context.Context, _ datasource.MetadataRequest, r *datasource.MetadataResponse) {
	r.TypeName = "kild_" + l.kind
}

var lookupSamples = map[string]string{
	"project":     "data \"kild_project\" \"shop\" {\n  name = \"shop\"\n}",
	"environment": "data \"kild_environment\" \"production\" {\n  project = \"shop\"\n  name    = \"production\"\n}",
}

func (l *lookup) Schema(_ context.Context, _ datasource.SchemaRequest, r *datasource.SchemaResponse) {
	id := func(of string) dschema.Attribute {
		return dschema.StringAttribute{Computed: true, MarkdownDescription: "The id of the " + of + "."}
	}
	name := dschema.StringAttribute{Required: true, MarkdownDescription: "Its name or id."}
	if l.kind == "project" {
		r.Schema = dschema.Schema{MarkdownDescription: "A project that is there already.", Attributes: map[string]dschema.Attribute{"name": name, "id": id("project"), "workspace": id("workspace"),
			"environments": dschema.MapAttribute{Computed: true, ElementType: types.StringType, MarkdownDescription: "The ids of its environments by name."}}}
		return
	}
	r.Schema = dschema.Schema{MarkdownDescription: "An environment that is there already.", Attributes: map[string]dschema.Attribute{"name": name, "id": id("environment"),
		"project":   dschema.StringAttribute{Required: true, MarkdownDescription: "The name or id of its project."},
		"protected": dschema.BoolAttribute{Computed: true, MarkdownDescription: "Only some people may change it."}}}
}

func (l *lookup) Configure(_ context.Context, req datasource.ConfigureRequest, _ *datasource.ConfigureResponse) {
	l.c, _ = req.ProviderData.(*client)
}

func (l *lookup) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	m, set := fromTFMap(req.Config.Raw), map[string]any{}
	if l.kind == "project" {
		p, err := l.c.findProject(ctx, str(m["name"]))
		if err != nil {
			fail(&resp.Diagnostics, err)
			return
		}
		envs, err := l.c.environments(ctx, p.ID)
		if err != nil {
			fail(&resp.Diagnostics, err)
			return
		}
		ids := map[string]any{}
		for _, e := range envs {
			ids[e.Name] = e.ID
		}
		set["id"], set["workspace"], set["environments"] = p.ID, p.WorkspaceID, ids
	} else {
		e, err := l.c.findEnvironment(ctx, str(m["project"]), str(m["name"]))
		if err != nil {
			fail(&resp.Diagnostics, err)
			return
		}
		set["id"], set["protected"] = e.ID, e.Protected
	}
	raw, err := with(req.Config.Raw, set)
	if err != nil {
		fail(&resp.Diagnostics, err)
		return
	}
	resp.State.Raw = raw
}

type buildList struct {
	ID        string   `json:"id"`
	ScopeID   string   `json:"scopeId"`
	Name      string   `json:"name"`
	Everyone  bool     `json:"everyMachine"`
	Pool      []string `json:"pool"`
	Strategy  string   `json:"strategy"`
	Fallbacks []string `json:"fallbacks"`
	Cache     string   `json:"cache"`
	Revision  int      `json:"revision"`
}

func buildListDef() *def {
	// find is a list by its id or name, and the names of the machines by their ids.
	find := func(ctx context.Context, o *op, workspace, ref string) (*buildList, map[string]string, error) {
		var v struct {
			Items    []buildList `json:"items"`
			Machines []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"machines"`
		}
		if err := o.c.do(ctx, http.MethodGet, "/v1/build-lists?workspaceId="+url.QueryEscape(workspace), nil, &v); err != nil {
			return nil, nil, err
		}
		names := map[string]string{}
		for _, m := range v.Machines {
			names[m.ID] = m.Name
		}
		for _, same := range []func(buildList) bool{func(l buildList) bool { return l.ID == ref }, func(l buildList) bool { return o.importing && strings.EqualFold(l.Name, ref) }} {
			if i := slices.IndexFunc(v.Items, same); i >= 0 {
				return &v.Items[i], names, nil
			}
		}
		return nil, nil, errGone
	}
	list := func(v any) []string { // in its order: round_robin goes by it
		out := []string{}
		l, _ := v.([]any)
		for _, x := range l {
			out = append(out, str(x))
		}
		return out
	}
	// machines sets a list of machines when it is another than the configuration's, which may have names.
	machines := func(o *op, attr string, ids []string, names map[string]string) {
		mine, next, same := list(o.state[attr]), make([]string, len(ids)), len(ids) == len(list(o.state[attr]))
		for i, id := range ids {
			next[i] = cmp.Or(names[id], id)
			same = same && (mine[i] == id || mine[i] == next[i])
		}
		if same {
			return
		}
		if o.set[attr] = anys(next); len(next) == 0 {
			o.set[attr] = nil
		}
	}
	body := func(o *op) map[string]any {
		b := map[string]any{"name": o.plan["name"], "everyMachine": o.plan["pool"] == nil, "pool": list(o.plan["pool"]), "fallbacks": list(o.plan["fallbacks"])}
		for _, k := range []string{"strategy", "cache"} {
			if v := str(o.plan[k]); v != "" {
				b[k] = v
			}
		}
		return b
	}
	return &def{name: "build_list", about: "A build list: which machines build, how the next one is picked, and who builds when none of them can. Needs a token with the scope `manage`, and for a list of everybody one of an instance admin.", imports: "fast, list_… or ws_…/fast",
		sample: `resource "kild_build_list" "fast" {
  name      = "Fast"
  pool      = ["forge", "ampere-1"]
  fallbacks = ["server"]
  cache     = "share"
}

resource "kild_service" "web" {
  environment = kild_project.shop.environment_id
  key         = "web"
  repo        = "acme/shop"
  build_list  = kild_build_list.fast.id
}`,
		attrs: map[string]schema.Attribute{
			"id":        computed("Its id, for the `build_list` of a service."),
			"name":      text(true, "Its name."),
			"workspace": text(false, "The id of the workspace it is for. Default: everybody on this Kild. Another workspace makes a new list.", anew),
			"pool":      schema.ListAttribute{Optional: true, ElementType: types.StringType, MarkdownDescription: "The machines that share the builds, by name or id. `server` is the one Kild runs on. With `round_robin` in the order of their turns. Default: every machine that may build, also those that join later."},
			"strategy":  text(false, "How the next machine is picked: `auto`, `resources`, `round_robin` or `spare_server`. Default: `auto`."),
			"fallbacks": schema.ListAttribute{Optional: true, ElementType: types.StringType, MarkdownDescription: "The machines that build when none of the pool can, in this order."},
			"cache":     text(false, "The build cache of services: `keep` (each machine has its own), `share` (the others get it too) or `clear` (deleted after each build). Default: `share` when the list is made with two machines or more, else `keep`."),
			"timeouts":  timeoutsAttr(),
		},
		create: func(ctx context.Context, o *op) error {
			b := body(o)
			b["scope"] = "instance"
			if ws := str(o.plan["workspace"]); ws != "" {
				b["scope"], b["scopeId"] = "workspace", ws
			}
			var l buildList
			if err := o.c.do(ctx, http.MethodPost, "/v1/build-lists", b, &l); err != nil {
				return err
			}
			o.set["id"] = l.ID
			return nil
		},
		read: func(ctx context.Context, o *op) error {
			ref := str(o.state["id"])
			if o.importing {
				ref = str(o.state["name"])
			}
			l, names, err := find(ctx, o, str(o.state["workspace"]), ref)
			if err != nil {
				return err
			}
			o.set["id"], o.set["name"] = l.ID, l.Name
			if l.ScopeID != str(o.state["workspace"]) {
				if o.set["workspace"] = l.ScopeID; l.ScopeID == "" {
					o.set["workspace"] = nil
				}
			}
			if l.Everyone {
				l.Pool = nil
			}
			machines(o, "pool", l.Pool, names)
			machines(o, "fallbacks", l.Fallbacks, names)
			if l.Strategy != cmp.Or(str(o.state["strategy"]), "auto") { // what the next change would make it again
				o.set["strategy"] = l.Strategy
			}
			if (o.importing || o.state["cache"] != nil) && l.Cache != str(o.state["cache"]) { // left out it stays as it is
				o.set["cache"] = l.Cache
			}
			return nil
		},
		update: func(ctx context.Context, o *op) error {
			l, _, err := find(ctx, o, str(o.state["workspace"]), str(o.state["id"]))
			if err != nil {
				return err
			}
			return o.c.do(ctx, http.MethodPut, fmt.Sprintf("/v1/build-lists/%s?revision=%d", url.PathEscape(l.ID), l.Revision), body(o), nil)
		},
		remove: func(ctx context.Context, o *op) error {
			return o.c.do(ctx, http.MethodDelete, "/v1/build-lists/"+url.PathEscape(str(o.state["id"]))+"?confirm=true", nil, nil)
		},
		parse: func(_ context.Context, _ *client, id string) (map[string]any, error) {
			ws, name, ok := strings.Cut(id, "/")
			if !ok {
				return map[string]any{"name": id}, nil
			}
			return map[string]any{"workspace": ws, "name": name}, nil
		},
	}
}
