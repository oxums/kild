package parity

import (
	"bufio"
	"bytes"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// P2 api area (OXU-643): federated tokens, outgoing webhooks, notifications
// and the IaC CLI (kild plan / apply / pull). External services are fakes
// inside the test, listening in the parity port range.

// ---- helpers (ops prefix: shared package, other areas add their own) ----

// opsPorts is KILD_PARITY_PORTS as numbers.
func opsPorts() (int, int) {
	spec := os.Getenv("KILD_PARITY_PORTS")
	if spec == "" {
		spec = "20100-20149"
	}
	lo, hi, _ := strings.Cut(spec, "-")
	from, _ := strconv.Atoi(strings.TrimSpace(lo))
	to, _ := strconv.Atoi(strings.TrimSpace(hi))
	return from, to
}

// opsListen listens on the highest free port of the parity range (kild takes the lowest).
func opsListen() (net.Listener, error) {
	from, to := opsPorts()
	for p := to; p >= from && p > 0; p-- {
		if l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p)); err == nil {
			return l, nil
		}
	}
	return nil, fmt.Errorf("no free port left in KILD_PARITY_PORTS (%d-%d) for a fake service: widen the range", from, to)
}

// opsFake serves h on a port of the parity range until the test ends.
func opsFake(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	l, err := opsListen()
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewUnstartedServer(h)
	_ = s.Listener.Close()
	s.Listener = l
	s.Start()
	t.Cleanup(s.Close)
	return s
}

// opsSet overrides an instance setting for the rest of the test (confirming dangerous ones).
func opsSet(t *testing.T, c *client, key string, value any) {
	t.Helper()
	c.ok(t, "PUT", "/v1/config/instance/"+key, map[string]any{"value": value, "confirm": true}, nil)
	t.Cleanup(func() { _ = c.call("DELETE", "/v1/config/instance/"+key, nil, nil) })
}

// opsAllowLoopback lets user URLs (webhooks, channels, OIDC issuers) reach the fakes on 127.0.0.1.
func opsAllowLoopback(t *testing.T, c *client) {
	t.Helper()
	opsSet(t, c, "outbound.allowed_hosts", "127.0.0.0/8")
}

// opsRecorder records the requests a fake receives.
type opsRecorder struct {
	mu   sync.Mutex
	reqs []opsReq
}

type opsReq struct {
	Path   string
	Header http.Header
	Body   []byte
}

func (r *opsRecorder) add(req *http.Request) opsReq {
	b, _ := io.ReadAll(req.Body)
	x := opsReq{Path: req.URL.Path, Header: req.Header.Clone(), Body: b}
	r.mu.Lock()
	r.reqs = append(r.reqs, x)
	r.mu.Unlock()
	return x
}

func (r *opsRecorder) all() []opsReq {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]opsReq(nil), r.reqs...)
}

// ---- api.federated-token ----

// opsIssuer is a fake OIDC issuer: discovery, JWKS, and RS256 ID tokens.
type opsIssuer struct {
	url string
	key *rsa.PrivateKey
}

func newOpsIssuer(t *testing.T) *opsIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	iss := &opsIssuer{key: key}
	b64 := base64.RawURLEncoding.EncodeToString
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": iss.url, "jwks_uri": iss.url + "/jwks", "authorization_endpoint": iss.url + "/auth",
			"response_types_supported": []string{"id_token"}, "subject_types_supported": []string{"public"}, "id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kty": "RSA", "kid": "k1", "use": "sig", "alg": "RS256",
			"n": b64(key.N.Bytes()), "e": b64(big.NewInt(int64(key.E)).Bytes())}}})
	})
	iss.url = opsFake(t, mux).URL
	return iss
}

