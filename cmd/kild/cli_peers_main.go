package main

// kild peers main: one instance, chosen by the admins, signs people in on the others (core/peerauth and
// core/sso/main.go, D388). offer belongs to the main instance; use, off and cut-off to one that uses it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type apiMain struct {
	State       string      `json:"state"`
	Name        string      `json:"name"`
	URL         string      `json:"url"`
	Title       string      `json:"title"`
	Detail      string      `json:"detail"`
	SilentSince *time.Time  `json:"silentSince"`
	End         *apiMainEnd `json:"end"`
	Connected   int         `json:"connected"`
	Sessions    int         `json:"sessions"`
	Made        int         `json:"made"`
	Accesses    int         `json:"accesses"`
	Accounts    int         `json:"accounts"`
	Admins      string      `json:"admins"`
}

type apiMainEnd struct {
	At       time.Time `json:"at"`
	By       string    `json:"by"`
	Sessions int       `json:"sessions"`
	Made     int       `json:"made"`
	Accesses int       `json:"accesses"`
	SignIns  int       `json:"signIns"`
	Accounts int       `json:"accounts"`
}

func (e apiMainEnd) String() string {
	made, accesses := "access tokens, terminal links and tunnels", "accesses"
	if e.Made == 1 {
		made = "access token, terminal link or tunnel"
	}
	if e.Accesses == 1 {
		accesses = "access"
	}
	return fmt.Sprintf("%s, %d %s made in them and %d %s", plural(e.Sessions, "session"), e.Made, made, e.Accesses, accesses)
}

// staying names what a cut-off does not end.
func (e apiMainEnd) staying() string {
	s := "Accounts, rights and passwords stay."
	if e.Accounts > 0 {
		s += fmt.Sprintf(" People who came through it made %s here themselves, and nobody checked the address: look under Team, Users.", plural(e.Accounts, "account"))
	}
	return s
}

// hostCut is a cut-off on the server itself, as --json prints it: like the API's answer, and with the database it
// was done in.
type hostCut struct {
	State    string      `json:"state"`
	Name     string      `json:"name"`
	End      *apiMainEnd `json:"end"`
	Database string      `json:"database,omitempty"`
	InUse    bool        `json:"inUse"` // a server has it open, or that cannot be seen from here
}

// cutOffHere works on a data directory of this machine (cli_peers_main_host.go). ask gets what would end.
// nil: the client-only build.
var cutOffHere func(ctx context.Context, dataDir string, ask func(hostCut) error) (*hostCut, error)

const signInWithPassword = "Everybody signs in here with their password for this instance."

