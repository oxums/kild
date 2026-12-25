package main

// kild plan, kild apply, kild pull: infrastructure as code on the project
// file (D8, docs/24-iac-file.md, core/iac). Modelled on Terraform's plan/apply
// (+/~/- lines, the summary line, -detailed-exitcode, saved plans refused once
// stale) and Railway's `railway config plan/apply/pull` (--confirm-destructive
// even with --yes, pull keeps secrets as placeholders).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/charmbracelet/x/ansi"
	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/iac"
	"github.com/lu2000luk/kild/core/iac/ts"
)

var iacf struct {
	file, project, out, output, message string
	envs                                []string
	confirmDestructive, createEnvs      bool
	createProject, deploy, force        bool
	ts                                  bool   // pull --ts
	terraform                           bool   // pull --terraform
	command                             string // plan, apply or pull: what a project.ts is told (env.command)
}

func init() {
	fileFlag := func(c *cobra.Command) {
		c.Flags().StringVarP(&iacf.file, "file", "f", "", "the project file; default: the nearest .kild/project.yaml (or .yml, .json, .ts) here or in a parent directory")
		c.Flags().StringVar(&iacf.project, "project", "", "project name or id; default: the file's project:, else the linked project")
		c.Flags().StringSliceVar(&iacf.envs, "env", nil, "only these of the file's environments (repeat or comma-separate)")
		_ = c.RegisterFlagCompletionFunc("project", completeProjects)
	}
	plan := &cobra.Command{
		Use:   "plan",
		Short: "Show what kild apply would change",
		Long: "Compares the project file with the live environments and shows what applying it would add (+), change (~) and destroy (-), field by field. " +
			"Read-only. Exit code: 0 no changes, 2 changes, 1 error (like terraform plan -detailed-exitcode). Secrets are shown as «secret». " +
			"A project.ts is a program: kild plan, apply and pull run it on this machine with Node.js, Bun or Deno, so use only files you trust.",
		Example: "  kild plan\n  kild plan --env staging\n  kild plan --out plan.json   # then: kild apply plan.json\n  kild plan --json | jq .destroy",
		Args:    cobra.NoArgs,
		RunE:    func(cmd *cobra.Command, _ []string) error { return runPlan(cmd) },
	}
	fileFlag(plan)
	plan.Flags().StringVar(&iacf.out, "out", "", "also save the plan to this file, to apply exactly it later (kild apply plan.json); it holds no secret values")

	apply := &cobra.Command{
		Use:   "apply [plan.json]",
		Short: "Make the live environments match the project file",
		Long: "Plans again, shows the plan and asks before applying it (--yes skips the question). With a saved plan (kild plan --out) it applies exactly that plan, " +
			"and refuses if anything changed since. Removing resources needs --confirm-destructive, even with --yes. Each changed environment gets one new revision; " +
			"--deploy also deploys what changed.",
		Example: "  kild apply\n  kild apply --yes --deploy\n  kild apply plan.json\n  kild apply --create-environments --create-project",
		Args:    cobra.MaximumNArgs(1),
		RunE:    func(cmd *cobra.Command, args []string) error { return runApply(cmd, args) },
	}
	fileFlag(apply)
	apply.Flags().BoolVar(&iacf.confirmDestructive, "confirm-destructive", false, "allow the plan to destroy resources (needed even with --yes)")
	apply.Flags().BoolVar(&iacf.createEnvs, "create-environments", false, "create the file's environments that don't exist yet")
	apply.Flags().BoolVar(&iacf.createProject, "create-project", false, "create the file's project if it doesn't exist")
	apply.Flags().BoolVar(&iacf.deploy, "deploy", false, "deploy what changed (and stop what was removed) right away")
	apply.Flags().StringVarP(&iacf.message, "message", "m", "", "revision message (default \"kild apply\")")

	pull := &cobra.Command{
		Use:   "pull",
		Short: "Write the live environments to the project file",
		Long: "Exports the project's environments into .kild/project.yaml: the base environment in full, the others as overrides, secrets as placeholders. " +
			"Refuses to overwrite a file whose changes are not applied yet (--force overwrites). Pulling twice gives the same bytes, and kild plan right after shows no changes.",
		Example: "  kild pull\n  kild pull --ts   # .kild/project.ts, with types\n  kild pull --env production --env staging\n  kild pull -o infra/project.yaml\n  kild pull -o -   # print it\n  kild pull --terraform   # kild.tf, for Terraform and OpenTofu",
		Args:    cobra.NoArgs,
		RunE:    func(cmd *cobra.Command, _ []string) error { return runPull(cmd) },
	}
	pull.Flags().StringVarP(&iacf.output, "output", "o", "", "where to write; - prints it; default: the existing project file, else .kild/project.yaml in the linked directory")
	pull.Flags().StringVar(&iacf.project, "project", "", "project name or id; default: the file's project:, else the linked project")
	pull.Flags().StringSliceVar(&iacf.envs, "env", nil, "environments to export (repeat or comma-separate); default: those the file lists, else all")
	pull.Flags().BoolVar(&iacf.force, "force", false, "overwrite the file even if it has changes that are not applied")
	pull.Flags().BoolVar(&iacf.ts, "ts", false, "write TypeScript (.kild/project.ts) and its types; a project.ts that is already there stays TypeScript without it")
	pull.Flags().BoolVar(&iacf.terraform, "terraform", false, "write a Terraform and OpenTofu program (kild.tf) that imports what is there, instead of the project file")
	_ = pull.RegisterFlagCompletionFunc("project", completeProjects)
	_ = pull.RegisterFlagCompletionFunc("env", completeEnvs)

	root.AddCommand(cli(clientFlags(plan)), cli(clientFlags(apply)), cli(clientFlags(pull)))
}

