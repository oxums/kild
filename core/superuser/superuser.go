// Package superuser describes how to get into an app the first time (D77):
// a setup link to open, or the admin login, read from the service's
// variables, from its runtime or build logs (a regular expression, first
// matching line), or from a command a person runs in a replica. Templates
// declare it as x-kild.superuser; it is stored on the resource as
// config.superuserSetup, so it can be edited, and added to any service.
//
// Designs it follows: Cloudron's postInstallMessage (the admin login shown
// after install, docs.cloudron.io/packaging/manifest), CapRover's
// instructions.end, Coolify's SERVICE_USER_*/SERVICE_PASSWORD_* shown with the
// variables, and Railway's advice to generate credentials instead of
// shipping defaults (docs.railway.com/templates/best-practices).
package superuser

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Kinds of setup.
const (
	KindURL         = "url"         // a setup link: open it to create the first admin
	KindCredentials = "credentials" // a user and password to sign in with
)

// Limits on a setup (they bound the work one request does).
const (
	MaxSources = 8
	maxText    = 500
	maxRegex   = 1000
)

// Setup is config.superuserSetup and a template service's x-kild.superuser.
type Setup struct {
	Title string   `yaml:"title" json:"title,omitempty" doc:"Heading of the card, e.g. PocketBase superuser."`
	Kind  string   `yaml:"kind" json:"kind" enum:"url,credentials" doc:"url: a setup link to open; credentials: a user and password."`
	Hint  string   `yaml:"hint" json:"hint,omitempty" doc:"One line shown with it: what to do next."`
	From  []Source `yaml:"from" json:"from" doc:"Where the value comes from, tried in order."`
	// When keeps it only while a template condition holds (templates only:
	// evaluated when the template is added, never stored).
	When string `yaml:"when" json:"-"`
}

// Source is one place to read the value from: exactly one of its fields.
type Source struct {
	Env     *Env     `yaml:"env" json:"env,omitempty" doc:"The service's variables."`
	Logs    *Logs    `yaml:"logs" json:"logs,omitempty" doc:"The first line of the current deployment's logs the regex matches."`
	Command *Command `yaml:"command" json:"command,omitempty" doc:"A command run in a replica when someone clicks Run (never automatically)."`
	Value   *Fields  `yaml:"value" json:"value,omitempty" doc:"Fixed text: an app's documented default login (Umami's admin / umami), or a setup path like /ghost/#/setup."`
}

// Type is env, logs or command.
func (s Source) Type() string {
	switch {
	case s.Env != nil:
		return "env"
	case s.Logs != nil:
		return "logs"
	case s.Command != nil:
		return "command"
	case s.Value != nil:
		return "value"
	}
	return ""
}

// Env names the variables that hold each field.
type Env struct {
	User     string `yaml:"user" json:"user,omitempty"`
	Password string `yaml:"password" json:"password,omitempty"`
	URL      string `yaml:"url" json:"url,omitempty"`
}

// Match is how a line or a command's output becomes the value.
type Match struct {
	Regex string `yaml:"regex" json:"regex" doc:"RE2 regular expression. Named groups user, password and url fill those fields; otherwise group (default 1, or the whole match when it has no groups) fills url (kind url) or password (kind credentials)."`
	Group Group  `yaml:"group" json:"group,omitempty" doc:"Group number or name that holds the value."`
	// Rewrite "public" moves a matched URL onto the service's public domain:
	// apps print the address they bind (http://0.0.0.0:8080/…), not the one people open.
	Rewrite string `yaml:"rewrite" json:"rewrite,omitempty" enum:"public," doc:"public: replace a matched URL's scheme, host and port with the service's first public domain."`
}

// Logs reads the value from a log stream.
type Logs struct {
	Stream string `yaml:"stream" json:"stream,omitempty" enum:"runtime,build," doc:"runtime (default: stdout and stderr) or build."`
	Match  `yaml:",inline"`
}

// Command reads the value from a command's output.
type Command struct {
	Title string   `yaml:"title" json:"title,omitempty" doc:"Button label, e.g. Create a superuser."`
	Run   []string `yaml:"run" json:"run" doc:"Program and arguments, as Compose's exec form: [sh, -c, '…']."`
	Match `yaml:",inline"`
}

