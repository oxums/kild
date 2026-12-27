package spin

// What an application becomes: one function per component, with its routes,
// schedule, hosts and variables, and a list of what has no counterpart.

import (
	"cmp"
	"fmt"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/lu2000luk/kild/core/functions"
	"github.com/lu2000luk/kild/core/router"
)

// NoHost is the one entry of permissions.net of a component that may call
// nobody. An empty list means the runner's default (every host), so "nobody"
// is a name that never exists (RFC 6761, section 6.4).
const NoHost = "nothing.invalid"

// RulePrefix marks the router rules an import wrote.
const RulePrefix = "spin-"

// Database is an engine Kild has a template for, and how its variables are called.
type Database struct{ Engine, Title, URL, Host string }

var databases = []Database{
	{"postgres", "Postgres", "DATABASE_URL", "PGHOST"},
	{"mysql", "MySQL", "DATABASE_URL", "MYSQLHOST"},
	{"redis", "Redis", "REDIS_URL", "REDISHOST"},
}

// DatabaseOf is an engine by its name.
func DatabaseOf(engine string) *Database {
	for i := range databases {
		if databases[i].Engine == engine {
			return &databases[i]
		}
	}
	return nil
}

// Bind is a variable that holds a database's address: Key is what it takes from it.
type Bind struct{ Engine, Key string }

// Options are what the environment and the caller decide.
type Options struct {
	Out    map[string]bool                            // component ids that are not made
	Binds  map[string]Bind                            // app variables that take a database's address (Binds, less what the caller turned off)
	Value  func(variable string) (string, bool)       // an app variable's value, as far as it is known and no secret
	Shared func(variable string) string               // the environment variable an app variable becomes
	Store  func(label string) string                  // a store's name; "" when stores are off
	DB     func(engine string) string                 // a database's name
	Rules  func(front string, rs []router.Rule) error // why the router cannot take the front function's rules
}

// Plan is the result.
type Plan struct {
	Functions []Function
	Stores    []string // labels
	Databases []string // engines
	Shared    []Variable
	Unused    []Variable
	Lost      []Lost
}

// Function is what a component becomes.
type Function struct {
	ID        string
	Public    bool
	Domain    bool          // has a web address of its own
	Routes    []string      // public ones
	Rules     []router.Rule // the front function's: Then.Service is a component id
	Schedules []functions.Schedule
	Net       []string
	Vars      map[string]string
	Labels    []string // stores
	Notes     []string
}

// Lost is something without a counterpart. Component is whose it is, "" for the application's.
type Lost struct {
	Component   string
	Item        string
	Reason, Fix string
	Line        int
}

// route is a public route of a component.
type route struct {
	path, component string
	order           int
}

const cantReference = "the text has ${{ in it, which Kild would read as a reference to another variable"

// Binds finds the variables that hold a database's address: used as the host of an entry of allowed_outbound_hosts
// for that database, or named after it. One with a default that is a real address is left alone.
func (a *App) Binds() map[string]Bind {
	out := map[string]Bind{}
	free := map[string]bool{}
	for _, v := range a.Variables {
		free[v.Name] = v.Default == "" || strings.Contains(v.Default, "localhost") || strings.Contains(v.Default, "127.0.0.1")
	}
	for _, c := range a.Components {
		engines := map[string]bool{}
		for _, h := range c.Outbound {
			scheme, rest, _ := strings.Cut(h, "://")
			d := DatabaseOf(scheme)
			if d == nil {
				continue
			}
			engines[scheme] = true
			host, _, _ := strings.Cut(rest, ":")
			if m := templateRE.FindStringSubmatch(host); m != nil && m[0] == host && free[m[1]] {
				out[m[1]] = Bind{scheme, d.Host}
			}
		}
		for _, t := range c.Vars {
			names, _ := templateNames(t)
			for _, n := range names {
				if _, done := out[n]; done || !free[n] {
					continue
				}
				if e := engineOf(n, engines); e != "" {
					out[n] = Bind{e, DatabaseOf(e).URL}
				}
			}
		}
	}
	return out
}

var addressRE = regexp.MustCompile(`_(url|uri|dsn|address|addr|connection|connection_string|conn_str|connstr)$`)

