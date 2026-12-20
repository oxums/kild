package main

// kild analytics [service] | presets | test | recount: the CLI side of router
// analytics (core/api/ops_analytics.go, D202, D38).

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"
)

type apiCount struct {
	Key  string `json:"key"`
	N    int64  `json:"n"`
	Name string `json:"name"`
}

type apiTotals struct {
	Requests   int64   `json:"requests"`
	Visitors   int64   `json:"visitors"`
	Filtered   int64   `json:"filtered"`
	P50Ms      float64 `json:"p50Ms"`
	P95Ms      float64 `json:"p95Ms"`
	ErrorShare float64 `json:"errorShare"`
}

type apiAnalytics struct {
	Step       string     `json:"step"`
	Totals     apiTotals  `json:"totals"`
	Previous   apiTotals  `json:"previous"`
	Paths      []apiCount `json:"paths"`
	Referrers  []apiCount `json:"referrers"`
	Countries  []apiCount `json:"countries"`
	Statuses   []apiCount `json:"statuses"`
	UserAgents []apiCount `json:"userAgents"`
	Filtered   []apiCount `json:"filtered"`
	Recount    *struct {
		State string `json:"state"`
		Done  int64  `json:"done"`
		Total int64  `json:"total"`
		Error string `json:"error"`
	} `json:"recount"`
	Status struct {
		EmptyAllow bool `json:"emptyAllowlist"`
		UnusedASN  bool `json:"unusedAsnRules"`
		Updates    []struct {
			ID   string `json:"id"`
			From string `json:"from"`
			To   string `json:"to"`
		} `json:"presetUpdates"`
	} `json:"status"`
	Enabled  bool   `json:"enabled"`
	GeoIPFix string `json:"geoipFix"`
}

func init() {
	var rng string
	an := &cobra.Command{
		Use:   "analytics [service]",
		Short: "Router analytics: visitors, requests, top pages, and the counting filters",
		Long: "Counts what the router saw for a service, with bots and your own checks kept out by its counting filters (presets and rules, " +
			"set in the Analytics tab or config.analytics in the IaC file). The service defaults to the linked one.",
		Example:           "  kild analytics web\n  kild analytics web --range 30d\n  kild analytics test web --ua 'Googlebot/2.1'\n  kild analytics recount web --yes",
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, _, r, err := s.service(firstOr(args, ""))
			if err != nil {
				return err
			}
			var a apiAnalytics
			if err := s.c.do(cmd.Context(), http.MethodGet, "/v1/services/"+url.PathEscape(r.ID)+"/analytics", url.Values{"range": {rng}}, nil, &a); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(a)
			}
			printAnalytics(r.Name, rng, a)
			return nil
		},
	}
	an.Flags().StringVar(&rng, "range", "7d", "The period up to now: 24h, 7d, 30d, 90d or 12m")
	an = verb(an)

	an.AddCommand(verb(&cobra.Command{
		Use: "presets", Short: "The filter presets, with their version and what they match", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			var out struct {
				Presets []struct {
					ID          string   `json:"id"`
					Name        string   `json:"name"`
					Version     string   `json:"version"`
					UserAgents  []string `json:"userAgents"`
					Ranges      []string `json:"ranges"`
					Description string   `json:"description"`
				} `json:"presets"`
				Defaults []string `json:"defaults"`
			}
			if err := s.c.do(cmd.Context(), http.MethodGet, "/v1/analytics/presets", nil, nil, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			on := map[string]bool{}
			for _, d := range out.Defaults {
				on[d] = true
			}
			rows := [][]string{}
			for _, p := range out.Presets {
				def := ""
				if on[p.ID] {
					def = "default"
				}
				rows = append(rows, []string{p.ID, p.Name, p.Version, fmt.Sprint(len(p.UserAgents) + len(p.Ranges)), def})
			}
			table(stdout, []string{"ID", "NAME", "VERSION", "ENTRIES", ""}, rows)
			return nil
		},
	}))

	var ua, addr string
	test := &cobra.Command{
		Use: "test [service]", Short: "Would a request with this user agent and address be counted?", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		Example: "  kild analytics test web --ua 'Mozilla/5.0 (compatible; GPTBot/1.2)'\n  kild analytics test web --ip 203.0.113.9",
		RunE: func(cmd *cobra.Command, args []string) error {
			if ua == "" && addr == "" {
				return &cliError{What: "Nothing to test", Why: "Give a user agent, an address, or both.", Fix: "For example:", Cmd: "kild analytics test " + firstOr(args, "web") + " --ua 'Googlebot/2.1'", Code: "missing_input"}
			}
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, _, r, err := s.service(firstOr(args, ""))
			if err != nil {
				return err
			}
			var res struct {
				Counted bool   `json:"counted"`
				By      string `json:"by"`
				ByName  string `json:"byName"`
				Why     string `json:"why"`
				Country string `json:"country"`
				ASN     uint32 `json:"asn"`
			}
			body := map[string]string{"userAgent": ua, "address": addr}
			if err := s.c.do(cmd.Context(), http.MethodPost, "/v1/services/"+url.PathEscape(r.ID)+"/analytics/test", nil, body, &res); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(res)
			}
			g, verdict := gOK, "Counted"
			if !res.Counted {
				g, verdict = gWarn, "Not counted"
			}
			stdout.step("", g, verdict)
			stdout.printf("  %s\n", res.Why)
			if res.Country != "" || res.ASN != 0 {
				stdout.printf("  %s\n", stdout.paint(rDim, strings.TrimSpace(fmt.Sprintf("%s AS%d", res.Country, res.ASN))))
			}
			return nil
		},
	}
	test.Flags().StringVar(&ua, "ua", "", "The User-Agent header to test")
	test.Flags().StringVar(&addr, "ip", "", "The client address to test")
	an.AddCommand(verb(test))

	an.AddCommand(verb(&cobra.Command{
		Use: "recount [service]", Short: "Rebuild the counts from the raw HTTP logs with the current filters", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		Long: "Recounts every whole hour the raw HTTP logs still hold, up to the current hour, with the filters applied now. Older hours keep their counts. " +
			"It runs in the background; follow it with kild analytics <service>.",
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, _, r, err := s.service(firstOr(args, ""))
			if err != nil {
				return err
			}
			if !flagYes && !interactive() {
				return &cliError{What: "kild analytics recount needs confirmation", Why: "It replaces the stored counts for every hour the logs still hold, and there is no terminal to ask in (or --json is on).",
					Fix: "Run it again with --yes once you are sure:", Cmd: "kild analytics recount " + r.Name + " --yes", Code: "confirmation_required"}
			}
			ok, err := confirm("analytics", "Replace "+r.Name+"'s counts with a recount from the raw logs?", false)
			if err != nil || !ok {
				return err
			}
			var st map[string]any
			if err := s.c.do(cmd.Context(), http.MethodPost, "/v1/services/"+url.PathEscape(r.ID)+"/analytics/recount", nil, nil, &st); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(st)
			}
			stdout.step("", gActive, "Recounting "+r.Name+" in the background. Follow it with: kild analytics "+r.Name)
			return nil
		},
	}))
	root.AddCommand(an)
}

