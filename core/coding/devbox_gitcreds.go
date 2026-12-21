package coding

// Personal git credentials (D306): a person's own token per git host, so git
// in their dev boxes can push. The project's source only issues a short-lived
// read credential; Kild mints no write tokens, people bring their own. One
// record per person and host (kind devbox.git_credential, scope user), the
// token sealed with the instance's data key (core/secrets, associated data
// tied to the record id) and never returned or logged: the API shows the
// host, the username, a hint (ghp_…a1b2), when it was set, last used and
// last refused. The dev box's credential helper (GitCredential) answers with
// it ahead of the source's read credential, within devbox.git.personal_scope.

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
)

// KindGitCredential is a person's git credential for one host (scope user, id "<user>:<host>").
const KindGitCredential = "devbox.git_credential"

// Personal scopes (devbox.git.personal_scope).
const (
	GitScopeHost       = "host"       // any repository on the host
	GitScopeRepository = "repository" // only the dev box's own repository
	GitScopeOff        = "off"        // never
)

var (
	SetDevGitScope = config.NewEnum("devbox.git.personal_scope", GitScopeHost, []string{GitScopeHost, GitScopeRepository, GitScopeOff}, devScoped, config.GroupOf(devGroup),
		config.Desc("Personal git credentials", "Which git requests in a dev box get its owner's own credential for the host (added under Dev boxes → Git credentials, or kild devbox git-credentials add). "+
			"host: any repository there, so forks and submodules push too. repository: only the dev box's own repository. off: never, so git has only the source's read-only credential and pushes fail."))
	SetDevGitMax = config.NewInt("devbox.git.max_credentials", 50, config.Range(1, 1000), config.GroupOf(devGroup), config.IsAdvanced(),
		config.Desc("Git credentials per person", "How many git hosts one person may keep a credential for."))
	SetDevGitUsedEvery = config.NewDuration("devbox.git.last_used_interval", time.Minute, config.UnitOf("ms"), config.Range(1000, 24*3_600_000), config.GroupOf(devGroup), config.IsAdvanced(),
		config.Desc("Last used precision", "A git credential's last use is saved at most this often, so an editor fetching in a loop does not write on every request."))
)

// GitCredential is a person's credential for one git host, as the API shows
// it: never the token.
type GitCredential struct {
	Host       string     `json:"host" doc:"Lowercase host, with :port unless it is 443."`
	Username   string     `json:"username,omitempty" doc:"Sent to git with the token. Empty: x-access-token, which GitHub and GitLab accept; Forgejo, Gitea and Bitbucket need your username there."`
	Hint       string     `json:"hint" doc:"The token's prefix and last four characters (ghp_…a1b2), to tell tokens apart."`
	CreatedAt  time.Time  `json:"createdAt"`
	UpdatedAt  time.Time  `json:"updatedAt" doc:"When the token was last set."`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty" doc:"When git in one of your dev boxes last got it (to devbox.git.last_used_interval)."`
	RejectedAt *time.Time `json:"rejectedAt,omitempty" doc:"When the host last refused it (git erased it after a 401): it expired or was revoked. Set a new token; a push that works clears this."`
}

// GitCredentialSet adds or replaces the credential for a host.
type GitCredentialSet struct {
	Host     string `json:"host" minLength:"1" maxLength:"300" doc:"github.com, git.example.com:8443, or a repository URL (only its host is kept). HTTPS only."`
	Username string `json:"username,omitempty" maxLength:"256" doc:"Your username on the host. Empty: x-access-token (GitHub, GitLab)."`
	Token    string `json:"token" minLength:"1" maxLength:"8192" doc:"A personal access token with write access to the repositories (GitHub: fine-grained, Contents read and write). Stored encrypted; never shown again."`
}

// gitCredRecord is what is stored.
type gitCredRecord struct {
	GitCredential
	Token string `json:"token"` // sealed
}

