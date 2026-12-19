package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"os"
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
	logout := &cobra.Command{
		Use:   "logout [id]",
		Short: "Revoke an instance's saved token and forget it (the link stays)",
		Long:  "Revokes the token this computer saved for the instance (so a copied config is useless) and removes it from the CLI config. The instance stays linked: kild login <id> signs in again; kild remove <id> forgets it too.",
		Example: `  kild logout
  kild logout prod`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeInstanceArg,
		RunE:              runLogout,
	}
	root.AddCommand(cli(clientFlags(logout)))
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
				return apiToken{}, &cliError{What: "No password on stdin", Why: "--password-stdin was given but stdin was empty.", Fix: "Pipe the password in:", Cmd: `echo "$KILD_PASSWORD" | kild link <id> <url> --password-stdin`, Code: "input_required"}
			}
			password = strings.TrimRight(line, "\r\n")
		case interactive():
			if err := ask("login", "Password", "", &password, true, nil); err != nil {
				return apiToken{}, err
			}
		default:
			return apiToken{}, needInput("Your password", `--password-stdin   (echo "$KILD_PASSWORD" | kild link <id> <url> --password-stdin)`)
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

func runLogout(cmd *cobra.Command, args []string) error {
	if len(args) == 1 {
		flagInstance = args[0]
	}
	c, err := newClient(cmd, false)
	if err != nil {
		var ce *cliError
		if errors.As(err, &ce) && ce.Code == "not_signed_in" {
			stderr.step("", gInfo, "Not signed in: nothing to do.")
			return nil
		}
		return err
	}
	if c.prof == nil || c.prof.Token == "" || c.cfg.Instances[c.name] != c.prof {
		msg := "Not signed in to " + firstNonEmpty(c.name, c.base.Host) + ": nothing to do."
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
			stderr.step("token", gWarn, "Couldn't revoke the token on the server ("+err.Error()+"). It stays valid until it expires: revoke it in the dashboard under Settings > API tokens.")
		}
	} else {
		stderr.step("token", gWarn, "Forgot the token. kild does not revoke tokens you pasted (they may be in use elsewhere): revoke it under Settings > API tokens if it is no longer needed.")
	}
	c.prof.Token, c.prof.TokenID, c.prof.TokenName, c.prof.User, c.prof.Expires = "", "", "", nil, time.Time{}
	if err := c.cfg.save(); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(map[string]any{"instance": c.name, "url": c.base.String(), "revoked": revoked})
	}
	msg := "Signed out of " + c.name + stderr.paint(rDim, stderr.dot()+c.base.Host)
	if revoked {
		msg += stderr.paint(rDim, stderr.dot()+"token revoked")
	}
	stderr.step("", gOK, msg)
	stderr.note("", "Sign in again: kild login "+c.name)
	return nil
}
