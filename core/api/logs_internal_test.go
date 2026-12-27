package api

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/events"
	livev1 "github.com/lu2000luk/kild/gen/kild/live/v1"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// The web log view runs the same cases (web/src/logs/filter.test.ts).
func TestDetectLevelFixture(t *testing.T) {
	raw, err := os.ReadFile("testdata/log-levels.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct{ Stream, Text, Level string }
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		if got := detectLevel(c.Stream, c.Text, "error"); got != c.Level {
			t.Errorf("%s %q: got %s, want %s", c.Stream, c.Text, got, c.Level)
		}
	}
	if got := detectLevel("stderr", "npm notice", "warn"); got != "warn" {
		t.Errorf("stderr level setting ignored: %s", got)
	}
}

func TestLogFilter(t *testing.T) {
	cfg := config.NewResolver(nil, nil)
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	lines := []*livev1.LogLine{
		{Seq: 1, TimeMs: t0.UnixMilli(), Stream: "stdout", Text: "GET /api/items 200", DeploymentId: "d1"},
		{Seq: 2, TimeMs: t0.Add(time.Minute).UnixMilli(), Stream: "stderr", Text: "Error: boom", DeploymentId: "d1"},
		{Seq: 3, TimeMs: t0.Add(2 * time.Minute).UnixMilli(), Stream: "stdout", Text: "WARN slow query 900ms", DeploymentId: "d2"},
	}
	run := func(in LogFilterQuery, before uint64) []uint64 {
		t.Helper()
		f, err := in.filter(cfg)
		if err != nil {
			t.Fatal(err)
		}
		f.beforeSeq = before
		var out []uint64
		for _, l := range lines {
			if f.match(l) {
				out = append(out, l.Seq)
			}
		}
		return out
	}
	eq := func(name string, got []uint64, want ...uint64) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: got %v want %v", name, got, want)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("%s: got %v want %v", name, got, want)
			}
		}
	}
	eq("all", run(LogFilterQuery{}, 0), 1, 2, 3)
	eq("text, case-insensitive", run(LogFilterQuery{Q: "error"}, 0), 2)
	eq("text, case-sensitive", run(LogFilterQuery{Q: "error", Case: true}, 0))
	eq("literal dot", run(LogFilterQuery{Q: "."}, 0))
	eq("regex", run(LogFilterQuery{Q: `\d{3}ms$`, Regex: true}, 0), 3)
	eq("levels", run(LogFilterQuery{Levels: []string{"error,warn"}}, 0), 2, 3)
	eq("since/until", run(LogFilterQuery{Since: t0.Add(30 * time.Second).Format(time.RFC3339), Until: strconv.FormatInt(t0.Add(90*time.Second).UnixMilli(), 10)}, 0), 2)
	eq("deployment", run(LogFilterQuery{DeploymentID: "d2"}, 0), 3)
	eq("streams", run(LogFilterQuery{Streams: []string{"stdout"}}, 0), 1, 3)
	eq("before", run(LogFilterQuery{}, 3), 1, 2)

	for _, bad := range []LogFilterQuery{{Q: "(", Regex: true}, {Levels: []string{"loud"}}, {Since: "yesterday"}} {
		if _, err := bad.filter(cfg); err == nil {
			t.Errorf("%+v: no error", bad)
		} else if _, ok := err.(*Problem); !ok {
			t.Errorf("%+v: %T is not a problem", bad, err)
		}
	}
}

