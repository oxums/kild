// Package reglogin keeps the logins for container registries (D372) and
// answers one question for everything in Kild that talks to one: which login
// is for this image, in this project?
//
// A login belongs to the instance, a workspace or a project. The nearest one
// that fits the image wins: the project's, then its workspace's, then the
// instance's, and among those of one place the one with the longest path. A
// login that is refused is not followed by another: which account pulled an
// image must not depend on the weather. Without any, an image on GitHub's
// registry is tried with Kild's GitHub App (app.go), and then the caller goes
// on with what it had before there was this package (a container backend's
// registryAuth, registry.mirror.logins), or as nobody.
//
// Tokens are sealed with the instance's data key, bound to their record, and
// never answered by the API, logged, or put into a workload's spec. Each pull
// gets its own copy, so a login may change while one runs.
//
// Where this follows others: Dokploy's Settings, Registries (host, user,
// password, and a test before it is saved), Portainer's presets by provider,
// Render's credentials of a workspace that many services use, Docker's
// config.json with one entry a host (https://docs.docker.com/reference/cli/docker/login/)
// and Kubernetes' for a host with a path
// (https://kubernetes.io/docs/concepts/containers/images/#config-json).
package reglogin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/image"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
)

const kind = "registry.login" // the records

// EventUpdated says on config.<scope>[.<id>] that a login there was added, changed or removed.
const EventUpdated = "registry.login.updated"

const group = "registry.login"

var (
	SetCheckTimeout = config.NewDuration("registry.login.check_timeout", 15*time.Second, config.GroupOf(group), config.UnitOf("ms"), config.Range(1000, 120_000), config.IsAdvanced(),
		config.Desc("Login check timeout", "How long a registry, GitHub or AWS may take to answer when Kild checks a login or gets a new short-lived one."))
	SetMax = config.NewInt("registry.login.max", 100, config.GroupOf(group), config.Range(1, 1000), config.IsAdvanced(),
		config.Desc("Registry logins in one place", "How many logins the instance, one workspace or one project may keep."))
	SetRenewBefore = config.NewDuration("registry.login.renew_before", 15*time.Minute, config.GroupOf(group), config.UnitOf("ms"), config.Range(60_000, 4*3_600_000), config.IsAdvanced(),
		config.Desc("Renew short-lived logins early", "A login that ends (GitHub's after 8 hours, AWS's after 12) is renewed before a pull when less than this is left of it, so that a long pull does not outlive it."))
	SetRecheck = config.NewDuration("registry.login.recheck", 5*time.Minute, config.GroupOf(group), config.UnitOf("ms"), config.Range(0, 24*3_600_000), config.IsAdvanced(),
		config.Desc("Trust a connected GitHub account for", "Before a pull, Kild asks GitHub's registry whether it still takes the login of a connected account, at most this often. One that was revoked is renewed once, and otherwise shown as ended."))
	SetRetry = config.NewDuration("registry.login.retry_after", time.Minute, config.GroupOf(group), config.UnitOf("ms"), config.Range(0, 3_600_000), config.IsAdvanced(),
		config.Desc("Ask a silent GitHub or AWS again after", "When GitHub does not answer while Kild renews or checks a connected account, or AWS while Kild makes a login from an access key, pulls do not wait for it again before this time is over."))
	SetCheckParallel = config.NewInt("registry.login.check_parallel", 8, config.GroupOf(group), config.Range(1, 100), config.IsAdvanced(),
		config.Desc("Registries asked at once", "How many registries Kild asks at the same time when a whole Docker config is imported."))
)

// Kinds of logins.
const (
	KindToken  = "token"  // user and token as the registry takes them
	KindGitHub = "github" // an account connected through the device flow (github.go)
	KindAWS    = "aws"    // an access key that 12-hour logins are made of (ecr.go)
)

// Login is a login as the API shows it: never the token.
type Login struct {
	ID        string    `json:"id"`
	Scope     string    `json:"scope" enum:"instance,workspace,project"`
	ScopeID   string    `json:"scopeId,omitempty"`
	Host      string    `json:"host" doc:"The registry, like ghcr.io or registry.example.com:5000."`
	Path      string    `json:"path,omitempty" doc:"Only for images under this path, like acme/private. Empty: every image of the host."`
	Username  string    `json:"username,omitempty" doc:"Left out for people who may not change this login."`
	Hint      string    `json:"hint,omitempty" doc:"The token's prefix and last four characters (ghp_…a1b2), to tell tokens apart. Left out for people who may not change this login."`
	Kind      string    `json:"kind" enum:"token,github,aws" doc:"token: sent as it is. github: a connected GitHub account, renewed by itself. aws: an access key; Kild makes 12-hour logins from it."`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt" doc:"When the token was last set."`
	Check     *Result   `json:"check,omitempty" doc:"What the registry said the last time it was asked."`
	Ended     string    `json:"ended,omitempty" doc:"A connected account whose sign-in ended, and why: connect it again."`
}

