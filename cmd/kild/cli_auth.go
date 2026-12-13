package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// API shapes the CLI reads (a subset of core/api's views; the CLI decodes
// only what it shows, so newer servers with more fields stay compatible).
type apiUser struct {
	ID    string `json:"id"`
	Email string `json:"email"`
	Name  string `json:"name"`
	Role  string `json:"role"`
}

type apiToken struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Hint      string     `json:"hint"`
	ExpiresAt time.Time  `json:"expiresAt"`
	RevokedAt *time.Time `json:"revokedAt,omitempty"`
}

type apiHealth struct {
	Status  string `json:"status"`
	Version string `json:"version"`
}

func (u apiUser) info() *userInfo {
	return &userInfo{ID: u.ID, Email: u.Email, Name: u.Name, Role: u.Role}
}

func (u *userInfo) String() string {
	if u == nil {
		return "nobody"
	}
	if u.Name == "" {
		return u.Email
	}
	return u.Name + " <" + u.Email + ">"
}

// printJSON writes one JSON document on stdout.
func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func init() {
	var email, tokenName string
	var passwordStdin bool
	var days int
	login := &cobra.Command{
		Use:   "login [url]",
		Short: "Sign in to a Kild server and save an API token",
		Long: `Signs in with your email and password, creates a personal API token named
"kild CLI on <this computer>" and saves it in the CLI config (` + "`kild context`" + ` shows where).
The password is only sent to the server; it is never stored.

Several servers or accounts: give each a profile (--profile work); the last login
becomes the current one, and ` + "`kild context <name>`" + ` switches.

KILD_URL and KILD_TOKEN override the saved login for one command (CI).`,
		Example: `  kild login                                   # asks for the address, email and password
  kild login https://kild.example.com
  kild login localhost:7680 --email ada@example.com
  echo "$KILD_PASSWORD" | kild login kild.example.com --email ada@example.com --password-stdin
  kild login kild.example.com --token kild_pat_…  # paste an existing token
  pbpaste | kild login kild.example.com --token -  # token from stdin
  kild login kild.internal --ca-file ca.pem       # self-signed certificate`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runLogin(cmd, args, email, tokenName, passwordStdin, days)
		},
	}
	f := login.Flags()
	f.StringVar(&email, "email", "", "account email; env KILD_EMAIL")
	f.BoolVar(&passwordStdin, "password-stdin", false, "read the password from stdin (for scripts; never put a password in a flag)")
	f.IntVar(&days, "expires-days", 90, "days until the saved token expires (the server caps it at auth.token.max_lifetime)")
	f.StringVar(&tokenName, "token-name", "", `name of the created token (default "kild CLI on <hostname>")`)
	root.AddCommand(cli(clientFlags(login)))

	logout := &cobra.Command{
		Use:   "logout",
		Short: "Revoke the saved token and forget it",
		Long:  "Revokes the token this computer saved at login (so a copied config is useless) and removes it from the CLI config. The server address is kept for the next kild login.",
		Example: `  kild logout
  kild logout --profile work`,
		Args: cobra.NoArgs,
		RunE: runLogout,
	}
	root.AddCommand(cli(clientFlags(logout)))

	ctxCmd := &cobra.Command{
		Use:   "context [profile]",
		Short: "List saved logins, or switch to one",
		Example: `  kild context          # list profiles; the current one is marked
  kild context work     # use the "work" profile from now on`,
		Args: cobra.MaximumNArgs(1),
		ValidArgsFunction: func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
			cfg, _ := loadConfig()
			var out []string
			if cfg != nil {
				for n, p := range cfg.Profiles {
					out = append(out, n+"\t"+p.Server)
				}
			}
			return out, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: runContext,
	}
	root.AddCommand(cli(ctxCmd))
}

