package main

// kild sandbox, kild function, kild members, kild invites, kild audit: the
// rest of the noun commands (D170) over APIs the dashboard already uses.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type apiSandbox struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Image       string    `json:"image"`
	State       string    `json:"state"`
	Message     string    `json:"message,omitempty"`
	NodeName    string    `json:"nodeName,omitempty"`
	CPU         float64   `json:"cpu"`
	MemoryBytes int64     `json:"memoryBytes"`
	TimeoutAt   time.Time `json:"timeoutAt"`
	RunForever  bool      `json:"runForever"`
	CreatedAt   time.Time `json:"createdAt"`
}

func sandboxGlyph(state string) glyph {
	switch state {
	case "running":
		return gOK
	case "creating", "pausing", "resuming":
		return gActive
	case "failed", "lost":
		return gFail
	case "paused", "stopped":
		return gWarn
	}
	return gInfo
}

func onNode(name string) string {
	if name == "" {
		return ""
	}
	return stdout.dot() + "on " + name
}

func (s *scope) sandboxes(e apiEnv) ([]apiSandbox, json.RawMessage, error) {
	var raw json.RawMessage
	if err := s.c.do(s.cmd.Context(), http.MethodGet, envPath(e.ID, "/sandboxes"), nil, nil, &raw); err != nil {
		return nil, nil, err
	}
	var l struct {
		Items []apiSandbox `json:"items"`
	}
	err := json.Unmarshal(raw, &l)
	return l.Items, raw, err
}

// sandbox resolves a sandbox_ id, or a name in the selected environment (asks when unclear).
func (s *scope) sandbox(ref string) (apiSandbox, error) {
	if ref == "" {
		ref = flagStr(s.cmd, "sandbox")
	}
	if strings.HasPrefix(ref, "sandbox_") {
		return apiSandbox{ID: ref, Name: ref}, nil
	}
	_, e, err := s.env("")
	if err != nil {
		return apiSandbox{}, err
	}
	sbs, _, err := s.sandboxes(e)
	if err != nil {
		return apiSandbox{}, err
	}
	return pickFrom("sandbox", "sandbox", ref, sbs, func(b apiSandbox) string { return b.ID }, func(b apiSandbox) string { return b.Name },
		func(b apiSandbox) string { return b.Name }, func(b apiSandbox) string { return b.State + " · " + b.Image })
}

