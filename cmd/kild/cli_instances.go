package main

// Linked instances (plan "CLI user mode" 4.1, 4.4, 5.1; D182 to D185):
// kild link / login / logout / instances / remove / default / whoami / url,
// the instance prefix (`kild prod list`, `kild @prod list`, `kild <url> ...`)
// and how every client command picks its instance.
//
// Precedence (kubectl's --context and Docker's DOCKER_CONTEXT order): the
// prefix or -i/--instance, KILD_INSTANCE, the attached directory, the local
// instance in instance mode, the default instance, the only linked one, a
// picker on a terminal, else an error listing them. --server/KILD_URL (with
// KILD_TOKEN) still override everything for CI.

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
)

var flagInstance string

func init() {
	root.PersistentFlags().StringVarP(&flagInstance, "instance", "i", "", "linked instance to use (an ID from kild instances, or its URL); same as kild <id> <command>; env KILD_INSTANCE")
	_ = root.RegisterFlagCompletionFunc("instance", func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
		return instanceCompletions(), cobra.ShellCompDirectiveNoFileComp
	})
	// The first word may be an instance ID: complete them next to the commands.
	root.ValidArgsFunction = func(cmd *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
		if len(args) > 0 || cmd.Flags().Changed("instance") {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		return instanceCompletions(), cobra.ShellCompDirectiveNoFileComp
	}
}

// ---- instance IDs ----

var reInstanceID = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)

// validInstanceID explains why id can't name an instance, nil when it can.
func validInstanceID(id string) error {
	if reInstanceID.MatchString(id) {
		return nil
	}
	why := "IDs use a to z, 0 to 9 and _ only, 1 to 32 characters."
	if len(id) > 32 {
		why = fmt.Sprintf("It has %d characters; the most is 32.", len(id))
	}
	return &cliError{What: "Not an instance ID: " + strconv.Quote(id), Why: why, Fix: "For example:", Cmd: "kild link prod https://kild.example.com", Code: "bad_instance_id"}
}

// reservedWord: a root command or alias, which the first word of a command
// line always means, so no instance may be called that.
func reservedWord(id string) bool {
	return id == "help" || id == "completion" || subcommand(root, id) != nil
}

// genericLabels are host labels that say nothing about which instance it is.
var genericLabels = map[string]bool{"kild": true, "www": true, "app": true, "dashboard": true, "panel": true, "console": true, "admin": true}

// hostID is the instance ID an address suggests: kild.example.com gives
// example, prod.acme.io prod, localhost and loopback addresses local, an IP
// its digits. The web app's "Copy CLI command" relies on the same rule only
// through the URL prefix (kild <url> ...), never on this function.
func hostID(server string) string {
	u, err := parseServer(server)
	if err != nil {
		return "kild"
	}
	host := strings.ToLower(u.Hostname())
	ip := net.ParseIP(host)
	switch {
	case host == "localhost" || (ip != nil && ip.IsLoopback()):
		return "local"
	case ip != nil:
		return sanitizeID(host)
	}
	labels := strings.Split(strings.TrimSuffix(host, "."), ".")
	if len(labels) > 1 {
		labels = labels[:len(labels)-1] // the top-level domain
	}
	for len(labels) > 1 && genericLabels[labels[0]] {
		labels = labels[1:]
	}
	return sanitizeID(labels[0])
}

func sanitizeID(s string) string {
	b := []byte(strings.ToLower(s))
	for i, c := range b {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			b[i] = '_'
		}
	}
	id := strings.Trim(string(b), "_")
	if len(id) > 32 {
		id = id[:32]
	}
	if id == "" {
		return "kild"
	}
	return id
}

// freeID is base, or base_2, base_3... when base is taken or a command word.
func (c *cliConfig) freeID(base string) string {
	if c.Instances[base] == nil && !reservedWord(base) {
		return base
	}
	for n := 2; ; n++ {
		suf := "_" + strconv.Itoa(n)
		id := base
		if len(id)+len(suf) > 32 {
			id = id[:32-len(suf)]
		}
		if id += suf; c.Instances[id] == nil && !reservedWord(id) {
			return id
		}
	}
}

// looksLikeURL: an address rather than an ID (a scheme, a dot, a port or localhost).
func looksLikeURL(s string) bool {
	return strings.Contains(s, "://") || strings.ContainsAny(s, ".:/") || s == "localhost"
}

// byURL finds the linked instance at server.
func (c *cliConfig) byURL(server string) (string, *instance) {
	ids := c.ids()
	for _, id := range ids {
		if sameServer(c.Instances[id].URL, server) {
			return id, c.Instances[id]
		}
	}
	return "", nil
}