// Group is a capture group by number or name ("" = the default).
type Group string

func (g *Group) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.ScalarNode {
		return fmt.Errorf("line %d: group is a number or a name", n.Line)
	}
	*g = Group(n.Value)
	return nil
}

func (g *Group) UnmarshalJSON(b []byte) error {
	var n json.Number
	if err := json.Unmarshal(b, &n); err == nil {
		*g = Group(n.String())
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("group is a number or a name")
	}
	*g = Group(s)
	return nil
}

func (g Group) MarshalJSON() ([]byte, error) {
	if n, err := strconv.Atoi(string(g)); err == nil {
		return json.Marshal(n)
	}
	return json.Marshal(string(g))
}

// Check normalises s (a log source's default stream) and refuses what can't work,
// naming the field under path (x-kild.superuser, config.superuserSetup).
func (s *Setup) Check(path string) error {
	switch s.Kind {
	case KindURL, KindCredentials:
	case "":
		return fmt.Errorf("%s.kind: say what it gives: url (a setup link) or credentials (a user and password)", path)
	default:
		return fmt.Errorf("%s.kind %q: use url or credentials", path, s.Kind)
	}
	if len(s.Title) > maxText || len(s.Hint) > maxText {
		return fmt.Errorf("%s: title and hint are at most %d characters", path, maxText)
	}
	if len(s.From) == 0 {
		return fmt.Errorf("%s.from: list at least one source (env, logs, command or value)", path)
	}
	if len(s.From) > MaxSources {
		return fmt.Errorf("%s.from: at most %d sources", path, MaxSources)
	}
	for i := range s.From {
		if err := s.From[i].check(fmt.Sprintf("%s.from[%d]", path, i), s.Kind); err != nil {
			return err
		}
	}
	return nil
}