// engineOf is the database whose address a variable called name holds, "" when its name does not say so.
func engineOf(name string, uses map[string]bool) string {
	if !addressRE.MatchString(name) {
		return ""
	}
	words := strings.Split(name, "_")
	for _, k := range []struct{ word, engine string }{{"postgres", "postgres"}, {"postgresql", "postgres"}, {"pg", "postgres"}, {"mysql", "mysql"}, {"mariadb", "mysql"}, {"redis", "redis"}, {"valkey", "redis"}} {
		if slices.Contains(words, k.word) {
			return k.engine
		}
	}
	if slices.Contains(words, "db") || slices.Contains(words, "database") {
		if uses["postgres"] != uses["mysql"] {
			if uses["postgres"] {
				return "postgres"
			}
			return "mysql"
		}
	}
	return ""
}

// Unstartable says why nothing in Kild can start a component; "" when something can.
func (a *App) Unstartable(id string) (reason, fix string) {
	var types []string
	for _, t := range a.Triggers {
		switch {
		case t.Component != id:
		case t.Type == "cron", t.Type == "http" && !t.Wagi:
			return "", ""
		case t.Wagi:
			types = append(types, "wagi")
		default:
			types = append(types, Clean(t.Type))
		}
	}
	switch {
	case len(types) == 0:
		return "nothing in the file starts it", "add a [[trigger.http]] for it, or link it into the component that uses it (`wac plug`)"
	case slices.Contains(types, "wagi"):
		return "it is a wagi program (it reads a request like a CGI script), and Kild runs components that answer HTTP", "rebuild it with an HTTP handler; a redirect or a fixed answer needs a few lines of code"
	}
	return "only its " + strings.Join(types, " and ") + " trigger starts it, and Kild does not have one", triggerFix(types[0])
}

func triggerFix(typ string) string {
	switch typ {
	case "redis", "mqtt", "sqs":
		return "send the messages to a Kild queue and export kild:function/queue, or have a small service read " + typ + " and call the function over HTTP"
	case "command":
		return "run it as a job: a service with a cron schedule, or a function that answers HTTP"
	}
	return "start it over HTTP, on a schedule or from a Kild queue"
}

// Map says what the application becomes.
func (a *App) Map(o Options) *Plan {
	p := &Plan{}
	made := map[string]*Function{}
	for _, c := range a.Components {
		if !o.Out[c.ID] {
			p.Functions = append(p.Functions, Function{ID: c.ID, Vars: map[string]string{}})
		}
	}
	for i := range p.Functions {
		made[p.Functions[i].ID] = &p.Functions[i]
	}
	a.triggers(p, made)
	a.routes(p, made, o)
	used, dbs := map[string]bool{}, map[string]bool{}
	for _, c := range a.Components {
		if f := made[c.ID]; f != nil {
			a.component(p, f, &c, o, used, dbs)
		}
	}
	for _, v := range a.Variables {
		_, bound := o.Binds[v.Name]
		switch {
		case !used[v.Name]:
			p.Unused = append(p.Unused, v)
		case !bound:
			p.Shared = append(p.Shared, v)
		}
	}
	p.Databases = slices.Sorted(maps.Keys(dbs))
	slices.Sort(p.Stores)
	p.Stores = slices.Compact(p.Stores)
	return p
}

// triggers is everything that starts a component but its routes.
func (a *App) triggers(p *Plan, made map[string]*Function) {
	for _, t := range a.Triggers {
		f := made[t.Component]
		lost := func(item, reason, fix string) {
			p.Lost = append(p.Lost, Lost{t.Component, item, reason, fix, t.Line})
		}
		switch {
		case t.Static != nil:
			what := fmt.Sprintf("status %d", t.Static.Status)
			if t.Static.Body {
				what += " and its body"
			}
			where := t.Route
			if t.Private {
				where = "a private route"
			}
			lost("Fixed answer at "+where, "no component is behind it, and an import makes functions", "answer it in a component, with "+what+". Or add a respond rule for the path to config.routerRules of the function that has the web address, over the API: the dashboard shows router rules of services only")
		case f == nil: // the component has a line of its own
		case t.Type == "cron":
			s, err := schedule(t.Cron)
			if err != "" {
				lost("Schedule "+Clean(t.Cron), err, "add a schedule in the function's Triggers & limits")
				break
			}
			f.Schedules = append(f.Schedules, functions.Schedule{Cron: s, Timezone: "UTC"})
			if len(f.Schedules) == 1 {
				f.Notes = append(f.Notes, "Kild does not call Spin's handle-cron-event: on its schedule the component has to answer HTTP, or export kild:function/schedule.")
			}
		case t.Type != "http":
			lost(Clean(t.Type)+" trigger", "Kild does not have this trigger; its other triggers were imported", triggerFix(t.Type))
		case t.Wagi:
			lost("wagi route "+t.Route, "Kild runs components that answer HTTP, not programs that read a request like a CGI script", "rebuild it with an HTTP handler")
		case t.Middle:
			lost("Middleware of "+cmp.Or(t.Route, "the private route"), "Spin links it in when the application starts", "link it into the component before you publish it (`wac plug`), or use Access and router rules")
		}
	}
}

