package main

// Shared terminals (D402, core/api ops_termshare.go): kild join for guests,
// kild shell share|shares|revoke|claim for who invites them.

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/spf13/cobra"
)

type cliTermShare struct {
	ID             string    `json:"id"`
	ResourceID     string    `json:"resourceId"`
	ResourceName   string    `json:"resourceName"`
	Audience       string    `json:"audience"`
	MaxUses        int       `json:"maxUses"`
	Uses           int       `json:"uses"`
	SessionSeconds int       `json:"sessionSeconds"`
	ExpiresAt      time.Time `json:"expiresAt"`
	Label          string    `json:"label,omitempty"`
	CreatedByName  string    `json:"createdByName"`
	State          string    `json:"state"`
	Blocked        string    `json:"blocked,omitempty"`
}

type cliTermGuest struct {
	ID            string     `json:"id"`
	ShareID       string     `json:"shareId"`
	EnvironmentID string     `json:"environmentId"`
	ResourceID    string     `json:"resourceId"`
	ResourceName  string     `json:"resourceName"`
	Name          string     `json:"name"`
	Address       string     `json:"address"`
	Client        string     `json:"client"`
	StartedAt     time.Time  `json:"startedAt"`
	EndsAt        time.Time  `json:"endsAt"`
	EndedAt       *time.Time `json:"endedAt,omitempty"`
	Reason        string     `json:"reason,omitempty"`
	EndedBy       string     `json:"endedBy,omitempty"`
	Connected     bool       `json:"connected"`
	IdleSince     *time.Time `json:"idleSince,omitempty"`
}

type cliTermShares struct {
	Shares   []cliTermShare `json:"shares"`
	Sessions []cliTermGuest `json:"sessions"`
}

// blockedWhy says why a link would let nobody in right now.
var blockedWhy = map[string]string{
	"shell_off": "terminal.enabled is off here", "share_off": "terminal.share.enabled is off here", "everyone_off": "links for everyone are off here (terminal.share.everyone)",
	"maker_lost_access": "who made it can no longer open a shell there", "token_ended": "the API token it was made with has ended", "service_gone": "the service was removed",
}

// termSpan reads a duration flag; "" is 0, the server's default.
func termSpan(flag, s string) (int, error) {
	if strings.TrimSpace(s) == "" {
		return 0, nil
	}
	d, err := parseDays(strings.TrimSpace(s))
	if err != nil || d < time.Minute {
		return 0, &cliError{What: "Can't read --" + flag, Why: fmt.Sprintf("%q is not a time of a minute or more.", s), Fix: "Use minutes, hours or days, for example:", Cmd: "--" + flag + " 30m  or  --" + flag + " 4h", Code: "usage"}
	}
	return int(d / time.Second), nil
}

