package main

// The noun grammar (kild project|environment|service|sandbox ... <verb>, D170):
// argument rewriting so a reference may come before its verb, styled usage
// errors with suggestions at every level, grouped help, and the shared
// pieces the noun commands use: name resolution over GET /v1/tree, staging
// and applying one change at once (D171), confirmations and tables.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/charmbracelet/x/ansi"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// ---- argument rewriting ----

// nounRefs are the references a noun takes before its verb, in order, and the
// flag each becomes: `kild service web logs -f` runs `kild service logs
// --service=web -f`, `kild project shop production apply` runs `kild project
// apply --project=shop --env=production`.
var nounRefs = map[string][]string{
	"project":     {"project", "env"},
	"environment": {"env"},
	"service":     {"service"},
	"sandbox":     {"sandbox"},
	"devbox":      {"devbox"},
	"function":    {"service"},
}

// nounArgs rewrites os.Args[1:] (also behind cobra's __complete) so every noun
// command sees its verb first. Anything it does not recognise passes unchanged.
func nounArgs(args []string) []string {
	if len(args) > 0 && strings.HasPrefix(args[0], "__complete") {
		return append([]string{args[0]}, rewriteRefs(root, args[1:])...)
	}
	return rewriteRefs(root, args)
}

func rewriteRefs(top *cobra.Command, args []string) []string {
	var path, flags []string // the command path as typed, then the references as flags
	cur, i := top, 0
	for i < len(args) {
		a := args[i]
		if a == "--" || a == "" {
			break
		}
		if strings.HasPrefix(a, "-") {
			if cur != top { // flags of a subcommand: the rest is the command's own
				break
			}
			path = append(path, a) // a global flag before the noun; one that takes a value keeps it
			if takesValue(top, a) && i+1 < len(args) {
				path = append(path, args[i+1])
				i++
			}
			i++
			continue
		}
		if sub := subcommand(cur, a); sub != nil {
			path, cur, i = append(path, a), sub, i+1
			continue
		}
		refs := nounRefs[cur.Name()]
		n := 0
		for n < len(refs) && i+n < len(args) && args[i+n] != "" && !strings.HasPrefix(args[i+n], "-") && subcommand(cur, args[i+n]) == nil {
			n++
		}
		if n == 0 || i+n >= len(args) || subcommand(cur, args[i+n]) == nil {
			break // a name with no verb after it: the noun shows it, or explains
		}
		for k := range n {
			flags = append(flags, "--"+refs[k]+"="+args[i+k])
		}
		i += n
	}
	return append(append(path, flags...), args[i:]...)
}

func subcommand(c *cobra.Command, name string) *cobra.Command {
	for _, s := range c.Commands() {
		if s.Name() == name || s.HasAlias(name) {
			return s
		}
	}
	return nil
}

// takesValue: a root flag written without "=" whose value is the next word.
func takesValue(c *cobra.Command, tok string) bool {
	if strings.Contains(tok, "=") {
		return false
	}
	var f *pflag.Flag
	if strings.HasPrefix(tok, "--") {
		f = c.PersistentFlags().Lookup(tok[2:])
	} else if len(tok) == 2 {
		f = c.PersistentFlags().ShorthandLookup(tok[1:])
	}
	return f != nil && f.NoOptDefVal == ""
}

// ---- help groups and usage errors ----

var cmdGroups = []struct{ id, title string }{
	{"start", "Get started:"},
	{"build", "Projects and services:"},
	{"ops", "Operate:"},
	{"team", "Team, access and settings:"},
	{"host", "Run the server (on its host):"},
	{"more", "More commands:"},
}

