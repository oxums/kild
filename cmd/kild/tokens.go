package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// apiTokenFull is a token as the token commands show it.
type apiTokenFull struct {
	ID            string     `json:"id"`
	Type          string     `json:"type"`
	Name          string     `json:"name"`
	EnvironmentID string     `json:"environmentId,omitempty"`
	ProjectID     string     `json:"projectId,omitempty"`
	Scopes        []string   `json:"scopes,omitempty"`
	Hint          string     `json:"hint"`
	CreatedAt     time.Time  `json:"createdAt"`
	ExpiresAt     time.Time  `json:"expiresAt"`
	LastUsedAt    *time.Time `json:"lastUsedAt,omitempty"`
	LastUsedIP    string     `json:"lastUsedIp,omitempty"`
	RevokedAt     *time.Time `json:"revokedAt,omitempty"`
	TrustID       string     `json:"trustId,omitempty"`
	Subject       string     `json:"subject,omitempty"`
}

func (t apiTokenFull) state(now time.Time) string {
	switch {
	case t.RevokedAt != nil:
		return "revoked"
	case !t.ExpiresAt.After(now):
		return "expired"
	}
	return "active"
}

var tokenTypeNames = map[string]string{"pat": "personal", "prj": "project", "dep": "deploy", "fed": "federated", "oauth": "oauth"}

