package main

// kild password: your own, a link for somebody who forgot theirs, and on the server itself a new one for the
// owner when nobody gets in any more (core/auth/reset.go, D435).

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// hostPassword is a reset on the server itself, as --json prints it.
type hostPassword struct {
	Email    string `json:"email"`
	Ended    int    `json:"ended"` // browsers that were signed out
	Database string `json:"database"`
	InUse    bool   `json:"inUse"` // a server has it open, or that cannot be seen from here
}

// resetHere sets the owner's password in a data directory of this machine (cli_password_host.go). ask gets whose
// it is and what a new one has to pass, and answers with it. nil: the client-only build.
var resetHere func(ctx context.Context, dataDir string, ask func(of hostPassword, check func(string) error) (string, error)) (*hostPassword, error)

const (
	passwordStays = "Access tokens, SSH keys, terminal links and connected accounts keep working."
	resetCommand  = "kild password reset"
)

func init() { root.AddCommand(passwordCmd()) }

func passwordCmd() *cobra.Command {
	var keep, stdin bool
	pw := &cobra.Command{
		Use:   "password",
		Short: "Change your password, or make a link for somebody who forgot theirs",
		Long: `Asks for the password you have and for a new one. Your browsers are signed out,
here and on the instances you signed in on with your account here.
` + passwordStays + `

You forgot it? Ask an admin for a link, or ask for one on the sign-in page where
Kild sends mail. An admin asks the owner.`,
		Example: `  kild password
  printf '%s\n' "$OLD" "$NEW" | kild password --password-stdin
  kild password reset ada@example.com
  sudo kild password reset             on the server itself, for the owner`,
		Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return changePassword(cmd, keep, stdin) },
	}
	pw.Flags().BoolVar(&keep, "keep-sessions", false, "your browsers stay signed in")
	pw.Flags().BoolVar(&stdin, "password-stdin", false, "read the password you have and the new one from stdin, a line each")

	var data string
	var send, hostStdin bool
	reset := &cobra.Command{
		Use:   "reset [address]",
		Short: "A link for somebody who forgot theirs, or on the server itself a new one for the owner",
		Long: `With an address: makes a link with which that person sets a new password. It
works once, for as long as auth.password.link_ttl says. You pass it on, or Kild
mails it with --send. You never learn the password. An admin does this for
people. The owner does it for admins too, but not by mail: every admin can
change where mail goes.

Without one, on the server itself: asks for a new password for the owner, for
when nobody gets in any more. It works on the data directory, whether Kild runs
or not, so it needs no session, no token and no master key. When only Kild's
service knows where its database is, give this command the same KILD_STORE_ENGINE
and KILD_STORE_URL.

The new password signs every browser of that person out.
` + passwordStays,
		Example: `  kild password reset bo@example.com
  kild password reset bo@example.com --send
  sudo kild password reset
  sudo kild password reset --data /var/lib/kild-staging
  printf '%s\n' "$NEW" | sudo kild password reset --password-stdin`,
		Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			switch {
			case len(args) == 0 && send:
				return &cliError{What: "Whose link?", Why: "--send mails a link to a person, and no address is given.", Fix: "Name the person:", Cmd: resetCommand + " bo@example.com --send", Code: "usage"}
			case len(args) == 0:
				return resetOwner(cmd, data, hostStdin)
			case hostStdin:
				return &cliError{What: "Nobody picks a password for somebody else", Why: "With an address this makes a link, and the person sets the password with it. --password-stdin is for the owner's, on the server itself.", Fix: "Leave it out:", Cmd: resetCommand + " " + args[0], Code: "usage"}
			}
			return passwordLink(cmd, args[0], data, send)
		},
	}
	reset.Flags().BoolVar(&send, "send", false, "mail the link to the person instead of showing it")
	reset.Flags().StringVar(&data, "data", "", "without an address: work on this data directory (default on the server: the one of the instance here); env KILD_DATA_DIR")
	reset.Flags().BoolVar(&hostStdin, "password-stdin", false, "without an address: read the new password from stdin")
	pw.AddCommand(cli(clientFlags(reset)))
	return cli(clientFlags(pw))
}

