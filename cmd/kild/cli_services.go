package main

// kild service ...: any resource (service, database, cron job, function...)
// of an environment (D170). Edits apply at once, only that resource's staged
// changes, unless --stage (D171).

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

// viewRes is a resource as GET /v1/environments/{id}/view shows it (your draft in place).
type viewRes struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	Hostname string `json:"hostname"`
	URL      string `json:"url,omitempty"`
	Applied  []struct {
		Kind string `json:"kind"`
		Host string `json:"host"`
	} `json:"appliedDomains,omitempty"`
	InternalHost string         `json:"internalHost"`
	HTTPPort     int            `json:"httpPort,omitempty"`
	Status       *apiStatus     `json:"status,omitempty"`
	Config       map[string]any `json:"config,omitempty"`
}

func (s *scope) viewOf(e apiEnv, resID string) (*viewRes, json.RawMessage, error) {
	var v struct {
		Resources []json.RawMessage `json:"resources"`
	}
	if err := s.c.do(s.cmd.Context(), http.MethodGet, envPath(e.ID, "/view"), nil, nil, &v); err != nil {
		return nil, nil, err
	}
	for _, raw := range v.Resources {
		var r viewRes
		if json.Unmarshal(raw, &r) == nil && r.ID == resID {
			return &r, raw, nil
		}
	}
	return nil, nil, &cliError{What: "That service is gone", Why: resID + " is not in the environment any more (deleted, or staged for deletion by someone).", Fix: "List what is there:", Cmd: "kild services", Code: "not_found"}
}

