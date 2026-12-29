package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/vars"
	livev1 "github.com/lu2000luk/kild/gen/kild/live/v1"
)

// Filtered log streams and log sharing to paste services. Uploads go through
// the server so provider keys never reach the browser and CORS does not apply.

var (
	setStreamHeartbeat = config.NewDuration("logs.stream.heartbeat", 15*time.Second,
		config.Desc("Log stream heartbeat", "A filtered log stream sends a comment this often so proxies keep it open."),
		config.Range(1000, 300_000), config.UnitOf("ms"), config.IsAdvanced())
	setStreamWrite = config.NewDuration("logs.stream.write_timeout", 10*time.Second,
		config.Desc("Log stream write timeout", "A filtered log stream whose client takes longer than this to accept a write is closed."),
		config.Range(1000, 300_000), config.UnitOf("ms"), config.IsAdvanced())

	setShareProviders = config.NewString("logs.share.providers", "paste.rs,pastebin,shockbin",
		config.Desc("Log share services", "Paste services offered for sharing logs, in menu order (comma-separated: paste.rs, pastebin, shockbin). Empty turns sharing off."))
	setShareTimeout = config.NewDuration("logs.share.timeout", 20*time.Second,
		config.Desc("Log upload timeout", "How long an upload to a paste service may take."),
		config.Range(1000, 300_000), config.UnitOf("ms"), config.IsAdvanced())
	setShareRateCount = config.NewInt("logs.share.rate.count", 10,
		config.Desc("Log uploads per user", "Uploads one user may make within the window (paste services rate limit the server's address)."),
		config.Range(0, 10_000))
	setShareRateWindow = config.NewDuration("logs.share.rate.window", 10*time.Minute,
		config.Desc("Log upload window", "The window for logs.share.rate.count."),
		config.Range(1000, 24*3_600_000), config.UnitOf("ms"))
	setRedactPatterns = config.NewString("logs.share.redact.patterns", "",
		config.Desc("Extra redaction patterns", "Regular expressions (RE2, one per line) masked in logs, errors and notifications, and when logs are shared with redaction on, on top of the built-in token patterns."),
		config.CheckedBy(func(v string) error { _, err := redactPatterns(v); return err }), config.IsAdvanced())
	setRedactMinLen = config.NewInt("logs.share.redact.min_length", 4,
		config.Desc("Shortest secret value masked", "Secret variable values shorter than this are not masked (masking 1 would mangle the log), and true and false never are. Of a value over several lines, such as a private key, each line of at least four times this length is masked on its own too."),
		config.Range(1, 256), config.IsAdvanced())
	setRedactMask = config.NewString("logs.share.redact.mask", "[REDACTED]",
		config.Desc("Redaction mask", "Text that replaces a masked secret."), config.IsAdvanced())

	setPasteRsURL = config.NewString("logs.share.paste_rs.url", "https://paste.rs/",
		config.Desc("paste.rs address", "Upload endpoint of paste.rs (POST, raw body; answers the paste's URL)."), config.IsAdvanced())
	setPasteRsMax = config.NewInt("logs.share.paste_rs.max_bytes", 1_000_000,
		config.Desc("paste.rs size limit", "Largest upload sent to paste.rs. The service truncates past its own limit (answering 206)."),
		config.Range(1, 100_000_000), config.UnitOf("bytes"), config.IsAdvanced())
	setPastebinURL = config.NewString("logs.share.pastebin.url", "https://pastebin.com/api/api_post.php",
		config.Desc("Pastebin address", "Pastebin's api_post.php endpoint."), config.IsAdvanced())
	setPastebinKey = config.NewString("logs.share.pastebin.dev_key", "",
		config.Desc("Pastebin developer key", "api_dev_key from pastebin.com/doc_api (sign in to Pastebin to see it). Uploading to Pastebin is off until it is set."),
		config.IsSecret())
	setPastebinExpiry = config.NewEnum("logs.share.pastebin.expiry", "1W", []string{"N", "10M", "1H", "1D", "1W", "2W", "1M", "6M", "1Y"},
		config.Desc("Pastebin expiry", "When pastes uploaded to Pastebin expire (N: never)."))
	setPastebinPrivacy = config.NewEnum("logs.share.pastebin.visibility", "unlisted", []string{"unlisted", "public"},
		config.Desc("Pastebin visibility", "Unlisted pastes are reachable only by their link."))
	setPastebinMax = config.NewInt("logs.share.pastebin.max_bytes", 512_000,
		config.Desc("Pastebin size limit", "Largest upload sent to Pastebin (free accounts: 512 KB)."),
		config.Range(1, 100_000_000), config.UnitOf("bytes"), config.IsAdvanced())
	setShockbinURL = config.NewString("logs.share.shockbin.url", "https://paste.shockbyte.com/",
		config.Desc("shockbin address", "Address of a Hastebin server (Shockbyte's paste by default). Kild posts to <address>documents and links <address><key>; any Hastebin can be used."), config.IsAdvanced())
	setShockbinMax = config.NewInt("logs.share.shockbin.max_bytes", 1_000_000,
		config.Desc("shockbin size limit", "Largest upload sent to shockbin."),
		config.Range(1, 100_000_000), config.UnitOf("bytes"), config.IsAdvanced())
)

