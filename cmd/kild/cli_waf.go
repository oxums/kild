package main

// kild waf: a service's web application firewall (core/api ops_waf.go,
// D217): what runs, the bundled Core Rule Set's rules, and "exclude this
// rule on this path" for a false positive found in the HTTP logs. The
// firewall itself is service config (waf): edit it in the dashboard's
// Router tab or the project file.

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

type cliWAFConfig struct {
	Mode       string `json:"mode"`
	Paranoia   int    `json:"paranoia"`
	Threshold  int    `json:"threshold"`
	Exclusions []struct {
		Rules []int  `json:"rules"`
		Path  string `json:"path"`
	} `json:"exclusions"`
}

type cliWAF struct {
	Own            bool         `json:"own"`
	Effective      cliWAFConfig `json:"effective"`
	On             bool         `json:"on"`
	Flag           bool         `json:"flag"`
	RoutersWithout []string     `json:"routersWithout"`
	Engines        int          `json:"engines"`
	EnginesMax     int          `json:"enginesMax"`
	Version        string       `json:"version"`
	CanEdit        bool         `json:"canEdit"`
}

type cliWAFRule struct {
	ID       int    `json:"id"`
	Message  string `json:"message"`
	Category string `json:"category"`
	Severity string `json:"severity"`
	Paranoia int    `json:"paranoia"`
	Docs     string `json:"docs"`
}

func printWAF(w cliWAF, svc string) {
	e := w.Effective
	switch {
	case !w.Flag:
		stdout.step("firewall", gNone, "off (flags.waf is off)")
	case !w.On:
		stdout.step("firewall", gNone, "off. Turn it on in the Router tab (Firewall), or set waf.enabled")
	case e.Mode == "block":
		stdout.step("firewall", gOK, "blocks requests over anomaly score "+strconv.Itoa(e.Threshold)+", paranoia level "+strconv.Itoa(e.Paranoia))
	default:
		stdout.step("firewall", gInfo, "detect only: logs what it would block (score "+strconv.Itoa(e.Threshold)+", paranoia level "+strconv.Itoa(e.Paranoia)+")")
	}
	stdout.step("rules", gNone, "OWASP Core Rule Set "+w.Version)
	for _, x := range e.Exclusions {
		ids := make([]string, len(x.Rules))
		for i, id := range x.Rules {
			ids[i] = strconv.Itoa(id)
		}
		where := x.Path
		if where == "" {
			where = "every path"
		}
		stdout.step("excluded", gNone, strings.Join(ids, ", ")+stdout.paint(rDim, stdout.dot()+where))
	}
	if w.On && len(w.RoutersWithout) > 0 {
		stdout.step("", gWarn, "The router "+strings.Join(w.RoutersWithout, ", ")+" cannot run the firewall (it reads request bodies). Fix: serve "+svc+" through n/caddy (Settings › Components)")
	}
	stdout.note("", "Find what it matched: kild logs "+svc+" -q waf")
}

func init() {
	cmd := &cobra.Command{
		Use:   "waf [service]",
		Short: "A service's web application firewall (OWASP Core Rule Set at the router)",
		Long: "Shows whether the firewall runs for a service, in which mode, with which paranoia level, threshold and exclusions. " +
			"Matches are in the HTTP logs (gate=waf, the rule ids after waf: or waf-detect:). Change it in the Router tab or the service's waf config.",
		Example: `  kild waf web
  kild waf rules sqli
  kild waf exclude web 942100 --path /search`,
		Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, r, err := accessTarget(cmd, firstOr(args, ""))
			if err != nil {
				return err
			}
			var w cliWAF
			if err := s.c.do(cmd.Context(), http.MethodGet, "/v1/resources/"+url.PathEscape(r.ID)+"/waf", nil, nil, &w); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(w)
			}
			printWAF(w, r.Name)
			return nil
		}}
	envRefFlags(cmd)

	rules := &cobra.Command{Use: "rules [search]", Short: "The bundled rules an exclusion can name (search by id, words or category)", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var out struct {
				Version string       `json:"version"`
				Rules   []cliWAFRule `json:"rules"`
			}
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/waf/rules", nil, nil, &out); err != nil {
				return err
			}
			q := strings.ToLower(firstOr(args, ""))
			var hits []cliWAFRule
			for _, r := range out.Rules {
				if q == "" || strings.Contains(strconv.Itoa(r.ID), q) || strings.Contains(strings.ToLower(r.Message+" "+r.Category), q) {
					hits = append(hits, r)
				}
			}
			if flagJSON {
				return printJSON(hits)
			}
			for _, r := range hits {
				stdout.step(strconv.Itoa(r.ID), gNone, r.Message+stdout.paint(rDim, fmt.Sprintf("%s%s%sparanoia %d", stdout.dot(), r.Category, stdout.dot(), r.Paranoia)))
			}
			stdout.note("", plural(len(hits), "rule")+" of the OWASP Core Rule Set "+out.Version)
			return nil
		}}

	var path string
	exclude := &cobra.Command{Use: "exclude <service> <rule id>...", Short: "Stage an exclusion for a false positive (applies with your other changes)",
		Example: "  kild waf exclude web 942100 942190 --path /search", Args: cobra.MinimumNArgs(2), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			ids := make([]int, 0, len(args)-1)
			for _, a := range args[1:] {
				id, err := strconv.Atoi(strings.TrimPrefix(strings.TrimPrefix(a, "waf:"), "waf-detect:"))
				if err != nil {
					return &cliError{What: a + " is not a rule id", Why: "Rule ids are numbers, as in the HTTP log line (waf:942100).", Fix: "For example:", Cmd: "kild waf exclude " + args[0] + " 942100 --path /search", Code: "usage"}
				}
				ids = append(ids, id)
			}
			s, r, err := accessTarget(cmd, args[0])
			if err != nil {
				return err
			}
			var w cliWAF
			if err := s.c.do(cmd.Context(), http.MethodPost, "/v1/resources/"+url.PathEscape(r.ID)+"/waf/exclusions", nil, map[string]any{"rules": ids, "path": path}, &w); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(w)
			}
			printWAF(w, r.Name)
			stdout.note("", "Staged. Apply it with your other changes: kild apply")
			return nil
		}}
	exclude.Flags().StringVar(&path, "path", "", "Only on this path: /exact or /prefix/* (default: every path)")
	envRefFlags(exclude)
	cmd.AddCommand(cli(clientFlags(rules)), cli(clientFlags(exclude)))
	root.AddCommand(cli(clientFlags(cmd)))
}