// token signs claims (iss, aud, iat, exp filled in unless set) with key (nil: the issuer's).
func (i *opsIssuer) token(t *testing.T, key *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	if key == nil {
		key = i.key
	}
	now := time.Now()
	full := map[string]any{"iss": i.url, "aud": "kild", "iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(5 * time.Minute).Unix()}
	for k, v := range claims {
		full[k] = v
	}
	enc := func(v any) string { b, _ := json.Marshal(v); return base64.RawURLEncoding.EncodeToString(b) }
	signing := enc(map[string]string{"alg": "RS256", "kid": "k1", "typ": "JWT"}) + "." + enc(full)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}

type opsExchange struct {
	AccessToken   string `json:"access_token"`
	TokenType     string `json:"token_type"`
	ExpiresIn     int    `json:"expires_in"`
	TrustID       string `json:"kild_trust_id"`
	EnvironmentID string `json:"kild_environment_id"`
	Error         string `json:"error"`
	Description   string `json:"error_description"`
}

// exchange posts an RFC 8693 form to /v1/tokens/exchange without any Kild credential.
func opsExchangeToken(t *testing.T, base, jwt string) (int, opsExchange) {
	t.Helper()
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:token-exchange"}, "subject_token": {jwt},
		"subject_token_type": {"urn:ietf:params:oauth:token-type:jwt"}}
	res, err := http.Post(base+"/v1/tokens/exchange", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var out opsExchange
	b, _ := io.ReadAll(res.Body)
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("exchange answered %d with non-JSON %q", res.StatusCode, b)
	}
	return res.StatusCode, out
}

func TestApiFederatedToken(t *testing.T) {
	c := item(t, "api.federated-token")
	opsAllowLoopback(t, c)
	opsSet(t, c, "tokens.federation.allow_http_issuers", true)
	iss := newOpsIssuer(t)
	p := newProject(t, c)
	other := newProject(t, c)
	var trust struct{ ID, Audience string }
	c.ok(t, "POST", "/v1/projects/"+p.ID+"/token-trusts", map[string]any{"name": "CI from main", "provider": "custom", "issuer": iss.url,
		"subject": "repo:acme/app:ref:refs/heads/main", "claims": map[string]string{"repository": "acme/app"}, "environmentId": p.Env, "ttlSeconds": 600}, &trust)
	if trust.Audience != "kild" {
		t.Errorf("a rule without audience gets %q, want the default kild", trust.Audience)
	}
	good := map[string]any{"sub": "repo:acme/app:ref:refs/heads/main", "repository": "acme/app"}

	code, ex := opsExchangeToken(t, c.base, iss.token(t, nil, good))
	if code != 200 || !strings.HasPrefix(ex.AccessToken, "kild_fed_") || ex.TokenType != "Bearer" || ex.TrustID != trust.ID || ex.EnvironmentID != p.Env {
		t.Fatalf("a matching OIDC token was not exchanged: %d %+v", code, ex)
	}
	if ex.ExpiresIn <= 0 || ex.ExpiresIn > 600 {
		t.Errorf("expires_in %d, want 1..600 (the rule's ttlSeconds)", ex.ExpiresIn)
	}
	fed := c.withToken(ex.AccessToken)
	fed.ok(t, "GET", p.envPath()+"/view", nil, nil)
	if code, _, _, err := fed.raw("GET", other.envPath()+"/view", nil); err != nil || (code != 403 && code != 404) {
		t.Errorf("the federated token read an environment outside its binding: %d %v", code, err)
	}

	for name, tok := range map[string]string{
		"another branch":     iss.token(t, nil, map[string]any{"sub": "repo:acme/app:ref:refs/heads/feature", "repository": "acme/app"}),
		"another repository": iss.token(t, nil, map[string]any{"sub": "repo:acme/app:ref:refs/heads/main", "repository": "evil/app"}),
		"expired":            iss.token(t, nil, map[string]any{"sub": good["sub"], "repository": "acme/app", "iat": time.Now().Add(-time.Hour).Unix(), "nbf": time.Now().Add(-time.Hour).Unix(), "exp": time.Now().Add(-30 * time.Minute).Unix()}),
		"forged signature": func() string {
			k, _ := rsa.GenerateKey(rand.Reader, 2048)
			return iss.token(t, k, good)
		}(),
	} {
		code, ex := opsExchangeToken(t, c.base, tok)
		if code != 400 || ex.Error != "invalid_grant" || ex.AccessToken != "" {
			t.Errorf("%s: want 400 invalid_grant, got %d %+v", name, code, ex)
		} else if !strings.Contains(ex.Description, "Fix:") {
			t.Errorf("%s: error_description %q does not say how to fix it", name, ex.Description)
		}
	}
	if code, ex := opsExchangeToken(t, c.base, "not-a-jwt"); code != 400 || ex.Error != "invalid_request" {
		t.Errorf("a non-JWT subject_token: want 400 invalid_request, got %d %+v", code, ex)
	}
}