// projectFileNames are looked for in .kild/, in this order.
var projectFileNames = []string{"project.yaml", "project.yml", "project.json", "project.ts"}

// projectFilesIn lists the project files in a .kild directory.
func projectFilesIn(dir string) (out []string) {
	for _, n := range projectFileNames {
		p := filepath.Join(dir, n)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			out = append(out, p)
		}
	}
	return out
}

// findProjectFile walks up from dir to the nearest .kild/project.yaml, like
// findLink; "" when there is none. A TypeScript file beside another one is an error, never a guess.
func findProjectFile(dir string) (string, error) {
	dir, _ = filepath.Abs(dir)
	for {
		have := projectFilesIn(filepath.Join(dir, linkDir))
		if n := len(have); n > 1 && isTS(have[n-1]) {
			return "", &cliError{What: "Two project files", Why: shortPath(have[0]) + " and " + shortPath(have[n-1]) + " are both here, and only one can describe the project.",
				Fix: "Delete the one you don't use, or name the one you mean:", Cmd: "kild plan -f " + shortPath(have[n-1]), Code: "two_project_files"}
		} else if n > 0 {
			return have[0], nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", nil
		}
		dir = parent
	}
}

// iacTarget is a loaded file and the project it targets.
type iacTarget struct {
	c        *apiClient
	path     string
	content  []byte
	parsed   *iac.Parsed
	project  apiProject // ID empty: not found (create with --create-project)
	envVals  map[string]string
	envNames []string
	printed  string // what a project.ts printed
	source   string // a project.ts' checksum
	saved    bool   // content comes from a saved plan
}

var errNoProjectFile = &cliError{What: "No project file here", Why: "No .kild/project.yaml or .kild/project.ts in this directory or any parent.",
	Fix: "Export the live project into one, or pass the file:", Cmd: "kild pull\nkild pull --ts\nkild plan -f path/to/project.yaml", Code: "no_project_file"}

// fileProblems renders parse or plan problems with the file's path and line.
func fileProblems(path string, ps []iac.Problem) error {
	lines := make([]string, len(ps))
	for i, p := range ps {
		loc := shortPath(firstNonEmpty(p.File, path))
		if p.Line > 0 {
			loc = fmt.Sprintf("%s:%d", loc, p.Line)
			p.Line = 0 // said already
		}
		lines[i] = strings.TrimSpace(loc+" "+strings.TrimSuffix(p.Where(), ":")) + ": " + p.Message
		if p.Fix != "" {
			lines[i] += "\n  fix: " + p.Fix
		}
	}
	return &cliError{What: "The project file is not valid", Why: strings.Join(lines, "\n"), Fix: "Fix the lines above, then plan again:", Cmd: "kild plan", Code: "iac_invalid"}
}

// loadTarget reads and checks the file (locally, so syntax errors need no
// server), then resolves the project.
func loadTarget(cmd *cobra.Command, content []byte, path string) (*iacTarget, error) {
	t := &iacTarget{path: path, content: content}
	var err error
	if t.content == nil {
		if t.path == "" {
			t.path = iacf.file
		}
		if t.path == "" {
			if t.path, err = findProjectFile("."); err != nil {
				return nil, err
			}
		}
		if t.path == "" {
			return nil, errNoProjectFile
		}
	}
	if t.content == nil && isTS(t.path) {
		if err := t.loadTS(cmd); err != nil {
			return nil, err
		}
	} else if t.content == nil {
		raw, err := os.ReadFile(t.path)
		if err != nil {
			return nil, &cliError{What: "Can't read the project file", Why: err.Error(), Fix: "Check the path (or omit -f to use .kild/project.yaml).", Code: "file_unreadable"}
		}
		t.content = raw
	}
	if t.parsed == nil {
		var ie *iac.Error
		if t.parsed, err = iac.Parse(t.content); errors.As(err, &ie) {
			return nil, fileProblems(t.path, ie.Problems)
		} else if err != nil {
			return nil, err
		}
	}
	parsed := t.parsed
	if t.c == nil {
		if t.c, err = newClient(cmd, true); err != nil {
			return nil, err
		}
	}
	t.envVals = map[string]string{}
	for _, n := range parsed.FromEnvNames() {
		if v, ok := os.LookupEnv(n); ok {
			t.envVals[n] = v
		}
	}
	t.envNames = iacf.envs
	want := firstNonEmpty(iacf.project, parsed.File.Project)
	if want == "" {
		l, err := findLink(projectRoot(t.path))
		if err != nil {
			return nil, err
		}
		if l == nil {
			return nil, &cliError{What: "Which project?", Why: "The file has no project: line and this directory is not linked.",
				Fix: "Add `project: <name>` to the file, pass --project, or attach the directory:", Cmd: "kild attach", Code: "no_project"}
		}
		want = l.ProjectID
	}
	t.project, err = findProject(cmd.Context(), t.c, want, parsed.File.Workspace)
	return t, err
}

func absPath(p string) string {
	a, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	return a
}

