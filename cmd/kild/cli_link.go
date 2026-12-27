package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type apiProject struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type apiEnv struct {
	ID        string `json:"id"`
	ProjectID string `json:"projectId"`
	Name      string `json:"name"`
	Protected bool   `json:"protected"`
}

type apiStatus struct {
	State            string    `json:"state"`
	DeploymentID     string    `json:"deploymentId"`
	Message          string    `json:"message,omitempty"`
	Since            time.Time `json:"since"`
	LastDeployFailed bool      `json:"lastDeployFailed"`
}

type apiResource struct {
	ID       string     `json:"id"`
	Kind     string     `json:"kind"`
	Name     string     `json:"name"`
	Hostname string     `json:"hostname"`
	URL      string     `json:"url,omitempty"`
	Status   *apiStatus `json:"status,omitempty"`
	HA       *struct {
		Part string `json:"part"`
	} `json:"ha,omitempty"`
}

type apiView struct {
	Environment apiEnv        `json:"environment"`
	Resources   []apiResource `json:"resources"`
}

// listProjects returns every project you can see and their environments (all pages).
func listProjects(ctx context.Context, c *apiClient) ([]apiProject, []apiEnv, error) {
	var ps []apiProject
	var es []apiEnv
	q := url.Values{"limit": {"500"}}
	for {
		var page struct {
			Projects     []apiProject `json:"projects"`
			Environments []apiEnv     `json:"environments"`
			Next         string       `json:"next"`
		}
		if err := c.do(ctx, http.MethodGet, "/v1/projects", q, nil, &page); err != nil {
			return nil, nil, err
		}
		ps, es = append(ps, page.Projects...), append(es, page.Environments...)
		if page.Next == "" {
			return ps, es, nil
		}
		q.Set("after", page.Next)
	}
}

func envView(ctx context.Context, c *apiClient, envID string) (*apiView, error) {
	var v apiView
	if err := c.do(ctx, http.MethodGet, "/v1/environments/"+url.PathEscape(envID)+"/view", nil, nil, &v); err != nil {
		return nil, err
	}
	sort.SliceStable(v.Resources, func(i, j int) bool { // services first, then by name
		ri, rj := v.Resources[i], v.Resources[j]
		if (ri.Kind == "service") != (rj.Kind == "service") {
			return ri.Kind == "service"
		}
		return strings.ToLower(ri.Name) < strings.ToLower(rj.Name)
	})
	return &v, nil
}

// match finds want among items by id, then by case-insensitive name or hostname.
func match[T any](what, want string, items []T, id, name func(T) string) (T, error) {
	var zero T
	var hits []T
	for _, it := range items {
		if id(it) == want {
			return it, nil
		}
	}
	for _, it := range items {
		if strings.EqualFold(name(it), want) {
			hits = append(hits, it)
		}
	}
	names := make([]string, len(items))
	for i, it := range items {
		names[i] = name(it)
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		why := "There is none."
		if len(names) > 0 {
			why = "Choose one of: " + strings.Join(names, ", ") + "."
		}
		return zero, &cliError{What: fmt.Sprintf("No %s named %q", what, want), Why: why, Fix: "Check the spelling (names ignore case), or pass the id.", Code: "not_found"}
	}
	return zero, &cliError{What: fmt.Sprintf("Several %ss are named %q", what, want), Why: "Names are not unique here.", Fix: "Pass the id instead (kild status --json shows ids).", Code: "ambiguous"}
}

func resName(r apiResource) string {
	if r.Name != "" {
		return r.Name
	}
	return r.Hostname
}

// service is a resolved service: the client, the link (may be nil) and the resource.
type service struct {
	c    *apiClient
	link *link
	id   string
	name string
}

