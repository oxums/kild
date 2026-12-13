package main

// kild notifications: the in-app inbox, notification channels (personal and
// project), preferences, custom notifications and the SMTP check
// (core/notify, core/api/ops_notify.go).

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/notify"
)

func severityGlyph(s notify.Severity) glyph {
	switch s {
	case notify.Critical:
		return gFail
	case notify.Warning:
		return gWarn
	}
	return gInfo
}

// channelBase is the API path of personal channels, or of a project's (project "." = the linked one).
func channelBase(project string) (string, error) {
	if project == "" {
		return "/v1/me/notification-channels", nil
	}
	if project == "." {
		l, err := findLink(".")
		if err != nil {
			return "", err
		}
		if l == nil {
			return "", errNotLinked
		}
		project = l.ProjectID
	}
	return "/v1/projects/" + url.PathEscape(project) + "/notification-channels", nil
}

func resolveChannel(cmd *cobra.Command, project, arg string) (*apiClient, string, *notify.NotificationChannel, error) {
	c, err := newClient(cmd, true)
	if err != nil {
		return nil, "", nil, err
	}
	base, err := channelBase(project)
	if err != nil {
		return nil, "", nil, err
	}
	var list []notify.NotificationChannel
	if err := c.do(cmd.Context(), http.MethodGet, base, nil, nil, &list); err != nil {
		return nil, "", nil, err
	}
	ch, err := match("channel", arg, list, func(x notify.NotificationChannel) string { return x.ID }, func(x notify.NotificationChannel) string { return x.Name })
	return c, base, &ch, err
}

func printChannel(t *tw, c notify.NotificationChannel) {
	g, state := gOK, "healthy"
	switch {
	case !c.Enabled:
		g, state = gCancel, "disabled"
	case c.Failures > 0:
		g, state = gFail, fmt.Sprintf("%d failed in a row", c.Failures)
	case c.LastSuccessAt == nil:
		g, state = gInfo, "not used yet"
	}
	target := c.URL
	if c.Type == notify.TypeEmail {
		target = strings.Join(c.Emails, ", ")
		if target == "" {
			target = "your email address"
		}
	}
	t.step("", g, t.paint(rBold, c.Name)+t.paint(rDim, t.dot()+c.Type+t.dot()+c.ID))
	if target != "" {
		t.step("", gNone, target)
	}
	facts := []string{strings.Join(c.Events, ","), string(c.MinSeverity) + "+"}
	if len(c.ProjectIDs) > 0 {
		facts = append(facts, "projects "+strings.Join(c.ProjectIDs, ","))
	}
	if len(c.EnvironmentIDs) > 0 {
		facts = append(facts, "environments "+strings.Join(c.EnvironmentIDs, ","))
	}
	t.step("", gNone, t.paint(rDim, strings.Join(facts, t.dot())+t.dot()+state))
	if c.LastError != "" && c.Failures > 0 {
		t.step("", gNone, t.paint(rRed, c.LastError))
	}
}

func printTest(name string, r notify.ChannelTestResult) error {
	if flagJSON {
		return printJSON(r)
	}
	if r.OK {
		stdout.step("test", gOK, r.Message+stdout.paint(rDim, fmt.Sprintf("%s%dms", stdout.dot(), r.DurationMs)))
		return nil
	}
	return &cliError{What: "The test to " + name + " failed", Why: r.Message, Fix: r.Fix, Code: "test_failed"}
}

