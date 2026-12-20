package main

import (
	"bufio"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// Edge gate commands (D197, D198, D200): the GeoIP databases and the
// challenge provider. Rate limit and challenge rules are router rules: edit
// them in the dashboard or the IaC file.

type geoipDB struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	State   string `json:"state"`
	Done    int64  `json:"done"`
	Total   int64  `json:"total"`
	Version string `json:"version"`
	Latest  string `json:"latest"`
	Size    int64  `json:"size"`
	Path    string `json:"path"`
	Problem *struct {
		What string `json:"what"`
		Why  string `json:"why"`
		Fix  string `json:"fix"`
	} `json:"problem"`
}

type geoipStatus struct {
	Files []struct {
		Setting string    `json:"setting"`
		Path    string    `json:"path"`
		Loaded  bool      `json:"loaded"`
		Type    string    `json:"type"`
		Built   time.Time `json:"built"`
		Error   string    `json:"error"`
	} `json:"files"`
	Databases   []geoipDB `json:"databases"`
	Using       string    `json:"using"`
	Ready       bool      `json:"ready"`
	Problem     string    `json:"problem"`
	AutoUpdate  bool      `json:"autoUpdate"`
	Attribution struct {
		Text string `json:"text"`
		URL  string `json:"url"`
	} `json:"attribution"`
}

func printGeoIP(st geoipStatus) {
	for _, f := range st.Files {
		g, text := gOK, f.Type+" built "+f.Built.Format("2006-01-02")
		if f.Error != "" {
			g, text = gFail, f.Error
		}
		stdout.step("your file", g, f.Path+"  "+stdout.paint(rDim, text+" ("+f.Setting+")"))
	}
	for _, d := range st.Databases {
		g, text := gNone, "not installed. Download with: kild geoip download "+d.ID
		switch d.State {
		case "downloading":
			g, text = gActive, "downloading "+hbytes(d.Done)
			if d.Total > 0 {
				text += " of " + hbytes(d.Total)
			}
		case "installed":
			g, text = gOK, d.Version+", "+hbytes(d.Size)
		case "update":
			g, text = gWarn, d.Version+", "+d.Latest+" is out. Update with: kild geoip download "+d.ID
		case "failed":
			g, text = gFail, "failed"
			if d.Problem != nil {
				text = d.Problem.What + ": " + d.Problem.Why + ". " + d.Problem.Fix
			}
		}
		stdout.step(d.ID, g, d.Name+"  "+text)
	}
	if st.Ready {
		stdout.step("using", gOK, st.Using)
	} else {
		stdout.step("using", gWarn, st.Problem)
	}
	stdout.step("credit", gNone, stdout.paint(rDim, st.Attribution.Text+" ("+st.Attribution.URL+"), CC BY 4.0"))
}