func init() {
	sb := &cobra.Command{
		Use:     "sandbox [name] [command]",
		Aliases: []string{"sandboxes", "sb"},
		Short:   "Sandboxes: list, create, exec, shell, pause, resume, delete (kild box starts one and opens a terminal)",
		Example: `  kild sandboxes
  kild sandbox create --image python:3.13 --name scratch
  kild sandbox scratch exec -- python -c "print(1)"
  kild sandbox scratch shell
  kild sandbox scratch delete`,
	}
	noun(sb, []string{"project", "env"}, sandboxList, sandboxShow, nil)
	sb.PersistentFlags().String("sandbox", "", "sandbox name or id")
	sbOne := func(use, short, example string, run func(cmd *cobra.Command, s *scope, b apiSandbox, args []string) error) *cobra.Command {
		return verb(&cobra.Command{Use: use, Short: short, Example: example, Args: cobra.MaximumNArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				s, err := newScope(cmd)
				if err != nil {
					return err
				}
				b, err := s.sandbox(firstOr(args, ""))
				if err != nil {
					return err
				}
				return run(cmd, s, b, args)
			}})
	}
	sb.AddCommand(verb(&cobra.Command{Use: "list", Aliases: []string{"ls"}, Short: "List an environment's sandboxes", Args: cobra.NoArgs,
		Example: "  kild sandbox list --env staging", RunE: func(cmd *cobra.Command, _ []string) error { return sandboxList(cmd, "") }}))

	var name, image string
	var cpu float64
	var mem, timeout, node string
	var delOnTimeout, snapBeforeDelete, forever bool
	create := &cobra.Command{
		Use: "create", Aliases: []string{"new"}, Short: "Start a sandbox and wait until it runs",
		Example: "  kild sandbox create\n  kild sandbox create --image node:22 --name build --cpu 2 --memory 4GB --lifetime 2h\n  kild sandbox create --lifetime 1h --delete-on-timeout --snapshot-before-delete", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, e, err := s.env("")
			if err != nil {
				return err
			}
			body := map[string]any{"name": name, "image": image, "cpu": cpu, "deleteOnTimeout": delOnTimeout, "snapshotBeforeDelete": snapBeforeDelete, "runForever": forever}
			if node != "" {
				body["node"] = node
			}
			if mem != "" {
				n, err := parseSize(mem)
				if err != nil {
					return err
				}
				body["memoryBytes"] = n
			}
			if timeout != "" {
				d, err := time.ParseDuration(timeout)
				if err != nil {
					return &cliError{What: "Can't read --lifetime " + strconv.Quote(timeout), Why: err.Error(), Fix: "Use a duration:", Cmd: "--lifetime 2h", Code: "usage"}
				}
				body["timeoutSeconds"] = int(d.Seconds())
			}
			sp := stderr.spin("start", "Starting the sandbox…")
			var b apiSandbox
			err = s.c.do(cmd.Context(), http.MethodPost, envPath(e.ID, "/sandboxes"), nil, body, &b)
			sp.end(gNone, "")
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(b)
			}
			stdout.step("sandbox", sandboxGlyph(b.State), b.Name+stdout.dot()+b.State+stdout.dot()+b.Image+onNode(b.NodeName))
			if b.Message != "" {
				stdout.note("", b.Message)
			}
			stdout.note("", "Open a terminal: kild shell "+b.ID+"   Run a command: kild sandbox "+b.ID+" exec -- <cmd>")
			return nil
		},
	}
	f := create.Flags()
	f.StringVar(&name, "name", "", "display name (default: from its id)")
	f.StringVar(&image, "image", "", "image to start from (default: the server's sandbox.image)")
	f.StringVar(&node, "node", "", "machine it runs on, for its whole life: a node's name, server, or auto for the one with the most free memory (default: sandbox.node)")
	f.Float64Var(&cpu, "cpu", 0, "vCPUs (default: sandbox.cpu.default)")
	f.StringVar(&mem, "memory", "", "memory, e.g. 2GB (default: sandbox.memory.default)")
	f.StringVar(&timeout, "lifetime", "", "how long it lives before it pauses or goes, e.g. 30m (default: sandbox.timeout)")
	f.BoolVar(&delOnTimeout, "delete-on-timeout", false, "delete it when its lifetime runs out, whatever sandbox.timeout_action says")
	f.BoolVar(&snapBeforeDelete, "snapshot-before-delete", false, "when its lifetime deletes it, save a snapshot first (needs a backend that checkpoints)")
	f.BoolVar(&forever, "run-forever", false, "no timeout pauses or deletes it, until you delete it")
	create.MarkFlagsMutuallyExclusive("run-forever", "lifetime")
	create.MarkFlagsMutuallyExclusive("run-forever", "delete-on-timeout")
	sb.AddCommand(verb(create))

	var off bool
	keep := sbOne("run-forever [sandbox]", "Switch a sandbox's timeout off until you delete it", "  kild sandbox scratch run-forever\n  kild sandbox scratch run-forever --off",
		func(cmd *cobra.Command, s *scope, b apiSandbox, _ []string) error {
			method, says := http.MethodPost, " runs until you delete it"
			if off {
				method, says = http.MethodDelete, " has its timeout again"
			}
			if err := s.c.do(cmd.Context(), method, "/v1/sandboxes/"+url.PathEscape(b.ID)+"/run_forever", nil, nil, &b); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(b)
			}
			stdout.step("sandbox", gOK, b.Name+says)
			return nil
		})
	keep.Flags().BoolVar(&off, "off", false, "give it its timeout back, from its full length")
	sb.AddCommand(keep)

	var execTimeout time.Duration
	exec := &cobra.Command{
		Use: "exec [sandbox] -- <command> [args...]", Short: "Run a command in a sandbox and pass its exit code through",
		Example: "  kild sandbox scratch exec -- ls -la /\n  kild sandbox exec sandbox_01J… -- sh -c 'echo $HOME'", Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref, argv := "", args
			if at := cmd.ArgsLenAtDash(); at > 0 {
				ref, argv = args[0], args[at:]
			} else if at < 0 {
				return &cliError{What: "No command to run", Why: "The command goes after --, so its own flags are not read as kild's.", Fix: "For example:", Cmd: "kild sandbox exec <sandbox> -- ls -la", Code: "usage"}
			}
			if len(argv) == 0 {
				return &cliError{What: "No command to run", Why: "Nothing follows --.", Fix: "For example:", Cmd: "kild sandbox exec <sandbox> -- ls -la", Code: "usage"}
			}
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			b, err := s.sandbox(ref)
			if err != nil {
				return err
			}
			body := map[string]any{"args": argv}
			if execTimeout > 0 {
				body["timeoutMs"] = execTimeout.Milliseconds()
				s.c.timeout = max(s.c.timeout, execTimeout+10*time.Second)
			}
			var res struct {
				ExitCode  int    `json:"exitCode"`
				Stdout    string `json:"stdout"`
				Stderr    string `json:"stderr"`
				Truncated bool   `json:"truncated"`
				TimedOut  bool   `json:"timedOut"`
			}
			if err := s.c.do(cmd.Context(), http.MethodPost, "/v1/sandboxes/"+url.PathEscape(b.ID)+"/exec", nil, body, &res); err != nil {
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
					stderr.step("", gWarn, "Output was cut at sandbox.exec.max_output_bytes.")
				}
				if res.TimedOut {
					stderr.step("", gWarn, "It ran past its time limit (--max-time) and was stopped.")
				}
			}
			if res.ExitCode != 0 {
				return exitCode(res.ExitCode)
			}
			return nil
		},
	}
	exec.Flags().DurationVar(&execTimeout, "max-time", 0, "stop waiting after this long, exit code 124 (default: sandbox.exec.timeout)")
	sb.AddCommand(verb(exec))

	sbID := func(s *scope, ref string) (string, error) {
		b, err := s.sandbox(ref)
		return b.ID, err
	}
	sh := delegate("shell", "Open a terminal in a sandbox (kild shell <sandbox id>)", sbID)
	sh.Aliases = []string{"ssh"}
	sb.AddCommand(sh)
	var filesOnly bool
	for _, act := range []struct{ verb, path, short, done, example string }{
		{"pause", "/pause", "Pause a sandbox (memory and files kept, nothing runs)", "paused", ""},
		{"resume", "/resume", "Resume a paused sandbox", "resumed", "\n  kild sandbox scratch resume --files-only"},
	} {
		c := sbOne(act.verb+" [sandbox]", act.short, "  kild sandbox scratch "+act.verb+act.example,
			func(cmd *cobra.Command, s *scope, b apiSandbox, _ []string) error {
				var body any
				if act.verb == "resume" {
					body = map[string]any{"filesOnly": filesOnly}
				}
				var out apiSandbox
				if err := s.c.do(cmd.Context(), http.MethodPost, "/v1/sandboxes/"+url.PathEscape(b.ID)+act.path, nil, body, &out); err != nil {
					return err
				}
				if flagJSON {
					return printJSON(out)
				}
				stdout.step(act.done, sandboxGlyph(out.State), out.Name+stdout.dot()+out.State)
				return nil
			})
		if act.verb == "resume" {
			c.Flags().BoolVar(&filesOnly, "files-only", false, "start it anew on its saved files, without what was running (c/microvm; for memory that cannot go on, as after a kernel update)")
		}
		sb.AddCommand(c)
	}
	del := sbOne("delete [sandbox]", "Delete a sandbox and everything in it", "  kild sandbox scratch delete\n  kild sandbox delete sandbox_01J… --yes",
		func(cmd *cobra.Command, s *scope, b apiSandbox, _ []string) error {
			if err := confirmDanger("delete sandbox "+b.Name+" on "+s.c.base.Host, b.Name, "kild sandbox delete "+b.ID); err != nil {
				return err
			}
			if err := s.c.do(cmd.Context(), http.MethodDelete, "/v1/sandboxes/"+url.PathEscape(b.ID), nil, nil, nil); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(map[string]string{"deleted": b.ID})
			}
			stdout.step("deleted", gOK, b.Name)
			return nil
		})
	del.Aliases = []string{"rm", "remove"}
	sb.AddCommand(del)
	root.AddCommand(sb)

	// ---- functions ----
	fn := &cobra.Command{
		Use:     "function [name] [command]",
		Aliases: []string{"functions", "fn"},
		Short:   "Functions: list, compile, invocations, logs",
		Example: "  kild functions\n  kild function resize invocations\n  kild function resize logs -f",
	}
	noun(fn, []string{"project", "env", "service"}, functionList, func(cmd *cobra.Command, ref string) error {
		s, err := newScope(cmd)
		if err != nil {
			return err
		}
		p, e, r, err := s.service(ref)
		if err != nil {
			return err
		}
		return s.printStatus(p, e, r)
	}, completeServices)
	fn.AddCommand(verb(&cobra.Command{Use: "list", Aliases: []string{"ls"}, Short: "List an environment's functions", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return functionList(cmd, "") }}))
	var invLimit int
	inv := &cobra.Command{
		Use: "invocations [function]", Aliases: []string{"calls"}, Short: "A function's recent invocations, newest first",
		Example: "  kild function resize invocations -n 50", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, _, r, err := s.service(firstOr(args, ""))
			if err != nil {
				return err
			}
			var raw json.RawMessage
			if err := s.c.do(cmd.Context(), http.MethodGet, "/v1/functions/"+url.PathEscape(r.ID)+"/invocations", url.Values{"limit": {strconv.Itoa(invLimit)}}, nil, &raw); err != nil {
				return err
			}
			var l struct {
				Items []struct {
					Trigger    string    `json:"trigger"`
					Method     string    `json:"method"`
					Path       string    `json:"path"`
					Status     int       `json:"status"`
					DurationMs int64     `json:"durationMs"`
					Error      string    `json:"error"`
					At         time.Time `json:"at"`
				} `json:"items"`
			}
			if printed, err := rawOut(raw, &l); printed || err != nil {
				return err
			}
			if len(l.Items) == 0 {
				stdout.step("", gInfo, r.Name+" has no recorded invocations yet.")
				return nil
			}
			var cells [][]string
			for _, i := range l.Items {
				g := gOK
				if i.Status == 0 || i.Status >= 500 || i.Error != "" {
					g = gFail
				}
				what := strings.TrimSpace(i.Method + " " + i.Path)
				if what == "" {
					what = i.Trigger
				}
				if i.Error != "" {
					what += stdout.dot() + truncate(i.Error, 60)
				}
				cells = append(cells, []string{stdout.glyph(g) + " " + strconv.Itoa(i.Status), what, fmt.Sprintf("%d ms", i.DurationMs), ago(i.At)})
			}
			table(stdout, []string{"  STATUS", "CALL", "TOOK", "WHEN"}, cells)
			return nil
		},
	}
	inv.Flags().IntVarP(&invLimit, "limit", "n", 20, "how many to show")
	fn.AddCommand(verb(inv))
	fn.AddCommand(verb(functionCompileCmd()))
	fn.AddCommand(delegate("logs", "Show a function's logs, or follow them live (-f)", func(s *scope, ref string) (string, error) {
		_, _, r, err := s.service(ref)
		return r.ID, err
	}))
	root.AddCommand(fn)

	teamInit()
}