// ---- providers ----

type shareProvider struct {
	ID, Name string
	url      config.StringSetting // where it uploads, named in errors
	maxBytes config.IntSetting
	// expiry says how long the paste lives, for the confirmation.
	expiry func(*config.Resolver) string
	// disabled gives the reason it cannot be used now ("" = usable).
	disabled func(*config.Resolver) string
	upload   func(ctx context.Context, c *http.Client, cfg *config.Resolver, text, title string) (link string, truncated bool, err error)
}

var pastebinExpiryText = map[string]string{"N": "Never", "10M": "10 minutes", "1H": "1 hour", "1D": "1 day", "1W": "1 week", "2W": "2 weeks", "1M": "1 month", "6M": "6 months", "1Y": "1 year"}

var shareProviders = []*shareProvider{
	{ID: "paste.rs", Name: "paste.rs", url: setPasteRsURL, maxBytes: setPasteRsMax,
		expiry: func(*config.Resolver) string { return "Kept until deleted (paste.rs has no expiry)" },
		upload: func(ctx context.Context, c *http.Client, cfg *config.Resolver, text, _ string) (string, bool, error) {
			status, body, err := shareDo(ctx, c, http.MethodPost, setPasteRsURL.Get(cfg, config.Instance), "text/plain; charset=utf-8", strings.NewReader(text))
			if err != nil {
				return "", false, err
			}
			if status != http.StatusCreated && status != http.StatusPartialContent {
				return "", false, refused("paste.rs", status, body)
			}
			link, err := firstURL(body, setPasteRsURL.Get(cfg, config.Instance))
			return link, status == http.StatusPartialContent, err
		}},
	{ID: "pastebin", Name: "Pastebin", url: setPastebinURL, maxBytes: setPastebinMax,
		expiry: func(cfg *config.Resolver) string {
			return pastebinExpiryText[setPastebinExpiry.Get(cfg, config.Instance)]
		},
		disabled: func(cfg *config.Resolver) string {
			if setPastebinKey.Reveal(cfg, config.Instance) == "" {
				return "Needs a Pastebin developer key (setting logs.share.pastebin.dev_key)."
			}
			return ""
		},
		upload: func(ctx context.Context, c *http.Client, cfg *config.Resolver, text, title string) (string, bool, error) {
			private := "1"
			if setPastebinPrivacy.Get(cfg, config.Instance) == "public" {
				private = "0"
			}
			form := url.Values{
				"api_dev_key": {setPastebinKey.Reveal(cfg, config.Instance)}, "api_option": {"paste"}, "api_paste_code": {text},
				"api_paste_private": {private}, "api_paste_expire_date": {setPastebinExpiry.Get(cfg, config.Instance)}, "api_paste_name": {title},
			}
			status, body, err := shareDo(ctx, c, http.MethodPost, setPastebinURL.Get(cfg, config.Instance), "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
			if err != nil {
				return "", false, err
			}
			if b := strings.TrimSpace(string(body)); status != http.StatusOK || strings.HasPrefix(b, "Bad API request") {
				return "", false, refused("Pastebin", status, body)
			}
			link, err := firstURL(body, "")
			return link, false, err
		}},
	{ID: "shockbin", Name: "shockbin", url: setShockbinURL, maxBytes: setShockbinMax,
		expiry: func(*config.Resolver) string { return "Kept until deleted (shockbin has no expiry)" },
		upload: func(ctx context.Context, c *http.Client, cfg *config.Resolver, text, _ string) (string, bool, error) {
			base := strings.TrimRight(setShockbinURL.Get(cfg, config.Instance), "/") + "/"
			status, body, err := shareDo(ctx, c, http.MethodPost, base+"documents", "text/plain; charset=utf-8", strings.NewReader(text))
			if err != nil {
				return "", false, err
			}
			var doc struct{ Key string }
			if status < 200 || status > 299 || json.Unmarshal(body, &doc) != nil || doc.Key == "" {
				return "", false, refused("shockbin", status, body)
			}
			return base + url.PathEscape(doc.Key), false, nil
		}},
}

func shareDo(ctx context.Context, c *http.Client, method, target, ctype string, body io.Reader) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", ctype)
	req.Header.Set("User-Agent", "kild")
	res, err := c.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = res.Body.Close() }() // read-only body; ReadAll reports read errors
	b, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	return res.StatusCode, b, err
}