// secret is what is sealed, in one piece: a renewed access token and its
// refresh token are written together or not at all.
type secret struct {
	Token    string    `json:"token"`
	Refresh  string    `json:"refresh,omitempty"`
	Until    time.Time `json:"until,omitzero"` // zero: the token does not end by itself
	ClientID string    `json:"clientId,omitempty"`
}

type record struct {
	Login
	Secret string `json:"secret"` // sealed
}

// ad binds a sealed secret to its record: copied into another one it does not open.
func ad(id string) string { return kind + ":" + id }

// Problem is an error a person can act on.
type Problem struct {
	Status              int
	Code, Title, Detail string
}

func (p *Problem) Error() string                          { return p.Title + ": " + p.Detail }
func (p *Problem) Problem() (int, string, string, string) { return p.Status, p.Code, p.Title, p.Detail }

func problem(status int, code, title, detail string) *Problem {
	return &Problem{status, code, title, detail}
}

// Options are what the service needs.
type Options struct {
	Store    store.Store
	Config   *config.Resolver
	Registry *registry.Registry // asks other registries; its own content does not matter here
	Log      *slog.Logger
	// App is a short-lived login of Kild's GitHub App for an owner's packages,
	// for a project that may use the App. nil: there is no App.
	App func(ctx context.Context, project, host, owner string) (l registry.Login, until time.Time, err error)
	Now func() time.Time
}

// Service keeps the logins.
type Service struct {
	Options
	http  *http.Client
	flows flows
	apps  apps
	one   singleflight.Group // one renewal of a login at a time: a refresh token works once

	mu      sync.Mutex
	made    map[string]madeLogin // by record: short-lived logins made of a key (ecr.go)
	proven  map[string]time.Time // by record: when a connected account last worked
	unsaved map[string]secret    // by record: a renewed pair the store did not take yet
	silent  map[string]silence   // by record: a renewal GitHub, or a login AWS, did not answer
}

// New is the service.
func New(o Options) *Service {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return &Service{Options: o, made: map[string]madeLogin{}, proven: map[string]time.Time{}, unsaved: map[string]secret{}, silent: map[string]silence{},
		http: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (s *Service) timeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, SetCheckTimeout.Get(s.Config, config.Instance))
}

// ---- names ----