func printAnalytics(name, rng string, a apiAnalytics) {
	stdout.printf("%s\n", stdout.paint(rBold, name+stdout.dot()+"last "+rng))
	if !a.Enabled {
		stdout.step("", gWarn, "Analytics is off for this project (analytics.enabled). Turn it on with: kild config set analytics.enabled true")
	}
	change := func(now, before float64) string {
		if before == 0 {
			return ""
		}
		return stdout.paint(rDim, fmt.Sprintf(" (%+.0f%%)", (now-before)/before*100))
	}
	t, p := a.Totals, a.Previous
	stdout.printf("  Visitors   %d%s\n", t.Visitors, change(float64(t.Visitors), float64(p.Visitors)))
	stdout.printf("  Requests   %d%s\n", t.Requests, change(float64(t.Requests), float64(p.Requests)))
	stdout.printf("  Latency    p50 %.0f ms, p95 %.0f ms\n", t.P50Ms, t.P95Ms)
	stdout.printf("  Errors     %.1f%% answered 5xx\n", t.ErrorShare*100)
	stdout.printf("  Filtered   %d kept out\n", t.Filtered)
	if a.Recount != nil && a.Recount.State == "running" {
		stdout.step("", gActive, fmt.Sprintf("Recounting: %d of %d hours", a.Recount.Done, a.Recount.Total))
	}
	if a.Status.EmptyAllow {
		stdout.step("", gWarn, "Only allowlisted requests count and the allowlist is empty, so nothing counts. Add entries under Always count, or count everything except the excluded.")
	}
	if a.Status.UnusedASN {
		stdout.step("", gWarn, "ASN rules are set but there is no ASN database, so they match nothing. Set geoip.asn.path to a GeoLite2 or DB-IP ASN database.")
	}
	for _, u := range a.Status.Updates {
		stdout.step("", gWarn, fmt.Sprintf("Preset %s has a newer version (%s, you have %s). Review it in the Analytics tab.", u.ID, u.To, u.From))
	}
	if a.GeoIPFix != "" {
		stdout.printf("  %s\n", stdout.paint(rDim, "Countries: "+a.GeoIPFix))
	}
	for _, sec := range []struct {
		head string
		rows []apiCount
	}{{"PAGE", a.Paths}, {"REFERRER", a.Referrers}, {"COUNTRY", a.Countries}, {"STATUS", a.Statuses}, {"USER AGENT", a.UserAgents}, {"FILTERED BY", a.Filtered}} {
		if len(sec.rows) == 0 {
			continue
		}
		stdout.printf("\n")
		rows := make([][]string, 0, len(sec.rows))
		for _, c := range sec.rows {
			k := c.Key
			if c.Name != "" {
				k = c.Name
			}
			rows = append(rows, []string{k, fmt.Sprint(c.N)})
		}
		table(stdout, []string{sec.head, "REQUESTS"}, rows)
	}
}