func stdinLines(n int) ([]string, error) {
	r, out := bufio.NewReader(os.Stdin), make([]string, n)
	for i := range out {
		line, err := r.ReadString('\n')
		if out[i] = strings.TrimRight(line, "\r\n"); out[i] == "" {
			why := fmt.Sprintf("Line %d of standard input is empty.", i+1)
			if err != nil && !errors.Is(err, io.EOF) {
				why = err.Error()
			}
			return nil, &cliError{What: "No password on stdin", Why: why, Fix: "Pipe it in, a line each:", Cmd: `printf '%s\n' "$OLD" "$NEW" | kild password --password-stdin` + "\n" + `printf '%s\n' "$NEW" | sudo kild password reset --password-stdin`, Code: "input_required"}
		}
	}
	return out, nil
}

// newPasswordTwice asks for it twice, because nobody sees here what they typed.
func newPasswordTwice(check func(string) error) (pw string, err error) {
	if err := ask("password", "New password", "", &pw, true, check); err != nil {
		return "", err
	}
	again := ""
	return pw, ask("password", "The new one once more", "", &again, true, func(s string) error {
		if s != pw {
			return errors.New("not the same as before")
		}
		return nil
	})
}

func changePassword(cmd *cobra.Command, keep, stdin bool) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	var me struct {
		User        apiUser `json:"user"`
		HasPassword *bool   `json:"hasPassword"` // nil: an older server
	}
	if err := c.do(cmd.Context(), http.MethodGet, "/v1/session", nil, nil, &me); err != nil {
		return err
	}
	if me.HasPassword != nil && !*me.HasPassword {
		return &cliError{What: me.User.Email + " has no password yet", Why: "You sign in with another provider. A first password is set in the browser, soon after a sign-in there.", Fix: "Open your account:", Cmd: c.base.String() + "/team?section=account&password=true", Code: "browser_only"}
	}
	var was, pw string
	switch {
	case stdin:
		l, err := stdinLines(2)
		if err != nil {
			return err
		}
		was, pw = l[0], l[1]
	case !interactive():
		return needInput("Your password", `printf '%s\n' "$OLD" "$NEW" | kild password --password-stdin`)
	default:
		stderr.step("", gInfo, "A new password for "+me.User.Email+" on "+c.base.Host)
		if err := ask("password", "The password you have", "", &was, true, nil); err != nil {
			return err
		}
	}
	var raw json.RawMessage
	for {
		if !stdin {
			if pw, err = newPasswordTwice(nil); err != nil {
				return err
			}
		}
		err = c.do(cmd.Context(), http.MethodPost, "/v1/me/password", nil, map[string]any{"current": was, "password": pw, "keepSessions": keep}, &raw)
		if ce, ok := errors.AsType[*cliError](err); ok && ce.Code == "weak_password" && !stdin {
			stderr.step("password", gWarn, ce.Why)
			continue
		} else if err != nil {
			return err
		}
		break
	}
	var out struct {
		Ended int `json:"ended"`
	}
	if printed, err := rawOut(raw, &out); printed || err != nil {
		return err
	}
	stdout.step("", gOK, "Your password is changed")
	if keep {
		stdout.note("", "Your browsers stay signed in.")
	} else {
		stdout.note("", fmt.Sprintf("Browsers signed out: %d. %s", out.Ended, passwordStays))
	}
	return nil
}

