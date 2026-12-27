package github

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
)

// state is everything built from one config: the HTTP client, the parsed key
// and the token and installation caches. Configure swaps in a new one.
type state struct {
	cfg Config
	key *rsa.PrivateKey
	hc  *http.Client
	log *slog.Logger
	now func() time.Time

	mu     sync.Mutex
	tokens map[int64]instToken // installation id → unscoped token
	inst   map[string]int64    // lower(owner/name) → installation id
}

type instToken struct {
	value   string
	expires time.Time
}

func newState(c Config, log *slog.Logger) (*state, error) {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	st := &state{cfg: c, log: log, now: time.Now, tokens: map[int64]instToken{}, inst: map[string]int64{},
		hc: &http.Client{Timeout: time.Duration(c.RequestTimeoutSeconds) * time.Second, Transport: http.DefaultTransport.(*http.Transport).Clone()}}
	if c.PrivateKey != "" {
		k, err := parseKey(c.PrivateKey)
		if err != nil {
			return nil, errors.New(keyHelp(err, c))
		}
		st.key = k
	}
	return st, nil
}

// parseKey reads a PKCS#1 or PKCS#8 RSA key. A key pasted into a one-line
// field with literal "\n" sequences is accepted too.
func parseKey(text string) (*rsa.PrivateKey, error) {
	s := strings.TrimSpace(text)
	if !strings.Contains(s, "\n") && strings.Contains(s, `\n`) {
		s = strings.ReplaceAll(s, `\n`, "\n")
	}
	b, _ := pem.Decode([]byte(s))
	if b == nil {
		return nil, errors.New("no PEM block found")
	}
	if k, err := x509.ParsePKCS1PrivateKey(b.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(b.Bytes)
	if err != nil {
		return nil, fmt.Errorf("not a PKCS#1 or PKCS#8 private key: %w", err)
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("not an RSA key (GitHub App keys are RSA)")
	}
	return rk, nil
}

func appSettings(c Config) string {
	if c.AppSlug == "" {
		return c.WebURL + "/settings/apps"
	}
	return c.WebURL + "/settings/apps/" + c.AppSlug
}

func installURL(c Config) string {
	if c.AppSlug == "" {
		return appSettings(c) + " (open the App, then \"Install App\"; set appSlug to get a direct link)"
	}
	return c.WebURL + "/apps/" + c.AppSlug + "/installations/new"
}

// ---- auth ----

var b64 = base64.RawURLEncoding.EncodeToString

// jwt signs an App token (RS256): iat 60 s in the past for clock drift, exp
// under GitHub's 10-minute maximum.
func (st *state) jwt() (string, error) {
	if st.key == nil {
		return "", connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"no private key is configured, so Kild cannot sign in as the GitHub App. Paste the App's .pem key into privateKey; generate one at %s under \"Private keys\"", appSettings(st.cfg)))
	}
	iss := st.cfg.ClientID
	if iss == "" {
		iss = st.cfg.AppID
	}
	if iss == "" {
		return "", connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"neither appId nor clientId is set, so Kild cannot sign in as the GitHub App. Copy them from %s", appSettings(st.cfg)))
	}
	now := st.now()
	claims, _ := json.Marshal(map[string]any{"iat": now.Add(-60 * time.Second).Unix(), "exp": now.Add(9 * time.Minute).Unix(), "iss": iss})
	signing := b64([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + b64(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(nil, st.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", connect.NewError(connect.CodeInternal, fmt.Errorf("sign the App token: %w", err))
	}
	return signing + "." + b64(sig), nil
}

// appDo sends a request authenticated as the App itself.
func (st *state) appDo(ctx context.Context, r call) (*resp, error) {
	tok, err := st.jwt()
	if err != nil {
		return nil, err
	}
	return st.send(ctx, tok, r)
}

type ghApp struct {
	Name    string `json:"name"`
	Slug    string `json:"slug"`
	HTMLURL string `json:"html_url"`
}

func (st *state) app(ctx context.Context) (*ghApp, error) {
	var a ghApp
	_, err := st.appDo(ctx, call{method: http.MethodGet, path: "/app", out: &a, what: "read the GitHub App"})
	return &a, err
}

type ghInstallation struct {
	ID      int64 `json:"id"`
	Account struct {
		Login string `json:"login"`
	} `json:"account"`
	SuspendedAt *time.Time        `json:"suspended_at"`
	Permissions map[string]string `json:"permissions"`
}

func (st *state) installations(ctx context.Context) ([]ghInstallation, error) {
	var out []ghInstallation
	err := paginate(st, call{method: http.MethodGet, path: "/app/installations", what: "list the App's installations"},
		func(r call) (*resp, error) { return st.appDo(ctx, r) },
		func(p *[]ghInstallation) bool { out = append(out, *p...); return true })
	return out, err
}

// installation finds (and caches) the installation that covers a repository.
func (st *state) installation(ctx context.Context, rr repoRef) (int64, error) {
	key := strings.ToLower(rr.full())
	st.mu.Lock()
	id, ok := st.inst[key]
	st.mu.Unlock()
	if ok {
		return id, nil
	}
	var out struct {
		ID int64 `json:"id"`
	}
	_, err := st.appDo(ctx, call{method: http.MethodGet, path: rr.path("/installation"), out: &out, what: "find the App's installation on " + rr.full()})
	if connect.CodeOf(err) == connect.CodeNotFound {
		return 0, connect.NewError(connect.CodeNotFound, fmt.Errorf(
			"the GitHub App is not installed on %s, or the repository does not exist. Install the App at %s and give it access to %s (\"All repositories\", or add it under \"Only select repositories\")",
			rr.full(), installURL(st.cfg), rr.full()))
	}
	if err != nil {
		return 0, err
	}
	st.mu.Lock()
	st.inst[key] = out.ID
	st.mu.Unlock()
	return out.ID, nil
}

// forgetInstallations drops the repository → installation cache (after an
// installation webhook or an installation that vanished).
func (st *state) forgetInstallations() {
	st.mu.Lock()
	clear(st.inst)
	clear(st.tokens)
	st.mu.Unlock()
}

type accessToken struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// mint creates an installation token; body narrows it (nil: everything the installation allows).
func (st *state) mint(ctx context.Context, inst int64, body any) (accessToken, error) {
	var t accessToken
	_, err := st.appDo(ctx, call{method: http.MethodPost, path: "/app/installations/" + itoa(inst) + "/access_tokens", body: body, out: &t,
		what: "create an installation token", perm: "contents: read"})
	if connect.CodeOf(err) == connect.CodeNotFound {
		st.forgetInstallations()
		return t, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"the GitHub App's installation %d no longer exists (it was uninstalled). Reinstall the App at %s", inst, installURL(st.cfg)))
	}
	return t, err
}