func init() {
	tokens := &cobra.Command{
		Use:     "tokens",
		Aliases: []string{"token"},
		Short:   "Create, rotate and revoke API tokens; manage OIDC trust rules for CI",
		Long: `API tokens let scripts, CI and apps call the Kild API (Authorization: Bearer kild_…).

  personal (pat)   acts as you, everywhere you may act
  project  (prj)   bound to one environment or a whole project
  deploy   (dep)   bound to one environment; may only read and deploy
  federated (fed)  minutes-long, exchanged for a CI provider's OIDC token under a
                   trust rule (kild tokens trust), so CI stores no secret at all

Every token expires. Rotate one before it does: the old secret keeps working for a
grace period so nothing breaks while you update CI.`,
		Args: cobra.NoArgs,
	}

	var all bool
	var typ string
	list := &cobra.Command{
		Use:   "list",
		Short: "List your API tokens",
		Example: `  kild tokens list
  kild tokens list --all              # include federated and expired tokens
  kild tokens list --type dep --json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return runTokensList(cmd, all, typ) },
	}
	list.Flags().BoolVar(&all, "all", false, "include federated tokens and revoked or expired ones")
	list.Flags().StringVar(&typ, "type", "", "only this type: pat, prj, dep or fed")
	tokens.RunE = list.RunE
	tokens.Flags().AddFlagSet(list.Flags())

	var cr tokenCreateFlags
	create := &cobra.Command{
		Use:   "create [name]",
		Short: "Create an API token (the secret is shown once)",
		Example: `  kild tokens create "laptop scripts"                          # personal, 90 days
  kild tokens create ci --type dep --project shop --env production --expires 30d
  kild tokens create ci --type prj --project shop --scope read --scope deploy
  kild tokens create ci --type dep --project shop --env staging --json | jq -r .secret`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return runTokensCreate(cmd, firstArg(args), cr) },
	}
	f := create.Flags()
	f.StringVar(&cr.typ, "type", "pat", "pat (personal), prj (project) or dep (deploy)")
	f.StringVar(&cr.project, "project", "", "project name or id (prj, dep)")
	f.StringVar(&cr.env, "env", "", "environment name or id (dep; prj without it reaches the whole project)")
	f.StringSliceVar(&cr.scopes, "scope", nil, "limit the token: read, deploy, edit, environment:deploy… (repeat; default: everything the type allows)")
	f.StringVar(&cr.expires, "expires", "90d", "lifetime (30d, 12h) or a date (2027-01-31)")
	_ = create.RegisterFlagCompletionFunc("project", completeProjects)
	_ = create.RegisterFlagCompletionFunc("env", completeEnvs)
	_ = create.RegisterFlagCompletionFunc("type", cobra.FixedCompletions([]string{"pat\tpersonal", "prj\tproject", "dep\tdeploy"}, cobra.ShellCompDirectiveNoFileComp))

	var grace string
	rotate := &cobra.Command{
		Use:   "rotate <token>",
		Short: "Replace a token's secret; the old one keeps working for a grace period",
		Long: `Issues a new secret with the same name, type, binding and scopes, and the same
lifetime length counted from now. The old secret keeps working for --grace (the server's
tokens.rotate.grace when not given; 0 stops it at once). A token may rotate itself, so CI
can rotate its own secret on a schedule.`,
		Example: `  kild tokens rotate ci
  kild tokens rotate tok_01J… --grace 24h
  kild tokens rotate ci --grace 0 --json | jq -r .secret`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeTokens,
		RunE:              func(cmd *cobra.Command, args []string) error { return runTokensRotate(cmd, args[0], grace) },
	}
	rotate.Flags().StringVar(&grace, "grace", "", "how long the old secret keeps working: 0, 15m, 24h, 7d (default: the server's)")

	revoke := &cobra.Command{
		Use:   "revoke <token>",
		Short: "Revoke a token at once (asks first; --yes for scripts)",
		Example: `  kild tokens revoke ci
  kild tokens revoke tok_01J… --yes`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeTokens,
		RunE:              func(cmd *cobra.Command, args []string) error { return runTokensRevoke(cmd, args[0]) },
	}

	for _, c := range []*cobra.Command{list, create, rotate, revoke} {
		tokens.AddCommand(cli(clientFlags(c)))
	}
	tokens.AddCommand(trustCommand())
	root.AddCommand(cli(clientFlags(tokens)))
}

func completeTokens(cmd *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	c := completionClient(cmd)
	if c == nil || len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	var list []apiTokenFull
	if c.do(cmd.Context(), http.MethodGet, "/v1/me/tokens", nil, nil, &list) != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	var out []string
	for _, t := range list {
		if t.Type != "fed" && t.RevokedAt == nil {
			out = append(out, t.ID+"\t"+t.Name)
		}
	}
	return out, cobra.ShellCompDirectiveNoFileComp
}

func fetchTokens(ctx context.Context, c *apiClient) ([]apiTokenFull, error) {
	var list []apiTokenFull
	err := c.do(ctx, http.MethodGet, "/v1/me/tokens", nil, nil, &list)
	return list, err
}

// findToken resolves an id or a name among your tokens (active ones first for names).
func findToken(ctx context.Context, c *apiClient, want string) (apiTokenFull, error) {
	list, err := fetchTokens(ctx, c)
	if err != nil {
		return apiTokenFull{}, err
	}
	now := time.Now()
	var active []apiTokenFull
	for _, t := range list {
		if t.ID == want {
			return t, nil
		}
		if t.state(now) == "active" && t.Type != "fed" {
			active = append(active, t)
		}
	}
	t, err := match("token", want, active, func(t apiTokenFull) string { return t.ID }, func(t apiTokenFull) string { return t.Name })
	if ce, ok := err.(*cliError); ok {
		ce.Fix = "Check the name (kild tokens list), or pass the id (tok_…)."
	}
	return t, err
}

// projectNames maps project and environment ids to "project / env" for display.
func projectNames(ctx context.Context, c *apiClient) map[string]string {
	ps, es, err := listProjects(ctx, c)
	names := map[string]string{}
	if err != nil {
		return names
	}
	for _, p := range ps {
		names[p.ID] = p.Name
	}
	for _, e := range es {
		names[e.ID] = names[e.ProjectID] + " / " + e.Name
	}
	return names
}

func binding(t apiTokenFull, names map[string]string) string {
	id := firstNonEmpty(t.EnvironmentID, t.ProjectID)
	if id == "" {
		return "everywhere you may act"
	}
	if n := names[id]; n != "" && !strings.HasPrefix(n, " / ") {
		if t.EnvironmentID == "" {
			return n + " (whole project)"
		}
		return n
	}
	return id
}

func runTokensList(cmd *cobra.Command, all bool, typ string) error {
	ctx := cmd.Context()
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	list, err := fetchTokens(ctx, c)
	if err != nil {
		return err
	}
	now := time.Now()
	shown := list[:0:0]
	for _, t := range list {
		if typ != "" && t.Type != typ {
			continue
		}
		if !all && typ == "" && (t.Type == "fed" || t.state(now) != "active") {
			continue
		}
		shown = append(shown, t)
	}
	if flagJSON {
		if shown == nil {
			shown = []apiTokenFull{}
		}
		return printJSON(shown)
	}
	t := stdout
	if len(shown) == 0 {
		t.step("tokens", gInfo, "No tokens to show"+t.paint(rDim, ifStr(!all, t.dot()+"--all includes federated, revoked and expired ones", "")))
		t.step("", gNone, t.paint(rAccent, "kild tokens create \"my script\""))
		return nil
	}
	names := projectNames(ctx, c)
	sort.SliceStable(shown, func(i, j int) bool { return shown[i].ExpiresAt.Before(shown[j].ExpiresAt) })
	warnWithin := 7 * 24 * time.Hour
	for _, tk := range shown {
		g, when := gOK, "expires "+until(tk.ExpiresAt, now)
		switch tk.state(now) {
		case "revoked":
			g, when = gCancel, "revoked "+ago(*tk.RevokedAt)
		case "expired":
			g, when = gInfo, "expired "+ago(tk.ExpiresAt)
		default:
			if tk.ExpiresAt.Sub(now) < warnWithin {
				g, when = gWarn, t.paint(rYellow, when)
			}
		}
		used := "never used"
		if tk.LastUsedAt != nil {
			used = "used " + ago(*tk.LastUsedAt)
			if tk.LastUsedIP != "" {
				used += " from " + tk.LastUsedIP
			}
		}
		scopes := "all scopes"
		if len(tk.Scopes) > 0 {
			scopes = strings.Join(tk.Scopes, ",")
		}
		t.step(tokenTypeNames[tk.Type], g, t.paint(rBold, tk.Name)+t.paint(rDim, t.dot()+tk.Hint+t.dot()+tk.ID))
		t.note("", binding(tk, names)+t.dot()+scopes+t.dot()+used+t.dot()+when)
	}
	return nil
}

func ifStr(ok bool, a, b string) string {
	if ok {
		return a
	}
	return b
}

// until is the countdown form of ago: "in 3d", "in 5h".
func until(t, now time.Time) string {
	d := t.Sub(now)
	switch {
	case d < time.Minute:
		return "in under a minute"
	case d < time.Hour:
		return fmt.Sprintf("in %dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("in %dh", int(d.Hours()))
	}
	return fmt.Sprintf("in %dd", int(d.Hours()/24))
}

// parseLifetime reads "90d", "12h", "15m", "2027-01-31" or RFC 3339 into an expiry.
func parseLifetime(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	bad := &cliError{What: "Can't read --expires " + strconv.Quote(s), Why: "It is neither a lifetime nor a date.",
		Fix: "Use a lifetime like 30d, 12h or 90m, or a date like 2027-01-31:", Cmd: "--expires 30d", Code: "usage"}
	if d, err := parseDays(s); err == nil {
		if d <= 0 {
			return time.Time{}, bad
		}
		return now.Add(d), nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			if !t.After(now) {
				bad.Why = "That date is in the past."
				return time.Time{}, bad
			}
			return t, nil
		}
	}
	return time.Time{}, bad
}

// parseDays is time.ParseDuration plus a "d" (days) unit.
func parseDays(s string) (time.Duration, error) {
	if n, ok := strings.CutSuffix(s, "d"); ok {
		v, err := strconv.ParseFloat(n, 64)
		if err != nil {
			return 0, err
		}
		return time.Duration(v * float64(24*time.Hour)), nil
	}
	return time.ParseDuration(s)
}

type tokenCreateFlags struct {
	typ, project, env, expires string
	scopes                     []string
}

// resolveBinding turns --project/--env names into ids.
func resolveBinding(ctx context.Context, c *apiClient, project, env string) (projectID, envID, label string, err error) {
	if project == "" && env == "" {
		return "", "", "", nil
	}
	ps, es, err := listProjects(ctx, c)
	if err != nil {
		return "", "", "", err
	}
	var p apiProject
	if project != "" {
		if p, err = match("project", project, ps, func(p apiProject) string { return p.ID }, func(p apiProject) string { return p.Name }); err != nil {
			return "", "", "", err
		}
	}
	if env == "" {
		return p.ID, "", p.Name, nil
	}
	if p.ID != "" {
		var mine []apiEnv
		for _, e := range es {
			if e.ProjectID == p.ID {
				mine = append(mine, e)
			}
		}
		es = mine
	}
	e, err := match("environment", env, es, func(e apiEnv) string { return e.ID }, func(e apiEnv) string { return e.Name })
	if err != nil {
		return "", "", "", err
	}
	for _, x := range ps {
		if x.ID == e.ProjectID {
			p = x
		}
	}
	return p.ID, e.ID, p.Name + " / " + e.Name, nil
}

func runTokensCreate(cmd *cobra.Command, name string, f tokenCreateFlags) error {
	ctx := cmd.Context()
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	switch f.typ {
	case "pat", "prj", "dep":
	case "personal", "project", "deploy":
		f.typ = map[string]string{"personal": "pat", "project": "prj", "deploy": "dep"}[f.typ]
	default:
		return &cliError{What: "Unknown token type " + strconv.Quote(f.typ), Why: "Types you can create: pat (personal), prj (project), dep (deploy). Federated tokens come from kild auth exchange.",
			Fix: "Pick one:", Cmd: "--type dep", Code: "usage"}
	}
	if name == "" {
		if !interactive() {
			return needInput("A token name", `kild tokens create "<name>"`)
		}
		if err := ask("name", "Token name", "e.g. GitHub deploys", &name, false, nil); err != nil {
			return err
		}
	}
	if f.typ == "dep" && f.env == "" {
		return &cliError{What: "A deploy token needs an environment", Why: "Deploy tokens are bound to exactly one environment.", Fix: "Name it:", Cmd: "--project <name> --env <name>", Code: "usage"}
	}
	if f.typ == "prj" && f.project == "" && f.env == "" {
		return &cliError{What: "A project token needs a project", Why: "Project tokens are bound to a project or one of its environments.", Fix: "Name it:", Cmd: "--project <name> [--env <name>]", Code: "usage"}
	}
	if f.typ == "pat" && (f.project != "" || f.env != "") {
		return &cliError{What: "Personal tokens take no project", Why: "A personal token acts everywhere you may act.", Fix: "Bind it with a project or deploy token instead:", Cmd: "--type prj", Code: "usage"}
	}
	exp, err := parseLifetime(f.expires, time.Now())
	if err != nil {
		return err
	}
	projectID, envID, where, err := resolveBinding(ctx, c, f.project, f.env)
	if err != nil {
		return err
	}
	body := map[string]any{"type": f.typ, "name": name, "scopes": f.scopes, "expiresAt": exp.UTC()}
	if envID != "" {
		body["environmentId"] = envID
	} else if projectID != "" {
		body["projectId"] = projectID
	}
	var out struct {
		Token  apiTokenFull `json:"token"`
		Secret string       `json:"secret"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/me/tokens", nil, body, &out); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(out)
	}
	showSecret("Created", out.Token, out.Secret, where)
	return nil
}