func runLogin(cmd *cobra.Command, args []string, email, tokenName string, passwordStdin bool, days int) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	name := cfg.profileName(cmd)
	old := cfg.Profiles[name]
	server := cf.server
	if len(args) == 1 {
		server = args[0]
	}
	if server == "" && old != nil {
		server = old.Server
	}
	if !flagJSON {
		stderr.brand("Sign in")
	}
	if server == "" {
		if !interactive() {
			return needInput("The server address", "kild login https://kild.example.com")
		}
		if err := ask("server", "Server address", "https://kild.example.com", &server, false, func(s string) error {
			_, err := parseServer(s)
			return err
		}); err != nil {
			return err
		}
	}
	if cf.token == "-" {
		b, err := io.ReadAll(io.LimitReader(os.Stdin, 4096))
		if err != nil {
			return err
		}
		cf.token = strings.TrimSpace(string(b))
	}
	cf.server = server
	c, err := newClient(cmd, false)
	if err != nil {
		return err
	}
	if !c.tokenEnv {
		c.token = ""
	}
	ctx := cmd.Context()

	sp := stderr.spin("server", "Connecting to "+c.base.Host+"…")
	var h apiHealth
	var setup struct {
		SetupComplete bool `json:"setupComplete"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/health", nil, nil, &h); err != nil {
		sp.end(gFail, "")
		return err
	}
	if err := c.do(ctx, http.MethodGet, "/v1/setup", nil, nil, &setup); err != nil {
		sp.end(gFail, "")
		return err
	}
	sp.end(gOK, "Kild "+h.Version+stderr.paint(rDim, stderr.dot()+c.base.String()))
	if !setup.SetupComplete {
		return &cliError{What: "This server isn't set up yet", Why: "No owner account exists, so there is nobody to sign in as.",
			Fix: "Open the setup link the server printed on first start (on the server it is in the data directory):", Cmd: "cat /var/lib/kild/setup-link", Code: "setup_pending"}
	}

	var me apiUser
	var tok apiToken
	if c.token != "" { // --token / KILD_TOKEN: verify, find its id for logout
		if err := c.do(ctx, http.MethodGet, "/v1/me", nil, nil, &me); err != nil {
			return err
		}
		var list []apiToken
		if c.do(ctx, http.MethodGet, "/v1/me/tokens", nil, nil, &list) == nil {
			var match []apiToken
			for _, t := range list {
				if t.RevokedAt == nil && t.Hint != "" && strings.HasSuffix(c.token, strings.TrimPrefix(t.Hint, "…")) {
					match = append(match, t)
				}
			}
			if len(match) == 1 {
				tok = match[0]
			}
		}
	} else {
		if email == "" && old != nil && old.User != nil && sameServer(old.Server, c.base.String()) {
			email = old.User.Email
		}
		tok, err = passwordLogin(cmd, c, email, tokenName, passwordStdin, days, &me)
		if err != nil {
			return err
		}
	}

	// Replacing an older login of the same account on this server: revoke its token.
	if old != nil && old.TokenID != "" && old.TokenID != tok.ID && old.User != nil && old.User.ID == me.ID && sameServer(old.Server, c.base.String()) {
		_ = c.do(ctx, http.MethodDelete, "/v1/me/tokens/"+old.TokenID, nil, nil, nil)
	}
	p := &profile{Server: c.base.String(), Token: c.token, TokenID: tok.ID, User: me.info(), CAFile: cf.caFile, Insecure: cf.insecure}
	if c.tokenEnv {
		p.TokenID = "" // a pasted token may be in use elsewhere (CI): logout forgets it but never revokes it
	}
	if old != nil && cf.caFile == "" && sameServer(old.Server, p.Server) {
		p.CAFile = old.CAFile
	}
	cfg.Profiles[name] = p
	cfg.Current = name
	if err := cfg.save(); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(map[string]any{"profile": name, "server": p.Server, "user": me, "token": tok, "config": cfg.path})
	}
	stderr.step("auth", gOK, "Signed in as "+me.info().String()+stderr.paint(rDim, stderr.dot()+me.Role))
	if tok.ID != "" {
		stderr.step("token", gOK, fmt.Sprintf("Saved %q%s", tok.Name, stderr.paint(rDim, stderr.dot()+"expires "+tok.ExpiresAt.Local().Format("2 Jan 2006")+stderr.dot()+"profile "+name)))
	} else {
		stderr.step("token", gOK, "Saved the token"+stderr.paint(rDim, stderr.dot()+"profile "+name))
	}
	stderr.blank()
	stderr.panel("Next steps", stderr.cmdRows([][2]string{
		{"kild link", "attach this directory to a service"},
		{"kild status", "see what is linked and deployed"},
		{"kild logs -f", "follow the service's logs"},
	}))
	return nil
}

// passwordLogin signs in with email and password (a cookie session), creates a
// personal token with it, then ends the session: only the token is kept.
func passwordLogin(cmd *cobra.Command, c *apiClient, email, tokenName string, passwordStdin bool, days int, me *apiUser) (apiToken, error) {
	ctx := cmd.Context()
	if email == "" {
		if !interactive() {
			return apiToken{}, needInput("Your email", "--email you@example.com   (or KILD_EMAIL)")
		}
		if err := ask("login", "Email", "you@example.com", &email, false, func(s string) error {
			if !strings.Contains(s, "@") {
				return errors.New("enter the email you sign in with")
			}
			return nil
		}); err != nil {
			return apiToken{}, err
		}
	} else if !flagJSON {
		stderr.step("login", gDone, "Email"+stderr.paint(rDim, stderr.dot()+email))
	}
	jar, _ := cookiejar.New(nil)
	c.hc.Jar = jar
	defer func() { c.hc.Jar = nil }()
	for attempt := 1; ; attempt++ {
		var password string
		switch {
		case passwordStdin:
			line, err := bufio.NewReader(os.Stdin).ReadString('\n')
			if err != nil && line == "" {
				return apiToken{}, &cliError{What: "No password on stdin", Why: "--password-stdin was given but stdin was empty.", Fix: "Pipe the password in:", Cmd: `echo "$KILD_PASSWORD" | kild login --password-stdin`, Code: "input_required"}
			}
			password = strings.TrimRight(line, "\r\n")
		case interactive():
			if err := ask("login", "Password", "", &password, true, nil); err != nil {
				return apiToken{}, err
			}
		default:
			return apiToken{}, needInput("Your password", `--password-stdin   (echo "$KILD_PASSWORD" | kild login … --password-stdin)`)
		}
		sp := stderr.spin("auth", "Signing in…")
		var sess struct {
			User apiUser `json:"user"`
		}
		err := c.do(ctx, http.MethodPost, "/v1/session", nil, map[string]string{"email": email, "password": password}, &sess)
		var ce *cliError
		if errors.As(err, &ce) && ce.Code == "invalid_credentials" && interactive() && attempt < 3 {
			sp.end(gWarn, "Wrong email or password. Try again.")
			continue
		}
		if err != nil {
			sp.end(gFail, "")
			return apiToken{}, err
		}
		sp.end(gNone, "")
		break
	}
	if tokenName == "" {
		host, _ := os.Hostname()
		tokenName = "kild CLI on " + firstNonEmpty(host, "this computer")
	}
	var out struct {
		Token  apiToken `json:"token"`
		Secret string   `json:"secret"`
	}
	body := map[string]any{"type": "pat", "name": tokenName, "expiresAt": time.Now().Add(time.Duration(days) * 24 * time.Hour).UTC()}
	if err := c.do(ctx, http.MethodPost, "/v1/me/tokens", nil, body, &out); err != nil {
		return apiToken{}, err
	}
	_ = c.do(ctx, http.MethodDelete, "/v1/session", nil, nil, nil) // the browser-style session is no longer needed
	c.hc.Jar, c.token = nil, out.Secret
	if err := c.do(ctx, http.MethodGet, "/v1/me", nil, nil, me); err != nil {
		return apiToken{}, err
	}
	return out.Token, nil
}

func runLogout(cmd *cobra.Command, _ []string) error {
	c, err := newClient(cmd, false)
	if err != nil {
		var ce *cliError
		if errors.As(err, &ce) && ce.Code == "not_signed_in" {
			stderr.step("", gInfo, "Not signed in: nothing to do.")
			return nil
		}
		return err
	}
	if c.prof == nil || c.prof.Token == "" {
		msg := "Not signed in to " + c.base.Host + ": nothing to do."
		if c.tokenEnv {
			msg = "The token comes from KILD_TOKEN or --token, which kild doesn't store: unset it in your shell or CI settings."
		}
		stderr.step("", gInfo, msg)
		return nil
	}
	c.token = c.prof.Token
	revoked := false
	if c.prof.TokenID != "" {
		err := c.do(cmd.Context(), http.MethodDelete, "/v1/me/tokens/"+c.prof.TokenID, nil, nil, nil)
		var ce *cliError
		switch {
		case err == nil:
			revoked = true
		case errors.As(err, &ce) && (ce.Code == "unauthenticated" || ce.Code == "not_found"):
			revoked = true // already revoked or expired
		default:
			stderr.step("token", gWarn, "Couldn't revoke the token on the server ("+err.Error()+"). It stays valid until it expires: revoke it in the dashboard under Settings › API tokens.")
		}
	} else {
		stderr.step("token", gWarn, "Forgot the token. kild does not revoke tokens you pasted (they may be in use elsewhere): revoke it under Settings › API tokens if it is no longer needed.")
	}
	c.prof.Token, c.prof.TokenID, c.prof.User = "", "", nil
	if err := c.cfg.save(); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(map[string]any{"profile": c.name, "server": c.base.String(), "revoked": revoked})
	}
	msg := "Signed out of " + c.base.Host
	if revoked {
		msg += stderr.paint(rDim, stderr.dot()+"token revoked")
	}
	stderr.step("", gOK, msg)
	return nil
}

func runContext(cmd *cobra.Command, args []string) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	names := make([]string, 0, len(cfg.Profiles))
	for n := range cfg.Profiles {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(args) == 1 {
		if cfg.Profiles[args[0]] == nil {
			why := "No profile has that name."
			if len(names) > 0 {
				why = "Saved profiles: " + strings.Join(names, ", ") + "."
			}
			return &cliError{What: "No profile named " + args[0], Why: why, Fix: "Sign in to create it:", Cmd: "kild login --profile " + args[0], Code: "no_profile"}
		}
		cfg.Current = args[0]
		if err := cfg.save(); err != nil {
			return err
		}
		if flagJSON {
			return printJSON(map[string]string{"current": args[0]})
		}
		stdout.step("", gOK, "Using "+args[0]+stdout.paint(rDim, stdout.dot()+cfg.Profiles[args[0]].Server))
		return nil
	}
	current := cfg.profileName(cmd)
	if flagJSON {
		type row struct {
			Name    string    `json:"name"`
			Server  string    `json:"server"`
			User    *userInfo `json:"user,omitempty"`
			Current bool      `json:"current"`
		}
		rows := []row{}
		for _, n := range names {
			p := cfg.Profiles[n]
			rows = append(rows, row{n, p.Server, p.User, n == current})
		}
		return printJSON(map[string]any{"config": cfg.path, "profiles": rows})
	}
	if len(names) == 0 {
		stdout.step("", gInfo, "No saved logins yet.")
		stdout.step("", gNone, stdout.paint(rAccent, "kild login https://your-kild-server"))
		return nil
	}
	for _, n := range names {
		p := cfg.Profiles[n]
		g, who := gDone, "signed out"
		if n == current {
			g = gActive
		}
		if p.User != nil && p.Token != "" {
			who = p.User.String()
		}
		stdout.step("", g, n+stdout.paint(rDim, stdout.dot()+p.Server+stdout.dot()+who))
	}
	stdout.note("", "config: "+shortPath(cfg.path))
	return nil
}
