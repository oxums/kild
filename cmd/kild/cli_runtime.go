package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/spf13/cobra"
)

// Runtime commands: cron runs, sleep/wake and file mounts (P2).

type apiCronRun struct {
	ID         string `json:"id"`
	Trigger    string `json:"trigger"`
	StartedAt  string `json:"startedAt"`
	Status     string `json:"status"`
	ExitCode   *int   `json:"exitCode,omitempty"`
	DurationMs int64  `json:"durationMs"`
	Message    string `json:"message"`
}

type apiCron struct {
	Schedule string       `json:"schedule"`
	Overlap  string       `json:"overlap"`
	NextRuns []string     `json:"nextRuns"`
	Runs     []apiCronRun `json:"runs"`
}

type apiFile struct {
	Path      string `json:"path"`
	Source    string `json:"source"`
	Variable  string `json:"variable,omitempty"`
	Shared    string `json:"shared,omitempty"`
	Sealed    bool   `json:"sealed"`
	SizeBytes int64  `json:"sizeBytes"`
	ID        string `json:"id"`
}

func printJSONValue(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func resPath(s *service, rest string) string { return "/v1/resources/" + url.PathEscape(s.id) + rest }

func init() {
	cron := &cobra.Command{
		Use:   "cron [service]",
		Short: "Show a cron service's schedule, next runs and recent runs",
		Example: `  kild cron
  kild cron run backup
  kild cron stop run_…`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := resolveService(cmd, first(args))
			if err != nil {
				return err
			}
			var v apiCron
			if err := s.c.do(cmd.Context(), http.MethodGet, resPath(s, "/cron"), nil, nil, &v); err != nil {
				return err
			}
			if flagJSON {
				return printJSONValue(v)
			}
			next := "never"
			if len(v.NextRuns) > 0 {
				if t, err := time.Parse(time.RFC3339, v.NextRuns[0]); err == nil {
					next = t.Local().Format("Mon 15:04") + " (in " + time.Until(t).Round(time.Second).String() + ")"
				}
			}
			stdout.step("cron", gInfo, fmt.Sprintf("%s runs %q, overlap %s, next %s", s.name, v.Schedule, v.Overlap, next))
			if len(v.Runs) == 0 {
				stdout.step("cron", gNone, "No runs yet. Start one with: kild cron run "+s.name)
			}
			for _, r := range v.Runs {
				g := map[string]glyph{"succeeded": gOK, "running": gActive, "skipped": gNone, "missed": gWarn}[r.Status]
				if g == 0 && r.Status != "succeeded" {
					g = gFail
				}
				t, _ := time.Parse(time.RFC3339Nano, r.StartedAt)
				stdout.step("cron", g, fmt.Sprintf("%s  %-9s %-9s %6s  %s", t.Local().Format("Jan 02 15:04:05"), r.Status, r.Trigger,
					(time.Duration(r.DurationMs)*time.Millisecond).Round(100*time.Millisecond), truncate(r.Message, 80)))
			}
			return nil
		},
	}
	run := &cobra.Command{
		Use: "run [service]", Short: "Run a cron service now, outside its schedule",
		Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := resolveService(cmd, first(args))
			if err != nil {
				return err
			}
			var r apiCronRun
			if err := s.c.do(cmd.Context(), http.MethodPost, resPath(s, "/cron/run"), nil, nil, &r); err != nil {
				return err
			}
			if flagJSON {
				return printJSONValue(r)
			}
			stdout.step("cron", gActive, "Started run "+r.ID+" of "+s.name+". Follow it with: kild logs -f "+s.name)
			return nil
		},
	}
	stop := &cobra.Command{
		Use: "stop <run> [service]", Short: "Stop a running cron run",
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := resolveService(cmd, first(args[1:]))
			if err != nil {
				return err
			}
			if err := s.c.do(cmd.Context(), http.MethodPost, resPath(s, "/cron/runs/"+url.PathEscape(args[0])+"/stop"), nil, nil, nil); err != nil {
				return err
			}
			stdout.step("cron", gDone, "Stopped run "+args[0]+".")
			return nil
		},
	}
	cron.AddCommand(cli(clientFlags(run)), cli(clientFlags(stop)))
	root.AddCommand(cli(clientFlags(cron)))

	for _, verb := range []struct{ use, short, done string }{
		{"sleep", "Put a running service to sleep now; the next request wakes it", "is asleep. The next request or TCP connection wakes it."},
		{"wake", "Wake a sleeping service and wait until it serves", "is awake and serving."},
		{"pause", "Pause a running service or function until you resume it (nothing wakes it on a request)", "is paused. Its domains show the Paused page; new deploys stay paused. Resume: kild resume"},
		{"resume", "Resume a paused service or function and wait until it serves", "is running again."},
	} {
		root.AddCommand(cli(clientFlags(&cobra.Command{
			Use: verb.use + " [service]", Short: verb.short,
			Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
			RunE: func(cmd *cobra.Command, args []string) error {
				s, err := resolveService(cmd, first(args))
				if err != nil {
					return err
				}
				if verb.use == "pause" {
					if ok, err := mustConfirm("pause", "Pause "+s.name+"? It stops serving until you resume it.", "kild pause "+s.name); err != nil || !ok {
						return err
					}
				}
				var d json.RawMessage
				if err := s.c.do(cmd.Context(), http.MethodPost, resPath(s, "/"+verb.use), nil, nil, &d); err != nil {
					return err
				}
				if flagJSON {
					_, err := os.Stdout.Write(append(d, '\n'))
					return err
				}
				stdout.step(verb.use, gOK, s.name+" "+verb.done)
				return nil
			},
		})))
	}

	files := &cobra.Command{
		Use:   "files [service]",
		Short: "List the files mounted into a service",
		Long:  "Lists file mounts (Settings → Files on the canvas). Change them on the canvas or through the staged-changes API (op update with files).",
		Example: `  kild files
  kild files cat /etc/nginx/nginx.conf
  kild files cat /app/config.yml --rendered`,
		Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := resolveService(cmd, first(args))
			if err != nil {
				return err
			}
			fs, err := serviceFiles(cmd, s)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSONValue(fs)
			}
			if len(fs) == 0 {
				stdout.step("files", gNone, "No files are mounted into "+s.name+".")
			}
			for _, f := range fs {
				from := f.Source
				switch {
				case f.Variable != "":
					from = "variable " + f.Variable
				case f.Shared != "":
					from = "shared " + f.Shared
				}
				if f.Sealed {
					from += ", secret"
				}
				stdout.step("files", gInfo, fmt.Sprintf("%-40s %8d B  %s", f.Path, f.SizeBytes, from))
			}
			return nil
		},
	}
	var rendered bool
	cat := &cobra.Command{
		Use: "cat <path> [service]", Short: "Print a mounted file's content",
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := resolveService(cmd, first(args[1:]))
			if err != nil {
				return err
			}
			fs, err := serviceFiles(cmd, s)
			if err != nil {
				return err
			}
			for _, f := range fs {
				if f.Path != args[0] {
					continue
				}
				q := url.Values{}
				if rendered {
					q.Set("rendered", "true")
				}
				res, err := s.c.stream(cmd.Context(), resPath(s, "/files/"+url.PathEscape(f.ID)+"/content"), q, "*/*")
				if err != nil {
					return err
				}
				defer func() { _ = res.Body.Close() }()
				_, err = io.Copy(os.Stdout, res.Body)
				return err
			}
			return &cliError{What: "No file is mounted at " + args[0], Why: s.name + " has no file mount with that path.", Fix: "List its files:", Cmd: "kild files " + s.name, Code: "not_found"}
		},
	}
	cat.Flags().BoolVar(&rendered, "rendered", false, "resolve ${{ }} references as the container would see them (secrets masked)")
	files.AddCommand(cli(clientFlags(cat)))
	root.AddCommand(cli(clientFlags(files)))
}

func first(a []string) string {
	if len(a) > 0 {
		return a[0]
	}
	return ""
}

func serviceFiles(cmd *cobra.Command, s *service) ([]apiFile, error) {
	var fs []apiFile
	err := s.c.do(cmd.Context(), http.MethodGet, resPath(s, "/files"), nil, nil, &fs)
	return fs, err
}