var reVarName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`)

func (src *Source) check(path, kind string) error {
	n := 0
	for _, set := range []bool{src.Env != nil, src.Logs != nil, src.Command != nil, src.Value != nil} {
		if set {
			n++
		}
	}
	if n != 1 {
		return fmt.Errorf("%s: give exactly one of env, logs, command or value", path)
	}
	switch {
	case src.Env != nil:
		e := src.Env
		for field, name := range map[string]string{"user": e.User, "password": e.Password, "url": e.URL} {
			if name != "" && !reVarName.MatchString(name) {
				return fmt.Errorf("%s.env.%s %q: write a variable name like PB_SUPERUSER_EMAIL", path, field, name)
			}
		}
		if kind == KindURL && e.URL == "" {
			return fmt.Errorf("%s.env.url: a url setup needs the variable that holds the link", path)
		}
		if kind == KindCredentials && e.Password == "" {
			return fmt.Errorf("%s.env.password: a credentials setup needs the variable that holds the password", path)
		}
	case src.Logs != nil:
		switch src.Logs.Stream {
		case "":
			src.Logs.Stream = "runtime"
		case "runtime", "build":
		default:
			return fmt.Errorf("%s.logs.stream %q: use runtime or build", path, src.Logs.Stream)
		}
		if _, err := src.Logs.Compile(); err != nil {
			return fmt.Errorf("%s.logs.%w", path, err)
		}
	case src.Value != nil:
		if !src.Value.Complete(kind) {
			return fmt.Errorf("%s.value: give the %s", path, map[bool]string{true: "url", false: "password (or a url)"}[kind == KindURL])
		}
	case src.Command != nil:
		if len(src.Command.Run) == 0 || strings.TrimSpace(src.Command.Run[0]) == "" {
			return fmt.Errorf("%s.command.run: give the program and its arguments, e.g. [sh, -c, '…']", path)
		}
		if len(src.Command.Title) > maxText {
			return fmt.Errorf("%s.command.title: at most %d characters", path, maxText)
		}
		if _, err := src.Command.Compile(); err != nil {
			return fmt.Errorf("%s.command.%w", path, err)
		}
	}
	return nil
}

// Compile checks the regex and the group, with errors that start at the field name.
func (m Match) Compile() (*regexp.Regexp, error) {
	if strings.TrimSpace(m.Regex) == "" {
		return nil, fmt.Errorf("regex: give a regular expression that matches the line (RE2 syntax)")
	}
	if len(m.Regex) > maxRegex {
		return nil, fmt.Errorf("regex: at most %d characters", maxRegex)
	}
	re, err := regexp.Compile(m.Regex)
	if err != nil {
		return nil, fmt.Errorf("regex %q: %v (RE2 syntax: no backreferences or lookaround; test it at regex101.com with the Golang flavour)", m.Regex, err)
	}
	if g := string(m.Group); g != "" {
		if i, err := strconv.Atoi(g); err == nil {
			if i < 0 || i > re.NumSubexp() {
				return nil, fmt.Errorf("group %d: the regex has %d group(s); use 0 (the whole match) to %d", i, re.NumSubexp(), re.NumSubexp())
			}
		} else if re.SubexpIndex(g) < 0 {
			return nil, fmt.Errorf("group %q: the regex has no group named %s; name it with (?P<%s>…)", g, g, g)
		}
	}
	switch m.Rewrite {
	case "", "public":
	default:
		return nil, fmt.Errorf("rewrite %q: use public, or leave it out", m.Rewrite)
	}
	return re, nil
}

// Fields is what a source found (and a value source's fixed text).
type Fields struct {
	URL      string `yaml:"url" json:"url,omitempty" doc:"A link; one that starts with / is on the service's public domain."`
	User     string `yaml:"user" json:"user,omitempty"`
	Password string `yaml:"password" json:"password,omitempty"`
}

// Has lists the fields that are set, in display order.
func (f Fields) Has() []string {
	var out []string
	for _, x := range []struct{ name, v string }{{"url", f.URL}, {"user", f.User}, {"password", f.Password}} {
		if x.v != "" {
			out = append(out, x.name)
		}
	}
	return out
}

// Complete reports whether f is enough for kind: a link, or a password.
func (f Fields) Complete(kind string) bool {
	if kind == KindURL {
		return f.URL != ""
	}
	return f.Password != "" || f.URL != ""
}

// Find applies m (compiled as re) to text: the first match, or false.
func (m Match) Find(re *regexp.Regexp, kind, text string) (Fields, bool) {
	sub := re.FindStringSubmatch(text)
	if sub == nil {
		return Fields{}, false
	}
	var f Fields
	named := false
	for i, name := range re.SubexpNames() {
		switch name {
		case "url":
			named, f.URL = true, strings.TrimSpace(sub[i])
		case "user":
			named, f.User = true, strings.TrimSpace(sub[i])
		case "password":
			named, f.Password = true, strings.TrimSpace(sub[i])
		}
	}
	if !named || m.Group != "" {
		v := sub[0]
		switch g := string(m.Group); {
		case g != "":
			if i, err := strconv.Atoi(g); err == nil {
				v = sub[i]
			} else {
				v = sub[re.SubexpIndex(g)]
			}
		case re.NumSubexp() > 0:
			v = sub[1]
		}
		if v = strings.TrimSpace(v); kind == KindURL {
			f.URL = v
		} else {
			f.Password = v
		}
	}
	return f, f != Fields{}
}

// Rewrite moves raw onto base (scheme://host[:port]), keeping its path, query
// and fragment; a path (/ghost/#/setup) is joined to base. Anything else is
// returned unchanged.
func Rewrite(raw, base string) string {
	if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") {
		return strings.TrimSuffix(base, "/") + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	b, err := url.Parse(base)
	if err != nil || b.Host == "" {
		return raw
	}
	u.Scheme, u.Host, u.User = b.Scheme, b.Host, nil
	return u.String()
}

// Port is raw's port ("" when it has none or isn't a URL).
func Port(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Port()
}

// Label describes a source in words, for the card and the audit log.
func (s Source) Label() string {
	switch {
	case s.Env != nil:
		var names []string
		for _, n := range []string{s.Env.URL, s.Env.User, s.Env.Password} {
			if n != "" {
				names = append(names, n)
			}
		}
		return "Variables " + strings.Join(names, ", ")
	case s.Logs != nil:
		if s.Logs.Stream == "build" {
			return "Build logs"
		}
		return "Runtime logs"
	case s.Command != nil:
		if s.Command.Title != "" {
			return s.Command.Title
		}
		return "Command: " + strings.Join(s.Command.Run, " ")
	case s.Value != nil:
		return "The app's documented default"
	}
	return ""
}