func init() {
	n := &cobra.Command{
		Use:     "notifications",
		Aliases: []string{"notification", "notify", "inbox"},
		Short:   "Your inbox, notification channels (email, Slack, Discord, webhooks) and custom notifications",
		Long: `Kild tells people about deployments, crashes, alerts, previews and updates: in the
dashboard's inbox, and through channels. Personal channels are your own rules
("email me critical alerts in these projects"); project channels are the team's
("post every failed deployment to #ops"). Muted events and quiet hours are set in
the dashboard (Notifications › Settings) or with the API.`,
		Example: `  kild notifications                         # your inbox, newest first
  kild notifications read --all
  kild notifications channels add --name me --type email --min-severity critical
  kild notifications channels add --project . --name ops --type slack --url https://hooks.slack.com/services/… --events 'deployment.*,alert.*'
  kild notifications channels test ops --project .
  kild notifications send --title "Nightly import done" --field rows=1200
  kild notifications smtp-test --to me@example.com   # admins: check notify.smtp.*`,
		Args: cobra.NoArgs,
	}

	var unread bool
	var limit int
	list := &cobra.Command{Use: "list", Short: "Your inbox, newest first", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			q := url.Values{"limit": {fmt.Sprint(limit)}}
			if unread {
				q.Set("unread", "true")
			}
			var page notify.InboxPage
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/me/notifications", q, nil, &page); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(page)
			}
			if len(page.Items) == 0 {
				stdout.step("inbox", gOK, "You're all caught up.")
				return nil
			}
			stdout.step("inbox", gInfo, fmt.Sprintf("%d unread", page.Unread))
			for _, it := range page.Items {
				title := it.Title
				if !it.Read {
					title = stdout.paint(rBold, title)
				}
				stdout.step("", severityGlyph(it.Severity), title+stdout.paint(rDim, stdout.dot()+it.Event+stdout.dot()+ago(it.CreatedAt)+stdout.dot()+it.ID))
				if it.Body != "" {
					stdout.step("", gNone, stdout.paint(rDim, truncate(strings.ReplaceAll(it.Body, "\n", " "), 120)))
				}
			}
			if page.Next != "" {
				stdout.step("", gNone, stdout.paint(rDim, "More: --limit "+fmt.Sprint(limit*2)))
			}
			return nil
		}}
	list.Flags().BoolVar(&unread, "unread", false, "only unread entries")
	list.Flags().IntVar(&limit, "limit", 20, "how many")
	n.Flags().AddFlagSet(list.Flags())
	n.RunE = list.RunE

	var all, markUnread bool
	read := &cobra.Command{Use: "read [id…]", Short: "Mark entries read (or --unread), or --all", Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var out struct {
				Unread int `json:"unread"`
			}
			switch {
			case all:
				err = c.do(cmd.Context(), http.MethodPost, "/v1/me/notifications/read-all", nil, struct{}{}, &out)
			case len(args) == 0:
				return &cliError{What: "Nothing to mark", Why: "Give entry ids (from kild notifications) or --all.", Cmd: "kild notifications read --all", Code: "usage"}
			default:
				err = c.do(cmd.Context(), http.MethodPost, "/v1/me/notifications/read", nil, map[string]any{"ids": args, "read": !markUnread}, &out)
			}
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			stdout.step("inbox", gOK, fmt.Sprintf("%d unread", out.Unread))
			return nil
		}}
	read.Flags().BoolVar(&all, "all", false, "mark everything read")
	read.Flags().BoolVar(&markUnread, "unread", false, "mark the given entries unread instead")

	del := &cobra.Command{Use: "delete <id…>", Aliases: []string{"rm"}, Short: "Delete inbox entries", Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var out struct {
				Unread int `json:"unread"`
			}
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/me/notifications/delete", nil, map[string]any{"ids": args}, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			stdout.step("inbox", gOK, fmt.Sprintf("Deleted%s%d unread", stdout.dot(), out.Unread))
			return nil
		}}

	clearCmd := &cobra.Command{Use: "clear", Short: "Delete every read entry", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var out struct {
				Deleted int `json:"deleted"`
			}
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/me/notifications/clear-read", nil, struct{}{}, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			stdout.step("inbox", gOK, "Deleted "+plural(out.Deleted, "read entry"))
			return nil
		}}

	events := &cobra.Command{Use: "events", Short: "Events channels can subscribe to", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var types []notify.EventType
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/notifications/events", nil, nil, &types); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(types)
			}
			group := ""
			for _, t := range types {
				if t.Group != group {
					group = t.Group
					stdout.step("", gActive, stdout.paint(rBold, group)+stdout.paint(rDim, stdout.dot()+strings.SplitN(t.Name, ".", 2)[0]+".*"))
				}
				stdout.step("", severityGlyph(t.Severity), fmt.Sprintf("%-26s %s", t.Name, stdout.paint(rDim, t.Description)))
			}
			return nil
		}}

	var sendIn struct {
		project, event, severity, title, body, link, env, dedup string
		fields                                                  []string
	}
	send := &cobra.Command{Use: "send", Short: "Send a notification to a project's channels and people", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			pid, err := webhookProject(sendIn.project)
			if err != nil {
				return err
			}
			body := map[string]any{"title": sendIn.title}
			for k, v := range map[string]string{"event": sendIn.event, "severity": sendIn.severity, "body": sendIn.body, "link": sendIn.link, "environmentId": sendIn.env, "dedupKey": sendIn.dedup} {
				if v != "" {
					body[k] = v
				}
			}
			if len(sendIn.fields) > 0 {
				f := map[string]string{}
				for _, kv := range sendIn.fields {
					k, v, ok := strings.Cut(kv, "=")
					if !ok {
						return &cliError{What: "Bad --field " + kv, Why: "Fields are key=value.", Cmd: "--field rows=1200", Code: "usage"}
					}
					f[k] = v
				}
				body["fields"] = f
			}
			var out struct {
				Deduped bool `json:"deduped"`
			}
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/projects/"+url.PathEscape(pid)+"/notifications", nil, body, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			if out.Deduped {
				stdout.step("send", gInfo, "Not sent: the same --dedup-key was sent within notify.dedup_window")
				return nil
			}
			stdout.step("send", gOK, "Sent "+stdout.paint(rBold, sendIn.title))
			return nil
		}}
	sf := send.Flags()
	sf.StringVar(&sendIn.project, "project", "", "project id (default: the linked project)")
	sf.StringVar(&sendIn.title, "title", "", "one line (required)")
	sf.StringVar(&sendIn.body, "body", "", "more text")
	sf.StringVar(&sendIn.severity, "severity", "", "info, warning or critical (default: the event's)")
	sf.StringVar(&sendIn.event, "event", "", "a registered event (default custom.message; see kild notifications events)")
	sf.StringVar(&sendIn.link, "link", "", "a dashboard path or https address")
	sf.StringVar(&sendIn.env, "environment", "", "environment id (environment filters apply)")
	sf.StringVar(&sendIn.dedup, "dedup-key", "", "send once per notify.dedup_window for this key")
	sf.StringArrayVar(&sendIn.fields, "field", nil, "key=value facts (repeatable)")
	_ = send.MarkFlagRequired("title")

	var to string
	smtpTest := &cobra.Command{Use: "smtp-test", Aliases: []string{"test"}, Short: "Send a test email with the SMTP settings (admins)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var r notify.ChannelTestResult
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/admin/notifications/smtp-test", nil, map[string]string{"to": to}, &r); err != nil {
				return err
			}
			return printTest("the mail server", r)
		}}
	smtpTest.Flags().StringVar(&to, "to", "", "recipient (default: you)")

	n.AddCommand(channelsCmd())
	for _, c := range []*cobra.Command{list, read, del, clearCmd, events, send, smtpTest} {
		n.AddCommand(cli(clientFlags(c)))
	}
	root.AddCommand(cli(clientFlags(n)))
}

