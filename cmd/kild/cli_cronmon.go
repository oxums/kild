package main

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/monitors"
)

// Cron monitoring commands (P2b): a cron monitor's runs and its ping URL.
func addCronMonitorCLI(mons *cobra.Command, resolve func(*cobra.Command, string) (*apiClient, string, *monitors.Monitor, error),
	path func(string, *monitors.Monitor, string) string) {
	cronOnly := func(m *monitors.Monitor) error {
		if m.Kind != "cron" {
			return &cliError{What: m.Name + " is a " + m.Kind + " monitor", Why: "Only cron monitors watch runs.", Fix: "List the cron monitors with:", Cmd: "kild monitors", Code: "usage"}
		}
		return nil
	}
	mons.AddCommand(&cobra.Command{Use: "runs <monitor>", Short: "A cron monitor's job status and recent runs", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, pid, m, err := resolve(cmd, args[0])
			if err != nil {
				return err
			}
			if err := cronOnly(m); err != nil {
				return err
			}
			var v api.CronMonitorView
			if err := c.do(cmd.Context(), http.MethodGet, path(pid, m, "/cron"), nil, nil, &v); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(v)
			}
			if v.Error != "" {
				stdout.step(m.Name, gWarn, v.Error)
				return nil
			}
			g, ok := map[string]glyph{"down": gFail, "late": gWarn, "running": gInfo, "new": gNone}[v.Status.State]
			if !ok {
				g = gOK
			}
			stdout.step(m.Name, g, v.Status.State+stdout.paint(rDim, stdout.dot()+v.Status.Message))
			for _, r := range v.Runs {
				when := r.StartedAt
				if when == nil {
					when = r.ScheduledAt
				}
				at := ""
				if when != nil {
					at = when.Local().Format("Jan 2 15:04:05")
				}
				facts := []string{r.Status}
				if r.DurationMs > 0 {
					facts = append(facts, (time.Duration(r.DurationMs) * time.Millisecond).Round(100*time.Millisecond).String())
				}
				if len(r.Problems) > 0 {
					facts = append(facts, strings.Join(r.Problems, ", "))
				}
				rg := gOK
				if len(r.Problems) > 0 {
					rg = gWarn
				}
				stdout.step(at, rg, strings.Join(facts, stdout.dot())+stdout.paint(rDim, " "+r.Message))
			}
			return nil
		}})
	var rotate bool
	pingURL := &cobra.Command{Use: "ping-url <monitor>", Short: "A heartbeat monitor's ping URL (--rotate for a new one)", Args: cobra.ExactArgs(1),
		Example: `  kild monitors ping-url "Nightly export"
  curl -fsS -m 10 --retry 5 "$(kild monitors ping-url "Nightly export")/start"`,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, pid, m, err := resolve(cmd, args[0])
			if err != nil {
				return err
			}
			if err := cronOnly(m); err != nil {
				return err
			}
			var v api.CronMonitorView
			method, rest := http.MethodGet, "/cron"
			if rotate {
				ok, err := mustConfirm("Rotate", "The old ping URL of "+m.Name+" stops working at once; every job calling it must be updated.", "kild monitors ping-url \""+m.Name+"\" --rotate")
				if err != nil || !ok {
					return err
				}
				method, rest = http.MethodPost, "/cron/rotate"
			}
			if err := c.do(cmd.Context(), method, path(pid, m, rest), nil, nil, &v); err != nil {
				return err
			}
			if v.PingURL == "" {
				return &cliError{What: m.Name + " has no ping URL", Why: "It watches a Kild cron service, which Kild sees run by itself.", Fix: "See its runs with:", Cmd: fmt.Sprintf("kild monitors runs %q", m.Name), Code: "usage"}
			}
			u := strings.TrimSuffix(c.base.String(), "/") + v.PingURL
			if flagJSON {
				return printJSON(map[string]string{"pingUrl": u})
			}
			fmt.Println(u)
			return nil
		}}
	pingURL.Flags().BoolVar(&rotate, "rotate", false, "replace the ping URL (the old one stops working)")
	mons.AddCommand(pingURL)
}