// domains is config.domains as the server keeps it (every field preserved).
func (r *viewRes) domains() []map[string]any {
	list, _ := r.Config["domains"].([]any)
	out := make([]map[string]any, 0, len(list))
	for _, d := range list {
		if m, ok := d.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// urls is every public https address of the resource, generated first.
func (r *viewRes) urls() []string {
	var out []string
	add := func(u string) {
		if u != "" && !slices.Contains(out, u) {
			out = append(out, u)
		}
	}
	add(r.URL)
	for _, d := range r.Applied {
		if !strings.HasPrefix(d.Host, "*.") {
			add("https://" + d.Host)
		}
	}
	return out
}

func init() {
	svc := &cobra.Command{
		Use:     "service [name] [command]",
		Aliases: []string{"services", "svc", "resource", "resources"},
		Short:   "Services, databases, cron jobs: list, status, logs, variables, domains, deployments, edits",
		Long: `Without a command it lists the services of the attached environment (or --env);
with a name it shows that service. The name may come before the command, and may be a
path: kild service web logs -f, kild service shop/production/web url.

Edits (rename, delete, variables set and unset, domains) apply at once, and only that
change: your other staged changes stay in your draft. --stage only stages it.`,
		Example: `  kild services
  kild service web
  kild service web logs -f
  kild service web variables set API_URL=https://api.example.com
  kild service web domains generate
  kild service web deployments rollback
  kild service shop/staging/api restart`,
	}
	noun(svc, []string{"project", "env", "service"}, serviceList, serviceShow, completeServices)
	svcRef := func(s *scope, ref string) (string, error) {
		_, _, r, err := s.service(ref)
		return r.ID, err
	}
	one := func(use, short, example string, run func(cmd *cobra.Command, s *scope, p apiProject, e apiEnv, r treeRes, args []string) error, extra ...func(*cobra.Command)) *cobra.Command {
		c := &cobra.Command{Use: use, Short: short, Example: example, Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
			RunE: func(cmd *cobra.Command, args []string) error {
				s, err := newScope(cmd)
				if err != nil {
					return err
				}
				p, e, r, err := s.service(firstOr(args, ""))
				if err != nil {
					return err
				}
				return run(cmd, s, p, e, r, args)
			}}
		for _, x := range extra {
			x(c)
		}
		return verb(c)
	}

	svc.AddCommand(verb(&cobra.Command{
		Use: "list", Aliases: []string{"ls"}, Short: "List the services of an environment",
		Example: "  kild service list\n  kild services --env staging --json", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return serviceList(cmd, "") },
	}))
	svc.AddCommand(one("status [service]", "State, latest deployment and addresses of a service", "  kild service status web\n  kild service web status --json",
		func(cmd *cobra.Command, s *scope, p apiProject, e apiEnv, r treeRes, _ []string) error {
			return s.printStatus(p, e, r)
		}, func(c *cobra.Command) { c.Aliases = []string{"show", "info"} }))

	var open bool
	svc.AddCommand(one("url [service]", "Print a service's public addresses (one per line)", "  kild service web url\n  kild service web url --open",
		func(cmd *cobra.Command, s *scope, p apiProject, e apiEnv, r treeRes, _ []string) error {
			v, _, err := s.viewOf(e, r.ID)
			if err != nil {
				return err
			}
			us := v.urls()
			if flagJSON {
				return printJSON(map[string]any{"urls": us, "internal": v.InternalHost})
			}
			if len(us) == 0 {
				return &cliError{What: r.Name + " has no public address", Why: "It has no domain: it is reachable only inside the environment, at " + v.InternalHost + ".",
					Fix: "Give it one:", Cmd: "kild service " + quoteArg(r.Name) + " domains generate", Code: "no_domain"}
			}
			for _, u := range us {
				fmt.Println(u)
			}
			if open {
				return openBrowser(us[0])
			}
			return nil
		}, func(c *cobra.Command) {
			c.Flags().BoolVar(&open, "open", false, "also open the first one in your browser")
		}))

	svc.AddCommand(delegate("logs", "Show a service's logs, or follow them live (-f)", svcRef))
	svc.AddCommand(delegate("redeploy", "Deploy a service's current revision again", svcRef))
	svc.AddCommand(delegate("shell", "Open a terminal in a service over HTTPS (kild shell)", svcRef))
	sshDel := delegate("shell", "Open a terminal in a service (kild shell; for OpenSSH with port forwards use kild ssh)", svcRef)
	sshDel.Use, sshDel.Aliases = "ssh [name] [flags]", []string{"exec"}
	svc.AddCommand(sshDel)

	svc.AddCommand(one("restart [service]", "Restart a service's running deployment (same deployment, fresh processes)", "  kild service web restart",
		func(cmd *cobra.Command, s *scope, p apiProject, e apiEnv, r treeRes, _ []string) error {
			if err := s.c.do(cmd.Context(), http.MethodPost, "/v1/resources/"+url.PathEscape(r.ID)+"/restart", nil, nil, nil); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(map[string]string{"restarting": r.ID})
			}
			stdout.step("restart", gActive, r.Name+" is restarting")
			stdout.note("", "Watch it: kild service "+quoteArg(r.Name)+" logs -f")
			return nil
		}))

	var delO editOpts
	var removeDeps bool
	svc.AddCommand(one("delete [service]", "Delete a service (asks you to type its name)", "  kild service web delete\n  kild service delete shop/staging/worker --yes",
		func(cmd *cobra.Command, s *scope, p apiProject, e apiEnv, r treeRes, _ []string) error {
			if !delO.stage {
				if err := confirmDanger(fmt.Sprintf("delete %s %s%s from %s on %s", r.Kind, r.Name, s.runsInProgress(p.ID, func(_, service string) bool { return service == r.ID }), s.envLabel(e), s.c.base.Host), r.Name, "kild service delete "+quoteArg(s.envLabel(e)+"/"+r.Name)); err != nil {
					return err
				}
			}
			res, err := s.edit(e, r.ID, map[string]any{"op": "delete", "resourceId": r.ID, "removeDependencies": removeDeps}, true, delO)
			if err != nil {
				if ce := (*cliError)(nil); asCLI(err, &ce) && ce.Code == "has_dependents" {
					ce.Fix, ce.Cmd = "Delete it and drop it from their dependencies too:", "kild service delete "+quoteArg(r.Name)+" --remove-dependencies"
				}
				return err
			}
			return printEdit("deleted "+r.Name, res, "kild service apply "+quoteArg(r.Name), "")
		}, func(c *cobra.Command) {
			c.Aliases = []string{"rm", "remove"}
			addEditFlags(c, &delO)
			c.Flags().BoolVar(&removeDeps, "remove-dependencies", false, "also drop it from the services that wait for it (dependsOn)")
		}))

	var renO editOpts
	svc.AddCommand(verb(withEdit(&cobra.Command{
		Use: "rename [service] <new name>", Short: "Rename a service (its hostname follows unless one was set)",
		Example: "  kild service rename web frontend\n  kild service web rename frontend --stage", Args: cobra.RangeArgs(1, 2), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, e, r, err := s.service(firstOr(args[:len(args)-1], ""))
			if err != nil {
				return err
			}
			to := args[len(args)-1]
			res, err := s.edit(e, r.ID, map[string]any{"op": "update", "resourceId": r.ID, "patch": map[string]any{"name": to}}, false, renO)
			if err != nil {
				return err
			}
			return printEdit("renamed "+r.Name+" → "+to, res, "kild service apply "+quoteArg(to), "kild service "+quoteArg(to)+" logs -f")
		},
	}, &renO)))

	svc.AddCommand(serviceSetCmd())
	svc.AddCommand(variablesCmd(svcRef))
	dom := domainsCmd()
	svc.AddCommand(dom)
	for _, alias := range []string{"generate-domain", "generate_domain"} { // the owner's spellings of domains generate
		g := domainGenerateCmd()
		g.Use, g.Hidden = alias+" [service]", true
		svc.AddCommand(g)
	}
	svc.AddCommand(deploymentsCmd())
	rb := rollbackCmd()
	rb.Use = "rollback [service] [deployment]"
	svc.AddCommand(rb)

	var rng string
	svc.AddCommand(one("metrics [service]", "CPU, memory and network of a service as sparklines", "  kild service web metrics\n  kild service web metrics --range 24h --json",
		func(cmd *cobra.Command, s *scope, p apiProject, e apiEnv, r treeRes, _ []string) error {
			var raw json.RawMessage
			if err := s.c.do(cmd.Context(), http.MethodGet, "/v1/resources/"+url.PathEscape(r.ID)+"/metrics", url.Values{"range": {rng}}, nil, &raw); err != nil {
				return err
			}
			var m struct {
				T           []int64   `json:"t"`
				CPU         []float64 `json:"cpu"`
				Mem         []float64 `json:"mem"`
				Rx          []float64 `json:"rx"`
				Tx          []float64 `json:"tx"`
				Invocations []float64 `json:"invocations"`
				Failures    []float64 `json:"invocationErrors"`
			}
			if printed, err := rawOut(raw, &m); printed || err != nil {
				return err
			}
			stdout.printf("%s\n", stdout.paint(rBold, r.Name+stdout.dot()+"last "+rng))
			if len(m.T) == 0 {
				stdout.step("", gInfo, "No samples yet: it is not running, or it started moments ago.")
				return nil
			}
			last := func(v []float64) float64 {
				if len(v) == 0 {
					return 0
				}
				return v[len(v)-1]
			}
			rows := [][]string{
				{"cpu", spark(stdout, m.CPU), fmt.Sprintf("%.2f cores", last(m.CPU))},
				{"memory", spark(stdout, m.Mem), humanBytes(int64(last(m.Mem)))},
				{"net in", spark(stdout, m.Rx), humanBytes(int64(last(m.Rx)))},
				{"net out", spark(stdout, m.Tx), humanBytes(int64(last(m.Tx)))},
			}
			if len(m.Invocations) > 0 {
				rows = append(rows, []string{"calls", spark(stdout, m.Invocations), fmt.Sprintf("%.0f", last(m.Invocations))}, []string{"errors", spark(stdout, m.Failures), fmt.Sprintf("%.0f", last(m.Failures))})
			}
			table(stdout, []string{"", "", "NOW"}, rows)
			return nil
		}, func(c *cobra.Command) {
			c.Flags().StringVar(&rng, "range", "1h", "how far back: 5m, 15m, 1h, 6h, 24h or 7d")
			_ = c.RegisterFlagCompletionFunc("range", cobra.FixedCompletions([]string{"5m", "15m", "1h", "6h", "24h", "7d"}, cobra.ShellCompDirectiveNoFileComp))
		}))

	var applyO editOpts
	svc.AddCommand(one("apply [service]", "Apply your staged changes of one service (not the rest of your draft)", "  kild service web apply\n  kild service web apply --no-deploy -m \"New limits\"",
		func(cmd *cobra.Command, s *scope, p apiProject, e apiEnv, r treeRes, _ []string) error {
			cs, err := s.changeset(e)
			if err != nil {
				return err
			}
			mine := cs.of(r.ID)
			if len(mine) == 0 {
				if flagJSON {
					return printJSON(&applyResult{})
				}
				stdout.step("", gInfo, "Nothing staged for "+r.Name+".")
				if n := len(cs.Changes); n > 0 {
					stdout.note("", fmt.Sprintf("Your draft has %s for other services: kild environment apply %s", plural(n, "change"), quoteArg(s.envLabel(e))))
				}
				return nil
			}
			del := false
			for _, ch := range mine {
				del = del || ch.Op == "delete"
			}
			if !flagJSON {
				printChanges(stderr, mine)
			}
			ok, err := confirm("", fmt.Sprintf("Apply %s to %s?", plural(len(mine), "change"), r.Name), !del)
			if err != nil {
				return err
			}
			if !ok {
				return notConfirmed("kild service apply " + quoteArg(s.envLabel(e)+"/"+r.Name))
			}
			res, err := s.apply(e, []string{r.ID}, del, applyO)
			if err != nil {
				return err
			}
			return printEdit("applied "+plural(len(mine), "change")+" to "+r.Name, res, "", "kild service "+quoteArg(r.Name)+" logs -f")
		}, func(c *cobra.Command) {
			addEditFlags(c, &applyO)
			_ = c.Flags().MarkHidden("stage")
		}))
	root.AddCommand(svc)
}