func peersMainCmd() *cobra.Command {
	main := &cobra.Command{
		Use:   "main",
		Short: "One sign-in for all of them: the main instance signs people in on the others",
		Long: `One of your instances can sign people in on the others with the account they have
there. Each of the others decides that for itself: an admin of the main instance
makes a setup code, an admin of the other one enters it. Rights stay what they
are on each instance, and signing in there with a password goes on working.`,
		Example: `  kild peers main offer Basel          on the main instance
  kild peers main use kild_main_...    on Basel, with the code from there
  kild peers main cut-off              on Basel, when the main one was taken over`,
		Args: cobra.NoArgs, RunE: peersMainStatus,
	}
	add := func(c *cobra.Command) *cobra.Command { main.AddCommand(cli(clientFlags(c))); return c }
	add(&cobra.Command{Use: "status", Short: "Who signs people in where", Args: cobra.NoArgs, RunE: peersMainStatus})
	add(&cobra.Command{Use: "offer <name|address>", Short: "On the main instance: let people sign in on another one with their account here",
		Long: `Makes a setup code for one instance of the page. An admin of that instance enters
it there, with kild peers main use or on its Instances page. It works once, only
there, and for as long as peers.signin.offer.ttl says.`,
		Args: cobra.ExactArgs(1), ValidArgsFunction: completePeers, RunE: peersMainOffer})
	add(&cobra.Command{Use: "use [setup code]", Short: "On another instance: let people sign in here with their account of the main one",
		Long: `Says first what it means, then asks. Without a code it switches the main instance
that was switched off here on again.`,
		Args: cobra.MaximumNArgs(1), RunE: peersMainUse})
	add(&cobra.Command{Use: "off [name|address]", Short: "Switch it off: here, or on the main instance for one of the others",
		Long: `Without a name: nobody signs in here through the main instance any more, and
whoever did is signed out. Accounts stay connected for the day you switch it on
again with kild peers main use. The main instance is not asked.

With a name, on the main instance: people do not sign in there with their account
here any more.`,
		Args: cobra.MaximumNArgs(1), ValidArgsFunction: completePeers, RunE: peersMainOff})
	var data string
	cut := add(&cobra.Command{Use: "cut-off", Short: "The main instance was taken over: end everything that came through it, at once",
		Long: `Ends every session that came through the main instance, the access tokens,
terminal links and tunnels made in them, and every access that the Instances page
of another Kild has here. The main instance is not asked, and comes back only with
a new setup code. Accounts, rights and passwords stay.

On the server itself it works on the data directory, whether Kild runs or not, so
it needs no session, no token and no master key. It says which database it
changes. When only Kild's service knows where that is, give this command the same
KILD_STORE_ENGINE and KILD_STORE_URL. Anywhere else it asks the instance this CLI
is linked to.`,
		Example: "  sudo kild peers main cut-off\n  sudo kild peers main cut-off --data /var/lib/kild-staging\n  sudo kild peers main cut-off --yes      without a question, for a script",
		Args:    cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return peersMainCutOff(cmd, data) }})
	cut.Flags().StringVar(&data, "data", "", "work on this data directory (default on the server: the one of the instance here); env KILD_DATA_DIR")
	return cli(clientFlags(main))
}

func ended(at time.Time, by string) string {
	if by == "" {
		by = "somebody on the server"
	}
	return "on " + at.Local().Format("Jan 2 15:04") + " by " + by
}