// token returns a cached installation token, renewed tokenRefreshMarginSeconds before expiry.
func (st *state) token(ctx context.Context, inst int64) (string, error) {
	margin := time.Duration(st.cfg.TokenRefreshMarginSeconds) * time.Second
	st.mu.Lock()
	t, ok := st.tokens[inst]
	st.mu.Unlock()
	if ok && st.now().Add(margin).Before(t.expires) {
		return t.value, nil
	}
	nt, err := st.mint(ctx, inst, nil)
	if err != nil {
		return "", err
	}
	st.mu.Lock()
	st.tokens[inst] = instToken{value: nt.Token, expires: nt.ExpiresAt}
	st.mu.Unlock()
	return nt.Token, nil
}

// repoDo sends a request with the installation token of rr's installation.
// A 401 (token revoked early) drops the cached token and retries once. The
// response is nil when the request itself was never answered.
func (st *state) repoDo(ctx context.Context, rr repoRef, r call) (*resp, error) {
	inst, err := st.installation(ctx, rr)
	if err != nil {
		return nil, err
	}
	for attempt := 0; ; attempt++ {
		tok, err := st.token(ctx, inst)
		if err != nil {
			return nil, err
		}
		rs, err := st.send(ctx, tok, r)
		if connect.CodeOf(err) == connect.CodeUnauthenticated && attempt == 0 {
			st.mu.Lock()
			delete(st.tokens, inst)
			st.mu.Unlock()
			continue
		}
		return rs, err
	}
}