func withEdit(c *cobra.Command, o *editOpts) *cobra.Command {
	addEditFlags(c, o)
	return c
}

func asCLI(err error, ce **cliError) bool {
	e, ok := err.(*cliError)
	if ok {
		*ce = e
	}
	return ok
}

func serviceList(cmd *cobra.Command, _ string) error {
	s, err := newScope(cmd)
	if err != nil {
		return err
	}
	p, e, err := s.env("")
	if err != nil {
		return err
	}
	return s.printResources(p, e)
}

func serviceShow(cmd *cobra.Command, ref string) error {
	s, err := newScope(cmd)
	if err != nil {
		return err
	}
	p, e, r, err := s.service(ref)
	if err != nil {
		return err
	}
	return s.printStatus(p, e, r)
}

func (s *scope) printStatus(p apiProject, e apiEnv, r treeRes) error {
	v, raw, err := s.viewOf(e, r.ID)
	if err != nil {
		return err
	}
	if flagJSON {
		_, err := os.Stdout.Write(append(raw, '\n'))
		return err
	}
	t := stdout
	t.printf("%s%s\n", t.paint(rBold, v.Name), t.paint(rDim, t.dot()+v.Kind+t.dot()+p.Name+"/"+e.Name))
	state, g := "not deployed", gInfo
	if st := v.Status; st != nil {
		state, g = shownState(st.State, st.Message)
		if !st.Since.IsZero() {
			state += t.dot() + "since " + ago(st.Since)
		}
		if st.LastDeployFailed {
			g = gWarn
		}
	}
	t.step("state", g, state)
	if v.Status != nil && v.Status.Message != "" {
		t.note("", v.Status.Message)
	}
	for i, u := range v.urls() {
		lbl := ""
		if i == 0 {
			lbl = "url"
		}
		t.step(lbl, gNone, t.paint(rAccent, u))
	}
	t.step("inside", gNone, v.InternalHost)
	t.step("id", gNone, t.paint(rDim, v.ID))
	return nil
}