// DefaultGitUsername is sent when a credential has no username.
const DefaultGitUsername = "x-access-token"

func gitCredID(user, host string) string { return user + ":" + host }

// gitCredAD binds a sealed token to its record: a token copied into another
// person's or host's record does not open.
func gitCredAD(id string) string { return KindGitCredential + ":" + id }

var (
	hostLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	ipv6Host  = regexp.MustCompile(`^\[[0-9a-f:.]+\]$`)
)

// GitHost normalises a git host as a person types it or git sends it:
// lowercase, without scheme, user, path, trailing dot or the default port
// 443. A URL keeps its host only. It refuses anything else with what to type.
func GitHost(s string) (string, error) {
	s = strings.TrimSpace(s)
	bad := func(why string) error {
		return problem(422, "invalid_host", "Not a git host", fmt.Sprintf("%q %s. Give the host as in the repository's HTTPS address, like github.com or git.example.com:8443.", s, why))
	}
	if s == "" {
		return "", bad("is empty")
	}
	if scheme, rest, ok := strings.Cut(s, "://"); ok {
		if !strings.EqualFold(scheme, "https") {
			return "", bad("is not an https:// address: dev boxes hand tokens to git over HTTPS only")
		}
		u, err := url.Parse("https://" + rest)
		if err != nil || u.Host == "" {
			return "", bad("is not a URL")
		}
		s = u.Host
	} else {
		if at := strings.LastIndexByte(s, '@'); at >= 0 {
			s = s[at+1:]
		}
		s, _, _ = strings.Cut(s, "/")
	}
	s = strings.ToLower(s)
	name, port := s, ""
	if ipv6Host.MatchString(s) {
		// [::1] without a port
	} else if h, p, err := net.SplitHostPort(s); err == nil {
		name, port = h, p
		if strings.Contains(h, ":") {
			name = "[" + h + "]"
		}
	} else if strings.Contains(s, ":") {
		return "", bad("is not a host name")
	}
	name = strings.TrimSuffix(name, ".")
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil && strings.Trim(port, "0123456789") != "" {
			return "", bad("looks like an SSH address (git@host:owner/repo): dev boxes push over HTTPS, so give just the host")
		}
		if err != nil || n < 1 || n > 65535 {
			return "", bad("has a port that is not 1 to 65535")
		}
		port = strconv.Itoa(n)
	}
	switch {
	case ipv6Host.MatchString(name):
	case len(name) > 253 || name == "":
		return "", bad("is not a host name")
	default:
		for _, l := range strings.Split(name, ".") {
			if !hostLabel.MatchString(l) {
				if strings.IndexFunc(l, func(r rune) bool { return r > 127 }) >= 0 {
					return "", bad("has non-ASCII letters: use its punycode form (xn--…)")
				}
				return "", bad("is not a host name")
			}
		}
	}
	if port == "" || port == "443" {
		return name, nil
	}
	return name + ":" + port, nil
}

// tokenHint is a token's prefix (up to its last _ or - in the first 12
// characters) and last four characters; nothing for a short token, whose
// ends would give too much of it away.
func tokenHint(t string) string {
	if len(t) < 12 {
		return "…"
	}
	prefix := ""
	if len(t) >= 24 {
		if i := strings.LastIndexAny(t[:12], "_-"); i > 0 {
			prefix = t[:i+1]
		}
	}
	return prefix + "…" + t[len(t)-4:]
}

// validGitField refuses what would break git's key=value line protocol.
func validGitField(what, v string) error {
	if strings.ContainsAny(v, "\n\r\x00") {
		return problem(422, "invalid", "The "+what+" has a line break", "git's credential protocol is one line per value, so a "+what+" cannot hold a line break or NUL. Paste it again without the newline.")
	}
	return nil
}