func peersMainStatus(cmd *cobra.Command, _ []string) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	raw := map[string]json.RawMessage{}
	var m apiMain
	var i struct {
		Enabled bool   `json:"enabled"`
		Title   string `json:"title"`
		Detail  string `json:"detail"`
		Clients []struct {
			PeerID     string     `json:"peerId"`
			State      string     `json:"state"`
			OfferUntil *time.Time `json:"offerUntil"`
			Everyone   bool       `json:"everyone"`
			People     []string   `json:"people"`
			SignedIn   int        `json:"signedIn"`
		} `json:"clients"`
		Untold []struct {
			Instance string    `json:"instance"`
			Name     string    `json:"name"`
			Until    time.Time `json:"until"`
		} `json:"untold"`
	}
	for name, into := range map[string]any{"main": &m, "issuer": &i} {
		var r json.RawMessage
		if err := c.do(cmd.Context(), http.MethodGet, "/v1/peers/"+name, nil, nil, &r); err != nil {
			return err
		}
		if err := json.Unmarshal(r, into); err != nil {
			return err
		}
		raw[name] = r
	}
	if flagJSON {
		return printJSON(raw)
	}
	if i.Enabled {
		stdout.step("", gOK, "This instance signs people in on others")
		if i.Title != "" {
			stdout.step("", gWarn, i.Title)
			stdout.note("", i.Detail)
		}
		if len(i.Clients) == 0 {
			stdout.note("", "On none yet. Make a setup code: kild peers main offer <name>")
			return nil
		}
		l, _, err := getPeers(cmd.Context(), c)
		if err != nil {
			return err
		}
		rows := [][]string{}
		for _, x := range i.Clients {
			name, state, who := x.PeerID, stdout.paint(rGreen, "uses it"), "everybody"
			if p := peerRef(l.Items, x.PeerID); p != nil {
				name = p.Peer.Name
			}
			switch {
			case x.State == "offered" && x.OfferUntil != nil:
				state = "setup code until " + x.OfferUntil.Local().Format("15:04")
			case x.State == "left":
				state = stdout.paint(rDim, "stopped using it")
			}
			if !x.Everyone {
				who = fmt.Sprintf("%d people", len(x.People))
				if len(x.People) == 1 {
					who = "1 person"
				}
			}
			rows = append(rows, []string{name, state, who, fmt.Sprint(x.SignedIn)})
		}
		table(stdout, []string{"INSTANCE", "STATE", "WHO MAY", "SIGNED IN"}, rows)
		for _, u := range i.Untold {
			stdout.step("", gWarn, fmt.Sprintf("%s could not be told that %s left. A session there ends by %s.", u.Instance, u.Name, u.Until.Local().Format("Jan 2 15:04")))
		}
		return nil
	}
	switch m.State {
	case "none":
		stdout.step("", gInfo, "Nobody signs in here through another Kild, and this one signs nobody in on others.")
		stdout.note("", "Make this the main instance: kild peers main offer <name>")
		stdout.note("", "Use another one as it:      kild peers main use <setup code>")
	case "off":
		stdout.step("", gInfo, m.Name+" was switched off "+ended(m.End.At, m.End.By)+". "+signInWithPassword)
		stdout.note("", "Switch it on again: kild peers main use")
	case "cut_off":
		stdout.step("", gInfo, m.Name+" was cut off "+ended(m.End.At, m.End.By)+". "+signInWithPassword)
		stdout.note("", "It ended "+m.End.String()+".")
		stdout.note("", "The audit log of such sessions: kild audit --kind main")
	default:
		stdout.step("", gOK, "People sign in here with accounts of "+m.Name+stdout.paint(rDim, stdout.dot()+m.URL))
		if m.Title != "" {
			stdout.step("", gWarn, m.Title)
			stdout.note("", m.Detail)
		}
		stdout.note("", fmt.Sprintf("Accounts connected: %d. Signed in that way now: %d.", m.Connected, m.Sessions))
	}
	return nil
}

func peersMainOffer(cmd *cobra.Command, args []string) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	p, err := findPeer(cmd.Context(), c, args[0])
	if err != nil {
		return err
	}
	var o struct {
		Code      string    `json:"code"`
		ExpiresAt time.Time `json:"expiresAt"`
		Command   string    `json:"command"`
		Name      string    `json:"name"`
		Page      string    `json:"page"`
	}
	offer := func() error {
		return c.do(cmd.Context(), http.MethodPost, peerPath(p, "/signin/offer"), nil, nil, &o)
	}
	err = offer()
	if ce, ok := errors.AsType[*cliError](err); ok && ce.Code == "issuer_off" {
		if yes, askErr := confirm("main", "This instance signs nobody in on others yet. Switch that on?", false); askErr != nil || !yes {
			return errors.Join(askErr, err)
		}
		if err := c.do(cmd.Context(), http.MethodPatch, "/v1/peers/issuer", nil, map[string]bool{"enabled": true}, nil); err != nil {
			return err
		}
		err = offer()
	}
	if err != nil {
		return err
	}
	if flagJSON {
		return printJSON(o)
	}
	stdout.step("", gOK, "Setup code for "+o.Name+". It works once, until "+o.ExpiresAt.Local().Format("15:04"))
	stdout.note("", "An admin of "+o.Name+" runs this there, or enters the code at "+o.Page)
	stdout.printf("\n  %s\n\n", stdout.paint(rAccent, o.Command)) // never wrapped: stays copyable
	return nil
}

