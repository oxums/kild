package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// kild vm: virtual machines (D368).

type cliVM struct {
	ID            string `json:"id"`
	State         string `json:"state"`
	Message       string `json:"message"`
	Name          string `json:"name"`
	Image         string `json:"image"`
	Address       string `json:"address"`
	Hostname      string `json:"hostname"`
	Agent         bool   `json:"agent"`
	DiskBytes     int64  `json:"diskBytes"`
	DiskUsedBytes int64  `json:"diskUsedBytes"`
	CloudInit     *struct {
		Status string   `json:"status"`
		Errors []string `json:"errors"`
		Log    string   `json:"log"`
	} `json:"cloudInit"`
	Snapshots []cliVMSnapshot `json:"snapshots"`
	Note      string          `json:"note"`
}

type cliVMSnapshot struct {
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"createdAt"`
	Clean     bool      `json:"clean"`
	SizeBytes int64     `json:"sizeBytes"`
}

func vmPath(id, rest string) string { return "/v1/vms/" + url.PathEscape(id) + rest }

// patient raises --timeout: a machine takes its time to shut down, and a disk to be copied.
func patient(c *apiClient) error {
	c.timeout = max(c.timeout, 12*time.Minute)
	return c.transport()
}

func showVM(name string, v cliVM) {
	g := map[string]glyph{"running": gOK, "failed": gWarn, "unknown": gWarn}[v.State]
	if v.State != "running" && v.State != "failed" && v.State != "unknown" {
		g = gInfo
	}
	facts := []string{}
	for _, f := range []string{v.Image, v.Address} {
		if f != "" {
			facts = append(facts, f)
		}
	}
	if v.DiskBytes > 0 {
		disk := humanBytes(v.DiskBytes) + " disk"
		if v.DiskUsedBytes > 0 {
			disk = humanBytes(v.DiskUsedBytes) + " of " + disk
		}
		facts = append(facts, disk)
	}
	stdout.step(v.State, g, name+stdout.paint(rDim, stdout.dot()+strings.Join(facts, stdout.dot())))
	if v.Message != "" {
		stdout.step("", gNone, stdout.paint(rDim, v.Message))
	}
}

func init() {
	vm := &cobra.Command{
		Use:     "vm",
		Aliases: []string{"vms"},
		Short:   "Virtual machines: start, stop, console, screen and snapshots",
		Long: `Virtual machines in the linked environment. Add one on the canvas (Add, Virtual
machine) or in the project file (kind: vm); kild up deploys it.`,
		Example: `  kild vm
  kild vm console build-box
  kild vm display build-box
  kild vm exec build-box -- uptime
  kild vm stop build-box
  kild vm snapshot build-box "before the upgrade"
  kild vm restore build-box before-the-upgrade-20261223-101500`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			l, err := findLink(".")
			if err != nil {
				return err
			}
			if l == nil {
				return errNotLinked
			}
			v, err := envView(cmd.Context(), c, l.EnvironmentID)
			if err != nil {
				return err
			}
			var list struct {
				Items []cliVM `json:"items"`
			}
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/vms", url.Values{"environment": {l.EnvironmentID}}, nil, &list); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(list.Items)
			}
			names := map[string]string{}
			for _, r := range v.Resources {
				names[r.ID] = resName(r)
			}
			if len(list.Items) == 0 {
				stdout.step("vm", gInfo, "No virtual machines in "+l.EnvironmentName+". Add one on the canvas (+ → Virtual machine).")
			}
			for _, m := range list.Items {
				showVM(names[m.ID], m)
			}
			return nil
		},
	}

	// act posts to a machine and shows how it is after that.
	act := func(cmd *cobra.Command, arg, rest, doing string, body any) error {
		r, err := resolveEnvResource(cmd, "vm", arg)
		if err != nil {
			return err
		}
		if err := patient(r.c); err != nil {
			return err
		}
		var out cliVM
		sp := stderr.spin("vm", doing+" "+r.name)
		if err := r.c.do(cmd.Context(), http.MethodPost, vmPath(r.id, rest), nil, body, &out); err != nil {
			sp.end(gCancel, "Not done")
			return err
		}
		sp.end(gOK, "Done")
		if flagJSON {
			return printJSON(out)
		}
		showVM(r.name, out)
		return nil
	}

	start := &cobra.Command{Use: "start <vm>", Short: "Start a stopped machine", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return act(cmd, args[0], "/start", "Starting", nil) }}

	var force bool
	power := func(verb, doing, short string) *cobra.Command {
		c := &cobra.Command{Use: verb + " <vm>", Short: short, Args: cobra.ExactArgs(1),
			Long: short + ". The system inside is asked to shut down first. One that does not listen runs on, and --force cuts its power: what it had not written to its disk is lost.",
			RunE: func(cmd *cobra.Command, args []string) error {
				if force {
					if ok, err := mustConfirm("force", "Cut the power of "+args[0]+"? What it has not written to its disk is lost.", "kild vm "+verb+" "+args[0]+" --force"); err != nil || !ok {
						return err
					}
				}
				return act(cmd, args[0], "/"+verb, doing, map[string]any{"force": force})
			}}
		c.Flags().BoolVar(&force, "force", false, "cut the power instead of asking the system to shut down")
		return c
	}

	snapshot := &cobra.Command{Use: "snapshot <vm> [what it is for]", Short: "Take a snapshot of the disk; the machine runs on", Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := resolveEnvResource(cmd, "vm", args[0])
			if err != nil {
				return err
			}
			if err := patient(r.c); err != nil {
				return err
			}
			var out cliVMSnapshot
			if err := r.c.do(cmd.Context(), http.MethodPost, vmPath(r.id, "/snapshot"), nil, map[string]any{"name": secondArg(args)}, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			how := "clean: its file systems were held still"
			if !out.Clean {
				how = "as after a power cut: no guest agent answered"
			}
			stdout.step("snapshot", gOK, out.Name+stdout.paint(rDim, stdout.dot()+how))
			return nil
		}}

	snapshots := &cobra.Command{Use: "snapshots <vm>", Short: "List a machine's snapshots", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := resolveEnvResource(cmd, "vm", args[0])
			if err != nil {
				return err
			}
			var out cliVM
			if err := r.c.do(cmd.Context(), http.MethodGet, vmPath(r.id, ""), nil, nil, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out.Snapshots)
			}
			if len(out.Snapshots) == 0 {
				stdout.step("snapshots", gInfo, "None yet. Take one: kild vm snapshot "+args[0])
			}
			for _, s := range out.Snapshots {
				stdout.step(s.CreatedAt.Local().Format("Jan 2 15:04"), gNone, s.Name+stdout.paint(rDim, stdout.dot()+map[bool]string{true: "clean", false: "as after a power cut"}[s.Clean]))
			}
			return nil
		}}

	restore := &cobra.Command{Use: "restore <vm> <snapshot>", Short: "Put the disk back to a snapshot; what was written since is lost", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := resolveEnvResource(cmd, "vm", args[0])
			if err != nil {
				return err
			}
			if ok, err := mustConfirm("restore", "Put "+r.name+" back to "+args[1]+"? Everything written to its disk since is lost.", "kild vm restore "+args[0]+" "+args[1]); err != nil || !ok {
				return err
			}
			return act(cmd, r.id, "/snapshots/"+url.PathEscape(args[1])+"/restore", "Restoring", map[string]any{"confirm": r.name})
		}}

	forget := &cobra.Command{Use: "delete-snapshot <vm> <snapshot>", Short: "Delete a snapshot; the machine's disk is not touched", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := resolveEnvResource(cmd, "vm", args[0])
			if err != nil {
				return err
			}
			if ok, err := mustConfirm("delete", "Delete the snapshot "+args[1]+" of "+r.name+"?", "kild vm delete-snapshot "+args[0]+" "+args[1]); err != nil || !ok {
				return err
			}
			if err := r.c.do(cmd.Context(), http.MethodDelete, vmPath(r.id, "/snapshots/"+url.PathEscape(args[1])), nil, nil, nil); err != nil {
				return err
			}
			stdout.step("snapshot", gOK, args[1]+" deleted")
			return nil
		}}

	images := &cobra.Command{Use: "images", Short: "The systems a machine can be made from", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			l, err := findLink(".")
			if err != nil {
				return err
			}
			if l == nil {
				return errNotLinked
			}
			var out struct {
				Items []struct {
					Alias     string `json:"alias"`
					OS        string `json:"os"`
					CloudInit bool   `json:"cloudInit"`
					SizeBytes int64  `json:"sizeBytes"`
				} `json:"items"`
			}
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/vms/images", url.Values{"environment": {l.EnvironmentID}}, nil, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out.Items)
			}
			for _, i := range out.Items {
				facts := humanBytes(i.SizeBytes)
				if i.CloudInit {
					facts += stdout.dot() + "takes SSH keys and cloud-init"
				}
				stdout.step(i.OS, gNone, i.Alias+stdout.paint(rDim, stdout.dot()+facts))
			}
			return nil
		}}

	var reconnects int
	console := &cobra.Command{Use: "console <vm>", Short: "Open the machine's console", Args: cobra.ExactArgs(1),
		Long: "Opens the machine's serial console, the same one the dashboard shows and everyone else who has it open sees. Press Enter for the login prompt. Type ~. at the start of a line to disconnect.",
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := resolveEnvResource(cmd, "vm", args[0])
			if err != nil {
				return err
			}
			_, err = runShell(cmd.Context(), &service{c: r.c, id: r.id, name: r.name}, -1, "", reconnects)
			return err
		}}
	console.Flags().IntVar(&reconnects, "reconnects", 10, "how many times to reconnect after the connection drops")

	var printOnly bool
	display := &cobra.Command{Use: "display <vm>", Short: "Open the machine's screen in the browser", Args: cobra.ExactArgs(1),
		Long: "Opens the page that shows the machine's screen, with its keyboard and mouse. One person at a time uses a screen; the page asks before it takes it over. While it is open, the machine's console (kild vm console) waits.",
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := resolveEnvResource(cmd, "vm", args[0])
			if err != nil {
				return err
			}
			link := r.c.base.String() + "/p/" + url.PathEscape(r.project) + "/vm/" + url.PathEscape(r.id) + "/display"
			if flagJSON {
				return printJSONValue(map[string]string{"url": link})
			}
			if !printOnly && openBrowser(link) == nil {
				stdout.step("display", gOK, "Opened the screen of "+r.name+" in your browser")
				return nil
			}
			fmt.Println(link)
			return nil
		}}
	display.Flags().BoolVar(&printOnly, "print", false, "print the address instead of opening it")

	var to string
	screenshot := &cobra.Command{Use: "screenshot <vm>", Short: "Save a picture of the machine's screen", Args: cobra.ExactArgs(1),
		Long: "Saves what the machine's screen shows now as a PNG file. It works while somebody else uses the screen, and while the machine still starts.",
		Example: `  kild vm screenshot build-box
  kild vm screenshot build-box -o screen.png`,
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := resolveEnvResource(cmd, "vm", args[0])
			if err != nil {
				return err
			}
			if to == "" {
				to = strings.Map(func(c rune) rune { // a name is no path
					if strings.ContainsRune(`/\:*?"<>|`, c) || c < ' ' {
						return '-'
					}
					return c
				}, r.name) + "-" + time.Now().Format("20060102-150405") + ".png"
			}
			n, err := saveScreenshot(cmd.Context(), r, to)
			if err != nil || to == "-" {
				return err
			}
			if flagJSON {
				return printJSONValue(map[string]any{"file": to, "sizeBytes": n})
			}
			stdout.step("screenshot", gOK, to+stdout.paint(rDim, stdout.dot()+humanBytes(n)))
			return nil
		}}
	screenshot.Flags().StringVarP(&to, "output", "o", "", "the file to write, - for standard output (default: the machine's name and the time)")

	var maxTime time.Duration
	exec := &cobra.Command{Use: "exec <vm> -- <command> [args...]", Short: "Run a command inside a machine and pass its exit code through", Args: cobra.MinimumNArgs(1),
		Long: "Runs a command as root through the machine's guest agent, without signing in. It works when nobody can sign in, and needs a system with the agent (all of kild vm images have it).",
		Example: `  kild vm exec build-box -- uptime
  kild vm exec build-box -- sh -c 'echo "ssh-ed25519 AAAA… you@laptop" >> /home/debian/.ssh/authorized_keys'`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.ArgsLenAtDash() != 1 || len(args) < 2 {
				return &cliError{What: "No command to run", Why: "The machine's name comes first, and the command goes after --.", Fix: "For example:", Cmd: "kild vm exec build-box -- uptime", Code: "usage"}
			}
			r, err := resolveEnvResource(cmd, "vm", args[0])
			if err != nil {
				return err
			}
			words := make([]string, 0, len(args)-1)
			for _, a := range args[1:] {
				words = append(words, shellQuote(a))
			}
			body := map[string]any{"command": strings.Join(words, " ")}
			if maxTime > 0 {
				body["timeoutMs"] = maxTime.Milliseconds()
			}
			r.c.timeout = max(r.c.timeout, max(maxTime, time.Minute)+10*time.Second)
			if err := r.c.transport(); err != nil {
				return err
			}
			var res struct {
				ExitCode  int    `json:"exitCode"`
				Stdout    string `json:"stdout"`
				Stderr    string `json:"stderr"`
				Truncated bool   `json:"truncated"`
				TimedOut  bool   `json:"timedOut"`
			}
			if err := r.c.do(cmd.Context(), http.MethodPost, "/v1/resources/"+url.PathEscape(r.id)+"/exec", nil, body, &res); err != nil {
				return err
			}
			if flagJSON {
				if err := printJSON(res); err != nil {
					return err
				}
			} else {
				_, _ = os.Stdout.WriteString(res.Stdout)
				_, _ = os.Stderr.WriteString(res.Stderr)
				if res.Truncated {
					stderr.step("", gWarn, "Output was cut at terminal.exec.max_output_bytes.")
				}
				if res.TimedOut {
					stderr.step("", gWarn, "It ran past its time limit (--max-time) and was stopped.")
				}
			}
			if res.ExitCode != 0 {
				return exitCode(res.ExitCode)
			}
			return nil
		}}
	exec.Flags().DurationVar(&maxTime, "max-time", 0, "stop waiting after this long, exit code 124 (default: terminal.exec.timeout)")

	for _, c := range []*cobra.Command{start, power("stop", "Shutting down", "Shut a machine down"), power("restart", "Restarting", "Restart a machine"), console, display, screenshot, exec, snapshot, snapshots, restore, forget, images} {
		vm.AddCommand(cli(clientFlags(c)))
	}
	root.AddCommand(cli(clientFlags(vm)))
}

func saveScreenshot(ctx context.Context, r *envResource, to string) (int64, error) {
	res, err := r.c.stream(ctx, vmPath(r.id, "/screenshot"), nil, "image/png")
	if err != nil {
		return 0, err
	}
	defer func() { _ = res.Body.Close() }()
	if to == "-" {
		return io.Copy(os.Stdout, res.Body)
	}
	raw, err := io.ReadAll(res.Body) // whole before the file is touched, so that a broken line leaves an old picture alone
	if err != nil {
		return 0, r.c.transportErr(err)
	}
	if err := os.WriteFile(to, raw, 0o600); err != nil {
		return 0, &cliError{What: "The picture could not be written to " + to, Why: err.Error() + ".", Fix: "Name another file:", Cmd: "kild vm screenshot " + r.name + " -o ~/screen.png", Code: "write_failed", err: err}
	}
	return int64(len(raw)), nil
}