// findProject resolves a project by id or name; a missing name returns an
// empty project (ID "") so apply can offer --create-project.
func findProject(ctx context.Context, c *apiClient, want, workspace string) (apiProject, error) {
	if strings.HasPrefix(want, domain.PrefixProject+"_") {
		return apiProject{ID: want, Name: want}, nil
	}
	var all []struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		WorkspaceID string `json:"workspaceId"`
	}
	q := url.Values{"limit": {"500"}}
	for {
		var page struct {
			Projects []struct {
				ID          string `json:"id"`
				Name        string `json:"name"`
				WorkspaceID string `json:"workspaceId"`
			} `json:"projects"`
			Next string `json:"next"`
		}
		if err := c.do(ctx, http.MethodGet, "/v1/projects", q, nil, &page); err != nil {
			return apiProject{}, err
		}
		all = append(all, page.Projects...)
		if page.Next == "" {
			break
		}
		q.Set("after", page.Next)
	}
	var hits []apiProject
	for _, p := range all {
		if strings.EqualFold(p.Name, want) && (workspace == "" || p.WorkspaceID == workspace || !strings.HasPrefix(workspace, domain.PrefixWorkspace+"_")) {
			hits = append(hits, apiProject{ID: p.ID, Name: p.Name})
		}
	}
	switch len(hits) {
	case 0:
		return apiProject{Name: want}, nil
	case 1:
		return hits[0], nil
	}
	return apiProject{}, &cliError{What: fmt.Sprintf("Several projects are named %q", want), Why: "They are in different workspaces.",
		Fix: "Set `workspace: <id>` in the file, or pass the project id (kild status --json shows it):", Cmd: "kild plan --project prj_…", Code: "ambiguous"}
}

func (t *iacTarget) notFound() error {
	return &cliError{What: fmt.Sprintf("No project named %q", t.project.Name), Why: "None of the projects you can see has that name.",
		Fix: "Check project: in the file (names ignore case), or create it on the first apply:", Cmd: "kild apply --create-project --create-environments", Code: "not_found"}
}

type iacFileBody struct {
	Content      string            `json:"content"`
	Filename     string            `json:"filename,omitempty"`
	Environments []string          `json:"environments,omitempty"`
	Env          map[string]string `json:"env,omitempty"`
}

func (t *iacTarget) body() iacFileBody {
	return iacFileBody{Content: string(t.content), Filename: filepath.Base(t.path), Environments: t.envNames, Env: t.envVals}
}

// plan asks the server for a plan; file problems come back with their lines.
func (t *iacTarget) plan(ctx context.Context) (*iac.Plan, error) {
	var p iac.Plan
	err := t.c.do(ctx, http.MethodPost, "/v1/projects/"+url.PathEscape(t.project.ID)+"/iac/plan", nil, t.body(), &p)
	return &p, t.problems(err)
}

// problems turns a 422 iac_invalid into the file:line layout.
func (t *iacTarget) problems(err error) error {
	var ce *cliError
	var ie *iac.Error
	if errors.As(err, &ce) && ce.Code == "iac_invalid" && isTS(t.path) && errors.As(err, &ie) {
		// The server read the evaluated document: its lines are not the file's.
		var ps []iac.Problem
		for _, p := range ie.Problems {
			p.Line, p.Column = 0, 0
			env := p.Environment
			if env == "pr" && t.parsed.HasPR() {
				env = iac.PREnv
			}
			var here *iac.Error
			if !t.saved && errors.As(t.parsed.Locate(env, []iac.Problem{p}), &here) {
				p = here.Problems[0]
			}
			ps = append(ps, p)
		}
		return tsProblem(t.path, "iac_invalid", "The project file is not valid for this project", ps...)
	}
	if ce != nil && ce.Code == "iac_invalid" {
		ce.What = "The project file is not valid for this project"
		ce.Why = strings.ReplaceAll(ce.Why, "\nline ", "\n"+shortPath(t.path)+":")
		ce.Fix, ce.Cmd = "Fix the lines above, then plan again:", "kild plan"
	}
	return err
}

// ---- kild plan ----

// savedPlan is what kild plan --out writes and kild apply plan.json reads.
type savedPlan struct {
	Kind         string    `json:"kind"` // "kild-plan"
	Version      int       `json:"version"`
	Server       string    `json:"server"`
	ProjectID    string    `json:"projectId"`
	File         string    `json:"file"`
	Content      string    `json:"content"`
	Source       string    `json:"source,omitempty"` // a project.ts' checksum: content is what it evaluated to
	Environments []string  `json:"environments,omitempty"`
	Plan         *iac.Plan `json:"plan"`
}

func runPlan(cmd *cobra.Command) error {
	iacf.command = "plan"
	t, err := loadTarget(cmd, nil, "")
	if err != nil {
		return err
	}
	defer func() { showPrinted(t.path, t.printed) }() // under the plan
	if t.project.ID == "" {
		return t.notFound()
	}
	sp := stderr.spin("plan", "Planning "+t.project.Name+"…")
	p, err := t.plan(cmd.Context())
	sp.end(gNone, "")
	if err != nil {
		return err
	}
	if iacf.out != "" {
		raw, _ := json.MarshalIndent(savedPlan{Kind: "kild-plan", Version: 1, Server: t.c.base.String(), ProjectID: t.project.ID, File: t.path,
			Content: string(t.content), Source: t.source, Environments: t.envNames, Plan: p}, "", "  ")
		if err := os.WriteFile(iacf.out, append(raw, '\n'), 0o600); err != nil {
			return &cliError{What: "Can't save the plan", Why: err.Error(), Fix: "Pass a writable path to --out.", Code: "plan_unwritable"}
		}
	}
	if flagJSON {
		_ = json.NewEncoder(os.Stdout).Encode(p)
	} else {
		renderPlan(stdout, t.project.Name, p)
		if iacf.out != "" && p.Changes {
			stdout.step("", gInfo, "Saved to "+shortPath(iacf.out)+". Apply exactly this plan with: kild apply "+iacf.out)
		}
	}
	if p.Changes {
		return exitCode(2)
	}
	return nil
}

