package main

// kild share: share links, a private service opened to anyone with the URL
// for a while (core/api ops_share.go, D199).

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type cliShare struct {
	ID            string    `json:"id"`
	EnvironmentID string    `json:"environmentId"`
	ResourceID    string    `json:"resourceId"`
	URL           string    `json:"url"`
	Port          int       `json:"port"`
	ExpiresAt     time.Time `json:"expiresAt"`
	MaxUses       int       `json:"maxUses"`
	Uses          int       `json:"uses"`
	HasPassword   bool      `json:"hasPassword"`
	Note          string    `json:"note"`
	Version       int       `json:"version"`
	Serving       bool      `json:"serving"`
	Live          bool      `json:"live"`
	Service       string    `json:"service"`
}

// parseShareFor reads a lifetime (90m, 1h, 1.5h, 2d) into seconds; "" is 0,
// the server's share.default_lifetime. The server enforces share.max_lifetime.
func parseShareFor(flag, s string) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	d, err := parseDays(s)
	if err != nil || d < time.Minute {
		why := strconv.Quote(s) + " is not a duration."
		if err == nil {
			why = "A share link works for at least a minute."
		}
		return 0, &cliError{What: "Can't read --" + flag, Why: why, Fix: "Use minutes, hours or days, for example:", Cmd: "--" + flag + " 90m  or  --" + flag + " 2d", Code: "usage"}
	}
	return int(d.Round(time.Second) / time.Second), nil
}

// readSecret takes a secret from stdin (one line) or a no-echo prompt.
func readSecret(label, title, stdinFlag, rerun string, fromStdin bool) (string, error) {
	var v string
	switch {
	case fromStdin:
		line, err := bufio.NewReader(io.LimitReader(os.Stdin, 4096)).ReadString('\n')
		if err != nil && line == "" {
			return "", &cliError{What: "Nothing on standard input", Why: "--" + stdinFlag + " was given but stdin was empty.", Fix: "Pipe it in:", Cmd: `echo "$PASSWORD" | ` + rerun + " --" + stdinFlag, Code: "input_required"}
		}
		v = strings.TrimRight(line, "\r\n")
	case interactive():
		if err := ask(label, title, "", &v, true, func(s string) error {
			if s == "" {
				return fmt.Errorf("type a password")
			}
			return nil
		}); err != nil {
			return "", err
		}
	default:
		return "", needInput(title, `--`+stdinFlag+`   (echo "$PASSWORD" | `+rerun+" --"+stdinFlag+")")
	}
	if v == "" {
		return "", &cliError{What: "The password is empty", Why: "Standard input held an empty line.", Fix: "Pipe a non-empty password in.", Code: "usage"}
	}
	return v, nil
}

// bigLine prints a value on its own unwrapped line, easy to select and copy.
func bigLine(v string) {
	stdout.blank()
	stdout.printf("%s   %s\n", stdout.label(""), stdout.paint(rBold, stdout.paint(rAccent, v)))
	stdout.blank()
}

func shareLimits(l cliShare) string {
	now := time.Now()
	s := "expires " + until(l.ExpiresAt, now) + " (" + l.ExpiresAt.Local().Format("Jan 2 15:04") + ")"
	if !now.Before(l.ExpiresAt) {
		s = "expired " + ago(l.ExpiresAt)
	}
	if l.MaxUses > 0 {
		s += stdout.dot() + fmt.Sprintf("%d of %d visitors", l.Uses, l.MaxUses)
	} else {
		s += stdout.dot() + plural(l.Uses, "visitor") + ", no limit"
	}
	if l.HasPassword {
		s += stdout.dot() + "password"
	}
	if l.Port > 0 {
		s += stdout.dot() + "port " + strconv.Itoa(l.Port)
	}
	if l.Note != "" {
		s += stdout.dot() + strconv.Quote(l.Note)
	}
	return s
}

func printShare(l cliShare) {
	g, link := gOK, l.URL
	switch {
	case !l.Live:
		g = gDone
	case !l.Serving:
		g, link = gWarn, link+" (not answering: the service has no deployment on its router yet)"
	}
	name := l.Service
	if name == "" {
		name = l.ResourceID
	}
	stdout.step(name, g, link+stdout.dot()+shareLimits(l)+stdout.dot()+l.ID)
}

// envRefFlags adds --env and --project, read by scope.service and scope.env.
func envRefFlags(c *cobra.Command) {
	c.PersistentFlags().StringP("env", "e", "", "environment: name, project/name or id; default: the attached one")
	c.PersistentFlags().StringP("project", "p", "", "project name or id; default: the attached one")
	_ = c.RegisterFlagCompletionFunc("env", completeEnvs)
	_ = c.RegisterFlagCompletionFunc("project", completeProjects)
}

