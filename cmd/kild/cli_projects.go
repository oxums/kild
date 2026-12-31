package main

// kild project ..., kild environment ... (the new verbs; duplicate, sync,
// sleep and the rest live in cli_envs.go, cli_envs_life.go, cli_gates.go)
// and kild list: the noun commands of D170 over /v1/projects,
// /v1/environments and GET /v1/tree.

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"charm.land/huh/v2"
	"github.com/spf13/cobra"
)

func init() {
	proj := &cobra.Command{
		Use:     "project [name] [command]",
		Aliases: []string{"projects", "proj"},
		Short:   "Projects: list, create, rename, delete, their environments; apply staged changes",
		Long: `Without a command it lists your projects; with a name it shows that project's
environments and what runs in them. The name may come before the command:
kild project shop rename store is kild project rename shop store.`,
		Example: `  kild projects
  kild project shop
  kild project create shop
  kild project shop rename store
  kild project shop envs
  kild project shop environment create staging --from production
  kild project shop apply              # every environment with staged changes
  kild project shop production apply   # that environment's draft`,
	}
	noun(proj, []string{"project", "env"}, projectList, projectShow, completeProjects)

	proj.AddCommand(verb(&cobra.Command{
		Use: "list", Aliases: []string{"ls"}, Short: "List your projects",
		Example: "  kild project list\n  kild projects --json | jq -r '.[].name'",
		Args:    cobra.NoArgs,
		RunE:    func(cmd *cobra.Command, _ []string) error { return projectList(cmd, "") },
	}))
	proj.AddCommand(verb(&cobra.Command{
		Use: "show [project]", Aliases: []string{"info"}, Short: "A project's environments and what runs in them",
		Example: "  kild project show shop", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeProjects,
		RunE: func(cmd *cobra.Command, args []string) error { return projectShow(cmd, firstOr(args, "")) },
	}))

	var workspace, firstEnv string
	create := &cobra.Command{
		Use: "create <name>", Aliases: []string{"new"}, Short: "Create a project and its first environment",
		Example: "  kild project create shop\n  kild project create shop --workspace acme --first-env staging",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			body := map[string]string{"name": args[0], "environment": firstEnv}
			if workspace != "" {
				var ws struct {
					Items []struct{ ID, Name, Slug string } `json:"items"`
				}
				if err := c.do(cmd.Context(), http.MethodGet, "/v1/workspaces", url.Values{"limit": {"500"}}, nil, &ws); err != nil {
					return err
				}
				w, err := match("workspace", workspace, ws.Items, func(w struct{ ID, Name, Slug string }) string { return w.ID },
					func(w struct{ ID, Name, Slug string }) string { return w.Name })
				if err != nil {
					return err
				}
				body["workspaceId"] = w.ID
			}
			var out struct {
				Project     apiProject `json:"project"`
				Environment apiEnv     `json:"environment"`
			}
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/projects", nil, body, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			stdout.step("created", gOK, out.Project.Name+stdout.paint(rDim, stdout.dot()+"with "+out.Environment.Name))
			stdout.blank()
			stdout.panel("Next steps", stdout.cmdRows([][2]string{
				{"kild attach --project " + quoteArg(out.Project.Name), "attach this directory to it"},
				{"kild project " + quoteArg(out.Project.Name) + " environment create staging", "add an environment"},
				{"kild open", "add services in the dashboard"},
			}))
			return nil
		},
	}
	create.Flags().StringVar(&workspace, "workspace", "", "workspace name or id (default: your personal one)")
	create.Flags().StringVar(&firstEnv, "first-env", "", "name of the first environment (default: production)")
	proj.AddCommand(verb(create))

	proj.AddCommand(verb(&cobra.Command{
		Use: "rename [project] <new name>", Short: "Rename a project",
		Example: "  kild project rename shop store\n  kild project shop rename store", Args: cobra.RangeArgs(1, 2), ValidArgsFunction: completeProjects,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			p, err := s.project(firstOr(args[:len(args)-1], ""))
			if err != nil {
				return err
			}
			var out apiProject
			if err := s.c.do(cmd.Context(), http.MethodPatch, "/v1/projects/"+url.PathEscape(p.ID), nil, map[string]string{"name": args[len(args)-1]}, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			stdout.step("renamed", gOK, p.Name+" → "+out.Name)
			return nil
		},
	}))

	proj.AddCommand(verb(&cobra.Command{
		Use: "delete [project]", Aliases: []string{"rm", "remove"}, Short: "Delete a project, its environments, history and data",
		Long:    "Deletes everything inside, and its data key: stored secrets, also in backups, can no longer be decrypted. Asks you to type the name (or --yes).",
		Example: "  kild project delete shop\n  kild project shop delete --yes", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeProjects,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			p, err := s.project(firstOr(args, ""))
			if err != nil {
				return err
			}
			if err := confirmDanger(fmt.Sprintf("delete project %s and its %s%s on %s", p.Name, plural(len(s.tree.envsOf(p.ID)), "environment"), s.runsInProgress(p.ID, func(_, _ string) bool { return true }), s.c.base.Host), p.Name, "kild project delete "+quoteArg(p.Name)); err != nil {
				return err
			}
			if err := s.c.do(cmd.Context(), http.MethodDelete, "/v1/projects/"+url.PathEscape(p.ID), url.Values{"confirm": {p.Name}}, nil, nil); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(map[string]string{"deleted": p.ID})
			}
			stdout.step("deleted", gOK, p.Name)
			return nil
		},
	}))

	proj.AddCommand(verb(&cobra.Command{
		Use: "environments [project]", Aliases: []string{"envs"}, Short: "List a project's environments",
		Example: "  kild project shop envs", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeProjects,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				_ = cmd.Flags().Set("project", args[0])
			}
			return envList(cmd, "")
		},
	}))

	envGroup := &cobra.Command{Use: "environment [name] [command]", Aliases: []string{"env"}, Short: "Create, rename, delete or apply one of its environments"}
	noun(envGroup, nil, envList, envShow, completeEnvs)
	for _, v := range envVerbs() {
		envGroup.AddCommand(v)
	}
	proj.AddCommand(envGroup)
	for _, alias := range []string{"create-environment", "create_environment", "create_envoirment"} { // the owner's spellings
		c := envCreateCmd()
		c.Use, c.Hidden = alias+" <name>", true
		proj.AddCommand(c)
	}

	var o editOpts
	var keepGoing bool
	apply := &cobra.Command{
		Use:   "apply [project] [environment]",
		Short: "Apply your staged changes in every environment of the project (or one)",
		Long: `Shows your staged changes and what applying them needs (deploy, restart or
instant), asks, then applies each environment's draft in turn and prints a summary.
It stops at the first failure unless --keep-going. With an environment, only that one.`,
		Example: "  kild project shop apply\n  kild project shop production apply -m \"Bump workers\"\n  kild project apply shop --no-deploy --yes",
		Args:    cobra.MaximumNArgs(2), ValidArgsFunction: completeProjects,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				_ = cmd.Flags().Set("project", args[0])
			}
			if len(args) > 1 {
				_ = cmd.Flags().Set("env", args[1])
			}
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			if flagStr(cmd, "env") != "" {
				_, e, err := s.env("")
				if err != nil {
					return err
				}
				return applyEnvs(s, []apiEnv{e}, o, keepGoing)
			}
			p, err := s.project("")
			if err != nil {
				return err
			}
			return applyEnvs(s, s.tree.envsOf(p.ID), o, keepGoing)
		},
	}
	addEditFlags(apply, &o)
	_ = apply.Flags().MarkHidden("stage")
	apply.Flags().BoolVar(&keepGoing, "keep-going", false, "apply the other environments when one fails")
	proj.AddCommand(verb(apply))
	root.AddCommand(proj)

	// kild environment: the existing group gains the noun's default verb and these verbs.
	var envCmd *cobra.Command
	for _, c := range root.Commands() {
		if c.Name() == "environment" {
			envCmd = c
		}
	}
	if envCmd == nil {
		panic("cli_projects.go: the environment command is not registered (cli_envs.go)")
	}
	envCmd.Use = "environment [name] [command]"
	envCmd.Aliases = append(envCmd.Aliases, "envs")
	envCmd.Short = "Environments: list, create, rename, delete, duplicate, sync, sleep, apply staged changes"
	envCmd.Long = `Without a command it lists the environments of the attached project (or --project, or
all); with a name it shows what runs in it. The name may come before the command:
kild environment staging rename qa. Note: kild env is kild variables.`
	envCmd.Example = `  kild envs
  kild environment staging
  kild environment create qa --from staging
  kild environment staging rename qa
  kild environment production apply`
	noun(envCmd, []string{"project"}, envList, envShow, completeEnvs)
	for _, v := range envVerbs() {
		envCmd.AddCommand(v)
	}

	list := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls", "tree"},
		Short:   "Everything you can see: projects, environments and resources with their state",
		Long:    "One request (GET /v1/tree). Narrow it with --project and --env.",
		Example: "  kild list\n  kild tree --project shop\n  kild ls --json | jq '.[].environments[].resources[] | select(.state == \"failed\")'",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return printTree(cmd, flagStr(cmd, "project"), flagStr(cmd, "env"))
		},
	}
	list.Flags().StringP("project", "p", "", "only this project (name or id)")
	list.Flags().StringP("env", "e", "", "only environments with this name")
	_ = list.RegisterFlagCompletionFunc("project", completeProjects)
	_ = list.RegisterFlagCompletionFunc("env", completeEnvs)
	root.AddCommand(verb(list))
}

