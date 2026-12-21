package main

// kild access set, edit, apply and reset: change a service's access policy
// (config.access, D199) from the CLI. Each is the same staged change the
// dashboard's Access tab makes (POST /v1/environments/{id}/changeset/changes,
// op update, patch.config.access), then applies only that change like every
// CLI edit (D171; --stage stops at the draft, and where
// envs.changes.instant_apply is on it applies as it is staged). The policy
// sent replaces the old one whole (mergePatchOf, ops_envs.go). Turning
// protection off or letting anyone in asks first (--yes for scripts). D305.
// References: gh issue edit --add-label/--remove-label (list edits),
// kubectl edit (reopen with the error at the top, unchanged file cancels,
// a failed save keeps the file), gcloud iap settings get/set FILE.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
)

// cliPolicy is config.access as core/access.Policy writes it.
type cliPolicy struct {
	Protected bool       `json:"protected" yaml:"protected"`
	Methods   cliMethods `json:"methods" yaml:"methods"`
	Hosts     []string   `json:"hosts,omitempty" yaml:"hosts,omitempty"`
	Paths     []string   `json:"paths,omitempty" yaml:"paths,omitempty"`
	Bypass    []string   `json:"bypass,omitempty" yaml:"bypass,omitempty"`
	Session   int        `json:"sessionSeconds,omitempty" yaml:"sessionSeconds,omitempty"`
}

type cliMethods struct {
	Password  bool      `json:"password,omitempty" yaml:"password,omitempty"`
	Email     *cliAllow `json:"email,omitempty" yaml:"email,omitempty"`
	Kild      *cliAllow `json:"kild,omitempty" yaml:"kild,omitempty"`
	SSO       *cliAllow `json:"sso,omitempty" yaml:"sso,omitempty"`
	Tailscale *cliAllow `json:"tailscale,omitempty" yaml:"tailscale,omitempty"`
	Addresses []string  `json:"addresses,omitempty" yaml:"addresses,omitempty"`
	Tokens    bool      `json:"tokens,omitempty" yaml:"tokens,omitempty"`
}

var accessMethodNames = []string{"password", "email", "kild", "sso", "tailscale", "tokens"}

// allowRef is the method behind an allow-list name, nil when it has none.
func (m *cliMethods) allowRef(name string) **cliAllow {
	switch name {
	case "email":
		return &m.Email
	case "kild":
		return &m.Kild
	case "sso":
		return &m.SSO
	case "tailscale":
		return &m.Tailscale
	}
	return nil
}

func (p cliPolicy) clone() cliPolicy {
	var out cliPolicy
	b, _ := json.Marshal(p)
	_ = json.Unmarshal(b, &out)
	return out
}

// accessSetOpts are kild access set's flags.
type accessSetOpts struct {
	protect, public                              bool
	addMethod, removeMethod                      []string
	allow, disallow                              []string
	ssoProvider, session                         string
	addIP, removeIP, addHost, removeHost         []string
	addPath, removePath, addBypass, removeBypass []string
}

// rerunLine is this command as typed, for "confirm with --yes".
func rerunLine() string {
	parts := []string{"kild"}
	for _, a := range os.Args[1:] {
		parts = append(parts, quoteArg(a))
	}
	return strings.Join(parts, " ")
}

func usageErr(what, why, cmd string) *cliError {
	return &cliError{What: what, Why: why, Fix: "For example:", Cmd: cmd, Code: "usage"}
}

func addOnce(list []string, vs ...string) []string {
	for _, v := range vs {
		if v = strings.TrimSpace(v); v != "" && !slices.Contains(list, v) {
			list = append(list, v)
		}
	}
	return list
}

func removeAll(list []string, vs ...string) []string {
	return slices.DeleteFunc(list, func(x string) bool { return slices.Contains(vs, x) })
}

// pairs reads --allow email=@a.com,@b.com: an entry without "method=" belongs to the method before it.
func allowPairs(flag string, vals []string) ([][2]string, error) {
	var out [][2]string
	cur := ""
	for _, v := range vals {
		if m, e, ok := strings.Cut(v, "="); ok && slices.Contains([]string{"email", "kild", "sso", "tailscale"}, m) {
			cur, v = m, e
		}
		if cur == "" {
			return nil, usageErr("Can't read --"+flag+" "+v, "Name the way in the entry is for: email, kild, sso or tailscale.", "--"+flag+" email=@example.com")
		}
		out = append(out, [2]string{cur, strings.TrimSpace(v)})
	}
	return out, nil
}