func (d *Devboxes) gitCredEvent(ctx context.Context, tx store.Tx, user string, c *GitCredential, host string) error {
	return tx.Emit(store.NewEvent(ctx, domain.TopicUser(user), "devbox.git_credential.updated", host, c))
}

// SetGitCredential adds or replaces user's credential for a host.
func (d *Devboxes) SetGitCredential(ctx context.Context, user string, in GitCredentialSet) (*GitCredential, error) {
	host, err := GitHost(in.Host)
	if err != nil {
		return nil, err
	}
	token, username := strings.TrimSpace(in.Token), strings.TrimSpace(in.Username)
	if token == "" {
		return nil, problem(422, "invalid", "No token", "Paste a personal access token from "+host+" with write access to the repositories you push to.")
	}
	if err := validGitField("token", token); err != nil {
		return nil, err
	}
	if err := validGitField("username", username); err != nil {
		return nil, err
	}
	id := gitCredID(user, host)
	sealed, err := d.Store.Sealer().Seal(ctx, d.Store, secrets.Instance, gitCredAD(id), []byte(token))
	if err != nil {
		return nil, err
	}
	now := d.Now().UTC()
	var out *GitCredential
	err = d.Store.Tx(ctx, func(tx store.Tx) error {
		prev, err := tx.GetRecord(ctx, KindGitCredential, id)
		switch {
		case errors.Is(err, store.ErrNotFound):
			n, err := d.countGitCreds(ctx, tx, user)
			if err != nil {
				return err
			}
			if mx := SetDevGitMax.Get(d.Config, config.Instance); n >= mx {
				return problem(409, "quota", "Too many git credentials", fmt.Sprintf("You keep credentials for %d hosts, the most allowed (devbox.git.max_credentials). Remove one you no longer use: kild devbox git-credentials remove <host>.", n))
			}
		case err != nil:
			return err
		}
		c := gitCredRecord{GitCredential: GitCredential{Host: host, Username: username, Hint: tokenHint(token), CreatedAt: now, UpdatedAt: now}, Token: sealed}
		if prev != nil {
			c.CreatedAt = prev.CreatedAt
		}
		data, err := json.Marshal(c)
		if err != nil {
			return err
		}
		if err := tx.PutRecord(ctx, &store.Record{Kind: KindGitCredential, ID: id, Scope: "user", ScopeID: user, Data: data, CreatedAt: c.CreatedAt}); err != nil {
			return err
		}
		out = &c.GitCredential
		return d.gitCredEvent(ctx, tx, user, out, host)
	})
	return out, err
}

func (d *Devboxes) countGitCreds(ctx context.Context, ops store.Ops, user string) (int, error) {
	n := 0
	err := eachGitCred(ctx, ops, user, func(*store.Record, *gitCredRecord) { n++ })
	return n, err
}

// eachGitCred calls fn for each of user's credentials, 500 per query.
func eachGitCred(ctx context.Context, ops store.Ops, user string, fn func(*store.Record, *gitCredRecord)) error {
	page := store.Page{Limit: 500}
	for {
		l, err := ops.ListRecords(ctx, store.RecordFilter{Kind: KindGitCredential, Scope: "user", ScopeIDs: []string{user}}, page)
		if err != nil {
			return err
		}
		for _, rec := range l.Items {
			var c gitCredRecord
			if json.Unmarshal(rec.Data, &c) == nil && c.Host != "" {
				c.CreatedAt = rec.CreatedAt
				fn(rec, &c)
			}
		}
		if l.Next == "" {
			return nil
		}
		page.After = l.Next
	}
}

// GitCredentials lists user's credentials by host, without tokens.
func (d *Devboxes) GitCredentials(ctx context.Context, user string) ([]*GitCredential, error) {
	out := []*GitCredential{}
	err := eachGitCred(ctx, d.Store, user, func(_ *store.Record, c *gitCredRecord) { out = append(out, &c.GitCredential) })
	sort.Slice(out, func(i, j int) bool { return out[i].Host < out[j].Host })
	return out, err
}