func (c *cliConfig) ids() []string {
	ids := make([]string, 0, len(c.Instances))
	for id, in := range c.Instances {
		if in != nil {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// localInstances are the instances installed on this machine by ID (local,
// local_<name>), from the install markers; empty off Linux.
func localInstances() map[string]instanceMarker {
	r, _ := detectMode()
	out := map[string]instanceMarker{}
	for _, m := range r.Local {
		out[localInstanceID(m, r.Local)] = m
	}
	return out
}

// lookup finds an instance by ID: linked first, then a local install, then a
// linked instance whose address suggests that ID (a teammate's name for it).
func (c *cliConfig) lookup(id string) (string, *instance) {
	if in := c.Instances[id]; in != nil {
		return id, in
	}
	if m, ok := localInstances()[id]; ok {
		return id, &instance{URL: m.URL()}
	}
	var hit string
	for _, k := range c.ids() {
		if hostID(c.Instances[k].URL) == id {
			if hit != "" {
				return "", nil // two match: not a reference
			}
			hit = k
		}
	}
	if hit != "" {
		return hit, c.Instances[hit]
	}
	return "", nil
}

// nearestInstances are known IDs within edit distance 2 of word, or starting with it.
func nearestInstances(word string) []string {
	cfg, err := loadConfig()
	if err != nil {
		return nil
	}
	ids := cfg.ids()
	for id := range localInstances() {
		if cfg.Instances[id] == nil {
			ids = append(ids, id)
		}
	}
	var out []string
	for _, id := range ids {
		if strings.HasPrefix(id, word) || levenshtein(id, word) <= 2 {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

func instanceCompletions() []string {
	cfg, err := loadConfig()
	if err != nil {
		return nil
	}
	var out []string
	for _, id := range cfg.ids() {
		out = append(out, id+"\t"+cfg.Instances[id].URL)
	}
	for id, m := range localInstances() {
		if cfg.Instances[id] == nil {
			out = append(out, id+"\t"+"this machine, "+m.URL())
		}
	}
	return out
}

// ---- the prefix: kild <instance> <command> ----

// instanceArgs turns a leading instance reference into --instance (D184):
// `kild prod list` and `kild @prod list` run `kild --instance=prod list`. The
// first word is a command when one has that name, otherwise a linked (or
// local) instance ID; @ always means an instance, and a URL is an instance by
// its address. Anything else passes unchanged and cobra's unknown-command
// error suggests the nearest commands and instances.
func instanceArgs(args []string) []string {
	var head []string
	comp := len(args) > 0 && strings.HasPrefix(args[0], "__complete")
	if comp {
		head, args = args[:1], args[1:]
	}
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") && args[i] != "--" && args[i] != "-" {
		if takesValue(root, args[i]) {
			i++
		}
		i++
	}
	// While completing, the last word is the one being typed: leave it alone.
	if i >= len(args) || (comp && i == len(args)-1) {
		return append(head, args...)
	}
	ref, ok := instanceWord(args[i], !comp)
	if !ok {
		return append(head, args...)
	}
	out := append(append(append(head, args[:i]...), "--instance="+ref), args[i+1:]...)
	return out
}

// instanceWord says whether w (the first word) names an instance, and which.
func instanceWord(w string, warn bool) (string, bool) {
	if ref, ok := strings.CutPrefix(w, "@"); ok && ref != "" {
		return ref, true
	}
	if strings.Contains(w, "://") {
		return w, true
	}
	cfg, err := loadConfig()
	if subcommand(root, w) != nil || w == "help" {
		if warn && err == nil && cfg.Instances[w] != nil && !flagJSON {
			stderr.step("", gWarn, "kild "+w+" is a command, so it runs, not the instance "+w+". Reach the instance with: kild @"+w+" ...")
		}
		return "", false
	}
	if err != nil || !reInstanceID.MatchString(w) {
		return "", false
	}
	if id, in := cfg.lookup(w); in != nil {
		return id, true
	}
	return "", false
}

// ---- picking the instance for a command ----

// pickedInstance remembers the picker's answer, so one run asks once.
var pickedInstance string

// instanceRef is the explicit reference: the prefix or --instance, then the
// deprecated --profile, then KILD_INSTANCE and KILD_PROFILE.
func instanceRef() string {
	return firstNonEmpty(flagInstance, cf.profile, os.Getenv("KILD_INSTANCE"), os.Getenv("KILD_PROFILE"))
}

// pickInstance chooses the instance a command talks to (see the top of the file).
func pickInstance(cmd *cobra.Command, cfg *cliConfig) (string, *instance, error) {
	if ref := instanceRef(); ref != "" {
		return resolveRef(cmd, cfg, ref)
	}
	if pickedInstance != "" {
		return pickedInstance, cfg.Instances[pickedInstance], nil
	}
	if l, _ := findLink("."); l != nil && l.Server != "" {
		if id, in := cfg.byURL(l.Server); in != nil {
			return id, in, nil
		}
	}
	locals := localInstances()
	if r, err := detectMode(); err == nil && r.Mode == modeInstance {
		if m, ok := r.Instance(); ok {
			id := localInstanceID(m, r.Local)
			if in := cfg.Instances[id]; in != nil {
				return id, in, nil
			}
			return id, &instance{URL: m.URL()}, nil
		}
	}
	if in := cfg.Instances[cfg.Default]; in != nil {
		return cfg.Default, in, nil
	}
	ids := cfg.ids()
	switch {
	case len(ids) == 1:
		return ids[0], cfg.Instances[ids[0]], nil
	case len(ids) == 0 && len(locals) > 0: // user mode on a host: its instance is ready-made
		id := "local"
		if _, ok := locals[id]; !ok {
			for k := range locals {
				id = k
			}
		}
		return id, &instance{URL: locals[id].URL()}, nil
	case len(ids) == 0:
		return "", nil, errNotSignedIn
	}
	if interactive() && !completing() {
		cs := make([]choice, len(ids))
		for i, id := range ids {
			cs[i] = choice{key: id, label: id, hint: cfg.Instances[id].URL}
		}
		ch, err := pick("instance", "Which instance?", cs)
		if err != nil {
			return "", nil, err
		}
		stderr.note("", "Skip this question: kild default "+ch.key+"   (or kild "+ch.key+" <command>)")
		pickedInstance = ch.key
		return ch.key, cfg.Instances[ch.key], nil
	}
	return "", nil, &cliError{What: "Which instance?", Why: "Several are linked (" + strings.Join(ids, ", ") + ") and none is the default.",
		Fix: "Name it before the command, or set a default:", Cmd: "kild " + ids[0] + " <command>\nkild default " + ids[0], Code: "instance_required"}
}

// resolveRef finds an explicit reference: an ID, @ID, or an address. An
// address nobody linked yet is linked on the spot on a terminal (the web
// app's one-line "Copy CLI command" relies on it).
func resolveRef(cmd *cobra.Command, cfg *cliConfig, ref string) (string, *instance, error) {
	ref = strings.TrimPrefix(ref, "@")
	if looksLikeURL(ref) {
		u, err := parseServer(ref)
		if err != nil {
			return "", nil, err
		}
		if id, in := cfg.byURL(u.String()); in != nil {
			return id, in, nil
		}
		for id, m := range localInstances() {
			if sameServer(m.URL(), u.String()) {
				return id, &instance{URL: m.URL()}, nil
			}
		}
		if cmd != nil && interactive() && !completing() {
			stderr.step("instance", gInfo, u.Host+" is not linked to this CLI yet: linking it first.")
			id, err := runLink(cmd, []string{u.String()}, linkOpts{quiet: true, login: true}) // login: allowed on a server too
			if err != nil {
				return "", nil, err
			}
			return id, cfg.Instances[id], nil
		}
		return "", nil, &cliError{What: u.Host + " is not linked", Why: "This CLI has no instance at " + u.String() + ", and there is no terminal to sign in on.",
			Fix: "Link it once (a browser sign-in), then run the command again:", Cmd: "kild link " + u.String(), Code: "not_signed_in"}
	}
	if id, in := cfg.lookup(ref); in != nil {
		return id, in, nil
	}
	e := &cliError{What: "No instance named " + strconv.Quote(ref), Code: "unknown_instance"}
	if ids := cfg.ids(); len(ids) > 0 {
		e.Why = "Linked instances: " + strings.Join(ids, ", ") + "."
	} else {
		e.Why = "No instance is linked to this CLI yet."
	}
	if near := nearestInstances(ref); len(near) > 0 {
		e.Fix, e.Cmd = "Did you mean:", "kild "+near[0]+" ..."
	} else {
		e.Fix, e.Cmd = "Link it (or see the linked ones with kild instances):", "kild link "+ref+" https://kild.example.com"
	}
	return "", nil, e
}

func completing() bool { return len(os.Args) > 1 && strings.HasPrefix(os.Args[1], "__complete") }

// ---- token renewal ----

// renewSavedToken rotates the saved token of the instance this run used when
// it nears expiry (cli.token.renew_before, D179). Only after a command
// succeeded, so a token nobody uses still lapses; failures never fail the command.
func renewSavedToken(ctx context.Context) {
	c := lastClient
	if c == nil || c.tokenEnv || c.prof == nil || c.prof.TokenID == "" || c.token != c.prof.Token || c.cfg.Instances[c.name] != c.prof {
		return
	}
	before, err := parseDays(cliSetting("cli.token.renew_before", "30d"))
	if err != nil {
		before = defaultRenewBefore
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.timeout)
	defer cancel()
	nt, err := renewCLIToken(ctx, c, c.prof.TokenID, c.prof.Expires, before)
	if err != nil {
		if !flagJSON {
			stderr.step("token", gWarn, "Couldn't renew the saved token of "+c.name+" ("+err.Error()+"). It works until "+c.prof.Expires.Local().Format("2 Jan 2006")+"; then: kild login "+c.name)
		}
		return
	}
	if nt == nil {
		return
	}
	c.prof.Token, c.prof.TokenID, c.prof.Expires = nt.Token, nt.TokenID, nt.ExpiresAt
	c.token = nt.Token
	_ = c.cfg.save()
}

// ---- kild link / login ----

type linkOpts struct {
	login                               bool // kild login: re-authorize; allowed in instance mode
	quiet                               bool // linking on the way to another command: no next steps
	noBrowser, makeDefault, allowHTTP   bool
	readOnly, passwordStdin             bool
	expires, pin, email, tokenName      string
	attachProject, attachEnv, attachSvc string
}

func init() {
	var o linkOpts
	link := &cobra.Command{
		Use:   "link [id] [url]",
		Short: "Link this CLI to a Kild instance and sign in through the browser",
		Long: `Connects the CLI to a Kild instance under a short ID (a to z, 0 to 9 and _,
1 to 32 characters), then signs in: your browser opens the instance's approval
page, you check that it shows the same code as the terminal and approve. The CLI
saves a personal token named "kild CLI on <this computer>" that renews itself
while you use it (Settings > API tokens > Linked CLIs lists and revokes it).

Then run any command on it: kild <id> <command>. With one linked instance, or a
default (kild default <id>), the ID can be left out.

  kild link                     asks for the address and the ID
  kild link <url>               the ID comes from the address (kild.example.com: example)
  kild link <id> <url>          both given: nothing is asked
  kild link <id>                sign in again to a linked instance (same as kild login <id>)

Older servers without browser sign-in fall back to email and password. A
self-signed certificate is shown by its fingerprint and pinned for this
instance once you trust it (like ssh's known_hosts).

To attach a directory to a service, use kild attach (kild link --service still works).`,
		Example: `  kild link
  kild link https://kild.example.com
  kild link prod https://kild.example.com --default
  kild link prod https://kild.example.com --no-browser          # print the link, open nothing
  echo "$KILD_TOKEN" | kild link ci https://kild.example.com --token -
  kild link lab https://10.0.0.5 --pin sha256:3f2a…             # trust a self-signed certificate`,
		Args: cobra.MaximumNArgs(2),
		ValidArgsFunction: func(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
			if len(args) == 0 {
				return instanceCompletions(), cobra.ShellCompDirectiveNoFileComp
			}
			return nil, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			_, err := runLink(cmd, args, o)
			return err
		},
	}
	linkFlags(link, &o)
	f := link.Flags()
	f.BoolVar(&o.makeDefault, "default", false, "make it the default instance (the first linked one always is)")
	f.StringVar(&o.attachProject, "project", "", "old form of kild attach --project")
	f.StringVar(&o.attachEnv, "env", "", "old form of kild attach --env")
	f.StringVar(&o.attachSvc, "service", "", "old form of kild attach --service")
	for _, n := range []string{"project", "env", "service"} {
		_ = f.MarkHidden(n)
	}
	root.AddCommand(cli(clientFlags(link)))

	var lo linkOpts
	login := &cobra.Command{
		Use:   "login [id|url]",
		Short: "Sign in again to a linked instance (or the local one on a server)",
		Long: `Re-authorizes a linked instance after its token expired or was revoked, through
the browser like kild link. Without an ID it signs in to the instance commands
use now (on a server: this machine's instance). kild login <url> links a new
instance, like kild link <url>.`,
		Example: `  kild login
  kild login prod
  kild login https://kild.example.com --email ada@example.com --password-stdin`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeInstanceArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			lo.login = true
			_, err := runLink(cmd, args, lo)
			return err
		},
	}
	linkFlags(login, &lo)
	root.AddCommand(cli(clientFlags(login)))
}

func linkFlags(c *cobra.Command, o *linkOpts) {
	f := c.Flags()
	f.BoolVar(&o.noBrowser, "no-browser", false, "print the sign-in link instead of opening a browser; env KILD_NO_BROWSER")
	f.BoolVar(&o.allowHTTP, "allow-http", false, "allow plain http to a non-local address (the token travels unencrypted)")
	f.BoolVar(&o.readOnly, "read-only", false, "ask for a read-only token")
	f.StringVar(&o.expires, "expires", "", "token lifetime, e.g. 30d (default: the server's auth.cli.token_lifetime, 90 days)")
	f.StringVar(&o.pin, "pin", "", "trust the server's self-signed certificate with this SHA256 fingerprint (shown when it is untrusted)")
	f.StringVar(&o.email, "email", "", "account email, for servers without browser sign-in; env KILD_EMAIL")
	f.BoolVar(&o.passwordStdin, "password-stdin", false, "read the password from stdin (servers without browser sign-in)")
	f.StringVar(&o.tokenName, "token-name", "", `name of the token, for servers without browser sign-in (default "kild CLI on <hostname>")`)
}

func completeInstanceArg(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	return instanceCompletions(), cobra.ShellCompDirectiveNoFileComp
}

// linkPlan is what kild link's (or login's) arguments ask for.
type linkPlan struct {
	attach  bool   // the old directory link: run kild attach (with a hint)
	service string // its service, from kild link <service>
	refuse  bool   // instance mode: plan 2.3's error
	id, url string // the instance; either may be empty (asked, derived or looked up)
}

// planLink reads the argument forms: [id] [url], <url>, <id>, the old
// --project/--env/--service flags and the old kild link <service>.
func planLink(args []string, server string, o linkOpts, cfg *cliConfig, instanceMode bool) linkPlan {
	if o.attachProject != "" || o.attachEnv != "" || o.attachSvc != "" {
		return linkPlan{attach: true}
	}
	var p linkPlan
	switch len(args) {
	case 2:
		p.id, p.url = args[0], args[1]
	case 1:
		if looksLikeURL(args[0]) {
			p.url = args[0]
		} else {
			p.id = args[0]
		}
	}
	p.url = firstNonEmpty(p.url, server)
	// kild link <service>, the old directory link: a word that is no linked
	// instance, while instances exist (or on a server) to attach on.
	if !o.login && len(args) == 1 && p.url == "" && cfg.Instances[strings.ToLower(p.id)] == nil && (instanceMode || len(cfg.Instances) > 0) {
		return linkPlan{attach: true, service: p.id}
	}
	p.refuse = instanceMode && !o.login
	return p
}

// errInstanceModeLink is plan 2.3's answer to kild link on a server.
func errInstanceModeLink() error {
	r, _ := detectMode()
	m, ok := r.Instance()
	if !ok && r.Node != nil {
		return &cliError{What: "kild link connects this CLI to a remote instance",
			Why: "This machine is a node of another Kild and runs only its agent, so the CLI is in instance mode for commands about this host.",
			Fix: "Manage instances from here too:", Cmd: "kild mode user", Code: "instance_mode"}
	}
	port := m.Port
	if port <= 0 {
		port = defaultInstancePort
	}
	return &cliError{What: "kild link connects this CLI to a remote instance",
		Why: fmt.Sprintf("This machine runs a Kild instance (the %s service, port %d), so the CLI is in instance mode and already talks to it.", firstNonEmpty(m.Name, "kild"), port),
		Fix: "Sign in to it, attach this directory to a service, or manage other instances from here too:",
		Cmd: "kild login\nkild attach\nkild mode user", Code: "instance_mode"}
}

// runLink links (or, with o.login or a linked ID, re-authorizes) an instance
// and returns its ID.
func runLink(cmd *cobra.Command, args []string, o linkOpts) (string, error) {
	cfg, err := loadConfig()
	if err != nil {
		return "", err
	}
	instanceMode := false
	if r, err := detectMode(); err == nil && r.Mode == modeInstance {
		instanceMode = true
	}
	lp := planLink(args, cf.server, o, cfg, instanceMode)
	switch {
	case lp.attach:
		attachHint()
		return "", runAttach(cmd, o.attachProject, o.attachEnv, firstNonEmpty(o.attachSvc, lp.service))
	case lp.refuse:
		return "", errInstanceModeLink()
	}
	id, raw := lp.id, lp.url
	if o.login && id == "" && raw == "" { // kild login: the instance commands use now
		pid, in, err := pickInstance(cmd, cfg)
		if err != nil {
			var ce *cliError
			if !errors.As(err, &ce) || ce.Code != "not_signed_in" {
				return "", err
			}
		} else {
			id, raw = pid, in.URL
		}
	}

	if !flagJSON && !o.quiet {
		stderr.brand(map[bool]string{true: "Sign in", false: "Link an instance"}[o.login])
	}
	// The ID.
	if id != "" {
		if low := strings.ToLower(id); low != id {
			if !interactive() {
				return "", &cliError{What: "Instance IDs are lower case", Why: strconv.Quote(id) + " has capitals.", Fix: "Use:", Cmd: "kild link " + low + " " + raw, Code: "bad_instance_id"}
			}
			stderr.note("", "Instance IDs are lower case: using "+low)
			id = low
		}
		if err := validInstanceID(id); err != nil {
			return "", err
		}
		if reservedWord(id) && cfg.Instances[id] == nil {
			return "", &cliError{What: "kild " + id + " is a command", Why: "The first word of a command line is a command when one has that name, so an instance can't be called " + id + ".",
				Fix: "Pick another ID:", Cmd: "kild link " + id + "_1 " + firstNonEmpty(raw, "<url>"), Code: "reserved_instance_id"}
		}
	}
	old := cfg.Instances[id]
	if old == nil && id != "" {
		if _, ok := localInstances()[id]; ok && raw == "" {
			raw = localInstances()[id].URL()
		}
	}
	// The address.
	if raw == "" && old != nil {
		raw = old.URL
	}
	if raw == "" {
		if !interactive() {
			return "", needInput("The instance's address", "kild link "+firstNonEmpty(id, "<id>")+" https://kild.example.com")
		}
		if err := ask("url", "Instance URL", "https://kild.example.com", &raw, false, func(s string) error {
			_, err := parseServer(s)
			return err
		}); err != nil {
			return "", err
		}
	}
	u, err := parseServer(raw)
	if err != nil {
		return "", err
	}
	if id == "" {
		if eid, in := cfg.byURL(u.String()); in != nil {
			id, old = eid, in // already linked: sign in again
		} else {
			id = cfg.freeID(hostID(u.String()))
			if len(args) == 0 && interactive() && !o.login {
				if err := ask("id", "Instance ID", id, &id, false, func(s string) error {
					s = strings.ToLower(strings.TrimSpace(s))
					if err := validInstanceID(s); err != nil {
						return errors.New("a to z, 0 to 9 and _ only, 1 to 32 characters")
					}
					if reservedWord(s) {
						return errors.New("kild " + s + " is a command: pick another")
					}
					return nil
				}); err != nil {
					return "", err
				}
				id = strings.ToLower(strings.TrimSpace(id))
				old = cfg.Instances[id]
			}
		}
	}
	if old != nil && !sameServer(old.URL, u.String()) {
		ok, err := confirm("id", fmt.Sprintf("%s is linked to %s. Replace it with %s?", id, old.URL, u.String()), false)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", &cliError{What: id + " is already linked", Why: "It points at " + old.URL + ".", Fix: "Pick another ID, or replace it (--yes):", Cmd: "kild link " + id + "_2 " + u.String(), Code: "instance_exists"}
		}
		old = nil
	}
	if u.Scheme == "http" && !isLocalHost(u.Hostname()) && !o.allowHTTP {
		why := "The token would travel unencrypted over plain http, readable by anyone on the network path."
		if !interactive() {
			return "", &cliError{What: "Plain http to " + u.Host, Why: why, Fix: "Use https, or allow it on purpose:", Cmd: "kild link " + id + " " + u.String() + " --allow-http", Code: "plain_http"}
		}
		ok, err := confirm("url", "Plain http to "+u.Host+": the token travels unencrypted. Continue?", false)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", &cliError{What: "Not linked", Why: why, Fix: "Use the https address:", Cmd: "kild link " + id + " https://" + u.Host, Code: "plain_http"}
		}
	}

	in := &instance{URL: u.String(), CAFile: cf.caFile, Insecure: cf.insecure, CertPin: o.pin, LinkedAt: time.Now().UTC().Truncate(time.Second)}
	if old != nil {
		in.CAFile, in.CertPin, in.Insecure, in.LinkedAt = firstNonEmpty(cf.caFile, old.CAFile), firstNonEmpty(o.pin, old.CertPin), cf.insecure || old.Insecure, old.LinkedAt
	}
	c, err := instanceClient(cfg, id, in)
	if err != nil {
		return "", err
	}
	ctx := cmd.Context()
	if err := connectInstance(ctx, c, in); err != nil {
		return "", err
	}

	// Sign in: a pasted token, the browser, or email and password.
	tokSrc := cf.token
	if tokSrc == "" {
		tokSrc = os.Getenv("KILD_TOKEN")
	}
	if tokSrc == "-" {
		b, err := io.ReadAll(io.LimitReader(os.Stdin, 4096))
		if err != nil {
			return "", err
		}
		tokSrc = strings.TrimSpace(string(b))
	}
	var me apiUser
	var tok apiToken
	pasted := tokSrc != ""
	switch {
	case pasted:
		c.token = tokSrc
		if err := c.do(ctx, http.MethodGet, "/v1/me", nil, nil, &me); err != nil {
			return "", err
		}
		tok = findOwnToken(ctx, c)
	default:
		opts := deviceLinkOpts{NoBrowser: o.noBrowser || envBool("KILD_NO_BROWSER"), OnCode: showDeviceCode}
		if o.readOnly {
			opts.Scopes = []string{"read"}
		}
		if o.expires != "" {
			d, err := parseDays(o.expires)
			if err != nil {
				return "", &cliError{What: "Invalid --expires", Why: err.Error(), Fix: "Give days or a duration:", Cmd: "--expires 30d", Code: "usage"}
			}
			opts.Lifetime = d
		}
		res, err := deviceLink(ctx, c, opts)
		switch {
		case errors.Is(err, errDeviceUnavailable):
			if !flagJSON {
				stderr.step("auth", gInfo, err.(*cliError).What+": signing in with email and password. "+stderr.paint(rDim, "Updating the server enables browser sign-in."))
			}
			days := 90
			if opts.Lifetime > 0 {
				days = max(1, int(opts.Lifetime/(24*time.Hour)))
			}
			email := o.email
			if email == "" && old != nil && old.User != nil {
				email = old.User.Email
			}
			if tok, err = passwordLogin(cmd, c, email, o.tokenName, o.passwordStdin, days, &me); err != nil {
				return "", err
			}
		case err != nil:
			return "", err
		default:
			c.token = res.Token
			me = apiUser{ID: res.User.ID, Email: res.User.Email, Name: res.User.Name, Role: res.User.Role}
			tok = apiToken{ID: res.TokenID, Name: res.TokenName, ExpiresAt: res.ExpiresAt}
			if me.ID == "" {
				_ = c.do(ctx, http.MethodGet, "/v1/me", nil, nil, &me)
			}
		}
	}

	// Signing in again as the same person: the old token is no longer needed.
	if old != nil && old.TokenID != "" && old.TokenID != tok.ID && old.User != nil && old.User.ID == me.ID {
		oc := *c
		oc.token = old.Token
		_ = oc.do(ctx, http.MethodDelete, "/v1/me/tokens/"+url.PathEscape(old.TokenID), nil, nil, nil)
	}
	in.Token, in.TokenID, in.TokenName, in.Expires, in.User = c.token, tok.ID, tok.Name, tok.ExpiresAt, me.info()
	if pasted {
		in.TokenID = "" // a pasted token may be in use elsewhere (CI): remove and logout forget it but never revoke it
	}
	cfg.Instances[id] = in
	if o.makeDefault || cfg.Instances[cfg.Default] == nil {
		cfg.Default = id
	}
	if err := cfg.save(); err != nil {
		return "", err
	}
	if flagJSON {
		if !o.quiet {
			return id, printJSON(map[string]any{"instance": id, "url": in.URL, "user": me, "token": tok, "default": cfg.Default == id, "config": cfg.path})
		}
		return id, nil
	}
	stderr.step("auth", gOK, "Authorized as "+me.info().String()+stderr.paint(rDim, stderr.dot()+me.Role))
	saved := "Saved"
	if tok.Name != "" {
		saved += fmt.Sprintf(" token %q", tok.Name)
	}
	if !tok.ExpiresAt.IsZero() {
		saved += ", expires " + tok.ExpiresAt.Local().Format("2 Jan 2006")
		if in.TokenID != "" {
			saved += " and renews itself while in use"
		}
	}
	stderr.step("token", gOK, saved+stderr.paint(rDim, stderr.dot()+"instance "+id))
	if o.quiet {
		return id, nil
	}
	stderr.blank()
	rows := [][2]string{{"kild " + id + " list", "what runs there"}, {"kild " + id + " attach", "attach this directory to a service"}, {"kild " + id + " up", "deploy this directory"}}
	if cfg.Default != id {
		rows = append(rows, [2]string{"kild default " + id, "leave the ID out from now on"})
	}
	stderr.panel("Next steps", stderr.cmdRows(rows))
	return id, nil
}

func attachHint() {
	if !flagJSON {
		stderr.step("", gInfo, stderr.paint(rDim, "kild link now links instances; a directory is attached with kild attach (this time it attaches)."))
	}
}

func envBool(k string) bool {
	b, _ := strconv.ParseBool(os.Getenv(k))
	return b
}

func isLocalHost(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && (ip.IsLoopback() || ip.IsPrivate()))
}

// instanceClient is a client for in, without a token, outside newClient's picking.
func instanceClient(cfg *cliConfig, id string, in *instance) (*apiClient, error) {
	base, err := parseServer(in.URL)
	if err != nil {
		return nil, err
	}
	c := &apiClient{cfg: cfg, name: id, prof: in, base: base, timeout: cf.timeout}
	if c.timeout <= 0 {
		c.timeout = 30 * time.Second
	}
	return c, c.transport()
}

// connectInstance checks the address is a set-up Kild server; an untrusted
// self-signed certificate is offered for pinning by its fingerprint.
func connectInstance(ctx context.Context, c *apiClient, in *instance) error {
	for attempt := 0; ; attempt++ {
		var h apiHealth
		sp := stderr.spin("server", "Connecting to "+c.base.Host+"…")
		err := c.do(ctx, http.MethodGet, "/v1/health", nil, nil, &h)
		var ce *cliError
		if errors.As(err, &ce) && ce.Code == "tls_unknown_ca" && attempt == 0 && in.CertPin == "" {
			sp.end(gWarn, c.base.Host+"'s certificate isn't signed by an authority this computer trusts")
			fp, ferr := certFingerprint(ctx, c.base)
			if ferr != nil {
				return err
			}
			stderr.step("tls", gInfo, "Its SHA256 fingerprint: "+stderr.paint(rBold, fp))
			stderr.note("", "Compare it with the server's (on the server: kild doctor, or openssl x509 -noout -fingerprint -sha256 -in <cert>).")
			if !interactive() {
				return &cliError{What: c.base.Host + "'s certificate isn't trusted", Why: "It is self-signed or from a private authority; its SHA256 fingerprint is " + fp + ".",
					Fix: "Once you checked the fingerprint, pin it for this instance (or pass --ca-file):", Cmd: "kild link " + c.name + " " + c.base.String() + " --pin " + fp, Code: "tls_unknown_ca"}
			}
			ok, cerr := confirm("tls", "Trust this certificate for "+c.name+"?", false)
			if cerr != nil {
				return cerr
			}
			if !ok {
				return err
			}
			in.CertPin = fp
			if err := c.transport(); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			sp.end(gFail, "")
			return err
		}
		var setup struct {
			SetupComplete bool `json:"setupComplete"`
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
		return nil
	}
}

// certFingerprint reads the server's leaf certificate without trusting it.
func certFingerprint(ctx context.Context, u *url.URL) (string, error) {
	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(u.Hostname(), "443")
	}
	d := tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true, ServerName: u.Hostname()}} //nolint:gosec // only to show the fingerprint
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, err := d.DialContext(ctx, "tcp", host)
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close() }()
	certs := conn.(*tls.Conn).ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return "", errors.New("no certificate")
	}
	return certPin(certs[0]), nil
}