// ---- variables ----

func variablesCmd(svcRef func(*scope, string) (string, error)) *cobra.Command {
	vars := delegate("variables", "List a service's variables (masked; --reveal); get, set and unset them", svcRef)
	vars.Use, vars.Aliases = "variables [name] [flags]", []string{"vars", "env"}
	vars.Example = `  kild service web variables
  kild service web variables get DATABASE_URL
  kild service web variables set LOG_LEVEL=debug FEATURE_X=on
  echo -n "$TOKEN" | kild service web variables set API_TOKEN=- --sealed
  kild service web variables unset FEATURE_X`

	get := &cobra.Command{
		Use: "get [service] <NAME>", Short: "Print one variable's value",
		Example: "  kild service web variables get PORT\n  kild service variables get web PORT", Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, _, r, err := s.service(firstOr(args[:len(args)-1], ""))
			if err != nil {
				return err
			}
			name := args[len(args)-1]
			var vs []apiVariable
			if err := s.c.do(cmd.Context(), http.MethodGet, "/v1/resources/"+url.PathEscape(r.ID)+"/variables", nil, nil, &vs); err != nil {
				return err
			}
			for _, v := range vs {
				if v.Name != name {
					continue
				}
				if v.Sealed {
					return &cliError{What: name + " is sealed", Why: "Sealed values are write-only: they never leave the server.", Fix: "Set a new value if you lost it:", Cmd: "kild service " + quoteArg(r.Name) + " variables set " + name + "=- --sealed", Code: "sealed"}
				}
				if flagJSON {
					return printJSON(v)
				}
				fmt.Println(v.Value)
				return nil
			}
			names := make([]string, len(vs))
			for i, v := range vs {
				names[i] = v.Name
			}
			return &cliError{What: r.Name + " has no variable " + name, Why: "Its variables: " + strings.Join(names, ", ") + ".", Fix: "Names are case-sensitive. Set it:", Cmd: "kild service " + quoteArg(r.Name) + " variables set " + name + "=<value>", Code: "not_found"}
		},
	}
	vars.AddCommand(verb(get))

	var setO editOpts
	var sealed bool
	set := &cobra.Command{
		Use: "set [service] NAME=value...", Short: "Set variables (value - reads stdin), applied at once",
		Long: `Sets one or more variables and applies just that (with a deploy, so the service sees them;
--no-deploy waits for the next one, --stage only stages). A value of - reads standard input,
so secrets stay out of your shell history. --sealed stores them write-only.`,
		Example: "  kild service web variables set LOG_LEVEL=debug\n  kild service variables set web A=1 B=2 --no-deploy\n  pbpaste | kild service web variables set STRIPE_KEY=- --sealed",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref := ""
			if !strings.Contains(args[0], "=") {
				ref, args = args[0], args[1:]
			}
			pairs, err := parseAssignments(args, os.Stdin)
			if err != nil {
				return err
			}
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, e, r, err := s.service(ref)
			if err != nil {
				return err
			}
			key := "variables"
			if sealed {
				key = "sealedVariables"
			}
			res, err := s.edit(e, r.ID, map[string]any{"op": "update", "resourceId": r.ID, "patch": map[string]any{key: pairs}}, false, setO)
			if err != nil {
				return err
			}
			names := make([]string, 0, len(pairs))
			for k := range pairs {
				names = append(names, k)
			}
			slices.Sort(names)
			return printEdit("set "+strings.Join(names, ", ")+" on "+r.Name, res, "kild service apply "+quoteArg(r.Name), "kild service "+quoteArg(r.Name)+" logs -f")
		},
	}
	addEditFlags(set, &setO)
	set.Flags().BoolVar(&sealed, "sealed", false, "store the values write-only: encrypted, never shown again")
	vars.AddCommand(verb(set))

	var unsetO editOpts
	unset := &cobra.Command{
		Use: "unset NAME...", Aliases: []string{"rm", "remove", "delete"}, Short: "Remove variables, applied at once",
		Long:    "Names only; pick the service with -s or put it first: kild service web variables unset A B.",
		Example: "  kild service web variables unset FEATURE_X\n  kild service variables unset -s web A B",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, e, r, err := s.service("")
			if err != nil {
				return err
			}
			patch := map[string]any{}
			for _, n := range args {
				patch[n] = nil
			}
			res, err := s.edit(e, r.ID, map[string]any{"op": "update", "resourceId": r.ID, "patch": map[string]any{"variables": patch}}, false, unsetO)
			if err != nil {
				return err
			}
			return printEdit("removed "+strings.Join(args, ", ")+" from "+r.Name, res, "kild service apply "+quoteArg(r.Name), "kild service "+quoteArg(r.Name)+" logs -f")
		},
	}
	addEditFlags(unset, &unsetO)
	vars.AddCommand(verb(unset))
	return vars
}