// schedule is a six-field Spin expression in five fields; err says why there is none.
func schedule(expr string) (five, err string) {
	f := strings.Fields(expr)
	if len(f) != 6 {
		return "", "Spin's schedules have six fields (second minute hour day month weekday), and this one does not"
	}
	if f[0] != "0" && f[0] != "00" {
		return "", "it uses the seconds field, and Kild's schedules start at the full minute"
	}
	if f[5] == "7" { // Sunday, which the parser knows as 0
		f[5] = "0"
	}
	if f[3] != "*" && f[3] != "?" && f[5] != "*" && f[5] != "?" {
		return "", "it names a day of the month and a weekday: Spin runs on days that are both, and Kild's schedules, like cron's, on days that are either"
	}
	five = strings.Join(f[1:], " ")
	if _, perr := functions.ParseCron(five); perr != nil {
		return "", "Kild's schedules do not have what it uses (L, W and # for example)"
	}
	return five, ""
}

// ---- routes ----

// routes gives one function the web address and lets its router send the others' paths to them. Spin picks exact parts
// before :parameters before ..., part by part; the last matching route rule of a router wins, so the rules go from the
// least to the most specific one, and what the front function has more specific is excepted from them.
func (a *App) routes(p *Plan, made map[string]*Function, o Options) {
	last := map[string]int{}
	var all []route
	for i, t := range a.Triggers {
		if t.Type != "http" || t.Wagi || t.Private {
			continue
		}
		key := patternKey(t.Route)
		if n, twice := last[key]; twice {
			if f := cmp.Or(made[t.Component], made[all[n].component]); f != nil {
				f.Notes = append(f.Notes, fmt.Sprintf("%s is in the file twice: the last one counts, as in Spin.", t.Route))
			}
			all[n] = route{t.Route, t.Component, i}
			continue
		}
		last[key] = len(all)
		all = append(all, route{t.Route, t.Component, i})
	}
	var open []route
	for _, r := range all {
		if f := made[r.component]; f != nil {
			f.Public = true
			f.Routes = append(f.Routes, r.path)
			open = append(open, r)
		}
	}
	if len(open) == 0 {
		return
	}
	front := open[0].component
	if i := slices.IndexFunc(open, func(r route) bool { return r.path == "/..." }); i >= 0 {
		front = open[i].component
	}
	made[front].Domain = true
	slices.SortStableFunc(open, func(x, y route) int { return moreSpecific(x.path, y.path) })
	for i, r := range open {
		if r.component == front {
			continue
		}
		when := router.Cond{Field: "path", Op: "regex", Value: pattern(r.path)}
		except := []router.Cond{when}
		for _, f := range open[i+1:] {
			if f.component == front && overlap(f.path, r.path) {
				except = append(except, router.Cond{Field: "path", Op: "regex", Value: pattern(f.path), Not: true})
			}
		}
		if len(except) > 1 {
			when = router.Cond{All: except}
		}
		name := []rune(r.path + " to " + r.component)
		made[front].Rules = append(made[front].Rules, router.Rule{ID: RulePrefix + strconv.Itoa(len(made[front].Rules)+1), Name: string(name[:min(len(name), 80)]), When: &when,
			Then: router.Action{Type: "route", Service: r.component}})
	}
	if rs := made[front].Rules; len(rs) > 0 {
		if err := o.Rules(front, rs); err != nil {
			made[front].Rules = nil
			for i := range p.Functions {
				if f := &p.Functions[i]; f.Public {
					f.Domain = true
					f.Notes = append(f.Notes, "It has a web address of its own: the router cannot send the application's paths to several functions ("+err.Error()+").")
				}
			}
			return
		}
	}
	if !slices.ContainsFunc(open, func(r route) bool { return r.path == "/..." }) {
		made[front].Notes = append(made[front].Notes, "Paths that no route names reach it too; Spin answers them with 404.")
	}
}

func parts(r string) []string { return strings.Split(strings.Trim(r, "/"), "/") }

// patternKey is the same for routes that match the same paths.
func patternKey(r string) string {
	ps := parts(r)
	for i, p := range ps {
		if strings.HasPrefix(p, ":") {
			ps[i] = ":"
		}
	}
	return strings.Join(ps, "/")
}