// addShareTerminal hangs the maker's commands under kild shell.
func addShareTerminal(shell *cobra.Command) {
	var everyone, workspace bool
	var uses, replica int
	var ttl, sessionTTL, label string
	share := &cobra.Command{
		Use:   "share [service]",
		Short: "Invite a guest into a terminal of a service, with a link",
		Long: "Makes a link that opens a terminal in the service, in a browser or with kild join. Turning the link into a session costs one use; " +
			"the session ends with its shell, at --session-ttl, or when you revoke it. Guests need no SSH, and plain ssh does not work for them. " +
			"A shell shows the service's variables and secrets to whoever is in it.",
		Example: `  kild shell share api
  kild shell share api --everyone --ttl 15m --session-ttl 1h
  kild shell share api --uses 5 --label "the support call"
  kild shell shares
  kild shell revoke tsh_…`,
		Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			if everyone && workspace {
				return &cliError{What: "Pick one audience", Why: "--everyone and --workspace exclude each other.", Fix: "Leave one out.", Code: "usage"}
			}
			life, err := termSpan("ttl", ttl)
			if err != nil {
				return err
			}
			session, err := termSpan("session-ttl", sessionTTL)
			if err != nil {
				return err
			}
			s, err := resolveService(cmd, first(args))
			if err != nil {
				return err
			}
			body := map[string]any{"maxUses": uses, "lifetimeSeconds": life, "sessionSeconds": session, "label": label}
			switch {
			case everyone:
				body["audience"] = "everyone"
			case workspace:
				body["audience"] = "workspace"
			}
			if replica >= 0 {
				body["replica"] = replica
			}
			var out struct {
				Share cliTermShare `json:"share"`
				Token string       `json:"token"`
				Path  string       `json:"path"`
				URL   string       `json:"url"`
			}
			if err := s.c.do(cmd.Context(), http.MethodPost, "/v1/resources/"+url.PathEscape(s.id)+"/terminal-shares", nil, body, &out); err != nil {
				return err
			}
			link := out.URL
			if link == "" { // server.public_url is not set
				link = s.c.base.String() + out.Path
			}
			if flagJSON {
				return printJSON(struct {
					Share   cliTermShare `json:"share"`
					Token   string       `json:"token"`
					URL     string       `json:"url"`
					Command string       `json:"command"`
				}{out.Share, out.Token, link, "kild join " + link})
			}
			who := "Members of the workspace"
			if out.Share.Audience == "everyone" {
				who = "Anyone with this link"
			}
			stdout.step("shell", gOK, who+" can open a terminal in "+out.Share.ResourceName)
			bigLine(link)
			if u, err := url.Parse(link); err == nil && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()) {
				stdout.step("", gWarn, "This link opens on this computer only. Tell Kild the address others reach it at, then make a new link: kild config set server.public_url https://kild.example.com")
			}
			stdout.step("", gInfo, "In a terminal: kild join and the same link")
			stdout.step("", gInfo, termShareLimits(out.Share))
			if out.Share.Audience == "everyone" {
				stdout.step("", gInfo, "A shell shows the variables and secrets of "+out.Share.ResourceName+", so send the link only to somebody you would show them to")
			}
			stdout.note("", "The link is shown this once"+stdout.dot()+"Who is in: kild shell shares"+stdout.dot()+"Revoke: kild shell revoke "+out.Share.ID)
			return nil
		}}
	f := share.Flags()
	f.BoolVar(&everyone, "everyone", false, "whoever has the link gets in, without an account")
	f.BoolVar(&workspace, "workspace", false, "only signed-in members of the workspace get in (the usual default: terminal.share.default_audience)")
	f.IntVar(&uses, "uses", 0, "sessions the link gives (default: terminal.share.default_uses)")
	f.StringVar(&ttl, "ttl", "", "how long the link can be used: 15m, 1h, 1d (default: terminal.share.default_lifetime)")
	f.StringVar(&sessionTTL, "session-ttl", "", "how long each session lasts: 30m, 4h (default: terminal.share.default_session_lifetime)")
	f.StringVar(&label, "label", "", "who it is for; only your team sees it")
	f.IntVar(&replica, "replica", -1, "replica index guests get (default: the first running one)")

	var all bool
	shares := &cobra.Command{
		Use: "shares [service]", Short: "Terminal links that wait to be used, and guests who are in a terminal now", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		Example: "  kild shell shares\n  kild shell shares api --all",
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			var e apiEnv
			q := url.Values{}
			if len(args) == 1 && strings.HasPrefix(args[0], "sandbox_") {
				var sb struct{ Name, EnvironmentID string }
				if err := s.c.do(cmd.Context(), http.MethodGet, "/v1/sandboxes/"+url.PathEscape(args[0]), nil, nil, &sb); err != nil {
					return err
				}
				e.ID, e.Name = sb.EnvironmentID, sb.Name
				q.Set("resource", args[0])
			} else if len(args) == 1 {
				var r treeRes
				if _, e, r, err = s.service(args[0]); err != nil {
					return err
				}
				q.Set("resource", r.ID)
			} else if _, e, err = s.env(""); err != nil {
				return err
			}
			if all {
				q.Set("ended", "true")
			}
			var out cliTermShares
			if err := s.c.do(cmd.Context(), http.MethodGet, envPath(e.ID, "/terminal-shares"), q, nil, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			if len(out.Shares)+len(out.Sessions) == 0 {
				stdout.step("shell", gInfo, "No terminal is shared in "+s.envLabel(e)+". Share one: kild shell share <service>")
			}
			for _, g := range out.Sessions {
				glyph := gOK
				if g.EndedAt != nil {
					glyph = gDone
				}
				stdout.step(g.ResourceName, glyph, termGuestLine(g, time.Now()))
			}
			for _, t := range out.Shares {
				glyph := gInfo
				if t.Blocked != "" {
					glyph = gWarn
				} else if t.State != "pending" {
					glyph = gDone
				}
				line := "link for " + map[string]string{"everyone": "everyone", "workspace": "the workspace"}[t.Audience] + " by " + t.CreatedByName + stdout.dot() + termShareLimits(t)
				if t.State != "pending" {
					line += stdout.dot() + strings.ReplaceAll(t.State, "_", " ")
				}
				if t.Blocked != "" {
					line += stdout.dot() + "lets nobody in: " + blockedWhy[t.Blocked]
				}
				stdout.step(t.ResourceName, glyph, plainText(line)+stdout.dot()+t.ID)
			}
			return nil
		}}
	shares.Flags().BoolVarP(&all, "all", "a", false, "also what is over (kept for terminal.share.keep_ended)")
	envRefFlags(shares)

	var keep bool
	revoke := &cobra.Command{
		Use: "revoke <link or session id>", Short: "Withdraw a terminal link, or disconnect one guest (asks first; --yes for scripts)", Args: cobra.ExactArgs(1),
		Example: "  kild shell revoke tsh_…                    # the link, and everybody who came through it\n  kild shell revoke tsh_… --keep-sessions    # the link only\n  kild shell revoke tgs_…                    # one guest",
		RunE: func(cmd *cobra.Command, args []string) error {
			id := args[0]
			guest := strings.HasPrefix(id, "tgs_")
			if !guest && !strings.HasPrefix(id, "tsh_") {
				return &cliError{What: "Not the id of a terminal link", Why: "A link's id starts with tsh_, a guest's session with tgs_. The link itself is not its id.", Fix: "List them:", Cmd: "kild shell shares", Code: "usage"}
			}
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			path, what := "/v1/terminal-shares/", "The link stops working at once, and guests who came through it are disconnected: their shells are stopped."
			switch {
			case guest:
				path, what = path+"sessions/", "The guest is disconnected, and everything running in their shell is stopped."
			case keep:
				what = "The link stops working at once. Guests who are in stay until their own end."
			}
			ok, err := mustConfirm("Revoke "+id+"?", what, "kild shell revoke "+id)
			if err != nil || !ok {
				return err
			}
			q := url.Values{"confirm": {"true"}}
			if keep && !guest {
				q.Set("keepSessions", "true")
			}
			var out struct {
				Ended int `json:"ended"`
			}
			if err := c.do(cmd.Context(), http.MethodDelete, path+url.PathEscape(id), q, nil, &out); err != nil {
				return err
			}
			if guest {
				out.Ended = 1
			}
			if flagJSON {
				return printJSON(out)
			}
			done := "revoked"
			if out.Ended > 0 {
				done += stdout.dot() + plural(out.Ended, "guest") + " disconnected"
			}
			stdout.step(id, gOK, done)
			return nil
		}}
	revoke.Flags().BoolVar(&keep, "keep-sessions", false, "let guests who are already in go on until their own end")

	var printOnly bool
	claim := &cobra.Command{
		Use: "claim <session id>", Short: "Take over a guest's terminal: you go on in it, the guest is disconnected for good (asks first)", Args: cobra.ExactArgs(1),
		Example: "  kild shell claim tgs_…",
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			ok, err := mustConfirm("Take over "+args[0]+"?", "You get the shell with what is on its screen. The guest is disconnected for good and told that it was you.", "kild shell claim "+args[0])
			if err != nil || !ok {
				return err
			}
			var out struct {
				SessionID  string `json:"sessionId"`
				ResourceID string `json:"resourceId"`
				Replica    int    `json:"replica"`
			}
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/terminal-shares/sessions/"+url.PathEscape(args[0])+"/claim", nil, nil, &out); err != nil {
				return err
			}
			if flagJSON || printOnly {
				return printJSON(out)
			}
			return exitWith(runShell(cmd.Context(), &service{c: c, id: out.ResourceID, name: out.ResourceID}, -1, out.SessionID, 10))
		}}
	claim.Flags().BoolVar(&printOnly, "no-attach", false, "only take it over and print the session, for another client to open")

	for _, c := range []*cobra.Command{share, shares, revoke, claim} {
		shell.AddCommand(cli(clientFlags(c)))
	}

	var reconnects int
	join := &cobra.Command{
		Use:   "join [link]",
		Short: "Open a terminal somebody shared with you",
		Long: "Opens the terminal behind a link made with Share terminal (or kild shell share). It needs no linked instance; a link for a workspace needs you signed in to that Kild. " +
			"Without the link as an argument it asks for it and does not show it, which keeps it out of your shell's history. " +
			"The session survives a dropped connection. Type exit to end it, or ~. at the start of a line.",
		Example: `  kild join https://kild.example.com/join#kild_tsh_…
  kild join                         # asks for the link
  kild join kild_tsh_… --server https://kild.example.com`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return exitWith(joinTerminal(cmd.Context(), first(args), reconnects))
		}}
	join.Flags().IntVar(&reconnects, "reconnects", 10, "how many times to reconnect after the connection drops")
	root.AddCommand(cli(clientFlags(join)))
}