func certPin(c *x509.Certificate) string { return certPinRaw(c.Raw) }

func certPinRaw(der []byte) string {
	sum := sha256.Sum256(der)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// pinVerifier accepts exactly the pinned leaf certificate (ssh known_hosts style).
func pinVerifier(pin string) func([][]byte, [][]*x509.Certificate) error {
	want := strings.ToLower(strings.TrimSpace(pin))
	if !strings.HasPrefix(want, "sha256:") {
		want = "sha256:" + strings.ReplaceAll(want, ":", "")
	}
	return func(raw [][]byte, _ [][]*x509.Certificate) error {
		if len(raw) == 0 {
			return errors.New("the server sent no certificate")
		}
		if certPinRaw(raw[0]) != want {
			return &cliError{What: "The server's certificate changed", Why: "It no longer matches the fingerprint pinned when this instance was linked (" + want + "). It was renewed, or someone is in the middle.",
				Fix: "Check the new certificate on the server, then link again to pin it:", Cmd: "kild link <id> <url>", Code: "tls_pin_mismatch"}
		}
		return nil
	}
}

// showDeviceCode prints the browser sign-in step (plan 4.1).
func showDeviceCode(dc deviceCode) {
	if flagJSON {
		fmt.Fprintf(os.Stderr, `{"verification_uri_complete":%q,"user_code":%q}`+"\n", dc.VerificationURIComplete, dc.UserCode)
		return
	}
	opened := ""
	if dc.Opened {
		opened = stderr.paint(rDim, "   (opened for you)")
	}
	stderr.step("auth", gActive, "Authorize in your browser:")
	stderr.step("", gNone, stderr.paint(rAccent, dc.VerificationURIComplete)+opened)
	stderr.step("", gNone, "Check that the page shows the code  "+stderr.paint(rBold, dc.UserCode))
	stderr.note("", "Waiting for approval; the code expires at "+dc.ExpiresAt.Local().Format("15:04")+". Ctrl+C cancels.")
}

// findOwnToken finds the pasted token among the account's tokens by its hint.
func findOwnToken(ctx context.Context, c *apiClient) apiToken {
	var list []apiToken
	if c.do(ctx, http.MethodGet, "/v1/me/tokens", nil, nil, &list) != nil {
		return apiToken{}
	}
	var match []apiToken
	for _, t := range list {
		if t.RevokedAt == nil && t.Hint != "" && strings.HasSuffix(c.token, strings.TrimPrefix(t.Hint, "…")) {
			match = append(match, t)
		}
	}
	if len(match) == 1 {
		return match[0]
	}
	return apiToken{}
}

// ---- instances, default, remove, whoami, url ----

func init() {
	var offline bool
	inst := &cobra.Command{
		Use:   "instances",
		Short: "List the linked instances: ID, address, who you are there, token expiry",
		Long: `Lists every instance this CLI is linked to, and on a server this machine's own
instance. Each is checked in parallel (version, reachable) unless --offline; the
check waits at most the CLI setting cli.instances.probe_timeout (3s).`,
		Example: `  kild instances
  kild instances --offline
  kild instances rename example prod`,
		Aliases: []string{"instance"},
		Args:    cobra.NoArgs,
		RunE:    func(cmd *cobra.Command, _ []string) error { return runInstances(cmd, offline) },
	}
	inst.Flags().BoolVar(&offline, "offline", false, "don't contact the instances")
	inst.AddCommand(cli(&cobra.Command{
		Use:               "rename <id> <new id>",
		Short:             "Give a linked instance another ID",
		Args:              cobra.ExactArgs(2),
		ValidArgsFunction: completeInstanceArg,
		RunE:              func(_ *cobra.Command, args []string) error { return renameInstance(args[0], args[1]) },
	}))
	root.AddCommand(cli(inst))

	var unset bool
	def := &cobra.Command{
		Use:     "default [id]",
		Aliases: []string{"context"},
		Short:   "Show or set the default instance (used when a command names none)",
		Example: `  kild default
  kild default prod
  kild default --unset`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeInstanceArg,
		RunE:              func(_ *cobra.Command, args []string) error { return runDefault(args, unset) },
	}
	def.Flags().BoolVar(&unset, "unset", false, "have no default (commands then need an ID when several are linked)")
	root.AddCommand(cli(def))

	var keep bool
	rm := &cobra.Command{
		Use:     "remove <id>",
		Aliases: []string{"rm"},
		Short:   "Revoke an instance's token and forget it",
		Long: `Revokes the token this CLI holds for the instance on the server (so a copied
config is useless), then forgets the instance. Asks first; --yes skips the
question. --keep-token forgets it without revoking (the token stays valid).`,
		Example: `  kild remove prod
  kild remove lab --keep-token --yes`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeInstanceArg,
		RunE:              func(cmd *cobra.Command, args []string) error { return runRemove(cmd, args[0], keep) },
	}
	rm.Flags().BoolVar(&keep, "keep-token", false, "don't revoke the token on the server")
	root.AddCommand(cli(clientFlags(rm)))

	root.AddCommand(cli(clientFlags(&cobra.Command{
		Use:     "whoami",
		Short:   "Who the saved token signs you in as, its scopes and expiry",
		Example: "  kild whoami\n  kild prod whoami --json",
		Args:    cobra.NoArgs,
		RunE:    runWhoami,
	})))

	var open bool
	u := &cobra.Command{
		Use:     "url",
		Short:   "Print the instance's dashboard address (--open opens it)",
		Example: "  kild url\n  kild prod url --open",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, false)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(map[string]string{"instance": c.name, "url": c.base.String()})
			}
			_, _ = fmt.Fprintln(os.Stdout, c.base.String())
			if open {
				if err := openLink(c.base.String()); err != nil {
					stderr.step("", gInfo, "Couldn't open a browser here ("+err.Error()+"): open the address yourself.")
				}
			}
			return nil
		},
	}
	u.Flags().BoolVar(&open, "open", false, "also open it in your browser")
	root.AddCommand(cli(clientFlags(u)))
}

