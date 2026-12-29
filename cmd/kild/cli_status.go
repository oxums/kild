package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/domain"
)

type apiDeployment struct {
	ID         string     `json:"id"`
	ResourceID string     `json:"resourceId"`
	State      string     `json:"state"`
	Step       string     `json:"step,omitempty"`
	Title      string     `json:"title"`
	Message    string     `json:"message,omitempty"`
	CommitSha  string     `json:"commitSha,omitempty"`
	CreatedAt  time.Time  `json:"createdAt"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
}

// kept is deploy.Kept, which the slim CLI does not link: replaced, and here for the workflow runs that began in it.
func (d *apiDeployment) kept() bool {
	return d.State == "draining" && slices.Contains([]string{"held", "waking", "awake"}, d.Step)
}

// stateGlyph is how a deployment state reads at a glance.
func stateGlyph(state string) glyph {
	switch state {
	case "active", "sleeping":
		return gOK
	case "queued", "waiting", "building", "deploying":
		return gActive
	case "failed", "crashed":
		return gFail
	case "draining", "paused":
		return gWarn
	}
	return gInfo
}

// shownState is the state in words and its glyph. A deployment that is active while nothing
// listens on its port says so in its message (core/deploy/listen.go, D400).
func shownState(state, message string) (string, glyph) {
	switch w := domain.ListenWord(domain.DeploymentState(state), message); w {
	case "":
		return state, stateGlyph(state)
	case "starting":
		return w, gActive
	default:
		return w, gWarn
	}
}

// terminal: the deployment will not change state on its own any more.
func terminal(state string) bool {
	switch state {
	case "active", "sleeping", "paused", "failed", "crashed", "removed", "skipped", "cancelled":
		return true
	}
	return false
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

func init() {
	root.AddCommand(cli(clientFlags(&cobra.Command{
		Use:   "status",
		Short: "Show the server, your login, the linked service and its latest deployment",
		Example: `  kild status
  kild status --json | jq .deployment.state`,
		Args: cobra.NoArgs,
		RunE: runStatus,
	})))
}

func runStatus(cmd *cobra.Command, _ []string) error {
	ctx := cmd.Context()
	out := map[string]any{"cliVersion": versionString()}
	t := stdout
	if !flagJSON {
		t.brand("Status")
	}
	l, err := findLink(".")
	if err != nil {
		return err
	}
	c, err := newClient(cmd, false)
	var ce *cliError
	if errors.As(err, &ce) && ce.Code == "not_signed_in" {
		if flagJSON {
			out["link"] = l
			return printJSON(out)
		}
		t.step("server", gInfo, "Not signed in")
		t.step("", gNone, t.paint(rAccent, "kild link https://your-kild-server"))
		if l != nil {
			t.step("link", gInfo, shortPath(l.dir)+t.paint(rDim, t.dot()+l.ProjectName+" / "+l.EnvironmentName+" / "+l.ServiceName))
		}
		return nil
	}
	if err != nil {
		return err
	}
	var h apiHealth
	if err := c.do(ctx, http.MethodGet, "/v1/health", nil, nil, &h); err != nil {
		return err
	}
	out["server"], out["version"], out["instance"] = c.base.String(), h.Version, c.name
	if !flagJSON {
		t.step("server", gOK, firstNonEmpty(c.name, c.base.Host)+t.paint(rDim, t.dot()+c.base.String()+t.dot()+"Kild "+h.Version+t.dot()+"CLI "+versionString()))
	}
	if c.token == "" {
		if !flagJSON {
			t.step("user", gInfo, "Not signed in")
			t.step("", gNone, t.paint(rAccent, "kild login "+firstNonEmpty(c.name, c.base.String())))
		}
	} else {
		var me apiUser
		if err := c.do(ctx, http.MethodGet, "/v1/me", nil, nil, &me); err != nil {
			return err
		}
		out["user"] = me
		if !flagJSON {
			t.step("user", gOK, me.info().String()+t.paint(rDim, t.dot()+me.Role+t.dot()+"instance "+c.name))
		}
	}
	out["link"] = l
	if l != nil {
		out["linkDir"] = l.dir
	}
	if l == nil {
		if flagJSON {
			return printJSON(out)
		}
		t.step("link", gInfo, "This directory is not attached to a service")
		t.step("", gNone, t.paint(rAccent, "kild attach"))
		return nil
	}
	if !flagJSON {
		t.step("link", gInfo, shortPath(l.dir))
		t.step("proj", gInfo, l.ProjectName+" / "+l.EnvironmentName)
	}
	if l.ServiceID == "" || c.token == "" {
		if flagJSON {
			return printJSON(out)
		}
		return nil
	}
	v, err := envView(ctx, c, l.EnvironmentID)
	if err != nil {
		return err
	}
	var res *apiResource
	for i := range v.Resources {
		if v.Resources[i].ID == l.ServiceID {
			res = &v.Resources[i]
		}
	}
	if res == nil {
		return &cliError{What: "The linked service is gone", Why: fmt.Sprintf("%s (%s) is no longer in %s / %s: it was deleted or moved.", l.ServiceName, l.ServiceID, l.ProjectName, l.EnvironmentName),
			Fix: "Attach another one:", Cmd: "kild attach", Code: "not_found"}
	}
	out["service"] = res
	var deps []apiDeployment
	if err := c.do(ctx, http.MethodGet, "/v1/resources/"+url.PathEscape(res.ID)+"/deployments", url.Values{"limit": {"1"}}, nil, &deps); err != nil {
		return err
	}
	if len(deps) > 0 {
		out["deployment"] = deps[0]
	}
	if flagJSON {
		return printJSON(out)
	}
	state := "never deployed"
	g := gInfo
	if res.Status != nil {
		state, g = shownState(res.Status.State, res.Status.Message)
		if res.Status.LastDeployFailed {
			g = gWarn
		}
		state += t.dot() + "since " + ago(res.Status.Since)
	}
	t.step("svc", g, resName(*res)+t.paint(rDim, t.dot()+res.Kind+t.dot()+state))
	if res.Status != nil && res.Status.Message != "" && g != gOK {
		t.note("", res.Status.Message)
	}
	if len(deps) > 0 {
		d := deps[0]
		state, g := shownState(d.State, d.Message)
		t.step("deploy", g, firstNonEmpty(d.Title, "Deployment")+t.paint(rDim, t.dot()+state+t.dot()+ago(d.CreatedAt)+t.dot()+d.ID))
	}
	if res.URL != "" {
		t.step("url", gInfo, t.paint(rAccent, res.URL))
	}
	return nil
}
