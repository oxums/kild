// Package forge is what g/gitlab and g/gitea share: a JSON REST client that
// turns forge errors into what/why/fix messages, Link-header pagination,
// repository parsing, CI aggregation (D17) and the poll cursor.
package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	"github.com/lu2000luk/kild/sdk/go/schema"
)

// CommentMarker finds Kild's own PR/MR comment again. Changing it orphans existing comments.
const CommentMarker = "<!-- kild:pr-comment -->"

// Decode reads a config over the schema's defaults.
func Decode[T any](instanceSchema []byte, raw json.RawMessage) (T, error) {
	var c T
	sch, err := schema.Compile(instanceSchema)
	if err != nil {
		return c, err
	}
	def, _ := json.Marshal(sch.Defaults())
	if err := json.Unmarshal(def, &c); err != nil {
		return c, err
	}
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &c); err != nil {
			return c, fmt.Errorf("decode config: %w", err)
		}
	}
	return c, nil
}

// Client talks to one forge's REST API.
type Client struct {
	Name     string // "GitLab", "Gitea"
	API      string // base URL without a trailing slash
	Auth     func(h http.Header)
	HC       *http.Client
	Log      *slog.Logger
	MaxBytes int64
	PerPage  int
	MaxPages int
	// TokenHelp is the fix for a refused token: where to make a new one and which scopes it needs.
	TokenHelp string
	// PageParam is the page-size query parameter ("per_page" on GitLab, "limit" on Gitea).
	PageParam string
	Now       func() time.Time
}

// NewHTTP is an HTTP client with a timeout and its own transport. It follows no redirect to another host: Go would
// send GitLab's PRIVATE-TOKEN there.
func NewHTTP(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: http.DefaultTransport.(*http.Transport).Clone(), CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if from := via[0].URL; r.URL.Host != from.Host && (r.URL.Hostname() != from.Hostname() || r.URL.Scheme != "https") {
			return fmt.Errorf("it sends Kild on to %s, and the token goes to no other host. Set the instance's URL to that address if it is the same forge", r.URL.Host)
		}
		if len(via) >= 10 {
			return errors.New("it sends Kild in a circle")
		}
		return nil
	}}
}

// Call is one request.
type Call struct {
	Method, Path string // Path below API, or an absolute URL under it (pagination links)
	Body         any
	Out          any
	ETag         string // If-None-Match
	What         string // for error messages: "list pipelines of acme/web"
}

// Resp is the answer's status and headers.
type Resp struct {
	Status int
	Header http.Header
}

// Do sends a call. The response is nil when the request was never answered.
func (c *Client) Do(ctx context.Context, r Call) (*Resp, error) {
	u := r.Path
	if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
		if !strings.HasPrefix(u, c.API+"/") { // never send a token to another host
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("%s: %s sent a link outside %s (%s); refusing to follow it", r.What, c.Name, c.API, u))
		}
	} else {
		u = c.API + u
	}
	var body io.Reader
	if r.Body != nil {
		b, err := json.Marshal(r.Body)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		body = bytes.NewReader(b)
	}
	hr, err := http.NewRequestWithContext(ctx, r.Method, u, body)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s: bad request URL %q: %w. Check the instance's URL setting", r.What, u, err))
	}
	hr.Header.Set("Accept", "application/json")
	hr.Header.Set("User-Agent", "kild")
	if c.Auth != nil {
		c.Auth(hr.Header)
	}
	if body != nil {
		hr.Header.Set("Content-Type", "application/json")
	}
	if r.ETag != "" {
		hr.Header.Set("If-None-Match", r.ETag)
	}
	res, err := c.HC.Do(hr)
	if err != nil {
		if ctx.Err() != nil {
			return nil, connect.NewError(connect.CodeOf(ctx.Err()), fmt.Errorf("%s: %w", r.What, ctx.Err()))
		}
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf(
			"%s: could not reach %s at %s (%v). Check that this machine reaches it (internet access, VPN, DNS), that the URL setting is right, and raise requestTimeoutSeconds if %s is slow",
			r.What, c.Name, c.API, err, c.Name))
	}
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(res.Body, c.MaxBytes+1))
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("%s: reading %s's answer failed: %w. Retry; raise requestTimeoutSeconds if it keeps happening", r.What, c.Name, err))
	}
	if int64(len(data)) > c.MaxBytes {
		return nil, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("%s: %s's answer is larger than %d MB. Raise maxResponseMegabytes in the instance", r.What, c.Name, c.MaxBytes>>20))
	}
	out := &Resp{Status: res.StatusCode, Header: res.Header}
	switch {
	case res.StatusCode == http.StatusNotModified:
		return out, nil
	case res.StatusCode >= 200 && res.StatusCode < 300:
		if r.Out != nil && len(bytes.TrimSpace(data)) > 0 {
			if err := json.Unmarshal(data, r.Out); err != nil {
				return out, connect.NewError(connect.CodeInternal, fmt.Errorf("%s: %s answered with JSON Kild cannot read (%v). Does the URL setting point at %s itself?", r.What, c.Name, err, c.Name))
			}
		}
		return out, nil
	}
	return out, c.apiError(r, res.StatusCode, res.Header, data)
}