func sandboxList(cmd *cobra.Command, _ string) error {
	s, err := newScope(cmd)
	if err != nil {
		return err
	}
	p, e, err := s.env("")
	if err != nil {
		return err
	}
	sbs, raw, err := s.sandboxes(e)
	if err != nil {
		return err
	}
	if flagJSON {
		_, err := os.Stdout.Write(append(raw, '\n'))
		return err
	}
	if len(sbs) == 0 {
		stdout.step("", gInfo, "No sandboxes in "+p.Name+"/"+e.Name+". Start one: kild box (with a terminal) or kild sandbox create")
		return nil
	}
	var cells [][]string
	for _, b := range sbs {
		left := ""
		if b.RunForever {
			left = "runs forever"
		} else if b.State == "running" && !b.TimeoutAt.IsZero() {
			left = time.Until(b.TimeoutAt).Round(time.Minute).String() + " left"
		}
		cells = append(cells, []string{stdout.glyph(sandboxGlyph(b.State)) + " " + b.Name, b.State, b.Image, fmt.Sprintf("%g CPU · %s", b.CPU, humanBytes(b.MemoryBytes)), left, stdout.paint(rDim, b.ID)})
	}
	table(stdout, []string{"  NAME", "STATE", "IMAGE", "SIZE", "", "ID"}, cells)
	return nil
}

