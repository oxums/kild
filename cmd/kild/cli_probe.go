package main

// kild probe: uptime checks from anywhere (D218, D285).
//
//	kild probe http|tcp|dns|cert ...  one check from this machine, no server needed
//	kild probe run                    a long-running probe for a project
//	kild probe list|create|delete     manage a project's probes
//
// Exit codes, for scripts and cron: 0 up, 1 down, 2 bad input or flags,
// 3 the probe token was revoked (run only). Only stdlib, checks and probe
// are linked, so the slim CLI build stays free of server code.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/monitors/checks"
	"github.com/lu2000luk/kild/core/monitors/probe"
)

// Probe exit codes.
const (
	probeUp      = 0
	probeDown    = 1
	probeBad     = 2
	probeRevoked = 3
)

type cliProbe struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Fallback   []string   `json:"fallback"`
	Monitors   []string   `json:"monitors"`
	LastSeenAt *time.Time `json:"lastSeenAt"`
	Reporting  bool       `json:"reporting"`
	Token      string     `json:"token"`
	Command    string     `json:"command"`
}

// probeBadInput prints the problem and exits 2.
func probeBadInput(what, why, fix, cmd string) error {
	_ = report(&cliError{What: what, Why: why, Fix: fix, Cmd: cmd, Code: "usage"})
	return exitCode(probeBad)
}