// renderPlan prints a plan the Terraform way, in kild's look.
func renderPlan(w *tw, project string, p *iac.Plan) {
	w.brand("Plan · " + project)
	sym := map[domain.ResourceChange]string{domain.ResourceAdded: "+", domain.ResourceChanged: "~", domain.ResourceRemoved: "-"}
	col := map[domain.ResourceChange]role{domain.ResourceAdded: rGreen, domain.ResourceChanged: rYellow, domain.ResourceRemoved: rRed}
	for _, e := range p.Environments {
		head := w.paint(rBold, e.Name)
		switch {
		case e.Create:
			head += w.paint(rGreen, "  new environment")
		default:
			head += w.paint(rDim, fmt.Sprintf("  r%d", e.BaseRevision))
		}
		if !e.Changed() {
			head += w.paint(rDim, w.dot()+"no changes")
		}
		w.printf("%s\n", head)
		renderChanges(w, e.Resources, e.Fields, 40)
		for _, warn := range e.Warnings {
			w.step("", gWarn, warn)
		}
		w.blank()
	}
	if len(p.Automations) > 0 {
		w.printf("%s\n", w.paint(rBold, "automations"))
		for _, a := range p.Automations {
			w.printf("  %s %s\n", w.paint(col[a.Change], sym[a.Change]), w.paint(col[a.Change], a.Key))
			for _, f := range a.Fields { // the new value whole: a prompt is what the agent will do with your rights
				if a.Change == domain.ResourceAdded {
					w.printf("      %s %s\n", w.paint(rDim, iac.Dotted(f.Path)+":"), fieldValue(w, f.After, math.MaxInt))
					continue
				}
				w.printf("      %s %s %s %s\n", w.paint(rDim, iac.Dotted(f.Path)+":"), fieldValue(w, f.Before, 30), w.paint(rDim, arrow(w)), fieldValue(w, f.After, math.MaxInt))
			}
		}
		if slices.ContainsFunc(p.Automations, func(a iac.ResourceChange) bool { return a.Change != domain.ResourceRemoved }) {
			w.printf("  %s\n", w.paint(rDim, "Once applied, the added and changed ones run as you, with your permissions."))
		}
		w.blank()
	}
	for _, warn := range p.Warnings {
		w.step("", gWarn, warn)
	}
	if !p.Changes {
		w.step("", gOK, "No changes. The live environments match the file.")
		return
	}
	sum := fmt.Sprintf("Plan: %s to add, %s to change, %s to destroy.", w.paint(rGreen, fmt.Sprint(p.Add)), w.paint(rYellow, fmt.Sprint(p.Change)), w.paint(rRed, fmt.Sprint(p.Destroy)))
	if len(p.Create) > 0 {
		sum += fmt.Sprintf(" Creates %s: %s.", plural(len(p.Create), "environment"), strings.Join(p.Create, ", "))
	}
	w.printf("%s\n", w.paint(rBold, sum))
}

// renderChanges prints what happens to each resource, field by field, then the environment's own fields.
// renderChanges prints a diff, with values of up to n characters. Names, paths
// and values are other people's: they never steer the terminal.
func renderChanges(w *tw, list []iac.ResourceChange, fields []domain.FieldChange, n int) {
	short, dotted := n*3/4, func(p string) string { return w.paint(rDim, oneLine(iac.Dotted(p), 200)+":") }
	sym := map[domain.ResourceChange]string{domain.ResourceAdded: "+", domain.ResourceChanged: "~", domain.ResourceRemoved: "-"}
	col := map[domain.ResourceChange]role{domain.ResourceAdded: rGreen, domain.ResourceChanged: rYellow, domain.ResourceRemoved: rRed}
	kw, nw := 0, 0
	for _, r := range list {
		kw, nw = max(kw, ansi.StringWidth(r.Key)), max(nw, len(r.Kind))
	}
	for _, r := range list {
		line := fmt.Sprintf("  %s %s  %s  %s", w.paint(col[r.Change], sym[r.Change]), w.paint(col[r.Change], pad(r.Key, kw)), w.paint(rDim, pad(string(r.Kind), nw)), oneLine(r.Name, 200))
		if r.Change == domain.ResourceRemoved {
			line += w.paint(rRed, "  (destroyed)")
		}
		w.printf("%s\n", line)
		for _, f := range r.Fields {
			if r.Change == domain.ResourceAdded { // it had nothing before
				w.printf("      %s %s\n", dotted(f.Path), fieldValue(w, f.After, n))
				continue
			}
			w.printf("      %s %s %s %s\n", dotted(f.Path), fieldValue(w, f.Before, short), w.paint(rDim, arrow(w)), fieldValue(w, f.After, n))
		}
	}
	for _, f := range fields {
		w.printf("  %s %s %s %s %s\n", w.paint(rYellow, "~"), dotted(f.Path), fieldValue(w, f.Before, short), w.paint(rDim, arrow(w)), fieldValue(w, f.After, n))
	}
}