func rank(ps []string, i int) int {
	switch {
	case i >= len(ps):
		return 3 // it ends here: an exact match
	case ps[i] == "...":
		return 0
	case strings.HasPrefix(ps[i], ":"):
		return 1
	}
	return 2
}

// moreSpecific orders two routes: over 0 when x is chosen before y for a path that both match.
func moreSpecific(x, y string) int {
	a, b := parts(x), parts(y)
	for i := 0; i <= max(len(a), len(b)); i++ {
		if c := cmp.Compare(rank(a, i), rank(b, i)); c != 0 {
			return c
		}
	}
	return 0
}

// overlap reports whether a path can match both.
func overlap(x, y string) bool {
	a, b := parts(x), parts(y)
	for i := 0; ; i++ {
		ra, rb := rank(a, i), rank(b, i)
		switch {
		case ra == 0 || rb == 0:
			return true
		case ra == 3 || rb == 3:
			return ra == rb
		case ra == 2 && rb == 2 && a[i] != b[i]:
			return false
		}
	}
}

// pattern is a route as a regular expression over the path.
func pattern(r string) string {
	var b strings.Builder
	b.WriteString("^")
	for _, p := range parts(r) {
		switch {
		case p == "...":
			return b.String() + "(/.*)?$"
		case strings.HasPrefix(p, ":"):
			b.WriteString("/[^/]+")
		case p != "":
			b.WriteString("/" + regexp.QuoteMeta(p))
		}
	}
	return b.String() + "/?$"
}

// ---- one component ----

func (a *App) component(p *Plan, f *Function, c *Component, o Options, used, dbs map[string]bool) {
	lost := func(item, reason, fix string) { p.Lost = append(p.Lost, Lost{c.ID, item, reason, fix, c.Line}) }
	for _, k := range slices.Sorted(maps.Keys(c.Env)) {
		switch {
		case checkName(k) != "":
			lost("Variable "+Clean(k), checkName(k), "give it another name in the code and in the function's Variables")
		case strings.Contains(c.Env[k], "${{"):
			lost("Variable "+k, cantReference, "add it in the function's Variables")
		default:
			f.Vars[k] = c.Env[k]
		}
	}
	bound := map[string]bool{}
	for _, k := range slices.Sorted(maps.Keys(c.Vars)) {
		name := "SPIN_VARIABLE_" + strings.ToUpper(k)
		if strings.Contains(templateRE.ReplaceAllString(c.Vars[k], ""), "${{") { // templates are gone: this one is text
			lost("Variable "+name, cantReference, "add it in the function's Variables")
			continue
		}
		f.Vars[name] = render(c.Vars[k], func(n string) string {
			used[n] = true
			if b, ok := o.Binds[n]; ok {
				dbs[b.Engine], bound[b.Engine] = true, true
				return "${{ " + o.DB(b.Engine) + "." + b.Key + " }}"
			}
			return "${{ shared." + o.Shared(n) + " }}"
		})
	}
	for _, l := range c.KV {
		name := "SPIN_KV_" + strings.ReplaceAll(strings.ToUpper(l), "-", "_")
		if f.Vars[name] != "" {
			lost("Key-value store "+l, "its label and another one's become the same variable, "+name, "rename one of the two labels")
			continue
		}
		store := o.Store(l)
		if store == "" {
			lost("Key-value store "+l, "key-value stores are turned off on this server", "have an admin turn them on (kild config set flags.kv true) and import again")
			continue
		}
		f.Vars[name] = "${{ " + store + ".KV_URL }}"
		f.Labels = append(f.Labels, l)
		p.Stores = append(p.Stores, l)
	}
	if len(c.SQLite) > 0 {
		lost("SQLite database "+strings.Join(c.SQLite, ", "), "functions have no SQLite", "add a Postgres database and use it over HTTP or from a service, or keep small data in a key-value store")
	}
	if len(c.AI) > 0 {
		lost("AI model "+Clean(strings.Join(c.AI, ", ")), "Kild runs no models for functions", "call a model provider over HTTP, with its key in a sealed variable")
	}
	if c.Files {
		lost("Files", "functions have no file system", "put them in a bucket, or serve them as a static site")
	}
	if c.Dependencies {
		lost("Dependencies", "Spin links them in when the application starts", "link them into the component before you publish it (`wac plug`)")
	}
	a.outbound(f, c, o, bound, lost)
}