// ---- HTTP ----

type call struct {
	method, path string // path below apiUrl, or an absolute URL under it (pagination links)
	body         any
	out          any
	etag         string // If-None-Match
	what         string // for error messages: "list check runs for acme/web"
	perm         string // the App permission this needs, for 403 messages
}

type resp struct {
	status int
	header http.Header
}

func (st *state) send(ctx context.Context, auth string, r call) (*resp, error) {
	u := r.path
	if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
		if !strings.HasPrefix(u, st.cfg.APIURL+"/") { // never send a token to another host
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("%s: GitHub sent a link outside %s (%s); refusing to follow it", r.what, st.cfg.APIURL, u))
		}
	} else {
		u = st.cfg.APIURL + u
	}
	var body io.Reader
	if r.body != nil {
		b, err := json.Marshal(r.body)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		body = bytes.NewReader(b)
	}
	hr, err := http.NewRequestWithContext(ctx, r.method, u, body)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s: bad request URL %q: %w. Check apiUrl (GitHub Enterprise Server: https://HOST/api/v3)", r.what, u, err))
	}
	setHeaders(hr.Header, auth)
	if body != nil {
		hr.Header.Set("Content-Type", "application/json")
	}
	if r.etag != "" {
		hr.Header.Set("If-None-Match", r.etag)
	}
	res, err := st.hc.Do(hr)
	if err != nil {
		if ctx.Err() != nil {
			return nil, connect.NewError(connect.CodeOf(ctx.Err()), fmt.Errorf("%s: %w", r.what, ctx.Err()))
		}
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf(
			"%s: could not reach %s (%v). Check that this machine has internet access (or reaches your GitHub Enterprise Server), that apiUrl is right (GitHub: https://api.github.com, GHES: https://HOST/api/v3), and raise requestTimeoutSeconds if GitHub is slow",
			r.what, st.cfg.APIURL, err))
	}
	defer func() { _ = res.Body.Close() }()
	limit := int64(st.cfg.MaxResponseMegabytes) << 20
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("%s: reading GitHub's answer failed: %w. Retry; raise requestTimeoutSeconds if it keeps happening", r.what, err))
	}
	if int64(len(data)) > limit {
		return nil, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("%s: GitHub's answer is larger than %d MB. Raise maxResponseMegabytes in the g/github instance", r.what, st.cfg.MaxResponseMegabytes))
	}
	out := &resp{status: res.StatusCode, header: res.Header}
	switch {
	case res.StatusCode == http.StatusNotModified:
		return out, nil
	case res.StatusCode >= 200 && res.StatusCode < 300:
		if r.out != nil && len(bytes.TrimSpace(data)) > 0 {
			if err := json.Unmarshal(data, r.out); err != nil {
				return out, connect.NewError(connect.CodeInternal, fmt.Errorf("%s: GitHub answered with JSON Kild cannot read (%v). Is apiUrl pointing at the GitHub API (GHES: https://HOST/api/v3)?", r.what, err))
			}
		}
		return out, nil
	}
	return out, apiError(r, res.StatusCode, res.Header, data, st.cfg, st.now())
}

func setHeaders(h http.Header, auth string) {
	h.Set("Accept", "application/vnd.github+json")
	h.Set("X-GitHub-Api-Version", "2022-11-28")
	h.Set("User-Agent", "kild")
	if auth != "" {
		h.Set("Authorization", "Bearer "+auth)
	}
}

