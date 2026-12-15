package main

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/router/edge"
)

// Router commands (P2b, core/router): maintenance mode, uploaded
// certificates and "try a request" against a service's router rules. Rules
// themselves are service config: edit them in the dashboard or the IaC file.

type apiMaintenance struct {
	router.Maintenance
	Active          bool   `json:"active"`
	TeamBypass      bool   `json:"teamBypass"`
	TeamDefault     bool   `json:"teamDefault"`
	TeamDefaultFrom string `json:"teamDefaultFrom"`
}

// openBrowser opens u in the default browser.
func openBrowser(u string) error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", u).Start()
	case "darwin":
		return exec.Command("open", u).Start()
	default:
		return exec.Command("xdg-open", u).Start()
	}
}

func init() {
	var on, off bool
	var until, bypass, message, team string
	maint := &cobra.Command{
		Use:   "maintenance [service]",
		Short: "Show or switch a service's maintenance mode",
		Example: `  kild maintenance web
  kild maintenance web --on --until 2h --bypass 203.0.113.7 --message "Database upgrade"
  kild maintenance web --allow-team          # team members get through (kild maintenance open web)
  kild maintenance web --allow-team=inherit  # back to router.maintenance.allow_team
  kild maintenance web --off`,
		Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := resolveService(cmd, first(args))
			if err != nil {
				return err
			}
			var cur apiMaintenance
			if err := s.c.do(cmd.Context(), http.MethodGet, resPath(s, "/maintenance"), nil, nil, &cur); err != nil {
				return err
			}
			if on || off || team != "" {
				m := cur.Maintenance
				m.Enabled = on || !off && m.Enabled
				switch team {
				case "":
				case "on", "true":
					m.AllowTeam = &[]bool{true}[0]
				case "off", "false":
					m.AllowTeam = &[]bool{false}[0]
				case "inherit":
					m.AllowTeam = nil
				default:
					return &cliError{What: "--allow-team=" + team + " is not on, off or inherit", Why: "It says whether people with access to the service get past the maintenance page.",
						Fix: "Pick one:", Cmd: "kild maintenance " + s.name + " --allow-team=on", Code: "usage"}
				}
				if on {
					m.StartsAt = nil
					if until != "" {
						d, err := time.ParseDuration(until)
						if err != nil || d <= 0 {
							return &cliError{What: "--until " + until + " is not a duration", Why: "It is how long maintenance lasts from now.", Fix: "Write it like 30m or 2h:", Cmd: "kild maintenance " + s.name + " --on --until 2h", Code: "usage"}
						}
						end := time.Now().Add(d)
						m.EndsAt = &end
					}
					if bypass != "" {
						m.Bypass = strings.Split(bypass, ",")
					}
					if message != "" {
						m.Message = message
					}
					if ok, err := mustConfirm("start", fmt.Sprintf("Put %s into maintenance? Visitors outside the bypass list get the maintenance page (503).", s.name), "kild maintenance "+s.name+" --on"); err != nil || !ok {
						return err
					}
				}
				body := map[string]any{"enabled": m.Enabled, "startsAt": m.StartsAt, "endsAt": m.EndsAt, "bypass": m.Bypass, "retryAfter": m.RetryAfter, "message": m.Message, "allowTeam": m.AllowTeam, "confirm": true}
				if err := s.c.do(cmd.Context(), http.MethodPut, resPath(s, "/maintenance"), nil, body, &cur); err != nil {
					return err
				}
			}
			if flagJSON {
				return printJSONValue(cur)
			}
			switch {
			case cur.Active:
				end := ""
				if cur.EndsAt != nil {
					end = " until " + cur.EndsAt.Local().Format("Jan 2 15:04")
				}
				stdout.step("maintenance", gWarn, s.name+" is in maintenance"+end+". Switch it off with: kild maintenance "+s.name+" --off")
				if cur.TeamBypass {
					stdout.step("maintenance", gInfo, "Team members get through. Open it as one with: kild maintenance open "+s.name)
				}
			case cur.Enabled:
				stdout.step("maintenance", gInfo, s.name+" has maintenance scheduled from "+cur.StartsAt.Local().Format("Jan 2 15:04"))
			default:
				stdout.step("maintenance", gOK, s.name+" is serving normally")
			}
			return nil
		},
	}
	maint.Flags().BoolVar(&on, "on", false, "switch maintenance on now")
	maint.Flags().BoolVar(&off, "off", false, "switch maintenance off")
	maint.Flags().StringVar(&until, "until", "", "with --on: end after this long (e.g. 2h)")
	maint.Flags().StringVar(&bypass, "bypass", "", "with --on: addresses or ranges that still reach the app, comma-separated")
	maint.Flags().StringVar(&message, "message", "", "with --on: why (activity feed and notifications)")
	maint.Flags().StringVar(&team, "allow-team", "", "team members get through: on, off or inherit (router.maintenance.allow_team)")
	maint.Flags().Lookup("allow-team").NoOptDefVal = "on"
	maint.MarkFlagsMutuallyExclusive("on", "off")

	var printOnly bool
	var path string
	open := &cobra.Command{
		Use:   "open [service]",
		Short: "Open a service in maintenance as a team member",
		Long: "Gets a link past the maintenance page (POST /v1/resources/{id}/maintenance/bypass-link) and opens it in your browser, which then\n" +
			"keeps getting through for router.maintenance.bypass_ttl. Anyone holding the link gets through until maintenance is switched off.",
		Example: `  kild maintenance open web
  kild maintenance open web --path /admin --print`,
		Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := resolveService(cmd, first(args))
			if err != nil {
				return err
			}
			var link struct {
				URL       string    `json:"url"`
				ExpiresAt time.Time `json:"expiresAt"`
			}
			if err := s.c.do(cmd.Context(), http.MethodPost, resPath(s, "/maintenance/bypass-link"), url.Values{"path": {path}}, nil, &link); err != nil {
				return err
			}
			if flagJSON {
				return printJSONValue(link)
			}
			if !printOnly && openBrowser(link.URL) == nil {
				stdout.step("maintenance", gOK, "Opened "+s.name+" as a team member; this browser gets through until "+link.ExpiresAt.Local().Format("Jan 2 15:04"))
				return nil
			}
			fmt.Println(link.URL)
			return nil
		},
	}
	open.Flags().BoolVar(&printOnly, "print", false, "print the link instead of opening it")
	open.Flags().StringVar(&path, "path", "/", "where to land, e.g. /admin")
	maint.AddCommand(cli(clientFlags(open)))
	root.AddCommand(cli(clientFlags(maint)))

	var tryMethod, tryIP string
	var tryHeaders []string
	try := &cobra.Command{
		Use:   "try <url> [service]",
		Short: "Try a request against a service's router rules",
		Example: `  kild router try /admin web
  kild router try "https://app.example.com/blog/x?y=1" web -H "Cookie: a=b" --ip 203.0.113.7`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := resolveService(cmd, first(args[1:]))
			if err != nil {
				return err
			}
			req := router.Request{Method: tryMethod, URL: args[0], IP: tryIP, Headers: map[string]string{}}
			for _, h := range tryHeaders {
				k, v, ok := strings.Cut(h, ":")
				if !ok {
					return &cliError{What: "-H " + h + " is not a header", Why: "Headers are Name: value.", Fix: "For example:", Cmd: `kild router try / -H "Cookie: a=b"`, Code: "usage"}
				}
				req.Headers[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
			var out struct {
				Valid  bool           `json:"valid"`
				Errors []router.Error `json:"errors"`
				Result *router.Result `json:"result"`
			}
			if err := s.c.do(cmd.Context(), http.MethodPost, resPath(s, "/router/try"), nil, map[string]any{"request": req}, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSONValue(out)
			}
			if !out.Valid {
				for _, e := range out.Errors {
					stdout.step("rules", gFail, e.Error())
				}
				return nil
			}
			r := out.Result
			for _, st := range r.Steps {
				g := gNone
				if st.Matched {
					g = gOK
				}
				stdout.step(st.RuleID, g, firstNonEmpty(st.Effect, map[bool]string{true: "skipped", false: "no match"}[st.Skipped])+stdout.paint(rDim, " "+strings.Join(st.Why, "  ")))
			}
			switch r.Outcome {
			case "service":
				stdout.step("result", gDone, "reaches the service as "+r.Path)
			case "redirect":
				stdout.step("result", gInfo, fmt.Sprintf("%d redirect to %s", r.Status, r.Location))
			default:
				stdout.step("result", gWarn, fmt.Sprintf("%s %d by rule %s", r.Outcome, r.Status, r.DecidedBy))
			}
			return nil
		},
	}
	try.Flags().StringVarP(&tryMethod, "method", "X", "GET", "request method")
	try.Flags().StringArrayVarP(&tryHeaders, "header", "H", nil, "request header (Name: value), repeatable")
	try.Flags().StringVar(&tryIP, "ip", "", "client address")
	rt := &cobra.Command{Use: "router", Short: "Router rules of a service (edit them in the dashboard or the IaC file)"}
	rt.AddCommand(cli(clientFlags(try)))
	root.AddCommand(rt)

	// ---- certificates ----
	var project, name, certFile, keyFile, keyType string
	certs := &cobra.Command{
		Use: "certs", Short: "A project's uploaded TLS certificates",
		Example: `  kild certs
  kild certs upload --cert fullchain.pem --key key.pem
  kild certs request app.example.com www.example.com > app.csr
  kild certs upload --replace cert_… --cert issued.pem
  kild certs delete cert_…`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			pid, err := linkedProject(project)
			if err != nil {
				return err
			}
			var list []edge.Certificate
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/projects/"+url.PathEscape(pid)+"/certificates", nil, nil, &list); err != nil {
				return err
			}
			if flagJSON {
				return printJSONValue(list)
			}
			if len(list) == 0 {
				stdout.step("certs", gNone, "No uploaded certificates: domains use automatic ones. Upload with: kild certs upload --cert fullchain.pem --key key.pem")
			}
			for _, x := range list {
				left := time.Until(x.NotAfter).Hours() / 24
				g, state := gOK, fmt.Sprintf("%.0f days left", left)
				switch {
				case x.Pending:
					g, state = gActive, "waiting for the issued certificate"
				case left < 0:
					g, state = gFail, "expired"
				case left < 30:
					g = gWarn
				}
				stdout.step(x.ID, g, fmt.Sprintf("%s  %s  %s", x.Name, state, stdout.paint(rDim, strings.Join(x.Hosts, ", "))))
			}
			return nil
		},
	}
	certs.PersistentFlags().StringVar(&project, "project", "", "project id (default: the linked project)")

	var replace string
	upload := &cobra.Command{
		Use: "upload", Short: "Upload a certificate chain and key (or complete a signing request with --replace)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			read := func(flag, path string) (string, error) {
				if path == "" {
					return "", nil
				}
				b, err := os.ReadFile(path)
				if err != nil {
					return "", &cliError{What: "Can't read " + path, Why: err.Error(), Fix: "Check the path passed to --" + flag + ".", Code: "usage"}
				}
				return string(b), nil
			}
			cert, err := read("cert", certFile)
			if err != nil {
				return err
			}
			key, err := read("key", keyFile)
			if err != nil {
				return err
			}
			if cert == "" {
				return &cliError{What: "No certificate given", Why: "upload needs the PEM chain, your certificate first.", Fix: "Pass it with --cert:", Cmd: "kild certs upload --cert fullchain.pem --key key.pem", Code: "usage"}
			}
			body := map[string]string{"name": name, "certificate": cert, "privateKey": key}
			var out edge.Certificate
			if replace != "" {
				err = c.do(cmd.Context(), http.MethodPut, "/v1/certificates/"+url.PathEscape(replace), nil, body, &out)
			} else {
				pid, perr := linkedProject(project)
				if perr != nil {
					return perr
				}
				err = c.do(cmd.Context(), http.MethodPost, "/v1/projects/"+url.PathEscape(pid)+"/certificates", nil, body, &out)
			}
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSONValue(out)
			}
			stdout.step("certs", gDone, fmt.Sprintf("Saved %s (%s) for %s, valid until %s", out.Name, out.ID, strings.Join(out.Hosts, ", "), out.NotAfter.Local().Format("Jan 2 2006")))
			for _, w := range out.Warnings {
				stdout.step("certs", gWarn, w)
			}
			return nil
		},
	}
	upload.Flags().StringVar(&certFile, "cert", "", "PEM file: your certificate, then the intermediates")
	upload.Flags().StringVar(&keyFile, "key", "", "PEM file: the private key (not with a signing request made in Kild)")
	upload.Flags().StringVar(&name, "name", "", "display name (default: the first host)")
	upload.Flags().StringVar(&replace, "replace", "", "certificate id to renew, or a signing request to complete")

	request := &cobra.Command{
		Use: "request <host>...", Short: "Generate a signing request; Kild keeps the key. Prints the CSR", Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			pid, err := linkedProject(project)
			if err != nil {
				return err
			}
			var out edge.Certificate
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/projects/"+url.PathEscape(pid)+"/certificates/requests", nil,
				map[string]any{"hosts": args, "keyType": keyType, "name": name}, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSONValue(out)
			}
			fmt.Print(out.CSR)
			stderr.step("certs", gDone, "Give this request to your CA, then: kild certs upload --replace "+out.ID+" --cert issued.pem")
			return nil
		},
	}
	request.Flags().StringVar(&keyType, "key-type", "ecdsa", "ecdsa (P-256) or rsa (2048)")
	request.Flags().StringVar(&name, "name", "", "display name")

	del := &cobra.Command{
		Use: "delete <certificate>", Short: "Delete a certificate (its key is destroyed)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			if ok, err := mustConfirm("delete", "Delete certificate "+args[0]+"? Its key is destroyed and its domains go back to automatic certificates.", "kild certs delete "+args[0]); err != nil || !ok {
				return err
			}
			if err := c.do(cmd.Context(), http.MethodDelete, "/v1/certificates/"+url.PathEscape(args[0]), url.Values{"confirm": {"true"}}, nil, nil); err != nil {
				return err
			}
			stdout.step("certs", gDone, "Deleted "+args[0])
			return nil
		},
	}
	certs.AddCommand(cli(clientFlags(upload)), cli(clientFlags(request)), cli(clientFlags(del)))
	root.AddCommand(cli(clientFlags(certs)))
}
