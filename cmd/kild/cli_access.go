package main

// kild access: a service's access policy (who may open it), its shared
// password, machine tokens and sign-out (core/api ops_access.go, D199). The
// policy is service config (access): kild access set, edit, apply and reset
// change it like the dashboard does (cli_access_edit.go, D305).

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type cliAllow struct {
	Provider string   `json:"provider,omitempty" yaml:"provider,omitempty"` // sso only
	Allow    []string `json:"allow,omitempty" yaml:"allow,omitempty"`
}

type cliAccessToken struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	CreatedBy string    `json:"createdBy"`
	CreatedAt time.Time `json:"createdAt"`
}

type cliAccess struct {
	Policy      cliPolicy `json:"policy"`
	Own         bool      `json:"own"`
	FromDefault bool      `json:"fromDefault"`
	Default     *struct {
		Policy       cliPolicy `json:"policy"`
		PreviewsOnly bool      `json:"previewsOnly"`
	} `json:"default"` // the one that applies here, wherever it was set
	DefaultFrom *struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	} `json:"defaultFrom"`
	Status *struct {
		HasPassword   bool             `json:"hasPassword"`
		PasswordSetAt *time.Time       `json:"passwordSetAt"`
		SignedOutAt   *time.Time       `json:"signedOutAt"`
		Tokens        []cliAccessToken `json:"tokens"`
	} `json:"status"`
	Ready struct {
		Email        bool              `json:"email"`
		PublicURL    bool              `json:"publicUrl"`
		SSO          []json.RawMessage `json:"sso"`
		Tailscale    bool              `json:"tailscale"`
		Routers      bool              `json:"routers"`
		ReservedPath string            `json:"reservedPath"`
	} `json:"ready"`
	SignIn  string   `json:"signIn"`
	CanEdit bool     `json:"canEdit"`
	Suggest []string `json:"suggest"`
}

// followed names the default the service follows ("the shop project's default").
func (a cliAccess) followed() string {
	switch f := a.DefaultFrom; {
	case f == nil:
		return "the default" // none is set, or the server is older than defaultFrom
	case f.Kind == "instance":
		return "the instance's default"
	default:
		return "the " + f.Name + " " + f.Kind + "'s default"
	}
}

func allowText(m *cliAllow, anyone string) string {
	if len(m.Allow) == 0 {
		return anyone
	}
	return strings.Join(m.Allow, ", ")
}

// accessProblems lists what the policy needs that this instance or service lacks.
func accessProblems(a cliAccess, svc string) []cliError {
	m := a.Policy.Methods
	var out []cliError
	if !a.Policy.Protected {
		return nil
	}
	if m.Password && (a.Status == nil || !a.Status.HasPassword) {
		out = append(out, cliError{What: "No password is set", Why: "The policy lets visitors in with a password, and there is none yet.", Cmd: "kild access password set " + svc})
	}
	if m.Email != nil && !a.Ready.Email {
		out = append(out, cliError{What: "Emailed codes can't be sent", Why: "notify.smtp.host is not set.", Cmd: "kild config set notify.smtp.host smtp.example.com"})
	}
	if (m.Kild != nil || m.SSO != nil) && !a.Ready.PublicURL {
		out = append(out, cliError{What: "Kild accounts and single sign-on can't hand the sign-in over", Why: "server.public_url is not set.", Cmd: "kild config set server.public_url https://kild.example.com"})
	}
	if m.SSO != nil && len(a.Ready.SSO) == 0 {
		out = append(out, cliError{What: "No single sign-on provider is enabled", Why: "The policy lets people in through single sign-on.", Fix: "Add one in the dashboard: Settings › Single sign-on."})
	}
	if m.Tailscale != nil && !a.Ready.Tailscale {
		out = append(out, cliError{What: "Tailnet identities are not trusted", Why: "They are only while net.publish.exposure_only is on (otherwise a request could skip the Tailscale front).", Cmd: "kild config set net.publish.exposure_only true"})
	}
	if !a.Ready.Routers {
		out = append(out, cliError{What: "A router can't run access checks", Why: "Every enabled router must support them before a protected service is served.", Fix: "Update it in Settings › Components, or see:", Cmd: "kild components"})
	}
	if m.Tokens && (a.Status == nil || len(a.Status.Tokens) == 0) {
		out = append(out, cliError{What: "Machine tokens are on but there are none", Why: "Programs have nothing to send yet.", Cmd: "kild access tokens create <name> " + svc})
	}
	return out
}