// apiError turns a GitHub error answer into a connect error that says what
// happened, why, and how to fix it.
func apiError(r call, status int, h http.Header, data []byte, c Config, now time.Time) error {
	var e struct {
		Message string `json:"message"`
		Errors  []struct {
			Message  string `json:"message"`
			Code     string `json:"code"`
			Field    string `json:"field"`
			Resource string `json:"resource"`
		} `json:"errors"`
	}
	_ = json.Unmarshal(data, &e) // not every error body is JSON
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(status)
	}
	for _, d := range e.Errors {
		switch {
		case d.Message != "":
			msg += "; " + d.Message
		case d.Code != "":
			msg += fmt.Sprintf("; %s %s %s", d.Resource, d.Field, d.Code)
		}
	}
	what := r.what
	if what == "" {
		what = r.method + " " + r.path
	}
	tail := ""
	if id := h.Get("X-GitHub-Request-Id"); id != "" {
		tail = " (GitHub request id " + id + ")"
	}
	lower := strings.ToLower(msg)
	switch {
	case status == http.StatusTooManyRequests || (status == http.StatusForbidden &&
		(h.Get("X-RateLimit-Remaining") == "0" || h.Get("Retry-After") != "" || strings.Contains(lower, "rate limit"))):
		when := "Wait a minute and retry"
		if reset := resetTime(h, now); !reset.IsZero() {
			when = fmt.Sprintf("It resets at %s (in %s); Kild retries after that", reset.UTC().Format(time.RFC3339), reset.Sub(now).Round(time.Second))
		}
		return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf(
			"%s: GitHub's rate limit is used up (%d: %s). %s. To use fewer calls, let webhooks reach Kild so polling can run less often%s", what, status, msg, when, tail))
	case status == http.StatusUnauthorized:
		return connect.NewError(connect.CodeUnauthenticated, fmt.Errorf(
			"%s: GitHub did not accept Kild's credentials (401: %s). Why: the App ID or client ID and the private key do not match, the key was deleted, or this machine's clock is off by more than a minute (App tokens are time-limited). "+
				"Fix: compare appId, clientId and privateKey with %s (generate a new private key there if needed) and sync the clock (for example `timedatectl set-ntp true`)%s",
			what, msg, appSettings(c), tail))
	case status == http.StatusForbidden && strings.Contains(lower, "suspended"):
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"%s: the GitHub App's installation is suspended (403: %s). Fix: an owner of the account unsuspends it under Settings → GitHub Apps (%s/settings/installations, or the organization's settings)%s",
			what, msg, c.WebURL, tail))
	case status == http.StatusForbidden:
		perm := h.Get("X-Accepted-GitHub-Permissions")
		if perm == "" {
			perm = r.perm
		}
		why := "the GitHub App lacks a permission this needs"
		if perm != "" {
			why = fmt.Sprintf("the GitHub App lacks the %q permission", perm)
		}
		return connect.NewError(connect.CodePermissionDenied, fmt.Errorf(
			"%s: GitHub refused (403: %s). Why: %s, or the installation has not accepted it yet. Fix: grant it at %s/permissions, then accept the new permissions on the installation (%s/settings/installations)%s",
			what, msg, why, appSettings(c), c.WebURL, tail))
	case status == http.StatusNotFound:
		return connect.NewError(connect.CodeNotFound, fmt.Errorf(
			"%s: not found on GitHub (404: %s). Why: it does not exist, or the GitHub App cannot see it (GitHub answers 404 for private repositories it is not installed on). Fix: check the name, and install the App on the repository at %s%s",
			what, msg, installURL(c), tail))
	case status == http.StatusConflict:
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s: GitHub reports a conflict (409: %s). An empty repository needs a first commit before Kild can use it%s", what, msg, tail))
	case status == http.StatusUnprocessableEntity || status == http.StatusBadRequest:
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s: GitHub rejected the request (%d: %s)%s", what, status, msg, tail))
	case status >= 500:
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf(
			"%s: GitHub is having trouble (%d: %s). Retry in a few minutes; see https://www.githubstatus.com (or your GitHub Enterprise Server's status)%s", what, status, msg, tail))
	}
	return connect.NewError(connect.CodeUnknown, fmt.Errorf("%s: GitHub answered %d: %s%s", what, status, msg, tail))
}