// showSecret prints a shown-once secret: on a terminal in a panel (stderr
// facts, the secret on stdout so it can be piped), plain otherwise.
func showSecret(verb string, tk apiTokenFull, secret, where string) {
	if !stdout.tty {
		fmt.Println(secret)
		stderr.step("token", gOK, fmt.Sprintf("%s %q (%s)%s", verb, tk.Name, tokenTypeNames[tk.Type], stderr.paint(rDim, stderr.dot()+"expires "+tk.ExpiresAt.Local().Format("2 Jan 2006 15:04"))))
		return
	}
	t := stdout
	t.step("token", gOK, fmt.Sprintf("%s %s%s", verb, t.paint(rBold, tk.Name), t.paint(rDim, t.dot()+tokenTypeNames[tk.Type]+t.dot()+firstNonEmpty(where, "everywhere you may act")+t.dot()+"expires "+tk.ExpiresAt.Local().Format("2 Jan 2006 15:04"))))
	t.blank()
	t.panel("Shown once: copy it now", []string{t.paint(rAccent, secret), "", t.paint(rDim, "Kild stores only a hash. Lost it? kild tokens rotate "+tk.ID)})
	t.blank()
	t.panel("Use it", t.cmdRows([][2]string{
		{"export KILD_TOKEN=" + secret[:min(len(secret), 12)] + "…", "for this shell or a CI secret"},
		{"curl -H 'Authorization: Bearer …' " + "/v1/me", "call the API directly"},
	}))
}