var cmdGroupOf = map[string]string{
	"login": "start", "logout": "start", "context": "start", "link": "start", "unlink": "start", "attach": "start", "detach": "start",
	"status": "start", "up": "start", "list": "start", "doctor": "start", "version": "start", "instances": "start", "default": "start",
	"mode": "start", "install": "start", "whoami": "start", "remove": "start", "url": "start", "completion": "start", "help": "start",

	"project": "build", "environment": "build", "service": "build", "variables": "build", "logs": "build", "shell": "build", "ssh": "build", "join": "build",
	"redeploy": "build", "release": "build", "run": "build", "preview": "build", "apply": "build", "plan": "build", "pull": "build", "init": "build", "types": "build", "import": "build",
	"templates": "build", "sandbox": "build", "box": "build", "function": "build", "publish": "build", "platforms": "build",
	"devbox": "build",

	"backup": "ops", "restore": "ops", "restores": "ops", "snapshots": "ops", "volumes": "ops", "buckets": "ops", "db": "ops", "cron": "ops",
	"files": "ops", "maintenance": "ops", "router": "ops", "certs": "ops", "cache": "ops", "traces": "ops", "otel": "ops", "monitors": "ops",
	"notifications": "ops", "webhooks": "ops", "flags": "ops", "updates": "ops", "sleep": "ops", "wake": "ops", "pause": "ops", "resume": "ops",
	"gates": "ops", "scan": "ops", "analytics": "ops", "approvals": "ops", "freeze": "ops", "schedule": "ops", "break-glass": "ops", "superuser": "ops",
	"nodes": "ops", "gpus": "ops", "builds": "ops", "fixes": "ops", "access": "ops", "connection-string": "ops", "share": "ops", "dns": "ops", "rotation": "ops",

	"members": "team", "password": "team", "invites": "team", "audit": "team", "tokens": "team", "auth": "team", "ssh-key": "team", "save-ssh-key": "team", "sso": "team",
	"config": "team", "sources": "team", "packages": "team", "components": "team", "conformance": "team",

	"server": "host", "agent": "host", "dev": "host", "export": "host", "store": "host", "secrets": "host",
	"helpers": "host", "images": "host", "update": "host",
}

// polishRoot runs after every init: help groups, and styled usage errors at
// every level (cobra's own "Error: unknown command" never prints).
func polishRoot() {
	root.SilenceErrors = true
	for _, g := range cmdGroups {
		root.AddGroup(&cobra.Group{ID: g.id, Title: g.title})
	}
	root.SetHelpCommandGroupID("start")
	root.SetCompletionCommandGroupID("start")
	user := inUserMode() && !slices.Contains(os.Args, "gen-docs") // the reference documents every command, whatever the mode
	for _, c := range root.Commands() {
		if user && cmdGroupOf[c.Name()] == "host" && c.Name() != "update" {
			c.Hidden = true // plan 5.4: host commands stay runnable (and explain themselves) but leave user-mode help
		}
		if g, ok := cmdGroupOf[c.Name()]; ok {
			c.GroupID = g
		} else if c.GroupID == "" && !c.Hidden {
			c.GroupID = "more"
		}
	}
	root.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error { return report(flagProblem(cmd, err)) })
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if c != root && c.HasSubCommands() && !c.Runnable() {
			c.RunE = groupRun // a group without a verb shows its help; an unknown verb is an error
		}
		for _, s := range c.Commands() {
			walk(s)
		}
	}
	walk(root)
}

func groupRun(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return cmd.Help()
	}
	return report(unknownCommand(cmd, args[0]))
}

var reUnknownCmd = regexp.MustCompile(`^unknown command "([^"]*)" for "([^"]*)"`)

// finish styles an error that reached main without being reported (cobra's
// own usage errors) and returns the exit code: 2 for usage, else 1.
func finish(cmd *cobra.Command, err error) int {
	if lastReported == nil || !errors.Is(err, lastReported) {
		err = usageProblem(cmd, err)
		_ = report(err)
	}
	var ce *cliError
	if errors.As(err, &ce) && (ce.Code == "usage" || ce.Code == "unknown_command") {
		return 2
	}
	return 1
}

func usageProblem(cmd *cobra.Command, err error) error {
	if cmd == nil {
		cmd = root
	}
	msg := err.Error()
	if m := reUnknownCmd.FindStringSubmatch(msg); m != nil {
		return unknownCommand(cmd, m[1])
	}
	for _, p := range []string{"unknown flag", "unknown shorthand flag", "flag needs an argument", "invalid argument", "bad flag syntax", "required flag"} {
		if strings.HasPrefix(msg, p) {
			return flagProblem(cmd, err)
		}
	}
	for _, p := range []string{"accepts ", "requires at least", "requires at most", "received "} {
		if strings.Contains(msg, p) {
			return &cliError{What: "Wrong arguments", Why: msg, Fix: "Usage: " + cmd.UseLine(), Cmd: cmd.CommandPath() + " --help", Code: "usage", err: err}
		}
	}
	return err
}