// quoteArg is s as one word of a shell: people paste these lines, and whoever may
// name a service must not have a command run that way.
func quoteArg(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_@%+=:,./-") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func projectList(cmd *cobra.Command, _ string) error {
	s, err := newScope(cmd)
	if err != nil {
		return err
	}
	type row struct {
		apiProject
		Environments []apiEnv `json:"environments"`
		Resources    int      `json:"resources"`
	}
	rows := make([]row, 0, len(s.tree.Projects))
	for _, p := range s.tree.Projects {
		r := row{apiProject: p, Environments: s.tree.envsOf(p.ID)}
		for _, e := range r.Environments {
			rs, _ := s.tree.resourcesOf(cmd.Context(), s.c, e.ID)
			r.Resources += len(rs)
		}
		rows = append(rows, r)
	}
	if flagJSON {
		return printJSON(rows)
	}
	if len(rows) == 0 {
		stdout.step("", gInfo, "No projects on "+s.c.base.Host+" yet. Create one:")
		stdout.note("", "kild project create <name>")
		return nil
	}
	var cells [][]string
	for _, r := range rows {
		names := make([]string, len(r.Environments))
		for i, e := range r.Environments {
			names[i] = e.Name
		}
		name := r.Name
		if s.link != nil && s.link.ProjectID == r.ID {
			name += stdout.paint(rAccent, " ●")
		}
		cells = append(cells, []string{name, strings.Join(names, ", "), fmt.Sprint(r.Resources), stdout.paint(rDim, r.ID)})
	}
	table(stdout, []string{"PROJECT", "ENVIRONMENTS", "RESOURCES", "ID"}, cells)
	return nil
}

