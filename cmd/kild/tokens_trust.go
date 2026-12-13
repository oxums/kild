package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

const githubIssuer = "https://token.actions.githubusercontent.com"

type apiTrust struct {
	ID            string            `json:"id"`
	ProjectID     string            `json:"projectId"`
	Name          string            `json:"name"`
	Provider      string            `json:"provider,omitempty"`
	Issuer        string            `json:"issuer"`
	Audience      string            `json:"audience"`
	Subject       string            `json:"subject"`
	Claims        map[string]string `json:"claims,omitempty"`
	EnvironmentID string            `json:"environmentId,omitempty"`
	Scopes        []string          `json:"scopes,omitempty"`
	TTLSeconds    int               `json:"ttlSeconds"`
	OwnerID       string            `json:"ownerId"`
	Disabled      bool              `json:"disabled,omitempty"`
	LastUsedAt    *time.Time        `json:"lastUsedAt,omitempty"`
	LastSubject   string            `json:"lastSubject,omitempty"`
	Uses          int               `json:"uses"`
}

type apiCheck struct {
	Condition string `json:"condition"`
	Expected  string `json:"expected"`
	Actual    string `json:"actual"`
	Pass      bool   `json:"pass"`
	Detail    string `json:"detail,omitempty"`
}

type trustCreateFlags struct {
	project, env, name, issuer, audience, subject, ttl string
	github, branch, tag, ghEnv, ownerID                string
	pullRequest                                        bool
	claims, scopes                                     []string
}

// githubRule builds a rule for a GitHub repository. The subject pattern skips
// the repository part (old repos use repo:owner/name, repos created after
// July 2026 use repo:owner@id/name@id) and the repository claim pins it.
func githubRule(f trustCreateFlags) (subject string, claims map[string]string, err error) {
	repo := strings.Trim(strings.TrimPrefix(strings.TrimPrefix(f.github, "https://github.com/"), "github.com/"), "/")
	if strings.Count(repo, "/") != 1 || strings.ContainsAny(repo, "*? :") {
		return "", nil, &cliError{What: "Not a GitHub repository: " + strconv.Quote(f.github), Why: "--github takes owner/name.", Fix: "For example:", Cmd: "--github acme/shop", Code: "usage"}
	}
	claims = map[string]string{"repository": repo}
	if f.ownerID != "" {
		claims["repository_owner_id"] = f.ownerID
	}
	n := 0
	for _, set := range []bool{f.branch != "", f.tag != "", f.ghEnv != "", f.pullRequest} {
		if set {
			n++
		}
	}
	if n > 1 {
		return "", nil, &cliError{What: "Pick one of --branch, --tag, --environment, --pull-request", Why: "GitHub puts only one of them in the token's subject.", Fix: "For a deployment environment use:", Cmd: "--environment production", Code: "usage"}
	}
	switch {
	case f.ghEnv != "":
		return "repo:*:environment:" + strings.ReplaceAll(f.ghEnv, ":", "%3A"), claims, nil
	case f.tag != "":
		return "repo:*:ref:refs/tags/" + f.tag, claims, nil
	case f.pullRequest:
		return "repo:*:pull_request", claims, nil
	}
	return "repo:*:ref:refs/heads/" + firstNonEmpty(f.branch, "main"), claims, nil
}