// parseAssignments reads NAME=value pairs; a value of "-" reads stdin (once).
func parseAssignments(args []string, stdin io.Reader) (map[string]*string, error) {
	out := map[string]*string{}
	usedStdin := false
	for _, a := range args {
		k, v, ok := strings.Cut(a, "=")
		if !ok || k == "" {
			return nil, &cliError{What: fmt.Sprintf("%q is not NAME=value", a), Why: "Each variable is written as its name, an equals sign and the value.", Fix: "For example:", Cmd: "kild service web variables set LOG_LEVEL=debug", Code: "usage"}
		}
		if strings.HasPrefix(k, "KILD_") {
			return nil, &cliError{What: k + " is reserved", Why: "Names starting with KILD_ are the ones Kild provides.", Fix: "Pick another name.", Code: "usage"}
		}
		if v == "-" {
			if usedStdin {
				return nil, &cliError{What: "Only one value can come from stdin", Why: "Both " + k + " and an earlier variable used -.", Fix: "Set them one at a time.", Code: "usage"}
			}
			usedStdin = true
			raw, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
			if err != nil {
				return nil, err
			}
			v = strings.TrimRight(string(raw), "\r\n")
		}
		out[k] = &v
	}
	return out, nil
}

// ---- domains ----

func domainsCmd() *cobra.Command {
	dom := &cobra.Command{
		Use: "domains [service]", Aliases: []string{"domain"}, Short: "A service's public domains: list, generate, add, remove",
		Example: "  kild service web domains\n  kild service web domains generate\n  kild service web domains add shop.example.com",
		Args:    cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, e, r, err := s.service(firstOr(args, ""))
			if err != nil {
				return err
			}
			v, _, err := s.viewOf(e, r.ID)
			if err != nil {
				return err
			}
			ds := v.domains()
			if flagJSON {
				return printJSON(ds)
			}
			if len(ds) == 0 {
				stdout.step("", gInfo, r.Name+" has no public domain. Generate one: kild service "+quoteArg(r.Name)+" domains generate")
				return nil
			}
			var cells [][]string
			for _, d := range ds {
				host, _ := d["host"].(string)
				kind, _ := d["kind"].(string)
				port := ""
				if p, ok := d["targetPort"].(float64); ok && p > 0 {
					port = strconv.Itoa(int(p))
				} else if p, ok := d["port"].(float64); ok && p > 0 {
					port = strconv.Itoa(int(p))
				}
				if host == "" {
					host = stdout.paint(rDim, "(made when applied)")
				}
				cells = append(cells, []string{host, kind, port})
			}
			table(stdout, []string{"DOMAIN", "KIND", "PORT"}, cells)
			return nil
		},
	}
	dom.AddCommand(domainGenerateCmd())

	var addO editOpts
	var addPort int
	add := &cobra.Command{
		Use: "add <host>", Short: "Add a custom domain (point its DNS at this server)",
		Example: "  kild service web domains add shop.example.com\n  kild service web domains add api.example.com --port 8080", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(args[0]), "."))
			if strings.Contains(host, "://") || strings.Contains(host, "/") {
				return &cliError{What: fmt.Sprintf("%q is not a host name", args[0]), Why: "A domain is a bare name, without scheme or path.", Fix: "For example:", Cmd: "kild service web domains add shop.example.com", Code: "usage"}
			}
			return editDomains(cmd, addO, func(s *scope, r *viewRes, ds []map[string]any) ([]map[string]any, string, error) {
				for _, d := range ds {
					if h, _ := d["host"].(string); strings.EqualFold(h, host) {
						return nil, "", &cliError{What: host + " is already a domain of " + r.Name, Code: "exists"}
					}
				}
				d := map[string]any{"kind": "custom", "host": host}
				if p := s.webPort(r, addPort); p > 0 {
					d["targetPort"] = p
				}
				return append(ds, d), "added " + host + " to " + r.Name, nil
			})
		},
	}
	add.Flags().IntVar(&addPort, "port", 0, "port inside the service it reaches (default: the one it listens on, else its PORT)")
	_ = add.RegisterFlagCompletionFunc("port", completeServicePorts(false))
	addEditFlags(add, &addO)
	dom.AddCommand(verb(add))

	var rmO editOpts
	rm := &cobra.Command{
		Use: "remove <host>", Aliases: []string{"rm", "delete"}, Short: "Remove a domain from a service",
		Example: "  kild service web domains remove shop.example.com", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return editDomains(cmd, rmO, func(_ *scope, r *viewRes, ds []map[string]any) ([]map[string]any, string, error) {
				var keep []map[string]any
				var hosts []string
				for _, d := range ds {
					h, _ := d["host"].(string)
					hosts = append(hosts, h)
					if !strings.EqualFold(h, args[0]) {
						keep = append(keep, d)
					}
				}
				if len(keep) == len(ds) {
					return nil, "", &cliError{What: r.Name + " has no domain " + args[0], Why: "Its domains: " + strings.Join(hosts, ", ") + ".", Fix: "List them:", Cmd: "kild service " + quoteArg(r.Name) + " domains", Code: "not_found"}
				}
				if keep == nil {
					keep = []map[string]any{}
				}
				return keep, "removed " + args[0] + " from " + r.Name, nil
			})
		},
	}
	addEditFlags(rm, &rmO)
	dom.AddCommand(verb(rm))
	return verb(dom)
}