var (
	hostLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9_-]{0,61}[a-z0-9])?$`)
	ipv6Host  = regexp.MustCompile(`^\[[0-9a-f:.]+\]$`)
	pathRe    = regexp.MustCompile(`^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*(/[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*)*$`)
)

// Host reads a registry as a person types it: a host, an image name, a URL or
// a key of a config.json. path is what comes after the host.
func Host(in string) (host, path string, err error) {
	v := strings.TrimSpace(in)
	bad := func(why string) error {
		return problem(422, "invalid_host", "Not a registry", fmt.Sprintf("%q %s. Give the host as it stands in front of an image's name, like ghcr.io or registry.example.com:5000.", in, why))
	}
	if _, rest, ok := strings.Cut(v, "://"); ok {
		v = rest
	}
	v, _, _ = strings.Cut(v, "?")
	v, path, _ = strings.Cut(v, "/")
	path = strings.Trim(path, "/")
	if strings.EqualFold(v, "hub.docker.com") { // the address of an image's page
		if p, ok := strings.CutPrefix(path, "_/"); ok {
			path = "library/" + p
		}
		path = strings.TrimPrefix(path, "r/")
	}
	if path == "v1" || path == "v2" { // what docker login writes
		path = ""
	}
	if strings.Contains(v, "@") {
		return "", "", bad("has a user name in it, which goes into its own field")
	}
	v = image.LoginHost(v)
	name, port := v, ""
	if i := strings.LastIndexByte(v, ':'); i >= 0 && !ipv6Host.MatchString(v) {
		name, port = strings.TrimSuffix(v[:i], "."), v[i+1:]
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return "", "", bad("has a port that is not a number from 1 to 65535")
		}
	}
	if name == "" {
		return "", "", bad("is empty")
	}
	if len(name) > 253 {
		return "", "", bad("is too long")
	}
	if !ipv6Host.MatchString(name) {
		for _, l := range strings.Split(name, ".") {
			if strings.ContainsFunc(l, func(r rune) bool { return r > 127 }) {
				return "", "", bad("has letters that only look like a host's (it is not plain ASCII). If it is meant so, use its punycode form (xn--…)")
			}
			if !hostLabel.MatchString(l) {
				return "", "", bad("is not a host name")
			}
		}
	}
	if port != "" {
		name += ":" + port
	}
	if !strings.ContainsAny(name, ".:") && name != "localhost" { // Docker reads "acme/app" as an image on Docker Hub
		return "", "", bad("has neither a dot nor a port, so an image could not name it")
	}
	return name, path, nil
}

// Path reads the path a login is limited to.
func Path(host, in string) (string, error) {
	p := strings.Trim(strings.TrimSpace(in), "/")
	if p == "" {
		return "", nil
	}
	if i := strings.LastIndexByte(p, ':'); i >= 0 {
		p = p[:i]
	}
	if len(p) > 255 || !pathRe.MatchString(p) {
		return "", problem(422, "invalid_path", "Not a path of images", fmt.Sprintf("%q cannot stand in an image's name. Give the part after %s/, in lower case, like acme or acme/private.", in, host))
	}
	return p, nil
}

// Split takes an image's reference apart as logins see it; host is spelled as LoginHost does.
func Split(ref string) (host, repo, tag string) {
	ref = strings.TrimSpace(ref)
	host, repo, tag = registry.SplitImageRef(ref)
	if _, dg, ok := strings.Cut(ref, "@"); ok {
		tag = dg
	}
	host = image.LoginHost(host)
	if host == "docker.io" && !strings.Contains(repo, "/") { // registry.hub.docker.com/nginx
		repo = "library/" + repo
	}
	return host, repo, tag
}

func under(repo, path string) bool {
	return path == "" || repo == path || strings.HasPrefix(repo, path+"/")
}

// tokenPrefixes tell what a token is, and nothing of it: GitHub's, GitLab's, Hugging Face's and Docker Hub's.
var tokenPrefixes = []string{"github_pat_", "ghp_", "gho_", "ghu_", "ghs_", "glpat-", "gldt-", "hf_", "dckr_pat_", "dckr_oat_"}

// hint is a token's known prefix and its last four characters; nothing of a short one.
func hint(t string) string {
	if strings.HasPrefix(t, "{") {
		return "a key file"
	}
	if len(t) < 16 {
		return "…"
	}
	prefix := ""
	if i := slices.IndexFunc(tokenPrefixes, func(p string) bool { return strings.HasPrefix(t, p) }); i >= 0 {
		prefix = tokenPrefixes[i]
	}
	return prefix + "…" + t[len(t)-4:]
}

// ---- where a login counts ----

// Place is a scope with its id: where a login belongs.
type Place struct{ Scope, ID string }

// Instance is the place everything is in.
var Instance = Place{Scope: string(config.ScopeInstance)}

// Places are where a project's logins are looked for, nearest first; "" for
// what belongs to no project.
func (s *Service) Places(ctx context.Context, project string) ([]Place, error) {
	if project == "" {
		return []Place{Instance}, nil
	}
	p, err := s.Store.GetProject(ctx, project)
	if errors.Is(err, store.ErrNotFound) { // removed while something of it still runs
		return []Place{Instance}, nil
	}
	if err != nil {
		return nil, err
	}
	return []Place{{"project", p.ID}, {"workspace", p.WorkspaceID}, Instance}, nil
}

func (s *Service) records(ctx context.Context, ops store.Ops) ([]record, error) {
	var out []record
	page := store.Page{Limit: 500}
	for {
		l, err := ops.ListRecords(ctx, store.RecordFilter{Kind: kind}, page)
		if err != nil {
			return nil, err
		}
		for _, r := range l.Items {
			var rec record
			if err := json.Unmarshal(r.Data, &rec); err != nil {
				s.Log.Warn("a registry login cannot be read", "id", r.ID, "err", err)
				continue
			}
			rec.CreatedAt = r.CreatedAt
			out = append(out, rec)
		}
		if l.Next == "" {
			return out, nil
		}
		page.After = l.Next
	}
}

// pick is the login for an image among all there are; nil: none.
func pick(recs []record, places []Place, host, repo string) *record {
	for _, p := range places {
		var best *record
		for i := range recs {
			r := &recs[i]
			if r.Scope == p.Scope && r.ScopeID == p.ID && r.Host == host && under(repo, r.Path) && (best == nil || len(r.Path) > len(best.Path)) {
				best = r
			}
		}
		if best != nil {
			return best
		}
	}
	return nil
}

// Picker answers which login images get, for many images with one look at the store.
type Picker struct{ recs []record }

// Picker reads the logins there are now.
func (s *Service) Picker(ctx context.Context) (*Picker, error) {
	recs, err := s.records(ctx, s.Store)
	return &Picker{recs}, err
}

// Login is the one ref gets in a project of these places, nil for none.
func (p *Picker) Login(places []Place, ref string) *Login {
	host, repo, _ := Split(ref)
	if r := pick(p.recs, places, host, repo); r != nil {
		return &r.Login
	}
	return nil
}

// At are the logins that count in these places, nearest first.
func (p *Picker) At(places []Place) []Login {
	out := []Login{}
	for _, pl := range places {
		n := len(out)
		for _, r := range p.recs {
			if r.Scope == pl.Scope && r.ScopeID == pl.ID {
				out = append(out, r.Login)
			}
		}
		sort.Slice(out[n:], func(i, j int) bool { return out[n+i].Host+"/"+out[n+i].Path < out[n+j].Host+"/"+out[n+j].Path })
	}
	return out
}

// ---- the lookup ----

// Auth is a login ready to be sent to Host, and to no other.
type Auth struct {
	registry.Login
	Host string
	From *Login // the login it comes from; nil: Kild's GitHub App
}

// For is the login for an image in a project ("" for none): the one lookup
// everything uses. nil without an error: there is none. An error says why the
// one there is cannot be used right now.
func (s *Service) For(ctx context.Context, project, ref string) (*Auth, error) {
	host, repo, tag := Split(ref)
	if own := registry.RefHost(s.Config); host == own || image.LoginHost(own) == host {
		return nil, nil // Kild's own registry
	}
	places, err := s.Places(ctx, project)
	if err != nil {
		return nil, err
	}
	recs, err := s.records(ctx, s.Store)
	if err != nil {
		return nil, err
	}
	rec := pick(recs, places, host, repo)
	if rec == nil {
		if l := s.appLogin(ctx, project, host, repo, tag); l.Password != "" {
			return &Auth{Login: l, Host: host}, nil
		}
		return nil, nil
	}
	l, err := s.open(ctx, rec)
	if err != nil {
		return nil, err
	}
	return &Auth{Login: l, Host: host, From: &rec.Login}, nil
}

// ForBuild are the logins a build gets for its base images, one a host: a
// Docker config has no room for paths, so a login for the whole host goes
// before one for a path. notes say which could not be used.
//
// shortcut: Kild's GitHub App is not among them, because a build does not say
// which images it reads and an untried login would break public ones; add it
// when GitHub's registry takes App tokens.
func (s *Service) ForBuild(ctx context.Context, project string) (out []Auth, notes []string, err error) {
	places, err := s.Places(ctx, project)
	if err != nil {
		return nil, nil, err
	}
	recs, err := s.records(ctx, s.Store)
	if err != nil {
		return nil, nil, err
	}
	best := map[string]*record{}
	for i := range recs {
		r := &recs[i]
		at := slices.Index(places, Place{r.Scope, r.ScopeID})
		if at < 0 {
			continue
		}
		b := best[r.Host]
		if b == nil {
			best[r.Host] = r
			continue
		}
		was := slices.Index(places, Place{b.Scope, b.ScopeID})
		if at < was || at == was && len(r.Path) < len(b.Path) {
			best[r.Host] = r
		}
	}
	for host, r := range best {
		l, err := s.open(ctx, r)
		if err != nil {
			notes = append(notes, fmt.Sprintf("the login for %s cannot be used: %s", host, explain(err)))
			continue
		}
		out = append(out, Auth{Login: l, Host: host, From: &r.Login})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Host < out[j].Host })
	sort.Strings(notes)
	return out, notes, nil
}

// explain is an error's sentence without its title.
func explain(err error) string {
	var p *Problem
	if errors.As(err, &p) {
		return p.Detail
	}
	return err.Error()
}

// open makes what a registry takes out of a record.
func (s *Service) open(ctx context.Context, r *record) (registry.Login, error) {
	sec, err := s.unseal(ctx, r)
	if err != nil {
		return registry.Login{}, err
	}
	return s.use(ctx, r, sec)
}

func (s *Service) use(ctx context.Context, r *record, sec secret) (registry.Login, error) {
	switch r.Kind {
	case KindAWS:
		return s.aws(ctx, r, sec)
	case KindGitHub:
		return s.github(ctx, r, sec)
	}
	return registry.Login{Username: r.Username, Password: sec.Token}, nil
}

func (s *Service) unseal(ctx context.Context, r *record) (secret, error) {
	var sec secret
	b, err := s.Store.Sealer().Open(ctx, s.Store, ad(r.ID), r.Secret)
	if err == nil {
		err = json.Unmarshal(b, &sec)
	}
	if err != nil {
		s.Log.Error("a registry login's token cannot be decrypted", "id", r.ID, "host", r.Host, "err", err)
		return sec, problem(500, "login_unreadable", "The token cannot be decrypted",
			"The token for "+r.Host+" was stored with another key, for example before a restore without its key file. Paste the token again in Settings, Registries.")
	}
	return sec, nil
}

// seal uses a project's own key for its logins, so they end with the project, also in backups.
func (s *Service) seal(ctx context.Context, l Login, sec secret) (string, error) {
	b, err := json.Marshal(sec)
	if err != nil {
		return "", err
	}
	scope := secrets.Instance
	if l.Scope == string(config.ScopeProject) {
		scope = secrets.Project(l.ScopeID)
	}
	return s.Store.Sealer().Seal(ctx, s.Store, scope, ad(l.ID), b)
}

// ---- changing them ----

// Entry is a login to add.
type Entry struct {
	Place
	Host, Path, Username, Token string
	SkipCheck                   bool   // save it although the registry was not asked, or said no
	Image                       string // an image it is for, looked up in the check
}

// Get is one login.
func (s *Service) Get(ctx context.Context, id string) (*Login, error) {
	r, err := s.get(ctx, s.Store, id)
	if err != nil {
		return nil, err
	}
	return &r.Login, nil
}

func (s *Service) get(ctx context.Context, ops store.Ops, id string) (*record, error) {
	rec, err := ops.GetRecord(ctx, kind, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, problem(404, "not_found", "No such login", "There is no registry login "+id+" any more. kild registry ls lists those there are.")
	}
	if err != nil {
		return nil, err
	}
	var r record
	if err := json.Unmarshal(rec.Data, &r); err != nil {
		return nil, err
	}
	r.CreatedAt = rec.CreatedAt
	return &r, nil
}

func clean(what, v string) (string, error) {
	v = strings.TrimSpace(v)
	if strings.ContainsAny(v, "\r\n\x00") && !strings.HasPrefix(v, "{") { // Google's key file has lines
		return "", problem(422, "invalid", "The "+what+" has a line break", "Paste the "+what+" again, as one line.")
	}
	return v, nil
}

// IsDockerConfig reports whether somebody pasted a whole config.json where a token goes.
func IsDockerConfig(token string) bool {
	var c map[string]json.RawMessage
	return strings.HasPrefix(strings.TrimSpace(token), "{") && json.Unmarshal([]byte(token), &c) == nil &&
		(c["auths"] != nil || c["credHelpers"] != nil || c["credsStore"] != nil)
}

const noUser = "No user name"

// prepare checks what was typed, and says of what kind the login is.
func (s *Service) prepare(in *Entry) (Login, error) {
	host, path, err := Host(in.Host)
	if err != nil {
		return Login{}, err
	}
	if in.Path != "" {
		path = in.Path
	}
	if path, err = Path(host, path); err != nil {
		return Login{}, err
	}
	if in.Username, err = clean("user name", in.Username); err != nil {
		return Login{}, err
	}
	if in.Token, err = clean("token", in.Token); err != nil {
		return Login{}, err
	}
	if own := registry.RefHost(s.Config); image.LoginHost(own) == host {
		return Login{}, problem(422, "own_registry", "This is Kild's own registry", host+" is the registry built into this Kild, which it signs in to by itself. Its user name and password are the settings registry.auth.username and registry.auth.password.")
	}
	l := Login{Scope: in.Scope, ScopeID: in.ID, Host: host, Path: path, Username: in.Username, Kind: KindToken, Hint: hint(in.Token)}
	pre := presetOf(host)
	switch {
	case in.Token == "":
		return l, problem(422, "invalid", "No token", "Paste a token for "+host+". "+pre.Need)
	case strings.HasPrefix(in.Token, "github_pat_") && githubHost(host):
		return l, problem(422, "wrong_token_kind", "GitHub's registry does not take this kind of token",
			"This is a fine-grained token, and GitHub Packages only takes classic ones. Make a classic token with read:packages: "+pre.TokenURL)
	case ecrHost.MatchString(host) && in.Username != "" && in.Username != "AWS":
		l.Kind = KindAWS
	case in.Username == "" && pre.User != "":
		in.Username, l.Username = pre.User, pre.User
	case in.Username == "":
		return l, problem(422, "invalid", noUser, host+" wants a user name with the token. "+pre.UserHint)
	}
	return l, nil
}

// Add checks a login with its registry and keeps it.
func (s *Service) Add(ctx context.Context, in Entry) (*Login, error) {
	l, err := s.prepare(&in)
	if err != nil {
		return nil, err
	}
	said, err := s.approve(ctx, l, secret{Token: in.Token}, in.Image, in.SkipCheck)
	if err != nil {
		return nil, err
	}
	return s.save(ctx, "", time.Time{}, l, secret{Token: in.Token}, said)
}

// save writes a login with what of said is about the login itself, and answers with all of it.
func (s *Service) save(ctx context.Context, id string, seen time.Time, l Login, sec secret, said *Result) (*Login, error) {
	l.Check = nil
	if said != nil {
		k := kept(*said, l.Host)
		l.Check = &k
	}
	out, err := s.put(ctx, id, seen, l, sec)
	if err == nil {
		out.Check = said
	}
	return out, err
}

// approve asks the registry about a login somebody wants to save.
func (s *Service) approve(ctx context.Context, l Login, sec secret, img string, skip bool) (*Result, error) {
	if skip {
		return nil, nil
	}
	res := s.try(ctx, l, sec, img)
	if !res.OK && res.Code != CodeNotFound { // the login itself is fine when only the image is missing
		return nil, &CheckError{Problem{422, "registry_check_failed", res.Title, res.Message}, res}
	}
	return &res, nil
}

// CheckError is a login the registry did not take.
type CheckError struct {
	Problem
	Result Result
}

// Unwrap is the Problem, whose method the field of that name hides.
func (e *CheckError) Unwrap() error { return &e.Problem }

// put writes a login: a new one (id "") or in place of the one with that id.
// seen is the UpdatedAt the caller read of that one; zero: it does not matter.
func (s *Service) put(ctx context.Context, id string, seen time.Time, l Login, sec secret) (*Login, error) {
	now := s.Now().UTC()
	fresh := id == ""
	if fresh {
		id = domain.NewID("rlg")
		l.CreatedAt = now
	}
	l.ID, l.UpdatedAt = id, now
	sealed, err := s.seal(ctx, l, sec)
	if err != nil {
		return nil, err
	}
	err = s.Store.Tx(ctx, func(tx store.Tx) error {
		recs, err := s.records(ctx, tx)
		if err != nil {
			return err
		}
		n, err := others(recs, l)
		if err != nil {
			return err
		}
		if mx := SetMax.Get(s.Config, config.Instance); fresh && n >= mx {
			return problem(409, "quota", "Too many registry logins here", fmt.Sprintf("There are %d, the most allowed (registry.login.max). Remove one that is no longer used.", n))
		}
		if !fresh {
			was, err := s.get(ctx, tx, id)
			if err != nil { // removed meanwhile: it does not come back
				return err
			}
			if !seen.IsZero() && !was.UpdatedAt.Equal(seen) {
				return problem(409, "login_changed", "Somebody else changed this login just now", "Nothing was saved. Close this, look at the login as it is now, and change it again if that is still needed.")
			}
		}
		return s.write(ctx, tx, record{Login: l, Secret: sealed})
	})
	if err != nil {
		return nil, err
	}
	s.changed(l.ID, l.Host)
	return &l, nil
}

// others counts the other logins at l's place; one for the same images is an error.
func others(recs []record, l Login) (n int, err error) {
	for _, r := range recs {
		if r.Scope != l.Scope || r.ScopeID != l.ScopeID || r.ID == l.ID {
			continue
		}
		n++
		if r.Host == l.Host && r.Path == l.Path {
			return n, exists(r, l)
		}
	}
	return n, nil
}

func exists(r record, l Login) *Problem {
	return problem(409, "login_exists", "There is a login for "+where(l)+" here already",
		fmt.Sprintf("Replace its token instead (it signs in as %s), or limit one of the two to a path, like %s/acme.", or(r.Username, "a token alone"), l.Host))
}

func (s *Service) write(ctx context.Context, tx store.Tx, r record) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := tx.PutRecord(ctx, &store.Record{Kind: kind, ID: r.ID, Scope: r.Scope, ScopeID: r.ScopeID, Data: data, CreatedAt: r.CreatedAt}); err != nil {
		return err
	}
	return s.emit(ctx, tx, r.Login)
}

// emit tells who watches the place, without who signs in.
func (s *Service) emit(ctx context.Context, tx store.Tx, l Login) error {
	return tx.Emit(store.NewEvent(ctx, domain.TopicConfig(l.Scope, l.ScopeID), EventUpdated, l.ID, map[string]string{"id": l.ID, "host": l.Host, "scope": l.Scope, "scopeId": l.ScopeID}))
}

// changed forgets what was made of a login that is another one now.
func (s *Service) changed(id, host string) {
	s.mu.Lock()
	delete(s.made, id)
	delete(s.proven, id)
	delete(s.unsaved, id)
	delete(s.silent, id)
	s.mu.Unlock()
	if s.Registry != nil {
		s.Registry.ForgetPlatforms(host)
	}
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func where(l Login) string {
	if l.Path == "" {
		return l.Host
	}
	return l.Host + "/" + l.Path
}

// Change is what to change of a login; nil stays.
type Change struct {
	Username, Token, Path *string
	SkipCheck             bool
	Image                 string
}

// Edit changes a login in place, so what uses it goes on using it.
func (s *Service) Edit(ctx context.Context, id string, c Change) (*Login, error) {
	r, err := s.get(ctx, s.Store, id)
	if err != nil {
		return nil, err
	}
	if r.Kind == KindGitHub && (c.Username != nil || c.Token != nil) {
		return nil, problem(409, "connected_account", "This is a connected GitHub account", "Its token is GitHub's and is renewed by itself. Connect the account again, or remove this login and add one with a token.")
	}
	if r.Kind == KindGitHub { // only its path, and not its secret, which a renewal may be changing
		if c.Path == nil {
			return &r.Login, nil
		}
		path, err := Path(r.Host, *c.Path)
		if err != nil {
			return nil, err
		}
		err = s.Store.Tx(ctx, func(tx store.Tx) error {
			if r, err = s.get(ctx, tx, id); err != nil {
				return err
			}
			recs, err := s.records(ctx, tx)
			if err != nil {
				return err
			}
			r.Path = path
			if _, err := others(recs, r.Login); err != nil {
				return err
			}
			return s.write(ctx, tx, *r)
		})
		return &r.Login, err
	}
	sec, err := s.unseal(ctx, r)
	if err != nil && c.Token == nil {
		return nil, err
	}
	in := Entry{Place: Place{r.Scope, r.ScopeID}, Host: r.Host, Path: r.Path, Username: r.Username, Token: sec.Token, Image: c.Image}
	if c.Username != nil {
		in.Username = *c.Username
	}
	if c.Token != nil {
		in.Token = *c.Token
	}
	if c.Path != nil {
		in.Path = *c.Path
	}
	l, err := s.prepare(&in)
	if err != nil && (r.Username != "" || !nameless(err)) {
		return nil, err
	}
	sec = secret{Token: in.Token}
	said, err := s.approve(ctx, l, sec, c.Image, c.SkipCheck)
	if err != nil {
		return nil, err
	}
	l.CreatedAt = r.CreatedAt
	return s.save(ctx, id, r.UpdatedAt, l, sec, said)
}

// nameless: only the user name is missing, and an identity token goes without one.
func nameless(err error) bool {
	var p *Problem
	return errors.As(err, &p) && p.Title == noUser
}

// Forget removes every login of a place that is gone.
func (s *Service) Forget(ctx context.Context, at Place) error {
	recs, err := s.records(ctx, s.Store)
	for _, r := range recs {
		if r.Scope == at.Scope && r.ScopeID == at.ID {
			_, no := s.Remove(ctx, r.ID)
			err = errors.Join(err, no)
		}
	}
	return err
}

// Remove forgets a login. What runs goes on; the next pull has none.
func (s *Service) Remove(ctx context.Context, id string) (*Login, error) {
	var gone *record
	err := s.Store.Tx(ctx, func(tx store.Tx) error {
		var err error
		if gone, err = s.get(ctx, tx, id); err != nil {
			return err
		}
		if err := tx.DeleteRecord(ctx, kind, id); err != nil {
			return err
		}
		return s.emit(ctx, tx, gone.Login)
	})
	if err != nil {
		return nil, err
	}
	s.changed(id, gone.Host)
	return &gone.Login, nil
}

// Imported is what became of each login of a config.json.
type Imported struct {
	Added   []Login  `json:"added" nullable:"false"`
	Kept    []string `json:"kept" nullable:"false" doc:"Hosts that have a login here already, which stayed as it is."`
	Skipped []string `json:"skipped" nullable:"false" doc:"Hosts whose login could not be taken, each with the reason."`
	Other   []string `json:"-"` // those of Kept whose login is another one than the file's
}

// Import adds every login of a Docker config.json. One that the registry
// refuses is kept with that result: it worked where the file comes from, and
// the list shows it. A second run adds nothing twice.
func (s *Service) Import(ctx context.Context, at Place, raw string, skipCheck bool) (Imported, error) {
	out := Imported{Added: []Login{}, Kept: []string{}, Skipped: []string{}}
	list, err := image.ParseDockerConfig(raw)
	if err != nil {
		return out, problem(422, "invalid_docker_config", "The Docker config cannot be read", upper(err.Error()))
	}
	if mx := SetMax.Get(s.Config, config.Instance); len(list) > mx {
		return out, problem(409, "quota", "Too many registry logins in this file", fmt.Sprintf("It has %d, and one place keeps %d at most (registry.login.max). Nothing was added. Take out those you do not need, or raise the setting.", len(list), mx))
	}
	logins, tokens := make([]Login, len(list)), make([]string, len(list))
	var ask errgroup.Group
	ask.SetLimit(SetCheckParallel.Get(s.Config, config.Instance))
	for i, d := range list {
		in := Entry{Place: at, Host: d.Host, Path: d.Path, Username: d.Username, Token: d.Password}
		l, err := s.prepare(&in)
		if err != nil && (d.Password == "" || !nameless(err)) {
			out.Skipped = append(out.Skipped, d.Host+": "+explain(err))
			continue
		}
		logins[i], tokens[i] = l, in.Token
		if !skipCheck {
			ask.Go(func() error {
				res := s.try(ctx, l, secret{Token: in.Token}, "")
				logins[i].Check = &res
				return nil
			})
		}
	}
	_ = ask.Wait() // what a registry said is in the login
	for i, l := range logins {
		if l.Host == "" {
			continue
		}
		got, err := s.put(ctx, "", time.Time{}, l, secret{Token: tokens[i]})
		var p *Problem
		switch {
		case errors.As(err, &p) && p.Code == "login_exists":
			out.Kept = append(out.Kept, where(l))
			if same, err := s.same(ctx, l, tokens[i]); err != nil {
				return out, err
			} else if !same {
				out.Other = append(out.Other, where(l))
			}
		case errors.As(err, &p):
			out.Skipped = append(out.Skipped, where(l)+": "+p.Detail)
		case err != nil:
			return out, err
		default:
			out.Added = append(out.Added, *got)
		}
	}
	if len(list) == 0 {
		return out, problem(422, "invalid_docker_config", "No logins in this Docker config", "The file has no entry under \"auths\". Run docker login for the registry first, then paste ~/.docker/config.json again.")
	}
	return out, nil
}

// same reports whether the login there is for l's images is l with this token.
func (s *Service) same(ctx context.Context, l Login, token string) (bool, error) {
	id, err := s.idAt(ctx, Place{l.Scope, l.ScopeID}, l.Host, l.Path)
	if err != nil || id == "" {
		return false, err
	}
	r, err := s.get(ctx, s.Store, id)
	if err != nil {
		return false, err
	}
	sec, err := s.unseal(ctx, r)
	return err == nil && r.Username == l.Username && sec.Token == token, nil
}

func upper(v string) string {
	if v == "" {
		return v
	}
	return strings.ToUpper(v[:1]) + v[1:]
}