func projectShow(cmd *cobra.Command, ref string) error {
	s, err := newScope(cmd)
	if err != nil {
		return err
	}
	p, err := s.project(ref)
	if err != nil {
		return err
	}
	return s.printTree(p.ID, "")
}

// ---- environments ----

func envVerbs() []*cobra.Command {
	envFlag := func(c *cobra.Command) *cobra.Command {
		c.Flags().StringP("env", "e", "", "environment: name, project/name or id; default: the attached one")
		_ = c.RegisterFlagCompletionFunc("env", completeEnvs)
		return verb(c)
	}
	list := envFlag(&cobra.Command{
		Use: "list", Aliases: []string{"ls"}, Short: "List environments (of the attached project, --project, or all)",
		Example: "  kild environment list\n  kild envs --project shop --json", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return envList(cmd, "") },
	})
	show := envFlag(&cobra.Command{
		Use: "show [environment]", Aliases: []string{"info", "services"}, Short: "What runs in an environment",
		Example: "  kild environment show staging\n  kild environment shop/production services", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeEnvs,
		RunE: func(cmd *cobra.Command, args []string) error { return envShow(cmd, firstOr(args, "")) },
	})
	rename := envFlag(&cobra.Command{
		Use: "rename [environment] <new name>", Short: "Rename an environment",
		Example: "  kild environment rename staging qa\n  kild environment staging rename qa", Args: cobra.RangeArgs(1, 2), ValidArgsFunction: completeEnvs,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			p, e, err := s.env(firstOr(args[:len(args)-1], ""))
			if err != nil {
				return err
			}
			var out apiEnv
			if err := s.c.do(cmd.Context(), http.MethodPatch, envPath(e.ID, ""), nil, map[string]string{"name": args[len(args)-1]}, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			stdout.step("renamed", gOK, fmt.Sprintf("%s/%s → %s", p.Name, e.Name, out.Name))
			if s.link != nil && s.link.EnvironmentID == e.ID {
				stdout.note("", "This directory stays attached (by id). Refresh the name it shows: kild attach --env "+quoteArg(out.Name))
			}
			return nil
		},
	})
	del := envFlag(&cobra.Command{
		Use: "delete [environment]", Aliases: []string{"rm", "remove"}, Short: "Delete an environment, its services, history and data",
		Long:    "Asks you to type its name (or --yes).",
		Example: "  kild environment delete qa\n  kild environment shop/qa delete --yes", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeEnvs,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			p, e, err := s.env(firstOr(args, ""))
			if err != nil {
				return err
			}
			rs, _ := s.tree.resourcesOf(cmd.Context(), s.c, e.ID)
			if err := confirmDanger(fmt.Sprintf("delete environment %s/%s (%s)%s on %s", p.Name, e.Name, plural(len(rs), "resource"), s.runsInProgress(p.ID, func(env, _ string) bool { return env == e.ID }), s.c.base.Host), e.Name,
				"kild environment delete "+quoteArg(p.Name+"/"+e.Name)); err != nil {
				return err
			}
			if err := s.c.do(cmd.Context(), http.MethodDelete, envPath(e.ID, ""), url.Values{"confirm": {e.Name}}, nil, nil); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(map[string]string{"deleted": e.ID})
			}
			stdout.step("deleted", gOK, p.Name+"/"+e.Name)
			return nil
		},
	})
	var o editOpts
	apply := envFlag(&cobra.Command{
		Use: "apply [environment]", Short: "Apply your staged changes in an environment",
		Long:    "Shows your draft and what applying it needs (deploy, restart or instant), asks, then applies it.",
		Example: "  kild environment apply\n  kild environment production apply -m \"Release 42\"\n  kild environment apply staging --no-deploy --yes",
		Args:    cobra.MaximumNArgs(1), ValidArgsFunction: completeEnvs,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, e, err := s.env(firstOr(args, ""))
			if err != nil {
				return err
			}
			return applyEnvs(s, []apiEnv{e}, o, false)
		},
	})
	addEditFlags(apply, &o)
	_ = apply.Flags().MarkHidden("stage")
	changes := envFlag(&cobra.Command{
		Use: "changes [environment]", Aliases: []string{"draft", "diff"}, Short: "Show your staged changes in an environment",
		Example: "  kild environment changes\n  kild environment production changes --json", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeEnvs,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			p, e, err := s.env(firstOr(args, ""))
			if err != nil {
				return err
			}
			cs, err := s.changeset(e)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(cs)
			}
			if len(cs.Changes) == 0 {
				stdout.step("", gInfo, "Nothing staged in "+p.Name+"/"+e.Name)
				return nil
			}
			printChanges(stdout, cs.Changes)
			stdout.note("", "Apply: kild environment apply "+quoteArg(p.Name+"/"+e.Name)+"   Drop: kild environment discard "+quoteArg(p.Name+"/"+e.Name))
			return nil
		},
	})
	discard := envFlag(&cobra.Command{
		Use: "discard [environment]", Short: "Drop all your staged changes in an environment",
		Example: "  kild environment discard staging", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeEnvs,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			p, e, err := s.env(firstOr(args, ""))
			if err != nil {
				return err
			}
			cs, err := s.changeset(e)
			if err != nil {
				return err
			}
			if len(cs.Changes) == 0 {
				stdout.step("", gInfo, "Nothing staged in "+p.Name+"/"+e.Name)
				return nil
			}
			if !flagJSON {
				printChanges(stderr, cs.Changes)
			}
			ok, err := confirm("", fmt.Sprintf("Drop these %s?", plural(len(cs.Changes), "change")), false)
			if err != nil {
				return err
			}
			if !ok {
				return notConfirmed("kild environment discard " + quoteArg(p.Name+"/"+e.Name))
			}
			if err := s.c.do(cmd.Context(), http.MethodDelete, envPath(e.ID, "/changeset"), nil, nil, nil); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(map[string]int{"discarded": len(cs.Changes)})
			}
			stdout.step("discarded", gOK, plural(len(cs.Changes), "change"))
			return nil
		},
	})
	return []*cobra.Command{list, show, envCreateCmd(), rename, del, apply, changes, discard}
}