func init() {
	pc := &cobra.Command{
		Use:   "probe",
		Short: "Uptime checks from this machine: one-shot, or as a probe for a project",
		Long: "One-shot checks (kild probe http|tcp|dns|cert) run here and need no server.\n" +
			"A probe (kild probe run) runs a project's uptime monitors from where it is and reports back, so a check that fails only from Kild's own network is told apart.\n\n" +
			"Exit codes: 0 up, 1 down, 2 bad input, 3 the probe token was revoked (run).",
		Example: `  kild probe http https://example.com --expect 200-299
  kild probe tcp db.example.com:5432
  kild probe tcp mail.example.com:25 --expect 220
  kild probe dns example.com --type MX --want "10 mx.example.com"
  kild probe cert example.com --within 21
  KILD_PROBE_TOKEN=kpr_… kild probe run --server https://kild.example.com`,
	}

	var timeout time.Duration
	var retries int
	var allowLocal bool
	oneShot := func(cmd *cobra.Command, s checks.Spec, usage string) error {
		s.TimeoutMs, s.Retries, s.RetryDelayMs = int(timeout/time.Millisecond), retries, 1000
		if err := checks.Normalize(&s); err != nil {
			return probeBadInput("The check is not valid", upperFirst(err.Error())+".", "For example:", usage)
		}
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
		defer stop()
		r := checks.Run(ctx, s, checks.Options{AllowLocal: allowLocal, Timeout: timeout, DNSTimeout: timeout, UserAgent: userAgent(), LocalHint: "pass --allow-local to check it anyway"})
		if flagJSON {
			if err := printJSON(r); err != nil {
				return err
			}
		} else {
			g := gOK
			if !r.Up {
				g = gFail
			}
			stdout.step(s.Type, g, r.Message)
		}
		if !r.Up {
			return exitCode(probeDown)
		}
		return nil
	}

	var status, keyword, method string
	var maxMs int
	httpC := &cobra.Command{Use: "http <url>", Short: "Fetch a URL; up when the status matches (default 2xx or 3xx)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return oneShot(cmd, checks.Spec{Type: checks.HTTP, URL: args[0], Method: method, ExpectStatus: status, Keyword: keyword, MaxMs: float64(maxMs)},
				"kild probe http https://example.com --expect 200-299")
		}}
	httpC.Flags().StringVar(&status, "expect", "", "status codes that count as up, like 200 or 200-299,301")
	httpC.Flags().StringVar(&keyword, "keyword", "", "text the body must contain")
	httpC.Flags().StringVar(&method, "method", "", "GET (default) or HEAD")
	httpC.Flags().IntVar(&maxMs, "max-ms", 0, "slower than this many ms counts as down (0: no limit)")

	var send, expect string
	tcpC := &cobra.Command{Use: "tcp <host:port>", Short: "Open a TCP connection; optionally send a line and expect a reply", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			host, port, err := splitHostPort(args[0])
			if err != nil {
				return probeBadInput("Which port?", err.Error(), "Give host:port, for example:", "kild probe tcp db.example.com:5432")
			}
			return oneShot(cmd, checks.Spec{Type: checks.TCP, Host: host, Port: port, Send: send, Expect: expect}, "kild probe tcp db.example.com:5432")
		}}
	tcpC.Flags().StringVar(&send, "send", "", `bytes to send after connecting (\n, \r, \t and \xNN escapes)`)
	tcpC.Flags().StringVar(&expect, "expect", "", "text the reply must contain (read until it arrives or the timeout)")

	var rtype, want, resolver string
	dnsC := &cobra.Command{Use: "dns <name>", Short: "Resolve a name; optionally compare it with the records you expect", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return oneShot(cmd, checks.Spec{Type: checks.DNS, Host: args[0], Record: strings.ToUpper(rtype), Expect: want, Resolver: resolver},
				`kild probe dns example.com --type A --want 93.184.215.14`)
		}}
	dnsC.Flags().StringVar(&rtype, "type", "A", "A, AAAA, CNAME, MX, NS or TXT")
	dnsC.Flags().StringVar(&want, "want", "", "a value that must be among the answers (MX: host or \"pref host\"; TXT: contains)")
	dnsC.Flags().StringVar(&resolver, "resolver", "", "ask this server (host or host:port) instead of the system resolver")

	var within int
	certC := &cobra.Command{Use: "cert <host[:port]>", Short: "Check a TLS certificate: valid, trusted, for the name, not expiring soon", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			host, port := args[0], 443
			if strings.Contains(host, ":") {
				h, p, err := splitHostPort(host)
				if err != nil {
					return probeBadInput("Which port?", err.Error(), "Give host or host:port, for example:", "kild probe cert example.com:8443")
				}
				host, port = h, p
			}
			return oneShot(cmd, checks.Spec{Type: checks.Cert, Host: host, Port: port, ExpiresWithinDays: within}, "kild probe cert example.com --within 14")
		}}
	certC.Flags().IntVar(&within, "within", 14, "days before expiry that count as down")

	for _, c := range []*cobra.Command{httpC, tcpC, dnsC, certC} {
		c.Flags().DurationVar(&timeout, "timeout", 10*time.Second, "per attempt")
		c.Flags().IntVar(&retries, "retries", 0, "tries again this many times, 1 s apart, before saying down")
		c.Flags().BoolVar(&allowLocal, "allow-local", false, "allow loopback and link-local addresses")
		pc.AddCommand(c)
	}

	var server, token, dir string
	runC := &cobra.Command{Use: "run", Short: "Run as a probe: fetch the project's checks, run them, report results",
		Long: "Runs until stopped. While the server cannot be reached it keeps the last plan, and after probe.down_after posts once to the probe's fallback webhooks.\n" +
			"The token comes from --token or KILD_PROBE_TOKEN (prefer the variable: flags show in the process list). State lives in --dir, readable only by you.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			token = firstNonEmpty(token, os.Getenv("KILD_PROBE_TOKEN"))
			server = strings.TrimRight(firstNonEmpty(server, os.Getenv("KILD_PROBE_SERVER")), "/")
			if token == "" || !strings.HasPrefix(token, "kpr_") {
				return probeBadInput("No probe token", "kild probe run needs the token shown when the probe was created (kpr_…).", "Create a probe in Monitors › Probes, or with kild probe create, then:", "KILD_PROBE_TOKEN=kpr_… kild probe run --server https://kild.example.com")
			}
			if u, err := url.Parse(server); server == "" || err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
				return probeBadInput("Which server?", "--server (or KILD_PROBE_SERVER) must be the address of your Kild instance.", "For example:", "kild probe run --server https://kild.example.com")
			}
			if dir == "" {
				base, err := os.UserConfigDir()
				if err != nil {
					return probeBadInput("Where to keep state?", err.Error(), "Pass a directory:", "kild probe run --dir ~/.kild-probe")
				}
				id, _, _ := strings.Cut(token, ".")
				dir = filepath.Join(base, "kild", "probes", id)
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
			defer stop()
			r := &probe.Runner{Server: server, Token: token, Dir: dir, Options: checks.Options{AllowLocal: allowLocal, UserAgent: userAgent()},
				Logf: func(f string, a ...any) { stderr.step("probe", gInfo, fmt.Sprintf(f, a...)) }}
			stdout.step("probe", gOK, "running against "+server+stdout.dot()+"state in "+dir+stdout.dot()+"Ctrl-C stops it")
			err := r.Run(ctx)
			var rev *probe.RevokedError
			switch {
			case errors.As(err, &rev):
				_ = report(&cliError{What: "This probe's token no longer works", Why: rev.Detail, Fix: "Give the probe a new token in Monitors › Probes, then start it again with it.", Code: "probe_revoked"})
				return exitCode(probeRevoked)
			case err == nil || errors.Is(err, context.Canceled):
				return nil
			}
			return err
		}}
	runC.Flags().StringVar(&server, "server", "", "your Kild instance, like https://kild.example.com (or KILD_PROBE_SERVER)")
	runC.Flags().StringVar(&token, "token", "", "the probe token, kpr_… (or KILD_PROBE_TOKEN, preferred)")
	runC.Flags().StringVar(&dir, "dir", "", "state directory (default: your config directory, kild/probes/<probe>)")
	runC.Flags().BoolVar(&allowLocal, "allow-local", false, "allow loopback and link-local targets")
	pc.AddCommand(runC)

	projectProbes := func(cmd *cobra.Command) (*scope, string, error) {
		s, err := newScope(cmd)
		if err != nil {
			return nil, "", err
		}
		p, err := s.project(flagStr(cmd, "project"))
		if err != nil {
			return nil, "", err
		}
		return s, "/v1/projects/" + url.PathEscape(p.ID) + "/probes", nil
	}
	findProbe := func(cmd *cobra.Command, s *scope, path, ref string) (cliProbe, error) {
		var out struct{ Items []cliProbe }
		if err := s.c.do(cmd.Context(), http.MethodGet, path, nil, nil, &out); err != nil {
			return cliProbe{}, err
		}
		for _, p := range out.Items {
			if p.ID == ref || strings.EqualFold(p.Name, ref) {
				return p, nil
			}
		}
		return cliProbe{}, &cliError{What: "No probe " + strconv.Quote(ref), Why: "This project has no probe by that name or id.", Fix: "List them with:", Cmd: "kild probe list", Code: "not_found"}
	}

	listC := &cobra.Command{Use: "list", Short: "The project's probes and whether each is reporting", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, path, err := projectProbes(cmd)
			if err != nil {
				return err
			}
			var res struct{ Items []cliProbe }
			if err := s.c.do(cmd.Context(), http.MethodGet, path, nil, nil, &res); err != nil {
				return err
			}
			out := res.Items
			if flagJSON {
				return printJSON(out)
			}
			if len(out) == 0 {
				stdout.step("probes", gInfo, "None yet. Create one: kild probe create eu-west")
			}
			for _, p := range out {
				g, line := gOK, "reporting"
				if !p.Reporting {
					g, line = gWarn, "not reporting"
					if p.LastSeenAt != nil {
						line += ", last seen " + p.LastSeenAt.Local().Format("Jan 2 15:04")
					} else {
						line += ", never started"
					}
				}
				if len(p.Monitors) > 0 {
					line += stdout.dot() + plural(len(p.Monitors), "monitor")
				} else {
					line += stdout.dot() + "every uptime monitor"
				}
				stdout.step(p.Name, g, line)
			}
			return nil
		}}

	var fallback, monitors []string
	createC := &cobra.Command{Use: "create <name>", Short: "Create a probe and print its token, once", Args: cobra.ExactArgs(1),
		Example: `  kild probe create eu-west --fallback https://hooks.slack.com/services/…`,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, path, err := projectProbes(cmd)
			if err != nil {
				return err
			}
			var p cliProbe
			if err := s.c.do(cmd.Context(), http.MethodPost, path, nil, map[string]any{"name": args[0], "fallback": fallback, "monitors": monitors}, &p); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(p)
			}
			stdout.step(p.Name, gOK, "created")
			stdout.step("", gWarn, "Start it where it should check from; the token is shown this once:")
			bigLine(p.Command)
			return nil
		}}
	createC.Flags().StringSliceVar(&fallback, "fallback", nil, "https webhooks the probe posts to when this server stops answering (repeatable)")
	createC.Flags().StringSliceVar(&monitors, "monitor", nil, "monitor ids to run (default: every enabled uptime monitor)")

	deleteC := &cobra.Command{Use: "delete <name>", Short: "Delete a probe; its token stops working at once (asks first)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, path, err := projectProbes(cmd)
			if err != nil {
				return err
			}
			p, err := findProbe(cmd, s, path, args[0])
			if err != nil {
				return err
			}
			ok, err := mustConfirm("Delete probe "+p.Name+"?", "The running probe stops with a message; its results are dropped.", "kild probe delete "+strconv.Quote(p.Name))
			if err != nil || !ok {
				return err
			}
			q := url.Values{"confirm": {p.Name}}
			if err := s.c.do(cmd.Context(), http.MethodDelete, path+"/"+url.PathEscape(p.ID), q, nil, nil); err != nil {
				return err
			}
			stdout.step(p.Name, gOK, "deleted")
			return nil
		}}

	for _, c := range []*cobra.Command{listC, createC, deleteC} {
		c.Flags().StringP("project", "p", "", "project name or id; default: the attached one")
		_ = c.RegisterFlagCompletionFunc("project", completeProjects)
		pc.AddCommand(clientFlags(c))
	}
	root.AddCommand(pc)
}

func splitHostPort(s string) (string, int, error) {
	i := strings.LastIndexByte(s, ':')
	if i <= 0 {
		return "", 0, fmt.Errorf("%q has no port", s)
	}
	p, err := strconv.Atoi(s[i+1:])
	if err != nil || p < 1 || p > 65535 {
		return "", 0, fmt.Errorf("%q is not a port (1 to 65535)", s[i+1:])
	}
	return strings.Trim(s[:i], "[]"), p, nil
}
