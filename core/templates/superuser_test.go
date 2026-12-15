package templates_test

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/lu2000luk/kild/core/superuser"
	"github.com/lu2000luk/kild/core/templates"
)

// TestSuperuserBlocks (D77): x-kild.superuser is checked when the template
// loads (errors name the template and the field), kept only while its when
// holds, and staged as config.superuserSetup.
func TestSuperuserBlocks(t *testing.T) {
	bad := `services:
  app:
    image: nginx
    environment: { ADMIN_PASSWORD: x }
    x-kild:
      superuser:
        kind: url
        from:
          - logs: { regex: '(oops' }
x-kild: { version: 1 }
`
	_, err := templates.NewCatalog(fstest.MapFS{"bad.yaml": {Data: []byte(bad)}})
	if err == nil || !strings.Contains(err.Error(), "template bad.yaml") || !strings.Contains(err.Error(), "services.app.x-kild.superuser.from[0].logs.regex") {
		t.Fatalf("bad regex: %v", err)
	}
	misspelt := strings.Replace(strings.Replace(bad, "kind: url", "kind: credentials", 1), "- logs: { regex: '(oops' }", "- env: { password: ADMIN_PASSWORD_TYPO }", 1)
	if _, err := templates.Load([]byte(misspelt), "x"); err == nil || !strings.Contains(err.Error(), "ADMIN_PASSWORD_TYPO is not in the service's environment") {
		t.Fatalf("unknown variable: %v", err)
	}

	c := catalog(t)
	p, err := templates.Render(c.Get("pocketbase"), templates.RenderInput{Values: map[string]string{"SUPERUSER_EMAIL": "me@example.com"}, VolumeSize: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	su, _ := find(p, "pocketbase").Config["superuserSetup"].(*superuser.Setup)
	if su == nil || su.Kind != superuser.KindCredentials || len(su.From) != 3 || su.From[0].Env.Password != "PB_SUPERUSER_PASSWORD" || su.From[1].Logs.Rewrite != "public" || su.From[2].Command == nil {
		t.Fatalf("pocketbase superuser setup: %+v", su)
	}
	if !strings.Contains(su.From[2].Command.Run[2], "$(head") {
		t.Errorf("$$ in the command is a literal $: %q", su.From[2].Command.Run[2])
	}

	mc := c.Get("minecraft")
	for rcon, want := range map[string]bool{"false": false, "true": true} {
		p, err := templates.Render(mc, templates.RenderInput{Values: map[string]string{"EULA": "true", "RCON": rcon}, Adopt: c.Adopt, VolumeSize: 1 << 30})
		if err != nil {
			t.Fatal(err)
		}
		if _, got := find(p, "minecraft").Config["superuserSetup"]; got != want {
			t.Errorf("RCON %s: superuser setup present %v, want %v (x-kild.superuser.when)", rcon, got, want)
		}
	}
}