// resolveService picks the service from an argument (name or id in the linked
// environment, or a res_ or sandbox_ id anywhere) or from the link.
func resolveService(cmd *cobra.Command, arg string) (*service, error) {
	c, err := newClient(cmd, true)
	if err != nil {
		return nil, err
	}
	l, err := findLink(".")
	if err != nil {
		return nil, err
	}
	if l != nil && l.Server != "" && !sameServer(l.Server, c.base.String()) && cf.server == "" {
		return nil, &cliError{What: "This directory is attached on another instance", Why: fmt.Sprintf("It is attached to a service on %s; this command talks to %s.", l.Server, c.base.String()),
			Fix: "Link that instance (it is then picked here by itself), or attach again on this one:", Cmd: "kild link " + l.Server + "\nkild attach", Code: "other_server"}
	}
	s := &service{c: c, link: l}
	switch {
	case arg != "" && (strings.HasPrefix(arg, "res_") || strings.HasPrefix(arg, "sandbox_")):
		s.id, s.name = arg, arg
	case arg != "":
		if l == nil {
			return nil, &cliError{What: "Can't find service " + arg, Why: "Names are looked up in the attached environment, and this directory is not attached.", Fix: "Attach it, or pass the service id (res_…):", Cmd: "kild attach", Code: "not_linked"}
		}
		v, err := envView(cmd.Context(), c, l.EnvironmentID)
		if err != nil {
			return nil, err
		}
		r, err := match("service", arg, v.Resources, func(r apiResource) string { return r.ID }, resName)
		if err != nil {
			// The server's own hints name a service by its hostname, which needs no quotes.
			at := slices.IndexFunc(v.Resources, func(r apiResource) bool { return r.Hostname != "" && strings.EqualFold(r.Hostname, arg) })
			if at < 0 {
				return nil, err
			}
			r = v.Resources[at]
		}
		s.id, s.name = r.ID, resName(r)
	case l == nil:
		return nil, errNotLinked
	case l.ServiceID == "":
		return nil, &cliError{What: "No service is linked here", Why: fmt.Sprintf("%s is linked to %s / %s without a service.", l.dir, l.ProjectName, l.EnvironmentName),
			Fix: "Pass the service by name, or attach one:", Cmd: "kild attach <service>", Code: "no_service"}
	default:
		s.id, s.name = l.ServiceID, l.ServiceName
	}
	return s, nil
}

// ---- completion ----

func completionClient(cmd *cobra.Command) *apiClient {
	if applyDefaults(cmd) != nil {
		return nil
	}
	c, err := newClient(cmd, true)
	if err != nil {
		return nil
	}
	c.timeout = min(c.timeout, 5*time.Second)
	return c
}

// completeServices completes service names in the linked environment.
func completeServices(cmd *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	c := completionClient(cmd)
	l, _ := findLink(".")
	envID := ""
	if l != nil {
		envID = l.EnvironmentID
	}
	if f := cmd.Flags().Lookup("env"); f != nil && f.Value.String() != "" && c != nil {
		if _, es, err := listProjects(cmd.Context(), c); err == nil {
			if e, err := match("environment", f.Value.String(), es, func(e apiEnv) string { return e.ID }, func(e apiEnv) string { return e.Name }); err == nil {
				envID = e.ID
			}
		}
	}
	if c == nil || envID == "" {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	v, err := envView(cmd.Context(), c, envID)
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	var out []string
	for _, r := range v.Resources {
		out = append(out, resName(r)+"\t"+r.Kind)
	}
	return out, cobra.ShellCompDirectiveNoFileComp
}

func completeProjects(cmd *cobra.Command, _ []string, _ string) ([]string, cobra.ShellCompDirective) {
	c := completionClient(cmd)
	if c == nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	ps, _, err := listProjects(cmd.Context(), c)
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	var out []string
	for _, p := range ps {
		out = append(out, p.Name)
	}
	return out, cobra.ShellCompDirectiveNoFileComp
}

func completeEnvs(cmd *cobra.Command, _ []string, _ string) ([]string, cobra.ShellCompDirective) {
	c := completionClient(cmd)
	if c == nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	ps, es, err := listProjects(cmd.Context(), c)
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	projectID := ""
	if f := cmd.Flags().Lookup("project"); f != nil && f.Value.String() != "" {
		if p, err := match("project", f.Value.String(), ps, func(p apiProject) string { return p.ID }, func(p apiProject) string { return p.Name }); err == nil {
			projectID = p.ID
		}
	}
	var out []string
	for _, e := range es {
		if projectID == "" || e.ProjectID == projectID {
			out = append(out, e.Name)
		}
	}
	return out, cobra.ShellCompDirectiveNoFileComp
}

// ---- attach / detach (the directory link; kild link now links instances) ----

func init() {
	var project, env, svc string
	cmd := &cobra.Command{
		Use:   "attach [service]",
		Short: "Attach this directory to a project, environment and service",
		Long: `Saves which service this directory belongs to in .kild/link.json, so kild status,
logs, variables, run and up know what to act on, on which instance. Like git, kild
finds it from any subdirectory. The file holds ids, names and the instance's
address only (no secrets), so a repository can share it: a teammate who named
the instance differently is matched by its address.

Without flags it asks; with --project, --env and --service (names or ids) it doesn't.
A list with a single choice is picked for you.`,
		Example: `  kild attach
  kild attach web
  kild prod attach --project shop --env production --service web
  kild attach --project prj_01J… --env staging --service api --yes`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				svc = args[0]
			}
			return runAttach(cmd, project, env, svc)
		},
	}
	f := cmd.Flags()
	f.StringVar(&project, "project", "", "project name or id; env KILD_PROJECT")
	f.StringVar(&env, "env", "", "environment name or id; env KILD_ENV")
	f.StringVar(&svc, "service", "", "service name or id; env KILD_SERVICE")
	_ = cmd.RegisterFlagCompletionFunc("project", completeProjects)
	_ = cmd.RegisterFlagCompletionFunc("env", completeEnvs)
	_ = cmd.RegisterFlagCompletionFunc("service", completeServices)
	root.AddCommand(cli(clientFlags(cmd)))

	root.AddCommand(cli(&cobra.Command{
		Use:     "detach",
		Aliases: []string{"unlink"},
		Short:   "Detach this directory from its service (removes .kild/link.json)",
		Example: "  kild detach",
		Args:    cobra.NoArgs,
		RunE:    runUnlink,
	}))
}