func printServiceAccess(a cliAccess, svc string) {
	p := a.Policy
	from := "its own policy"
	if a.FromDefault {
		from = a.followed()
	}
	if !p.Protected {
		what := "public: anyone can open it"
		if a.Own || a.FromDefault {
			what += " (" + from + " turns protection off)"
		}
		stdout.step("access", gInfo, what)
	} else {
		stdout.step("access", gOK, "protected by "+from)
		m := p.Methods
		var ways []string
		if m.Password {
			ways = append(ways, "a shared password")
		}
		if m.Email != nil {
			ways = append(ways, "an emailed code ("+allowText(m.Email, "anyone")+")")
		}
		if m.Kild != nil {
			ways = append(ways, "a Kild account ("+allowText(m.Kild, "project members")+")")
		}
		if m.SSO != nil {
			prov := "any provider"
			if m.SSO.Provider != "" {
				prov = m.SSO.Provider
			}
			ways = append(ways, "single sign-on via "+prov+" ("+allowText(m.SSO, "anyone it signs in")+")")
		}
		if m.Tailscale != nil {
			ways = append(ways, "Tailscale ("+allowText(m.Tailscale, "the whole tailnet")+")")
		}
		if m.Tokens {
			ways = append(ways, "machine tokens")
		}
		if len(m.Addresses) > 0 {
			ways = append(ways, "addresses "+strings.Join(m.Addresses, ", "))
		}
		if len(ways) == 0 {
			ways = []string{"nothing: no one can get in"}
		}
		stdout.step("in", gNone, strings.Join(ways, stdout.dot()))
		scope := "every domain and path"
		if len(p.Hosts) > 0 || len(p.Paths) > 0 {
			scope = strings.Join(append(append([]string{}, p.Hosts...), p.Paths...), ", ")
		}
		stdout.step("covers", gNone, scope)
		if len(p.Bypass) > 0 {
			stdout.step("bypass", gNone, strings.Join(p.Bypass, ", "))
		}
		if p.Session > 0 {
			stdout.step("session", gNone, (time.Duration(p.Session) * time.Second).String())
		}
		if a.SignIn != "" {
			stdout.step("sign-in", gNone, a.SignIn)
		}
	}
	if st := a.Status; st != nil {
		pw := "not set"
		if st.HasPassword {
			pw = "set"
			if st.PasswordSetAt != nil {
				pw += " " + ago(*st.PasswordSetAt)
			}
		}
		stdout.step("password", gNone, pw)
		stdout.step("tokens", gNone, plural(len(st.Tokens), "token"))
		for _, t := range st.Tokens {
			stdout.step("", gNone, t.Name+stdout.paint(rDim, stdout.dot()+"made "+ago(t.CreatedAt)+stdout.dot()+t.ID))
		}
		if st.SignedOutAt != nil {
			stdout.step("signout", gNone, "everyone was signed out "+ago(*st.SignedOutAt))
		}
	}
	printAccessProblems(a, svc)
	if p.Protected && len(a.Suggest) > 0 {
		stdout.step("", gInfo, "Worth letting through without a sign-in (bypass): "+strings.Join(a.Suggest, ", "))
	}
	if !a.CanEdit {
		stdout.note("", "You can read this policy but not change it (you need edit rights on the environment).")
		return
	}
	stdout.note("", "Change it: kild access set "+quoteArg(svc)+" --help, kild access edit "+quoteArg(svc)+", the dashboard's Access settings, or .kild/project.yaml.")
}