// ---- api.webhooks ----

// opsVerifyStandardWebhook checks a Standard Webhooks signature independently of Kild's code.
func opsVerifyStandardWebhook(secret string, r opsReq) error {
	id, ts, sigs := r.Header.Get("webhook-id"), r.Header.Get("webhook-timestamp"), r.Header.Get("webhook-signature")
	if id == "" || ts == "" || sigs == "" {
		return fmt.Errorf("missing webhook-id/webhook-timestamp/webhook-signature headers: %v", r.Header)
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return fmt.Errorf("webhook-timestamp %q is not Unix seconds", ts)
	}
	if d := time.Since(time.Unix(sec, 0)); d > 5*time.Minute || d < -5*time.Minute {
		return fmt.Errorf("webhook-timestamp is %s off", d)
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	if err != nil {
		return fmt.Errorf("secret %q is not whsec_<base64>", secret)
	}
	m := hmac.New(sha256.New, key)
	m.Write([]byte(id + "." + ts + "."))
	m.Write(r.Body)
	want := "v1," + base64.StdEncoding.EncodeToString(m.Sum(nil))
	for _, s := range strings.Fields(sigs) {
		if hmac.Equal([]byte(s), []byte(want)) {
			return nil
		}
	}
	return fmt.Errorf("no signature in %q matches the body", sigs)
}

func TestApiWebhooks(t *testing.T) {
	c := item(t, "api.webhooks")
	opsAllowLoopback(t, c)
	opsSet(t, c, "webhooks.allow_http", true)
	opsSet(t, c, "webhooks.retry.schedule", "1s,1s,1s")
	rec := &opsRecorder{}
	seen := map[string]int{}
	var mu sync.Mutex
	recv := opsFake(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		x := rec.add(r)
		mu.Lock()
		seen[x.Header.Get("webhook-id")]++
		n := seen[x.Header.Get("webhook-id")]
		mu.Unlock()
		if n == 1 { // the first attempt of every message fails: Kild must retry it
			http.Error(w, "try again", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	p := newProject(t, c)
	var hook struct {
		ID     string `json:"id"`
		Secret string `json:"secret"`
	}
	c.ok(t, "POST", "/v1/projects/"+p.ID+"/webhooks", map[string]any{"name": "parity", "url": recv.URL + "/hook", "events": []string{"deployment.live"}, "format": "standard"}, &hook)
	if !strings.HasPrefix(hook.Secret, "whsec_") {
		t.Fatalf("webhook secret %q is not whsec_…", hook.Secret)
	}
	var listed []map[string]any
	c.ok(t, "GET", "/v1/projects/"+p.ID+"/webhooks", nil, &listed)
	if strings.Contains(toJSON(listed), hook.Secret) {
		t.Error("listing webhooks returns the signing secret")
	}

	id := p.service(t, "web", nil, nil)
	p.deployOne(t, id)
	var msgID string
	eventually(t, func() string {
		return fmt.Sprintf("deployment.live was not delivered and retried; received %d requests", len(rec.all()))
	}, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for k, n := range seen {
			if n >= 2 {
				msgID = k
				return true
			}
		}
		return false
	})
	var tries []opsReq
	for _, r := range rec.all() {
		if r.Header.Get("webhook-id") == msgID {
			tries = append(tries, r)
		}
	}
	for i, r := range tries {
		if err := opsVerifyStandardWebhook(hook.Secret, r); err != nil {
			t.Errorf("attempt %d: %v", i+1, err)
		}
		var env struct {
			Type string         `json:"type"`
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(r.Body, &env); err != nil || env.Type != "deployment.live" || env.Data == nil {
			t.Errorf("attempt %d body is not a Standard Webhooks deployment.live envelope: %s", i+1, r.Body)
		}
		if !bytes.Equal(r.Body, tries[0].Body) {
			t.Errorf("attempt %d sent a different body than attempt 1 (retries must resend the same message)", i+1)
		}
	}
	if forged := (opsReq{Header: tries[0].Header, Body: append(append([]byte{}, tries[0].Body...), ' ')}); opsVerifyStandardWebhook(hook.Secret, forged) == nil {
		t.Error("a tampered body still verifies: the signature does not cover the body")
	}

	var del struct {
		Status   string `json:"status"`
		Attempts []struct {
			StatusCode int  `json:"statusCode"`
			OK         bool `json:"ok"`
		} `json:"attempts"`
	}
	eventually(t, func() string {
		return fmt.Sprintf("delivery %s never shows as succeeded after a retry: %+v", msgID, del)
	}, func() bool {
		c.ok(t, "GET", "/v1/webhook-deliveries/"+msgID, nil, &del)
		return del.Status == "succeeded" && len(del.Attempts) >= 2
	})
	if a := del.Attempts[0]; a.OK || a.StatusCode != 503 {
		t.Errorf("the delivery log's first attempt is %+v, want the 503", a)
	}
}

// ---- api.notifications ----

// opsSMTP is a minimal SMTP server that keeps every message's DATA.
type opsSMTP struct {
	port int
	mu   sync.Mutex
	msgs []string
}

func newOpsSMTP(t *testing.T) *opsSMTP {
	t.Helper()
	l, err := opsListen()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	s := &opsSMTP{port: l.Addr().(*net.TCPAddr).Port}
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return s
}

func (s *opsSMTP) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(time.Minute))
	rd := bufio.NewReader(conn)
	say := func(line string) { _, _ = conn.Write([]byte(line + "\r\n")) }
	say("220 parity.test ESMTP")
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
			say("250 parity.test")
		case strings.HasPrefix(cmd, "DATA"):
			say("354 go ahead")
			var b strings.Builder
			for {
				l, err := rd.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" || l == ".\n" {
					break
				}
				b.WriteString(l)
			}
			s.mu.Lock()
			s.msgs = append(s.msgs, b.String())
			s.mu.Unlock()
			say("250 queued")
		case strings.HasPrefix(cmd, "QUIT"):
			say("221 bye")
			return
		default: // MAIL, RCPT, RSET, NOOP
			say("250 ok")
		}
	}
}

