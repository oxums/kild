package main

// kild templates export: an environment as a template file (D289), the CLI
// side of the dashboard's Save as template. It prints the file (or writes it
// with -o), lists what was flagged and left out on stderr, and can save it as
// a workspace template.

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/spf13/cobra"
)

type apiExported struct {
	Source   string            `json:"source"`
	Keys     map[string]string `json:"keys"`
	Warnings []apiExportNote   `json:"warnings"`
	Omitted  []apiExportNote   `json:"omitted"`
	Secrets  []struct {
		Key, Resource, Name, Why, Choice, Input string
		Choices                                 []string
	} `json:"secrets"`
}

type apiExportNote struct {
	Kind, Resource, Key, Detail string
}

func init() {
	var envName, out, pin, title, id, desc, category string
	var services, secrets []string
	var save bool
	cmd := cli(&cobra.Command{
		Use:   "export",
		Short: "Write an environment as a template file (Save as template)",
		Long: `Exports the linked environment's services and databases (or those named with
--service) as a template: Compose with x-kild. Volumes and buckets come without
data, references between services stay references, custom domains and this
environment's ids are left out. Sealed values become inputs; generated
passwords are generated again on deploy. Every secret is listed with its key:
choose generate, input or keep with --secret KEY=CHOICE (keep writes a plain
value into the file; sealed values are never written). --save keeps the file
as a template of the project's workspace, shown in the hub.`,
		Example: "  kild templates export > stack.yaml\n  kild templates export --service api --service Postgres -o api.yaml\n  kild templates export --pin digest --title \"Shop\" --save",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, e, _, err := linkedEnv(cmd, envName)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			v, err := envView(ctx, c, e.ID)
			if err != nil {
				return err
			}
			var ids []string
			if len(services) == 0 {
				for _, r := range v.Resources {
					if r.Kind == "service" || r.Kind == "database" || r.Kind == "bucket" {
						ids = append(ids, r.ID)
					}
				}
			}
			for _, name := range services {
				r, err := match("resource", name, v.Resources, func(r apiResource) string { return r.ID }, func(r apiResource) string { return r.Name })
				if err != nil {
					return err
				}
				ids = append(ids, r.ID)
			}
			choices := map[string]string{}
			for _, s := range secrets {
				k, ch, ok := strings.Cut(s, "=")
				if !ok || ch != "generate" && ch != "input" && ch != "keep" {
					return &cliError{What: "--secret " + s + " isn't KEY=CHOICE", Why: "Each secret takes generate, input or keep, by the key the export lists.", Fix: "Run the export once to see the keys, then for example:", Cmd: "kild templates export --secret res_123/API_KEY=input", Code: "bad_flag"}
				}
				choices[k] = ch
			}
			body := map[string]any{"services": ids, "secrets": choices, "pin": pin, "title": title, "id": id, "description": desc, "category": category}
			var x apiExported
			if err := c.do(ctx, http.MethodPost, "/v1/environments/"+url.PathEscape(e.ID)+"/template/export", nil, body, &x); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(x)
			}
			if out != "" {
				if err := os.WriteFile(out, []byte(x.Source), 0o644); err != nil {
					return &cliError{What: "Can't write " + out, Why: err.Error(), Fix: "Check the folder exists and you may write there, or print to stdout without -o.", Code: "write_failed"}
				}
				fmt.Fprintln(os.Stderr, stderr.paint(rDim, "Wrote "+out+"."))
			} else {
				fmt.Print(x.Source)
			}
			for _, s := range x.Secrets {
				fmt.Fprintf(os.Stderr, "%s %s %s: %s (%s; --secret %s=%s)\n", stderr.paint(rDim, "secret"), s.Resource, s.Name, s.Choice, s.Why, s.Key, strings.Join(s.Choices, "|"))
			}
			for _, n := range x.Warnings {
				fmt.Fprintf(os.Stderr, "%s %s\n", stderr.paint(rDim, "warning"), n.Detail)
			}
			for _, n := range x.Omitted {
				fmt.Fprintf(os.Stderr, "%s %s\n", stderr.paint(rDim, "not included"), n.Detail)
			}
			if !save {
				return nil
			}
			var proj struct {
				WorkspaceID string `json:"workspaceId"`
			}
			if err := c.do(ctx, http.MethodGet, "/v1/projects/"+url.PathEscape(e.ProjectID), nil, nil, &proj); err != nil {
				return err
			}
			var saved struct {
				ID, Title, WorkspaceName string
			}
			if err := c.do(ctx, http.MethodPost, "/v1/workspaces/"+url.PathEscape(proj.WorkspaceID)+"/templates", nil, map[string]any{"source": x.Source, "title": title}, &saved); err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "Saved as %s in %s: it is in the hub (/templates/%s).\n", saved.Title, saved.WorkspaceName, saved.ID)
			return nil
		},
	})
	cmd.Flags().StringVar(&envName, "env", "", "the environment (name or id); default the linked one")
	cmd.Flags().StringArrayVar(&services, "service", nil, "a resource to export, by name (repeat); default every service, database and bucket")
	cmd.Flags().StringArrayVar(&secrets, "secret", nil, "KEY=generate|input|keep for a secret the export lists (repeat)")
	cmd.Flags().StringVar(&pin, "pin", "", "images by tag or digest; default templates.export.pin")
	cmd.Flags().StringVar(&title, "title", "", "the template's title; default the first service's name")
	cmd.Flags().StringVar(&id, "id", "", "the template's id; default a slug of the title")
	cmd.Flags().StringVar(&desc, "description", "", "one line about it")
	cmd.Flags().StringVar(&category, "category", "", "database, starter, tool…; default starter")
	cmd.Flags().StringVarP(&out, "output", "o", "", "write the file here instead of printing it")
	cmd.Flags().BoolVar(&save, "save", false, "also save it as a template of the project's workspace")
	for _, c := range root.Commands() {
		if c.Name() == "templates" {
			c.AddCommand(cmd)
			return
		}
	}
	panic("kild templates export: the templates command is declared in cli_data.go, which must come first")
}