func init() {
	geo := &cobra.Command{
		Use: "geoip", Short: "GeoIP databases for country rules and analytics (admin)",
		Example: `  kild geoip
  kild geoip download country --wait
  kild geoip download --all
  kild geoip check country
  kild geoip remove asn`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var st geoipStatus
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/geoip/status", nil, nil, &st); err != nil {
				return err
			}
			if flagJSON {
				return printJSONValue(st)
			}
			printGeoIP(st)
			return nil
		},
	}
	badDB := func(id string) error {
		return &cliError{What: id + " is not a database Kild can download", Why: "DB-IP Lite comes as country and asn.", Fix: "Pick one:", Cmd: "kild geoip download country", Code: "usage"}
	}
	valid := func(id string) bool { return id == "country" || id == "asn" }

	var all, wait bool
	download := &cobra.Command{
		Use: "download [country|asn]", Short: "Download or update DB-IP Lite (CC BY 4.0)", Args: cobra.MaximumNArgs(1),
		ValidArgs: []string{"country", "asn"},
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			path := "/v1/geoip/download-all"
			switch {
			case all:
			case len(args) == 1 && valid(args[0]):
				path = "/v1/geoip/databases/" + args[0] + "/download"
			case len(args) == 1:
				return badDB(args[0])
			default:
				return &cliError{What: "Which database?", Why: "Give country or asn, or --all.", Fix: "For example:", Cmd: "kild geoip download country", Code: "usage"}
			}
			var st geoipStatus
			if err := c.do(cmd.Context(), http.MethodPost, path, nil, nil, &st); err != nil {
				return err
			}
			for wait {
				busy := false
				for _, d := range st.Databases {
					busy = busy || d.State == "downloading"
				}
				if !busy {
					break
				}
				select {
				case <-cmd.Context().Done():
					return cmd.Context().Err()
				case <-time.After(500 * time.Millisecond):
				}
				if err := c.do(cmd.Context(), http.MethodGet, "/v1/geoip/status", nil, nil, &st); err != nil {
					return err
				}
			}
			if flagJSON {
				return printJSONValue(st)
			}
			printGeoIP(st)
			return nil
		},
	}
	download.Flags().BoolVar(&all, "all", false, "every database that is missing, failed or has an update")
	download.Flags().BoolVar(&wait, "wait", false, "wait until the downloads finish")

	one := func(use, short, method, suffix, confirm string) *cobra.Command {
		return &cobra.Command{
			Use: use + " <country|asn>", Short: short, Args: cobra.ExactArgs(1), ValidArgs: []string{"country", "asn"},
			RunE: func(cmd *cobra.Command, args []string) error {
				if !valid(args[0]) {
					return badDB(args[0])
				}
				c, err := newClient(cmd, true)
				if err != nil {
					return err
				}
				var q url.Values
				if confirm != "" {
					if ok, err := mustConfirm(use, fmt.Sprintf(confirm, args[0]), "kild geoip "+use+" "+args[0]); err != nil || !ok {
						return err
					}
					q = url.Values{"confirm": {"true"}}
				}
				var st geoipStatus
				if err := c.do(cmd.Context(), method, "/v1/geoip/databases/"+args[0]+suffix, q, nil, &st); err != nil {
					return err
				}
				if flagJSON {
					return printJSONValue(st)
				}
				printGeoIP(st)
				return nil
			},
		}
	}
	geo.AddCommand(cli(clientFlags(download)),
		cli(clientFlags(one("check", "Look for a newer month of a downloaded database", http.MethodPost, "/check", ""))),
		cli(clientFlags(one("remove", "Delete a downloaded database", http.MethodDelete, "", "Remove the %s database? Country conditions stop matching until a database is back."))))
	root.AddCommand(cli(clientFlags(geo)))

	// ---- challenge provider ----
	var project, workspace, capURL, siteKey, resource string
	var instance, secretStdin, unlink, test bool
	ch := &cobra.Command{
		Use: "challenge", Short: "The Cap instance that checks visitors on challenged routes",
		Example: `  kild challenge                                   # the linked project's provider
  kild challenge --url http://cap:3000 --site-key 9a1… --secret-stdin < secret.txt
  kild challenge --workspace ws_… --test
  kild challenge --instance --unlink
  kild challenge rotate-keys`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var path string
			switch {
			case instance:
				path = "/v1/instance/challenge-provider"
			case workspace != "":
				path = "/v1/workspaces/" + url.PathEscape(workspace) + "/challenge-provider"
			default:
				pid, err := linkedProject(project)
				if err != nil {
					return err
				}
				project = pid
				path = "/v1/projects/" + url.PathEscape(pid) + "/challenge-provider"
			}
			var v struct {
				Bound     *providerView `json:"bound"`
				Effective *providerView `json:"effective"`
				Down      bool          `json:"unreachable"`
			}
			ctx := cmd.Context()
			secret := ""
			if secretStdin {
				line, err := bufio.NewReader(os.Stdin).ReadString('\n')
				if err != nil && line == "" {
					return &cliError{What: "No secret on standard input", Why: err.Error(), Fix: "Pipe it in:", Cmd: "kild challenge --secret-stdin < secret.txt", Code: "usage"}
				}
				secret = strings.TrimSpace(line)
			}
			switch {
			case unlink:
				if ok, err := mustConfirm("unlink", "Unlink this challenge provider? Challenged routes then use the next scope's provider, or none.", "kild challenge --unlink"); err != nil || !ok {
					return err
				}
				if err := c.do(ctx, http.MethodDelete, path, url.Values{"confirm": {"true"}}, nil, &v); err != nil {
					return err
				}
			case capURL != "" || siteKey != "" || secret != "":
				body := map[string]string{"url": capURL, "siteKey": siteKey, "secret": secret, "resourceId": resource}
				if capURL == "" || siteKey == "" {
					if err := c.do(ctx, http.MethodGet, path, nil, nil, &v); err != nil {
						return err
					}
					if v.Bound == nil {
						return &cliError{What: "--url and --site-key are needed the first time", Why: "Nothing is linked at this scope yet.", Fix: "Give both:", Cmd: "kild challenge --url http://cap:3000 --site-key … --secret-stdin", Code: "usage"}
					}
					body["url"], body["siteKey"] = firstNonEmpty(capURL, v.Bound.URL), firstNonEmpty(siteKey, v.Bound.SiteKey)
				}
				if err := c.do(ctx, http.MethodPut, path, nil, body, &v); err != nil {
					return err
				}
			default:
				if err := c.do(ctx, http.MethodGet, path, nil, nil, &v); err != nil {
					return err
				}
			}
			if test && v.Effective != nil {
				var res struct {
					OK      bool   `json:"ok"`
					Message string `json:"message"`
				}
				body := map[string]string{"url": v.Effective.URL, "siteKey": v.Effective.SiteKey, "project": project, "workspace": workspace}
				if err := c.do(ctx, http.MethodPost, "/v1/challenge-provider/test", nil, body, &res); err != nil {
					return err
				}
				defer func() {
					g := gOK
					if !res.OK {
						g = gFail
					}
					stdout.step("test", g, res.Message)
				}()
			}
			if flagJSON {
				return printJSONValue(v)
			}
			if v.Effective == nil {
				stdout.step("provider", gNone, "No Cap linked: challenged routes follow challenge.on_unreachable. Link one with: kild challenge --url http://cap:3000 --site-key … --secret-stdin")
				return nil
			}
			g, note := gOK, ""
			if v.Down {
				g, note = gWarn, stdout.paint(rDim, "  not answering; Kild skips it for a while")
			}
			from := "set here"
			if v.Bound == nil {
				from = "from the " + v.Effective.Scope.Kind
			}
			stdout.step("provider", g, v.Effective.URL+"  site key "+v.Effective.SiteKey+stdout.paint(rDim, "  ("+from+")")+note)
			return nil
		},
	}
	ch.Flags().StringVar(&project, "project", "", "project id (default: the linked project)")
	ch.Flags().StringVar(&workspace, "workspace", "", "a workspace's provider instead")
	ch.Flags().BoolVar(&instance, "instance", false, "the instance's provider instead (admin)")
	ch.Flags().StringVar(&capURL, "url", "", "Cap's base URL as the Kild server reaches it")
	ch.Flags().StringVar(&siteKey, "site-key", "", "the site key from Cap's dashboard")
	ch.Flags().BoolVar(&secretStdin, "secret-stdin", false, "read the site key's secret from standard input")
	ch.Flags().StringVar(&resource, "resource", "", "the Cap service Kild deployed, if any")
	ch.Flags().BoolVar(&unlink, "unlink", false, "remove the provider at this scope")
	ch.Flags().BoolVar(&test, "test", false, "check that Cap answers and accepts the key and secret")

	rotate := &cobra.Command{
		Use: "rotate-keys", Short: "Make a new clearance signing key (the current one stays valid)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			pid, err := linkedProject(project)
			if err != nil {
				return err
			}
			if ok, err := mustConfirm("rotate", "Rotate the clearance keys? Clearances signed with the key before the current one end now.", "kild challenge rotate-keys"); err != nil || !ok {
				return err
			}
			var out struct {
				KeyID string `json:"keyId"`
			}
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/projects/"+url.PathEscape(pid)+"/gate/rotate-keys", nil, map[string]bool{"confirm": true}, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSONValue(out)
			}
			stdout.step("keys", gOK, "New clearance key "+out.KeyID+"; routers pick it up with the next route update.")
			return nil
		},
	}
	rotate.Flags().StringVar(&project, "project", "", "project id (default: the linked project)")
	ch.AddCommand(cli(clientFlags(rotate)))
	root.AddCommand(cli(clientFlags(ch)))
}

type providerView struct {
	URL     string `json:"url"`
	SiteKey string `json:"siteKey"`
	Scope   struct {
		Kind string `json:"kind"`
	} `json:"scope"`
}
