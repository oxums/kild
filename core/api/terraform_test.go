package api_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/api"
)

// TestTerraformKinds: the provider has an attribute for every setting, made
// from this copy of the settings schemas.
func TestTerraformKinds(t *testing.T) {
	const file = "../../sdk/terraform/internal/provider/kinds.json"
	want, err := json.MarshalIndent(api.IaCKinds(), "", " ")
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("KILD_UPDATE_TERRAFORM") == "1" {
		if err := os.WriteFile(file, append(want, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var got, exp any
	if json.Unmarshal(b, &got) != nil || json.Unmarshal(want, &exp) != nil || !reflect.DeepEqual(got, exp) {
		t.Errorf("%s is out of date: run KILD_UPDATE_TERRAFORM=1 go test ./core/api -run TestTerraformKinds, then just terraform-docs", file)
	}
}

// TestTerraformProvider runs the provider's own tests against this server, in
// memory and with the fake components. The provider is another module, so this
// builds it: only with KILD_TEST_TERRAFORM=1 (just test-terraform).
func TestTerraformProvider(t *testing.T) {
	if os.Getenv("KILD_TEST_TERRAFORM") == "" {
		t.Skip("KILD_TEST_TERRAFORM=1 runs it")
	}
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("bank")
	o := oneEnv{owner, p.Environment.ID}
	dev := o.editor(p)
	o.protect()
	secret := func(c *client) string {
		var tok struct{ Secret string }
		c.ok("POST", "/v1/me/tokens", map[string]any{"type": "pat", "name": "terraform", "expiresAt": inAnHour()}, &tok)
		return tok.Secret
	}
	cmd := exec.Command("go", "test", "./...", "-count=1")
	cmd.Dir = "../../sdk/terraform"
	cmd.Env = append(os.Environ(), "KILD_TF_TEST_URL="+h.srv.URL, "KILD_TF_TEST_TOKEN="+secret(owner), "KILD_TF_TEST_EDITOR="+secret(dev.client), "KILD_TF_TEST_PROTECTED="+o.env)
	if run := os.Getenv("KILD_TEST_TERRAFORM"); run != "1" { // or the names of the tests
		cmd.Args = append(cmd.Args, "-run", run)
	}
	out, err := cmd.CombinedOutput()
	if err != nil || strings.Contains(string(out), "no test files\nFAIL") {
		t.Errorf("%v\n%s", err, out)
	}
}