func printAccessProblems(a cliAccess, svc string) {
	for _, pr := range accessProblems(a, svc) {
		stdout.step("", gWarn, pr.What+": "+pr.Why)
		if pr.Fix != "" {
			stdout.note("", "Fix: "+pr.Fix)
		}
		if pr.Cmd != "" {
			stdout.printf("%s   %s\n", stdout.label(""), stdout.paint(rAccent, pr.Cmd))
		}
	}
}

func init() {
	accessCmd := &cobra.Command{
		Use:   "access [service]",
		Short: "Who may open a service: its policy, password, machine tokens and sign-out",
		Long: "Shows the access policy that applies (the service's own, else the default of its project, workspace or the instance), whether a password is set, its machine tokens " +
			"and what the instance still lacks for it, with the fix. Change the policy with set (flags), edit (your editor), apply -f (a file) " +
			"or reset (follow the default): each applies like the dashboard's Access tab, or only stages with --stage.",
		Example: `  kild access web
  kild access set web --protect --add-method kild --add-bypass /healthz
  kild access edit web
  kild access password set web
  kild access tokens create ci-smoke web
  kild access sign-out-all web`,
		Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, r, err := accessTarget(cmd, firstOr(args, ""))
			if err != nil {
				return err
			}
			var a cliAccess
			if err := s.c.do(cmd.Context(), http.MethodGet, accessPath(r, ""), nil, nil, &a); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(a)
			}
			printServiceAccess(a, r.Name)
			return nil
		}}
	envRefFlags(accessCmd)

	signOut := &cobra.Command{Use: "sign-out-all [service]", Short: "End every visitor's session (asks first; --yes for scripts)", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, r, err := accessTarget(cmd, firstOr(args, ""))
			if err != nil {
				return err
			}
			ok, err := mustConfirm("Sign everyone out of "+r.Name+"?", "Every session ends at its next request; people with a Kild account or single sign-on get back in without a prompt if they still qualify.", "kild access sign-out-all "+r.Name)
			if err != nil || !ok {
				return err
			}
			if err := s.c.do(cmd.Context(), http.MethodPost, "/v1/services/"+url.PathEscape(r.ID)+"/access/sign-out-all", url.Values{"confirm": {"true"}}, nil, nil); err != nil {
				return err
			}
			stdout.step(r.Name, gOK, "everyone is signed out")
			return nil
		}}

	password := &cobra.Command{Use: "password", Short: "The shared password visitors type"}
	var pwStdin bool
	pwSet := &cobra.Command{Use: "set [service]", Short: "Set or change it (asked without echo, or --stdin); signs out those who used the old one", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		Example: "  kild access password set web\n  echo \"$PASSWORD\" | kild access password set web --stdin",
		RunE: func(cmd *cobra.Command, args []string) error {
			s, r, err := accessTarget(cmd, firstOr(args, ""))
			if err != nil {
				return err
			}
			pw, err := readSecret("password", "New password for "+r.Name+" (8 to 200 characters)", "stdin", "kild access password set "+r.Name, pwStdin)
			if err != nil {
				return err
			}
			var a cliAccess
			if err := s.c.do(cmd.Context(), http.MethodPut, accessPath(r, "/password"), nil, map[string]string{"password": pw}, &a); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(a)
			}
			stdout.step(r.Name, gOK, "password set")
			if !a.Policy.Protected || !a.Policy.Methods.Password {
				stdout.note("", "The policy does not let visitors in with a password yet: kild access set "+quoteArg(r.Name)+" --protect --add-method password")
			}
			return nil
		}}
	pwSet.Flags().BoolVar(&pwStdin, "stdin", false, "read the password from standard input")
	pwRemove := &cobra.Command{Use: "remove [service]", Short: "Remove it; those signed in with it are signed out (asks first)", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, r, err := accessTarget(cmd, firstOr(args, ""))
			if err != nil {
				return err
			}
			ok, err := mustConfirm("Remove the password of "+r.Name+"?", "Visitors can no longer sign in with it, and those who did are signed out.", "kild access password remove "+r.Name)
			if err != nil || !ok {
				return err
			}
			if err := s.c.do(cmd.Context(), http.MethodDelete, accessPath(r, "/password"), url.Values{"confirm": {"true"}}, nil, nil); err != nil {
				return err
			}
			stdout.step(r.Name, gOK, "password removed")
			return nil
		}}
	for _, c := range []*cobra.Command{pwSet, pwRemove} {
		password.AddCommand(cli(clientFlags(c)))
	}

	tokens := &cobra.Command{Use: "tokens", Short: "Machine tokens: programs send one as Authorization: Bearer"}
	tList := &cobra.Command{Use: "list [service]", Short: "Tokens by name (their values are never shown again)", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, r, err := accessTarget(cmd, firstOr(args, ""))
			if err != nil {
				return err
			}
			var a cliAccess
			if err := s.c.do(cmd.Context(), http.MethodGet, accessPath(r, ""), nil, nil, &a); err != nil {
				return err
			}
			var ts []cliAccessToken
			if a.Status != nil {
				ts = a.Status.Tokens
			}
			if flagJSON {
				return printJSON(ts)
			}
			if len(ts) == 0 {
				stdout.step("tokens", gInfo, "None yet. Make one: kild access tokens create <name> "+r.Name)
			}
			for _, t := range ts {
				stdout.step("", gInfo, t.Name+stdout.dot()+"made "+ago(t.CreatedAt)+stdout.dot()+t.ID)
			}
			return nil
		}}
	tCreate := &cobra.Command{Use: "create <name> [service]", Short: "Make a token; its value is shown once", Example: "  kild access tokens create ci-smoke web", Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, r, err := accessTarget(cmd, firstOr(args[1:], ""))
			if err != nil {
				return err
			}
			var out struct {
				Token cliAccessToken `json:"token"`
				Value string         `json:"value"`
			}
			if err := s.c.do(cmd.Context(), http.MethodPost, accessPath(r, "/tokens"), nil, map[string]string{"name": args[0]}, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			stdout.step(args[0], gOK, "token made for "+r.Name+stdout.dot()+out.Token.ID)
			bigLine(out.Value)
			stdout.step("", gWarn, "Copy it now: Kild keeps only its hash and can't show it again.")
			stdout.note("", "Programs send it as Authorization: Bearer <token>. It works while the policy lets machine tokens in: kild access set "+quoteArg(r.Name)+" --add-method tokens")
			return nil
		}}
	tDelete := &cobra.Command{Use: "delete <token id> [service]", Short: "Delete a token; programs using it are refused (asks first)", Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, r, err := accessTarget(cmd, firstOr(args[1:], ""))
			if err != nil {
				return err
			}
			ok, err := mustConfirm("Delete token "+args[0]+"?", "Programs using it are refused from the next route sync.", "kild access tokens delete "+args[0]+" "+r.Name)
			if err != nil || !ok {
				return err
			}
			if err := s.c.do(cmd.Context(), http.MethodDelete, accessPath(r, "/tokens/"+url.PathEscape(args[0])), url.Values{"confirm": {"true"}}, nil, nil); err != nil {
				return err
			}
			stdout.step(args[0], gOK, "deleted")
			return nil
		}}
	for _, c := range []*cobra.Command{tList, tCreate, tDelete} {
		tokens.AddCommand(cli(clientFlags(c)))
	}

	accessCmd.AddCommand(cli(clientFlags(signOut)), cli(password), cli(tokens))
	accessCmd.AddCommand(accessEditCmds()...)
	root.AddCommand(cli(clientFlags(accessCmd)))
}

func accessTarget(cmd *cobra.Command, ref string) (*scope, treeRes, error) {
	s, err := newScope(cmd)
	if err != nil {
		return nil, treeRes{}, err
	}
	_, _, r, err := s.service(ref)
	return s, r, err
}

func accessPath(r treeRes, rest string) string {
	return "/v1/resources/" + url.PathEscape(r.ID) + "/access" + rest
}