// choose resolves a flag value, auto-picks a single item, or asks.
func choose[T any](label, what, flag, want string, items []T, id, name, hint func(T) string) (T, error) {
	var zero T
	if want != "" {
		it, err := match(what, want, items, id, name)
		if err == nil && !flagJSON {
			stderr.step(label, gDone, upperFirst(what)+stderr.paint(rDim, stderr.dot()+name(it)))
		}
		return it, err
	}
	if len(items) == 1 {
		if !flagJSON {
			stderr.step(label, gDone, upperFirst(what)+stderr.paint(rDim, stderr.dot()+name(items[0])+" (the only one)"))
		}
		return items[0], nil
	}
	if !interactive() {
		names := make([]string, len(items))
		for i, it := range items {
			names[i] = name(it)
		}
		e := needInput("The "+what, "--"+flag+" <name>").(*cliError)
		e.Why += " Choices: " + strings.Join(names, ", ") + "."
		return zero, e
	}
	cs := make([]choice, len(items))
	for i, it := range items {
		cs[i] = choice{key: id(it), label: name(it), hint: hint(it)}
	}
	c, err := pick(label, upperFirst(what), cs)
	if err != nil {
		return zero, err
	}
	return match(what, c.key, items, id, name)
}

func runAttach(cmd *cobra.Command, project, env, svc string) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	cwd, _ := os.Getwd()
	if !flagJSON {
		stderr.brand("Attach " + filepath.Base(cwd))
	}
	sp := stderr.spin("fetch", "Loading your projects…")
	ps, es, err := listProjects(ctx, c)
	sp.end(gNone, "")
	if err != nil {
		return err
	}
	if len(ps) == 0 {
		return &cliError{What: "No projects on " + c.base.Host, Why: "You can't see any project yet: create one, or ask to be added to one.", Fix: "Create a project in the dashboard:", Cmd: c.base.String(), Code: "no_projects"}
	}
	envCount := map[string]int{}
	for _, e := range es {
		envCount[e.ProjectID]++
	}
	p, err := choose("proj", "project", "project", project, ps, func(p apiProject) string { return p.ID }, func(p apiProject) string { return p.Name },
		func(p apiProject) string { return plural(envCount[p.ID], "environment") })
	if err != nil {
		return err
	}
	var pes []apiEnv
	for _, e := range es {
		if e.ProjectID == p.ID {
			pes = append(pes, e)
		}
	}
	if len(pes) == 0 {
		return &cliError{What: p.Name + " has no environments", Why: "A service lives in an environment, and this project has none.", Fix: "Create one in the dashboard:", Cmd: c.base.String(), Code: "no_envs"}
	}
	e, err := choose("env", "environment", "env", env, pes, func(e apiEnv) string { return e.ID }, func(e apiEnv) string { return e.Name },
		func(e apiEnv) string {
			if e.Protected {
				return "protected"
			}
			return ""
		})
	if err != nil {
		return err
	}
	v, err := envView(ctx, c, e.ID)
	if err != nil {
		return err
	}
	l := &link{Server: c.base.String(), Instance: c.name, ProjectID: p.ID, ProjectName: p.Name, EnvironmentID: e.ID, EnvironmentName: e.Name, dir: cwd}
	if len(v.Resources) > 0 {
		r, err := choose("svc", "service", "service", svc, v.Resources, func(r apiResource) string { return r.ID }, resName,
			func(r apiResource) string {
				h := r.Kind
				if r.Status != nil {
					state, _ := shownState(r.Status.State, r.Status.Message)
					h += " · " + state
				}
				return h
			})
		if err != nil {
			return err
		}
		l.ServiceID, l.ServiceName = r.ID, resName(r)
	} else if !flagJSON {
		stderr.step("svc", gInfo, "This environment has no services yet: linked to the environment only.")
	}
	prev, _ := findLink(cwd)
	if err := writeLink(cwd, l); err != nil {
		return err
	}
	if err := offerGitignore(cwd); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(l)
	}
	target := l.ProjectName + " / " + l.EnvironmentName
	if l.ServiceName != "" {
		target += " / " + l.ServiceName
	}
	if prev != nil && prev.dir == cwd {
		stderr.step("attach", gOK, "Reattached "+shortPath(cwd)+stderr.paint(rDim, " (was "+prev.ProjectName+" / "+prev.EnvironmentName+" / "+prev.ServiceName+")"))
	} else {
		stderr.step("attach", gOK, "Attached "+shortPath(cwd))
	}
	if c.name != "" {
		target = c.name + ": " + target
	}
	stderr.note("", target)
	stderr.blank()
	stderr.panel("Next steps", stderr.cmdRows([][2]string{
		{"kild status", "what is deployed and where"},
		{"kild logs -f", "follow the logs"},
		{"kild run -- <cmd>", "run locally with the service's variables"},
		{"kild up", "deploy this directory"},
	}))
	return nil
}