func pad(s string, n int) string { return s + strings.Repeat(" ", max(n-ansi.StringWidth(s), 0)) }

func arrow(w *tw) string {
	if w.uni {
		return "→"
	}
	return "->"
}

// maskedValue is what the server writes instead of a value, exactly: anything
// else that begins like it is somebody's own text.
var maskedValue = regexp.MustCompile(`^«(secret|sealed|planned|generated|new value|new value from \$\w+)»$`)

// fieldValue shows a value compactly: strings quoted, the rest as JSON.
func fieldValue(w *tw, v any, n int) string {
	switch t := v.(type) {
	case nil:
		return w.paint(rDim, "(none)")
	case string:
		if maskedValue.MatchString(t) {
			return w.paint(rDim, t)
		}
		return truncate(fmt.Sprintf("%q", t), n)
	}
	raw, _ := json.Marshal(v)
	return oneLine(string(raw), n)
}

// ---- kild apply ----

func runApply(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()
	iacf.command = "apply"
	var t *iacTarget
	var reviewed *iac.Plan
	saved := len(args) == 1
	if saved {
		raw, err := os.ReadFile(args[0])
		if err != nil {
			return &cliError{What: "Can't read the saved plan", Why: err.Error(), Fix: "Pass the file kild plan --out wrote.", Code: "plan_unreadable"}
		}
		var sp savedPlan
		if json.Unmarshal(raw, &sp) != nil || sp.Kind != "kild-plan" || sp.Plan == nil {
			return &cliError{What: "Not a saved plan", Why: args[0] + " is not a file written by kild plan --out.", Fix: "Save one first:", Cmd: "kild plan --out plan.json", Code: "plan_invalid"}
		}
		iacf.project = sp.ProjectID
		if t, err = loadTarget(cmd, []byte(sp.Content), sp.File); err != nil {
			return err
		}
		if !sameServer(sp.Server, t.c.base.String()) {
			return &cliError{What: "The plan is for another server", Why: fmt.Sprintf("It was made against %s; you are signed in to %s.", sp.Server, t.c.base.String()),
				Fix: "Plan again here:", Cmd: "kild plan --out plan.json", Code: "other_server"}
		}
		t.saved = true
		changed := func(disk []byte) bool {
			if sp.Source != "" {
				return sourceHash(disk) != sp.Source
			}
			return !bytes.Equal(disk, []byte(sp.Content))
		}
		if disk, err := os.ReadFile(sp.File); err == nil && changed(disk) && !flagJSON {
			stderr.step("", gWarn, shortPath(sp.File)+" changed since the plan was saved; applying the saved plan, not the file.")
		}
		t.envNames, reviewed = sp.Environments, sp.Plan
		if !flagJSON {
			renderPlan(stdout, t.project.Name, reviewed)
		}
	} else {
		var err error
		if t, err = loadTarget(cmd, nil, ""); err != nil {
			return err
		}
		defer func() { showPrinted(t.path, t.printed) }()
		if t.project.ID == "" {
			if !iacf.createProject {
				return t.notFound()
			}
			if err := createIaCProject(ctx, t); err != nil {
				return err
			}
		}
		sp := stderr.spin("plan", "Planning "+t.project.Name+"…")
		reviewed, err = t.plan(ctx)
		sp.end(gNone, "")
		if err != nil {
			return err
		}
		if !flagJSON {
			renderPlan(stdout, t.project.Name, reviewed)
		}
	}
	if !reviewed.Changes {
		if flagJSON {
			_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"plan": reviewed, "revisions": map[string]int64{}, "applied": false})
		}
		return nil
	}
	if err := confirmApply(reviewed, saved); err != nil {
		return err
	}
	base := map[string]int64{}
	for _, e := range reviewed.Environments {
		base[e.Name] = e.BaseRevision
	}
	in := struct {
		iacFileBody
		Hash               string           `json:"hash"`
		BaseRevisions      map[string]int64 `json:"baseRevisions"`
		ConfirmDestructive bool             `json:"confirmDestructive"`
		CreateEnvironments bool             `json:"createEnvironments"`
		Message            string           `json:"message,omitempty"`
		Deploy             bool             `json:"deploy"`
	}{t.body(), reviewed.Hash, base, iacf.confirmDestructive, iacf.createEnvs, iacf.message, iacf.deploy}
	var res struct {
		Plan        *iac.Plan        `json:"plan"`
		Revisions   map[string]int64 `json:"revisions"`
		Created     []string         `json:"created"`
		Deployments []struct {
			ID         string `json:"id"`
			ResourceID string `json:"resourceId"`
		} `json:"deployments"`
		Failed []string `json:"failed"`
	}
	sp := stderr.spin("apply", "Applying…")
	err := t.c.do(ctx, http.MethodPost, "/v1/projects/"+url.PathEscape(t.project.ID)+"/iac/apply", nil, in, &res)
	sp.end(gNone, "")
	if err = t.problems(err); err != nil {
		var ce *cliError
		if errors.As(err, &ce) && ce.Code == "plan_stale" {
			ce.Fix, ce.Cmd = "Plan again, review it, then apply:", "kild plan\nkild apply"
		}
		return err
	}
	var failed error
	if len(res.Failed) > 0 {
		failed = &cliError{What: plural(len(res.Failed), "automation") + " not applied", Why: strings.Join(res.Failed, "\n") + "\nEverything else in the plan is applied.",
			Fix: "Fix the cause, then see what is left:", Cmd: "kild plan", Code: "automations_not_applied"}
	}
	if flagJSON {
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"plan": res.Plan, "revisions": res.Revisions, "created": res.Created, "deployments": res.Deployments, "failed": res.Failed, "applied": true})
		return failed
	}
	names := make([]string, 0, len(res.Revisions))
	for n := range res.Revisions {
		names = append(names, n)
	}
	sort.Strings(names)
	parts := make([]string, len(names))
	for i, n := range names {
		parts[i] = fmt.Sprintf("%s r%d", n, res.Revisions[n])
	}
	if n := len(reviewed.Automations) - len(res.Failed); n > 0 {
		parts = append(parts, plural(n, "automation"))
	}
	if len(parts) == 0 {
		return failed
	}
	msg := "Applied: " + strings.Join(parts, ", ")
	if len(res.Created) > 0 {
		msg += stdout.dot() + "created " + strings.Join(res.Created, ", ")
	}
	stdout.step("", gOK, msg)
	if iacf.deploy {
		stdout.step("", gInfo, fmt.Sprintf("Started %s. Follow them with: kild status", plural(len(res.Deployments), "deployment")))
	} else {
		stdout.note("", "Nothing was deployed. Deploy the changes with kild apply --deploy next time, or from the dashboard.")
	}
	return failed
}

