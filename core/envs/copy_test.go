package envs

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

const (
	webID = "res_01web"
	apiID = "res_02api"
	volID = "res_03vol"
	dbID  = "res_04db"
)

func spec(t *testing.T, v any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// fixture: a repo service with every kind of domain and variable, an image
// service referencing it, a volume and a database.
func fixture(t *testing.T) *domain.Document {
	d := domain.NewDocument()
	d.SharedVariables = map[string]domain.Variable{
		"DB_PASS": {Value: "sealed:abc", Sealed: true},
		"REGION":  {Value: "eu"},
	}
	d.Resources[webID] = &domain.Resource{Kind: domain.KindService, Name: "Web", SharedVariables: []string{"DB_PASS", "REGION"},
		Variables: map[string]domain.Variable{
			"SESSION_KEY":  {Value: "sealed:x", Sealed: true},
			"API_TOKEN":    {Value: "tok_plain"},
			"DATABASE_URL": {Value: "postgres://u:${{ shared.DB_PASS }}@db/app"},
			"GREETING":     {Value: "hello"},
		},
		Spec: spec(t, map[string]any{
			"source": map[string]any{"repo": "github.com/acme/web", "branch": "main"},
			"config": map[string]any{"autoDeploy": false, "replicas": 2, "domains": []any{
				map[string]any{"kind": "generated", "host": "web-x7k2.kild.localhost", "port": 8080},
				map[string]any{"kind": "custom", "host": "shop.example.com", "port": 8080},
				map[string]any{"kind": "tcp", "host": "tcp.kild.localhost", "port": 5432, "publicPort": 31000},
			}},
			"future": "kept",
		})}
	d.Resources[apiID] = &domain.Resource{Kind: domain.KindService, Name: "API",
		Variables: map[string]domain.Variable{
			"UPSTREAM_TOKEN": {Value: "${{ Web.API_TOKEN }}"},
			"CHAIN":          {Value: "${{ UPSTREAM_TOKEN }}-x"},
			"WEB_HOST":       {Value: "${{ web.KILD_PRIVATE_DOMAIN }}"},
		},
		Spec: spec(t, map[string]any{"source": map[string]any{"image": "nginx:1"}})}
	d.Resources[volID] = &domain.Resource{Kind: domain.KindVolume, Name: "data"}
	d.Resources[dbID] = &domain.Resource{Kind: domain.KindDatabase, Name: "db"}
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	return d
}

func noteKinds(ns []Note) map[string][]string {
	out := map[string][]string{}
	for _, n := range ns {
		out[n.Kind] = append(out[n.Kind], n.Key)
	}
	return out
}

func specOf(t *testing.T, r *domain.Resource) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.Spec, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestCopyDuplicate(t *testing.T) {
	src := fixture(t)
	out, notes := Copy(src, CopyOptions{DomainSuffix: "Staging"})
	if err := out.Validate(); err != nil {
		t.Fatal(err)
	}
	web := out.Resources[webID]
	if _, ok := web.Variables["SESSION_KEY"]; ok {
		t.Fatal("sealed variable copied")
	}
	if _, ok := web.Variables["DATABASE_URL"]; ok {
		t.Fatal("variable referencing a sealed shared value copied")
	}
	if web.Variables["API_TOKEN"].Value != "tok_plain" || web.Variables["GREETING"].Value != "hello" {
		t.Fatalf("plain variables lost: %+v", web.Variables)
	}
	if len(web.SharedVariables) != 1 || web.SharedVariables[0] != "REGION" {
		t.Fatalf("shared attachments: %v", web.SharedVariables)
	}
	if _, ok := out.SharedVariables["DB_PASS"]; ok {
		t.Fatal("sealed shared variable copied")
	}
	sp := specOf(t, web)
	doms := sp["config"].(map[string]any)["domains"].([]any)
	if len(doms) != 1 || doms[0].(map[string]any)["host"] != "web-x7k2-staging.kild.localhost" {
		t.Fatalf("domains: %v", doms)
	}
	// The dashboard's name goes to no copy, however it is written.
	beside, _ := Copy(src, CopyOptions{DomainSuffix: "staging", NotHost: "WEB-x7k2-staging.kild.localhost."})
	if d := specOf(t, beside.Resources[webID])["config"].(map[string]any)["domains"].([]any)[0].(map[string]any)["host"]; d != "web-x7k2-staging-2.kild.localhost" {
		t.Errorf("beside the dashboard: %v", d)
	}
	// Nor does a name that leads here through a tunnel: it would lead to both.
	tunnel := src.Clone()
	tunnel.Resources[webID].Spec = json.RawMessage(`{"config":{"domains":[{"kind":"tunnel","host":"shop.example.com","exposure":"cf"}]}}`)
	beside, kept := Copy(tunnel, CopyOptions{DomainSuffix: "staging"})
	if l := specOf(t, beside.Resources[webID])["config"].(map[string]any)["domains"]; l != nil {
		t.Errorf("a copy has the name of a tunnel: %v", l)
	}
	if n := noteKinds(kept)[NoteCustomDomain]; len(n) != 1 || n[0] != "shop.example.com" {
		t.Errorf("and says it so: %v", n)
	}
	if sp["future"] != "kept" || sp["source"].(map[string]any)["branch"] != "main" || sp["config"].(map[string]any)["autoDeploy"] != false {
		t.Fatalf("spec changed beyond domains: %v", sp)
	}
	k := noteKinds(notes)
	for kind, n := range map[string]int{NoteSealed: 2, NoteReference: 1, NoteCustomDomain: 1, NoteTCPProxy: 1, NoteDomain: 1, NoteEmpty: 2} {
		if len(k[kind]) != n {
			t.Errorf("%s notes: %v, want %d (all: %v)", kind, k[kind], n, k)
		}
	}
	if len(k[NoteSecret]) != 0 {
		t.Fatal("secret notes outside fork mode")
	}
	// The source is untouched.
	if _, ok := src.Resources[webID].Variables["SESSION_KEY"]; !ok {
		t.Fatal("Copy changed its input")
	}
}

// A port number is open only once in this Kild, on whichever server (via, D436). So a copy, or the environment of a
// pull request, opens none anywhere, and says which ones it left out.
func TestCopyOpensNoPorts(t *testing.T) {
	src := fixture(t)
	src.Resources[apiID].Spec = spec(t, map[string]any{"source": map[string]any{"image": "nginx:1"}, "config": map[string]any{"domains": []any{
		map[string]any{"kind": "tcp", "host": "tcp.kild.localhost", "port": 25565, "publicPort": 25565, "via": "nd_1"},
		map[string]any{"kind": "udp", "host": "udp.kild.localhost", "port": 9987, "publicPort": 9987, "via": "nd_1"},
		map[string]any{"kind": "generated", "host": "api-a1b2.kild.localhost", "port": 80, "via": "cmp_1"}, // the publisher of a website's address (D126), no server
	}}})
	for name, o := range map[string]CopyOptions{"copy": {DomainSuffix: "staging"}, "pull request": {DomainSuffix: "pr-1", Fork: true}} {
		out, notes := Copy(src, o)
		list, _ := specOf(t, out.Resources[apiID])["config"].(map[string]any)["domains"].([]any)
		if len(list) != 1 || list[0].(map[string]any)["kind"] != "generated" || list[0].(map[string]any)["via"] != "cmp_1" {
			t.Errorf("%s: %v", name, list)
		}
		if got := noteKinds(notes)[NoteTCPProxy]; len(got) != 3 { // and that of Web
			t.Errorf("%s: left out without a word: %v", name, got)
		}
	}
}

func TestCopyForkPreview(t *testing.T) {
	off := false
	src := fixture(t)
	other := map[string]any{"source": map[string]any{"repo": "github.com/acme/other", "branch": "main"}, "config": map[string]any{"autoDeploy": true}}
	src.Resources["res_05other"] = &domain.Resource{Kind: domain.KindService, Name: "Other", Spec: spec(t, other)}
	out, notes := Copy(src, CopyOptions{DomainSuffix: "pr-12", DomainZone: "preview.example.dev", Repo: "acme/web", Branch: "feature/x", AutoDeploy: &off,
		Fork: true, SecretNames: regexp.MustCompile(`(?i)(secret|token|passw|key)`), BuildCache: "cmp_none"})
	if err := out.Validate(); err != nil {
		t.Fatal(err)
	}
	web, api := out.Resources[webID], out.Resources[apiID]
	if _, ok := web.Variables["API_TOKEN"]; ok {
		t.Fatal("fork got a secret-looking variable")
	}
	// UPSTREAM_TOKEN matches the pattern itself; CHAIN references it: both gone. WEB_HOST is a platform value: kept.
	if len(api.Variables) != 1 || api.Variables["WEB_HOST"].Value == "" {
		t.Fatalf("api variables: %v", api.Variables)
	}
	sp := specOf(t, web)
	if sp["source"].(map[string]any)["branch"] != "feature/x" || sp["config"].(map[string]any)["autoDeploy"] != false {
		t.Fatalf("branch/autoDeploy: %v", sp)
	}
	host := sp["config"].(map[string]any)["domains"].([]any)[0].(map[string]any)["host"]
	if host != "web-x7k2-pr-12.preview.example.dev" {
		t.Fatalf("preview host %v", host)
	}
	osp := specOf(t, out.Resources["res_05other"])
	if osp["source"].(map[string]any)["branch"] != "main" || osp["config"].(map[string]any)["autoDeploy"] != true {
		t.Fatalf("a service of another repository changed: %v", osp)
	}
	if specOf(t, api)["source"].(map[string]any)["branch"] != nil {
		t.Fatal("image service got a branch")
	}
	for _, id := range []string{webID, apiID, volID, dbID, "res_05other"} {
		if out.Resources[id].Bindings["buildCache"] != "cmp_none" {
			t.Fatalf("%s build cache binding: %v", id, out.Resources[id].Bindings)
		}
	}
	if k := noteKinds(notes); len(k[NoteSecret]) != 2 || len(k[NoteReference]) < 2 {
		t.Fatalf("notes: %v", k)
	}
}

func TestRenameHost(t *testing.T) {
	long := strings.Repeat("a", 60)
	for _, c := range []struct{ host, suffix, zone, want string }{
		{"web.kild.localhost", "staging", "", "web-staging.kild.localhost"},
		{"web.kild.localhost", "", "", "web.kild.localhost"},
		{"web.kild.localhost", "pr-3", "pr.example.dev.", "web-pr-3.pr.example.dev"},
		{"bare", "x", "", "bare-x"},
		{long + ".z.dev", "pr-123", "", strings.Repeat("a", 56) + "-pr-123.z.dev"},
		{"web.kild.localhost", "Feature/Login!", "", "web-feature-login.kild.localhost"},
	} {
		got := RenameHost(c.host, c.suffix, c.zone)
		if got != c.want {
			t.Errorf("RenameHost(%q, %q, %q) = %q, want %q", c.host, c.suffix, c.zone, got, c.want)
		}
		label, _, _ := strings.Cut(got, ".")
		if len(label) > 63 {
			t.Errorf("label too long: %q", label)
		}
	}
}

func TestRekey(t *testing.T) {
	src := fixture(t)
	src.Resources[webID].Volumes = []domain.VolumeAttachment{{Volume: volID, MountPath: "/data"}}
	out, m := Rekey(src, FreshIDs)
	if err := out.Validate(); err != nil {
		t.Fatal(err)
	}
	if len(m) != 4 || len(out.Resources) != 4 {
		t.Fatalf("map %v", m)
	}
	for old, n := range m {
		if old == n || out.Resources[n] == nil || out.Resources[n].Name != src.Resources[old].Name {
			t.Fatalf("%s → %s", old, n)
		}
	}
	if got := out.Resources[m[webID]].Volumes[0].Volume; got != m[volID] {
		t.Fatalf("attachment points at %s, want %s", got, m[volID])
	}
	if m[webID] >= m[apiID] || m[apiID] >= m[volID] || m[volID] >= m[dbID] {
		t.Fatalf("new ids lost the old order: %v", m)
	}
	// Derived hostnames are the same in the copy.
	before, after := domain.EffectiveHostnames(src), domain.EffectiveHostnames(out)
	for old, n := range m {
		if before[old] != after[n] {
			t.Fatalf("hostname of %s changed: %s → %s", old, before[old], after[n])
		}
	}
	if src.Resources[webID].Volumes[0].Volume != volID {
		t.Fatal("Rekey changed its input")
	}
}

// A copy (a duplicate, a PR preview) of a store with a public connection
// string is private, and a sync keeps who reaches the target from outside
// (P3c edge case 15, D317).
func TestConnectionStringStaysPrivateInCopies(t *testing.T) {
	kv := func(c map[string]any) *domain.Resource {
		return &domain.Resource{Kind: domain.KindKV, Name: "Sessions", Spec: spec(t, map[string]any{"config": map[string]any{"compat": c}})}
	}
	src := domain.NewDocument()
	src.Resources["res_01kv"] = kv(map[string]any{"enabled": true, "public": true, "addresses": []any{"203.0.113.7"}})
	src.Resources["res_02web"] = &domain.Resource{Kind: domain.KindService, Name: "Web", Variables: map[string]domain.Variable{
		"REDIS_URL": {Value: "${{ Sessions.REDIS_URL }}"}, "OUTSIDE": {Value: "${{ Sessions.REDIS_PUBLIC_URL }}"}}}
	compatOf := func(r *domain.Resource) map[string]any {
		return specOf(t, r)["config"].(map[string]any)["compat"].(map[string]any)
	}
	out, notes := Copy(src, CopyOptions{})
	if c := compatOf(out.Resources["res_01kv"]); c["public"] != nil || c["enabled"] != true || len(notes) != 2 || notes[0].Kind != NoteTCPProxy || notes[1].Kind != NoteReference || notes[1].Key != "OUTSIDE" {
		t.Fatalf("copy: %v, notes %v", c, notes)
	}
	if vs := out.Resources["res_02web"].Variables; len(vs) != 1 || vs["REDIS_URL"].Value == "" {
		t.Fatalf("the copy's variables: %v", vs)
	}
	if compatOf(src.Resources["res_01kv"])["public"] != true {
		t.Fatal("Copy changed its input")
	}
	target := domain.NewDocument()
	for _, on := range []bool{true, false} { // one that is off never opens with the sync that turns it on
		target.Resources["res_01kv"] = kv(map[string]any{"enabled": on, "public": true, "addresses": []any{"198.51.100.1"}})
		target.Resources["res_02web"] = src.Resources["res_02web"]
		plan := Plan(src, target, "staging")
		c := compatOf(plan.desired.Resources["res_01kv"])
		if c["enabled"] != true || (c["public"] == true) != on || c["addresses"].([]any)[0] != "198.51.100.1" {
			t.Fatalf("sync into one that is on=%v: %v", on, c)
		}
		if vs := plan.desired.Resources["res_02web"].Variables; len(vs) != 2 {
			t.Fatalf("the sync took the target's variables: %v", vs)
		}
	}
}
