package parity

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

// Signed push webhooks from the source provider (kild dev runs g/fake, whose
// webhook format is in plugins/source/fake: x-kild-event, x-kild-signature).

type commitDeployment struct {
	ID, State, Message, CommitSha, Title string
}

// sendWebhook posts a g/fake delivery, signed with secret when it is not empty.
func sendWebhook(t *testing.T, c *client, event, secret string, body map[string]any) int {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", c.base+"/webhooks/fake", strings.NewReader(string(b)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-kild-event", event)
	if secret != "" {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(b)
		req.Header.Set("x-kild-signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	return res.StatusCode
}

func TestBuildPushWebhook(t *testing.T) {
	c := item(t, "build.push-webhook")
	var comps []struct{ ID, Component string }
	c.ok(t, "GET", "/v1/components", nil, &comps)
	src := ""
	for _, x := range comps {
		if x.Component == "g/fake" {
			src = x.ID
		}
	}
	if src == "" {
		t.Fatal("kild dev runs no g/fake source instance")
	}
	const secret = "parity-webhook-secret"
	c.ok(t, "PUT", "/v1/components/"+src+"/config", map[string]any{"config": map[string]any{"webhookSecret": secret}}, nil)
	t.Cleanup(func() {
		_ = c.call("PUT", "/v1/components/"+src+"/config", map[string]any{"config": map[string]any{"webhookSecret": ""}}, nil)
	})

	name := fmt.Sprintf("hooked-%d", seq.Add(1))
	p := newProject(t, c)
	id := p.create(t, map[string]any{"name": name, "kind": "service", "source": map[string]string{"repo": "github.com/acme/" + name, "branch": "main"}})
	p.apply(t, true, "parity: first deploy")
	p.waitActive(t, id)
	listDeps := func() []commitDeployment {
		var out []commitDeployment
		c.ok(t, "GET", "/v1/resources/"+id+"/deployments", nil, &out)
		return out
	}
	before := len(listDeps())

	push := func(branch, commit string) map[string]any {
		return map[string]any{"repository": "acme/" + name, "ref": "refs/heads/" + branch, "commit": commit, "before": strings.Repeat("0", 40),
			"author": "parity", "message": "parity push " + commit[:7]}
	}
	good := "1234567" + strings.Repeat("a", 33)
	if code := sendWebhook(t, c, "push", "", push("main", good)); code != 401 {
		t.Errorf("an unsigned webhook answered %d, want 401", code)
	}
	if code := sendWebhook(t, c, "push", "wrong-secret", push("main", good)); code != 401 {
		t.Errorf("a badly signed webhook answered %d, want 401", code)
	}
	other := "7654321" + strings.Repeat("b", 33)
	if code := sendWebhook(t, c, "push", secret, push("feature", other)); code != 202 {
		t.Fatalf("a signed push to another branch answered %d, want 202", code)
	}
	if code := sendWebhook(t, c, "push", secret, push("main", good)); code != 202 {
		t.Fatalf("a signed push to the tracked branch answered %d, want 202", code)
	}

	var d commitDeployment
	eventually(t, func() string {
		return fmt.Sprintf("no deployment of commit %s after the signed push (last: %+v)", good[:7], d)
	}, func() bool {
		for _, x := range listDeps() {
			if x.CommitSha == good {
				d = x
				return true
			}
		}
		return false
	})
	p.waitStatus(t, id, "active on the pushed commit", func(s status) bool { return s.State == "active" && s.DeploymentID == d.ID })
	for _, x := range listDeps() {
		if x.CommitSha == other {
			t.Errorf("a push to another branch deployed: %+v", x)
		}
	}
	if n := len(listDeps()); n < before+1 {
		t.Errorf("%d deployments after the push, had %d", n, before)
	}
}
