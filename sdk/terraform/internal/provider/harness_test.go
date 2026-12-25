package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// tf does what Terraform does with a provider, over the same protocol: refresh,
// plan, apply, and the checks it makes of the answers. The tests that need a
// server run against Kild's real API, which core/api's TestTerraformProvider
// starts in memory; CI runs the real OpenTofu and Terraform as well.
type tf struct {
	t       *testing.T
	srv     tfprotov6.ProviderServer
	schemas map[string]*tfprotov6.Schema
	all     *tfprotov6.GetProviderSchemaResponse
	states  map[string]*instance
	warned  []string
}

type instance struct {
	typ     string
	state   tftypes.Value
	private []byte
	tainted bool
}

func must[T any](t *testing.T, v T, err error) T {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func serverEnv(t *testing.T) (url, token string) {
	t.Helper()
	url, token = os.Getenv("KILD_TF_TEST_URL"), os.Getenv("KILD_TF_TEST_TOKEN")
	if url == "" {
		t.Skip("needs a server: KILD_TEST_TERRAFORM=1 go test ./core/api -run TestTerraformProvider")
	}
	return url, token
}

func newTF(t *testing.T, cfg map[string]any) *tf {
	t.Helper()
	x := &tf{t: t, srv: providerserver.NewProtocol6(New("test")())(), states: map[string]*instance{}}
	ctx := context.Background()
	s := must(t, x.srv, nil)
	sch, err := s.GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{})
	must(t, sch, err)
	noErr(t, sch.Diagnostics)
	x.all, x.schemas = sch, sch.ResourceSchemas
	if cfg["url"] == nil {
		cfg["url"], cfg["token"] = serverEnv(t)
	}
	if cfg["poll_interval_ms"] == nil {
		cfg["poll_interval_ms"] = 20
	}
	v := must(t, x.srv, nil)
	val := x.value(sch.Provider, cfg)
	res, err := v.ConfigureProvider(ctx, &tfprotov6.ConfigureProviderRequest{TerraformVersion: "1.11.0", Config: x.dyn(val)})
	must(t, res, err)
	noErr(t, res.Diagnostics)
	return x
}

func noErr(t *testing.T, ds []*tfprotov6.Diagnostic) {
	t.Helper()
	if s := errorsOf(ds); s != "" {
		t.Fatal(s)
	}
}

func errorsOf(ds []*tfprotov6.Diagnostic) string {
	var out []string
	for _, d := range ds {
		if d.Severity == tfprotov6.DiagnosticSeverityError {
			out = append(out, d.Summary+": "+d.Detail)
		}
	}
	return strings.Join(out, "\n")
}

func (x *tf) value(s *tfprotov6.Schema, cfg map[string]any) tftypes.Value {
	x.t.Helper()
	typ := s.ValueType()
	for k := range cfg {
		if _, ok := typ.(tftypes.Object).AttributeTypes[k]; !ok {
			x.t.Fatalf("no attribute %s", k)
		}
	}
	v, err := with(tftypes.NewValue(typ, nil), cfg)
	return must(x.t, v, err)
}

func (x *tf) dyn(v tftypes.Value) *tfprotov6.DynamicValue {
	x.t.Helper()
	d, err := tfprotov6.NewDynamicValue(v.Type(), v)
	if err != nil {
		x.t.Fatal(err)
	}
	return &d
}

func (x *tf) back(s *tfprotov6.Schema, d *tfprotov6.DynamicValue) tftypes.Value {
	x.t.Helper()
	if d == nil {
		return tftypes.NewValue(s.ValueType(), nil)
	}
	v, err := d.Unmarshal(s.ValueType())
	return must(x.t, v, err)
}

// proposed is what Terraform suggests as the plan: the configuration, with the
// prior value where the provider computes one.
func (x *tf) proposed(s *tfprotov6.Schema, prior, cfg tftypes.Value) tftypes.Value {
	p, c, set := map[string]tftypes.Value{}, map[string]tftypes.Value{}, map[string]tftypes.Value{}
	must(x.t, 0, cfg.As(&c))
	if !prior.IsNull() {
		must(x.t, 0, prior.As(&p))
	}
	for _, a := range s.Block.Attributes {
		v := c[a.Name]
		if a.WriteOnly {
			v = tftypes.NewValue(a.ValueType(), nil)
		} else if pv, ok := p[a.Name]; ok && a.Computed && v.IsNull() {
			v = pv
		}
		set[a.Name] = v
	}
	return tftypes.NewValue(s.ValueType(), set)
}

type outcome struct {
	action string // none, create, update, replace, delete
	diff   []string
	err    string
}

func (x *tf) keep(ds []*tfprotov6.Diagnostic) string {
	for _, d := range ds {
		if d.Severity == tfprotov6.DiagnosticSeverityWarning {
			x.warned = append(x.warned, d.Summary+": "+d.Detail)
		}
	}
	return errorsOf(ds)
}

