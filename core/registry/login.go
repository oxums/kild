package registry

// Logins for other registries. Which one belongs to an image is core/reglogin's
// to say (SetLogins); the setting registry.mirror.logins comes after it. A
// login goes to the registry it was looked up for and to the token service that
// registry names, nowhere else: containerd once sent them to a host an image
// named (CVE-2020-15157, https://github.com/containerd/containerd/security/advisories/GHSA-742w-89gc-8m9c).

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/image"
)

// Login is what a registry is asked with; the zero value asks as nobody.
type Login struct {
	Username, Password string // no user name: the password is an identity token
}

// key tells logins apart in caches without holding them.
func (l Login) key() string {
	if l.Password == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(l.Username + "\x00" + l.Password))
	return hex.EncodeToString(sum[:8])
}

func basicAuth(l Login) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(l.Username+":"+l.Password))
}

// LookupLogin answers the login for a repository in the context's project
// (InProject; none: only what the whole instance may use).
type LookupLogin func(ctx context.Context, host, repo string) (Login, error)

// SetLogins says who knows the logins; call it before the registry is used.
func (r *Registry) SetLogins(f LookupLogin) { r.logins = f }

type projectKey struct{}
type asLogin struct{}

// InProject marks what ctx is for, so that a private image is read with the
// project's own login, or its workspace's.
func InProject(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, projectKey{}, id)
}

// Project is InProject's, "" for none.
func Project(ctx context.Context) string {
	id, _ := ctx.Value(projectKey{}).(string)
	return id
}

// MirrorLogins is the setting registry.mirror.logins, in clear.
func MirrorLogins(cfg *config.Resolver) string { return setMirrorLogins.Reveal(cfg, config.Instance) }

func (r *Registry) loginFor(ctx context.Context, up Upstream, repo string) (Login, error) {
	if l, ok := ctx.Value(asLogin{}).(Login); ok { // TryLogin, ForFork
		return l, nil
	}
	if r.logins != nil {
		l, err := r.logins(ctx, up.Name, repo)
		if err != nil {
			return Login{}, errf(502, "UNAUTHORIZED", "the login for %s could not be used: %v", up.Name, err)
		}
		if l.Password != "" {
			return l, nil
		}
	}
	old, err := image.ParseDockerConfig(MirrorLogins(r.cfg))
	if err != nil {
		r.log.Warn("registry.mirror.logins cannot be read; asking without a login", "err", err)
		return Login{}, nil
	}
	if i := slices.IndexFunc(old, func(l image.DockerLogin) bool { return l.Host == image.LoginHost(up.Name) }); i >= 0 {
		return Login{old[i].Username, old[i].Password}, nil
	}
	return Login{}, nil
}

// tokenRefused is a token service's no.
type tokenRefused struct {
	status int
	scope  bool // it said the token's scopes are the reason
}

func (e *tokenRefused) Error() string { return fmt.Sprintf("HTTP %d", e.status) }

// GitHub answers "The token provided does not match expected scopes".
var scopeWords = regexp.MustCompile(`(?i)expected scopes|insufficient[ _]scope`)

// What TryLogin finds out.
var (
	ErrNoLoginAsked = errors.New("the registry asks nobody for a login")
	ErrWrongLogin   = errors.New("the registry refused the user name or the token")
	ErrLoginScope   = errors.New("the token may not read packages")
	ErrNoAccess     = errors.New("the login works, but not for this image")
	ErrRateLimited  = errors.New("the registry's request limit is used up for now")
)