// A line keeps the level its source or the store gave; detection is the fallback.
func TestLineLevel(t *testing.T) {
	stored := recordLine(&telemetryv1.LogRecord{TimeMs: 1, Level: "warn", Body: "ERROR looks bad but the source said warn"})
	if stored.Level != "warn" || lineLevel(stored, "error") != "warn" {
		t.Errorf("stored level lost: %+v", stored)
	}
	bare := recordLine(&telemetryv1.LogRecord{TimeMs: 1, Body: "ERROR boom"})
	if bare.Level != "" || lineLevel(bare, "error") != "error" {
		t.Errorf("no stored level: want empty, detected error; got %+v", bare)
	}
	q := LogFilterQuery{Levels: []string{"warn"}}
	f, err := q.filter(config.NewResolver(nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if !f.match(stored) || f.match(bare) {
		t.Error("levels filter ignores the carried level")
	}
}

func TestRedaction(t *testing.T) {
	s := &Server{cfg: config.NewResolver(nil, nil)}
	doc := &domain.Document{Resources: map[string]*domain.Resource{
		"r1": {Variables: map[string]domain.Variable{
			"DB_PASSWORD": {Value: "hunter2hunter2"},               // secret by name
			"SIGNING":     {Value: "abcd-efgh", Sealed: true},      // sealed
			"PORT":        {Value: "3000"},                         // neither: kept
			"SHORT_TOKEN": {Value: "ab"},                           // too short to mask
			"PASTED":      {Value: "pasted-value\n", Sealed: true}, // with the line end of the file it came from
			"CERT_SECRET": {Value: "first line\r\nsecond line"},    // saved on Windows
			"GIVEN":       {Value: `p@ss "w0rd"`, Sealed: true},    // looks different in JSON, a URL and Base64
			"ONE_LINE":    {Value: `-----BEGIN KEY-----\nQUJDREVGR0hJSktMTU5PUA\n-----END KEY-----`, Sealed: true},
			"SERVICE":     {Value: "{\n  \"id\": \"account-1234567\",\n  \"pin\": \"9876543210abcdef\"\n}", Sealed: true},
			"MAIL_PASS":   {Value: "mail-1-mail"}, "GPG_PASSPHRASE": {Value: "gpg-1-gpg"}, // by name, too
			"AUTH_TRUST_HOST": {Value: "true"}, "TOKEN_EXPIRY": {Value: "3600"}, "AUTH_URL": {Value: "https://shop.example.com"}, // so are these, and hide nothing
			"SEALED_FLAG": {Value: "True", Sealed: true},
		}},
	}, SharedVariables: map[string]domain.Variable{"STRIPE_KEY": {Value: "shared-secret-value"}}}
	const key = "-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA\nbase64 of it\n-----END RSA PRIVATE KEY-----"
	quoted, _ := json.Marshal(map[string]string{"private_key": key})
	r := s.newRedactor(doc)
	in := strings.Join([]string{
		"connecting with hunter2hunter2 on port 3000",
		"key abcd-efgh and shared-secret-value",
		"Authorization: Bearer abcdefghijklmnop",
		"api_key=zzzzzzzzzz&x=1",
		"jwt eyJhbGciOi.eyJzdWIiOiIx.c2lnbmF0dXJl",
		"token ghp_abcdefghijklmnopqrstuvwxyz0123",
		"postgres://app:s3cretpw@db:5432/app",
		"aws AKIAABCDEFGHIJKLMNOP done",
		"nothing here, ab",
		"got pasted-value!",
		"first line", "second line",
		`{"message":"p@ss \"w0rd\" refused"}`, "GET /?pin=p%40ss+%22w0rd%22", "basic: cEBzcyAidzByZCI=",
		"QUJDREVGR0hJSktMTU5PUA",
		`  SERVICE: '{\n' +`, `    '  "id": "account-1234567",\n' +`, `    '  "pin": "9876543210abcdef"\n' +`, `    '}',`, // as Node prints process.env
		"PRIVATE_KEY=" + key,
		string(quoted),
		"mail-1-mail", "gpg-1-gpg", "transport { user: 'shop', pass: 'unknown-pass' }",
		"it is true: 3600 s at https://shop.example.com/cart", `{"auth":true}`, "password: None", "--- PASS: TestCart (0.00s)", "True",
	}, "\n")
	out, n := r.redact(in)
	for _, leak := range []string{"hunter2hunter2", "abcd-efgh", "shared-secret-value", "abcdefghijklmnop", "zzzzzzzzzz", "eyJhbGciOi", "ghp_", "s3cretpw", "AKIA", "pasted-value", "first line", "MIIE", "base64 of it", "w0rd", "cEBzcy", "account-1234567", "9876543210", "QUJDREVG", "mail-1", "gpg-1", "unknown-pass"} {
		if strings.Contains(out, leak) {
			t.Errorf("%q not masked:\n%s", leak, out)
		}
	}
	for _, keep := range []string{"port 3000", "Authorization: Bearer [REDACTED]", "api_key=[REDACTED]&x=1", "postgres://app:[REDACTED]@db:5432/app", "nothing here, ab", `SERVICE: '{\n' +`,
		"it is true: 3600 s at https://shop.example.com/cart", `{"auth":true}`, "password: None", "--- PASS: TestCart (0.00s)", "\nTrue"} {
		if !strings.Contains(out, keep) {
			t.Errorf("want %q in:\n%s", keep, out)
		}
	}
	if n != 22 {
		t.Errorf("redactions = %d, want 22:\n%s", n, out)
	}

	cfg := config.NewResolver(config.NewMemStore(), nil)
	if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, "logs.share.redact.patterns", "order-\\d+", ""); err != nil {
		t.Fatal(err)
	}
	if out, n := (&Server{cfg: cfg}).newRedactor(nil).redact("paid order-42"); out != "paid [REDACTED]" || n != 1 {
		t.Errorf("extra pattern: %q %d", out, n)
	}
	if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, "logs.share.redact.patterns", "order-\\d+\n(card", ""); err == nil || !strings.Contains(err.Error(), `"(card" is not a regular expression`) {
		t.Errorf("a wrong pattern is taken: %v", err)
	}
}