func notConfirmed(rerun string) error {
	if !interactive() {
		return &cliError{What: "Not confirmed", Why: "There is no terminal to ask in (or --json is on), so nothing was changed.", Fix: "Run it again with --yes:", Cmd: rerun + " --yes", Code: "confirmation_required"}
	}
	return huh.ErrUserAborted
}

func envCreateCmd() *cobra.Command {
	var from string
	var o editOpts
	c := &cobra.Command{
		Use: "create <name>", Aliases: []string{"new"}, Short: "Add an environment (empty, or a copy with --from)",
		Long: `Adds an empty environment to the project (the attached one, or --project). With
--from it copies that environment's services, settings, variables and wiring: sealed
values, custom domains, TCP proxies and data are not copied. The copy is applied and
deployed at once; --no-deploy applies without starting it, --stage only stages it.`,
		Example: "  kild environment create staging\n  kild project shop environment create qa --from production --no-deploy",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			if from != "" {
				_, src, err := s.env(from)
				if err != nil {
					return err
				}
				mode := "deploy"
				switch {
				case o.stage:
					mode = "staged"
				case o.noDeploy:
					mode = "apply"
				}
				var out struct {
					Environment apiEnv          `json:"environment"`
					Revision    int64           `json:"revision"`
					Deployments []apiDeployment `json:"deployments"`
					Notes       []apiNote       `json:"notes"`
				}
				if err := s.c.do(cmd.Context(), http.MethodPost, envPath(src.ID, "/duplicate"), nil, map[string]string{"name": args[0], "mode": mode}, &out); err != nil {
					return err
				}
				if flagJSON {
					return printJSON(out)
				}
				stdout.step("created", gOK, fmt.Sprintf("%s, a copy of %s", out.Environment.Name, src.Name))
				for _, d := range out.Deployments {
					stdout.step("deploy", stateGlyph(d.State), d.Title+stdout.dot()+d.State)
				}
				if mode == "staged" {
					stdout.note("", "Staged in your draft: kild environment apply "+quoteArg(out.Environment.Name))
				}
				printNotes(out.Notes)
				return nil
			}
			p, err := s.project("")
			if err != nil {
				return err
			}
			var e apiEnv
			if err := s.c.do(cmd.Context(), http.MethodPost, "/v1/projects/"+url.PathEscape(p.ID)+"/environments", nil, map[string]string{"name": args[0]}, &e); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(e)
			}
			stdout.step("created", gOK, p.Name+"/"+e.Name+stdout.paint(rDim, stdout.dot()+"empty"))
			return nil
		},
	}
	c.Flags().StringVar(&from, "from", "", "copy this environment (name, project/name or id)")
	_ = c.RegisterFlagCompletionFunc("from", completeEnvs)
	addEditFlags(c, &o)
	_ = c.Flags().MarkHidden("message")
	return verb(c)
}