type instanceRow struct {
	ID        string    `json:"id"`
	URL       string    `json:"url"`
	User      *userInfo `json:"user,omitempty"`
	SignedIn  bool      `json:"signedIn"`
	Expires   time.Time `json:"tokenExpires,omitzero"`
	Default   bool      `json:"default"`
	Local     bool      `json:"local,omitempty"`
	Version   string    `json:"version,omitempty"`
	Reachable *bool     `json:"reachable,omitempty"`
	Problem   string    `json:"problem,omitempty"`
}

func runInstances(cmd *cobra.Command, offline bool) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	var rows []instanceRow
	for _, id := range cfg.ids() {
		in := cfg.Instances[id]
		rows = append(rows, instanceRow{ID: id, URL: in.URL, User: in.User, SignedIn: in.Token != "", Expires: in.Expires, Default: id == cfg.Default})
	}
	for id, m := range localInstances() {
		if cfg.Instances[id] == nil {
			rows = append(rows, instanceRow{ID: id, URL: m.URL(), Local: true, Version: m.Version})
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	if !offline && len(rows) > 0 {
		probe, err := time.ParseDuration(cliSetting("cli.instances.probe_timeout", "3s"))
		if err != nil || probe <= 0 {
			probe = 3 * time.Second
		}
		var wg sync.WaitGroup
		for i := range rows {
			wg.Go(func() {
				r := &rows[i]
				var in *instance
				if r.Local {
					in = &instance{URL: r.URL}
				} else {
					in = cfg.Instances[r.ID]
				}
				c, err := instanceClient(cfg, r.ID, in)
				ok := false
				if err == nil {
					c.timeout = probe
					var h apiHealth
					if err = c.do(cmd.Context(), http.MethodGet, "/v1/health", nil, nil, &h); err == nil {
						ok, r.Version = true, h.Version
					}
				}
				if err != nil {
					var ce *cliError
					if errors.As(err, &ce) {
						r.Problem = ce.What
					} else {
						r.Problem = err.Error()
					}
				}
				r.Reachable = &ok
			})
		}
		wg.Wait()
	}
	if flagJSON {
		if rows == nil {
			rows = []instanceRow{}
		}
		return printJSON(map[string]any{"config": cfg.path, "default": cfg.Default, "instances": rows})
	}
	if len(rows) == 0 {
		stdout.step("", gInfo, "No instance is linked yet.")
		stdout.step("", gNone, stdout.paint(rAccent, "kild link https://your-kild-server"))
		return nil
	}
	var out [][]string
	for _, r := range rows {
		id := r.ID
		if r.Default {
			id = stdout.paint(rAccent, id+" *")
		}
		who := stdout.paint(rDim, "not signed in")
		if r.SignedIn && r.User != nil {
			who = r.User.Email + stdout.paint(rDim, " "+r.User.Role)
		}
		exp := ""
		if !r.Expires.IsZero() {
			exp = r.Expires.Local().Format("2 Jan 2006")
		}
		state := ""
		switch {
		case r.Reachable == nil:
		case *r.Reachable:
			state = stdout.paint(rGreen, "up") + stdout.paint(rDim, " "+r.Version)
		default:
			state = stdout.paint(rRed, "unreachable") + stdout.paint(rDim, " "+r.Problem)
		}
		out = append(out, []string{id, r.URL, who, exp, state})
	}
	table(stdout, []string{"INSTANCE", "URL", "SIGNED IN AS", "TOKEN EXPIRES", "STATE"}, out)
	stdout.note("", "* default"+stdout.dot()+"run a command on one: kild <id> <command>"+stdout.dot()+shortPath(cfg.path))
	return nil
}

func renameInstance(from, to string) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if cfg.Instances[from] == nil {
		_, _, err := resolveRef(nil, cfg, from)
		return err
	}
	to = strings.ToLower(to)
	if err := validInstanceID(to); err != nil {
		return err
	}
	if reservedWord(to) {
		return &cliError{What: "kild " + to + " is a command", Why: "An instance can't share a command's name.", Fix: "Pick another ID.", Code: "reserved_instance_id"}
	}
	if cfg.Instances[to] != nil && to != from {
		return &cliError{What: to + " is already linked", Why: "It points at " + cfg.Instances[to].URL + ".", Fix: "Remove it first, or pick another ID:", Cmd: "kild remove " + to, Code: "instance_exists"}
	}
	cfg.Instances[to] = cfg.Instances[from]
	if to != from {
		delete(cfg.Instances, from)
	}
	if cfg.Default == from {
		cfg.Default = to
	}
	if err := cfg.save(); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(map[string]string{"from": from, "to": to})
	}
	stdout.step("", gOK, "Renamed "+from+" to "+to)
	return nil
}