// findPerson is whoever has this address, on any page of the list.
func findPerson(ctx context.Context, c *apiClient, email string) (*apiUser, error) {
	q := url.Values{"limit": {"500"}}
	for {
		var page struct {
			Items []apiUser `json:"items"`
			Next  string    `json:"next"`
		}
		if err := c.do(ctx, http.MethodGet, "/v1/team/users", q, nil, &page); err != nil {
			return nil, err
		}
		for _, u := range page.Items {
			if strings.EqualFold(u.Email, strings.TrimSpace(email)) || u.ID == email {
				return &u, nil
			}
		}
		if page.Next == "" {
			return nil, &cliError{What: "Nobody here has the address " + email, Why: "No account on " + c.base.Host + " has it.", Fix: "Look at everybody under Team, Users:", Cmd: c.base.String() + "/team?section=users", Code: "not_found"}
		}
		q.Set("after", page.Next)
	}
}

func passwordLink(cmd *cobra.Command, email, data string, send bool) error {
	c, err := newClient(cmd, true)
	if err != nil {
		if hostData(cmd, data) == "" {
			return err
		}
		return &cliError{What: "This command line is signed in to no Kild", Why: "An admin makes the link for somebody, so this needs a sign-in. A new password for the owner does not, here on the server.",
			Fix: "For the owner leave the address out. For anybody else sign in first, with kild login:", Cmd: asRoot(resetCommand, data), Code: "not_signed_in", err: err}
	}
	u, err := findPerson(cmd.Context(), c, email)
	if err != nil {
		return err
	}
	var raw json.RawMessage
	if err := c.do(cmd.Context(), http.MethodPost, "/v1/team/users/"+url.PathEscape(u.ID)+"/password-link", nil, map[string]bool{"send": send}, &raw); err != nil {
		return err
	}
	var l struct {
		URL       string    `json:"url"`
		ExpiresAt time.Time `json:"expiresAt"`
	}
	if printed, err := rawOut(raw, &l); printed || err != nil {
		return err
	}
	until := "It works once, until " + l.ExpiresAt.Local().Format("Jan 2 15:04") + "."
	if send {
		stdout.step("", gOK, "The link is on its way to "+u.Email)
		stdout.note("", until)
		return nil
	}
	stdout.step("", gOK, "A link for "+u.Email+" to set a new password")
	stdout.note("", until+" Pass it on yourself: whoever opens it sets the password. It is not shown again.")
	stdout.printf("\n  %s\n\n", stdout.paint(rAccent, l.URL)) // never wrapped: stays copyable
	return nil
}

func resetOwner(cmd *cobra.Command, data string, stdin bool) error {
	dir := hostData(cmd, data)
	switch {
	case dir == "":
		return &cliError{What: "Whose password?", Why: "Without an address this sets the owner's, and only on the server itself. There is no Kild server on this machine, or this command line looks at another one.",
			Fix: "Name the person, or run it on the server. Your own is kild password:", Cmd: resetCommand + " ada@example.com\nsudo " + resetCommand, Code: "input_required"}
	case resetHere == nil:
		return &cliError{What: "This kild cannot work on a data directory", Why: "It is the client-only build.", Fix: "Run it with the kild that the server runs, on that machine:", Cmd: "sudo " + resetCommand, Code: "slim"}
	}
	done, err := resetHere(cmd.Context(), dir, func(of hostPassword, check func(string) error) (string, error) {
		stderr.step("", gInfo, "A new password for the owner, "+of.Email)
		stderr.note("", "Database: "+of.Database)
		if !of.InUse {
			stderr.note("", notInUse)
		}
		if stdin {
			l, err := stdinLines(1)
			if err != nil {
				return "", err
			}
			return l[0], nil
		}
		if !interactive() {
			return "", needInput("The new password", `printf '%s\n' "$NEW" | `+asRoot(resetCommand, data)+" --password-stdin")
		}
		return newPasswordTwice(check)
	})
	if err != nil {
		return err
	}
	if flagJSON {
		return printJSON(done)
	}
	stdout.step("", gOK, "The new password is set. Sign in as "+done.Email)
	stdout.note("", fmt.Sprintf("Browsers signed out: %d. %s", done.Ended, passwordStays))
	return nil
}