// apply changes p as the flags say; it reports whether any was given.
func (o accessSetOpts) apply(p *cliPolicy) (bool, error) {
	if o.protect && o.public {
		return false, usageErr("--protect and --public contradict each other", "A service is either protected or public.", "kild access set web --protect")
	}
	given := o.protect || o.public || o.ssoProvider != "" || o.session != ""
	for _, l := range [][]string{o.addMethod, o.removeMethod, o.allow, o.disallow, o.addIP, o.removeIP, o.addHost, o.removeHost, o.addPath, o.removePath, o.addBypass, o.removeBypass} {
		given = given || len(l) > 0
	}
	if o.protect {
		p.Protected = true
	}
	if o.public {
		p.Protected = false
	}
	m := &p.Methods
	for _, name := range o.removeMethod {
		switch name {
		case "password":
			m.Password = false
		case "tokens":
			m.Tokens = false
		default:
			ref := m.allowRef(name)
			if ref == nil {
				return false, usageErr("There is no way in called "+name, "Ways in: "+strings.Join(accessMethodNames, ", ")+" (addresses: --remove-ip).", "--remove-method sso")
			}
			*ref = nil
		}
	}
	for _, name := range o.addMethod {
		switch name {
		case "password":
			m.Password = true
		case "tokens":
			m.Tokens = true
		default:
			ref := m.allowRef(name)
			if ref == nil {
				return false, usageErr("There is no way in called "+name, "Ways in: "+strings.Join(accessMethodNames, ", ")+" (addresses: --add-ip).", "--add-method password")
			}
			if *ref == nil {
				*ref = &cliAllow{}
			}
		}
	}
	allow, err := allowPairs("allow", o.allow)
	if err != nil {
		return false, err
	}
	for _, a := range allow {
		ref := m.allowRef(a[0])
		if *ref == nil {
			*ref = &cliAllow{} // allowing someone turns the way in on
		}
		(*ref).Allow = addOnce((*ref).Allow, a[1])
	}
	deny, err := allowPairs("disallow", o.disallow)
	if err != nil {
		return false, err
	}
	for _, a := range deny {
		if ref := m.allowRef(a[0]); *ref != nil {
			(*ref).Allow = removeAll((*ref).Allow, a[1])
		}
	}
	if o.ssoProvider != "" {
		if m.SSO == nil {
			m.SSO = &cliAllow{}
		}
		m.SSO.Provider = o.ssoProvider
		if o.ssoProvider == "any" {
			m.SSO.Provider = ""
		}
	}
	m.Addresses = addOnce(removeAll(m.Addresses, o.removeIP...), o.addIP...)
	p.Hosts = addOnce(removeAll(p.Hosts, o.removeHost...), o.addHost...)
	p.Paths = addOnce(removeAll(p.Paths, o.removePath...), o.addPath...)
	p.Bypass = addOnce(removeAll(p.Bypass, o.removeBypass...), o.addBypass...)
	if s := strings.TrimSpace(o.session); s != "" {
		if s == "0" || s == "default" {
			p.Session = 0
		} else {
			d, err := parseDays(s)
			if err != nil || d < time.Minute || d > 365*24*time.Hour {
				return false, usageErr("Can't read --session "+s, "A sign-in lasts between a minute and a year; 0 or default uses the access.session.max_age setting.", "--session 12h  or  --session 7d")
			}
			p.Session = int(d.Round(time.Second) / time.Second)
		}
	}
	return given, nil
}

func validAccessAllow(a string) bool {
	if a == "*" {
		return true
	}
	if d, ok := strings.CutPrefix(a, "@"); ok {
		return len(d) > 1 && strings.Contains(d, ".") && !strings.ContainsAny(d, "@ ")
	}
	at := strings.LastIndex(a, "@")
	return at > 0 && at < len(a)-1 && !strings.ContainsAny(a, " ")
}

