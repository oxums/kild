package main

// `kild import spin` (D367): a Spin application from its repository or its
// spin.toml, over POST /v1/imports/spin.

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/imports"
)

type apiSpinImport struct {
	App      string `json:"app"`
	PlanHash string `json:"planHash"`
	Rows     []struct {
		Key    string   `json:"key"`
		Group  string   `json:"group"`
		Kind   string   `json:"kind"`
		Title  string   `json:"title"`
		Detail string   `json:"detail"`
		Action string   `json:"action"`
		Reason string   `json:"reason"`
		Fix    string   `json:"fix"`
		Notes  []string `json:"notes"`
		Check  *struct {
			State string `json:"state"`
			Text  string `json:"text"`
		} `json:"check"`
		Value *struct {
			Required bool `json:"required"`
			Filled   bool `json:"filled"`
		} `json:"value"`
	} `json:"rows"`
	Notes   []string             `json:"notes"`
	Applied bool                 `json:"applied"`
	Report  imports.ImportReport `json:"report"`
}

func spinImportCmd() *cobra.Command {
	var sets, skip []string
	var branch, path, failures string
	var dry, apply bool
	c := &cobra.Command{
		Use:   "spin <repository | spin.toml | folder | ->",
		Short: "Import a Spin application as WebAssembly functions",
		Long: `Reads a spin.toml and lists what each part becomes, what needs a value and what has
no counterpart in Kild, then stages it in your draft. Import a repository
(github.com/owner/name) when the components are files in it; a spin.toml alone is
enough when they come from a registry or an address. Importing again updates what the
last import made. Secrets start empty: fill them in on the dashboard, so they do not
end up in your shell's history.`,
		Example: "  kild import spin github.com/acme/shop --dry-run\n  kild import spin github.com/acme/mono --path apps/shop --set region=eu\n  kild import spin ./spin.toml --skip component/admin --apply\n  kild import spin github.com/acme/shop --failures .",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			values, err := parseSets(sets)
			if err != nil {
				return err
			}
			if !cmd.Flags().Changed("timeout") && os.Getenv("KILD_TIMEOUT") == "" { // the server reads a repository and every component
				_ = cmd.Flags().Set("timeout", "3m")
			}
			cl, l, err := dataLink(cmd)
			if err != nil {
				return err
			}
			body := map[string]any{"environmentId": l.EnvironmentID, "values": values}
			if cmd.Flags().Changed("skip") {
				body["skip"] = skip
			}
			if fi, serr := os.Stat(args[0]); serr == nil || args[0] == "-" {
				file := args[0]
				if serr == nil && fi.IsDir() {
					file = filepath.Join(file, "spin.toml")
				}
				if body["manifest"], err = readArgFile(file); err != nil {
					return err
				}
			} else if strings.HasSuffix(args[0], ".toml") {
				_, err := readArgFile(args[0]) // says that it is not there
				return err
			} else {
				body["repository"] = map[string]any{"url": args[0], "branch": branch, "path": path}
			}
			var out apiSpinImport
			if err := cl.do(cmd.Context(), http.MethodPost, "/v1/imports/spin", nil, body, &out); err != nil {
				return err
			}
			if !flagJSON {
				printSpinImport(&out)
			}
			if failures != "" {
				if err := saveFailures(failures, out.Report); err != nil {
					return err
				}
			}
			if !dry {
				var missing []string
				for _, r := range out.Rows {
					if r.Value != nil && r.Value.Required && !r.Value.Filled {
						missing = append(missing, r.Title)
					}
				}
				if len(missing) > 0 {
					return &cliError{What: "Values are missing: " + strings.Join(missing, ", "), Why: "The application requires them and spin.toml has none. Nothing was staged.", Fix: "Run it again with a --set for each, beside those you gave now:", Cmd: spinCommand(args[0], branch, path, skip, missing), Code: "import_value_missing"}
				}
				body["apply"], body["planHash"] = true, out.PlanHash
				if err := cl.do(cmd.Context(), http.MethodPost, "/v1/imports/spin", nil, body, &out); err != nil {
					if failures != "" { // the refusal belongs in the file too
						out.Report.Failed = append(out.Report.Failed, imports.Unmapped{Item: "Staging", Why: "Kild refused it, so nothing was staged. " + err.Error()})
						if serr := saveFailures(failures, out.Report); serr != nil {
							return errors.Join(err, serr)
						}
					}
					return err
				}
			}
			if !dry && apply {
				if err := cl.do(cmd.Context(), http.MethodPost, "/v1/environments/"+url.PathEscape(l.EnvironmentID)+"/changeset/apply", nil,
					map[string]any{"deploy": true, "message": "Import " + out.App + " from Spin"}, nil); err != nil {
					return err
				}
			}
			switch {
			case flagJSON:
				return printJSON(out)
			case dry:
				fmt.Println("Nothing was changed. Run it without --dry-run to stage it in your draft.")
			case apply:
				fmt.Println("Applied: the deployments have started.")
			default:
				fmt.Println("Staged in your draft. Review and deploy it from the dashboard, or run this again with --apply.")
			}
			return nil
		},
	}
	c.Flags().StringVar(&branch, "branch", "", "the repository's branch (default: its default branch)")
	c.Flags().StringVar(&path, "path", "", "the spin.toml or its folder in the repository (default: the root)")
	c.Flags().StringArrayVar(&sets, "set", nil, "a variable of the application NAME=value (repeat)")
	c.Flags().StringArrayVar(&skip, "skip", nil, "leave out this row, e.g. component/admin or database/postgres (repeat; default: as at the last import)")
	c.Flags().StringVar(&failures, "failures", "", "save what could not be imported as a text file, to do by hand later: a file, or a folder for the default name")
	c.Flags().BoolVar(&dry, "dry-run", false, "only show what would happen")
	c.Flags().BoolVar(&apply, "apply", false, "apply and deploy the draft right away")
	return c
}