// unknownCommand explains a word that is no command of cmd, with the nearest ones.
func unknownCommand(cmd *cobra.Command, word string) *cliError {
	path := cmd.CommandPath()
	e := &cliError{What: fmt.Sprintf("%s has no command %q", path, word), Code: "unknown_command"}
	var subs []string
	for _, s := range cmd.Commands() {
		if s.IsAvailableCommand() {
			subs = append(subs, s.Name())
		}
	}
	e.Why = "Its commands: " + strings.Join(subs, ", ") + "."
	if len(subs) > 15 {
		e.Why = fmt.Sprintf("It is none of the %d commands of %s.", len(subs), path)
	}
	sug := suggest(cmd, word)
	if cmd == root { // the first word may also be an instance ID (D184)
		for _, id := range nearestInstances(word) {
			sug = append(sug, id+" <command>")
		}
		if cfg, err := loadConfig(); err == nil && len(cfg.ids()) > 0 {
			e.Why = "It is no command and no linked instance (" + strings.Join(cfg.ids(), ", ") + ")."
		}
	}
	if len(sug) > 0 {
		e.Fix, e.Cmd = "Did you mean:", path+" "+sug[0]
		if len(sug) > 1 {
			e.Fix = "Did you mean (or " + path + " " + strings.Join(sug[1:], ", ") + "):"
		}
		return e
	}
	e.Fix, e.Cmd = "See what each one does:", path+" --help"
	return e
}

// suggest is cobra's "did you mean" (edit distance 2, prefixes, SuggestFor).
func suggest(cmd *cobra.Command, word string) []string {
	if cmd.SuggestionsMinimumDistance <= 0 {
		cmd.SuggestionsMinimumDistance = 2
	}
	return cmd.SuggestionsFor(word)
}

// flagProblem explains a flag error with the nearest flag names.
func flagProblem(cmd *cobra.Command, err error) *cliError {
	e := &cliError{What: "Wrong flag", Why: err.Error(), Fix: "See the flags this command takes:", Cmd: cmd.CommandPath() + " --help", Code: "usage", err: err}
	if cmd.Name() == "conformance" {
		e.Fix = "Put -- before your component's command when the flag belongs to it: kild conformance -- python3 -m hello. The flags of kild:"
	}
	name := ""
	if _, after, ok := strings.Cut(err.Error(), "unknown flag: --"); ok {
		name = strings.Fields(after + " ")[0]
	}
	if name == "" {
		return e
	}
	e.What = "Unknown flag --" + name
	var best []string
	cmd.Flags().VisitAll(func(f *pflag.Flag) {
		if !f.Hidden && (strings.HasPrefix(f.Name, name) || strings.HasPrefix(name, f.Name) || levenshtein(f.Name, name) <= 2) {
			best = append(best, "--"+f.Name)
		}
	})
	if len(best) > 0 {
		sort.Strings(best)
		e.Fix = "Did you mean " + strings.Join(best, " or ") + "? All flags:"
	}
	return e
}