func validAccessPath(p string) bool {
	return strings.HasPrefix(p, "/") && !strings.ContainsAny(p, "?#\\ ") && !strings.Contains(strings.TrimSuffix(p, "/*"), "*")
}

// checkPolicy mirrors the cheap part of core/access Policy.Validate, with
// CLI fixes; the server checks again, with what the instance lacks.
func checkPolicy(p cliPolicy, svc string) error {
	if !p.Protected {
		return nil
	}
	set := "kild access set " + svc
	m := p.Methods
	if !m.Password && !m.Tokens && m.Email == nil && m.Kild == nil && m.SSO == nil && m.Tailscale == nil && len(m.Addresses) == 0 {
		return &cliError{What: "A protected service needs a way in", Why: "No password, emailed code, Kild account, single sign-on, Tailscale, address or machine token would let anyone in.",
			Fix: "Add one, or make it public:", Cmd: set + " --add-method kild", Code: "invalid"}
	}
	if m.Email != nil && len(m.Email.Allow) == 0 {
		return &cliError{What: "Emailed codes need a list of who may get one", Why: "methods.email.allow is empty.", Fix: "Allow emails, @domains, or * for anyone with an inbox:", Cmd: set + " --allow email=@example.com", Code: "invalid"}
	}
	for _, name := range []string{"email", "kild", "sso", "tailscale"} {
		if a := *m.allowRef(name); a != nil {
			for _, v := range a.Allow {
				if !validAccessAllow(v) {
					return &cliError{What: fmt.Sprintf("%q is not an email, an @domain or *", v), Why: "methods." + name + ".allow takes those only.", Fix: "Remove it:", Cmd: set + " --disallow " + name + "=" + quoteArg(v), Code: "invalid"}
				}
			}
		}
	}
	for _, a := range m.Addresses {
		if _, err := netip.ParsePrefix(a); err != nil {
			if _, err := netip.ParseAddr(a); err != nil {
				return &cliError{What: fmt.Sprintf("%q is not an address or CIDR", a), Why: "methods.addresses takes addresses (203.0.113.7) and CIDRs (203.0.113.0/24).", Fix: "Remove it:", Cmd: set + " --remove-ip " + quoteArg(a), Code: "invalid"}
			}
		}
	}
	for field, list := range map[string][]string{"paths": p.Paths, "bypass": p.Bypass} {
		for _, v := range list {
			if !validAccessPath(v) {
				flag := map[string]string{"paths": "path", "bypass": "bypass"}[field]
				return &cliError{What: fmt.Sprintf("%q is not a path pattern", v), Why: field + " takes /exact, /prefix/ or /prefix/* (no query, no other *).", Fix: "Remove it:", Cmd: set + " --remove-" + flag + " " + quoteArg(v), Code: "invalid"}
			}
		}
	}
	for _, h := range p.Hosts {
		if h == "" || strings.ContainsAny(h, "/:* ") {
			return &cliError{What: fmt.Sprintf("%q is not one of the service's domains", h), Why: "hosts takes bare domains: no scheme, port or path.", Fix: "Remove it:", Cmd: set + " --remove-host " + quoteArg(h), Code: "invalid"}
		}
	}
	if p.Session < 0 || p.Session > 365*86400 {
		return &cliError{What: "sessionSeconds is out of range", Why: "A sign-in lasts between 0 (the access.session.max_age setting) and 31536000 seconds (a year).", Fix: "For example:", Cmd: set + " --session 12h", Code: "invalid"}
	}
	return nil
}

// policyLines is a policy as comparable one-line facts, for the change summary.
func policyLines(p cliPolicy) []string {
	out := []string{"public"}
	if p.Protected {
		out[0] = "protected"
	}
	m := p.Methods
	if m.Password {
		out = append(out, "password")
	}
	for _, name := range []string{"email", "kild", "sso", "tailscale"} {
		a := *m.allowRef(name)
		if a == nil {
			continue
		}
		out = append(out, name)
		if a.Provider != "" {
			out = append(out, name+" provider "+a.Provider)
		}
		for _, v := range a.Allow {
			out = append(out, name+" allows "+v)
		}
	}
	if m.Tokens {
		out = append(out, "machine tokens")
	}
	for _, v := range m.Addresses {
		out = append(out, "address "+v)
	}
	for _, v := range p.Hosts {
		out = append(out, "host "+v)
	}
	for _, v := range p.Paths {
		out = append(out, "path "+v)
	}
	for _, v := range p.Bypass {
		out = append(out, "bypass "+v)
	}
	if p.Session > 0 {
		out = append(out, "session "+(time.Duration(p.Session)*time.Second).String())
	}
	return out
}