var reURL = regexp.MustCompile(`https?://[^\s"'<>]+`)

// firstURL finds the paste's link in a provider's answer: the first http(s)
// URL that is not a deletion link, else a bare paste code joined to base.
func firstURL(body []byte, base string) (string, error) {
	for _, u := range reURL.FindAllString(string(body), -1) {
		if !strings.Contains(strings.ToLower(u), "/delete") {
			return u, nil
		}
	}
	code := strings.TrimSpace(string(body))
	if base != "" && code != "" && !strings.ContainsAny(code, " \t\r\n<>\"'") && len(code) < 200 {
		return strings.TrimRight(base, "/") + "/" + strings.TrimLeft(code, "/"), nil
	}
	return "", fmt.Errorf("the service answered without a link: %s", short(body))
}

var reTitle = regexp.MustCompile(`(?is)<title>\s*(.*?)\s*</title>`)

// refused explains an answer that isn't a paste: an HTML error page shows only
// its title, never the markup.
func refused(name string, status int, body []byte) error {
	why := short(body)
	if m := reTitle.FindSubmatch(body); m != nil {
		why = string(m[1])
	} else if bytes.Contains(bytes.ToLower(body), []byte("<html")) {
		why = http.StatusText(status)
	}
	return fmt.Errorf("%s refused the upload (HTTP %d: %s). The problem is on %s's side: try another service, or try again later. If it keeps failing, %s may have changed how uploads work", name, status, why, name, name)
}