func (x *tf) refresh(addr string) string {
	x.t.Helper()
	in := x.states[addr]
	if in == nil {
		return ""
	}
	s := x.schemas[in.typ]
	r, err := x.srv.ReadResource(context.Background(), &tfprotov6.ReadResourceRequest{TypeName: in.typ, CurrentState: x.dyn(in.state), Private: in.private})
	must(x.t, r, err)
	if e := x.keep(r.Diagnostics); e != "" {
		return e
	}
	if in.state, in.private = x.back(s, r.NewState), r.Private; in.state.IsNull() {
		delete(x.states, addr)
	}
	return ""
}

// run plans, and applies when that is asked. cfg nil deletes.
func (x *tf) run(addr string, cfg map[string]any, apply bool) outcome {
	x.t.Helper()
	ctx, x0 := context.Background(), x
	typ, _, _ := strings.Cut(addr, ".")
	s := x.schemas[typ]
	if e := x.refresh(addr); e != "" {
		return outcome{err: e}
	}
	null := tftypes.NewValue(s.ValueType(), nil)
	prior, in := null, x.states[addr]
	if in != nil && !in.tainted {
		prior = in.state
	}
	plan := func(prior, want, cfg tftypes.Value) (*tfprotov6.PlanResourceChangeResponse, tftypes.Value) {
		var priv []byte
		if in != nil {
			priv = in.private
		}
		r, err := x.srv.PlanResourceChange(ctx, &tfprotov6.PlanResourceChangeRequest{TypeName: typ, PriorState: x.dyn(prior), ProposedNewState: x.dyn(want), Config: x.dyn(cfg), PriorPrivate: priv})
		must(x.t, r, err)
		return r, x.back(s, r.PlannedState)
	}
	change := func(prior, planned, cfg tftypes.Value, priv []byte) string {
		r, err := x0.srv.ApplyResourceChange(ctx, &tfprotov6.ApplyResourceChangeRequest{TypeName: typ, PriorState: x.dyn(prior), PlannedState: x.dyn(planned), Config: x.dyn(cfg), PlannedPrivate: priv})
		must(x.t, r, err)
		e := x.keep(r.Diagnostics)
		now := x.back(s, r.NewState)
		if now.IsNull() {
			delete(x.states, addr)
			return e
		}
		if !now.IsFullyKnown() {
			x.t.Errorf("%s: unknown values after the apply: %s", addr, now)
		}
		if e == "" && !planned.IsNull() {
			x.agrees(addr, planned, now)
		}
		x.states[addr] = &instance{typ: typ, state: now, private: r.Private, tainted: e != "" && prior.IsNull()}
		return e
	}
	if cfg == nil {
		if in == nil {
			return outcome{action: "none"}
		}
		r, _ := plan(in.state, null, null)
		if e := x.keep(r.Diagnostics); e != "" || !apply {
			return outcome{action: "delete", err: e}
		}
		return outcome{action: "delete", err: change(in.state, null, null, r.PlannedPrivate)}
	}
	conf := x.value(s, cfg)
	v, err := x.srv.ValidateResourceConfig(ctx, &tfprotov6.ValidateResourceConfigRequest{TypeName: typ, Config: x.dyn(conf), ClientCapabilities: &tfprotov6.ValidateResourceConfigClientCapabilities{WriteOnlyAttributesAllowed: true}})
	must(x.t, v, err)
	if e := x.keep(v.Diagnostics); e != "" {
		return outcome{err: e}
	}
	r, planned := plan(prior, x.proposed(s, prior, conf), conf)
	if e := x.keep(r.Diagnostics); e != "" {
		return outcome{err: e}
	}
	x.obeys(addr, s, planned, conf)
	out := outcome{action: "update"}
	switch {
	case in != nil && (in.tainted || len(r.RequiresReplace) > 0):
		out.action = "replace"
	case in == nil:
		out.action = "create"
	case planned.Equal(prior):
		return outcome{action: "none"}
	}
	if d, err := prior.Diff(planned); err == nil && !prior.IsNull() {
		for _, one := range d {
			if n := len(one.Path.Steps()); n > 0 {
				out.diff = append(out.diff, one.Path.String())
			}
		}
	}
	if !apply {
		return out
	}
	if out.action == "replace" {
		if out.err = change(in.state, null, null, r.PlannedPrivate); out.err != "" {
			return out
		}
		in, prior = nil, null
		r, planned = plan(null, x.proposed(s, null, conf), conf)
		if out.err = x.keep(r.Diagnostics); out.err != "" {
			return out
		}
	}
	out.err = change(prior, planned, conf, r.PlannedPrivate)
	return out
}