func trustCommand() *cobra.Command {
	trust := &cobra.Command{
		Use:     "trust",
		Aliases: []string{"trusts", "federation"},
		Short:   "OIDC trust rules: let CI deploy with no stored secret",
		Long: `A trust rule lets CI exchange its OIDC token (GitHub Actions, GitLab, any OIDC issuer)
for a short-lived Kild token, so no long-lived secret lives in CI. The rule pins the issuer,
the audience, a subject pattern and claim conditions (globs: * matches anything, ? one
character). Issued tokens act as whoever saved the rule, bound to its environment (or the
whole project) and scopes. Creating a rule needs manage access to the project.

In the workflow: kild auth exchange (or set KILD_TRUST_ID and every kild command exchanges).`,
		Args: cobra.NoArgs,
	}
	var project string
	list := &cobra.Command{
		Use:   "list",
		Short: "List a project's trust rules",
		Example: `  kild tokens trust list --project shop
  kild tokens trust list --project shop --json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return runTrustList(cmd, project) },
	}
	list.Flags().StringVar(&project, "project", "", "project name or id (default: the linked one)")

	var cr trustCreateFlags
	create := &cobra.Command{
		Use:   "create",
		Short: "Add a trust rule (GitHub shortcut or any OIDC issuer)",
		Example: `  kild tokens trust create --project shop --env production --github acme/shop --branch main
  kild tokens trust create --project shop --env production --github acme/shop --environment production --owner-id 4242
  kild tokens trust create --project shop --env staging --github acme/shop --pull-request --scope deploy
  kild tokens trust create --project shop --name gitlab --issuer https://gitlab.com \
      --subject 'project_path:acme/shop:ref_type:branch:ref:main' --claim namespace_id=1234`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return runTrustCreate(cmd, cr) },
	}
	f := create.Flags()
	f.StringVar(&cr.project, "project", "", "project name or id (default: the linked one)")
	f.StringVar(&cr.env, "env", "", "bind issued tokens to this environment (default: the whole project)")
	f.StringVar(&cr.name, "name", "", "rule name (default from the repository and trigger)")
	f.StringVar(&cr.github, "github", "", "GitHub repository owner/name (sets issuer, subject and claims)")
	f.StringVar(&cr.branch, "branch", "", "GitHub: only runs on this branch (glob; default main)")
	f.StringVar(&cr.tag, "tag", "", "GitHub: only runs for this tag (glob, e.g. 'v*')")
	f.StringVar(&cr.ghEnv, "environment", "", "GitHub: only jobs in this deployment environment")
	f.BoolVar(&cr.pullRequest, "pull-request", false, "GitHub: only pull_request runs")
	f.StringVar(&cr.ownerID, "owner-id", "", "GitHub: pin repository_owner_id too (survives renames and account resurrection)")
	f.StringVar(&cr.issuer, "issuer", "", "OIDC issuer URL (the iss claim)")
	f.StringVar(&cr.audience, "audience", "", "required aud claim (default: the server's tokens.federation.default_audience)")
	f.StringVar(&cr.subject, "subject", "", "glob for the sub claim")
	f.StringArrayVar(&cr.claims, "claim", nil, "claim condition name=glob (repeat)")
	f.StringSliceVar(&cr.scopes, "scope", nil, "scopes of issued tokens (repeat; default: everything but manage)")
	f.StringVar(&cr.ttl, "ttl", "", "lifetime of issued tokens, e.g. 15m (default: the server's)")
	_ = create.RegisterFlagCompletionFunc("project", completeProjects)
	_ = create.RegisterFlagCompletionFunc("env", completeEnvs)

	var delProject string
	del := &cobra.Command{
		Use:   "delete <rule>",
		Short: "Delete a trust rule (asks first; --yes for scripts)",
		Example: `  kild tokens trust delete "main deploys" --project shop
  kild tokens trust delete trust_01J… --project shop --yes`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return runTrustDelete(cmd, delProject, args[0]) },
	}
	del.Flags().StringVar(&delProject, "project", "", "project name or id (default: the linked one)")

	var tProject, tToken, tClaims string
	var tVerify bool
	test := &cobra.Command{
		Use:   "test <rule>",
		Short: "Dry-run a rule against a JWT or claims and see which conditions pass",
		Example: `  kild tokens trust test "main deploys" --project shop --jwt eyJhbGciOi…
  pbpaste | kild tokens trust test trust_01J… --project shop --jwt - --verify
  kild tokens trust test trust_01J… --project shop --claims '{"iss":"https://token.actions.githubusercontent.com","aud":"kild","sub":"repo:acme/shop:ref:refs/heads/main"}'`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTrustTest(cmd, tProject, args[0], tToken, tClaims, tVerify)
		},
	}
	tf := test.Flags()
	tf.StringVar(&tProject, "project", "", "project name or id (default: the linked one)")
	tf.StringVar(&tToken, "jwt", "", "the JWT to test (- reads stdin)")
	tf.StringVar(&tClaims, "claims", "", "claims as a JSON object instead of a token (- reads stdin)")
	tf.BoolVar(&tVerify, "verify", false, "also check the token's signature and expiry against the issuer")

	for _, c := range []*cobra.Command{list, create, del, test} {
		_ = c.RegisterFlagCompletionFunc("project", completeProjects)
		trust.AddCommand(cli(clientFlags(c)))
	}
	return trust
}

// projectArg resolves --project, or the linked directory's project.
func projectArg(cmd *cobra.Command, c *apiClient, project string) (apiProject, error) {
	if project == "" {
		if l, _ := findLink("."); l != nil {
			return apiProject{ID: l.ProjectID, Name: l.ProjectName}, nil
		}
		return apiProject{}, &cliError{What: "Which project?", Why: "No --project, and this directory is not linked.", Fix: "Name it:", Cmd: "--project <name>", Code: "usage"}
	}
	ps, _, err := listProjects(cmd.Context(), c)
	if err != nil {
		return apiProject{}, err
	}
	return match("project", project, ps, func(p apiProject) string { return p.ID }, func(p apiProject) string { return p.Name })
}

func fetchTrusts(cmd *cobra.Command, c *apiClient, projectID string) ([]apiTrust, error) {
	var list []apiTrust
	err := c.do(cmd.Context(), http.MethodGet, "/v1/projects/"+url.PathEscape(projectID)+"/token-trusts", nil, nil, &list)
	return list, err
}

func findTrust(cmd *cobra.Command, c *apiClient, projectID, want string) (apiTrust, error) {
	list, err := fetchTrusts(cmd, c, projectID)
	if err != nil {
		return apiTrust{}, err
	}
	return match("trust rule", want, list, func(t apiTrust) string { return t.ID }, func(t apiTrust) string { return t.Name })
}

func runTrustList(cmd *cobra.Command, project string) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	p, err := projectArg(cmd, c, project)
	if err != nil {
		return err
	}
	list, err := fetchTrusts(cmd, c, p.ID)
	if err != nil {
		return err
	}
	if flagJSON {
		return printJSON(list)
	}
	t := stdout
	if len(list) == 0 {
		t.step("trust", gInfo, p.Name+" has no trust rules")
		t.step("", gNone, t.paint(rAccent, "kild tokens trust create --project "+p.Name+" --github owner/repo --branch main"))
		return nil
	}
	names := projectNames(cmd.Context(), c)
	for _, tr := range list {
		g := gOK
		if tr.Disabled {
			g = gInfo
		}
		used := "never used"
		if tr.LastUsedAt != nil {
			used = fmt.Sprintf("used %s by %s (%d tokens)", ago(*tr.LastUsedAt), tr.LastSubject, tr.Uses)
		}
		t.step("trust", g, t.paint(rBold, tr.Name)+t.paint(rDim, t.dot()+tr.ID+ifStr(tr.Disabled, t.dot()+"disabled", "")))
		t.note("", "issuer "+tr.Issuer+t.dot()+"aud "+tr.Audience)
		t.note("", "sub "+tr.Subject)
		keys := make([]string, 0, len(tr.Claims))
		for k := range tr.Claims {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			t.note("", k+" "+tr.Claims[k])
		}
		where := p.Name + " (whole project)"
		if tr.EnvironmentID != "" {
			where = firstNonEmpty(names[tr.EnvironmentID], tr.EnvironmentID)
		}
		t.note("", where+t.dot()+firstNonEmpty(strings.Join(tr.Scopes, ","), "all scopes")+t.dot()+fmt.Sprintf("%dm tokens", tr.TTLSeconds/60)+t.dot()+used)
	}
	return nil
}

func runTrustCreate(cmd *cobra.Command, f trustCreateFlags) error {
	ctx := cmd.Context()
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	p, err := projectArg(cmd, c, f.project)
	if err != nil {
		return err
	}
	body := map[string]any{"provider": "custom", "issuer": f.issuer, "subject": f.subject, "audience": f.audience, "scopes": f.scopes}
	claims := map[string]string{}
	if f.github != "" {
		if f.issuer != "" && f.issuer != githubIssuer {
			return &cliError{What: "--github and --issuer disagree", Why: "--github always uses " + githubIssuer + ".", Fix: "Drop --issuer.", Code: "usage"}
		}
		sub, cl, err := githubRule(f)
		if err != nil {
			return err
		}
		if f.subject != "" {
			sub = f.subject
		}
		claims = cl
		body["provider"], body["issuer"], body["subject"] = "github", githubIssuer, sub
		if f.name == "" {
			trigger := "branch " + firstNonEmpty(f.branch, "main")
			switch {
			case f.ghEnv != "":
				trigger = "environment " + f.ghEnv
			case f.tag != "":
				trigger = "tags " + f.tag
			case f.pullRequest:
				trigger = "pull requests"
			}
			f.name = "GitHub " + strings.TrimPrefix(cl["repository"], "") + " · " + trigger
		}
	} else if f.issuer == "" || f.subject == "" {
		return &cliError{What: "A trust rule needs an issuer and a subject", Why: "Without --github, name the OIDC issuer and a subject pattern.",
			Fix: "For GitHub Actions the shortcut does both:", Cmd: "kild tokens trust create --project " + p.Name + " --github owner/repo --branch main", Code: "usage"}
	}
	for _, kv := range f.claims {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return &cliError{What: "Can't read --claim " + strconv.Quote(kv), Why: "It takes name=glob.", Fix: "For example:", Cmd: "--claim repository_owner_id=4242", Code: "usage"}
		}
		claims[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	body["claims"] = claims
	if f.name == "" {
		if !interactive() {
			return needInput("A rule name", "--name \"<name>\"")
		}
		if err := ask("name", "Rule name", "e.g. GitHub deploys from main", &f.name, false, nil); err != nil {
			return err
		}
	}
	body["name"] = f.name
	if f.ttl != "" {
		d, err := parseDays(f.ttl)
		if err != nil || d <= 0 {
			return &cliError{What: "Can't read --ttl " + strconv.Quote(f.ttl), Why: "It is not a duration.", Fix: "For example:", Cmd: "--ttl 15m", Code: "usage"}
		}
		body["ttlSeconds"] = int(d / time.Second)
	}
	where := p.Name + " (whole project)"
	if f.env != "" {
		_, envID, label, err := resolveBinding(ctx, c, p.ID, f.env)
		if err != nil {
			return err
		}
		body["environmentId"], where = envID, label
	}
	var tr apiTrust
	if err := c.do(ctx, http.MethodPost, "/v1/projects/"+url.PathEscape(p.ID)+"/token-trusts", nil, body, &tr); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(tr)
	}
	t := stdout
	t.step("trust", gOK, "Added "+t.paint(rBold, tr.Name)+t.paint(rDim, t.dot()+tr.ID+t.dot()+where))
	t.note("", "sub "+tr.Subject+t.dot()+"aud "+tr.Audience)
	t.blank()
	snippet := []string{
		"permissions:",
		"  id-token: write   # lets the job request an OIDC token",
		"  contents: read",
		"env:",
		"  KILD_URL: " + c.base.String(),
		"  KILD_TRUST_ID: " + tr.ID + "   # kild exchanges the job's OIDC token itself",
		"  KILD_AUDIENCE: " + tr.Audience,
		"steps:",
		"  - run: kild up --yes",
	}
	if tr.Provider != "github" {
		snippet = []string{"export KILD_URL=" + c.base.String(), "export KILD_TRUST_ID=" + tr.ID, "export KILD_OIDC_TOKEN=<the job's OIDC token for audience " + tr.Audience + ">", "kild up --yes"}
	}
	t.panel("Use it in CI", snippet)
	return nil
}

func runTrustDelete(cmd *cobra.Command, project, want string) error {
	ctx := cmd.Context()
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	p, err := projectArg(cmd, c, project)
	if err != nil {
		return err
	}
	tr, err := findTrust(cmd, c, p.ID, want)
	if err != nil {
		return err
	}
	if !flagYes {
		if !interactive() {
			return &cliError{What: "Deleting needs confirmation", Why: "CI using " + strconv.Quote(tr.Name) + " stops deploying and there is no terminal to ask in.", Fix: "Confirm with --yes:", Cmd: "kild tokens trust delete " + tr.ID + " --project " + p.Name + " --yes", Code: "confirmation_required"}
		}
		ok, err := confirm("delete", fmt.Sprintf("Delete trust rule %q? CI using it can no longer get tokens.", tr.Name), false)
		if err != nil {
			return err
		}
		if !ok {
			stderr.step("", gCancel, "Kept the rule")
			return nil
		}
	}
	q := url.Values{"confirm": {tr.Name}}
	if err := c.do(ctx, http.MethodDelete, "/v1/projects/"+url.PathEscape(p.ID)+"/token-trusts/"+url.PathEscape(tr.ID), q, nil, nil); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(map[string]any{"deleted": tr})
	}
	stderr.step("trust", gOK, "Deleted "+strconv.Quote(tr.Name)+stderr.paint(rDim, stderr.dot()+"tokens it issued expire within minutes"))
	return nil
}

func readArg(v string) (string, error) {
	if v != "-" {
		return v, nil
	}
	b, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	return strings.TrimSpace(string(b)), err
}

func runTrustTest(cmd *cobra.Command, project, want, token, claims string, verify bool) error {
	ctx := cmd.Context()
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	p, err := projectArg(cmd, c, project)
	if err != nil {
		return err
	}
	tr, err := findTrust(cmd, c, p.ID, want)
	if err != nil {
		return err
	}
	body := map[string]any{"trustId": tr.ID, "verify": verify}
	switch {
	case token != "":
		if body["token"], err = readArg(token); err != nil {
			return err
		}
	case claims != "":
		raw, err := readArg(claims)
		if err != nil {
			return err
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			return &cliError{What: "--claims is not a JSON object", Why: err.Error(), Fix: "Pass the token's claims, e.g.:", Cmd: `--claims '{"sub":"repo:acme/shop:ref:refs/heads/main","aud":"kild"}'`, Code: "usage"}
		}
		body["claims"] = m
	default:
		return &cliError{What: "Nothing to test", Why: "Pass a JWT or its claims.", Fix: "In GitHub Actions, print the job's token claims and paste them:", Cmd: "--jwt <token>   or   --claims '{…}'", Code: "usage"}
	}
	var out struct {
		Match   bool       `json:"match"`
		Checks  []apiCheck `json:"checks"`
		Subject string     `json:"subject"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/projects/"+url.PathEscape(p.ID)+"/token-trusts/test", nil, body, &out); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(out)
	}
	t := stdout
	for _, ch := range out.Checks {
		g := gOK
		if !ch.Pass {
			g = gFail
		}
		line := ch.Condition + t.paint(rDim, t.dot()+"want "+firstNonEmpty(ch.Expected, "—")+t.dot()+"got "+firstNonEmpty(ch.Actual, "(missing)"))
		t.step("", g, line)
		if ch.Detail != "" {
			t.note("", ch.Detail)
		}
	}
	t.blank()
	if out.Match {
		t.step("match", gOK, "This token would get a Kild token from "+strconv.Quote(tr.Name))
		return nil
	}
	return &cliError{What: "The rule does not accept this token", Why: "The conditions marked ✖ failed.", Fix: "Adjust the rule (kild tokens trust delete, then create) or the workflow (branch, environment, audience).", Code: "no_match"}
}