func levenshtein(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

// ---- the tree: projects, environments, resources in one request ----

type treeRes struct {
	ID            string `json:"id"`
	EnvironmentID string `json:"environmentId"`
	Kind          string `json:"kind"`
	Name          string `json:"name"`
	Hostname      string `json:"hostname"`
	State         string `json:"state,omitempty"`
	Message       string `json:"message,omitempty"`
	DeploymentID  string `json:"deploymentId,omitempty"`
}

type apiTree struct {
	Projects     []apiProject
	Environments []apiEnv
	Resources    []treeRes
	partial      bool // an older server without GET /v1/tree: resources load per environment
	byEnv        map[string][]treeRes
}

func loadTree(ctx context.Context, c *apiClient) (*apiTree, error) {
	t := &apiTree{}
	q := url.Values{"limit": {"500"}}
	for {
		var page struct {
			Projects     []apiProject `json:"projects"`
			Environments []apiEnv     `json:"environments"`
			Resources    []treeRes    `json:"resources"`
			Next         string       `json:"next"`
		}
		err := c.do(ctx, http.MethodGet, "/v1/tree", q, nil, &page)
		if ce := (*cliError)(nil); errors.As(err, &ce) && ce.Code == "unsupported" {
			ps, es, err := listProjects(ctx, c)
			return &apiTree{Projects: ps, Environments: es, partial: true}, err
		}
		if err != nil {
			return nil, err
		}
		t.Projects, t.Environments, t.Resources = append(t.Projects, page.Projects...), append(t.Environments, page.Environments...), append(t.Resources, page.Resources...)
		if page.Next == "" {
			return t, nil
		}
		q.Set("after", page.Next)
	}
}

// resourcesOf lists an environment's resources (by name).
func (t *apiTree) resourcesOf(ctx context.Context, c *apiClient, envID string) ([]treeRes, error) {
	if t.byEnv == nil {
		t.byEnv = map[string][]treeRes{}
		for _, r := range t.Resources {
			t.byEnv[r.EnvironmentID] = append(t.byEnv[r.EnvironmentID], r)
		}
	}
	if rs, ok := t.byEnv[envID]; ok || !t.partial {
		return rs, nil
	}
	v, err := envView(ctx, c, envID)
	if err != nil {
		return nil, err
	}
	var rs []treeRes
	for _, r := range v.Resources {
		tr := treeRes{ID: r.ID, EnvironmentID: envID, Kind: r.Kind, Name: resName(r), Hostname: r.Hostname}
		if r.Status != nil {
			tr.State, tr.DeploymentID = r.Status.State, r.Status.DeploymentID
		}
		rs = append(rs, tr)
	}
	t.byEnv[envID] = rs
	return rs, nil
}

func (t *apiTree) envsOf(projectID string) []apiEnv {
	var out []apiEnv
	for _, e := range t.Environments {
		if projectID == "" || e.ProjectID == projectID {
			out = append(out, e)
		}
	}
	return out
}

func (t *apiTree) projectOf(id string) apiProject {
	for _, p := range t.Projects {
		if p.ID == id {
			return p
		}
	}
	return apiProject{ID: id, Name: id}
}

func (t *apiTree) envOf(id string) apiEnv {
	for _, e := range t.Environments {
		if e.ID == id {
			return e
		}
	}
	return apiEnv{ID: id, Name: id}
}

// ---- resolving references ----

// scope is what a noun command works on: the client, the attached directory
// (nil when none, or attached on another server) and the tree.
type scope struct {
	cmd  *cobra.Command
	c    *apiClient
	link *link
	tree *apiTree
}

func newScope(cmd *cobra.Command) (*scope, error) {
	c, err := newClient(cmd, true)
	if err != nil {
		return nil, err
	}
	l, err := findLink(".")
	if err != nil {
		return nil, err
	}
	if l != nil && l.Server != "" && !sameServer(l.Server, c.base.String()) {
		l = nil // attached on another server: its ids mean nothing here
	}
	t, err := loadTree(cmd.Context(), c)
	if err != nil {
		return nil, err
	}
	return &scope{cmd: cmd, c: c, link: l, tree: t}, nil
}

func flagStr(cmd *cobra.Command, name string) string {
	if f := cmd.Flags().Lookup(name); f != nil {
		return f.Value.String()
	}
	return ""
}

// pickFrom finds want among items (id, then name ignoring case), asks when it
// is empty or names several (on a terminal), else explains the choices.
func pickFrom[T any](what, flag, want string, items []T, id, name, label, hint func(T) string) (T, error) {
	var zero T
	labels := func(xs []T) string {
		ls := make([]string, len(xs))
		for i, x := range xs {
			ls[i] = label(x)
		}
		return strings.Join(ls, ", ")
	}
	hits := items
	if want != "" {
		hits = nil
		for _, it := range items {
			if id(it) == want {
				return it, nil
			}
		}
		for _, it := range items {
			if strings.EqualFold(name(it), want) || strings.EqualFold(label(it), want) {
				hits = append(hits, it)
			}
		}
		if len(hits) == 0 {
			e := &cliError{What: fmt.Sprintf("No %s named %q", what, want), Why: "There is none.", Fix: "Check the spelling (names ignore case), or pass the id.", Code: "not_found"}
			if len(items) > 0 {
				e.Why = "Choose one of: " + labels(items) + "."
				var near []string
				for _, it := range items {
					if levenshtein(strings.ToLower(name(it)), strings.ToLower(want)) <= 2 {
						near = append(near, label(it))
					}
				}
				if len(near) > 0 {
					e.Fix = "Did you mean " + strings.Join(near, " or ") + "?"
				}
			}
			return zero, e
		}
	}
	switch {
	case len(hits) == 1:
		return hits[0], nil
	case len(hits) == 0:
		return zero, &cliError{What: "No " + what + "s here", Why: "There is nothing to choose from.", Fix: "List what there is:", Cmd: "kild list", Code: "not_found"}
	case !interactive():
		if want != "" {
			return zero, &cliError{What: fmt.Sprintf("Several %ss are named %q", what, want), Why: "Matches: " + labels(hits) + ".", Fix: "Pass the full path or the id instead.", Cmd: "--" + flag + " " + label(hits[0]), Code: "ambiguous"}
		}
		e := needInput("The "+what, "--"+flag+" <name>").(*cliError)
		e.Why += " Choices: " + labels(hits) + "."
		return zero, e
	}
	cs := make([]choice, len(hits))
	for i, it := range hits {
		cs[i] = choice{key: id(it), label: label(it), hint: hint(it)}
	}
	c, err := pick(what, upperFirst(what), cs)
	if err != nil {
		return zero, err
	}
	for _, it := range hits {
		if id(it) == c.key {
			return it, nil
		}
	}
	return zero, errors.New("nothing picked")
}

func (s *scope) project(ref string) (apiProject, error) {
	if ref == "" {
		ref = flagStr(s.cmd, "project")
	}
	if ref == "" && s.link != nil {
		ref = s.link.ProjectID
	}
	envs := map[string]int{}
	for _, e := range s.tree.Environments {
		envs[e.ProjectID]++
	}
	return pickFrom("project", "project", ref, s.tree.Projects, func(p apiProject) string { return p.ID }, func(p apiProject) string { return p.Name },
		func(p apiProject) string { return p.Name }, func(p apiProject) string { return plural(envs[p.ID], "environment") })
}

// env resolves an environment: env_ id, project/env, a name in --project or the
// attached project (else anywhere), or the attached one; asks when unclear.
func (s *scope) env(ref string) (apiProject, apiEnv, error) {
	if ref == "" {
		ref = flagStr(s.cmd, "env")
	}
	pref := flagStr(s.cmd, "project")
	if p, e, ok := strings.Cut(ref, "/"); ok {
		pref, ref = p, e
	}
	cands := s.tree.Environments
	switch {
	case pref != "":
		p, err := s.project(pref)
		if err != nil {
			return apiProject{}, apiEnv{}, err
		}
		cands = s.tree.envsOf(p.ID)
	case ref == "" && s.link != nil:
		ref = s.link.EnvironmentID
	case ref != "" && s.link != nil && !strings.HasPrefix(ref, "env_"):
		if mine := s.tree.envsOf(s.link.ProjectID); slices.ContainsFunc(mine, func(e apiEnv) bool { return strings.EqualFold(e.Name, ref) }) {
			cands = mine // a name means the attached project's first
		}
	}
	e, err := pickFrom("environment", "env", ref, cands, func(e apiEnv) string { return e.ID }, func(e apiEnv) string { return e.Name },
		s.envLabel, func(e apiEnv) string {
			if e.Protected {
				return "protected"
			}
			return ""
		})
	if err != nil {
		return apiProject{}, apiEnv{}, err
	}
	return s.tree.projectOf(e.ProjectID), e, nil
}

func (s *scope) envLabel(e apiEnv) string { return s.tree.projectOf(e.ProjectID).Name + "/" + e.Name }

// service resolves a resource: res_ id, [project/]env/name, a name in the
// selected or attached environment (else anywhere), or the attached service.
func (s *scope) service(ref string) (apiProject, apiEnv, treeRes, error) {
	ctx := s.cmd.Context()
	if ref == "" {
		ref = flagStr(s.cmd, "service")
	}
	envRef := ""
	if i := strings.LastIndex(ref, "/"); i >= 0 {
		envRef, ref = ref[:i], ref[i+1:]
	}
	label := func(r treeRes) string { return s.envLabel(s.tree.envOf(r.EnvironmentID)) + "/" + r.Name }
	hint := func(r treeRes) string { return strings.TrimSpace(r.Kind + " " + r.State) }
	id := func(r treeRes) string { return r.ID }
	name := func(r treeRes) string { return r.Name }
	scoped := envRef != "" || flagStr(s.cmd, "env") != "" || flagStr(s.cmd, "project") != ""
	if !s.tree.partial && (strings.HasPrefix(ref, "res_") || (ref != "" && !scoped && s.link == nil)) {
		r, err := pickFrom("service", "service", ref, s.tree.Resources, id, name, label, hint)
		if err != nil {
			return apiProject{}, apiEnv{}, treeRes{}, err
		}
		e := s.tree.envOf(r.EnvironmentID)
		return s.tree.projectOf(e.ProjectID), e, r, nil
	}
	p, e, err := s.env(envRef)
	if err != nil {
		return apiProject{}, apiEnv{}, treeRes{}, err
	}
	rs, err := s.tree.resourcesOf(ctx, s.c, e.ID)
	if err != nil {
		return apiProject{}, apiEnv{}, treeRes{}, err
	}
	if ref == "" && s.link != nil && s.link.EnvironmentID == e.ID && s.link.ServiceID != "" {
		ref = s.link.ServiceID
	}
	r, err := pickFrom("service", "service", ref, rs, id, name, func(r treeRes) string { return r.Name }, hint)
	return p, e, r, err
}

// ---- noun command helpers ----

// noun builds a noun command: its persistent reference flags, the default
// verb (list) and, with one argument, show; completion of names, then verbs.
func noun(c *cobra.Command, refs []string, list, show func(cmd *cobra.Command, ref string) error, complete cobra.CompletionFunc) *cobra.Command {
	pf := c.PersistentFlags()
	for _, r := range refs {
		switch r {
		case "project":
			pf.StringP("project", "p", "", "project name or id; default: the attached one; env KILD_PROJECT")
		case "env":
			pf.StringP("env", "e", "", "environment: name, project/name or id; default: the attached one; env KILD_ENV")
		case "service":
			pf.StringP("service", "s", "", "service: name, [project/]env/name or id; default: the attached one; env KILD_SERVICE")
		}
	}
	_ = c.RegisterFlagCompletionFunc("project", completeProjects)
	_ = c.RegisterFlagCompletionFunc("env", completeEnvs)
	_ = c.RegisterFlagCompletionFunc("service", completeServices)
	c.Args = cobra.ArbitraryArgs
	c.RunE = func(cmd *cobra.Command, args []string) error {
		switch {
		case len(args) == 0:
			return list(cmd, "")
		case len(args) == 1 && show != nil:
			err := show(cmd, args[0])
			if ce := (*cliError)(nil); errors.As(err, &ce) && ce.Code == "not_found" {
				if sug := suggest(cmd, args[0]); len(sug) > 0 { // `kild project lst`
					ce.Fix, ce.Cmd = "Or did you mean the command:", cmd.CommandPath()+" "+sug[0]
				}
			}
			return err
		}
		return unknownCommand(cmd, args[1])
	}
	c.ValidArgsFunction = func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		if len(args) == 0 && complete != nil {
			return complete(cmd, args, toComplete)
		}
		var verbs []string
		for _, s := range cmd.Commands() {
			if s.IsAvailableCommand() {
				verbs = append(verbs, s.Name()+"\t"+s.Short)
			}
		}
		return verbs, cobra.ShellCompDirectiveNoFileComp
	}
	return cli(clientFlags(c))
}