// agrees is Terraform's "Provider produced inconsistent result after apply".
func (x *tf) agrees(addr string, planned, now tftypes.Value) {
	x.t.Helper()
	p, n := map[string]tftypes.Value{}, map[string]tftypes.Value{}
	must(x.t, 0, planned.As(&p))
	must(x.t, 0, now.As(&n))
	for k := range p {
		if p[k].IsFullyKnown() && !p[k].Equal(n[k]) {
			x.t.Errorf("%s.%s: planned %s, got %s", addr, k, p[k], n[k])
		}
	}
}

// obeys is Terraform's "Provider produced invalid plan".
func (x *tf) obeys(addr string, s *tfprotov6.Schema, planned, cfg tftypes.Value) {
	x.t.Helper()
	p, c := map[string]tftypes.Value{}, map[string]tftypes.Value{}
	must(x.t, 0, planned.As(&p))
	must(x.t, 0, cfg.As(&c))
	for _, a := range s.Block.Attributes {
		switch {
		case a.WriteOnly:
			if !p[a.Name].IsNull() {
				x.t.Errorf("%s.%s is write-only and in the plan", addr, a.Name)
			}
		case !a.Computed || !c[a.Name].IsNull():
			if !p[a.Name].Equal(c[a.Name]) {
				x.t.Errorf("%s.%s: the plan says %s, the configuration %s", addr, a.Name, p[a.Name], c[a.Name])
			}
		}
	}
}

func (x *tf) apply(addr string, cfg map[string]any, want string) {
	x.t.Helper()
	if o := x.run(addr, cfg, true); o.err != "" || o.action != want {
		x.t.Fatalf("%s: %s %v, want %s: %s", addr, o.action, o.diff, want, o.err)
	}
	if want == "delete" {
		return
	}
	if o := x.run(addr, cfg, false); o.err != "" || o.action != "none" {
		x.t.Errorf("%s: the second plan is not empty: %s %v %s", addr, o.action, o.diff, o.err)
	}
}

// settles is Terraform's "Provider produced inconsistent final plan": it plans
// again during the apply, when the values that were unknown are there, and what
// the first plan knew has to be the same.
func (x *tf) settles(addr string, before, after map[string]any) {
	x.t.Helper()
	typ, _, _ := strings.Cut(addr, ".")
	s := x.schemas[typ]
	prior := tftypes.NewValue(s.ValueType(), nil)
	if in := x.states[addr]; in != nil {
		prior = in.state
	}
	var plans [2]map[string]tftypes.Value
	for i, cfg := range []map[string]any{before, after} {
		conf := x.value(s, cfg)
		r, err := x.srv.PlanResourceChange(context.Background(), &tfprotov6.PlanResourceChangeRequest{TypeName: typ, PriorState: x.dyn(prior), ProposedNewState: x.dyn(x.proposed(s, prior, conf)), Config: x.dyn(conf)})
		must(x.t, r, err)
		noErr(x.t, r.Diagnostics)
		must(x.t, 0, x.back(s, r.PlannedState).As(&plans[i]))
	}
	for k, v := range plans[0] {
		if v.IsFullyKnown() && !v.Equal(plans[1][k]) {
			x.t.Errorf("%s.%s: first %s, then %s", addr, k, v, plans[1][k])
		}
	}
}

func (x *tf) imports(addr, id string) string {
	x.t.Helper()
	typ, _, _ := strings.Cut(addr, ".")
	r, err := x.srv.ImportResourceState(context.Background(), &tfprotov6.ImportResourceStateRequest{TypeName: typ, ID: id})
	must(x.t, r, err)
	if e := x.keep(r.Diagnostics); e != "" {
		return e
	}
	i := r.ImportedResources[0]
	x.states[addr] = &instance{typ: typ, state: x.back(x.schemas[typ], i.State), private: i.Private}
	return x.refresh(addr)
}

func (x *tf) get(addr, attr string) any { return fromTFMap(x.states[addr].state)[attr] }

func (x *tf) warnedOf(what string) bool {
	return slices.ContainsFunc(x.warned, func(s string) bool { return strings.Contains(s, what) })
}

// project makes one for a test, and answers the id of its environment.
func (x *tf) project(name string) string {
	x.t.Helper()
	x.apply("kild_project.p", map[string]any{"name": fmt.Sprintf("%s-%d", name, time.Now().UnixNano())}, "create")
	return str(x.get("kild_project.p", "environment_id"))
}

// call uses the API as somebody at the dashboard would.
func call(t *testing.T, method, path string, body, out any) {
	t.Helper()
	url, token := serverEnv(t)
	c := &client{base: url, token: token, hc: http.DefaultClient}
	if err := c.do(context.Background(), method, path, body, out); err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
}

func dump(v tftypes.Value) string { b, _ := json.Marshal(fromTF(v)); return string(b) }