// DeleteGitCredential forgets user's credential for host.
func (d *Devboxes) DeleteGitCredential(ctx context.Context, user, host string) error {
	h, err := GitHost(host)
	if err != nil {
		return err
	}
	return d.Store.Tx(ctx, func(tx store.Tx) error {
		err := tx.DeleteRecord(ctx, KindGitCredential, gitCredID(user, h))
		if errors.Is(err, store.ErrNotFound) {
			return problem(404, "not_found", "No credential for "+h, "You have no git credential for "+h+". List yours: kild devbox git-credentials list.")
		}
		if err != nil {
			return err
		}
		return d.gitCredEvent(ctx, tx, user, nil, h)
	})
}

// gitCred loads user's credential for host (nil, nil: none).
func (d *Devboxes) gitCred(ctx context.Context, user, host string) (*gitCredRecord, error) {
	if user == "" || host == "" {
		return nil, nil
	}
	rec, err := d.Store.GetRecord(ctx, KindGitCredential, gitCredID(user, host))
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var c gitCredRecord
	if err := json.Unmarshal(rec.Data, &c); err != nil {
		return nil, err
	}
	c.CreatedAt = rec.CreatedAt
	return &c, nil
}

// GitCredentialFor is user's credential for host without its token (nil: none).
func (d *Devboxes) GitCredentialFor(ctx context.Context, user, host string) (*GitCredential, error) {
	if h, err := GitHost(host); err == nil {
		host = h
	}
	c, err := d.gitCred(ctx, user, host)
	if c == nil || err != nil {
		return nil, err
	}
	return &c.GitCredential, nil
}

// touchGitCred applies f to the stored credential if it still holds the
// token sealed as sealed (a token replaced meanwhile is left alone); f
// answers whether to emit an event.
func (d *Devboxes) touchGitCred(ctx context.Context, user, host, sealed string, f func(c *gitCredRecord) (write, emit bool)) error {
	id := gitCredID(user, host)
	return d.Store.Tx(ctx, func(tx store.Tx) error {
		rec, err := tx.GetRecord(ctx, KindGitCredential, id)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var c gitCredRecord
		if err := json.Unmarshal(rec.Data, &c); err != nil || c.Token != sealed {
			return err
		}
		write, emit := f(&c)
		if !write {
			return nil
		}
		data, err := json.Marshal(c)
		if err != nil {
			return err
		}
		rec.Data = data
		if err := tx.PutRecord(ctx, rec); err != nil {
			return err
		}
		if emit {
			c.CreatedAt = rec.CreatedAt
			return d.gitCredEvent(ctx, tx, user, &c.GitCredential, host)
		}
		return nil
	})
}

// Push states of a dev box (DevboxGitPush.State).
const (
	PushReady        = "ready"         // its owner has a credential for its host
	PushRejected     = "rejected"      // they have one, but the host refused it last
	PushNoCredential = "no_credential" // none: pushes fail
	PushNoHelper     = "no_helper"     // no credential helper (server.public_url unset)
	PushOff          = "off"           // devbox.git.personal_scope is off
	PushUnknown      = "unknown"       // its host is not known yet (set up before D306, or still setting up)
)

// DevboxGitPush says whether its owner can push from a dev box, and the fix.
type DevboxGitPush struct {
	State      string         `json:"state" enum:"ready,rejected,no_credential,no_helper,off,unknown"`
	Host       string         `json:"host,omitempty" doc:"Its repository's git host (origin's)."`
	Credential *GitCredential `json:"credential,omitempty" doc:"Your credential for host, when there is one."`
	Message    string         `json:"message,omitempty" doc:"Unless ready: what happens on push, why, and the fix."`
}