func runDefault(args []string, unset bool) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	switch {
	case unset:
		cfg.Default = ""
		if err := cfg.save(); err != nil {
			return err
		}
	case len(args) == 1:
		id, in, err := resolveRef(nil, cfg, args[0])
		if err != nil {
			return err
		}
		if cfg.Instances[id] != in { // a local install nobody signed in to yet
			return &cliError{What: id + " is not linked", Why: "It is this machine's instance, but this CLI has not signed in to it.", Fix: "Sign in first:", Cmd: "kild login " + id, Code: "not_signed_in"}
		}
		cfg.Default = id
		if err := cfg.save(); err != nil {
			return err
		}
	}
	if cfg.Instances[cfg.Default] == nil {
		cfg.Default = "" // removed by hand from the file
	}
	if flagJSON {
		return printJSON(map[string]string{"default": cfg.Default})
	}
	if cfg.Default == "" {
		stdout.step("", gInfo, "No default instance"+stdout.paint(rDim, stdout.dot()+"set one: kild default <id>"))
		return nil
	}
	verb := "Default instance: "
	if len(args) == 1 {
		verb = "Default instance is now "
	}
	stdout.step("", gOK, verb+stdout.paint(rBold, cfg.Default)+stdout.paint(rDim, stdout.dot()+cfg.Instances[cfg.Default].URL))
	return nil
}

