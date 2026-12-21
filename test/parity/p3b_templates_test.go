package parity

import (
	"strings"
	"testing"
)

// P3b template hub and export (docs/30, templates builder, D215, D287-D290):
// the hub lists the bundled index; an environment with a service wired to a
// bundled Postgres is exported (no secret in the file), saved to the
// workspace, and deployed into an empty environment, which gets the same
// resources, the same wire and a new password.

func TestTemplateExportParity(t *testing.T) {
	c := item(t, "templates.export-round-trip")
	var hub []struct {
		ID       string
		Services []struct{ Key string }
	}
	c.ok(t, "GET", "/v1/templates/hub", nil, &hub)
	if len(hub) == 0 || hub[0].ID != "postgres" || len(hub[0].Services) == 0 {
		t.Fatalf("hub: %d entries; want the bundled index, postgres first", len(hub))
	}

	p := newProject(t, c)
	pg := p.deployTemplate(t, map[string]any{"templateId": "postgres"}).IDs["postgres"]
	web := p.service(t, "web", nil, map[string]string{"DATABASE_URL": "${{ Postgres.DATABASE_URL }}", "LOG_LEVEL": "info"})
	p.apply(t, false, "parity: template export")

	var x struct {
		Source  string
		Secrets []struct{ Name, Choice string }
		Omitted []struct{ Kind string }
	}
	c.ok(t, "POST", p.envPath()+"/template/export", map[string]any{"services": []string{web, pg}, "title": "Parity shop"}, &x)
	got, _ := p.resolved(t, pg)
	if pw := got["POSTGRES_PASSWORD"].Value; pw != "" && strings.Contains(x.Source, pw) {
		t.Fatalf("the database password is in the exported file")
	}
	if !strings.Contains(x.Source, "${{ postgres.DATABASE_URL }}") || !strings.Contains(x.Source, "LOG_LEVEL: info") {
		t.Fatalf("export lost the wire or a value:\n%s", x.Source)
	}

	var ws struct{ WorkspaceID string }
	c.ok(t, "GET", "/v1/projects/"+p.ID, nil, &ws)
	var saved struct{ ID string }
	c.ok(t, "POST", "/v1/workspaces/"+ws.WorkspaceID+"/templates", map[string]any{"source": x.Source}, &saved)
	defer func() { _ = c.call("DELETE", "/v1/workspaces/"+ws.WorkspaceID+"/templates/"+saved.ID, nil, nil) }()
	var back struct{ Source string }
	c.ok(t, "GET", "/v1/workspaces/"+ws.WorkspaceID+"/templates/"+saved.ID, nil, &back)

	q := newProject(t, c)
	ids := q.deployTemplate(t, map[string]any{"source": back.Source}).IDs
	q.apply(t, false, "parity: template from export")
	v := q.view(t)
	names := map[string]bool{}
	for _, r := range v.Resources {
		names[r.Name] = true
	}
	if !names["web"] || !names["Postgres"] || ids["web"] == "" || ids["postgres"] == "" {
		t.Fatalf("the copy has %v (ids %v); want web and Postgres", names, ids)
	}
	if len(v.Wires) == 0 {
		t.Errorf("the copy has no wire between web and Postgres")
	}
}