func init() {
	var port, uses int
	var lifetime, note string
	var askPassword, passwordStdin bool
	shareCmd := &cobra.Command{
		Use:   "share [service]",
		Short: "Open a service to anyone with a link, for a while (share links)",
		Long: "Makes a link on a random host under the automatic domain that works until it expires (share.default_lifetime, at most share.max_lifetime) " +
			"or has let in --uses visitors. Revoke it any time. Needs deploy rights.",
		Example: `  kild share web
  kild share web --for 2d --uses 5 --note "for the client demo"
  kild share api --port 8080 --password
  echo "$PASSWORD" | kild share web --password-stdin
  kild share list
  kild share extend shr_01J… --by 1h
  kild share revoke shr_01J…`,
		Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			secs, err := parseShareFor("for", lifetime)
			if err != nil {
				return err
			}
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, _, r, err := s.service(firstOr(args, ""))
			if err != nil {
				return err
			}
			body := map[string]any{"port": port, "lifetimeSeconds": secs, "maxUses": uses, "note": note}
			if askPassword || passwordStdin {
				pw, err := readSecret("share", "Password visitors type", "password-stdin", "kild share "+r.Name, passwordStdin)
				if err != nil {
					return err
				}
				body["password"] = pw
			}
			var l cliShare
			if err := s.c.do(cmd.Context(), http.MethodPost, "/v1/resources/"+url.PathEscape(r.ID)+"/shares", nil, body, &l); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(l)
			}
			stdout.step("share", gOK, "Anyone with this link can open "+r.Name)
			bigLine(l.URL)
			stdout.step("", gInfo, shareLimits(l))
			if !l.Serving {
				stdout.step("", gWarn, r.Name+" has no deployment on its router yet, so the link answers once it is deployed")
			}
			stdout.note("", "Extend: kild share extend "+l.ID+" --by 1h"+stdout.dot()+"Revoke: kild share revoke "+l.ID)
			return nil
		}}
	f := shareCmd.Flags()
	f.IntVar(&port, "port", 0, "the service port to open (default: its PORT)")
	_ = shareCmd.RegisterFlagCompletionFunc("port", completeServicePorts(true))
	f.StringVar(&lifetime, "for", "", "how long it works: 90m, 1h, 2d (default: share.default_lifetime)")
	f.IntVar(&uses, "uses", 0, "visitors it lets in, one per browser (default: no limit)")
	f.StringVar(&note, "note", "", "who or what it is for (at most 200 characters)")
	f.BoolVar(&askPassword, "password", false, "ask for a password visitors type once (not echoed)")
	f.BoolVar(&passwordStdin, "password-stdin", false, "read that password from standard input")
	envRefFlags(shareCmd)

	list := &cobra.Command{Use: "list [service]", Short: "Share links in the environment (or of one service), newest first", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			var e apiEnv
			q := url.Values{}
			if len(args) == 1 {
				var r treeRes
				if _, e, r, err = s.service(args[0]); err != nil {
					return err
				}
				q.Set("resource", r.ID)
			} else if _, e, err = s.env(""); err != nil {
				return err
			}
			var out []cliShare
			if err := s.c.do(cmd.Context(), http.MethodGet, envPath(e.ID, "/shares"), q, nil, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			if len(out) == 0 {
				stdout.step("share", gInfo, "No share links in "+s.envLabel(e)+". Make one: kild share <service>")
			}
			for _, l := range out {
				printShare(l)
			}
			return nil
		}}

	var by string
	extend := &cobra.Command{Use: "extend <link id>", Short: "Make a link work longer (from now if it already expired)", Example: "  kild share extend shr_01J… --by 1h", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			secs, err := parseShareFor("by", by)
			if err != nil {
				return err
			}
			if secs == 0 {
				return &cliError{What: "How much longer?", Why: "--by is required.", Fix: "For example:", Cmd: "kild share extend " + args[0] + " --by 1h", Code: "usage"}
			}
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var l cliShare
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/shares/"+url.PathEscape(args[0])+"/extend", nil, map[string]any{"bySeconds": secs}, &l); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(l)
			}
			printShare(l)
			return nil
		}}
	extend.Flags().StringVar(&by, "by", "", "time to add: 30m, 1h, 2d (required)")

	revoke := &cobra.Command{Use: "revoke <link id>", Short: "Stop a link at once (asks first; --yes for scripts)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			ok, err := mustConfirm("Revoke "+args[0]+"?", "The link stops working for everyone at once, visitors who opened it included.", "kild share revoke "+args[0])
			if err != nil || !ok {
				return err
			}
			if err := c.do(cmd.Context(), http.MethodDelete, "/v1/shares/"+url.PathEscape(args[0]), url.Values{"confirm": {"true"}}, nil, nil); err != nil {
				return err
			}
			stdout.step(args[0], gOK, "revoked")
			return nil
		}}

	for _, c := range []*cobra.Command{list, extend, revoke} {
		shareCmd.AddCommand(cli(clientFlags(c)))
	}
	root.AddCommand(cli(clientFlags(shareCmd)))
}