func (s *opsSMTP) all() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.msgs...)
}

func TestApiNotifications(t *testing.T) {
	c := item(t, "api.notifications")
	opsAllowLoopback(t, c)
	opsSet(t, c, "notify.allow_http", true)
	mail := newOpsSMTP(t)
	opsSet(t, c, "notify.smtp.host", "127.0.0.1")
	opsSet(t, c, "notify.smtp.port", mail.port)
	opsSet(t, c, "notify.smtp.tls", "none")
	opsSet(t, c, "notify.smtp.from", "Kild <kild@parity.test>")
	rec := &opsRecorder{}
	chat := opsFake(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		if r.URL.Path == "/broken" {
			http.Error(w, "no such hook", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	p := newProject(t, c)
	chans := map[string]map[string]any{
		"slack":   {"name": "#ops on Slack", "type": "slack", "url": chat.URL + "/slack"},
		"discord": {"name": "Discord ops", "type": "discord", "url": chat.URL + "/discord"},
		"email":   {"name": "Ops email", "type": "email", "emails": []string{"ops@parity.test"}},
	}
	for typ, in := range chans {
		in["minSeverity"], in["events"] = "info", []string{"*"}
		var ch struct {
			ID, URL string
		}
		c.ok(t, "POST", "/v1/projects/"+p.ID+"/notification-channels", in, &ch)
		if typ != "email" && strings.Contains(ch.URL, "/"+typ) {
			t.Errorf("%s channel shows its URL %q in full; it works as a password and must be masked", typ, ch.URL)
		}
	}
	title := fmt.Sprintf("Parity notice %d", time.Now().UnixNano())
	c.ok(t, "POST", "/v1/projects/"+p.ID+"/notifications", map[string]any{"title": title, "body": "Disk almost full", "severity": "warning",
		"fields": map[string]string{"Volume": "uploads"}}, nil)

	find := func(path string) *opsReq {
		for _, r := range rec.all() {
			if r.Path == path && bytes.Contains(r.Body, []byte(title)) {
				return &r
			}
		}
		return nil
	}
	eventually(t, func() string {
		return fmt.Sprintf("not every channel got %q: slack %v, discord %v, %d emails", title, find("/slack") != nil, find("/discord") != nil, len(mail.all()))
	}, func() bool {
		gotMail := false
		for _, m := range mail.all() {
			gotMail = gotMail || strings.Contains(m, title)
		}
		return find("/slack") != nil && find("/discord") != nil && gotMail
	})
	var slack struct {
		Text        string           `json:"text"`
		Attachments []map[string]any `json:"attachments"`
	}
	if err := json.Unmarshal(find("/slack").Body, &slack); err != nil || len(slack.Attachments) == 0 || !strings.Contains(slack.Text, title) {
		t.Errorf("the Slack message is not in Slack's format (text + attachments): %s", find("/slack").Body)
	}
	var discord struct {
		Embeds []struct {
			Title string `json:"title"`
		} `json:"embeds"`
	}
	if err := json.Unmarshal(find("/discord").Body, &discord); err != nil || len(discord.Embeds) == 0 || discord.Embeds[0].Title != title {
		t.Errorf("the Discord message is not in Discord's format (an embed titled with the notice): %s", find("/discord").Body)
	}
	for _, m := range mail.all() {
		if strings.Contains(m, title) && !strings.Contains(strings.ToLower(m), "to: ops@parity.test") && !strings.Contains(m, "ops@parity.test") {
			t.Errorf("the email does not name its recipient:\n%s", m)
		}
	}

	// A broken channel: the test button says what happened and how to fix it.
	var broken struct{ ID string }
	c.ok(t, "POST", "/v1/projects/"+p.ID+"/notification-channels", map[string]any{"name": "Broken", "type": "slack", "url": chat.URL + "/broken"}, &broken)
	var res struct {
		OK      bool   `json:"ok"`
		Status  int    `json:"status"`
		Message string `json:"message"`
	}
	c.ok(t, "POST", "/v1/projects/"+p.ID+"/notification-channels/"+broken.ID+"/test", nil, &res)
	if res.OK || res.Status != 404 || res.Message == "" {
		t.Errorf("testing a channel whose URL answers 404: %+v, want ok=false, status 404 and an explanation", res)
	}
}

// ---- IaC: kild plan / apply / pull as a subprocess ----

// opsCLI runs the kild binary the harness started, signed in with a fresh PAT, in its own directory.
type opsCLI struct {
	bin, dir, token string
}

func newOpsCLI(t *testing.T, c *client) *opsCLI {
	t.Helper()
	bin := os.Getenv("KILD_PARITY_BIN")
	if bin == "" {
		exe := ""
		if runtime.GOOS == "windows" {
			exe = ".exe"
		}
		bin = filepath.Join(srv.tmp, "kild-parity"+exe) // where the harness built it
	}
	if abs, err := filepath.Abs(bin); err == nil {
		bin = abs
	}
	var tok struct{ Secret string }
	c.ok(t, "POST", "/v1/me/tokens", map[string]any{"type": "pat", "name": "parity iac", "expiresAt": time.Now().Add(time.Hour)}, &tok)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".kild"), 0o755); err != nil {
		t.Fatal(err)
	}
	return &opsCLI{bin: bin, dir: dir, token: tok.Secret}
}

func (k *opsCLI) file() string { return filepath.Join(k.dir, ".kild", "project.yaml") }

// run returns combined output and the exit code.
func (k *opsCLI) run(t *testing.T, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command(k.bin, args...)
	cmd.Dir = k.dir
	cmd.Env = append(os.Environ(), "KILD_URL="+srv.base, "KILD_TOKEN="+k.token, "KILD_CLI_CONFIG="+filepath.Join(k.dir, "cli.yaml"), "NO_COLOR=1")
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return string(out), 0
	case errors.As(err, &ee):
		return string(out), ee.ExitCode()
	}
	t.Fatalf("running %s %v: %v", k.bin, args, err)
	return "", -1
}