// verb wraps a noun's verb with the client flags and the error layout.
func verb(c *cobra.Command) *cobra.Command { return cli(clientFlags(c)) }

func firstOr(args []string, def string) string {
	if len(args) > 0 {
		return args[0]
	}
	return def
}

// confirmDanger asks for name to be typed (or --yes) before something that can't be undone.
func confirmDanger(what, name, rerun string) error {
	if flagYes {
		return nil
	}
	if !interactive() {
		return &cliError{What: upperFirst(what) + " needs confirmation", Why: "It can't be undone, and there is no terminal to ask in (or --json is on).",
			Fix: "Run it again with --yes once you are sure:", Cmd: rerun + " --yes", Code: "confirmation_required"}
	}
	stderr.step("", gWarn, upperFirst(what)+". This can't be undone.")
	var typed string
	return ask("", "Type "+name+" to confirm", name, &typed, false, func(v string) error {
		if strings.TrimSpace(v) != name {
			return errors.New("type " + name + " exactly")
		}
		return nil
	})
}

// table prints rows under a dim header, columns padded to their widest cell.
func table(t *tw, head []string, rows [][]string) {
	w := make([]int, len(head))
	for i, h := range head {
		w[i] = ansi.StringWidth(h)
	}
	for _, r := range rows {
		for i, c := range r {
			if i < len(w) {
				w[i] = max(w[i], ansi.StringWidth(c))
			}
		}
	}
	line := func(cells []string, dim bool) {
		var b strings.Builder
		for i, c := range cells {
			if dim {
				c = t.paint(rDim, c)
			}
			b.WriteString(c)
			if i < len(cells)-1 {
				b.WriteString(strings.Repeat(" ", w[i]-ansi.StringWidth(cells[i])+3))
			}
		}
		t.printf("%s\n", strings.TrimRight(b.String(), " "))
	}
	line(head, true)
	for _, r := range rows {
		line(r, false)
	}
}