// apiError turns an error answer into a connect error that says what
// happened, why, and how to fix it.
func (c *Client) apiError(r Call, status int, h http.Header, data []byte) error {
	var e struct {
		Message any    `json:"message"`
		Error   string `json:"error"`
	}
	_ = json.Unmarshal(data, &e) // not every error body is JSON
	msg := ""
	switch m := e.Message.(type) {
	case string:
		msg = m
	case nil:
	default:
		b, _ := json.Marshal(m)
		msg = string(b)
	}
	if msg == "" {
		msg = e.Error
	}
	if msg == "" {
		msg = http.StatusText(status)
	}
	what := r.What
	if what == "" {
		what = r.Method + " " + r.Path
	}
	switch {
	case status == http.StatusTooManyRequests:
		when := "Wait a minute and retry"
		if s, err := strconv.Atoi(strings.TrimSpace(h.Get("Retry-After"))); err == nil {
			when = fmt.Sprintf("Retry in %ds", s)
		}
		return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf(
			"%s: %s's rate limit is used up (429: %s). %s. Let webhooks reach Kild so polling can run less often (build.poll.interval)", what, c.Name, msg, when))
	case status == http.StatusUnauthorized:
		return connect.NewError(connect.CodeUnauthenticated, fmt.Errorf(
			"%s: %s did not accept Kild's token (401: %s). Why: the token expired, was revoked or is mistyped. Fix: %s", what, c.Name, msg, c.TokenHelp))
	case status == http.StatusForbidden:
		return connect.NewError(connect.CodePermissionDenied, fmt.Errorf(
			"%s: %s refused (403: %s). Why: the token lacks a scope or the account lacks access to this repository. Fix: %s", what, c.Name, msg, c.TokenHelp))
	case status == http.StatusNotFound:
		return connect.NewError(connect.CodeNotFound, fmt.Errorf(
			"%s: not found on %s (404: %s). Why: it does not exist, or the token's account cannot see it (forges answer 404 for private repositories you can't read). Fix: check the name and give the token's account access",
			what, c.Name, msg))
	case status == http.StatusConflict:
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s: %s reports a conflict (409: %s)", what, c.Name, msg))
	case status == http.StatusUnprocessableEntity || status == http.StatusBadRequest:
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s: %s rejected the request (%d: %s)", what, c.Name, status, msg))
	case status >= 500:
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("%s: %s is having trouble (%d: %s). Retry in a few minutes", what, c.Name, status, msg))
	}
	return connect.NewError(connect.CodeUnknown, fmt.Errorf("%s: %s answered %d: %s", what, c.Name, status, msg))
}

// Paginate follows Link rel="next" up to MaxPages, decoding each page into a T.
func Paginate[T any](ctx context.Context, c *Client, r Call, each func(*T) bool) error {
	sep := "?"
	if strings.Contains(r.Path, "?") {
		sep = "&"
	}
	r.Path += sep + c.PageParam + "=" + strconv.Itoa(c.PerPage)
	for i := 0; r.Path != ""; i++ {
		if i >= c.MaxPages {
			c.Log.Warn("stopped paginating at maxPages; raise it in the instance to read more", "what", r.What, "maxPages", c.MaxPages)
			return nil
		}
		var page T
		r.Out = &page
		rs, err := c.Do(ctx, r)
		if err != nil {
			return err
		}
		if !each(&page) {
			return nil
		}
		r.Path = NextLink(rs.Header.Get("Link"))
	}
	return nil
}

var linkRe = regexp.MustCompile(`<([^>]+)>\s*;\s*rel="([^"]+)"`)

// NextLink reads rel="next" from a Link header.
func NextLink(h string) string {
	for _, m := range linkRe.FindAllStringSubmatch(h, -1) {
		if m[2] == "next" {
			return m[1]
		}
	}
	return ""
}