// checkName says why Kild cannot have a variable of this name.
func checkName(k string) string {
	if !envRE.MatchString(k) {
		return "Kild's variable names have letters, digits and _ only"
	}
	if k == "KILD" || strings.HasPrefix(k, "KILD_") {
		return "names that start with KILD_ are Kild's own"
	}
	return ""
}

var envRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,254}$`)

// maxPorts is how long a range of ports may be to be written out.
const maxPorts = 16

// outbound turns allowed_outbound_hosts into permissions.net.
func (a *App) outbound(f *Function, c *Component, o Options, bound map[string]bool, lost func(item, reason, fix string)) {
	add := func(h string) {
		if !slices.Contains(f.Net, h) {
			f.Net = append(f.Net, h)
		}
	}
	const addHost = "add the host to Permissions in the function's Triggers & limits"
	for _, raw := range c.Outbound {
		missing, dynamic := "", false
		h := render(raw, func(n string) string {
			dynamic = true
			v, ok := o.Value(n)
			if !ok || v == "" || strings.Contains(v, "${{") {
				missing = n
			}
			return v
		})
		scheme, rest, ok := strings.Cut(h, "://")
		rawScheme, _, _ := strings.Cut(raw, "://")
		item := "Outbound host " + Clean(raw)
		if d := DatabaseOf(rawScheme); d != nil {
			if !bound[d.Engine] {
				lost(item, "nothing in the file says which variable holds the address of this "+d.Title+" database", fmt.Sprintf("add %s from the canvas and set the variable to ${{ %s.%s }}", d.Title, d.Title, d.URL))
			}
			continue
		}
		if missing != "" {
			lost(item, "it depends on the variable "+Clean(missing)+", which has no value yet", "fill the variable in when you import, or "+addHost)
			continue
		}
		if !ok {
			lost(item, "it is not scheme://host:port", addHost)
			continue
		}
		if !slices.Contains([]string{"http", "https", "*"}, scheme) {
			lost(item, "functions make HTTP requests only", "reach it through a service that speaks HTTP")
			continue
		}
		rest = strings.TrimSuffix(rest, "/")
		host, port := rest, map[string]string{"http": "80", "https": "443"}[scheme]
		if i := strings.LastIndexByte(rest, ':'); i > strings.LastIndexByte(rest, ']') {
			host, port = rest[:i], rest[i+1:]
		}
		host = strings.ToLower(host)
		switch {
		case host == "self" || host == "self.alt" || strings.HasSuffix(host, ".spin.internal"):
			lost(item, "Spin's own way to call a component of the same application", "call the other function at its address (${{ <its name>.KILD_PUBLIC_DOMAIN }})")
			continue
		case !validHost(host):
			lost(item, "it is not a host name, an address or a range", addHost)
			continue
		}
		if dynamic {
			f.Notes = append(f.Notes, fmt.Sprintf("%s is allowed with the value its variable has now: change it in Permissions when the variable changes.", Clean(raw)))
		}
		from, to, isRange := strings.Cut(port, "..")
		lo, err1 := strconv.Atoi(from)
		hi, err2 := strconv.Atoi(to)
		switch {
		case port == "*" || port == "":
			add(host)
		case !isRange && err1 == nil && lo > 0 && lo < 65536:
			add(host + ":" + strconv.Itoa(lo))
		case isRange && err1 == nil && err2 == nil && lo > 0 && hi <= 65536 && hi > lo && hi-lo <= maxPorts:
			for n := lo; n < hi; n++ { // the end is not part of it
				add(host + ":" + strconv.Itoa(n))
			}
		default:
			lost(item, "Kild takes single ports, not a long range", "add host:port to Permissions for each port the component uses, or the host alone for all of them")
		}
	}
	if slices.Contains(f.Net, "*") {
		f.Net = []string{"*"}
	}
	if len(f.Net) == 0 {
		f.Net = []string{NoHost}
		f.Notes = append(f.Notes, "It may call no other server, as in the file. Kild writes that as the host "+NoHost+", because an empty list means the runner's default.")
	}
}

var hostRE = regexp.MustCompile(`^(\*\.)?[a-z0-9_]([a-z0-9_.-]{0,250}[a-z0-9])?$`)

func validHost(h string) bool {
	if h == "*" || hostRE.MatchString(h) {
		return true
	}
	h = strings.Trim(h, "[]")
	_, err := netip.ParsePrefix(h)
	_, err2 := netip.ParseAddr(h)
	return err == nil || err2 == nil
}