// spark draws values as a one-line chart (ASCII without Unicode).
func spark(t *tw, vals []float64) string {
	bars := []rune("▁▂▃▄▅▆▇█")
	if !t.uni {
		bars = []rune("_.-=+*#@")
	}
	hi := 0.0
	for _, v := range vals {
		hi = max(hi, v)
	}
	out := make([]rune, len(vals))
	for i, v := range vals {
		k := 0
		if hi > 0 {
			k = int(v / hi * float64(len(bars)-1))
		}
		out[i] = bars[max(0, min(k, len(bars)-1))]
	}
	return string(out)
}

// rawOut prints the server's JSON as is with --json, else decodes it into v.
func rawOut(raw json.RawMessage, v any) (printed bool, err error) {
	if flagJSON {
		_, err := os.Stdout.Write(append(raw, '\n'))
		return true, err
	}
	return false, json.Unmarshal(raw, v)
}

// ---- staging and applying ----

type apiChange struct {
	ID           string `json:"id"`
	ResourceID   string `json:"resourceId"`
	ResourceName string `json:"resourceName"`
	Op           string `json:"op"`
	Path         string `json:"path"`
	Summary      string `json:"summary"`
	Impact       string `json:"impact"`
}

type apiChangeset struct {
	ID      string      `json:"id"`
	Message string      `json:"message,omitempty"`
	Impact  string      `json:"impact"`
	Changes []apiChange `json:"changes"`
}