func (k *opsCLI) must(t *testing.T, want int, args ...string) string {
	t.Helper()
	out, code := k.run(t, args...)
	if code != want {
		t.Fatalf("kild %s: exit %d, want %d. Output:\n%s", strings.Join(args, " "), code, want, out)
	}
	return out
}

func (k *opsCLI) read(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(k.file())
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (k *opsCLI) write(t *testing.T, s string) {
	t.Helper()
	if err := os.WriteFile(k.file(), []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

// opsIacProject is a live project with a web service (variable GREETING) and a worker, pulled into a file.
func opsIacProject(t *testing.T, c *client) (project, *opsCLI, string, string) {
	t.Helper()
	p := newProject(t, c)
	web := p.service(t, "web", nil, map[string]string{"GREETING": "hello"})
	worker := p.service(t, "worker", nil, nil)
	p.apply(t, false, "base")
	k := newOpsCLI(t, c)
	k.must(t, 0, "pull", "--project", p.ID, "-o", k.file())
	return p, k, web, worker
}

func (p project) head(t *testing.T) int64 {
	t.Helper()
	var e struct {
		HeadRevision int64 `json:"headRevision"`
	}
	p.c.ok(t, "GET", "/v1/environments/"+p.Env, nil, &e)
	return e.HeadRevision
}

func TestIacPull(t *testing.T) {
	c := item(t, "iac.pull")
	p, k, _, _ := opsIacProject(t, c)
	first := k.read(t)
	for _, want := range []string{"version: 1", "web:", "worker:", "GREETING", "nginx:1"} {
		if !strings.Contains(first, want) {
			t.Errorf("the pulled file lacks %q:\n%s", want, first)
		}
	}
	k.must(t, 0, "pull", "--project", p.ID, "-o", k.file())
	if again := k.read(t); again != first {
		t.Errorf("pulling twice gave different bytes:\n%s\n----\n%s", first, again)
	}
	out := k.must(t, 0, "plan", "-f", k.file())
	if !strings.Contains(out, "No changes") {
		t.Errorf("plan right after pull should report no changes:\n%s", out)
	}
	// A file with unapplied edits is not overwritten without --force.
	k.write(t, strings.Replace(first, "hello", "edited", 1))
	if out, code := k.run(t, "pull", "--project", p.ID, "-o", k.file()); code == 0 || !strings.Contains(k.read(t), "edited") {
		t.Errorf("pull overwrote a file with unapplied changes (exit %d):\n%s", code, out)
	}
	k.must(t, 0, "pull", "--project", p.ID, "-o", k.file(), "--force")
	if k.read(t) != first {
		t.Error("pull --force did not restore the live state")
	}
}

func TestIacPlan(t *testing.T) {
	c := item(t, "iac.plan")
	p, k, _, _ := opsIacProject(t, c)
	before := p.head(t)
	k.write(t, strings.Replace(k.read(t), "hello", "bonjour", 1))
	out := k.must(t, 2, "plan", "-f", k.file())
	if !strings.Contains(out, "bonjour") || !strings.Contains(out, "to change") {
		t.Errorf("the plan does not show the changed variable and a summary:\n%s", out)
	}
	raw := k.must(t, 2, "plan", "-f", k.file(), "--json")
	var plan struct {
		Changes bool `json:"changes"`
		Change  int  `json:"change"`
		Destroy int  `json:"destroy"`
	}
	if err := json.Unmarshal([]byte(raw[strings.Index(raw, "{"):]), &plan); err != nil || !plan.Changes || plan.Change != 1 || plan.Destroy != 0 {
		t.Errorf("plan --json: %v %+v from\n%s", err, plan, raw)
	}
	if after := p.head(t); after != before {
		t.Errorf("plan is not read-only: the head revision moved from %d to %d", before, after)
	}
	k.write(t, "version: 1\nproject: "+p.ID+"\nresources:\n  web:\n    kind: nope\n")
	if out, code := k.run(t, "plan", "-f", k.file()); code != 1 || !strings.Contains(out, "project.yaml") {
		t.Errorf("an invalid file: exit %d (want 1) and the file's name in the error:\n%s", code, out)
	}
}

func TestIacApply(t *testing.T) {
	c := item(t, "iac.apply")
	p, k, web, worker := opsIacProject(t, c)
	pulled := k.read(t)
	k.write(t, strings.Replace(pulled, "hello", "bonjour", 1))
	planFile := filepath.Join(k.dir, "plan.json")
	k.must(t, 2, "plan", "-f", k.file(), "--out", planFile)

	// Someone changes the environment after the plan: the saved plan is stale and refused.
	p.setVars(t, worker, map[string]string{"EXTRA": "1"})
	p.apply(t, false, "concurrent change")
	head := p.head(t)
	if out, code := k.run(t, "apply", planFile); code == 0 || !strings.Contains(strings.ToLower(out), "plan") {
		t.Errorf("a stale saved plan was applied (exit %d):\n%s", code, out)
	}
	if p.head(t) != head {
		t.Fatal("the stale plan changed the environment")
	}
	if got, _ := p.resolved(t, web); got["GREETING"].Value != "hello" {
		t.Fatalf("the stale plan changed GREETING to %q", got["GREETING"].Value)
	}

	// Planned again, applied with --yes: the change lands, EXTRA (not in the file) is the file's to decide.
	k.must(t, 0, "apply", "-f", k.file(), "--yes")
	if got, _ := p.resolved(t, web); got["GREETING"].Value != "bonjour" {
		t.Errorf("after apply GREETING is %q, want bonjour", got["GREETING"].Value)
	}
	k.must(t, 0, "plan", "-f", k.file())

	// Removing worker from the file: --yes alone never destroys.
	k.must(t, 0, "pull", "--project", p.ID, "-o", k.file(), "--force")
	var kept []string
	dropping := false
	for _, line := range strings.Split(k.read(t), "\n") {
		switch {
		case line == "  worker:":
			dropping = true
			continue
		case dropping && strings.HasPrefix(line, "    "):
			continue
		}
		dropping = false
		kept = append(kept, line)
	}
	k.write(t, strings.Join(kept, "\n"))
	out, code := k.run(t, "apply", "-f", k.file(), "--yes")
	if code == 0 || !strings.Contains(out, "--confirm-destructive") {
		t.Errorf("apply --yes destroyed without --confirm-destructive (exit %d):\n%s", code, out)
	}
	if v := p.view(t); len(v.Resources) != 2 {
		t.Fatalf("worker was removed without --confirm-destructive: %d resources", len(v.Resources))
	}
	k.must(t, 0, "apply", "-f", k.file(), "--yes", "--confirm-destructive")
	for _, r := range p.view(t).Resources {
		if r.ID == worker {
			t.Error("worker is still there after apply --confirm-destructive")
		}
	}
}