// resetTime reads when a rate limit lifts: Retry-After seconds, else X-RateLimit-Reset epoch seconds.
func resetTime(h http.Header, now time.Time) time.Time {
	if s, err := strconv.Atoi(strings.TrimSpace(h.Get("Retry-After"))); err == nil {
		return now.Add(time.Duration(s) * time.Second)
	}
	if s, err := strconv.ParseInt(strings.TrimSpace(h.Get("X-RateLimit-Reset")), 10, 64); err == nil {
		return time.Unix(s, 0)
	}
	return time.Time{}
}

// paginate follows Link rel="next" up to maxPages, decoding each page into a T.
func paginate[T any](st *state, r call, send func(call) (*resp, error), each func(*T) bool) error {
	sep := "?"
	if strings.Contains(r.path, "?") {
		sep = "&"
	}
	r.path += sep + "per_page=" + strconv.Itoa(st.cfg.PerPage)
	for i := 0; r.path != ""; i++ {
		if i >= st.cfg.MaxPages {
			st.log.Warn("stopped paginating at maxPages; raise it in the g/github instance to read more", "what", r.what, "maxPages", st.cfg.MaxPages)
			return nil
		}
		var page T
		r.out = &page
		rs, err := send(r)
		if err != nil {
			return err
		}
		if !each(&page) {
			return nil
		}
		r.path = nextLink(rs.header.Get("Link"))
	}
	return nil
}

var linkRe = regexp.MustCompile(`<([^>]+)>\s*;\s*rel="([^"]+)"`)

func nextLink(h string) string {
	for _, m := range linkRe.FindAllStringSubmatch(h, -1) {
		if m[2] == "next" {
			return m[1]
		}
	}
	return ""
}

// ---- repositories ----

type repoRef struct{ owner, name string }

func (r repoRef) full() string { return r.owner + "/" + r.name }

func (r repoRef) path(suffix string) string {
	return "/repos/" + url.PathEscape(r.owner) + "/" + url.PathEscape(r.name) + suffix
}

var (
	ownerRe = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?$`)
	nameRe  = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

// parseRepo accepts owner/name, github.com/owner/name, https://host/owner/name(.git),
// git@host:owner/name.git and ssh://git@host/owner/name.git.
func parseRepo(s string) (repoRef, error) {
	in := s
	s = strings.TrimSpace(s)
	if i := strings.Index(s, "://"); i >= 0 {
		if u, err := url.Parse(s); err == nil {
			s = u.Host + u.Path
		}
	} else if at := strings.Index(s, "@"); at >= 0 && strings.Contains(s[at:], ":") {
		s = strings.Replace(s[at+1:], ":", "/", 1) // git@github.com:owner/name.git
	}
	s = strings.TrimSuffix(strings.TrimSuffix(strings.Trim(s, "/"), ".git"), "/")
	parts := strings.Split(s, "/")
	if len(parts) >= 2 {
		o, n := parts[len(parts)-2], parts[len(parts)-1]
		if (len(parts) == 2 || len(parts) == 3) && ownerRe.MatchString(o) && nameRe.MatchString(n) && n != "." && n != ".." {
			return repoRef{owner: o, name: n}, nil
		}
	}
	return repoRef{}, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(
		"%q is not a GitHub repository. Write it as owner/name (for example acme/web), github.com/owner/name, or a clone URL such as https://github.com/acme/web.git", in))
}