func termShareLimits(t cliTermShare) string {
	s := fmt.Sprintf("%d of %s used", t.Uses, plural(t.MaxUses, "session"))
	if now := time.Now(); now.Before(t.ExpiresAt) {
		s += stdout.dot() + "to be opened " + until(t.ExpiresAt, now)
	}
	s += stdout.dot() + shortFor(time.Duration(t.SessionSeconds)*time.Second) + " each"
	if t.Label != "" {
		s += stdout.dot() + fmt.Sprintf("%q", t.Label)
	}
	return s
}

func termGuestLine(g cliTermGuest, now time.Time) string {
	s := g.Name + " (" + g.Address + ", " + map[string]string{"web": "browser", "cli": "kild join"}[g.Client] + ")" + stdout.dot()
	switch {
	case g.EndedAt != nil:
		s += "ended " + ago(*g.EndedAt) + ": " + strings.ReplaceAll(g.Reason, "_", " ")
		if g.EndedBy != "" {
			s += " by " + g.EndedBy
		}
	case !g.Connected:
		s += "reconnecting" + stdout.dot() + shortFor(g.EndsAt.Sub(now)) + " left"
	case g.IdleSince != nil:
		s += "idle" + stdout.dot() + shortFor(g.EndsAt.Sub(now)) + " left"
	default:
		s += "active" + stdout.dot() + shortFor(g.EndsAt.Sub(now)) + " left"
	}
	return plainText(s) + stdout.dot() + g.ID // a guest picks their own name
}

