package main

// kild dns zones | records | drift | plan | apply | repair | manual | use:
// the CLI side of DNS providers (core/api/ops_dns.go, D201). Connect a
// provider with kild components add dns/cloudflare (or dns/route53,
// dns/hetzner, dns/digitalocean, dns/rfc2136).

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"
)

type dnsRec struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Data    string `json:"data"`
	TTL     uint32 `json:"ttl"`
	Proxied bool   `json:"proxied"`
	Managed bool   `json:"managed"`
	Host    string `json:"host"`
}

type dnsZone struct {
	Instance     string `json:"instance"`
	InstanceName string `json:"instanceName"`
	Component    string `json:"component"`
	Zone         string `json:"zone"`
}

type dnsStatus struct {
	Host        string   `json:"host"`
	Zone        *dnsZone `json:"zone"`
	Mode        string   `json:"mode"`
	State       string   `json:"state"`
	Message     string   `json:"message"`
	Records     []dnsRec `json:"records"`
	Fallback    []dnsRec `json:"fallback"`
	Found       []dnsRec `json:"found"`
	Notes       []string `json:"notes"`
	CAA         string   `json:"caa"`
	Created     bool     `json:"created"`
	Visible     bool     `json:"visible"`
	VisibleNote string   `json:"visibleNote"`
	Certificate bool     `json:"certificate"`
}

func printDNSStatus(st dnsStatus) {
	where := "no connected zone"
	if st.Zone != nil {
		where = st.Zone.Zone + " at " + st.Zone.InstanceName
	}
	g := gOK
	switch st.State {
	case "pending":
		g = gActive
	case "conflict", "drift", "error", "ambiguous":
		g = gWarn
	case "none", "manual":
		g = gNone
	}
	stdout.step(st.Host, g, st.State+stdout.paint(rDim, stdout.dot()+where))
	if st.Message != "" {
		stdout.printf("  %s\n", st.Message)
	}
	if st.CAA != "" {
		stdout.step("caa", gWarn, st.CAA)
	}
	recs, title := st.Records, "Kild writes"
	if st.Mode != "auto" {
		recs, title = st.Fallback, "Add by hand"
	}
	if len(recs) > 0 {
		stdout.printf("  %s\n", stdout.paint(rDim, title+":"))
		rows := [][]string{}
		for _, r := range recs {
			rows = append(rows, []string{r.Name, r.Type, r.Data})
		}
		table(stdout, []string{"NAME", "TYPE", "DATA"}, rows)
	}
	for _, n := range st.Notes {
		stdout.step("note", gNone, n)
	}
	if st.Mode == "auto" && st.State != "none" {
		mark := func(b bool) glyph {
			if b {
				return gDone
			}
			return gInfo
		}
		stdout.step("created", mark(st.Created), "records at the provider")
		stdout.step("visible", mark(st.Visible), strings.TrimSpace("public DNS answers "+st.VisibleNote))
		stdout.step("certificate", mark(st.Certificate), "certificate issued")
	}
}