func writeLink(dir string, l *link) error {
	d := filepath.Join(dir, linkDir)
	if err := os.MkdirAll(d, 0o755); err != nil {
		return &cliError{What: "Can't create " + d, Why: err.Error(), Fix: "Check that this directory is writable.", Code: "link_unwritable"}
	}
	raw, _ := json.MarshalIndent(l, "", "  ")
	if err := os.WriteFile(filepath.Join(d, linkFile), append(raw, '\n'), 0o644); err != nil {
		return &cliError{What: "Can't write the link file", Why: err.Error(), Fix: "Check that " + d + " is writable.", Code: "link_unwritable"}
	}
	return nil
}

// offerGitignore adds .kild/ to the repository's .gitignore when asked.
func offerGitignore(dir string) error {
	gitRoot := dir
	for {
		if _, err := os.Stat(filepath.Join(gitRoot, ".git")); err == nil {
			break
		}
		parent := filepath.Dir(gitRoot)
		if parent == gitRoot {
			return nil // not in a git repository
		}
		gitRoot = parent
	}
	gi := filepath.Join(gitRoot, ".gitignore")
	raw, err := os.ReadFile(gi)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	rel, _ := filepath.Rel(gitRoot, filepath.Join(dir, linkDir))
	entry := "/" + filepath.ToSlash(rel) + "/"
	for _, line := range strings.Split(string(raw), "\n") {
		if t := strings.TrimSpace(line); t == ".kild" || t == ".kild/" || t == entry || t == strings.TrimSuffix(entry, "/") {
			return nil
		}
	}
	ok, err := confirm("git", "Add "+entry+" to .gitignore?", true)
	if err != nil || !ok {
		return err
	}
	if len(raw) > 0 && !strings.HasSuffix(string(raw), "\n") {
		entry = "\n" + entry
	}
	f, err := os.OpenFile(gi, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return &cliError{What: "Can't update .gitignore", Why: err.Error(), Fix: "Add the line " + entry + " yourself.", Code: "gitignore"}
	}
	defer func() { _ = f.Close() }()
	_, err = f.WriteString(entry + "\n")
	if err == nil && !flagJSON {
		stderr.step("git", gOK, "Added "+strings.TrimSpace(entry)+" to "+shortPath(gi))
	}
	return err
}

func runUnlink(*cobra.Command, []string) error {
	l, err := findLink(".")
	if err != nil {
		return err
	}
	if l == nil {
		stderr.step("", gInfo, "This directory is not attached: nothing to do.")
		return nil
	}
	if err := os.Remove(filepath.Join(l.dir, linkDir, linkFile)); err != nil {
		return &cliError{What: "Can't remove the link file", Why: err.Error(), Fix: "Delete " + filepath.Join(l.dir, linkDir) + " yourself.", Code: "link_unwritable"}
	}
	_ = os.Remove(filepath.Join(l.dir, linkDir)) // only when empty
	if flagJSON {
		return printJSON(map[string]string{"detached": l.dir})
	}
	stderr.step("", gOK, "Detached "+shortPath(l.dir)+stderr.paint(rDim, " (was "+l.ProjectName+" / "+l.EnvironmentName+" / "+l.ServiceName+")"))
	return nil
}

func plural(n int, w string) string {
	if n == 1 {
		return "1 " + w
	}
	return fmt.Sprintf("%d %ss", n, w)
}