func runRemove(cmd *cobra.Command, ref string, keep bool) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	id, in, err := resolveRef(nil, cfg, ref) // nil: never offer to link what is being removed
	if err != nil {
		return err
	}
	if cfg.Instances[id] != in {
		return &cliError{What: id + " is not linked", Why: "It is this machine's own instance; there is nothing saved to remove.", Fix: "Sign out of it instead:", Cmd: "kild logout", Code: "not_linked"}
	}
	if !flagYes {
		if !interactive() {
			return &cliError{What: "Removing " + id + " needs confirmation", Why: "There is no terminal to ask in (or --json is on).", Fix: "Run it again with --yes once you are sure:", Cmd: "kild remove " + id + " --yes", Code: "confirmation_required"}
		}
		what := "Remove " + id + " (" + in.URL + ")? Its token is revoked."
		if keep || in.TokenID == "" {
			what = "Forget " + id + " (" + in.URL + ")?"
		}
		ok, err := confirm("remove", what, false)
		if err != nil {
			return err
		}
		if !ok {
			return huhAborted()
		}
	}
	revoked := false
	if !keep && in.TokenID != "" && in.Token != "" {
		c, err := instanceClient(cfg, id, in)
		if err == nil {
			c.token = in.Token
			err = c.do(cmd.Context(), http.MethodDelete, "/v1/me/tokens/"+url.PathEscape(in.TokenID), nil, nil, nil)
		}
		var ce *cliError
		switch {
		case err == nil, errors.As(err, &ce) && (ce.Code == "unauthenticated" || ce.Code == "not_found"):
			revoked = true
		default:
			if !flagJSON {
				stderr.step("token", gWarn, "Couldn't revoke the token ("+err.Error()+"). It stays valid until it expires: revoke it in the dashboard under Settings > API tokens > Linked CLIs.")
			}
		}
	}
	delete(cfg.Instances, id)
	if cfg.Default == id {
		cfg.Default = ""
		if ids := cfg.ids(); len(ids) == 1 {
			cfg.Default = ids[0]
		}
	}
	if err := cfg.save(); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(map[string]any{"removed": id, "url": in.URL, "revoked": revoked})
	}
	msg := "Removed " + id + stderr.paint(rDim, stderr.dot()+in.URL)
	if revoked {
		msg += stderr.paint(rDim, stderr.dot()+"token revoked")
	}
	stderr.step("", gOK, msg)
	if l, _ := findLink("."); l != nil && sameServer(l.Server, in.URL) {
		stderr.note("", shortPath(l.dir)+" stays attached to a service there; kild detach removes that.")
	}
	return nil
}

