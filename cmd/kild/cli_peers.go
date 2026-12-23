package main

// kild peers: the other Kild instances on this one's Instances page (core/peers, D377). Not to be
// confused with kild instances, which are the ones this CLI itself is linked to.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type apiPeer struct {
	Peer struct {
		ID         string `json:"id"`
		InstanceID string `json:"instanceId"`
		Name       string `json:"name"`
		URL        string `json:"url"`
		Version    string `json:"version"`
		Watch      bool   `json:"watch"`
		State      struct {
			Up      bool      `json:"up"`
			Since   time.Time `json:"since"`
			Problem string    `json:"problem"`
		} `json:"state"`
	} `json:"peer"`
	Access struct {
		SignedIn bool   `json:"signedIn"`
		As       string `json:"as"`
	} `json:"access"`
}

type apiPeers struct {
	Enabled bool `json:"enabled"`
	Self    struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"self"`
	Items []apiPeer `json:"items"`
}

func init() {
	peers := &cobra.Command{
		Use:     "peers",
		Aliases: []string{"peer"},
		Short:   "Your other Kild instances: state, sign-in, watching, updates",
		Long: `The instances on this one's Instances page (Settings, Instances). Every one of
them stays its own; this is one place to see them, be told when one is silent and
update them one after the other. Everybody signs in on each instance themselves
and sees there what they may see there.

kild instances is something else: the instances this CLI is linked to. Take them
over with kild peers import.`,
		Example: `  kild peers
  kild peers add https://kild.example.com
  kild peers watch kild.example.com
  kild peers update --all`,
		Args: cobra.NoArgs, RunE: peersList,
	}
	add := func(c *cobra.Command) *cobra.Command { peers.AddCommand(cli(clientFlags(c))); return c }
	add(&cobra.Command{Use: "list", Aliases: []string{"ls"}, Short: "List them, as this instance last saw them", Args: cobra.NoArgs, RunE: peersList})

	var name string
	var noLogin bool
	a := add(&cobra.Command{Use: "add <address>", Short: "Put an instance on the page and sign in there", Example: "  kild peers add https://kild.example.com --name Frankfurt",
		Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error { return peersAdd(cmd, args[0], name, noLogin) }})
	a.Flags().StringVar(&name, "name", "", "what it is called here (default: what it calls itself)")
	a.Flags().BoolVar(&noLogin, "no-login", false, "don't sign in there now")

	on := func(use, short string, run func(cmd *cobra.Command, c *apiClient, p *apiPeer) error) *cobra.Command {
		return add(&cobra.Command{Use: use + " <name|address>", Short: short, Args: cobra.ExactArgs(1), ValidArgsFunction: completePeers, RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			p, err := findPeer(cmd.Context(), c, args[0])
			if err != nil {
				return err
			}
			return run(cmd, c, p)
		}})
	}
	on("login", "Sign in there, in the browser", func(cmd *cobra.Command, c *apiClient, p *apiPeer) error { return peersLogin(cmd.Context(), c, p) })
	on("check", "Ask it now, from this instance", func(cmd *cobra.Command, c *apiClient, p *apiPeer) error {
		return peerSay(cmd, c, http.MethodPost, p, "/check", nil)
	})
	var off bool
	on("watch", "Be told when it is silent, and when it is back", func(cmd *cobra.Command, c *apiClient, p *apiPeer) error {
		return peerSay(cmd, c, http.MethodPut, p, "/watch", map[string]bool{"watch": !off})
	}).Flags().BoolVar(&off, "off", false, "stop watching")
	on("remove", "Take it off the page and give everybody's access back", func(cmd *cobra.Command, c *apiClient, p *apiPeer) error {
		if err := confirmDanger("removing "+p.Peer.Name+" from the page (the instance itself keeps running)", p.Peer.Name, "kild peers remove "+p.Peer.URL); err != nil {
			return err
		}
		var out struct {
			Left []struct{ URL, Why string } `json:"left"`
		}
		if err := c.do(cmd.Context(), http.MethodDelete, peerPath(p, ""), url.Values{"confirm": {p.Peer.Name}}, nil, &out); err != nil {
			return err
		}
		if flagJSON {
			return printJSON(out)
		}
		stdout.step("", gOK, p.Peer.Name+" is off the page")
		for _, l := range out.Left {
			stdout.step("", gWarn, "Somebody's access could not be revoked there. Each person does it by hand at "+l.URL)
			stdout.step("", gNone, stdout.paint(rDim, l.Why))
		}
		return nil
	})

	var all bool
	var wait time.Duration
	up := add(&cobra.Command{Use: "update [name|address]", Short: "Install the newest Kild on one instance, or on all of them",
		Long: `Installs the newest release on an instance, with the access you gave when you
signed in there (tick "Install updates here" on the page where you allow it).

--all goes one after the other, this instance last. The next one starts only when
the last one runs the new version and answers. When one does not come back it
stops there and says which are updated.`,
		Args: cobra.MaximumNArgs(1), ValidArgsFunction: completePeers, RunE: func(cmd *cobra.Command, args []string) error {
			if all == (len(args) == 1) {
				return &cliError{What: "Which instance?", Why: "Name one, or say --all.", Fix: "See them:", Cmd: "kild peers list", Code: "peer_required"}
			}
			return peersUpdate(cmd, firstArg(args), wait)
		}})
	up.Flags().BoolVar(&all, "all", false, "every instance, this one last")
	up.Flags().DurationVar(&wait, "wait", 10*time.Minute, "how long one instance may take before it counts as failed")

	add(&cobra.Command{Use: "import", Short: "Add the instances this CLI is linked to", Args: cobra.NoArgs, RunE: peersImport})
	root.AddCommand(cli(clientFlags(peers)))
}

func peerPath(p *apiPeer, action string) string {
	return "/v1/peers/" + url.PathEscape(p.Peer.ID) + action
}

func getPeers(ctx context.Context, c *apiClient) (*apiPeers, json.RawMessage, error) {
	var raw json.RawMessage
	if err := c.do(ctx, http.MethodGet, "/v1/peers", nil, nil, &raw); err != nil {
		return nil, nil, err
	}
	var l apiPeers
	return &l, raw, json.Unmarshal(raw, &l)
}

// peerRef finds the one that ref names: its id, its name, its address, or the address without https://.
func peerRef(items []apiPeer, ref string) *apiPeer {
	bare := func(u string) string {
		if _, rest, ok := strings.Cut(u, "://"); ok {
			u = rest
		}
		host, _, _ := strings.Cut(strings.ToLower(u), "/")
		return host
	}
	for _, same := range []func(p *apiPeer) bool{
		func(p *apiPeer) bool { return p.Peer.ID == ref },
		func(p *apiPeer) bool { return strings.EqualFold(p.Peer.Name, ref) },
		func(p *apiPeer) bool { return bare(p.Peer.URL) == bare(ref) },
	} {
		if i := slices.IndexFunc(items, func(p apiPeer) bool { return same(&p) }); i >= 0 {
			return &items[i]
		}
	}
	return nil
}

func findPeer(ctx context.Context, c *apiClient, ref string) (*apiPeer, error) {
	l, _, err := getPeers(ctx, c)
	if err != nil {
		return nil, err
	}
	if p := peerRef(l.Items, ref); p != nil {
		return p, nil
	}
	names := []string{}
	for _, p := range l.Items {
		names = append(names, p.Peer.Name)
	}
	why := "No instance is on the page yet."
	if len(names) > 0 {
		why = "On the page are: " + strings.Join(names, ", ") + "."
	}
	return nil, &cliError{What: ref + " is not on the Instances page", Why: why, Fix: "Add it:", Cmd: "kild peers add https://kild.example.com", Code: "not_found"}
}

func completePeers(cmd *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	c, err := newClient(cmd, true)
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	l, _, err := getPeers(cmd.Context(), c)
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	out := []string{}
	for _, p := range l.Items {
		out = append(out, p.Peer.Name)
	}
	return out, cobra.ShellCompDirectiveNoFileComp
}

func peerRow(p *apiPeer) []string {
	state := stdout.paint(rGreen, "up")
	if !p.Peer.State.Up {
		state = stdout.paint(rRed, "no answer since "+p.Peer.State.Since.Local().Format("Jan 2 15:04"))
	}
	who := stdout.paint(rDim, "not signed in")
	if p.Access.SignedIn {
		who = p.Access.As
	}
	watch := "-"
	if p.Peer.Watch {
		watch = "watched"
	}
	return []string{p.Peer.Name, state, p.Peer.Version, who, watch, stdout.paint(rDim, p.Peer.URL)}
}

func peersList(cmd *cobra.Command, _ []string) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	l, raw, err := getPeers(cmd.Context(), c)
	if err != nil {
		return err
	}
	if flagJSON {
		_, err := os.Stdout.Write(append(raw, '\n'))
		return err
	}
	rows := [][]string{{l.Self.Name, stdout.paint(rGreen, "this one"), l.Self.Version, "", "-", stdout.paint(rDim, c.base.String())}}
	for i := range l.Items {
		rows = append(rows, peerRow(&l.Items[i]))
	}
	table(stdout, []string{"INSTANCE", "STATE", "VERSION", "SIGNED IN AS", "WATCH", "ADDRESS"}, rows)
	switch {
	case !l.Enabled:
		stdout.step("", gInfo, "The Instances page is turned off: kild config set peers.enabled true")
	case len(l.Items) == 0:
		stdout.step("", gInfo, "Add another one: kild peers add https://kild.example.com")
	}
	return nil
}

func peersAdd(cmd *cobra.Command, address, name string, noLogin bool) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	var p apiPeer
	if err := c.do(cmd.Context(), http.MethodPost, "/v1/peers", nil, map[string]string{"address": address, "name": name}, &p); err != nil {
		return err
	}
	if flagJSON && noLogin {
		return printJSON(p)
	}
	stderr.step("", gOK, fmt.Sprintf("Found Kild %s at %s. It is on the page.", p.Peer.Version, p.Peer.URL))
	if noLogin {
		stderr.note("", "Sign in there when you like: kild peers login "+p.Peer.URL)
		return nil
	}
	return peersLogin(cmd.Context(), c, &p)
}

func peersLogin(ctx context.Context, c *apiClient, p *apiPeer) error {
	var l struct {
		State     string    `json:"state"`
		Code      string    `json:"code"`
		URL       string    `json:"url"`
		ExpiresAt time.Time `json:"expiresAt"`
		Problem   string    `json:"problem"`
	}
	if err := c.do(ctx, http.MethodPost, peerPath(p, "/link"), nil, nil, &l); err != nil {
		return err
	}
	showDeviceCode(deviceCode{UserCode: l.Code, VerificationURIComplete: l.URL, ExpiresAt: l.ExpiresAt, Opened: openLink(l.URL) == nil})
	for l.State == "waiting" {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
		if err := c.do(ctx, http.MethodGet, peerPath(p, "/link"), nil, nil, &l); err != nil {
			return err
		}
	}
	if l.State != "done" {
		return &cliError{What: "Not signed in on " + p.Peer.Name, Why: cmp.Or(l.Problem, "The sign-in ended before it was allowed, for example because this server restarted."), Fix: "Start again:", Cmd: "kild peers login " + p.Peer.URL, Code: "sign_in_" + l.State}
	}
	if flagJSON {
		return printJSON(map[string]string{"id": p.Peer.ID, "state": l.State})
	}
	stdout.step("", gOK, "Signed in on "+p.Peer.Name)
	return nil
}

func peerSay(cmd *cobra.Command, c *apiClient, method string, p *apiPeer, action string, body any) error {
	var out apiPeer
	if err := c.do(cmd.Context(), method, peerPath(p, action), nil, body, &out); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(out)
	}
	row := peerRow(&out)
	g := gOK
	if !out.Peer.State.Up {
		g = gFail
	}
	stdout.step("", g, strings.Join([]string{row[0], row[1], row[2], row[4]}, stdout.dot()))
	if out.Peer.State.Problem != "" {
		stdout.step("", gNone, stdout.paint(rDim, "Seen from "+c.base.Host+": "+out.Peer.State.Problem))
	}
	return nil
}

// ---- updates ----

type updateTarget struct {
	name string
	self bool
	// open signs in and says which instance it is; asked again after the restart.
	open func(ctx context.Context) (*apiClient, error)
}

type updateStatus struct {
	Current   string `json:"current"`
	Available bool   `json:"available"`
	Latest    *struct {
		Version string `json:"version"`
	} `json:"latest"`
	Dashboard struct {
		Enabled bool             `json:"enabled"`
		Reason  *json.RawMessage `json:"reason"`
	} `json:"dashboard"`
	Run *struct {
		ID    string `json:"id"`
		Phase string `json:"phase"`
		Error *struct {
			What string `json:"what"`
			Why  string `json:"why"`
		} `json:"error"`
	} `json:"run"`
}

type limitedBody struct{ http.RoundTripper }

func (l limitedBody) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := l.RoundTripper.RoundTrip(r)
	if err == nil {
		res.Body = struct {
			io.Reader
			io.Closer
		}{io.LimitReader(res.Body, 4<<20), res.Body}
	}
	return res, err
}

// openPeer is a client for a peer with your own token there. The instance is compared before the
// token is sent, and no redirect is followed.
func openPeer(ctx context.Context, home *apiClient, p *apiPeer) (*apiClient, error) {
	var t struct{ URL, InstanceID, Token string }
	if err := home.do(ctx, http.MethodGet, peerPath(p, "/token"), nil, nil, &t); err != nil {
		return nil, err
	}
	u, err := url.Parse(t.URL)
	if err != nil {
		return nil, err
	}
	c := &apiClient{base: u, timeout: home.timeout, cfg: home.cfg, hc: &http.Client{Transport: limitedBody{http.DefaultTransport}, CheckRedirect: func(*http.Request, []*http.Request) error {
		return errors.New("it redirects, and your access would go along")
	}}}
	var h struct{ Instance string }
	if err := c.do(ctx, http.MethodGet, "/v1/health", nil, nil, &h); err != nil {
		return nil, err
	}
	if h.Instance != t.InstanceID {
		return nil, &cliError{What: "Another Kild answers at " + t.URL, Why: "It is not the instance that was added, so your access was not sent to it.", Fix: "If that is right, remove it and add it again:", Cmd: "kild peers remove " + t.URL, Code: "changed"}
	}
	c.token, c.tokenEnv = t.Token, true
	return c, nil
}

func peersUpdate(cmd *cobra.Command, ref string, wait time.Duration) error {
	ctx := cmd.Context()
	home, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	l, _, err := getPeers(ctx, home)
	if err != nil {
		return err
	}
	var targets []updateTarget
	for i := range l.Items {
		p := &l.Items[i]
		if ref == "" || peerRef(l.Items, ref) == p {
			targets = append(targets, updateTarget{name: p.Peer.Name, open: func(ctx context.Context) (*apiClient, error) { return openPeer(ctx, home, p) }})
		}
	}
	if ref == "" { // last: it restarts, and it is the one that hands out the others' tokens
		targets = append(targets, updateTarget{name: l.Self.Name, self: true, open: func(context.Context) (*apiClient, error) { return home, nil }})
	}
	if len(targets) == 0 {
		_, err := findPeer(ctx, home, ref)
		return err
	}
	if ref == "" && !flagYes {
		ok, err := confirm("update", fmt.Sprintf("Update %s, one after the other? Each restarts for a few seconds; what runs on it keeps running.", plural(len(targets), "instance")), false)
		if err != nil {
			return err
		}
		if !ok {
			stderr.step("", gCancel, "Nothing updated. Without a terminal to ask in, add --yes.")
			return nil
		}
	}
	return updateEach(ctx, targets, wait, 3*time.Second)
}

// updateEach updates one after the other and stops at the first that does not come back.
func updateEach(ctx context.Context, targets []updateTarget, wait, every time.Duration) error {
	done := []string{}
	for i, t := range targets {
		was, now, err := updateOne(ctx, t, wait, every)
		switch {
		case err != nil:
			left := []string{}
			for _, o := range targets[i+1:] {
				left = append(left, o.name)
			}
			why := err.Error()
			if len(done) > 0 {
				why += "\nUpdated: " + strings.Join(done, ", ") + "."
			}
			if len(left) > 0 {
				why += "\nNot started: " + strings.Join(left, ", ") + "."
			}
			return &cliError{What: t.name + " was not updated, so this stops here", Why: why, Fix: "On that server see what happened, then start again:", Cmd: "sudo kild update status", Code: "update_stopped", err: err}
		case was == now:
			stdout.step("", gOK, t.name+stdout.dot()+"is up to date"+stdout.dot()+now)
		default:
			stdout.step("", gOK, t.name+stdout.dot()+was+" to "+now)
			done = append(done, t.name)
		}
	}
	return nil
}

func updateOne(ctx context.Context, t updateTarget, wait, every time.Duration) (was, now string, err error) {
	c, err := t.open(ctx)
	if err != nil {
		return "", "", err
	}
	var st updateStatus
	if err := c.do(ctx, http.MethodPost, "/v1/admin/update/check", nil, nil, &st); err != nil {
		return "", "", err
	}
	if !st.Available || st.Latest == nil {
		return st.Current, st.Current, nil
	}
	want := st.Latest.Version
	if err := c.do(ctx, http.MethodPost, "/v1/admin/update/apply", nil, map[string]any{"version": want, "confirm": true}, nil); err != nil {
		return "", "", err
	}
	stderr.step("", gActive, t.name+stderr.dot()+"installs "+want)
	was = st.Current
	last := "it did not answer"
	for end := time.Now().Add(wait); time.Now().Before(end); {
		select {
		case <-ctx.Done():
			return "", "", ctx.Err()
		case <-time.After(every):
		}
		var s updateStatus
		if err := c.do(ctx, http.MethodGet, "/v1/admin/update", nil, nil, &s); err != nil { // it restarts
			last = err.Error()
			continue
		}
		last = "it still runs " + s.Current
		if s.Run == nil || s.Run.Phase == "running" {
			continue
		}
		if s.Current == want {
			return was, want, nil
		}
		if s.Run.Error != nil && (s.Run.Phase == "failed" || s.Run.Phase == "rolled_back") {
			return "", "", fmt.Errorf("%s: %s. It runs %s", s.Run.Error.What, s.Run.Error.Why, s.Current)
		}
	}
	return "", "", fmt.Errorf("it did not come back with %s within %s: %s", want, wait, last)
}

func peersImport(cmd *cobra.Command, _ []string) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	l, _, err := getPeers(cmd.Context(), c)
	if err != nil {
		return err
	}
	added := []apiPeer{}
	seen := 0
	for _, id := range cfg.ids() {
		in := cfg.Instances[id]
		if sameServer(in.URL, c.base.String()) || slices.ContainsFunc(l.Items, func(p apiPeer) bool { return sameServer(p.Peer.URL, in.URL) }) {
			continue
		}
		seen++
		if ok, err := confirm("import", "Add "+id+" ("+in.URL+") to the page?", true); err != nil {
			return err
		} else if !ok {
			continue
		}
		var p apiPeer
		if err := c.do(cmd.Context(), http.MethodPost, "/v1/peers", nil, map[string]string{"address": in.URL, "name": id}, &p); err != nil {
			stderr.step("", gFail, id+": "+err.Error()) // the others may still work
			continue
		}
		added = append(added, p)
		if !flagJSON {
			stdout.step("", gOK, id+" is on the page. Sign in there: kild peers login "+p.Peer.URL)
		}
	}
	if flagJSON {
		return printJSON(map[string]any{"added": added})
	}
	if seen == 0 {
		stdout.step("", gInfo, "Every instance this CLI is linked to is on the page already.")
	}
	return nil
}