// GitPush works out b's push state for user (its owner).
func (d *Devboxes) GitPush(ctx context.Context, b *Devbox, user string) (*DevboxGitPush, error) {
	p := &DevboxGitPush{Host: b.GitHost}
	env, err := d.envOf(ctx, b.ProjectID, b.EnvironmentID)
	if err != nil {
		return nil, err
	}
	if SetDevGitScope.Get(d.Config, env.chain()) == GitScopeOff {
		p.State, p.Message = PushOff, "Personal git credentials are off in this project (devbox.git.personal_scope), so git has only the source's read-only credential and pushes fail. A project admin turns them on: kild config set devbox.git.personal_scope host --scope project --id "+b.ProjectID+"."
		return p, nil
	}
	if p.Host != "" {
		if p.Credential, err = d.GitCredentialFor(ctx, user, p.Host); err != nil {
			return nil, err
		}
	}
	p.State, p.Message = pushState(b, p.Credential)
	return p, nil
}

// pushState is the push state of a dev box whose owner has cred (nil: none) for its host.
func pushState(b *Devbox, cred *GitCredential) (string, string) {
	switch {
	case !b.GitHelper && b.GitHost != "":
		return PushNoHelper, "Kild's git credential helper is not set up in it because server.public_url is not set, so the dev box cannot reach Kild. An admin sets it (kild config set server.public_url https://kild.example.com), then Rebuild the dev box. Until then, git asks for a username and token on push."
	case b.GitHost == "":
		return PushUnknown, "Its git host is known after its next setup. Start or rebuild it to check push access."
	case cred == nil:
		return PushNoCredential, "Pushing to " + b.GitHost + " will fail: the project's source gives dev boxes a read-only credential, and you have no git credential of your own for " + b.GitHost + ". Add a personal access token with write access: kild devbox git-credentials add " + b.GitHost + " (or Dev boxes → Git credentials)."
	case cred.RejectedAt != nil:
		return PushRejected, b.GitHost + " refused your token on " + cred.RejectedAt.UTC().Format("Jan 2 15:04 UTC") + ": it expired or was revoked. Create a new one there and replace it: kild devbox git-credentials add " + b.GitHost + "."
	}
	return PushReady, ""
}

// tokenMatches compares a password git sent with a stored token in constant time.
func tokenMatches(sent, token string) bool {
	return sent != "" && subtle.ConstantTimeCompare([]byte(sent), []byte(token)) == 1
}

// personalFor answers the owner's credential to use for a git request (nil:
// none applies) and its plain token: protocol https, the host normalised,
// within devbox.git.personal_scope.
func (d *Devboxes) personalFor(ctx context.Context, r *devRecord, in map[string]string) (*gitCredRecord, string, string, error) {
	if in["protocol"] != "https" {
		return nil, "", "", nil
	}
	host, err := GitHost(in["host"])
	if err != nil {
		return nil, "", "", nil
	}
	c, err := d.gitCred(ctx, r.OwnerID, host)
	if c == nil || err != nil {
		return nil, "", "", err
	}
	env, err := d.envOf(ctx, r.ProjectID, r.EnvironmentID)
	if err != nil {
		return nil, "", "", err
	}
	switch SetDevGitScope.Get(d.Config, env.chain()) {
	case GitScopeOff:
		return nil, "", "", nil
	case GitScopeRepository:
		norm := func(s string) string { return strings.ToLower(strings.TrimSuffix(strings.Trim(s, "/"), ".git")) }
		p, ok := in["path"]
		if !ok || host != r.GitHost || norm(p) != norm(r.Repository) {
			return nil, "", "", nil
		}
	}
	plain, err := d.Store.Sealer().Open(ctx, d.Store, gitCredAD(gitCredID(r.OwnerID, host)), c.Token)
	if err != nil {
		// A sealed value that no longer opens (a lost master key): the read credential still works.
		d.Log.Warn("a personal git credential could not be unsealed; using the source's", "user", r.OwnerID, "host", host, "err", err)
		return nil, "", "", nil
	}
	return c, host, string(plain), nil
}