func sandboxShow(cmd *cobra.Command, ref string) error {
	s, err := newScope(cmd)
	if err != nil {
		return err
	}
	b, err := s.sandbox(ref)
	if err != nil {
		return err
	}
	var raw json.RawMessage
	if err := s.c.do(cmd.Context(), http.MethodGet, "/v1/sandboxes/"+url.PathEscape(b.ID), nil, nil, &raw); err != nil {
		return err
	}
	if printed, err := rawOut(raw, &b); printed || err != nil {
		return err
	}
	stdout.printf("%s\n", stdout.paint(rBold, b.Name))
	stdout.step("state", sandboxGlyph(b.State), b.State+onNode(b.NodeName))
	if b.Message != "" {
		stdout.note("", b.Message)
	}
	stdout.step("image", gNone, b.Image)
	stdout.step("size", gNone, fmt.Sprintf("%g CPU · %s", b.CPU, humanBytes(b.MemoryBytes)))
	if b.RunForever {
		stdout.step("until", gNone, "you delete it")
	} else if !b.TimeoutAt.IsZero() {
		stdout.step("until", gNone, b.TimeoutAt.Local().Format("Jan 2 15:04"))
	}
	stdout.step("id", gNone, stdout.paint(rDim, b.ID))
	return nil
}

func functionList(cmd *cobra.Command, _ string) error {
	s, err := newScope(cmd)
	if err != nil {
		return err
	}
	p, e, err := s.env("")
	if err != nil {
		return err
	}
	rs, err := s.tree.resourcesOf(cmd.Context(), s.c, e.ID)
	if err != nil {
		return err
	}
	fns := []treeRes{}
	for _, r := range rs {
		if r.Kind == "function" {
			fns = append(fns, r)
		}
	}
	if flagJSON {
		return printJSON(fns)
	}
	if len(fns) == 0 {
		stdout.step("", gInfo, "No functions in "+p.Name+"/"+e.Name+". Add one in the dashboard.")
		return nil
	}
	var cells [][]string
	for _, r := range fns {
		state, g := shownState(r.State, r.Message)
		cells = append(cells, []string{stdout.glyph(g) + " " + r.Name, or(state, "not deployed"), stdout.paint(rDim, r.ID)})
	}
	table(stdout, []string{"  FUNCTION", "STATE", "ID"}, cells)
	return nil
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// ---- members, invites, audit ----

type apiMember struct {
	UserID     string     `json:"userId"`
	Email      string     `json:"email"`
	Name       string     `json:"name"`
	Role       string     `json:"role"`
	Disabled   bool       `json:"disabled,omitempty"`
	LastSeenAt *time.Time `json:"lastSeenAt,omitempty"`
}

// memberBase is /v1/projects/{id}/members (the attached or --project one) or
// /v1/workspaces/{id}/members with --workspace.
func memberBase(cmd *cobra.Command, s *scope) (string, string, error) {
	if ws := flagStr(cmd, "workspace"); ws != "" {
		var l struct {
			Items []struct{ ID, Name string } `json:"items"`
		}
		if err := s.c.do(cmd.Context(), http.MethodGet, "/v1/workspaces", url.Values{"limit": {"500"}}, nil, &l); err != nil {
			return "", "", err
		}
		w, err := match("workspace", ws, l.Items, func(w struct{ ID, Name string }) string { return w.ID }, func(w struct{ ID, Name string }) string { return w.Name })
		if err != nil {
			return "", "", err
		}
		return "/v1/workspaces/" + url.PathEscape(w.ID) + "/members", "workspace " + w.Name, nil
	}
	p, err := s.project("")
	if err != nil {
		return "", "", err
	}
	return "/v1/projects/" + url.PathEscape(p.ID) + "/members", "project " + p.Name, nil
}

func members(cmd *cobra.Command, s *scope) (string, string, []apiMember, error) {
	base, where, err := memberBase(cmd, s)
	if err != nil {
		return "", "", nil, err
	}
	var ms []apiMember
	err = s.c.do(cmd.Context(), http.MethodGet, base, nil, nil, &ms)
	return base, where, ms, err
}

func pickMember(ms []apiMember, ref string) (apiMember, error) {
	return pickFrom("member", "user", ref, ms, func(m apiMember) string { return m.UserID }, func(m apiMember) string { return m.Email },
		func(m apiMember) string { return m.Email }, func(m apiMember) string { return m.Role })
}

func teamInit() {
	scopeFlags := func(c *cobra.Command) {
		c.PersistentFlags().StringP("project", "p", "", "project name or id (default: the attached one)")
		c.PersistentFlags().String("workspace", "", "a workspace's members instead of a project's (name or id)")
		_ = c.RegisterFlagCompletionFunc("project", completeProjects)
	}
	mem := &cobra.Command{
		Use: "members", Aliases: []string{"member"}, Short: "Who can reach a project or workspace: list, change roles, remove",
		Example: "  kild members\n  kild members --workspace acme\n  kild members role ada@example.com editor\n  kild members remove bob@example.com",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, where, ms, err := members(cmd, s)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(ms)
			}
			stdout.printf("%s\n", stdout.paint(rBold, upperFirst(where)))
			var cells [][]string
			for _, m := range ms {
				seen := ""
				if m.LastSeenAt != nil {
					seen = ago(*m.LastSeenAt)
				}
				name := m.Name
				if m.Disabled {
					name += stdout.paint(rDim, " (disabled)")
				}
				cells = append(cells, []string{name, m.Email, m.Role, seen})
			}
			table(stdout, []string{"NAME", "EMAIL", "ROLE", "LAST SEEN"}, cells)
			return nil
		},
	}
	scopeFlags(mem)
	mem.AddCommand(verb(&cobra.Command{
		Use: "role <user> <role>", Short: "Change a member's role (project: owner, editor, deployer, viewer; workspace: admin, member, deployer, viewer)",
		Example: "  kild members role ada@example.com deployer\n  kild members role bob@example.com admin --workspace acme", Args: cobra.ExactArgs(2),
		ValidArgsFunction: func(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
			if len(args) == 1 {
				return []string{"owner", "admin", "editor", "member", "deployer", "viewer"}, cobra.ShellCompDirectiveNoFileComp
			}
			return nil, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			base, where, ms, err := members(cmd, s)
			if err != nil {
				return err
			}
			m, err := pickMember(ms, args[0])
			if err != nil {
				return err
			}
			if err := s.c.do(cmd.Context(), http.MethodPut, base+"/"+url.PathEscape(m.UserID), nil, map[string]string{"role": args[1]}, nil); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(map[string]string{"userId": m.UserID, "role": args[1]})
			}
			stdout.step("role", gOK, fmt.Sprintf("%s is now %s of %s", m.Email, args[1], where))
			return nil
		},
	}))
	mem.AddCommand(verb(&cobra.Command{
		Use: "remove <user>", Aliases: []string{"rm"}, Short: "Remove someone's access at once (asks first)",
		Example: "  kild members remove bob@example.com\n  kild members remove bob@example.com --workspace acme --yes", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			base, where, ms, err := members(cmd, s)
			if err != nil {
				return err
			}
			m, err := pickMember(ms, args[0])
			if err != nil {
				return err
			}
			if err := confirmDanger("remove "+m.Email+" from "+where+" on "+s.c.base.Host, m.Email, "kild members remove "+m.Email); err != nil {
				return err
			}
			if err := s.c.do(cmd.Context(), http.MethodDelete, base+"/"+url.PathEscape(m.UserID), url.Values{"confirm": {"true"}}, nil, nil); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(map[string]string{"removed": m.UserID})
			}
			stdout.step("removed", gOK, m.Email+" from "+where)
			return nil
		},
	}))
	root.AddCommand(cli(clientFlags(mem)))

	inv := &cobra.Command{
		Use: "invites", Aliases: []string{"invite"}, Short: "Invite links: list, create, revoke",
		Example: "  kild invites\n  kild invites create --email ada@example.com --role editor\n  kild invites revoke inv_01J…",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			q := url.Values{}
			if ws := flagStr(cmd, "workspace"); ws != "" {
				base, _, err := memberBase(cmd, s)
				if err != nil {
					return err
				}
				q.Set("workspaceId", strings.Split(strings.TrimPrefix(base, "/v1/workspaces/"), "/")[0])
			}
			var raw json.RawMessage
			if err := s.c.do(cmd.Context(), http.MethodGet, "/v1/invites", q, nil, &raw); err != nil {
				return err
			}
			var l struct {
				Items []struct {
					ID          string    `json:"id"`
					Email       string    `json:"email"`
					ProjectRole string    `json:"projectRole"`
					WsRole      string    `json:"workspaceRole"`
					State       string    `json:"state"`
					ExpiresAt   time.Time `json:"expiresAt"`
				} `json:"items"`
			}
			if printed, err := rawOut(raw, &l); printed || err != nil {
				return err
			}
			if len(l.Items) == 0 {
				stdout.step("", gInfo, "No invites. Create one: kild invites create --email <address>")
				return nil
			}
			var cells [][]string
			for _, i := range l.Items {
				cells = append(cells, []string{or(i.Email, "anyone with the link"), or(i.ProjectRole, i.WsRole), i.State, i.ExpiresAt.Local().Format("Jan 2 15:04"), stdout.paint(rDim, i.ID)})
			}
			table(stdout, []string{"FOR", "ROLE", "STATE", "EXPIRES", "ID"}, cells)
			return nil
		},
	}
	scopeFlags(inv)
	var email, role, note string
	create := &cobra.Command{
		Use: "create", Aliases: []string{"new"}, Short: "Create an invite link to a project (or --workspace), shown once",
		Example: "  kild invites create --email ada@example.com --role deployer\n  kild invites create --workspace acme --role member", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			body := map[string]any{"email": email, "note": note}
			base, where, err := memberBase(cmd, s)
			if err != nil {
				return err
			}
			id := strings.Split(strings.SplitN(base, "/", 4)[3], "/")[0]
			if strings.HasPrefix(base, "/v1/workspaces/") {
				body["workspaceId"], body["workspaceRole"] = id, or(role, "member")
			} else {
				body["projectId"], body["projectRole"] = id, or(role, "viewer")
			}
			var out struct {
				URL        string `json:"url"`
				Emailed    bool   `json:"emailed"`
				EmailError string `json:"emailError"`
			}
			var raw json.RawMessage
			if err := s.c.do(cmd.Context(), http.MethodPost, "/v1/invites", nil, body, &raw); err != nil {
				return err
			}
			if printed, err := rawOut(raw, &out); printed || err != nil {
				return err
			}
			stdout.step("invite", gOK, "to "+where)
			stdout.step("link", gNone, stdout.paint(rAccent, out.URL))
			switch {
			case out.Emailed:
				stdout.note("", "Emailed to "+email+". The link is shown only now.")
			case out.EmailError != "":
				stdout.step("", gWarn, "Not emailed: "+out.EmailError+" Send the link yourself; it is shown only now.")
			default:
				stdout.note("", "Send it to them; it is shown only now and works once.")
			}
			return nil
		},
	}
	create.Flags().StringVar(&email, "email", "", "only this address may use it (default: anyone with the link)")
	create.Flags().StringVar(&role, "role", "", "project: owner, editor, deployer, viewer (default viewer); workspace: admin, member, deployer, viewer (default member)")
	create.Flags().StringVar(&note, "note", "", "a note shown to them")
	_ = create.RegisterFlagCompletionFunc("role", cobra.FixedCompletions([]string{"owner", "admin", "editor", "member", "deployer", "viewer"}, cobra.ShellCompDirectiveNoFileComp))
	inv.AddCommand(verb(create))
	inv.AddCommand(verb(&cobra.Command{
		Use: "revoke <invite id>", Aliases: []string{"rm", "delete"}, Short: "Revoke an invite so its link stops working",
		Example: "  kild invites revoke inv_01J…", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			if err := c.do(cmd.Context(), http.MethodDelete, "/v1/invites/"+url.PathEscape(args[0]), nil, nil, nil); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(map[string]string{"revoked": args[0]})
			}
			stdout.step("revoked", gOK, args[0])
			return nil
		},
	}))
	root.AddCommand(cli(clientFlags(inv)))

	var actor, kind, action, target, since, until, query string
	var limit int
	aud := &cobra.Command{
		Use: "audit", Short: "The audit log: who did what, newest first (admins; workspace admins with --workspace)",
		Example: "  kild audit\n  kild audit --action member.* --since 7d\n  kild audit --workspace acme -q delete\n  kild audit verify",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			q := url.Values{"limit": {strconv.Itoa(limit)}}
			for k, v := range map[string]string{"actor": actor, "actorKind": kind, "action": action, "target": target, "q": query} {
				if v != "" {
					q.Set(k, v)
				}
			}
			for k, v := range map[string]string{"since": since, "until": until} {
				t, err := logTime(v, time.Now())
				if err != nil {
					return err
				}
				if t != "" {
					q.Set(k, t)
				}
			}
			if ws := flagStr(cmd, "workspace"); ws != "" {
				s := &scope{cmd: cmd, c: c}
				base, _, err := memberBase(cmd, s)
				if err != nil {
					return err
				}
				q.Set("workspaceId", strings.Split(strings.TrimPrefix(base, "/v1/workspaces/"), "/")[0])
			}
			var raw json.RawMessage
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/audit", q, nil, &raw); err != nil {
				return err
			}
			var l struct {
				Items []struct {
					Time       time.Time `json:"time"`
					ActorName  string    `json:"actorName"`
					ActorKind  string    `json:"actorKind"`
					Action     string    `json:"action"`
					TargetKind string    `json:"targetKind"`
					TargetName string    `json:"targetName"`
					IP         string    `json:"ip"`
				} `json:"items"`
			}
			if printed, err := rawOut(raw, &l); printed || err != nil {
				return err
			}
			if len(l.Items) == 0 {
				stdout.step("", gInfo, "Nothing matches.")
				return nil
			}
			var cells [][]string
			for _, e := range l.Items {
				cells = append(cells, []string{e.Time.Local().Format("Jan 02 15:04"), or(e.ActorName, e.ActorKind), e.Action, strings.TrimSpace(e.TargetKind + " " + e.TargetName), stdout.paint(rDim, e.IP)})
			}
			table(stdout, []string{"WHEN", "WHO", "ACTION", "TARGET", "FROM"}, cells)
			return nil
		},
	}
	af := aud.Flags()
	af.StringVar(&actor, "actor", "", "a user id")
	af.StringVar(&kind, "kind", "", "user, token, system, or main: from sessions that came through the main instance")
	af.StringVar(&action, "action", "", "an action, or a prefix ending in . or * (member.*)")
	af.StringVar(&target, "target", "", "a target id")
	af.StringVarP(&query, "query", "q", "", "text in the action, target, actor email or address")
	af.StringVar(&since, "since", "", "entries at or after: a duration back (30m, 7d) or RFC 3339")
	af.StringVar(&until, "until", "", "entries before: a duration back or RFC 3339")
	af.IntVarP(&limit, "limit", "n", 50, "how many to show")
	aud.PersistentFlags().String("workspace", "", "only this workspace's entries (needed unless you are an instance admin)")
	aud.AddCommand(verb(&cobra.Command{
		Use: "verify", Short: "Check the audit log's hash chain: was any entry edited or deleted outside Kild? (admins)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var r struct {
				Checked  int    `json:"checked"`
				OK       bool   `json:"ok"`
				BrokenAt int64  `json:"brokenAt"`
				Reason   string `json:"reason"`
			}
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/audit/verify", nil, nil, &r); err != nil {
				return err
			}
			if flagJSON {
				if err := printJSON(r); err != nil {
					return err
				}
			} else if r.OK {
				stdout.step("audit", gOK, fmt.Sprintf("intact: %d entries checked", r.Checked))
			}
			if !r.OK {
				return &cliError{What: "The audit log was changed outside Kild", Why: fmt.Sprintf("Entry %d does not match its hash chain: %s", r.BrokenAt, r.Reason),
					Fix: "Someone edited or deleted rows in the database directly. Restore the database from a backup taken before, and check who had access to it.", Code: "audit_broken"}
			}
			return nil
		},
	}))
	root.AddCommand(cli(clientFlags(aud)))
}