func short(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

// enabledProviders lists the configured providers in order.
func enabledProviders(cfg *config.Resolver) []*shareProvider {
	var out []*shareProvider
	for _, id := range strings.Split(setShareProviders.Get(cfg, config.Instance), ",") {
		id = strings.TrimSpace(id)
		for _, p := range shareProviders {
			if p.ID == id && !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
	}
	return out
}

// ---- redaction ----

// tokenPatterns are common credential shapes. Group 1, when present, is the
// part kept (the "password=" before a value); otherwise the whole match is
// masked. Every log line is held against each of them, so none of them starts
// with a part that matches anything, and those that can start with fixed text.
var tokenPatterns = []*regexp.Regexp{
	regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----`), // first: private_key="-----BEGIN…" is a match for the names below, up to its first space
	regexp.MustCompile(`(?i)(\b(?:bearer|basic)\s+)[A-Za-z0-9._~+/=-]{8,}`),
	// Also as \"password\":\"…\" in a text inside JSON. The last part: a bare "pass" also stands in a test's output (PASS: TestCart), so only before a quote or as in PGPASS=….
	regexp.MustCompile(`(?i)((?:token|secret|passw(?:or)?d|passphrase|pwd|_pw|(?:api|access|private)[_-]?key|authorization|auth|credential)s?(?:\\*["'])?\s*[:=]\s*(?:\\*["'])?|pass=["']?|(?:\b|[_-])pass(?:\\*["'])?\s*[:=]\s*\\*["'])[^\s"'&,;]{4,}`),
	regexp.MustCompile(`(?i)((?:^|[\s"'])--?[\w-]*(?:token|secret|pass|passw(?:or)?d|passphrase|pwd|auth|api-?key|credential)s?(?:\s+|\\*["']\s*,\s*)\\*["']?)[^\s"'<\[({$/\\-][^\s"']{3,}`), // a flag and its value: --requirepass …
	regexp.MustCompile(`eyJ[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}`), // JWT
	regexp.MustCompile(`\b(?:` + strings.Join([]string{
		`gh[pousr]_[A-Za-z0-9]{20,}`, `github_pat_\w{20,}`, `glpat-[\w-]{20,}`, // GitHub, GitLab
		`(?:AKIA|ASIA)[0-9A-Z]{16}\b`,                                       // AWS access key id
		`xox[abprs]-[A-Za-z0-9-]{10,}`,                                      // Slack
		`[rs]k_(?:live|test)_[A-Za-z0-9]{10,}`, `whsec_[A-Za-z0-9+/=]{20,}`, // Stripe
		`sk-[A-Za-z0-9_-]{20,}`,          // OpenAI-style
		`AIza[0-9A-Za-z_-]{30,}`,         // Google API key
		`(?:npm|hf)_[A-Za-z0-9]{30,}`,    // npm, Hugging Face
		`SG\.[\w-]{16,}\.[\w-]{16,}`,     // SendGrid
		`\d{8,10}:[\w-]{35}\b`,           // a Telegram bot
		`kild_[a-z]+_[A-Za-z0-9_-]{16,}`, // Kild tokens
		`kdt_[\w-]{16,}\.[\w-]{16,}`,     // and those of its data API
	}, "|") + `)`),
	regexp.MustCompile(`(://hooks\.slack\.com/\w+/|://(?:\w+\.)?discord(?:app)?\.com/api/webhooks/)[^\s"'<>]+`),
	regexp.MustCompile(`(://)[^\s:/@"'<>\[]{16,}(@)`), // token@ in URLs (groups 1 and 2 kept)
	// user:password@ in URLs, the user may be missing. People forget to escape a password, so it may hold @ and /.
	// shortcut: one that begins like a port and a path (12/…) is taken for them, tell them apart when somebody has one.
	regexp.MustCompile(`(://[^\s:/@]*:)(?:[^\s/"'<>\]]*[^\d\s/"'<>\]][^\s/"'<>\]]*/[^\s"'<>]*|[^\s/"'<>]+|[^\s@/]+)(@)`),
}

// reSecretName marks variables that hold secrets even when not sealed.
var reSecretName = regexp.MustCompile(`(?i)(secret|token|passw|passphrase|pwd|pass($|_)|(^|_)(key|pw|pin)($|_)|api_?key|private|credential|auth|dsn|signing|salt)`)

// reNoSecret is a small number or a plain address, as in TOKEN_EXPIRY=3600 and AUTH_URL=https://example.com.
var reNoSecret = regexp.MustCompile(`^(\d{1,5}|https?://[\w.-]+(:\d+)?/?)$`)

func secretByName(name, value string) bool {
	return reSecretName.MatchString(name) && !reNoSecret.MatchString(strings.TrimSpace(value))
}

// rePlainWord is no secret after "auth:" and the like: the scheme before a token, or a switch.
var rePlainWord = regexp.MustCompile(`(?i)^(bearer|basic|token|digest|true|false|null|none|undefined)[)\]}]*$`)

// redactor masks secret values and token patterns.
type redactor struct {
	values   []string
	patterns []*regexp.Regexp
	mask     string
}

// known masks the secret values alone, and tells how many.
func (r *redactor) known(text string) (string, int) {
	n := 0
	for _, v := range r.values { // longest first, so a value containing another is masked whole
		if c := strings.Count(text, v); c > 0 {
			n += c
			text = strings.ReplaceAll(text, v, r.mask)
		}
	}
	return text, n
}

// redact returns text with secrets masked and how many were.
func (r *redactor) redact(text string) (string, int) {
	text, n := r.known(text)
	for _, re := range r.patterns {
		text = re.ReplaceAllStringFunc(text, func(m string) string {
			sub := re.FindStringSubmatch(m)
			rep := r.mask
			switch len(sub) {
			case 1:
			case 2:
				rep = sub[1] + r.mask
			default:
				rep = sub[1] + r.mask + sub[2]
			}
			if len(sub) == 2 && rePlainWord.MatchString(strings.TrimPrefix(m, sub[1])) {
				return m // "Authorization: Bearer …": the bearer pattern masks the token
			}
			if rep != m { // already masked by a secret value: not counted twice
				n++
			}
			return rep
		})
	}
	return text, n
}

// newRedactor collects the environment's secret values: sealed variables and
// variables whose names look secret, on every resource and shared. doc is
// opened (vars.OpenDocument): sealed values are stored encrypted. more: other
// secrets it uses.
func (s *Server) newRedactor(doc *domain.Document, more ...string) *redactor {
	r := &redactor{mask: setRedactMask.Get(s.cfg, config.Instance), patterns: slices.Clone(tokenPatterns)}
	minLen := setRedactMinLen.Get(s.cfg, config.Instance)
	seen := map[string]bool{}
	add := func(v string) {
		// Without the line end it was pasted with, and as it looks in JSON, in a URL and in Base64.
		plain := strings.TrimSpace(strings.ReplaceAll(v, "\r\n", "\n"))
		if len(plain) < minLen || strings.EqualFold(plain, "true") || strings.EqualFold(plain, "false") {
			return
		}
		quoted, asJSON := strconv.Quote(plain), string(mustJSON(plain)) // the second also writes & < > as \u0026…
		forms := []string{v, plain, quoted[1 : len(quoted)-1], asJSON[1 : len(asJSON)-1], url.QueryEscape(plain), base64.RawStdEncoding.EncodeToString([]byte(plain))}
		// A log has a private key line by line, also one kept in a single line with \n in it.
		// Short lines, such as a bracket, are no secret.
		if lines := strings.Split(strings.ReplaceAll(plain, `\n`, "\n"), "\n"); len(lines) > 1 {
			for _, l := range lines {
				if l = strings.TrimSpace(l); len(l) >= 4*minLen {
					forms = append(forms, l)
				}
			}
		}
		for _, f := range forms {
			if !seen[f] {
				seen[f] = true
				r.values = append(r.values, f)
			}
		}
	}
	of := func(m map[string]domain.Variable) {
		for name, v := range m {
			if vars.IsSealed(v) || secretByName(name, v.Value) {
				add(v.Value)
			}
		}
	}
	for _, v := range more {
		add(v)
	}
	if doc != nil {
		for _, res := range doc.Resources {
			of(res.Variables)
		}
		of(doc.SharedVariables)
	}
	sort.Slice(r.values, func(i, j int) bool { return len(r.values[i]) > len(r.values[j]) })
	extra, _ := redactPatterns(setRedactPatterns.Get(s.cfg, config.Instance)) // a wrong one is refused when it is set
	r.patterns = append(r.patterns, extra...)
	return r
}

// redactPatterns reads logs.share.redact.patterns.
func redactPatterns(v string) ([]*regexp.Regexp, error) {
	var out []*regexp.Regexp
	for _, line := range strings.Split(v, "\n") {
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		re, err := regexp.Compile(line)
		if err != nil {
			return nil, fmt.Errorf("%q is not a regular expression: %w (write one per line, in RE2 syntax: no backreferences or lookaround)", line, err)
		}
		out = append(out, re)
	}
	return out, nil
}

// ---- rate limit ----

// shareLimiter is a per-user sliding window over recent uploads.
type shareLimiter struct {
	mu   sync.Mutex
	hits map[string][]time.Time
}

// take records an upload for user, or says how long to wait.
func (l *shareLimiter) take(user string, max int, window time.Duration, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.hits == nil {
		l.hits = map[string][]time.Time{}
	}
	h := l.hits[user]
	i := 0
	for i < len(h) && now.Sub(h[i]) >= window {
		i++
	}
	h = h[i:]
	if len(h) >= max {
		l.hits[user] = h
		return window - now.Sub(h[0])
	}
	l.hits[user] = append(h, now)
	return 0
}

var logShareLimit shareLimiter

// ---- operations ----

type ShareProviderView struct {
	ID       string `json:"id" doc:"Pass as provider when sharing."`
	Name     string `json:"name"`
	Enabled  bool   `json:"enabled"`
	Reason   string `json:"reason,omitempty" doc:"Why it is disabled."`
	Expiry   string `json:"expiry" doc:"How long an uploaded paste lives, in words."`
	MaxBytes int    `json:"maxBytes" doc:"Largest upload accepted."`
}

type LogShareResult struct {
	URL        string `json:"url,omitempty" doc:"The paste's address. Absent for a dry run."`
	Provider   string `json:"provider"`
	Lines      int    `json:"lines" doc:"Lines sent."`
	Bytes      int    `json:"bytes" doc:"Bytes sent, after redaction."`
	Redactions int    `json:"redactions" doc:"Secrets masked."`
	Expiry     string `json:"expiry"`
	Truncated  bool   `json:"truncated,omitempty" doc:"The service kept only part of the upload."`
}

func (s *Server) registerLogs() {
	tags := []string{"Observability"}
	s.mux.HandleFunc("GET /v1/resources/{id}/logs/stream", s.serveLogStream)
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "resource-logs-stream", Method: http.MethodGet, Path: "/v1/resources/{id}/logs/stream", Tags: tags,
		Summary: "A resource's log lines as a filtered HTTP stream",
		Description: "First the newest `limit` kept lines that match (default logs.backfill.lines), then live lines as they arrive, each with its detected level. " +
			"Takes the same filters as GET /v1/resources/{id}/logs. `Accept: application/x-ndjson`: one JSON line per log line. " +
			"Default `text/event-stream`: `event: log` with the line as JSON data and its seq as id; resume with Last-Event-ID or fromSeq. " +
			"A comment is sent every logs.stream.heartbeat. The stream ends with `event: resync` if the server dropped lines for a slow reader. " +
			"A line that started with a [kild:…] marker has it in `marker` (e.g. `step`, `red`, `estimated_wait:30`) and the text without it; the raw line is `[kild:<marker>] <text>`.",
		Parameters: []*huma.Param{
			{Name: "id", In: "path", Required: true, Schema: &huma.Schema{Type: "string"}},
			{Name: "fromSeq", In: "query", Description: "Only lines after this log seq.", Schema: &huma.Schema{Type: "integer"}},
			{Name: "limit", In: "query", Description: "Kept lines sent first (newest kept). 0 = none.", Schema: &huma.Schema{Type: "integer"}},
			{Name: "q", In: "query", Description: "Only lines containing this text (or matching it, with regex).", Schema: &huma.Schema{Type: "string"}},
			{Name: "regex", In: "query", Description: "Treat q as a regular expression (RE2).", Schema: &huma.Schema{Type: "boolean"}},
			{Name: "case", In: "query", Description: "Match q case-sensitively.", Schema: &huma.Schema{Type: "boolean"}},
			{Name: "levels", In: "query", Description: "Only these levels: error, warn, info, debug.", Schema: &huma.Schema{Type: "array", Items: &huma.Schema{Type: "string"}}},
			{Name: "since", In: "query", Description: "At or after this time (RFC 3339 or epoch ms).", Schema: &huma.Schema{Type: "string"}},
			{Name: "until", In: "query", Description: "Before this time (RFC 3339 or epoch ms).", Schema: &huma.Schema{Type: "string"}},
			{Name: "deploymentId", In: "query", Description: "Only lines of this deployment.", Schema: &huma.Schema{Type: "string"}},
			{Name: "streams", In: "query", Description: "Only these streams: stdout, stderr, build, system.", Schema: &huma.Schema{Type: "array", Items: &huma.Schema{Type: "string"}}},
		},
		Responses: map[string]*huma.Response{"200": {Description: "A stream", Content: map[string]*huma.MediaType{
			"text/event-stream": {Schema: &huma.Schema{Type: "string"}}, "application/x-ndjson": {Schema: &huma.Schema{Type: "string"}}}},
			"401": {Description: "Not signed in"}, "404": {Description: "No such resource"}, "422": {Description: "Invalid filter"}}})

	huma.Register(s.api, huma.Operation{OperationID: "log-share-providers", Method: http.MethodGet, Path: "/v1/logs/share/providers", Tags: tags,
		Summary: "Paste services logs can be shared to", Description: "In menu order (logs.share.providers). Disabled ones say why."},
		func(ctx context.Context, _ *empty) (*struct{ Body []ShareProviderView }, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			out := []ShareProviderView{}
			for _, p := range enabledProviders(s.cfg) {
				v := ShareProviderView{ID: p.ID, Name: p.Name, Enabled: true, Expiry: p.expiry(s.cfg), MaxBytes: p.maxBytes.Get(s.cfg, config.Instance)}
				if p.disabled != nil {
					if v.Reason = p.disabled(s.cfg); v.Reason != "" {
						v.Enabled = false
					}
				}
				out = append(out, v)
			}
			return &struct{ Body []ShareProviderView }{out}, nil
		})

	type shareIn struct {
		ID   string `path:"id"`
		Body struct {
			Provider string `json:"provider" doc:"A provider id from GET /v1/logs/share/providers."`
			Text     string `json:"text" maxLength:"100000000" doc:"The log text to upload (the lines the user sees, one per line)."`
			Title    string `json:"title,omitempty" maxLength:"200" doc:"Paste title, where the service has one."`
			Redact   *bool  `json:"redact,omitempty" doc:"Mask the environment's secret variable values and common token patterns first. Default true."`
			DryRun   bool   `json:"dryRun,omitempty" doc:"Only report what would be sent (lines, bytes, secrets masked); uploads nothing and is not rate limited."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "share-resource-logs", Method: http.MethodPost, Path: "/v1/resources/{id}/logs/share", Tags: tags,
		Summary: "Upload log text to a paste service",
		Description: "Publishes the text to a third-party paste service and returns its URL: anyone with the link can read it. " +
			"Redaction is on unless redact is false. Rate limited per user (logs.share.rate.*), answering 429 with Retry-After. " +
			"A text over the provider's max_bytes answers 413; a provider failure answers 502."},
		func(ctx context.Context, in *shareIn) (*struct{ Body LogShareResult }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			_, _, head, _, err := s.resource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			var prov *shareProvider
			for _, x := range enabledProviders(s.cfg) {
				if x.ID == in.Body.Provider {
					prov = x
				}
			}
			if prov == nil {
				return nil, problem(http.StatusUnprocessableEntity, "unknown_provider", "Unknown paste service", fmt.Sprintf("%q is not offered (logs.share.providers).", in.Body.Provider))
			}
			if prov.disabled != nil {
				if why := prov.disabled(s.cfg); why != "" {
					return nil, problem(http.StatusConflict, "provider_disabled", prov.Name+" is not set up", why)
				}
			}
			text := in.Body.Text
			out := LogShareResult{Provider: prov.ID, Expiry: prov.expiry(s.cfg)}
			if in.Body.Redact == nil || *in.Body.Redact {
				text, out.Redactions = s.newRedactor(vars.OpenDocument(ctx, vars.NewOpener(s.st.Sealer(), s.st, head.EnvironmentID), head.Document)).redact(text)
			}
			out.Bytes = len(text)
			if text != "" {
				out.Lines = strings.Count(strings.TrimRight(text, "\n"), "\n") + 1
			}
			if max := prov.maxBytes.Get(s.cfg, config.Instance); out.Bytes > max {
				return nil, problem(http.StatusRequestEntityTooLarge, "too_large", "Too large for "+prov.Name,
					fmt.Sprintf("%d bytes; %s takes at most %d. Narrow the filters and try again.", out.Bytes, prov.Name, max))
			}
			if in.Body.DryRun {
				return &struct{ Body LogShareResult }{out}, nil
			}
			if text == "" {
				return nil, problem(http.StatusUnprocessableEntity, "empty", "Nothing to share", "No lines to upload.")
			}
			if wait := logShareLimit.take(p.UserID(), setShareRateCount.Get(s.cfg, config.Instance), setShareRateWindow.Get(s.cfg, config.Instance), time.Now()); wait > 0 {
				return nil, s.fail(&auth.RateLimitError{RetryAfter: wait, What: "log uploads"})
			}
			uctx, cancel := context.WithTimeout(ctx, setShareTimeout.Get(s.cfg, config.Instance))
			defer cancel()
			link, truncated, err := prov.upload(uctx, http.DefaultClient, s.cfg, text, in.Body.Title)
			if err != nil {
				s.log.Warn("log share failed", "provider", prov.ID, "err", err)
				detail := err.Error()
				var dnsErr *net.DNSError
				var opErr *net.OpError
				switch {
				case errors.Is(err, context.DeadlineExceeded):
					detail = fmt.Sprintf("%s did not answer within %s. Try again, or raise the setting %s.", prov.Name, setShareTimeout.Get(s.cfg, config.Instance), setShareTimeout.Key)
				case errors.As(err, &dnsErr):
					detail = fmt.Sprintf("Kild could not find %s: the name %q doesn't resolve from this server. Check the address in the setting %s, and that this server's DNS works (try: nslookup %s).", prov.Name, dnsErr.Name, prov.url.Key, dnsErr.Name)
				case errors.As(err, &opErr):
					detail = fmt.Sprintf("Kild could not connect to %s (%v). Check this server's internet connection and firewall, and the address in the setting %s.", prov.Name, opErr.Err, prov.url.Key)
				}
				return nil, problem(http.StatusBadGateway, "upload_failed", "Upload to "+prov.Name+" failed", detail)
			}
			out.URL, out.Truncated = link, truncated
			return &struct{ Body LogShareResult }{out}, nil
		})
}

// logLineJSON is a stream line: the LogLine with its detected level.
type logLineJSON struct {
	Seq          uint64 `json:"seq"`
	TimeMs       int64  `json:"timeMs"`
	Stream       string `json:"stream"`
	Text         string `json:"text"`
	DeploymentID string `json:"deploymentId,omitempty"`
	Level        string `json:"level"`
	TraceID      string `json:"traceId,omitempty"`
	SpanID       string `json:"spanId,omitempty"`
	Marker       string `json:"marker,omitempty"`
}

func (s *Server) serveLogStream(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r.Context())
	if p == nil {
		writeProblem(w, http.StatusUnauthorized, "unauthenticated", "Not signed in", "Sign in or pass an API token.")
		return
	}
	id := r.PathValue("id")
	envID, err := s.index.env(r.Context(), id)
	if err == nil {
		_, _, err = s.Authz.Env(r.Context(), p, authz.Read, envID)
	}
	if err != nil {
		writeProblem(w, http.StatusNotFound, "not_found", "Not found", "No resource "+id+" you can read.")
		return
	}
	q := r.URL.Query()
	b := func(k string) bool { v, _ := strconv.ParseBool(q.Get(k)); return v }
	in := LogFilterQuery{Q: q.Get("q"), Regex: b("regex"), Case: b("case"), Levels: q["levels"], Since: q.Get("since"), Until: q.Get("until"),
		DeploymentID: q.Get("deploymentId"), Streams: q["streams"]}
	f, err := in.filter(s.cfg)
	if err != nil {
		var pr *Problem
		if errors.As(err, &pr) {
			writeProblem(w, pr.Status, pr.Code, pr.Title, pr.Detail)
		} else {
			writeProblem(w, http.StatusUnprocessableEntity, "invalid", "Invalid filter", err.Error())
		}
		return
	}
	fromSeq, _ := strconv.ParseUint(q.Get("fromSeq"), 10, 64)
	if v := r.Header.Get("Last-Event-ID"); v != "" {
		fromSeq, _ = strconv.ParseUint(v, 10, 64)
	}
	limit := setLogBackfill.Get(s.cfg, config.Instance)
	if v := q.Get("limit"); v != "" {
		limit, _ = strconv.Atoi(v)
	}
	topic := domain.TopicResourceLogs(id)
	sub, err := s.bus.Subscribe(r.Context(), []string{topic}, 0) // before the backfill read, so no line falls between
	if err != nil {
		writeProblem(w, http.StatusServiceUnavailable, "unavailable", "Unavailable", "The server is shutting down; reconnect shortly.")
		return
	}
	defer sub.Close()

	ndjson := strings.Contains(r.Header.Get("Accept"), "application/x-ndjson")
	hd := w.Header()
	if ndjson {
		hd.Set("Content-Type", "application/x-ndjson")
	} else {
		hd.Set("Content-Type", "text/event-stream")
	}
	hd.Set("Cache-Control", "no-cache")
	hd.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	var buf bytes.Buffer
	last := fromSeq
	write := func(ls []*livev1.LogLine) error {
		buf.Reset()
		for _, l := range ls {
			if l.Seq <= last || !f.match(l) {
				continue
			}
			last = l.Seq
			j, _ := json.Marshal(logLineJSON{l.Seq, l.TimeMs, l.Stream, l.Text, l.DeploymentId, lineLevel(l, f.stderrLevel), l.TraceId, l.SpanId, l.Marker})
			if ndjson {
				buf.Write(j)
				buf.WriteByte('\n')
			} else {
				fmt.Fprintf(&buf, "id: %d\nevent: log\ndata: %s\n\n", l.Seq, j)
			}
		}
		return flushTo(w, rc, &buf, setStreamWrite.Get(s.cfg, config.Instance))
	}
	if limit > 0 {
		if err := write(s.logs.lines(r.Context(), id, fromSeq, limit, f)); err != nil {
			return
		}
	} else if fromSeq == 0 {
		if ls := s.logs.lines(r.Context(), id, 0, 1, nil); len(ls) > 0 {
			last = ls[0].Seq // only new lines
		}
	}
	tick := time.NewTicker(setStreamHeartbeat.Get(s.cfg, config.Instance))
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
			buf.Reset()
			buf.WriteString(": ping\n\n")
			if ndjson {
				buf.Reset()
				buf.WriteString("\n")
			}
			if flushTo(w, rc, &buf, setStreamWrite.Get(s.cfg, config.Instance)) != nil {
				return
			}
		case ev, ok := <-sub.C:
			if !ok {
				if !ndjson {
					buf.Reset()
					buf.WriteString("event: resync\ndata: {}\n\n")
					_ = flushTo(w, rc, &buf, setStreamWrite.Get(s.cfg, config.Instance))
				}
				return
			}
			if ll, ok := ev.Data.(*livev1.LogLines); ok && write(ll.Lines) != nil {
				return
			}
		}
	}
}

func flushTo(w http.ResponseWriter, rc *http.ResponseController, buf *bytes.Buffer, timeout time.Duration) error {
	if buf.Len() == 0 {
		return nil
	}
	_ = rc.SetWriteDeadline(time.Now().Add(timeout)) // not every ResponseWriter supports it
	if _, err := w.Write(buf.Bytes()); err != nil {
		return err
	}
	return rc.Flush()
}