func (cs apiChangeset) of(resID string) []apiChange {
	var out []apiChange
	for _, ch := range cs.Changes {
		if resID == "*" || ch.ResourceID == resID {
			out = append(out, ch)
		}
	}
	return out
}

// made reports whether a staged change is one that an edit makes. Of variables, a
// delete and the like every one counts: those are never applied as they are staged.
// The first setting of a service is staged as its whole config or spec, and a service
// that is new itself without any path.
func (ch apiChange) made(edit map[string]any) bool {
	patch, _ := edit["patch"].(map[string]any)
	paths := []string{"", "spec"}
	for k, v := range patch {
		cfg, ok := v.(map[string]any)
		if k != "name" && (k != "config" || !ok) {
			return true
		}
		paths = append(paths, k)
		for key := range cfg {
			paths = append(paths, "config."+key)
		}
	}
	return len(patch) == 0 || slices.Contains(paths, ch.Path)
}

// restarts reports whether applying what is staged of a resource starts it anew.
func (cs apiChangeset) restarts(resID string) bool {
	return slices.ContainsFunc(cs.of(resID), func(ch apiChange) bool { return ch.Impact != "none" })
}

// editOpts: every edit applies at once (only that change) unless --stage (D171).
type editOpts struct {
	stage, noDeploy bool
	calm            bool // it restarts nothing: beside staged changes that would, it stays in the draft with them
	message         string
}

func addEditFlags(c *cobra.Command, o *editOpts) {
	f := c.Flags()
	f.BoolVar(&o.stage, "stage", false, "only stage the change in your draft (apply it later: kild service apply)")
	f.BoolVar(&o.noDeploy, "no-deploy", false, "apply without deploying: it takes effect at the next deploy")
	f.StringVarP(&o.message, "message", "m", "", "message of the new revision")
}

type applyResult struct {
	Staged      bool            `json:"staged,omitempty"`
	Instant     bool            `json:"instant,omitempty"`
	Revision    int64           `json:"revision,omitempty"`
	Deployments []apiDeployment `json:"deployments,omitempty"`
	Warnings    []struct {
		Code         string `json:"code"`
		Name         string `json:"name"`
		Image        string `json:"image"`
		Architecture string `json:"architecture"`
		Instead      string `json:"instead,omitempty"`
		Message      string `json:"message"`
	} `json:"warnings,omitempty"`
}

func envPath(envID, rest string) string { return "/v1/environments/" + url.PathEscape(envID) + rest }

// edit stages one change of resource resID, then applies just that resource's
// changes, or stops at staging with --stage.
func (s *scope) edit(e apiEnv, resID string, change map[string]any, destructive bool, o editOpts) (*applyResult, error) {
	var cs apiChangeset
	if err := s.c.do(s.cmd.Context(), http.MethodPost, envPath(e.ID, "/changeset/changes"), nil, change, &cs); err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(cs.of(resID), func(ch apiChange) bool { return ch.made(change) }) { // applied as it was staged (envs.changes.instant_apply), or it undid a staged change; what else waits there is not this command's
		return &applyResult{Instant: true}, nil
	}
	if o.stage || o.calm && cs.restarts(resID) {
		return &applyResult{Staged: true}, nil
	}
	return s.apply(e, []string{resID}, destructive, o)
}

func (s *scope) apply(e apiEnv, only []string, destructive bool, o editOpts) (*applyResult, error) {
	body := map[string]any{"deploy": !o.noDeploy, "confirmDestructive": destructive}
	if o.message != "" {
		body["message"] = o.message
	}
	if len(only) > 0 {
		body["resources"] = only
	}
	var out applyResult
	err := s.c.do(s.cmd.Context(), http.MethodPost, envPath(e.ID, "/changeset/apply"), nil, body, &out)
	return &out, err
}

func (s *scope) changeset(e apiEnv) (apiChangeset, error) {
	var cs apiChangeset
	err := s.c.do(s.cmd.Context(), http.MethodGet, envPath(e.ID, "/changeset"), nil, nil, &cs)
	return cs, err
}