// Where a secret stands that no "password=" gives away, and what only looks like one and stays readable.
func TestRedactionShapes(t *testing.T) {
	r := &redactor{mask: "[X]", patterns: tokenPatterns}
	fake := strings.Repeat("aB3", 14)
	for in, want := range map[string]string{
		"REDIS_URL=redis://:hunter2@cache:6379/0":     "REDIS_URL=redis://:[X]@cache:6379/0",
		"postgres://app:p/w#1@db:5432/app":            "postgres://app:[X]@db:5432/app", // people forget to escape it
		"postgres://app:p@ss@db:5432/app":             "postgres://app:[X]@db:5432/app",
		"redis://:p@ss/w@rd@db/0":                     "redis://:[X]@db/0",
		"https://" + fake + "@git.example.com/x":      "https://[X]@git.example.com/x",
		"server --requirepass hunter2 --port 1":       "server --requirepass [X] --port 1",
		`["redis-server","--requirepass","hunter2"]`:  `["redis-server","--requirepass","[X]"]`,
		`{"body":"{\"pass\":\"hunter2\",\"a\":1}"}`:   `{"body":"{\"pass\":\"[X]",\"a\":1}"}`,
		"PGPASS=hunter2 MYSQL_PW=hunter2":             "PGPASS=[X] MYSQL_PW=[X]",
		"https://hooks.slack.com/services/T0/B0/x ok": "https://hooks.slack.com/services/[X] ok",
		"https://discord.com/api/webhooks/123/abc":    "https://discord.com/api/webhooks/[X]",
		"glpat-" + fake: "[X]", "npm_" + fake: "[X]", "whsec_" + fake: "[X]", "SG." + fake[:22] + "." + fake: "[X]", "bot 123456789:" + fake[:35]: "bot [X]",

		"GET http://localhost:4873/@types/node 200":              "",
		"GET https://registry.npmjs.org/@types/node":             "",
		"http://[::1]:3000/@x":                                   "",
		"ssh://git@github.com/x/y":                               "",
		"npm_config_user_agent=npm/10 npm_lifecycle_event=start": "",
		"--- PASS: TestCart (0.00s) PASS=3 FAIL=1":               "",
		"usage: app --token <token> --auth-file /etc/x":          "",
		"tests pass: all of them, mail me@x.y":                   "",
	} {
		if want == "" {
			want = in
		}
		if got, _ := r.redact(in); got != want {
			t.Errorf("%s\n got %s\nwant %s", in, got, want)
		}
	}
	// Go writes & < > into JSON as numbers.
	s := &Server{cfg: config.NewResolver(nil, nil)}
	doc := &domain.Document{Resources: map[string]*domain.Resource{"r": {Variables: map[string]domain.Variable{"NOTE": {Value: "a&b<c>d-e", Sealed: true}}}}}
	if got, n := s.newRedactor(doc).redact(string(mustJSON(map[string]string{"run": "x a&b<c>d-e"}))); n != 1 || got != `{"run":"x [REDACTED]"}` {
		t.Errorf("in JSON: %s", got)
	}
}