func peersMainUse(cmd *cobra.Command, args []string) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	var out struct {
		Plan struct {
			Name   string `json:"name"`
			URL    string `json:"url"`
			Admins string `json:"admins"`
			Moved  bool   `json:"moved"`
			Stay   int    `json:"stay"`
			Again  int    `json:"again"`
		} `json:"plan"`
		Main apiMain `json:"main"`
	}
	body := map[string]any{}
	if len(args) == 1 {
		body["code"] = strings.Join(strings.Fields(args[0]), "")
		if body["code"] == "" { // "$CODE" that is not set must not mean "switch on again"
			return &cliError{What: "Which setup code?", Why: "It is empty.", Fix: "Make one on the main instance:", Cmd: "kild peers main offer <name of this instance there>", Code: "bad_setup_code"}
		}
		if err := c.do(cmd.Context(), http.MethodPut, "/v1/peers/main", nil, map[string]any{"code": body["code"], "check": true}, &out); err != nil {
			return err
		}
		p := out.Plan
		stderr.step("", gInfo, p.Name+" ("+p.URL+") would sign people in here.")
		stderr.note("", "Whoever runs it can sign in here as anyone who connects an account, except where you ask for this instance's password.")
		stderr.note("", map[string]string{
			"confirm": "Owners and admins enter their password for this instance, once per browser and peers.signin.confirm_every.",
			"allow":   "Owners and admins are not asked for their password either: peers.signin.admins is allow.",
			"never":   "Owners and admins do not come in this way: peers.signin.admins is never.",
		}[p.Admins])
		stderr.note("", "Nobody gets rights here that you did not give them.")
		switch {
		case p.Moved:
			stderr.note("", fmt.Sprintf("It is the main instance you have, at a new address. Accounts that stay connected: %d.", p.Stay))
		case p.Again > 0:
			stderr.note("", fmt.Sprintf("It is another one than before. Accounts that have to be connected again: %d.", p.Again))
		}
		if yes, err := confirm("main", "Let people sign in here with accounts of "+p.Name+"?", false); err != nil {
			return err
		} else if !yes {
			stderr.step("", gCancel, "Nothing changed. Without a terminal to ask in, add --yes.")
			return nil
		}
	}
	var raw json.RawMessage
	if err := c.do(cmd.Context(), http.MethodPut, "/v1/peers/main", nil, body, &raw); err != nil {
		return err
	}
	if printed, err := rawOut(raw, &out); printed || err != nil {
		return err
	}
	stdout.step("", gOK, "People sign in here with accounts of "+out.Main.Name)
	stdout.note("", "The first time they connect their account, with their password for this instance.")
	return nil
}

func peersMainOff(cmd *cobra.Command, args []string) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	var raw json.RawMessage
	if len(args) == 1 {
		p, err := findPeer(cmd.Context(), c, args[0])
		if err != nil {
			return err
		}
		if !p.Main {
			if yes, err := confirm("main", "Stop signing people in on "+p.Peer.Name+" with their account here? To start again it needs a new setup code.", false); err != nil {
				return err
			} else if !yes {
				stderr.step("", gCancel, "Nothing changed. Without a terminal to ask in, add --yes.")
				return nil
			}
			if err := c.do(cmd.Context(), http.MethodDelete, peerPath(p, "/signin"), url.Values{"confirm": {"true"}}, nil, &raw); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(raw)
			}
			stdout.step("", gOK, "Nobody signs in on "+p.Peer.Name+" with their account here any more")
			stdout.note("", "Whoever is signed in there stays so until that session ends.")
			return nil
		}
	}
	if err := c.do(cmd.Context(), http.MethodDelete, "/v1/peers/main", nil, nil, &raw); err != nil {
		return err
	}
	var m apiMain
	if printed, err := rawOut(raw, &m); printed || err != nil {
		return err
	}
	stdout.step("", gOK, "Nobody signs in here through "+m.Name+" any more")
	if m.End != nil && m.End.Sessions > 0 {
		stdout.note("", plural(m.End.Sessions, "session")+" ended.")
	}
	stdout.note("", signInWithPassword+" Switch it on again: kild peers main use")
	return nil
}