// saveFailures writes the to-do list of an import to a file, or into a folder under its own name.
func saveFailures(to string, r imports.ImportReport) error {
	if len(r.Failed) == 0 {
		fmt.Fprintln(os.Stderr, "Nothing failed, so no file was written.")
		return nil
	}
	name, text := r.Text(time.Now())
	if fi, err := os.Stat(to); err == nil && fi.IsDir() {
		to = filepath.Join(to, name)
	}
	if err := os.WriteFile(to, []byte(text), 0o644); err != nil {
		return &cliError{What: "The list of failures was not saved.", Why: err.Error(), Fix: "Give --failures a file in a folder that exists and that you may write to.", Code: "import_failures_file"}
	}
	fmt.Fprintf(os.Stderr, "What could not be imported is in %s (%d to do).\n", to, len(r.Failed))
	return nil
}

// spinCommand is the import again, with a place for each missing value.
func spinCommand(from, branch, path string, skip, missing []string) string {
	b := []string{"kild import spin", quoteArg(from)}
	add := func(flag string, vs ...string) {
		for _, v := range vs {
			if v != "" {
				b = append(b, flag, quoteArg(v))
			}
		}
	}
	add("--branch", branch)
	add("--path", path)
	add("--skip", skip...)
	for _, m := range missing {
		add("--set", m+"=value")
	}
	return strings.Join(b, " ")
}

func printSpinImport(out *apiSpinImport) {
	dim := func(s string) string { return stdout.paint(rDim, s) }
	for _, g := range []struct {
		id, title string
		mark      string
	}{{"becomes", "Becomes", stdout.glyph(gOK)}, {"needs", "Needs a value", stdout.glyph(gWarn)}, {"lost", "Has no counterpart", stdout.glyph(gWarn)}} {
		first := true
		for _, r := range out.Rows {
			if r.Group != g.id {
				continue
			}
			if first {
				fmt.Println(g.title)
				first = false
			}
			action := r.Action
			if action == "none" {
				action = ""
			}
			fmt.Printf("  %s %s  %s\n", g.mark, r.Title, dim(strings.TrimSpace(r.Kind+" "+action+"  "+r.Key)))
			lines := []string{r.Detail, r.Reason, r.Fix}
			if r.Check != nil && r.Reason == "" {
				lines = append(lines, r.Check.Text)
			}
			for _, s := range append(lines, r.Notes...) {
				if s != "" {
					fmt.Printf("      %s\n", dim(s))
				}
			}
		}
	}
	for _, n := range out.Notes {
		fmt.Printf("  %s %s\n", dim("·"), n)
	}
}