func TestFirstURLAndLimiter(t *testing.T) {
	for body, want := range map[string]string{
		"https://paste.rs/abc\n":                   "https://paste.rs/abc",
		"https://x.in/delete/k1\nhttps://x.in/abc": "https://x.in/abc",
		"abc123": "https://shockbin.example/abc123",
		`{"url":"https://shockbin.example/q1","delete":"https://shockbin.example/q1/delete/k"}`: "https://shockbin.example/q1",
	} {
		if got, err := firstURL([]byte(body), "https://shockbin.example/"); err != nil || got != want {
			t.Errorf("%q: got %q %v, want %q", body, got, err, want)
		}
	}
	if _, err := firstURL([]byte("<html>error page</html>"), "https://x/"); err == nil {
		t.Error("html answer accepted as a link")
	}

	var l shareLimiter
	now := time.Now()
	for i := range 2 {
		if l.take("u", 2, time.Minute, now) != 0 {
			t.Fatalf("take %d refused", i+1)
		}
	}
	if l.take("u", 2, time.Minute, now) == 0 {
		t.Fatal("third allowed")
	}
	if l.take("v", 2, time.Minute, now) != 0 {
		t.Fatal("other user limited")
	}
	if l.take("u", 2, time.Minute, now.Add(time.Minute)) != 0 {
		t.Fatal("window did not slide")
	}
}

// Markers come out of the text into the marker field; logs.markers.scope kild
// keeps an app's markers as plain text, off keeps every marker as text.
func TestLogMarkers(t *testing.T) {
	cfg := config.NewResolver(config.NewMemStore(), nil)
	b := newLogBuffer(cfg, &events.Bus{})
	b.append("r", "d", "system", "[kild:step] Pulling nginx", "[kild:nope]x")
	b.appendAt("r", "d", "stderr", time.Time{}, logMeta{app: true}, "[kild:killed]ERROR boom")
	if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, "logs.markers.scope", "kild", "test"); err != nil {
		t.Fatal(err)
	}
	b.append("r", "d", "system", "[kild:red]mine")
	b.appendAt("r", "d", "stdout", time.Time{}, logMeta{app: true}, "[kild:red]theirs")
	if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, "logs.markers.scope", "off", "test"); err != nil {
		t.Fatal(err)
	}
	b.append("r", "d", "system", "[kild:red]none")
	var got []string
	for _, l := range b.lines(t.Context(), "r", 0, 0, nil) {
		got = append(got, l.Marker+"|"+l.Text+"|"+l.Level)
	}
	want := []string{"step|Pulling nginx|info", "|[kild:nope]x|info", "killed|ERROR boom|error", "red|mine|info", "|[kild:red]theirs|info", "|[kild:red]none|info"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// The store keeps the marker beside the text and gives it back.
	rec := &telemetryv1.LogRecord{Body: "Pulling nginx", Attributes: map[string]string{attrMarker: "step"}}
	if l := recordLine(rec); l.Marker != "step" || l.Text != "Pulling nginx" {
		t.Errorf("recordLine: %+v", l)
	}
}
