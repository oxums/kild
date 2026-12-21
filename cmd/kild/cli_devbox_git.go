package main

// kild devbox git-credentials (D306): your own token per git host, which git
// in your dev boxes uses to push (the project's source gives them a
// read-only credential). Maps onto /v1/me/git-credentials; the token is read
// without echo or from --stdin, and never printed back.

import (
	"encoding/json"
	"net/http"
	"net/url"
	"time"

	"github.com/spf13/cobra"
)

type apiGitCredential struct {
	Host       string     `json:"host"`
	Username   string     `json:"username"`
	Hint       string     `json:"hint"`
	CreatedAt  time.Time  `json:"createdAt"`
	UpdatedAt  time.Time  `json:"updatedAt"`
	LastUsedAt *time.Time `json:"lastUsedAt"`
	RejectedAt *time.Time `json:"rejectedAt"`
}

type apiDevboxGit struct {
	State   string `json:"state"`
	Host    string `json:"host"`
	Message string `json:"message"`
}

// gitCredUse is a credential's last use and refusal as people read them.
func gitCredUse(c apiGitCredential) string {
	switch {
	case c.RejectedAt != nil:
		return "refused " + ago(*c.RejectedAt) + ": replace it"
	case c.LastUsedAt != nil:
		return "used " + ago(*c.LastUsedAt)
	}
	return "never used"
}

func gitCredsCmd() *cobra.Command {
	gc := &cobra.Command{
		Use:     "git-credentials",
		Aliases: []string{"git-credential", "git-creds"},
		Short:   "Your git credentials: a token per git host, so git in your dev boxes can push",
		Long: `Dev boxes clone with the project source's read-only credential. To push, add a personal access
token of your own for the repository's host (GitHub: a fine-grained token with Contents read and write).
Git in every dev box of yours gets it for that host (devbox.git.personal_scope). Tokens are stored
encrypted and never shown again.`,
	}
	gc.AddCommand(verb(&cobra.Command{Use: "list", Aliases: []string{"ls"}, Short: "Your git credentials by host (never the tokens)", Args: cobra.NoArgs,
		Example: "  kild devbox git-credentials list",
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			var raw json.RawMessage
			if err := s.c.do(cmd.Context(), http.MethodGet, "/v1/me/git-credentials", nil, nil, &raw); err != nil {
				return err
			}
			var l struct {
				Items []apiGitCredential `json:"items"`
			}
			if printed, err := rawOut(raw, &l); printed || err != nil {
				return err
			}
			if len(l.Items) == 0 {
				stdout.step("", gInfo, "No git credentials. Add one so your dev boxes can push: kild devbox git-credentials add github.com")
				return nil
			}
			var cells [][]string
			for _, c := range l.Items {
				g := gOK
				if c.RejectedAt != nil {
					g = gFail
				}
				user := c.Username
				if user == "" {
					user = stdout.paint(rDim, "x-access-token")
				}
				cells = append(cells, []string{stdout.glyph(g) + " " + c.Host, user, c.Hint, "set " + ago(c.UpdatedAt), gitCredUse(c)})
			}
			table(stdout, []string{"  HOST", "USERNAME", "TOKEN", "", ""}, cells)
			return nil
		}}))

	var user string
	var fromStdin bool
	add := &cobra.Command{Use: "add <host>", Aliases: []string{"set"}, Short: "Add or replace your token for a git host (asked without echo, or --stdin)", Args: cobra.ExactArgs(1),
		Example: `  kild devbox git-credentials add github.com
  kild devbox git-credentials add git.example.com:8443 --username me
  echo "$GITHUB_TOKEN" | kild devbox git-credentials add github.com --stdin`,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			rerun := "kild devbox git-credentials add " + args[0]
			tok, err := readSecret("token", "Token for "+args[0]+" (a personal access token with write access)", "stdin", rerun, fromStdin)
			if err != nil {
				return err
			}
			var c apiGitCredential
			if err := s.c.do(cmd.Context(), http.MethodPost, "/v1/me/git-credentials", nil, map[string]string{"host": args[0], "username": user, "token": tok}, &c); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(c)
			}
			stdout.step("saved", gOK, c.Host+stdout.dot()+c.Hint)
			stdout.note("", "Git in your dev boxes now pushes to "+c.Host+" with it; running ones too, no rebuild needed.")
			return nil
		}}
	add.Flags().StringVar(&user, "username", "", "your username on the host (Forgejo, Gitea and Bitbucket need it; GitHub and GitLab take any)")
	add.Flags().BoolVar(&fromStdin, "stdin", false, "read the token from standard input")
	gc.AddCommand(verb(add))

	rm := &cobra.Command{Use: "remove <host>", Aliases: []string{"rm", "delete"}, Short: "Forget your token for a git host", Args: cobra.ExactArgs(1),
		Example: "  kild devbox git-credentials remove github.com --yes",
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			ok, err := confirm("remove", "Remove your token for "+args[0]+"? Pushes from your dev boxes there fail until you add one again", false)
			if err != nil {
				return err
			}
			if !ok {
				return &cliError{What: "Not removed", Why: "Removing needs a yes, and there was none (no terminal, or you said no).", Fix: "Run it again with --yes:", Cmd: "kild devbox git-credentials remove " + args[0] + " --yes", Code: "confirmation_required"}
			}
			if err := s.c.do(cmd.Context(), http.MethodDelete, "/v1/me/git-credentials/"+url.PathEscape(args[0]), nil, nil, nil); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(map[string]string{"removed": args[0]})
			}
			stdout.step("removed", gOK, args[0])
			stdout.note("", "Revoke the token on "+args[0]+" too if it may have leaked.")
			return nil
		}}
	gc.AddCommand(verb(rm))
	return gc
}