// confirmApply asks before applying; destroying and creating environments
// each need their flag when nobody can be asked (D8: even with --yes).
func confirmApply(p *iac.Plan, saved bool) error {
	if len(p.Create) > 0 && !iacf.createEnvs {
		if !interactive() {
			return &cliError{What: "The plan creates environments", Why: strings.Join(p.Create, ", ") + " don't exist in this project yet.",
				Fix: "Allow creating them:", Cmd: "kild apply --create-environments", Code: "environment_missing"}
		}
		ok, err := confirm("apply", fmt.Sprintf("Create %s (%s)?", plural(len(p.Create), "environment"), strings.Join(p.Create, ", ")), false)
		if err != nil || !ok {
			return orCancelled(err)
		}
		iacf.createEnvs = true
	}
	if p.Destructive && !iacf.confirmDestructive {
		if !interactive() {
			return &cliError{What: "The plan destroys resources", Why: fmt.Sprintf("Applying it removes %s and their data; that cannot be undone. --yes alone never destroys anything.", plural(p.Destroy, "resource")),
				Fix: "Review the plan above, then confirm:", Cmd: "kild apply --confirm-destructive", Code: "confirmation_required"}
		}
		ok, err := confirm("apply", fmt.Sprintf("Destroy %s? This cannot be undone.", plural(p.Destroy, "resource")), false)
		if err != nil || !ok {
			return orCancelled(err)
		}
		iacf.confirmDestructive = true
		return nil // that was the question
	}
	if flagYes || saved {
		return nil // a saved plan was reviewed when it was made, as with terraform apply plan.tfplan
	}
	if !interactive() {
		return &cliError{What: "Confirmation needed", Why: "kild apply asks before changing anything, and there is no terminal to ask in.",
			Fix: "Review the plan above, then apply without the question:", Cmd: "kild apply --yes", Code: "input_required"}
	}
	ok, err := confirm("apply", "Apply these changes?", false)
	if err != nil || !ok {
		return orCancelled(err)
	}
	return nil
}

func orCancelled(err error) error {
	if err != nil {
		return err
	}
	return &cliError{What: "Not applied", Why: "You answered no; nothing changed.", Code: "cancelled"}
}

