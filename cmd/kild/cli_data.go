package main

// Templates, imports and the database explorer from the terminal (data agent,
// P2): `kild templates`, `kild import compose|coolify|dokploy|spin|env`, `kild db`. Everything
// stages into your draft like the dashboard does; --apply deploys it.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"
)

type apiTemplate struct {
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Category    string   `json:"category"`
	QuickAdd    bool     `json:"quickAdd"`
	Source      string   `json:"source"`
	Tags        []string `json:"tags"`
	Inputs      []struct {
		Name    string   `json:"name"`
		Title   string   `json:"title"`
		Default string   `json:"default"`
		Options []string `json:"options"`
	} `json:"inputs"`
}

type apiStaged struct {
	Plan struct {
		Resources []struct {
			Key, Name, Kind, Image string
		} `json:"resources"`
		Notes []string `json:"notes"`
	} `json:"plan"`
	IDs       map[string]string              `json:"ids"`
	Connected []struct{ Name, Value string } `json:"connected"`
}

// dataLink is the linked environment (or an error that says how to link).
func dataLink(cmd *cobra.Command) (*apiClient, *link, error) {
	c, err := newClient(cmd, true)
	if err != nil {
		return nil, nil, err
	}
	l, err := findLink(".")
	if err != nil {
		return nil, nil, err
	}
	if l == nil || l.EnvironmentID == "" {
		return nil, nil, errNotLinked
	}
	return c, l, nil
}

// readArgFile reads a file argument ("-" is stdin).
func readArgFile(path string) (string, error) {
	var b []byte
	var err error
	if path == "-" {
		b, err = io.ReadAll(os.Stdin)
	} else {
		b, err = os.ReadFile(path)
	}
	if err != nil {
		return "", &cliError{What: "Can't read " + path, Why: err.Error(), Fix: "Check the path and that you can read it.", Code: "read_failed"}
	}
	return string(b), nil
}

// parseSets turns K=V flags into a map.
func parseSets(sets []string) (map[string]string, error) {
	out := map[string]string{}
	for _, s := range sets {
		k, v, ok := strings.Cut(s, "=")
		if !ok || k == "" {
			return nil, &cliError{What: "--set " + s + " is not NAME=value", Fix: "Write it as --set VERSION=16.", Code: "bad_flag"}
		}
		out[k] = v
	}
	return out, nil
}

// serviceID resolves a service name in the linked environment.
func serviceID(ctx context.Context, c *apiClient, l *link, name string) (string, error) {
	if name == "" || strings.HasPrefix(name, "res_") {
		return name, nil
	}
	v, err := envView(ctx, c, l.EnvironmentID)
	if err != nil {
		return "", err
	}
	r, err := match("service", name, v.Resources, func(r apiResource) string { return r.ID }, resName)
	if err != nil {
		return "", err
	}
	return r.ID, nil
}