// policyDiff lists what changes, "- " removed then "+ " added.
func policyDiff(before, after cliPolicy) []string {
	b, a := policyLines(before), policyLines(after)
	var out []string
	for _, l := range b {
		if !slices.Contains(a, l) {
			out = append(out, "- "+l)
		}
	}
	for _, l := range a {
		if !slices.Contains(b, l) {
			out = append(out, "+ "+l)
		}
	}
	return out
}

// accessDanger says how a change opens the service up; empty when it doesn't.
func accessDanger(before, after cliPolicy) []string {
	if !before.Protected { // anything is tighter than public
		return nil
	}
	if !after.Protected {
		return []string{"Anyone with the address can open it."}
	}
	newly := func(ok func(cliPolicy) bool) bool { return ok(after) && !ok(before) }
	var out []string
	if newly(func(p cliPolicy) bool { return p.Methods.Email != nil && slices.Contains(p.Methods.Email.Allow, "*") }) {
		out = append(out, "Anyone with an inbox can get a code (email allows *).")
	}
	if newly(func(p cliPolicy) bool {
		return p.Methods.SSO != nil && (len(p.Methods.SSO.Allow) == 0 || slices.Contains(p.Methods.SSO.Allow, "*"))
	}) {
		out = append(out, "Anyone the single sign-on provider signs in gets in, member or not (sso has no allow list).")
	}
	if newly(func(p cliPolicy) bool {
		return slices.ContainsFunc(p.Methods.Addresses, func(a string) bool { pr, err := netip.ParsePrefix(a); return err == nil && pr.Bits() == 0 })
	}) {
		out = append(out, "Every address gets in without signing in (0.0.0.0/0 or ::/0).")
	}
	if newly(func(p cliPolicy) bool { return slices.Contains(p.Bypass, "/*") }) {
		out = append(out, "Every path skips the sign-in (bypass /*).")
	}
	return out
}

// accessEdit is what set, edit, apply and reset share: the service, its
// access view and the policy its draft has now.
type accessEdit struct {
	s     *scope
	e     apiEnv
	r     treeRes
	a     cliAccess
	cur   cliPolicy
	own   bool // the draft sets config.access
	flags *editOpts
}

func loadAccessEdit(cmd *cobra.Command, ref string, o *editOpts) (*accessEdit, error) {
	s, err := newScope(cmd)
	if err != nil {
		return nil, err
	}
	_, e, r, err := s.service(ref)
	if err != nil {
		return nil, err
	}
	x := &accessEdit{s: s, e: e, r: r, flags: o}
	if err := s.c.do(cmd.Context(), http.MethodGet, accessPath(r, ""), nil, nil, &x.a); err != nil {
		return nil, err
	}
	if !x.a.CanEdit {
		return nil, &cliError{What: "You can't change who may open " + r.Name, Why: "Changing an access policy needs deploy rights on the environment.", Fix: "Ask an owner or admin of the project for them.", Code: "forbidden"}
	}
	v, _, err := s.viewOf(e, r.ID)
	if err != nil {
		return nil, err
	}
	// Like the dashboard: the draft's own policy, else the default that applies, else public.
	if raw, ok := v.Config["access"].(map[string]any); ok {
		x.own = true
		b, _ := json.Marshal(raw)
		_ = json.Unmarshal(b, &x.cur)
	} else if x.a.FromDefault {
		x.cur = x.a.Policy.clone()
	}
	return x, nil
}