// shortFor writes a duration in its two largest units: 45 s, 12 min, 1 h 30 min.
func shortFor(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d s", max(0, int(d.Seconds())))
	case d < time.Hour:
		return fmt.Sprintf("%d min", int(d.Minutes()))
	case int(d.Minutes())%60 == 0:
		return fmt.Sprintf("%d h", int(d.Hours()))
	}
	return fmt.Sprintf("%d h %d min", int(d.Hours()), int(d.Minutes())%60)
}

// parseInvite splits what a guest pasted into the server and the token. server is "" for a bare token.
func parseInvite(s string) (server, token string, err error) {
	s = strings.Trim(strings.TrimSpace(s), `"'<>`)
	s = strings.TrimSpace(strings.TrimPrefix(s, "kild join "))
	if strings.HasPrefix(s, "kild_tsh_") {
		return "", s, nil
	}
	bad := &cliError{What: "That is not a terminal link", Why: "A link looks like https://kild.example.com/join#kild_tsh_… and needs all of it, the part after # too.",
		Fix: "Copy it again and put it in quotes. Or let kild ask for it:", Cmd: "kild join", Code: "bad_link"}
	u, perr := url.Parse(s)
	if perr != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" || !strings.HasPrefix(u.Fragment, "kild_tsh_") {
		return "", "", bad
	}
	path := strings.TrimSuffix(strings.TrimRight(u.Path, "/"), "/join")
	return u.Scheme + "://" + u.Host + path, u.Fragment, nil
}

// joinClient talks to the server of a link. A saved sign-in goes only to the
// instance it is for, and KILD_TOKEN only to KILD_URL: a link can point anywhere.
func joinClient(server string) (*apiClient, error) {
	cfg, err := loadConfig()
	if err != nil {
		return nil, err
	}
	if server == "" {
		server = cf.server
	}
	if server == "" {
		if id := cfg.ids(); len(id) == 1 {
			server = cfg.Instances[id[0]].URL
		}
	}
	if server == "" {
		return nil, &cliError{What: "Which server is that for?", Why: "A token alone does not say where the terminal is.", Fix: "Pass the whole link, or name the server:", Cmd: "kild join <token> --server https://kild.example.com", Code: "no_server"}
	}
	c := &apiClient{cfg: cfg, timeout: cf.timeout}
	if c.base, err = parseServer(server); err != nil {
		return nil, err
	}
	c.name, c.prof = cfg.byURL(c.base.String())
	switch {
	case cf.token != "" && cf.server != "" && sameServer(cf.server, c.base.String()):
		c.token = cf.token
	case c.prof != nil:
		c.token = c.prof.Token
	}
	return c, c.transport()
}