func domainGenerateCmd() *cobra.Command {
	var o editOpts
	var port int
	c := &cobra.Command{
		Use: "generate [service]", Short: "Give a service a generated public domain (https://<name>-<random>.<base>)",
		Example: "  kild service web domains generate\n  kild service web domains generate --port 3000", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				_ = cmd.Flags().Set("service", args[0])
			}
			return editDomains(cmd, o, func(s *scope, r *viewRes, ds []map[string]any) ([]map[string]any, string, error) {
				d := map[string]any{"kind": "generated"}
				if p := s.webPort(r, port); p > 0 {
					d["targetPort"] = p
				}
				return append(ds, d), "generated a domain for " + r.Name, nil
			})
		},
	}
	c.Flags().IntVar(&port, "port", 0, "port inside the service it reaches (default: the one it listens on, else its PORT)")
	_ = c.RegisterFlagCompletionFunc("port", completeServicePorts(true))
	addEditFlags(c, &o)
	return verb(c)
}

// editDomains replaces a service's config.domains with what change returns,
// applies it, and prints the addresses that are new.
func editDomains(cmd *cobra.Command, o editOpts, change func(s *scope, r *viewRes, ds []map[string]any) ([]map[string]any, string, error)) error {
	s, err := newScope(cmd)
	if err != nil {
		return err
	}
	_, e, r, err := s.service("")
	if err != nil {
		return err
	}
	v, _, err := s.viewOf(e, r.ID)
	if err != nil {
		return err
	}
	before := map[string]bool{}
	for _, d := range v.domains() {
		h, _ := d["host"].(string)
		before[h] = true
	}
	next, done, err := change(s, v, v.domains())
	if err != nil {
		return err
	}
	res, err := s.edit(e, r.ID, map[string]any{"op": "update", "resourceId": r.ID, "patch": map[string]any{"config": map[string]any{"domains": next}}}, false, o)
	if err != nil {
		return err
	}
	if err := printEdit(done, res, "kild service apply "+quoteArg(r.Name), ""); err != nil || flagJSON {
		return err
	}
	if v2, _, err := s.viewOf(e, r.ID); err == nil {
		for _, d := range v2.domains() {
			if h, _ := d["host"].(string); h != "" && !before[h] {
				stdout.step("url", gNone, stdout.paint(rAccent, "https://"+h))
				if k, _ := d["kind"].(string); k == "custom" {
					stdout.note("", "Point its DNS at this server (a CNAME or A record); the certificate follows once it resolves.")
				}
			}
		}
	}
	return nil
}