func init() {
	d := &cobra.Command{
		Use:   "dns",
		Short: "DNS providers: the records Kild keeps for custom domains",
		Long: "With a DNS provider connected (kild components add dns/cloudflare, dns/route53, dns/hetzner, dns/digitalocean or dns/rfc2136), " +
			"Kild creates and repairs the records of custom domains in its zones, gets wildcard certificates through DNS-01, " +
			"and can keep automatic domains in your own zone (domains.auto.zone).",
		Example: `  kild dns zones
  kild dns plan shop.example.com
  kild dns apply shop.example.com
  kild dns repair shop.example.com
  kild dns drift`,
		Args: cobra.NoArgs,
	}

	var fresh bool
	zones := &cobra.Command{
		Use: "zones", Short: "The zones every connected DNS provider reaches", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var out struct {
				Zones  []dnsZone `json:"zones"`
				Errors []struct {
					InstanceName string `json:"instanceName"`
					Component    string `json:"component"`
					Error        string `json:"error"`
				} `json:"errors"`
			}
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/dns/zones", url.Values{"fresh": {fmt.Sprint(fresh)}}, nil, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSONValue(out)
			}
			if len(out.Zones)+len(out.Errors) == 0 {
				stdout.step("dns", gNone, "No DNS provider connected. Connect one: kild components add dns/cloudflare")
			}
			rows := [][]string{}
			for _, z := range out.Zones {
				rows = append(rows, []string{z.Zone, z.InstanceName, z.Component, z.Instance})
			}
			if len(rows) > 0 {
				table(stdout, []string{"ZONE", "PROVIDER", "COMPONENT", "INSTANCE"}, rows)
			}
			for _, e := range out.Errors {
				stdout.step(e.InstanceName, gFail, e.Error)
			}
			return nil
		},
	}
	zones.Flags().BoolVar(&fresh, "fresh", false, "ask the providers now instead of the cached list")

	records := &cobra.Command{
		Use: "records <domain>", Short: "Every record of the zone that holds a domain, marking Kild's", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var out struct {
				Zone    dnsZone  `json:"zone"`
				Records []dnsRec `json:"records"`
			}
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/dns/records", url.Values{"domain": {args[0]}}, nil, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSONValue(out)
			}
			rows := [][]string{}
			for _, r := range out.Records {
				who := ""
				if r.Managed {
					who = "kild: " + r.Host
				}
				rows = append(rows, []string{r.Name, r.Type, r.Data, fmt.Sprint(r.TTL), who})
			}
			stdout.step(out.Zone.Zone, gOK, out.Zone.InstanceName+stdout.paint(rDim, stdout.dot()+fmt.Sprintf("%d records", len(rows))))
			table(stdout, []string{"NAME", "TYPE", "DATA", "TTL", "MANAGED"}, rows)
			return nil
		},
	}

	drift := &cobra.Command{
		Use: "drift", Short: "Records in the way, changed by hand, or waiting to be deleted", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var out struct {
				Items []struct {
					Host    string `json:"host"`
					Zone    string `json:"zone"`
					State   string `json:"state"`
					Message string `json:"message"`
				} `json:"items"`
			}
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/dns/drift", nil, nil, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSONValue(out)
			}
			if len(out.Items) == 0 {
				stdout.step("dns", gOK, "Every record Kild manages is as it should be.")
			}
			for _, it := range out.Items {
				stdout.step(it.Host, gWarn, it.State+stdout.paint(rDim, stdout.dot()+it.Zone))
				if it.Message != "" {
					stdout.printf("  %s\n", it.Message)
				}
			}
			return nil
		},
	}

	var env, target string
	var probe bool
	plan := &cobra.Command{
		Use: "plan <domain>", Short: "Show a domain's records, their state and the three steps; writes nothing", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var st dnsStatus
			body := map[string]any{"environmentId": env, "target": target, "probe": probe}
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/domains/"+url.PathEscape(args[0])+"/dns/plan", nil, body, &st); err != nil {
				return err
			}
			if flagJSON {
				return printJSONValue(st)
			}
			printDNSStatus(st)
			return nil
		},
	}
	plan.Flags().StringVar(&env, "environment", "", "for a domain not applied yet: the environment id it is being added in")
	plan.Flags().StringVar(&target, "target", "", "for a domain not applied yet: the generated domain it will point at")
	plan.Flags().BoolVar(&probe, "check", true, "also check public DNS and the certificate")

	post := func(use, short, verb string, ask func(domain string) error) *cobra.Command {
		return &cobra.Command{
			Use: use + " <domain>", Short: short, Args: cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				c, err := newClient(cmd, true)
				if err != nil {
					return err
				}
				if ask != nil {
					if err := ask(args[0]); err != nil {
						return err
					}
				}
				var st dnsStatus
				if err := c.do(cmd.Context(), http.MethodPost, "/v1/domains/"+url.PathEscape(args[0])+"/dns/"+verb, nil, nil, &st); err != nil {
					return err
				}
				if flagJSON {
					return printJSONValue(st)
				}
				printDNSStatus(st)
				return nil
			},
		}
	}
	apply := post("apply", "Create a domain's records now (turns \"Create the records for me\" on)", "apply", nil)
	repair := post("repair", "Put Kild's records back over changes made by hand", "repair", func(domain string) error {
		ok, err := confirm("repair", "Overwrite the hand-changed records of "+domain+" with Kild's?", false)
		if err == nil && !ok {
			err = &cliError{What: "Repair not confirmed", Why: "Repair overwrites records someone changed at the DNS provider.", Fix: "Run it again and confirm, or pass --yes:", Cmd: "kild dns repair " + domain + " --yes", Code: "confirmation_required"}
		}
		return err
	})
	manual := post("manual", "Manage a domain's records by hand: Kild stops changing them", "manual", nil)

	use := &cobra.Command{
		Use: "use <zone> <instance>", Short: "Pick which provider writes a zone two of them hold", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			if err := c.do(cmd.Context(), http.MethodPut, "/v1/dns/zones/"+url.PathEscape(args[0])+"/provider", nil, map[string]string{"instance": args[1]}, nil); err != nil {
				return err
			}
			stdout.step(args[0], gDone, "Records of "+args[0]+" now go through "+args[1]+".")
			return nil
		},
	}
	for _, sub := range []*cobra.Command{zones, records, drift, plan, apply, repair, manual, use} {
		d.AddCommand(cli(clientFlags(sub)))
	}
	root.AddCommand(cli(clientFlags(d)))
}