func joinTerminal(ctx context.Context, link string, reconnects int) (int32, error) {
	if link == "" {
		if !interactive() {
			return 0, needInput("The link", "kild join <link>")
		}
		if err := ask("join", "Paste the link (it is not shown)", "", &link, true, func(s string) error {
			_, _, err := parseInvite(s)
			var ce *cliError
			if errors.As(err, &ce) {
				return errors.New(ce.Why)
			}
			return err
		}); err != nil {
			return 0, err
		}
	}
	server, token, err := parseInvite(link)
	if err != nil {
		return 0, err
	}
	c, err := joinClient(server)
	if err != nil {
		return 0, err
	}
	attempt := rand.Text() // the same for a repeated request: a lost answer costs no second use
	var inv struct {
		State, Service, Maker string
		SessionSeconds        int
	}
	look := func() error {
		return c.do(ctx, http.MethodPost, "/v1/terminal-guest/look", nil, map[string]string{"token": token}, &inv)
	}
	err = look()
	if ce := (*cliError)(nil); errors.As(err, &ce) && ce.Code == "unauthenticated" && c.token != "" {
		c.token = "" // the saved sign-in ran out; a link for everyone does not need it
		err = look()
	}
	if err != nil {
		return 0, err
	}
	switch inv.State {
	case "sign_in":
		return 0, &cliError{What: "Sign in to open this terminal", Why: "The link is for members of a workspace on " + c.base.Host + ", and this CLI is not signed in there. The link was not used up.",
			Fix: "Sign in (it opens your browser), then join again:", Cmd: "kild link " + c.base.String() + "\nkild join", Code: "sign_in"}
	case "not_member":
		return 0, &cliError{What: "This link is for members of another workspace", Why: "You are signed in to " + c.base.Host + ", but not as somebody of that workspace. The link was not used up.",
			Fix: "Sign in with another account, or ask who sent it to add you or to make a link for everyone.", Code: "not_member"}
	}
	stderr.step("join", gOK, plainText(inv.Maker+" lets you into a terminal of "+inv.Service)+stderr.dot()+"up to "+shortFor(time.Duration(inv.SessionSeconds)*time.Second)+stderr.dot()+"exit or ~. leaves")
	body := map[string]any{"token": token, "attempt": attempt, "client": "cli"}
	var out struct{ SessionToken string }
	err = c.do(ctx, http.MethodPost, "/v1/terminal-guest/join", nil, body, &out)
	if ce := (*cliError)(nil); err != nil && ctx.Err() == nil && (!errors.As(err, &ce) || slices.Contains([]string{"timeout", "unreachable"}, ce.Code)) {
		err = c.do(ctx, http.MethodPost, "/v1/terminal-guest/join", nil, body, &out)
	}
	if err != nil {
		return 0, err
	}
	return runTerminal(ctx, c, "", reconnects, func(ctx context.Context, _ string, offset int64, cols, rows int) (*websocket.Conn, *http.Response, error) {
		u := *c.base
		u.Scheme = map[string]string{"https": "wss", "http": "ws"}[u.Scheme]
		u.Path += "/v1/terminal-guest/socket"
		dial := func() (*websocket.Conn, *http.Response, error) {
			return websocket.Dial(ctx, u.String(), &websocket.DialOptions{HTTPClient: c.hc, HTTPHeader: http.Header{"User-Agent": {userAgent()}}})
		}
		conn, res, err := dial()
		for try := 0; err != nil && res == nil && try < 3 && ctx.Err() == nil; try++ { // a use is spent and the shell waits: one lost packet must not waste it
			time.Sleep(time.Second)
			conn, res, err = dial()
		}
		if err != nil {
			return nil, res, err
		}
		b, _ := json.Marshal(map[string]any{"type": "auth", "token": out.SessionToken, "offset": offset, "cols": cols, "rows": rows})
		return conn, res, conn.Write(ctx, websocket.MessageText, b)
	})
}