// ---- deployments ----

func listDeployments(s *scope, resID string, limit int) ([]apiDeployment, json.RawMessage, error) {
	var raw json.RawMessage
	if err := s.c.do(s.cmd.Context(), http.MethodGet, "/v1/resources/"+url.PathEscape(resID)+"/deployments", url.Values{"limit": {strconv.Itoa(limit)}}, nil, &raw); err != nil {
		return nil, nil, err
	}
	var ds []apiDeployment
	err := json.Unmarshal(raw, &ds)
	return ds, raw, err
}

func deploymentsCmd() *cobra.Command {
	var limit int
	c := &cobra.Command{
		Use: "deployments [service]", Aliases: []string{"deploys", "deployment"}, Short: "A service's deployments, newest first; rollback and abort",
		Example: "  kild service web deployments\n  kild service web deployments rollback\n  kild service web deployments abort", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, _, r, err := s.service(firstOr(args, ""))
			if err != nil {
				return err
			}
			ds, raw, err := listDeployments(s, r.ID, limit)
			if err != nil {
				return err
			}
			if flagJSON {
				_, err := os.Stdout.Write(append(raw, '\n'))
				return err
			}
			if len(ds) == 0 {
				stdout.step("", gInfo, r.Name+" was never deployed.")
				return nil
			}
			var cells [][]string
			for _, d := range ds {
				state, g := shownState(d.State, d.Message)
				if d.kept() {
					state, g = "kept", gInfo // for the workflow runs that began in it: kild workflows lists them
				}
				cells = append(cells, []string{stdout.glyph(g) + " " + state, truncate(d.Title, 50), ago(d.CreatedAt), stdout.paint(rDim, d.ID)})
			}
			table(stdout, []string{"  STATE", "DEPLOYMENT", "STARTED", "ID"}, cells)
			return nil
		},
	}
	c.Flags().IntVarP(&limit, "limit", "n", 20, "how many to show")
	c.AddCommand(rollbackCmd())

	abort := &cobra.Command{
		Use: "abort [service] [deployment]", Aliases: []string{"cancel"}, Short: "Cancel a deployment that has not finished (default: the newest one)",
		Example: "  kild service web deployments abort\n  kild service web deployments abort dep_01J…", Args: cobra.MaximumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, r, dep, rest, err := depTarget(cmd, args)
			if err != nil {
				return err
			}
			if dep == "" {
				for _, d := range rest {
					if !terminal(d.State) && d.State != "draining" {
						dep = d.ID
						break
					}
				}
				if dep == "" {
					return &cliError{What: "Nothing to abort", Why: r.Name + " has no deployment in progress.", Fix: "See its deployments:", Cmd: "kild service " + quoteArg(r.Name) + " deployments", Code: "nothing_running"}
				}
			}
			var d apiDeployment
			if err := s.c.do(cmd.Context(), http.MethodPost, "/v1/deployments/"+url.PathEscape(dep)+"/abort", nil, nil, &d); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(d)
			}
			stdout.step("abort", gOK, d.Title+stdout.dot()+d.State)
			return nil
		},
	}
	c.AddCommand(verb(abort))
	return verb(c)
}