// huhAborted is the user's "No": exit 130 like a cancelled prompt.
func huhAborted() error { return context.Canceled }

func runWhoami(cmd *cobra.Command, _ []string) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	var me apiUser
	if err := c.do(ctx, http.MethodGet, "/v1/me", nil, nil, &me); err != nil {
		return err
	}
	var tok apiToken
	if c.prof != nil && c.prof.TokenID != "" && !c.tokenEnv {
		var list []apiToken
		if c.do(ctx, http.MethodGet, "/v1/me/tokens", nil, nil, &list) == nil {
			for _, t := range list {
				if t.ID == c.prof.TokenID {
					tok = t
				}
			}
		}
	}
	if flagJSON {
		return printJSON(map[string]any{"instance": c.name, "url": c.base.String(), "user": me, "token": tok})
	}
	stdout.step("user", gOK, me.info().String()+stdout.paint(rDim, stdout.dot()+me.Role))
	stdout.step("instance", gInfo, firstNonEmpty(c.name, "-")+stdout.paint(rDim, stdout.dot()+c.base.String()))
	switch {
	case tok.ID != "":
		stdout.step("token", gInfo, fmt.Sprintf("%q", tok.Name)+stdout.paint(rDim, stdout.dot()+"expires "+tok.ExpiresAt.Local().Format("2 Jan 2006")+stdout.dot()+tok.ID))
	case c.tokenEnv:
		stdout.step("token", gInfo, "from KILD_TOKEN or --token")
	}
	return nil
}