// write stages next as the service's policy (nil: follow the project default) and applies it.
func (x *accessEdit) write(next *cliPolicy, rerun string) error {
	var after cliPolicy // following the default: the default's policy, else public
	if next != nil {
		if err := checkPolicy(*next, quoteArg(x.r.Name)); err != nil {
			return err
		}
		after = *next
	} else if d := x.a.Default; d != nil && !d.PreviewsOnly {
		after = d.Policy
	}
	diff := policyDiff(x.cur, after)
	if next != nil && x.own && len(diff) == 0 {
		stdout.step(x.r.Name, gInfo, "Nothing to change: the policy already says that.")
		return nil
	}
	if next == nil && !x.own {
		stdout.step(x.r.Name, gInfo, "It already follows the project default.")
		return nil
	}
	if !flagJSON {
		for _, l := range diff {
			role := rGreen
			if strings.HasPrefix(l, "- ") {
				role = rRed
			}
			stdout.step("", gNone, stdout.paint(role, l))
		}
	}
	if danger := accessDanger(x.cur, after); len(danger) > 0 {
		ok, err := mustConfirm("access", "Open "+x.r.Name+" up? "+strings.Join(danger, " "), rerun)
		if err != nil || !ok {
			return err
		}
	}
	// next nil sends "access": null, which drops the service's own policy.
	res, err := x.s.edit(x.e, x.r.ID, map[string]any{"op": "update", "resourceId": x.r.ID, "patch": map[string]any{"config": map[string]any{"access": next}}}, false, *x.flags)
	if err != nil {
		return err
	}
	done := "access policy of " + x.r.Name + " changed"
	if next == nil {
		done = x.r.Name + " follows the project default"
	}
	if err := printEdit(done, res, "kild service apply "+quoteArg(x.r.Name), ""); err != nil || flagJSON {
		return err
	}
	x.a.Policy = after
	printAccessProblems(x.a, x.r.Name)
	return nil
}

// decodePolicy reads a policy file: JSON, or YAML; unknown fields are refused (a typo would drop a way in).
func decodePolicy(raw []byte, svc string) (cliPolicy, error) {
	var p cliPolicy
	var err error
	raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")) // a UTF-8 BOM (Notepad, PowerShell); YAML reads UTF-16 itself
	if t := bytes.TrimSpace(raw); bytes.HasPrefix(t, []byte("{")) {
		d := json.NewDecoder(bytes.NewReader(t))
		d.DisallowUnknownFields()
		err = d.Decode(&p)
	} else {
		d := yaml.NewDecoder(bytes.NewReader(raw))
		d.KnownFields(true)
		err = d.Decode(&p)
		if errors.Is(err, io.EOF) {
			return p, &cliError{What: "The policy is empty", Why: "There was nothing to read.", Fix: "Write one (kild access edit shows the format), or follow the project default:", Cmd: "kild access reset " + svc, Code: "empty"}
		}
	}
	if err == nil {
		return p, nil
	}
	why := strings.NewReplacer(" in type main.cliPolicy", "", " in type main.cliMethods", " under methods", " in type main.cliAllow", "", "main.", "").Replace(err.Error())
	e := &cliError{What: "Can't read the policy", Why: why + ".", Fix: "Fields: protected, methods (password, email, kild, sso, tailscale, addresses, tokens), hosts, paths, bypass, sessionSeconds. See the format with:", Cmd: "kild access edit " + svc, Code: "invalid", err: err}
	if strings.Contains(err.Error(), `"policy"`) || strings.Contains(err.Error(), "field policy") {
		e.Fix, e.Cmd = "That is the whole access view: pass only its policy, e.g.", "kild access "+svc+" --json | jq .policy > policy.json"
	}
	return p, e
}

const policyHelp = `# Access policy of %s (the service's config.access, the same as in .kild/project.yaml).
# Save and close the editor to apply it; close it without a change to cancel.
#
# protected: true          false: anyone can open it (the ways in are kept, unused)
# methods:                 any one of them lets a visitor in
#   password: true         the shared password (kild access password set %s)
#   email: {allow: ["@example.com"]}   a code emailed to these emails, @domains or *
#   kild: {}               a Kild account in the project; allow: [...] narrows it
#   sso: {provider: "", allow: []}     single sign-on; empty provider: any, empty allow: anyone it signs in
#   tailscale: {}          a tailnet user; allow: logins or @domains
#   addresses: [203.0.113.0/24]        addresses or CIDRs that skip the sign-in
#   tokens: true           machine tokens (kild access tokens create <name> %s)
# hosts: [app.example.com] only these of its domains; none: all
# paths: [/admin/*]        only these paths; none: every path
# bypass: [/healthz]       paths that never ask
# sessionSeconds: 43200    how long a sign-in lasts; 0: the access.session.max_age setting
`