// depTarget reads [service] [deployment] (a dep_ id may come alone) and lists recent deployments.
func depTarget(cmd *cobra.Command, args []string) (*scope, treeRes, string, []apiDeployment, error) {
	ref, dep := "", ""
	for _, a := range args {
		if strings.HasPrefix(a, "dep_") {
			dep = a
		} else {
			ref = a
		}
	}
	s, err := newScope(cmd)
	if err != nil {
		return nil, treeRes{}, "", nil, err
	}
	_, _, r, err := s.service(ref)
	if err != nil {
		return nil, treeRes{}, "", nil, err
	}
	ds, _, err := listDeployments(s, r.ID, 30)
	return s, r, dep, ds, err
}

func rollbackCmd() *cobra.Command {
	c := &cobra.Command{
		Use: "rollback [service] [deployment]", Short: "Deploy an earlier deployment again (its image and settings; no rebuild)",
		Long:    "Without a deployment it asks which one (on a terminal). The database and volumes are not rolled back.",
		Example: "  kild service web rollback\n  kild service web deployments rollback dep_01J… --yes", Args: cobra.MaximumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, r, dep, ds, err := depTarget(cmd, args)
			if err != nil {
				return err
			}
			target := apiDeployment{ID: dep, Title: dep}
			if dep == "" {
				var cands []apiDeployment
				current := ""
				for _, d := range ds {
					if current == "" && (d.State == "active" || d.State == "sleeping") {
						current = d.ID
						continue
					}
					if d.State == "active" || d.State == "removed" || d.State == "sleeping" || d.State == "draining" { // draining: it may be kept for days (D434)
						cands = append(cands, d)
					}
				}
				if len(cands) == 0 {
					return &cliError{What: "Nothing to roll back to", Why: r.Name + " has no earlier deployment that ran.", Fix: "See its deployments:", Cmd: "kild service " + quoteArg(r.Name) + " deployments", Code: "not_found"}
				}
				if !interactive() {
					return &cliError{What: "Which deployment?", Why: "There is no terminal to ask in. The newest earlier one is " + cands[0].ID + " (" + cands[0].Title + ").",
						Fix: "Name it:", Cmd: "kild service rollback " + quoteArg(r.Name) + " " + cands[0].ID + " --yes", Code: "input_required"}
				}
				target, err = pickFrom("deployment", "deployment", "", cands, func(d apiDeployment) string { return d.ID }, func(d apiDeployment) string { return d.Title },
					func(d apiDeployment) string { return d.Title }, func(d apiDeployment) string { return ago(d.CreatedAt) })
				if err != nil {
					return err
				}
			} else {
				for _, d := range ds {
					if d.ID == dep {
						target = d
					}
				}
			}
			ok, err := confirm("", fmt.Sprintf("Roll %s back to %s?", r.Name, target.Title), false)
			if err != nil {
				return err
			}
			if !ok {
				return notConfirmed("kild service rollback " + quoteArg(r.Name) + " " + target.ID)
			}
			var d apiDeployment
			if err := s.c.do(cmd.Context(), http.MethodPost, "/v1/deployments/"+url.PathEscape(target.ID)+"/rollback", nil, nil, &d); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(d)
			}
			stdout.step("rollback", stateGlyph(d.State), d.Title+stdout.dot()+d.State)
			stdout.note("", "Follow it: kild service "+quoteArg(r.Name)+" logs -f")
			return nil
		},
	}
	return verb(c)
}