func envList(cmd *cobra.Command, _ string) error {
	s, err := newScope(cmd)
	if err != nil {
		return err
	}
	envs := s.tree.Environments
	if flagStr(cmd, "project") != "" || s.link != nil {
		p, err := s.project("")
		if err != nil {
			return err
		}
		envs = s.tree.envsOf(p.ID)
	}
	type row struct {
		apiEnv
		Project   string `json:"project"`
		Resources int    `json:"resources"`
	}
	rows := make([]row, 0, len(envs))
	for _, e := range envs {
		rs, _ := s.tree.resourcesOf(cmd.Context(), s.c, e.ID)
		rows = append(rows, row{apiEnv: e, Project: s.tree.projectOf(e.ProjectID).Name, Resources: len(rs)})
	}
	if flagJSON {
		return printJSON(rows)
	}
	if len(rows) == 0 {
		stdout.step("", gInfo, "No environments. Create one: kild environment create <name> --project <project>")
		return nil
	}
	var cells [][]string
	for _, r := range rows {
		name := r.Project + "/" + r.Name
		if s.link != nil && s.link.EnvironmentID == r.ID {
			name += stdout.paint(rAccent, " ●")
		}
		prot := ""
		if r.Protected {
			prot = "protected"
		}
		cells = append(cells, []string{name, fmt.Sprint(r.Resources), prot, stdout.paint(rDim, r.ID)})
	}
	table(stdout, []string{"ENVIRONMENT", "RESOURCES", "", "ID"}, cells)
	return nil
}