// editorCommand is --editor, else VISUAL, else EDITOR, else the system's plain editor.
func editorCommand(flag string) []string {
	ed := firstNonEmpty(flag, os.Getenv("VISUAL"), os.Getenv("EDITOR"))
	if ed == "" {
		ed = "vi"
		if runtime.GOOS == "windows" {
			ed = "notepad"
		}
	}
	return strings.Fields(ed) // shortcut: no shell quoting, so an editor path with spaces needs a wrapper script
}

// editPolicy opens the policy in an editor until try accepts it, kubectl edit style:
// a mistake reopens it with the error at the top, an unchanged file cancels.
func editPolicy(x *accessEdit, editor string, try func(cliPolicy) error) error {
	if !interactive() {
		return &cliError{What: "There is no terminal to edit in", Why: "kild access edit opens an editor.", Fix: "In scripts, write the policy to a file and apply it:", Cmd: "kild access apply -f policy.yaml " + quoteArg(x.r.Name), Code: "no_terminal"}
	}
	name := quoteArg(x.r.Name)
	head := fmt.Sprintf(policyHelp, x.r.Name, name, name)
	if !x.own {
		head += "#\n# It has no policy of its own now (this is what applies). Saving gives it one; kild access reset " + name + " follows the default again.\n"
	}
	body, _ := yaml.Marshal(x.cur)
	f, err := os.CreateTemp("", "kild-access-*.yaml")
	if err != nil {
		return &cliError{What: "Can't make a file to edit", Why: err.Error(), Fix: "Free some disk space or set TMPDIR (TEMP on Windows) to a writable folder.", Code: "io", err: err}
	}
	path := f.Name()
	_ = f.Close()
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(path)
		}
	}()
	text := append([]byte(head+"\n"), body...)
	for {
		if err := os.WriteFile(path, text, 0o600); err != nil {
			return &cliError{What: "Can't write " + path, Why: err.Error(), Code: "io", err: err}
		}
		argv := editorCommand(editor)
		c := exec.CommandContext(x.s.cmd.Context(), argv[0], append(argv[1:], path)...)
		c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := c.Run(); err != nil {
			return &cliError{What: "The editor did not finish", Why: strings.Join(argv, " ") + ": " + err.Error() + ".",
				Fix: "Pick one that waits until you close the file with --editor, VISUAL or EDITOR (VS Code: \"code --wait\"), or skip the editor:", Cmd: "kild access apply -f policy.yaml " + name, Code: "editor", err: err}
		}
		got, err := os.ReadFile(path)
		if err != nil {
			return &cliError{What: "Can't read " + path, Why: err.Error(), Code: "io", err: err}
		}
		if bytes.Equal(got, text) {
			stderr.step("", gCancel, "Nothing changed")
			return nil
		}
		p, err := decodePolicy(got, name)
		var ce *cliError
		if errors.As(err, &ce) && ce.Code == "empty" { // an emptied file cancels, as in git commit
			stderr.step("", gCancel, "Nothing changed")
			return nil
		}
		if err == nil {
			err = try(p)
		}
		if err == nil || !errors.As(err, &ce) || ce.Code != "invalid" {
			if err != nil {
				keep = true
				stderr.note("", "Your edit is kept in "+path+" (kild access apply -f "+path+" "+name+").")
			}
			return err
		}
		// Reopen with the error on top; the user's text stays as they left it.
		msg := ce.What
		if ce.Why != "" {
			msg += ": " + ce.Why
		}
		var top strings.Builder
		top.WriteString("# Not applied, fix it and save again (or close without a change to cancel):\n")
		for _, l := range strings.Split(strings.TrimSpace(msg), "\n") {
			top.WriteString("#   " + l + "\n")
		}
		text = append([]byte(top.String()), stripErrorHead(got)...)
	}
}

