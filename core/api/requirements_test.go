package api_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/agent"
	"github.com/lu2000luk/kild/core/api"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/require"
)

// f/req-test declares one requirement this machine has (go, which runs the tests) and one it lacks, with a root
// recipe, a user recipe and one for another OS.
func init() {
	sdk.Register("f/req-test", func(env *sdk.Env) (*sdk.Plugin, error) {
		return &sdk.Plugin{
			Info: sdk.Info{ID: "f/req-test", Kind: "function", Version: "0.0.1", DisplayName: "Requirements test",
				Contracts: map[string][]string{"function": {"1.0"}}, InstanceSchema: []byte(`{"type":"object","properties":{}}`), ConfigVersion: 1,
				Requirements: []require.Requirement{
					{Name: "go", Binaries: []string{"go"}, Recipes: []require.Recipe{{ID: "any", Label: "Anywhere", Command: "echo go"}}},
					{Name: "kild-missing", Binaries: []string{"kild-no-such-program"}, Recipes: []require.Recipe{
						{ID: "root", Label: "System-wide", Command: "sudo true", NeedsRoot: true},
						{ID: "user", Label: "For this user", Command: "echo installed-by-kild"},
						{ID: "elsewhere", Label: "Another OS", OS: []string{"kild-os"}, Command: "echo no"},
					}},
				}},
			Configure: func(context.Context, json.RawMessage) error { return nil },
			Mount:     func(*http.ServeMux, ...connect.HandlerOption) {},
		}, nil
	})
}

func TestRequirementsReportAndRefusals(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	var rep require.RequirementReport
	owner.ok("GET", "/v1/components/catalog/requirements?component=f/req-test&fresh=true", nil, &rep)
	if rep.Host != "server" || rep.Missing != 1 || len(rep.Requirements) != 2 || rep.HostFacts == nil {
		t.Fatalf("report %+v", rep)
	}
	if goReq := rep.Requirements[0]; !goReq.Met || goReq.Path == "" || goReq.Recipes[0].Runnable {
		t.Fatalf("go should be met, its recipe not runnable: %+v", goReq)
	}
	miss := rep.Requirements[1]
	byID := map[string]require.RecipeChoice{}
	for _, c := range miss.Recipes {
		byID[c.ID] = c
	}
	if miss.Met || miss.Recipe != "root" || byID["root"].Runnable || !strings.Contains(byID["root"].NotRunnable, "root") {
		t.Fatalf("missing one: %+v", miss)
	}
	if byID["elsewhere"].Applies || byID["elsewhere"].Runnable {
		t.Fatalf("a recipe for another OS must not apply: %+v", byID["elsewhere"])
	}

	// The catalog carries the same report.
	var cat []struct {
		Definition   struct{ ID string }
		Requirements *require.RequirementReport
	}
	owner.ok("GET", "/v1/components/catalog", nil, &cat)
	for _, e := range cat {
		if e.Definition.ID == "f/req-test" && (e.Requirements == nil || e.Requirements.Missing != 1) {
			t.Fatalf("catalog entry: %+v", e.Requirements)
		}
	}

	install := func(req, recipe string) map[string]any {
		return map[string]any{"component": "f/req-test", "requirement": req, "recipe": recipe}
	}
	owner.fails(404, "not_found", "POST", "/v1/components/catalog/requirements/install", install("kild-missing", "rm -rf /"))
	owner.fails(404, "not_found", "POST", "/v1/components/catalog/requirements/install", install("nope", "user"))
	owner.fails(409, "install_refused", "POST", "/v1/components/catalog/requirements/install", install("kild-missing", "root"))
	owner.fails(409, "install_refused", "POST", "/v1/components/catalog/requirements/install", install("kild-missing", "elsewhere"))
	owner.fails(409, "install_refused", "POST", "/v1/components/catalog/requirements/install", install("go", "any")) // already installed

	eve := h.user(owner, "eve@example.com", "user")
	eve.fails(403, "", "POST", "/v1/components/catalog/requirements/install", install("kild-missing", "user"))
}

// A runnable recipe streams its output, then the exit code and the requirement checked again.
func TestRequirementInstallStreams(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil || os.Geteuid() == 0 {
		t.Skip("needs sh and a non-root user")
	}
	h := newHarness(t)
	owner := h.setupOwner()
	res := owner.do("POST", "/v1/components/catalog/requirements/install", map[string]any{"component": "f/req-test", "requirement": "kild-missing", "recipe": "user"}, nil)
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK || !strings.Contains(res.Header.Get("Content-Type"), "ndjson") {
		t.Fatalf("status %d %s", res.StatusCode, res.Header.Get("Content-Type"))
	}
	var out strings.Builder
	var last map[string]json.RawMessage
	sc := bufio.NewScanner(res.Body)
	for sc.Scan() {
		var line map[string]json.RawMessage
		if err := json.Unmarshal(sc.Bytes(), &line); err != nil {
			t.Fatalf("line %q: %v", sc.Text(), err)
		}
		if s, ok := line["stdout"]; ok {
			out.Write(s)
		}
		last = line
	}
	if !strings.Contains(out.String(), "installed-by-kild") || string(last["exitCode"]) != "0" {
		t.Fatalf("output %q, last %v", out.String(), last)
	}
	var st require.RequirementStatus
	if err := json.Unmarshal(last["status"], &st); err != nil || st.Name != "kild-missing" || st.Met {
		t.Fatalf("status after: %s", last["status"])
	}
}

// With an agent, the root components are checked there; an agent that can't check says how to fix it.
func TestRequirementsOnAgentUnchecked(t *testing.T) {
	saved := agent.HostSide
	agent.HostSide = append(append([]string{}, saved...), "f/req-test") // as if the agent ran it
	t.Cleanup(func() { agent.HostSide = saved })
	h := newHarness(t, func(o *api.Options) { o.Agent = &fakeAgent{} })
	owner := h.setupOwner()
	var rep require.RequirementReport
	owner.ok("GET", "/v1/components/catalog/requirements?component=f/req-test", nil, &rep)
	if rep.Host != "agent" || len(rep.Requirements) == 0 {
		t.Fatalf("report %+v", rep)
	}
	for _, st := range rep.Requirements {
		if st.Checked || !strings.Contains(st.Problem, "restart") {
			t.Errorf("%s: %+v", st.Name, st)
		}
		for _, c := range st.Recipes {
			if c.Runnable {
				t.Errorf("%s/%s runnable on the agent", st.Name, c.ID)
			}
		}
	}
	owner.fails(409, "install_refused", "POST", "/v1/components/catalog/requirements/install",
		map[string]any{"component": "f/req-test", "requirement": "kild-missing", "recipe": "user"})
}