func envShow(cmd *cobra.Command, ref string) error {
	s, err := newScope(cmd)
	if err != nil {
		return err
	}
	p, e, err := s.env(ref)
	if err != nil {
		return err
	}
	return s.printResources(p, e)
}

// applyEnvs shows the drafts of envs, asks once, then applies them in turn.
func applyEnvs(s *scope, envs []apiEnv, o editOpts, keepGoing bool) error {
	type todo struct {
		env apiEnv
		cs  apiChangeset
	}
	var work []todo
	destructive := false
	for _, e := range envs {
		cs, err := s.changeset(e)
		if err != nil {
			return err
		}
		if len(cs.Changes) > 0 {
			work = append(work, todo{e, cs})
			for _, ch := range cs.Changes {
				destructive = destructive || ch.Op == "delete"
			}
		}
	}
	if len(work) == 0 {
		if flagJSON {
			return printJSON([]any{})
		}
		stdout.step("", gInfo, "Nothing staged: there is nothing to apply.")
		return nil
	}
	n := 0
	for _, w := range work {
		n += len(w.cs.Changes)
		if !flagJSON {
			stderr.step("", gActive, stderr.paint(rBold, s.envLabel(w.env)))
			printChanges(stderr, w.cs.Changes)
		}
	}
	action := "Apply and deploy"
	if o.noDeploy {
		action = "Apply"
	}
	where := s.envLabel(work[0].env)
	if len(work) > 1 {
		where = plural(len(work), "environment")
	}
	ok, err := confirm("", fmt.Sprintf("%s %s in %s?", action, plural(n, "change"), where), !destructive)
	if err != nil {
		return err
	}
	if !ok {
		return notConfirmed("kild environment apply " + quoteArg(where))
	}
	type result struct {
		Environment string       `json:"environment"`
		Changes     int          `json:"changes"`
		Result      *applyResult `json:"result,omitempty"`
		Error       string       `json:"error,omitempty"`
	}
	var results []result
	var firstErr error
	for _, w := range work {
		r := result{Environment: s.envLabel(w.env), Changes: len(w.cs.Changes)}
		var del bool
		for _, ch := range w.cs.Changes {
			del = del || ch.Op == "delete"
		}
		res, err := s.apply(w.env, nil, del, o)
		if err != nil {
			r.Error = err.Error()
			results = append(results, r)
			if firstErr == nil {
				firstErr = err
			}
			if !keepGoing {
				break
			}
			continue
		}
		r.Result = res
		results = append(results, r)
	}
	if flagJSON {
		if err := printJSON(results); err != nil {
			return err
		}
		return firstErr
	}
	var cells [][]string
	for _, r := range results {
		state := stdout.glyph(gOK) + fmt.Sprintf(" revision %d", r.Result.revisionOr())
		if r.Error != "" {
			state = stdout.glyph(gFail) + " failed"
		} else if len(r.Result.Deployments) > 0 {
			state += stdout.dot() + plural(len(r.Result.Deployments), "deployment")
		}
		cells = append(cells, []string{r.Environment, fmt.Sprint(r.Changes), state})
	}
	if len(results) > 1 {
		table(stdout, []string{"ENVIRONMENT", "CHANGES", "RESULT"}, cells)
	} else if firstErr == nil {
		return printEdit("applied "+plural(results[0].Changes, "change")+" to "+results[0].Environment, results[0].Result, "", "kild logs -f")
	}
	if firstErr != nil && !keepGoing && len(results) < len(work) {
		return &cliError{What: "Stopped at " + results[len(results)-1].Environment, Why: firstErr.Error(),
			Fix: "Fix it and run it again (applied environments are done), or apply the rest anyway:", Cmd: "kild project apply --keep-going", Code: "apply_failed", err: firstErr}
	}
	return firstErr
}

func (r *applyResult) revisionOr() int64 {
	if r == nil {
		return 0
	}
	return r.Revision
}

// ---- the tree ----