// stripErrorHead drops an earlier error block, so errors don't pile up.
func stripErrorHead(b []byte) []byte {
	if !bytes.HasPrefix(b, []byte("# Not applied")) {
		return b
	}
	lines := bytes.SplitAfter(b, []byte("\n"))
	i := 1
	for i < len(lines) && bytes.HasPrefix(lines[i], []byte("#   ")) {
		i++
	}
	return bytes.Join(lines[i:], nil)
}

func readPolicyFile(file string) ([]byte, error) {
	if file == "-" {
		return io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, &cliError{What: "Can't read " + file, Why: err.Error() + ".", Fix: "Check the path (or pass - to read standard input).", Code: "io", err: err}
	}
	return b, nil
}

func accessEditCmds() []*cobra.Command {
	var o accessSetOpts
	var setE editOpts
	set := &cobra.Command{
		Use:   "set [service]",
		Short: "Change the policy with flags: protect, ways in, allow lists, addresses, scope, session",
		Long: `Changes the access policy (the service's config.access) and applies just that change, like the
dashboard's Access tab; --stage only stages it. Lists take --add-* and --remove-* (repeat a flag or
separate values with commas). Allowing someone turns their way in on. Turning protection off or
letting anyone in asks first (--yes for scripts).`,
		Example: `  kild access set web --protect --add-method kild
  kild access set web --allow email=@example.com,ana@gmail.com --session 12h
  kild access set web --add-ip 203.0.113.0/24 --add-bypass /healthz,/webhooks/*
  kild access set web --sso-provider google --allow sso=@example.com
  kild access set web --remove-method password --public --yes`,
		Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			x, err := loadAccessEdit(cmd, firstOr(args, ""), &setE)
			if err != nil {
				return err
			}
			next := x.cur.clone()
			given, err := o.apply(&next)
			if err != nil {
				return err
			}
			if !given {
				return usageErr("Nothing to change", "Pass what to change; kild access "+quoteArg(x.r.Name)+" shows the policy now.", "kild access set "+quoteArg(x.r.Name)+" --protect --add-method kild")
			}
			if !next.Protected && !o.public && len(o.addMethod)+len(o.allow) > 0 && !flagJSON {
				defer stdout.note("", "It stays public: add --protect to make visitors use these ways in.")
			}
			return x.write(&next, rerunLine())
		}}
	f := set.Flags()
	f.BoolVar(&o.protect, "protect", false, "only the ways in may open it")
	f.BoolVar(&o.public, "public", false, "anyone may open it (asks first; the ways in are kept for later)")
	f.StringSliceVar(&o.addMethod, "add-method", nil, "turn ways in on: password, email, kild, sso, tailscale, tokens")
	f.StringSliceVar(&o.removeMethod, "remove-method", nil, "turn ways in off")
	f.StringSliceVar(&o.allow, "allow", nil, "allow emails, @domains or * on a way in: email=, kild=, sso=, tailscale=")
	f.StringSliceVar(&o.disallow, "disallow", nil, "take entries off an allow list (same form as --allow)")
	f.StringVar(&o.ssoProvider, "sso-provider", "", "single sign-on through this provider id (any: every enabled one)")
	f.StringSliceVar(&o.addIP, "add-ip", nil, "addresses or CIDRs that skip the sign-in")
	f.StringSliceVar(&o.removeIP, "remove-ip", nil, "")
	f.StringSliceVar(&o.addHost, "add-host", nil, "protect only these of its domains (none: all)")
	f.StringSliceVar(&o.removeHost, "remove-host", nil, "")
	f.StringSliceVar(&o.addPath, "add-path", nil, "protect only these paths: /exact, /prefix/ or /prefix/* (none: all)")
	f.StringSliceVar(&o.removePath, "remove-path", nil, "")
	f.StringSliceVar(&o.addBypass, "add-bypass", nil, "paths that never ask, e.g. /healthz or /webhooks/*")
	f.StringSliceVar(&o.removeBypass, "remove-bypass", nil, "")
	f.StringVar(&o.session, "session", "", "how long a sign-in lasts (12h, 7d; 0 or default: access.session.max_age)")
	for _, n := range []string{"remove-ip", "remove-host", "remove-path", "remove-bypass"} {
		f.Lookup(n).Usage = "the opposite of --add-" + strings.TrimPrefix(n, "remove-")
	}
	addEditFlags(set, &setE)
	methods := cobra.FixedCompletions(accessMethodNames, cobra.ShellCompDirectiveNoFileComp)
	_ = set.RegisterFlagCompletionFunc("add-method", methods)
	_ = set.RegisterFlagCompletionFunc("remove-method", methods)
	allowComp := cobra.FixedCompletions([]string{"email=", "kild=", "sso=", "tailscale="}, cobra.ShellCompDirectiveNoSpace|cobra.ShellCompDirectiveNoFileComp)
	_ = set.RegisterFlagCompletionFunc("allow", allowComp)
	_ = set.RegisterFlagCompletionFunc("disallow", allowComp)
	_ = set.RegisterFlagCompletionFunc("session", cobra.FixedCompletions([]string{"default", "1h", "8h", "12h", "1d", "7d", "30d"}, cobra.ShellCompDirectiveNoFileComp))
	_ = set.RegisterFlagCompletionFunc("add-bypass", cobra.FixedCompletions([]string{"/healthz", "/health", "/webhooks/*", "/.well-known/*", "/favicon.ico"}, cobra.ShellCompDirectiveNoFileComp))

	var editE editOpts
	var editor string
	edit := &cobra.Command{
		Use:   "edit [service]",
		Short: "Edit the policy as YAML in your editor (--editor, VISUAL or EDITOR)",
		Long: `Opens the policy in your editor; saving applies it (--stage only stages it). A mistake reopens the
file with the error at the top; closing without a change cancels. A failed save keeps your file.`,
		Example: "  kild access edit web\n  kild access edit web --editor \"code --wait\"",
		Args:    cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			x, err := loadAccessEdit(cmd, firstOr(args, ""), &editE)
			if err != nil {
				return err
			}
			return editPolicy(x, editor, func(p cliPolicy) error {
				return x.write(&p, "kild access edit "+quoteArg(x.r.Name))
			})
		}}
	edit.Flags().StringVar(&editor, "editor", "", "editor command (default: VISUAL, then EDITOR, then notepad or vi)")
	addEditFlags(edit, &editE)

	var applyE editOpts
	var file string
	apply := &cobra.Command{
		Use:   "apply -f <file> [service]",
		Short: "Replace the policy with one from a JSON or YAML file (- for stdin)",
		Long: `Replaces the whole policy with the file's: the same shape as config.access in .kild/project.yaml
and as kild access <service> --json | jq .policy. Unknown fields are refused, so a typo can't drop a way in.`,
		Example: "  kild access web --json | jq .policy > policy.json\n  kild access apply -f policy.json web\n  cat policy.yaml | kild access apply -f - web --yes",
		Args:    cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			if file == "" {
				return usageErr("Which file?", "apply replaces the policy with a file's.", "kild access apply -f policy.yaml "+firstOr(args, "web"))
			}
			raw, err := readPolicyFile(file)
			if err != nil {
				return err
			}
			x, err := loadAccessEdit(cmd, firstOr(args, ""), &applyE)
			if err != nil {
				return err
			}
			p, err := decodePolicy(raw, quoteArg(x.r.Name))
			if err != nil {
				return err
			}
			return x.write(&p, "kild access apply -f "+quoteArg(file)+" "+quoteArg(x.r.Name))
		}}
	apply.Flags().StringVarP(&file, "file", "f", "", "policy file, JSON or YAML (- for standard input)")
	_ = apply.MarkFlagFilename("file", "yaml", "yml", "json")
	addEditFlags(apply, &applyE)

	var resetE editOpts
	reset := &cobra.Command{
		Use:     "reset [service]",
		Aliases: []string{"follow-default"},
		Short:   "Drop the service's own policy: it follows the project default (public without one)",
		Example: "  kild access reset web",
		Args:    cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			x, err := loadAccessEdit(cmd, firstOr(args, ""), &resetE)
			if err != nil {
				return err
			}
			return x.write(nil, "kild access reset "+quoteArg(x.r.Name))
		}}
	addEditFlags(reset, &resetE)

	out := []*cobra.Command{set, edit, apply, reset}
	for i, c := range out {
		out[i] = cli(clientFlags(c))
	}
	return out
}