// createIaCProject creates the file's project with its first environment.
func createIaCProject(ctx context.Context, t *iacTarget) error {
	envs := t.parsed.Environments()
	first := "production"
	if len(envs) > 0 && !contains(envs, first) {
		first = envs[0]
	}
	body := map[string]any{"name": t.project.Name, "environment": first}
	if ws := t.parsed.File.Workspace; strings.HasPrefix(ws, domain.PrefixWorkspace+"_") {
		body["workspaceId"] = ws
	}
	var out struct {
		Project apiProject `json:"project"`
	}
	if err := t.c.do(ctx, http.MethodPost, "/v1/projects", nil, body, &out); err != nil {
		return err
	}
	t.project = out.Project
	if !flagJSON {
		stderr.step("", gOK, "Created project "+out.Project.Name+" with environment "+first)
	}
	return nil
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// ---- kild pull ----

// pullProject finds what to export: --project, else the one of the project file, else the linked one.
func pullProject(cmd *cobra.Command, c *apiClient, existing *iac.Parsed) (apiProject, error) {
	want, ws := iacf.project, ""
	if existing != nil {
		ws = existing.File.Workspace
		if want == "" {
			want = existing.File.Project
		}
	}
	if want == "" {
		l, err := findLink(".")
		if err != nil {
			return apiProject{}, err
		}
		if l == nil {
			return apiProject{}, &cliError{What: "Which project?", Why: "This directory is not linked and no --project was given.", Fix: "Attach it, or name the project:", Cmd: "kild attach\nkild pull --project <name>", Code: "no_project"}
		}
		want = l.ProjectID
	}
	return findProject(cmd.Context(), c, want, ws)
}

// runPullTerraform writes the project as a Terraform program, with a block that
// imports each thing: the first terraform apply changes nothing.
func runPullTerraform(cmd *cobra.Command) error {
	path := iacf.output
	if path == "" {
		path = "kild.tf"
	}
	if iacf.ts || path != "-" && !strings.EqualFold(filepath.Ext(path), ".tf") {
		return &cliError{What: "--terraform writes a .tf file", Why: "Terraform and OpenTofu read only files with that ending.", Fix: "Leave --ts and -o out, or name a .tf file:", Cmd: "kild pull --terraform -o infra/kild.tf", Code: "usage"}
	}
	var old []byte
	if path != "-" {
		var err error
		if old, err = os.ReadFile(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return &cliError{What: "Can't read " + shortPath(path), Why: err.Error(), Fix: "Check its permissions, or write elsewhere with -o.", Code: "file_unreadable"}
		}
	}
	var existing *iac.Parsed
	if from, _ := findProjectFile("."); from != "" && !isTS(from) {
		if raw, err := os.ReadFile(from); err == nil {
			existing, _ = iac.Parse(raw)
		}
	}
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	project, err := pullProject(cmd, c, existing)
	if err != nil {
		return err
	}
	if project.ID == "" {
		return (&iacTarget{project: project}).notFound()
	}
	q := url.Values{"format": {"terraform"}, "environment": iacf.envs}
	var res struct {
		Content      string   `json:"content"`
		Environments []string `json:"environments"`
	}
	sp := stderr.spin("pull", "Exporting "+project.Name+"…")
	err = c.do(cmd.Context(), http.MethodGet, "/v1/projects/"+url.PathEscape(project.ID)+"/iac/pull", q, nil, &res)
	sp.end(gNone, "")
	if hasCode(err, "validation_failed") { // it knows only yaml and json
		return &cliError{What: "This Kild server can't write Terraform yet", Why: "It is older than this kild command.", Fix: "Update it, on the server:", Cmd: "sudo kild update", Code: "server_too_old"}
	}
	if err != nil {
		return err
	}
	if path == "-" {
		_, _ = os.Stdout.WriteString(res.Content)
		return nil
	}
	changed := string(old) != res.Content
	if changed && old != nil && !iacf.force {
		return &cliError{What: shortPath(path) + " is already here", Why: "It differs from the live project, and what you wrote in it would be lost.",
			Fix: "Print the live project to compare, or overwrite the file:", Cmd: "kild pull --terraform -o -\nkild pull --terraform --force", Code: "local_changes"}
	}
	if changed {
		if err := writeFileAtomic(path, []byte(res.Content)); err != nil {
			return err
		}
	}
	if flagJSON {
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"path": path, "environments": res.Environments, "changed": changed})
	}
	if !changed {
		stdout.step("pull", gOK, shortPath(path)+" is already up to date")
		return nil
	}
	stdout.step("pull", gOK, fmt.Sprintf("Wrote %s (%s: %s)", shortPath(path), plural(len(res.Environments), "environment"), strings.Join(res.Environments, ", ")))
	stdout.step("", gNone, "Next: install the provider (its address is at the top of the file), then terraform init and terraform plan. It should only import. Secrets stay on the server; the file says where to put new values.")
	return nil
}