// printEdit reports an edit: applied (with its deployments), applied at once, or staged.
func printEdit(done string, res *applyResult, applyCmd, logsCmd string) error {
	if flagJSON {
		return printJSON(res)
	}
	switch {
	case res.Staged:
		stdout.step("staged", gInfo, done+stdout.paint(rDim, " (in your draft, not applied)"))
		stdout.note("", "Apply it: "+applyCmd)
	case res.Instant:
		stdout.step("done", gOK, done+stdout.paint(rDim, " (applied at once: it needs no restart)"))
	default:
		stdout.step("done", gOK, fmt.Sprintf("%s%srevision %d", done, stdout.dot(), res.Revision))
		for _, d := range res.Deployments {
			stdout.step("deploy", stateGlyph(d.State), d.Title+stdout.dot()+d.State)
		}
		for _, w := range res.Warnings {
			stdout.step("warning", gWarn, w.Name+": "+w.Message)
		}
		if len(res.Deployments) > 0 && logsCmd != "" {
			stdout.note("", "Follow it: "+logsCmd)
		}
	}
	return nil
}

// printChanges lists staged changes with what applying them needs.
func printChanges(t *tw, cs []apiChange) {
	for _, ch := range cs {
		g := gInfo
		switch ch.Impact {
		case "deploy":
			g = gActive
		case "restart":
			g = gWarn
		}
		who := ch.ResourceName
		if who == "" {
			who = "shared"
		}
		t.step(truncate(who, gutter), g, ch.Summary+t.paint(rDim, t.dot()+impactWord(ch.Impact)))
	}
}

func impactWord(i string) string {
	switch i {
	case "deploy":
		return "deploys"
	case "restart":
		return "restarts"
	}
	return "instant"
}

// ---- delegating to the flat commands ----

// delegate is a noun verb that runs an existing flat command (kild logs,
// kild redeploy, kild shell) for the referenced service: it resolves
// -s/-e/-p or a leading name to an id, then runs `kild <flat> <id> args...`.
// shortcut: flags are not parsed here, so --server and friends only reach the
// flat command (the reference is looked up with the saved login); give the
// delegate its own flags if that matters.
func delegate(flat, short string, idOf func(*scope, string) (string, error)) *cobra.Command {
	c := &cobra.Command{
		Use:                strings.Fields(flat)[0] + " [name] [flags]",
		Short:              short,
		Long:               short + ".\nThe same as `kild " + flat + "` with the reference resolved: flags are " + "`kild " + flat + "`'s; see kild " + flat + " --help.",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, raw []string) error {
			_ = cmd.InheritedFlags() // merges the noun's -p/-e flags, which flag parsing (off here) would have done
			refs, rest := takeRefs(raw)
			for _, a := range rest {
				switch a {
				case "-h", "--help":
					return runFlat(cmd, append(strings.Fields(flat), "--help"))
				case "--json":
					flagJSON = true
				case "-y", "--yes":
					flagYes = true
				}
			}
			ref := refs["ref"]
			if ref == "" && len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
				ref, rest = rest[0], rest[1:]
			}
			args := strings.Fields(flat)
			if ref != "" || refs["env"] != "" || refs["project"] != "" {
				for _, k := range []string{"project", "env"} {
					if v := refs[k]; v != "" {
						_ = cmd.Flags().Set(k, v)
					}
				}
				if err := applyDefaults(cmd); err != nil {
					return err
				}
				s, err := newScope(cmd)
				if err != nil {
					return err
				}
				id, err := idOf(s, ref)
				if err != nil {
					return err
				}
				args = append(args, id)
			}
			return runFlat(cmd, append(args, rest...))
		},
	}
	return cli(c)
}

// takeRefs pulls -s/--service, -e/--env, -p/--project, --sandbox (and their = forms) out of raw, up to "--".
func takeRefs(raw []string) (map[string]string, []string) {
	names := map[string]string{"-s": "ref", "--service": "ref", "--sandbox": "ref", "-e": "env", "--env": "env", "-p": "project", "--project": "project"}
	refs := map[string]string{}
	var rest []string
	for i := 0; i < len(raw); i++ {
		a := raw[i]
		if a == "--" {
			rest = append(rest, raw[i:]...)
			break
		}
		k, v, eq := strings.Cut(a, "=")
		if key, ok := names[k]; ok {
			if !eq && i+1 < len(raw) {
				v = raw[i+1]
				i++
			}
			refs[key] = v
			continue
		}
		rest = append(rest, a)
	}
	return refs, rest
}

// runFlat runs a flat command in this process, as if typed (`kild <args>`).
func runFlat(cmd *cobra.Command, args []string) error {
	root.SetArgs(args)
	_, err := root.ExecuteC()
	if err != nil && (lastReported == nil || !errors.Is(err, lastReported)) {
		return usageProblem(cmd, err)
	}
	return err
}