func runTokensRotate(cmd *cobra.Command, want, grace string) error {
	ctx := cmd.Context()
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	tk, err := findToken(ctx, c, want)
	if err != nil {
		return err
	}
	body := map[string]any{}
	if grace != "" {
		d, err := parseDays(grace)
		if err != nil || d < 0 {
			return &cliError{What: "Can't read --grace " + strconv.Quote(grace), Why: "It is not a duration.", Fix: "Use 0, 15m, 24h or 7d:", Cmd: "--grace 24h", Code: "usage"}
		}
		body["graceSeconds"] = int(d / time.Second)
	}
	var out struct {
		Token    apiTokenFull `json:"token"`
		Secret   string       `json:"secret"`
		Previous apiTokenFull `json:"previous"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/me/tokens/"+url.PathEscape(tk.ID)+"/rotate", nil, body, &out); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(out)
	}
	if out.Previous.RevokedAt != nil {
		stderr.step("old", gInfo, "The old secret ("+out.Previous.Hint+") stopped working")
	} else {
		stderr.step("old", gInfo, "The old secret ("+out.Previous.Hint+") works until "+out.Previous.ExpiresAt.Local().Format("2 Jan 15:04")+stderr.paint(rDim, stderr.dot()+"update CI before then"))
	}
	showSecret("Rotated", out.Token, out.Secret, binding(out.Token, projectNames(ctx, c)))
	if c.tokenEnv && tk.Hint != "" && strings.HasSuffix(c.token, strings.TrimPrefix(tk.Hint, "…")) {
		stderr.step("", gWarn, "This was the token in KILD_TOKEN: update the variable to the new secret.")
	} else if c.prof != nil && c.prof.TokenID == tk.ID {
		c.prof.Token, c.prof.TokenID = out.Secret, out.Token.ID
		if err := c.cfg.save(); err == nil {
			stderr.step("", gOK, "Saved the new secret for instance "+c.name)
		}
	}
	return nil
}

func runTokensRevoke(cmd *cobra.Command, want string) error {
	ctx := cmd.Context()
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	tk, err := findToken(ctx, c, want)
	if err != nil {
		return err
	}
	if tk.RevokedAt != nil {
		if flagJSON {
			return printJSON(map[string]any{"revoked": tk})
		}
		stderr.step("token", gInfo, fmt.Sprintf("%q was already revoked %s", tk.Name, ago(*tk.RevokedAt)))
		return nil
	}
	if !flagYes {
		if !interactive() {
			return &cliError{What: "Revoking needs confirmation", Why: "Revoking " + strconv.Quote(tk.Name) + " can't be undone and there is no terminal to ask in.", Fix: "Confirm with --yes:", Cmd: "kild tokens revoke " + tk.ID + " --yes", Code: "confirmation_required"}
		}
		used := "never used"
		if tk.LastUsedAt != nil {
			used = "last used " + ago(*tk.LastUsedAt)
		}
		ok, err := confirm("revoke", fmt.Sprintf("Revoke %q (%s, %s)? Anything using it stops working at once.", tk.Name, tokenTypeNames[tk.Type], used), false)
		if err != nil {
			return err
		}
		if !ok {
			stderr.step("", gCancel, "Kept the token")
			return nil
		}
	}
	if err := c.do(ctx, http.MethodDelete, "/v1/me/tokens/"+url.PathEscape(tk.ID), nil, nil, nil); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(map[string]any{"revoked": tk})
	}
	stderr.step("token", gOK, fmt.Sprintf("Revoked %q%s", tk.Name, stderr.paint(rDim, stderr.dot()+tk.Hint)))
	if c.prof != nil && c.prof.TokenID == tk.ID {
		stderr.step("", gWarn, "That was this computer's login token: sign in again with kild login.")
	}
	_ = os.Stderr.Sync()
	return nil
}