func printTree(cmd *cobra.Command, projectRef, envName string) error {
	s, err := newScope(cmd)
	if err != nil {
		return err
	}
	projectID := ""
	if projectRef != "" {
		p, err := s.project(projectRef)
		if err != nil {
			return err
		}
		projectID = p.ID
	}
	return s.printTree(projectID, envName)
}

type treeEnvOut struct {
	apiEnv
	Resources []treeRes `json:"resources"`
}

type treeProjectOut struct {
	apiProject
	Environments []treeEnvOut `json:"environments"`
}

// printTree prints projects (one, or all) → environments → resources with their state.
func (s *scope) printTree(projectID, envName string) error {
	ctx := s.cmd.Context()
	var out []treeProjectOut
	for _, p := range s.tree.Projects {
		if projectID != "" && p.ID != projectID {
			continue
		}
		po := treeProjectOut{apiProject: p, Environments: []treeEnvOut{}}
		for _, e := range s.tree.envsOf(p.ID) {
			if envName != "" && !strings.EqualFold(e.Name, envName) {
				continue
			}
			rs, err := s.tree.resourcesOf(ctx, s.c, e.ID)
			if err != nil {
				return err
			}
			if rs == nil {
				rs = []treeRes{}
			}
			po.Environments = append(po.Environments, treeEnvOut{apiEnv: e, Resources: rs})
		}
		out = append(out, po)
	}
	if flagJSON {
		if out == nil {
			out = []treeProjectOut{}
		}
		return printJSON(out)
	}
	if len(out) == 0 {
		stdout.step("", gInfo, "Nothing to show on "+s.c.base.Host+". Create a project: kild project create <name>")
		return nil
	}
	t := stdout
	mid, last, bar, gap := "├─ ", "└─ ", "│  ", "   "
	if !t.uni {
		mid, last, bar = "|- ", "`- ", "|  "
	}
	for pi, p := range out {
		if pi > 0 {
			t.blank()
		}
		t.printf("%s%s\n", t.paint(rBold, p.Name), t.paint(rDim, "  "+p.ID))
		for ei, e := range p.Environments {
			br, cont := mid, bar
			if ei == len(p.Environments)-1 {
				br, cont = last, gap
			}
			extra := plural(len(e.Resources), "resource")
			if e.Protected {
				extra += t.dot() + "protected"
			}
			if s.link != nil && s.link.EnvironmentID == e.ID {
				extra += t.dot() + t.paint(rAccent, "attached here")
			}
			t.printf("%s%s%s\n", t.paint(rDim, br), e.Name, t.paint(rDim, "  "+extra))
			w := 0
			for _, r := range e.Resources {
				w = max(w, len(r.Name))
			}
			for ri, r := range e.Resources {
				rb := mid
				if ri == len(e.Resources)-1 {
					rb = last
				}
				state, g := shownState(r.State, r.Message)
				if state == "" {
					state = "not deployed"
				}
				t.printf("%s%s %s%s  %s\n", t.paint(rDim, cont+rb), t.glyph(g), r.Name, strings.Repeat(" ", w-len(r.Name)),
					t.paint(rDim, r.Kind+t.dot()+state))
			}
		}
	}
	return nil
}

// printResources is one environment's resources as a table.
func (s *scope) printResources(p apiProject, e apiEnv) error {
	rs, err := s.tree.resourcesOf(s.cmd.Context(), s.c, e.ID)
	if err != nil {
		return err
	}
	if flagJSON {
		if rs == nil {
			rs = []treeRes{}
		}
		return printJSON(rs)
	}
	stdout.printf("%s\n", stdout.paint(rBold, p.Name+" / "+e.Name))
	if len(rs) == 0 {
		stdout.step("", gInfo, "Nothing runs here yet. Add a service in the dashboard, or deploy this directory: kild up")
		return nil
	}
	var cells [][]string
	for _, r := range rs {
		state, g := shownState(r.State, r.Message)
		if state == "" {
			state = "not deployed"
		}
		name := r.Name
		if s.link != nil && s.link.ServiceID == r.ID {
			name += stdout.paint(rAccent, " ●")
		}
		cells = append(cells, []string{stdout.glyph(g) + " " + name, r.Kind, state, r.Hostname + ".internal", stdout.paint(rDim, r.ID)})
	}
	table(stdout, []string{"  NAME", "KIND", "STATE", "INTERNAL HOST", "ID"}, cells)
	return nil
}