var segRe = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9_.-]*$`)

// ParseRepo accepts group/name (nested groups allowed), host/group/name,
// https://host/group/name(.git), git@host:group/name.git and
// ssh://git@host/group/name.git. A host other than host is refused, so a
// provider never claims another forge's repository.
func ParseRepo(s, host, forge string) (string, error) {
	in := s
	s = strings.TrimSpace(s)
	gotHost := ""
	if i := strings.Index(s, "://"); i >= 0 {
		u, err := url.Parse(s)
		if err == nil {
			gotHost, s = u.Hostname(), u.Path
		}
	} else if at := strings.Index(s, "@"); at >= 0 && strings.Contains(s[at:], ":") {
		rest := s[at+1:]
		gotHost, s, _ = strings.Cut(rest, ":")
	} else if first, rest, ok := strings.Cut(s, "/"); ok && strings.Contains(first, ".") && strings.Count(s, "/") >= 2 {
		gotHost, s = first, rest
	}
	if gotHost != "" && host != "" && !strings.EqualFold(gotHost, host) {
		return "", connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%q is on %s, not on this %s instance (%s)", in, gotHost, forge, host))
	}
	s = strings.TrimSuffix(strings.Trim(s, "/"), ".git")
	parts := strings.Split(s, "/")
	ok := len(parts) >= 2 && len(parts) <= 20
	for _, p := range parts {
		ok = ok && segRe.MatchString(p) && p != "." && p != ".."
	}
	if !ok {
		return "", connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(
			"%q is not a %s repository. Write it as owner/name (for example acme/web), or paste its clone URL such as https://%s/acme/web.git", in, forge, cmpOr(host, "git.example.com")))
	}
	return strings.Join(parts, "/"), nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// HostOf is the host name of a URL ("" when it has none).
func HostOf(u string) string {
	p, err := url.Parse(u)
	if err != nil {
		return ""
	}
	return p.Hostname()
}

// EscapePath escapes each segment of a slash path.
func EscapePath(p string) string {
	parts := strings.Split(p, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/")
}

// Branch turns "main", "refs/heads/main" into "main"; tags keep "refs/tags/".
func Branch(ref string) string {
	ref = strings.TrimSpace(ref)
	return strings.TrimPrefix(ref, "refs/heads/")
}

// Aggregate combines checks (D17): failure beats pending beats success;
// checks that do not count leave NONE. A name in only that has not
// reported yet is pending. own is Kild's own status prefix, never CI.
func Aggregate(checks []*sourcev1.Check, only []string, own string) (sourcev1.CIState, []*sourcev1.Check) {
	keep := func(name string) bool { return len(only) == 0 || slices.Contains(only, name) }
	seen := map[string]bool{}
	out := []*sourcev1.Check{}
	for _, c := range checks {
		if c.Name == own || strings.HasPrefix(c.Name, own+"/") || !keep(c.Name) || seen[c.Name] {
			continue
		}
		seen[c.Name] = true
		out = append(out, c)
	}
	for _, name := range only {
		if !seen[name] {
			out = append(out, &sourcev1.Check{Name: name, State: sourcev1.CIState_CI_STATE_PENDING})
		}
	}
	has := map[sourcev1.CIState]bool{}
	for _, c := range out {
		has[c.State] = true
	}
	for _, s := range []sourcev1.CIState{sourcev1.CIState_CI_STATE_FAILURE, sourcev1.CIState_CI_STATE_PENDING, sourcev1.CIState_CI_STATE_SUCCESS} {
		if has[s] {
			return s, out
		}
	}
	return sourcev1.CIState_CI_STATE_NONE, out
}

// Truncate cuts s to n runes with an ellipsis.
func Truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// Cursor is the opaque Poll cursor: each ref's last head and ETag, and the
// repository's default branch.
type Cursor struct {
	Refs          map[string]Ref `json:"refs"`
	DefaultBranch string         `json:"defaultBranch,omitempty"`
}

// Ref is one polled ref.
type Ref struct {
	SHA  string `json:"sha,omitempty"` // empty: the ref did not exist
	ETag string `json:"etag,omitempty"`
}

// ReadCursor decodes a cursor; first is true for an empty or unreadable one.
func ReadCursor(raw []byte, log *slog.Logger) (cur Cursor, first bool) {
	first = len(raw) == 0
	if !first {
		if err := json.Unmarshal(raw, &cur); err != nil {
			log.Warn("unreadable poll cursor; starting over without events", "err", err)
			first, cur = true, Cursor{}
		}
	}
	if cur.Refs == nil {
		cur.Refs = map[string]Ref{}
	}
	return cur, first
}

// FullRef turns "main" or "refs/heads/main" into "refs/heads/main".
func FullRef(ref string) string {
	ref = strings.TrimSpace(ref)
	if strings.HasPrefix(ref, "refs/") {
		return ref
	}
	return "refs/heads/" + ref
}

// Tester backs "Test connection": named steps, the first failure ends it.
type Tester struct {
	Res *componentv1.TestConfigResponse
}

// NewTester starts a passing result.
func NewTester() *Tester { return &Tester{Res: &componentv1.TestConfigResponse{Ok: true}} }

// Step runs one step and records it; false when it failed.
func (t *Tester) Step(name string, run func() (string, error)) bool {
	start := time.Now()
	msg, err := run()
	ts := &componentv1.TestStep{Name: name, Ok: err == nil, Message: msg, DurationMs: time.Since(start).Milliseconds()}
	if err != nil {
		ts.Message = ConnectMessage(err)
		t.Res.Ok, t.Res.Message = false, name+": "+ts.Message
	}
	t.Res.Steps = append(t.Res.Steps, ts)
	return err == nil
}

// ConnectMessage is an error's text without connect's "code: " prefix.
func ConnectMessage(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}