// TryLogin asks a registry whether it takes a login, and with ref ("repo",
// "repo:tag" or "repo@digest" on host; "" for the login alone) whether the image can be read with
// it. nil: yes. ErrNotFound: the login works and the image does not exist.
// Anything that is none of the errors above means nobody knows. It connects
// like the lookups of images do: not to this machine, nor to addresses that
// must stay out of reach (guardedClient).
func (r *Registry) TryLogin(ctx context.Context, host, ref string, l Login) error {
	up, repo, tag := r.remoteUpstream(host + "/" + ref)
	if ref == "" {
		up, _, _ = r.remoteUpstream(host + "/x")
	} else if !validName(repo) {
		return fmt.Errorf("%q: %w", host+"/"+ref, errNoReference)
	}
	if h := hostPort(up.URL); h == RefHost(r.cfg) || h == r.Addr() {
		return refusal(up.Name + " is Kild's own registry, which needs no login here")
	}
	client, done := r.guardedClient()
	defer done()
	up.client = client
	if l.Password != "" || ref == "" { // as nobody, only the image says anything
		if err := r.tryAlone(ctx, up, l); err != nil && (ref == "" || !errors.Is(err, ErrNoLoginAsked)) {
			return err
		}
	}
	if ref == "" {
		return nil
	}
	if _, d, ok := strings.Cut(ref, "@"); ok {
		tag = d
	}
	res, err := r.upstream(context.WithValue(ctx, asLogin{}, l), up, http.MethodHead, repo, "/manifests/"+tag, http.Header{"Accept": {manifestAccept}})
	if err != nil {
		return tried(err, ErrNoAccess)
	}
	_ = res.Body.Close() // HEAD has no body
	switch res.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusNotFound:
		return ErrNotFound
	case http.StatusUnauthorized, http.StatusForbidden:
		return ErrNoAccess
	case http.StatusTooManyRequests:
		return ErrRateLimited
	}
	return upstreamErr(up, repo, tag, res)
}

// tryAlone asks for nothing but the API's root, which is what `docker login` does.
func (r *Registry) tryAlone(ctx context.Context, up Upstream, l Login) error {
	root := func(auth string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, up.URL+"/v2/", nil)
		if err != nil {
			return nil, err
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		res, err := up.client.Do(req)
		if err != nil {
			return nil, unreachable(up, err)
		}
		_ = res.Body.Close() // only the status and the challenge matter
		return res, nil
	}
	res, err := root("")
	if err != nil {
		return err
	}
	if asked, err := url.Parse(up.URL); err != nil || res.Request.URL.Host != asked.Host {
		return fmt.Errorf("%s sends its visitors on to %s: use that name for the login", up.Name, res.Request.URL.Host)
	}
	switch {
	case res.StatusCode == http.StatusTooManyRequests:
		return ErrRateLimited
	case res.StatusCode == http.StatusOK:
		return ErrNoLoginAsked
	case res.StatusCode != http.StatusUnauthorized:
		return errf(502, "UNKNOWN", "%s does not answer like a container registry (HTTP %d on /v2/); check the host name", up.Name, res.StatusCode)
	}
	scheme, params := parseChallenge(res.Header.Get("WWW-Authenticate"))
	auth := basicAuth(l)
	switch scheme {
	case "basic":
	case "bearer":
		t, err := r.fetchToken(ctx, up, params, "", l)
		if err != nil {
			return tried(err, ErrWrongLogin)
		}
		auth = "Bearer " + t.value
	default:
		return errf(502, "UNAUTHORIZED", "%s asks for a kind of login Kild does not know (%q)", up.Name, scheme)
	}
	if res, err = root(auth); err != nil {
		return err
	}
	switch res.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		if scheme == "bearer" { // some want a scope for the root too; the token service took the login
			return nil
		}
		return ErrWrongLogin
	case http.StatusTooManyRequests:
		return ErrRateLimited
	}
	return nil
}

// tried turns a refused token into no, and leaves everything else as it is.
func tried(err, no error) error {
	var t *tokenRefused
	if !errors.As(err, &t) {
		return err
	}
	switch {
	case t.scope:
		return ErrLoginScope
	case t.status == http.StatusTooManyRequests:
		return ErrRateLimited
	case t.status == http.StatusUnauthorized || t.status == http.StatusForbidden || t.status == http.StatusBadRequest:
		return no
	}
	return err
}

// AllowEntry is the registry.mirror.upstreams entry with which an admin lets
// Kild ask a registry at an address it otherwise stays away from.
func AllowEntry(host string) string {
	name, _, _ := strings.Cut(host, ":")
	return fmt.Sprintf(`{"name": %q, "url": "https://%s", "enabled": false}`, name, host)
}

// Refused reports whether Kild itself does not ask at that address.
func Refused(err error) bool {
	var no refusal
	return errors.As(err, &no)
}

// Asker is a Registry that only asks other ones, for a Kild whose own is off.
func Asker(cfg *config.Resolver, log *slog.Logger) *Registry {
	return &Registry{log: log, cfg: cfg, self: newID(), uploads: map[string]*upload{}}
}