func stageTemplate(cmd *cobra.Command, body map[string]any, connect string, apply bool) error {
	c, l, err := dataLink(cmd)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	if body["connectTo"], err = serviceID(ctx, c, l, connect); err != nil {
		return err
	}
	var st apiStaged
	if err := c.do(ctx, http.MethodPost, "/v1/environments/"+url.PathEscape(l.EnvironmentID)+"/templates/deploy", nil, body, &st); err != nil {
		return err
	}
	if !apply {
		if flagJSON {
			return printJSON(st)
		}
		printStaged(&st, l)
		fmt.Fprintln(os.Stderr, stderr.paint(rDim, "Staged in your draft. Deploy it from the dashboard, or run this again with --apply."))
		return nil
	}
	var applied struct {
		Revision    int64 `json:"revision"`
		Deployments []struct {
			ID         string `json:"id"`
			ResourceID string `json:"resourceId"`
		} `json:"deployments"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/environments/"+url.PathEscape(l.EnvironmentID)+"/changeset/apply", nil,
		map[string]any{"deploy": true, "message": "Add from template"}, &applied); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(map[string]any{"staged": st, "applied": applied})
	}
	printStaged(&st, l)
	fmt.Printf("Applied as revision %d: %s started.\n", applied.Revision, plural(len(applied.Deployments), "deployment"))
	return nil
}

func printStaged(st *apiStaged, l *link) {
	fmt.Printf("Added to %s / %s:\n", l.ProjectName, l.EnvironmentName)
	for _, r := range st.Plan.Resources {
		what := r.Kind
		if r.Image != "" {
			what += " · " + r.Image
		}
		fmt.Printf("  %s %s  %s\n", stdout.glyph(gOK), r.Name, stdout.paint(rDim, what))
	}
	for _, v := range st.Connected {
		fmt.Printf("  %s %s=%s\n", stdout.glyph(gOK), v.Name, v.Value)
	}
	for _, n := range st.Plan.Notes {
		fmt.Printf("  %s %s\n", stdout.paint(rDim, "·"), n)
	}
}

func init() {
	var category string
	tpl := &cobra.Command{
		Use:     "templates",
		Aliases: []string{"template", "tpl"},
		Short:   "List the template gallery",
		Long:    "Lists the bundled templates: databases (quick add), starters and tools. Format: docs/templates.md.",
		Example: "  kild templates\n  kild templates --category database\n  kild templates show postgres\n  kild templates deploy postgres --set VERSION=16 --connect api",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var ts []apiTemplate
			q := url.Values{}
			if category != "" {
				q.Set("category", category)
			}
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/templates", q, nil, &ts); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(ts)
			}
			for _, t := range ts {
				fmt.Printf("%-14s %-10s %s\n", t.ID, stdout.paint(rDim, t.Category), t.Description)
			}
			return nil
		},
	}
	tpl.Flags().StringVar(&category, "category", "", "only this category: database, starter or tool")

	tpl.AddCommand(cli(&cobra.Command{
		Use:   "show <id>",
		Short: "Print a template's source and inputs",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var t apiTemplate
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/templates/"+url.PathEscape(args[0]), nil, nil, &t); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(t)
			}
			for _, in := range t.Inputs {
				fmt.Fprintf(os.Stderr, "# input %s (%s) default %q %s\n", in.Name, in.Title, in.Default, strings.Join(in.Options, " | "))
			}
			fmt.Print(t.Source)
			return nil
		},
	}))

	var sets, skip []string
	var envFile, name, connect string
	var apply bool
	deploy := &cobra.Command{
		Use:   "deploy <id | file.yaml>",
		Short: "Add a template (bundled, or a template/Compose file) to the linked environment",
		Long: `Stages every service, volume and variable of the template in your draft, with
generated secrets. A path to a file deploys that file (a Kild template or any
Compose file). --connect gives that service the first service's connection
variables (DATABASE_URL…). --apply also applies and deploys the draft.`,
		Example: "  kild templates deploy postgres --connect api --apply\n  kild templates deploy ./docker-compose.yml --env-file .env --skip worker",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			values, err := parseSets(sets)
			if err != nil {
				return err
			}
			body := map[string]any{"values": values, "skip": skip, "name": name}
			if _, statErr := os.Stat(args[0]); statErr == nil || strings.ContainsAny(args[0], `/\`) || filepath.Ext(args[0]) != "" {
				src, err := readArgFile(args[0])
				if err != nil {
					return err
				}
				body["source"] = src
			} else {
				body["templateId"] = args[0]
			}
			if envFile != "" {
				files, err := envFiles(envFile, body["source"])
				if err != nil {
					return err
				}
				body["envFiles"] = files
			}
			return stageTemplate(cmd, body, connect, apply)
		},
	}
	deploy.Flags().StringArrayVar(&sets, "set", nil, "an input value NAME=value (repeat)")
	deploy.Flags().StringArrayVar(&skip, "skip", nil, "leave out this service (repeat)")
	deploy.Flags().StringVar(&envFile, "env-file", "", "a .env file for ${VAR} interpolation; env_file paths next to it are sent too")
	deploy.Flags().StringVar(&name, "name", "", "name of the first service")
	deploy.Flags().StringVar(&connect, "connect", "", "give this service the first service's connection variables")
	deploy.Flags().BoolVar(&apply, "apply", false, "apply and deploy the draft right away")
	tpl.AddCommand(cli(deploy))
	root.AddCommand(cli(clientFlags(tpl)))

	imp := &cobra.Command{Use: "import", Short: "Import a Compose file, a Coolify or Dokploy template, a Spin application, or a .env file"}
	var csets, cskip []string
	var cenv, cconnect, cformat, cdokploy string
	var capply bool
	importRun := func(format string) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, args []string) error {
			path := args[0]
			dir := filepath.Dir(path)
			if fi, err := os.Stat(path); err == nil && fi.IsDir() { // a Dokploy blueprint folder
				dir = path
				for _, n := range []string{"docker-compose.yml", "docker-compose.yaml", "compose.yml", "compose.yaml"} {
					if _, err := os.Stat(filepath.Join(dir, n)); err == nil {
						path = filepath.Join(dir, n)
						break
					}
				}
				if path == args[0] {
					return &cliError{What: dir + " has no docker-compose.yml", Why: "A folder is read as a Dokploy blueprint: docker-compose.yml plus template.toml.", Fix: "Point at the Compose file itself, or at a folder that holds docker-compose.yml.", Code: "not_found"}
				}
			}
			src, err := readArgFile(path)
			if err != nil {
				return err
			}
			values, err := parseSets(csets)
			if err != nil {
				return err
			}
			body := map[string]any{"source": src, "values": values, "skip": cskip, "format": firstNonEmpty(format, cformat)}
			toml := cdokploy
			if toml == "" && path != "-" && (format == "dokploy" || format == "" && cformat != "compose" && cformat != "coolify") {
				if _, err := os.Stat(filepath.Join(dir, "template.toml")); err == nil {
					toml = filepath.Join(dir, "template.toml") // a Dokploy blueprint keeps it next to the compose file
				}
			}
			if toml != "" {
				b, err := os.ReadFile(toml)
				if err != nil {
					return err
				}
				body["dokployConfig"] = string(b)
			} else if format == "dokploy" {
				return &cliError{What: "No template.toml for this Dokploy blueprint", Why: "Dokploy keeps the variables, env, domains and files in template.toml next to docker-compose.yml.", Fix: "Pass it with --dokploy-config path/to/template.toml, or put it next to the compose file.", Code: "not_found"}
			}
			envName := cenv
			if envName == "" && path != "-" {
				if _, err := os.Stat(filepath.Join(dir, ".env")); err == nil {
					envName = filepath.Join(dir, ".env") // Compose reads the .env next to the file
				}
			}
			if envName != "" || path != "-" {
				files, err := envFiles(firstNonEmpty(envName, filepath.Join(dir, ".env")), src)
				if err != nil {
					return err
				}
				body["envFiles"] = files
			}
			return stageTemplate(cmd, body, cconnect, capply)
		}
	}
	importFlags := func(c *cobra.Command) *cobra.Command {
		c.Flags().StringArrayVar(&csets, "set", nil, "a ${VAR} or input value NAME=value (repeat)")
		c.Flags().StringArrayVar(&cskip, "skip", nil, "leave out this service (repeat)")
		c.Flags().StringVar(&cenv, "env-file", "", "the .env for interpolation (default: the one next to the file)")
		c.Flags().StringVar(&cconnect, "connect", "", "give this service the first service's connection variables")
		c.Flags().BoolVar(&capply, "apply", false, "apply and deploy the draft right away")
		return c
	}
	compose := importFlags(&cobra.Command{
		Use:   "compose <docker-compose.yml | folder | ->",
		Short: "Import a Compose file into the linked environment",
		Long: `Same as kild templates deploy <file>: services, named volumes, variables (env_file
included), commands, limits and restart policies carry over; what doesn't is listed.
Coolify templates (SERVICE_* variables) and Dokploy blueprints (template.toml next to
the file, or --dokploy-config) are recognised and converted.`,
		Example: "  kild import compose docker-compose.yml --env-file .env\n  cat compose.yaml | kild import compose - --skip adminer\n  kild import compose ./blueprints/umami",
		Args:    cobra.ExactArgs(1),
		RunE:    importRun(""),
	})
	compose.Flags().StringVar(&cformat, "format", "auto", "auto, compose, coolify or dokploy")
	compose.Flags().StringVar(&cdokploy, "dokploy-config", "", "a Dokploy blueprint's template.toml")
	imp.AddCommand(cli(compose))
	imp.AddCommand(cli(importFlags(&cobra.Command{
		Use:     "coolify <template.yaml | ->",
		Short:   "Import a Coolify one-click service template",
		Long:    "Converts the template: its SERVICE_* passwords and users are generated now, SERVICE_URL/FQDN point at the service's public domain, inline file content becomes a file mount.",
		Example: "  kild import coolify umami.yaml --apply",
		Args:    cobra.ExactArgs(1),
		RunE:    importRun("coolify"),
	})))
	dokploy := importFlags(&cobra.Command{
		Use:     "dokploy <blueprint folder | docker-compose.yml>",
		Short:   "Import a Dokploy template (docker-compose.yml plus template.toml)",
		Long:    "Resolves template.toml's variables (passwords, base64, uuid, JWTs…) now, writes its env to .env, mounts its files, and lists the domains to add.",
		Example: "  kild import dokploy ./blueprints/umami\n  kild import dokploy docker-compose.yml --dokploy-config template.toml",
		Args:    cobra.ExactArgs(1),
		RunE:    importRun("dokploy"),
	})
	dokploy.Flags().StringVar(&cdokploy, "dokploy-config", "", "the blueprint's template.toml (default: next to the compose file)")
	imp.AddCommand(cli(dokploy))
	imp.AddCommand(cli(spinImportCmd())) // cli_import_spin.go

	var overwrite bool
	var seal []string
	envCmd := &cobra.Command{
		Use:     "env <file | -> [service]",
		Short:   "Import a .env file as a service's variables (or shared ones with --shared)",
		Long:    "Parses the file the way Compose does and stages the variables. Existing names are left alone unless --overwrite. --seal stores a name write-only.",
		Example: "  kild import env .env.production api --seal STRIPE_KEY\n  kild import env .env --shared",
		Args:    cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			content, err := readArgFile(args[0])
			if err != nil {
				return err
			}
			c, l, err := dataLink(cmd)
			if err != nil {
				return err
			}
			body := map[string]any{"content": content, "overwrite": overwrite, "sealed": seal}
			if shared, _ := cmd.Flags().GetBool("shared"); !shared {
				target := ""
				if len(args) > 1 {
					target = args[1]
				} else {
					target = l.ServiceID
				}
				if target == "" {
					return &cliError{What: "Which service?", Why: "No service is linked here and none was named.", Fix: "Name it, or import as shared variables:", Cmd: "kild import env .env api\nkild import env .env --shared", Code: "no_service"}
				}
				if body["resourceId"], err = serviceID(cmd.Context(), c, l, target); err != nil {
					return err
				}
			}
			var out struct {
				Added, Updated, Skipped []string
			}
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/environments/"+url.PathEscape(l.EnvironmentID)+"/variables/import", nil, body, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			fmt.Printf("Staged: %s added, %s updated.\n", plural(len(out.Added), "variable"), plural(len(out.Updated), "variable"))
			if len(out.Skipped) > 0 {
				sort.Strings(out.Skipped)
				fmt.Printf("Left alone (already set; --overwrite replaces them): %s\n", strings.Join(out.Skipped, ", "))
			}
			return nil
		},
	}
	envCmd.Flags().BoolVar(&overwrite, "overwrite", false, "replace variables that already exist")
	envCmd.Flags().StringArrayVar(&seal, "seal", nil, "store this name sealed (repeat)")
	envCmd.Flags().Bool("shared", false, "import as the environment's shared variables")
	imp.AddCommand(cli(envCmd))
	root.AddCommand(clientFlags(imp))

	db := &cobra.Command{Use: "db", Short: "Browse and query a database through the server"}
	db.AddCommand(cli(&cobra.Command{
		Use:               "tables [database]",
		Short:             "List tables, collections or keyspaces",
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := resolveService(cmd, firstArg(args))
			if err != nil {
				return err
			}
			var objs []struct {
				Schema, Name, Kind string
				Rows               int64
			}
			if err := s.c.do(cmd.Context(), http.MethodGet, "/v1/resources/"+url.PathEscape(s.id)+"/database/objects", nil, nil, &objs); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(objs)
			}
			for _, o := range objs {
				name := o.Name
				if o.Schema != "" {
					name = o.Schema + "." + o.Name
				}
				fmt.Printf("%-40s %-10s %d\n", name, stdout.paint(rDim, o.Kind), o.Rows)
			}
			return nil
		},
	}))
	var write bool
	var confirm string
	query := &cobra.Command{
		Use:   "query [database] <statement>",
		Short: "Run one statement (read-only unless --write)",
		Long: `Runs one SQL statement, Redis command line or Mongo command document (JSON)
on the database's running deployment. Read-only by default: the database refuses
writes. --write runs it able to write; a dangerous statement (DROP, TRUNCATE,
DELETE without WHERE…) also needs --confirm with the database's name.`,
		Example: "  kild db query postgres 'select count(*) from users'\n  kild db query postgres 'delete from sessions' --write --confirm postgres",
		Args:    cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			arg, stmt := "", args[0]
			if len(args) == 2 {
				arg, stmt = args[0], args[1]
			}
			s, err := resolveService(cmd, arg)
			if err != nil {
				return err
			}
			if write && confirm == "" {
				confirm = "yes"
			}
			var out struct {
				Result struct {
					Columns   []struct{ Name string } `json:"columns"`
					Rows      [][]any                 `json:"rows"`
					Command   string                  `json:"command"`
					Affected  int64                   `json:"affected"`
					Truncated bool                    `json:"truncated"`
					ElapsedMs int64                   `json:"elapsedMs"`
				} `json:"result"`
			}
			if err := s.c.do(cmd.Context(), http.MethodPost, "/v1/resources/"+url.PathEscape(s.id)+"/database/query", nil,
				map[string]any{"query": stmt, "write": write, "confirm": confirm}, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out.Result)
			}
			r := out.Result
			if len(r.Columns) > 0 {
				names := make([]string, len(r.Columns))
				for i, c := range r.Columns {
					names[i] = c.Name
				}
				fmt.Println(strings.Join(names, "\t"))
				for _, row := range r.Rows {
					cells := make([]string, len(row))
					for i, v := range row {
						cells[i] = fmt.Sprint(v)
						if v == nil {
							cells[i] = "NULL"
						}
					}
					fmt.Println(strings.Join(cells, "\t"))
				}
			}
			msg := fmt.Sprintf("%s · %d ms", firstNonEmpty(r.Command, plural(len(r.Rows), "row")), r.ElapsedMs)
			if r.Truncated {
				msg += " · cut at db.explorer.max_rows"
			}
			fmt.Fprintln(os.Stderr, stderr.paint(rDim, msg))
			return nil
		},
	}
	query.Flags().BoolVar(&write, "write", false, "allow the statement to write")
	query.Flags().StringVar(&confirm, "confirm", "", "the database's name, for a dangerous statement")
	db.AddCommand(cli(query))
	db.AddCommand(dbUpgradeCmd())
	db.AddCommand(dbHACmd())
	root.AddCommand(clientFlags(db))
}

// envFiles reads the .env at path plus every env_file the Compose source names
// (relative to the .env's folder), keyed as the server expects.
func envFiles(path string, source any) (map[string]string, error) {
	out := map[string]string{}
	if b, err := os.ReadFile(path); err == nil {
		out[".env"] = string(b)
	} else if !os.IsNotExist(err) {
		return nil, &cliError{What: "Can't read " + path, Why: err.Error(), Code: "read_failed"}
	}
	src, _ := source.(string)
	dir := filepath.Dir(path)
	for _, line := range strings.Split(src, "\n") {
		t := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "- "))
		t = strings.TrimSpace(strings.TrimPrefix(t, "env_file:"))
		t = strings.Trim(t, `"'[] `)
		if !strings.HasPrefix(t, ".env") && !strings.HasSuffix(t, ".env") || strings.ContainsAny(t, " :") {
			continue
		}
		if b, err := os.ReadFile(filepath.Join(dir, t)); err == nil {
			out[t] = string(b)
		}
	}
	return out, nil
}
