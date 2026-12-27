package main

// kild fixes (D399): the checks behind the Run button of "How to fix", from a
// terminal. The kild agent of the machine that is named runs them, not this
// command. Maps onto /v1/fixes/checks.

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/fixes"
)

func init() { root.AddCommand(fixesCommand()) }

func fixesCommand() *cobra.Command {
	var deployment, node string
	where := func(c *cobra.Command) *cobra.Command {
		c.Flags().StringVar(&deployment, "deployment", "", "the machine this deployment failed on (dep_…)")
		c.Flags().StringVar(&node, "node", "", "this machine, by name or id (default: the server's own)")
		c.MarkFlagsMutuallyExclusive("deployment", "node")
		return verb(c)
	}
	group := &cobra.Command{
		Use: "fixes", Short: "Look at a machine with the checks of \"How to fix\"",
		Long: `Kild explains known failures under "How to fix". Those of its commands that only look at a machine
(its processor, disks, memory, ports, the kernel's log) are checks: admins can run them from here, on
the server or on any node, without signing in there. Each reads, is quick and changes nothing.`,
	}
	group.AddCommand(where(&cobra.Command{
		Use: "checks", Aliases: []string{"list", "ls"}, Short: "The checks, and the exact commands each one starts", Args: cobra.NoArgs,
		Example: "  kild fixes checks\n  kild fixes checks --node berlin-1",
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			q := url.Values{}
			if deployment != "" {
				q.Set("deployment", deployment)
			}
			if node != "" {
				q.Set("node", node)
			}
			var out struct {
				Machine struct {
					Node   string `json:"node,omitempty"`
					Name   string `json:"name,omitempty"`
					CanRun bool   `json:"canRun"`
					Code   string `json:"code,omitempty"`
					Why    string `json:"why,omitempty"`
				} `json:"machine"`
				Checks []struct {
					ID       string   `json:"id"`
					Title    string   `json:"title"`
					Root     bool     `json:"root,omitempty"`
					Port     bool     `json:"port,omitempty"`
					Commands []string `json:"commands"`
				} `json:"checks"`
			}
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/fixes/checks", q, nil, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			var rows [][]string
			for _, c := range out.Checks {
				as := "nobody"
				if c.Root {
					as = "root"
				}
				rows = append(rows, []string{c.ID, c.Title, as, stdout.paint(rDim, strings.ReplaceAll(strings.Join(c.Commands, "; "), "{1}", "<port>"))})
			}
			table(stdout, []string{"CHECK", "LOOKS AT", "RUNS AS", "STARTS"}, rows)
			if !out.Machine.CanRun {
				stderr.step("not now", gWarn, out.Machine.Why)
			}
			return nil
		},
	}))

	var port int
	check := where(&cobra.Command{
		Use: "check <check>", Short: "Run one check on a machine and print what it says", Args: cobra.ExactArgs(1),
		Long: `Runs one check of kild fixes checks through the kild agent of the machine, which needs no password. It
prints the output, and below it the line that matters. The exit code is 0 when the check ran, whatever
it found. Each run is noted in the audit log.`,
		Example: `  kild fixes check cpu
  kild fixes check disk-space --node berlin-1
  kild fixes check listeners-port --port 8080
  kild fixes check cpu --deployment dep_01h455vb4pex5vsknk084sn02q`,
		ValidArgsFunction: func(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
			var ids []string
			for _, c := range fixes.Checks() {
				if len(args) == 0 {
					ids = append(ids, c.ID+"\t"+c.Title)
				}
			}
			return ids, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if f := cmd.Flags().Lookup("timeout"); f.Value.String() == f.DefValue {
				cf.timeout = 70 * time.Second // the longest fixes.checks.timeout and some more: giving up ends the check
			}
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			body := map[string]any{}
			if deployment != "" {
				body["deployment"] = deployment
			}
			if node != "" {
				body["node"] = node
			}
			if port != 0 {
				body["port"] = port
			}
			var out struct {
				Check     string   `json:"check"`
				Commands  []string `json:"commands"`
				Line      string   `json:"line"`
				Output    string   `json:"output"`
				ExitCode  int      `json:"exitCode,omitempty"`
				Truncated bool     `json:"truncated,omitempty"`
				TimedOut  bool     `json:"timedOut,omitempty"`
				Missing   string   `json:"missing,omitempty"`
				Masked    int      `json:"masked,omitempty"`
				Node      string   `json:"node"`
				NodeName  string   `json:"nodeName"`
				At        string   `json:"at"`
			}
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/fixes/checks/"+url.PathEscape(args[0])+"/run", nil, body, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			if out.Output != "" {
				stdout.printf("%s\n", out.Output)
			}
			switch {
			case out.Missing != "":
				stderr.step("missing", gWarn, out.Missing)
			case out.TimedOut:
				stderr.step("ended", gWarn, "It took longer than fixes.checks.timeout. This is what it printed until then.")
			case out.ExitCode != 0:
				stderr.step("failed", gWarn, "It ended with exit code "+strconv.Itoa(out.ExitCode)+".")
			}
			if out.Line != "" {
				stderr.step("in short", gInfo, out.Line)
			}
			stderr.note("", "On "+out.NodeName+": "+strings.Join(out.Commands, "; "))
			return nil
		},
	})
	check.Flags().IntVar(&port, "port", 0, "the port to look at, for a check that needs one")
	group.AddCommand(check)
	return group
}