// hostData is the data directory that cut-off works on, "" to ask an instance over its API: somebody says
// which one they mean, or this is not the machine it runs on.
func hostData(cmd *cobra.Command, data string) string {
	switch l, _ := findLink("."); {
	case cmd.Flags().Changed("data"):
		return data
	case cf.server != "" || cf.token != "" || instanceRef() != "" || l != nil && l.Server != "":
		return ""
	case data != "": // KILD_DATA_DIR
		return data
	}
	if r, err := detectMode(); err == nil && r.Mode == modeInstance {
		if m, ok := r.Instance(); ok {
			return firstNonEmpty(m.DataDir, defaultDataDir())
		}
	}
	return ""
}

const (
	cutOffCommand = "kild peers main cut-off"
	notInUse      = "No running Kild has this database open. If yours runs, it uses another one: name its data directory with --data, or give this command the KILD_STORE_ENGINE and KILD_STORE_URL of its service."
)

// asRoot is a command of this machine once more, as root and on the same database. sudo passes no variables on by
// itself, and the address of a database has a password in it, so that one is not printed.
func asRoot(command, data string) string {
	s := "sudo "
	if os.Getenv("KILD_STORE_ENGINE") != "" || os.Getenv("KILD_STORE_URL") != "" {
		s += "--preserve-env=KILD_STORE_ENGINE,KILD_STORE_URL "
	}
	s += command
	if data != "" {
		s += " --data " + quoteArg(data)
	}
	return s
}

func peersMainCutOff(cmd *cobra.Command, data string) error {
	done := &hostCut{}
	// Yes or no, and not the name typed again: whoever runs the main instance chose that name.
	ask := func(c hostCut) error {
		stderr.step("", gWarn, "This ends "+c.End.String()+". It can't be undone.")
		stderr.note("", c.End.staying())
		rerun := cutOffCommand
		if c.Database != "" {
			rerun = asRoot(cutOffCommand, data)
			stderr.note("", "Database: "+c.Database)
			if !c.InUse {
				stderr.note("", notInUse)
			}
		}
		if yes, err := confirm("main", "Cut off "+c.Name+"?", false); err != nil {
			return err
		} else if !yes {
			return notConfirmed(rerun)
		}
		return nil
	}
	if dir := hostData(cmd, data); dir != "" {
		if cutOffHere == nil {
			return &cliError{What: "This kild cannot work on a data directory", Why: "It is the client-only build.", Fix: "Run it with the kild that the server runs, on that machine:", Cmd: "sudo " + cutOffCommand, Code: "slim"}
		}
		var err error
		if done, err = cutOffHere(cmd.Context(), dir, ask); err != nil {
			return err
		}
		if flagJSON {
			return printJSON(done)
		}
	} else {
		c, err := newClient(cmd, true)
		if err != nil {
			return err
		}
		var m apiMain
		if err := c.do(cmd.Context(), http.MethodGet, "/v1/peers/main", nil, nil, &m); err != nil {
			return err
		}
		if m.State != "none" { // or the server says that there is none
			if err := ask(hostCut{Name: m.Name, End: &apiMainEnd{Sessions: m.Sessions, Made: m.Made, Accesses: m.Accesses, Accounts: m.Accounts}}); err != nil {
				return err
			}
		}
		var raw json.RawMessage
		if err := c.do(cmd.Context(), http.MethodPost, "/v1/peers/main/cut-off", url.Values{"confirm": {"true"}}, nil, &raw); err != nil {
			return err
		}
		if printed, err := rawOut(raw, &m); printed || err != nil {
			return err
		}
		done.Name, done.End = m.Name, m.End
	}
	stdout.step("", gOK, done.Name+" is cut off")
	if done.Database != "" {
		stdout.note("", "In "+done.Database+".")
	}
	if done.End != nil {
		stdout.note("", "It ended "+done.End.String()+". "+done.End.staying())
	}
	stdout.note("", signInWithPassword)
	stdout.note("", "The audit log of such sessions: kild audit --kind main")
	return nil
}