func channelsCmd() *cobra.Command {
	var project string
	ch := &cobra.Command{Use: "channels", Aliases: []string{"channel"}, Short: "Your personal channels, or a project's with --project", Args: cobra.NoArgs}
	list := &cobra.Command{Use: "list", Short: "List channels with their health", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			base, err := channelBase(project)
			if err != nil {
				return err
			}
			var cs []notify.NotificationChannel
			if err := c.do(cmd.Context(), http.MethodGet, base, nil, nil, &cs); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(cs)
			}
			if len(cs) == 0 {
				stdout.step("chan", gInfo, "No channels yet. Add one:")
				stdout.printf("%s   %s\n", stdout.label(""), stdout.paint(rAccent, "kild notifications channels add --name me --type email"))
				return nil
			}
			for i, x := range cs {
				if i > 0 {
					stdout.blank()
				}
				printChannel(stdout, x)
			}
			return nil
		}}
	ch.RunE = list.RunE

	var in struct {
		name, typ, url, minSev string
		emails, events, envs   []string
		projects               []string
	}
	add := &cobra.Command{Use: "add", Aliases: []string{"create"}, Short: "Add a channel (webhook channels print their signing secret once)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			base, err := channelBase(project)
			if err != nil {
				return err
			}
			body := notify.NotificationChannelInput{Name: &in.name, Type: &in.typ}
			if in.url != "" {
				body.URL = &in.url
			}
			if len(in.emails) > 0 {
				body.Emails = &in.emails
			}
			if len(in.events) > 0 {
				body.Events = &in.events
			}
			if in.minSev != "" {
				s := notify.Severity(in.minSev)
				body.MinSeverity = &s
			}
			if len(in.envs) > 0 {
				body.EnvironmentIDs = &in.envs
			}
			if len(in.projects) > 0 {
				body.ProjectIDs = &in.projects
			}
			var out notify.NotificationChannelCreated
			if err := c.do(cmd.Context(), http.MethodPost, base, nil, body, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			stdout.step("chan", gOK, "Added "+stdout.paint(rBold, out.Name)+stdout.paint(rDim, stdout.dot()+out.Type+stdout.dot()+out.ID))
			if out.Secret != "" {
				stdout.panel("Signing secret (shown once)", []string{out.Secret, "", "Verify deliveries with any Standard Webhooks library (webhook-signature header)."})
			}
			stdout.step("next", gInfo, "Try it: "+stdout.paint(rAccent, "kild notifications channels test "+out.ID+map[bool]string{true: " --project " + project, false: ""}[project != ""]))
			return nil
		}}
	f := add.Flags()
	f.StringVar(&in.name, "name", "", "a name, e.g. \"#ops on Slack\" (required)")
	f.StringVar(&in.typ, "type", "", "email, slack, discord, webhook or inapp (required)")
	f.StringVar(&in.url, "url", "", "Slack or Discord incoming-webhook URL, or your webhook endpoint")
	f.StringSliceVar(&in.emails, "email", nil, "email recipients (personal default: your address)")
	f.StringSliceVar(&in.events, "events", nil, "event patterns, e.g. 'deployment.*,alert.firing' (default *)")
	f.StringVar(&in.minSev, "min-severity", "", "info, warning or critical (default warning)")
	f.StringSliceVar(&in.envs, "environment", nil, "only these environment ids")
	f.StringSliceVar(&in.projects, "only-project", nil, "personal channels: only these project ids")
	_ = add.MarkFlagRequired("name")
	_ = add.MarkFlagRequired("type")

	toggle := func(enabled bool) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, args []string) error {
			c, base, x, err := resolveChannel(cmd, project, args[0])
			if err != nil {
				return err
			}
			var out notify.NotificationChannel
			if err := c.do(cmd.Context(), http.MethodPatch, base+"/"+url.PathEscape(x.ID), nil, notify.NotificationChannelInput{Enabled: &enabled}, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			stdout.step("chan", gOK, map[bool]string{true: "Enabled ", false: "Disabled "}[enabled]+stdout.paint(rBold, out.Name))
			return nil
		}
	}
	enable := &cobra.Command{Use: "enable <channel>", Short: "Turn a channel on", Args: cobra.ExactArgs(1), RunE: toggle(true)}
	disable := &cobra.Command{Use: "disable <channel>", Short: "Turn a channel off", Args: cobra.ExactArgs(1), RunE: toggle(false)}

	test := &cobra.Command{Use: "test <channel>", Short: "Send a test notification now and show what happened", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, base, x, err := resolveChannel(cmd, project, args[0])
			if err != nil {
				return err
			}
			var r notify.ChannelTestResult
			if err := c.do(cmd.Context(), http.MethodPost, base+"/"+url.PathEscape(x.ID)+"/test", nil, struct{}{}, &r); err != nil {
				return err
			}
			return printTest(x.Name, r)
		}}

	rm := &cobra.Command{Use: "delete <channel>", Aliases: []string{"rm"}, Short: "Delete a channel (project channels ask for its name)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, base, x, err := resolveChannel(cmd, project, args[0])
			if err != nil {
				return err
			}
			q := url.Values{}
			if x.Scope == notify.ScopeProject {
				if !flagYes && !interactive() {
					return &cliError{What: "Deleting a project channel needs confirmation", Why: "There is no terminal to ask in.", Fix: "Confirm with --yes:",
						Cmd: "kild notifications channels delete " + x.ID + " --project " + project + " --yes", Code: "confirmation_required"}
				}
				if ok, err := confirm("chan", "Delete "+x.Name+"? The team stops getting notifications there.", false); err != nil || !ok {
					return err
				}
				q.Set("confirm", x.Name)
			}
			if err := c.do(cmd.Context(), http.MethodDelete, base+"/"+url.PathEscape(x.ID), q, nil, nil); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(map[string]string{"deleted": x.ID})
			}
			stdout.step("chan", gOK, "Deleted "+stdout.paint(rBold, x.Name))
			return nil
		}}

	for _, c := range []*cobra.Command{list, add, enable, disable, test, rm} {
		c.Flags().StringVar(&project, "project", "", "a project's channels: its id, or . for the linked project (default: your personal channels)")
		ch.AddCommand(cli(clientFlags(c)))
	}
	ch.Flags().StringVar(&project, "project", "", "a project's channels: its id, or . for the linked project")
	return cli(clientFlags(ch))
}