func runPull(cmd *cobra.Command) error {
	ctx := cmd.Context()
	iacf.command = "pull"
	if iacf.terraform {
		return runPullTerraform(cmd)
	}
	path := iacf.output
	if path == "" {
		found, err := findProjectFile(".")
		if err != nil {
			return err
		}
		path = found
		if path != "" && iacf.ts && !isTS(path) {
			return &cliError{What: shortPath(path) + " is already here", Why: "A project has one project file, and kild does not delete yours.",
				Fix: "Write the TypeScript version beside it, compare, then delete the old one:", Cmd: "kild pull --ts -o " + filepath.ToSlash(shortPath(filepath.Join(filepath.Dir(path), "project.ts"))), Code: "file_exists"}
		}
	}
	if path == "" {
		path = filepath.Join(startDir(), iac.DefaultPath)
		if iacf.ts {
			path = filepath.Join(startDir(), linkDir, "project.ts")
		}
	}
	toStdout := path == "-"
	if iacf.ts && !toStdout && !isTS(path) {
		return &cliError{What: "--ts writes a .ts file", Why: shortPath(path) + " has another ending.", Fix: "Leave --ts out, or name a .ts file:", Cmd: "kild pull --ts -o infra/project.ts", Code: "usage"}
	}
	asTS := iacf.ts || isTS(path)
	var existing *iac.Parsed
	var old []byte
	if !toStdout {
		raw, err := os.ReadFile(path)
		switch {
		case err == nil:
			old = raw
		case !errors.Is(err, fs.ErrNotExist):
			return &cliError{What: "Can't read " + shortPath(path), Why: err.Error(), Fix: "Check its permissions, or write elsewhere with -o.", Code: "file_unreadable"}
		}
	}
	envs := iacf.envs
	var c *apiClient
	var project apiProject
	switch {
	case old != nil && isTS(path):
		if !iacf.force && !ts.Untouched(old) {
			return &cliError{What: shortPath(path) + " was written or changed by hand", Why: "kild pull writes plain data, so your own code in it would be lost.",
				Fix: "Print the live project to compare, or overwrite the file:", Cmd: "kild pull --ts -o -\nkild pull --force", Code: "local_changes"}
		}
		t, err := loadTarget(cmd, nil, path) // for its environments and pr block
		if err == nil {
			existing, c, project = t.parsed, t.c, t.project
			if len(envs) == 0 {
				envs = existing.Environments()
			}
		} else if !iacf.force || errors.Is(err, context.Canceled) || hasCode(err, "runtime_missing", "runtime_too_old") {
			return err
		} else {
			stderr.step("", gWarn, shortPath(path)+" does not run, so its list of environments, workspace and PR environments are not kept. Check the new file before you apply it.")
		}
	case old == nil && asTS: // from the project file here: keep its environments and pr block
		if from, _ := findProjectFile("."); from != "" && isTS(from) {
			t, err := loadTarget(cmd, nil, from)
			if err == nil {
				existing, c, project = t.parsed, t.c, t.project
				if len(envs) == 0 {
					envs = existing.Environments()
				}
			} else if errors.Is(err, context.Canceled) {
				return err
			} else {
				stderr.step("", gWarn, shortPath(from)+" does not run, so this shows every environment, without its PR environments.")
			}
		} else if from != "" {
			if raw, err := os.ReadFile(from); err == nil {
				if existing, _ = iac.Parse(raw); existing != nil && len(envs) == 0 {
					envs = existing.Environments()
				}
			}
		}
	case old != nil && !iacf.force:
		t, err := loadTarget(cmd, old, path)
		if err != nil {
			return &cliError{What: shortPath(path) + " has edits kild can't check", Why: err.Error(),
				Fix: "Fix it and apply it first, or overwrite it with the live state:", Cmd: "kild pull --force", Code: "local_changes"}
		}
		existing, c, project = t.parsed, t.c, t.project
		if len(envs) == 0 {
			envs = existing.Environments()
		}
		if project.ID != "" {
			t.envNames = envs
			p, err := t.plan(ctx)
			if err != nil {
				return &cliError{What: shortPath(path) + " can't be compared with the live project", Why: err.Error(),
					Fix: "Fix it, or overwrite it with the live state:", Cmd: "kild pull --force", Code: "local_changes"}
			}
			if p.Changes {
				return &cliError{What: shortPath(path) + " has changes that are not applied",
					Why: fmt.Sprintf("Pulling would overwrite them (the file would %d add, %d change, %d destroy). kild plan shows them.", p.Add, p.Change, p.Destroy),
					Fix: "Apply them first, or throw them away:", Cmd: "kild apply\nkild pull --force", Code: "local_changes"}
			}
		}
	case old != nil:
		if p, err := iac.Parse(old); err == nil {
			existing = p
			if len(envs) == 0 {
				envs = p.Environments()
			}
		}
	}
	if c == nil {
		var err error
		if c, err = newClient(cmd, true); err != nil {
			return err
		}
		if project, err = pullProject(cmd, c, existing); err != nil {
			return err
		}
	}
	if project.ID == "" {
		return (&iacTarget{project: project}).notFound()
	}
	q := url.Values{}
	for _, e := range envs {
		q.Add("environment", e)
	}
	var res struct {
		File         *iac.File `json:"file"`
		Environments []string  `json:"environments"`
		SchemaURL    string    `json:"schemaUrl"`
	}
	sp := stderr.spin("pull", "Exporting "+project.Name+"…")
	err := c.do(ctx, http.MethodGet, "/v1/projects/"+url.PathEscape(project.ID)+"/iac/pull", q, nil, &res)
	sp.end(gNone, "")
	if err != nil {
		return err
	}
	if existing != nil { // the pr block is not stored on the server yet: keep yours
		if err := iac.CarryPR(res.File, existing); err != nil {
			return err
		}
	}
	if existing != nil && existing.File.Workspace != "" {
		res.File.Workspace = existing.File.Workspace
	}
	content := iac.Render(res.File, res.SchemaURL, strings.EqualFold(filepath.Ext(path), ".json"))
	if asTS {
		p, err := iac.Parse(content)
		if err != nil {
			return err
		}
		if content, err = ts.Render(p); err != nil {
			return &cliError{What: "This project can't be written as TypeScript", Why: upperFirst(err.Error()) + ".", Fix: "Export it as YAML:", Cmd: "kild pull -o -", Code: "ts_unsupported"}
		}
	}
	if toStdout {
		_, _ = os.Stdout.Write(content)
		return nil
	}
	changed := !bytes.Equal(content, old)
	if changed {
		if err := writeFileAtomic(path, content); err != nil {
			return err
		}
	}
	if asTS {
		if _, err := writeTypes(ctx, c, filepath.Dir(path), project.ID); err != nil {
			return err
		}
	}
	if flagJSON {
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"path": path, "environments": res.Environments, "changed": changed})
		return nil
	}
	if changed {
		stdout.step("pull", gOK, fmt.Sprintf("Wrote %s (%s: %s)", shortPath(path), plural(len(res.Environments), "environment"), strings.Join(res.Environments, ", ")))
	} else {
		stdout.step("pull", gOK, shortPath(path)+" is already up to date")
	}
	warnIgnored(path)
	return nil
}

func writeFileAtomic(path string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return &cliError{What: "Can't create " + shortPath(filepath.Dir(path)), Why: err.Error(), Fix: "Check the permissions, or write elsewhere with -o.", Code: "file_unwritable"}
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, content, 0o644); err != nil {
		return &cliError{What: "Can't write " + shortPath(path), Why: err.Error(), Fix: "Check the permissions, or write elsewhere with -o.", Code: "file_unwritable"}
	}
	return os.Rename(tmp, path)
}

// ignored reports whether git ignores path (false when git is missing).
func ignored(path string) bool {
	cmd := exec.Command("git", "check-ignore", "-q", path)
	cmd.Dir = filepath.Dir(absPath(path))
	return cmd.Run() == nil
}
