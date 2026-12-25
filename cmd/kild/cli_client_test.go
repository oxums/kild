package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

func testClient(t *testing.T, h http.HandlerFunc) *apiClient {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	return &apiClient{base: u, hc: srv.Client(), timeout: 5 * time.Second, token: "kild_pat_x"}
}

func TestProblemToError(t *testing.T) {
	for _, c := range []struct {
		status            int
		body, code, fixIn string
		header            string
	}{
		{401, `{"title":"Not signed in","detail":"…","code":"unauthenticated"}`, "unauthenticated", "Sign in again", ""},
		{429, `{"title":"Too many attempts","detail":"slow down","code":"rate_limited"}`, "rate_limited", "Wait 30s", "30"},
		{403, `{"title":"Not allowed","detail":"no","code":"forbidden"}`, "forbidden", "Ask an admin", ""},
		{404, `{"title":"Not found","detail":"resource x","code":"not_found"}`, "not_found", "attach this directory again", ""},
		{404, `404 page not found`, "http_404", "Check the address", ""},
		{502, `<html>Bad gateway</html>`, "http_502", "proxy", ""},
	} {
		c := c
		cl := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
			if c.header != "" {
				w.Header().Set("Retry-After", c.header)
			}
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, c.body)
		})
		err := cl.do(context.Background(), http.MethodGet, "/v1/me", nil, nil, nil)
		var ce *cliError
		if !errors.As(err, &ce) || ce.Code != c.code || !strings.Contains(ce.Fix+ce.Cmd, c.fixIn) {
			t.Errorf("%d %s: got %+v", c.status, c.body, ce)
		}
	}
}

func TestProblemGuideLink(t *testing.T) {
	cl := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(409)
		_, _ = io.WriteString(w, `{"title":"Too many dev boxes","code":"quota_total","docs":"https://docs.example/devboxes#quotas"}`)
	})
	var ce *cliError
	if err := cl.do(context.Background(), http.MethodPost, "/v1/x", nil, nil, nil); !errors.As(err, &ce) || ce.Docs != "https://docs.example/devboxes#quotas" {
		t.Errorf("got %+v", ce)
	}
}

func TestTransportErrors(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	_ = ln.Close() // nothing listens there now
	u, _ := url.Parse("http://" + addr)
	c := &apiClient{base: u, hc: &http.Client{}, timeout: 5 * time.Second}
	var ce *cliError
	if err := c.do(context.Background(), http.MethodGet, "/v1/health", nil, nil, nil); !errors.As(err, &ce) || ce.Code != "refused" {
		t.Errorf("refused: %v", err)
	}
	tlsSrv := httptest.NewTLSServer(http.NotFoundHandler()) // self-signed
	defer tlsSrv.Close()
	u, _ = url.Parse(tlsSrv.URL)
	c = &apiClient{base: u, hc: &http.Client{}, timeout: 5 * time.Second}
	if err := c.do(context.Background(), http.MethodGet, "/v1/health", nil, nil, nil); !errors.As(err, &ce) || ce.Code != "tls_unknown_ca" || !strings.Contains(ce.Cmd, "--ca-file") {
		t.Errorf("self-signed: %v", err)
	}
	plain := httptest.NewServer(http.NotFoundHandler())
	defer plain.Close()
	u, _ = url.Parse(strings.Replace(plain.URL, "http://", "https://", 1))
	c = &apiClient{base: u, hc: &http.Client{}, timeout: 5 * time.Second}
	if err := c.do(context.Background(), http.MethodGet, "/v1/health", nil, nil, nil); !errors.As(err, &ce) || ce.Code != "tls_plain_http" {
		t.Errorf("https to http: %v", err)
	}
}

func TestParseServer(t *testing.T) {
	for in, want := range map[string]string{
		"kild.example.com":          "https://kild.example.com",
		"localhost:7680":            "http://localhost:7680",
		"192.168.1.10:7680":         "http://192.168.1.10:7680",
		"https://kild.example.com/": "https://kild.example.com",
		"http://10.0.0.2:7680/x/":   "http://10.0.0.2:7680/x",
	} {
		u, err := parseServer(in)
		if err != nil || u.String() != want {
			t.Errorf("%s: %v %v", in, u, err)
		}
	}
	if _, err := parseServer("ftp://x"); err == nil {
		t.Error("ftp must be refused")
	}
}

func TestIgnoreRules(t *testing.T) {
	ig := &ignorer{}
	for _, l := range []string{"# c", "*.log", "!keep.log", "/build", "dist/", "docs/**/*.tmp", `\#lit`} {
		if r, ok := parseIgnore("", l); ok {
			ig.rules = append(ig.rules, r)
		}
	}
	if r, ok := parseIgnore("sub", "secret.txt"); ok {
		ig.rules = append(ig.rules, r)
	}
	for _, c := range []struct {
		path string
		dir  bool
		want bool
	}{
		{"a.log", false, true}, {"x/y/a.log", false, true}, {"keep.log", false, false},
		{"build", true, true}, {"src/build", true, false}, {"dist", true, true}, {"dist", false, false},
		{"docs/a/b/c.tmp", false, true}, {"docs/c.tmp", false, true}, {"c.tmp", false, false},
		{"#lit", false, true}, {"sub/secret.txt", false, true}, {"secret.txt", false, false},
		{"node_modules", true, true}, {"a/.git", true, true}, {"main.go", false, false},
	} {
		if got := ig.ignored(c.path, c.dir); got != c.want {
			t.Errorf("%s (dir %v): got %v", c.path, c.dir, got)
		}
	}
}

func TestPack(t *testing.T) {
	dir := t.TempDir()
	write := func(p, s string) {
		p = filepath.Join(dir, filepath.FromSlash(p))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("main.go", "package main")
	write(".gitignore", "*.log\n")
	write("app.log", "x")
	write("node_modules/x/index.js", "x")
	write(".git/HEAD", "x")
	write("web/.kildignore", "dist/\n")
	write("web/dist/big.js", strings.Repeat("x", 1000))
	write("web/src/a.ts", "x")
	p, err := pack(dir, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	_, _ = p.file.Seek(0, io.SeekStart)
	gz, err := gzip.NewReader(p.file)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	var names []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
	want := []string{".gitignore", "main.go", "web/", "web/.kildignore", "web/src/", "web/src/a.ts"}
	slices.Sort(names)
	if !slices.Equal(names, want) || p.files != 4 {
		t.Errorf("packed %v (%d files), want %v", names, p.files, want)
	}
	noise := make([]byte, 64<<10)
	_, _ = rand.Read(noise) // incompressible
	write("huge.bin", string(noise))
	if p2, err := pack(dir, 1000, nil); err != nil || !p2.tooLarge {
		t.Errorf("limit not enforced: %v", err)
	} else {
		p2.close()
	}
}

func TestDotenvQuote(t *testing.T) {
	for v, want := range map[string]string{
		"plain":              "K=plain",
		"":                   "K=''",
		"has space":          "K='has space'",
		"$HOME and `x`":      "K='$HOME and `x`'",
		"it's":               `K="it's"`,
		"line1\nline2 \"q\"": `K="line1\nline2 \"q\""`,
	} {
		if got := dotenvQuote("K", v); got != want {
			t.Errorf("%q: got %s want %s", v, got, want)
		}
	}
}

func TestLogParsing(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	if got, _ := logTime("2d", now); got != "2026-12-11T12:00:00Z" {
		t.Errorf("2d: %s", got)
	}
	if got, _ := logTime("30m", now); got != "2026-12-13T11:30:00Z" {
		t.Errorf("30m: %s", got)
	}
	if _, err := logTime("yesterday", now); err == nil {
		t.Error("bad time accepted")
	}
	var a, b logLine
	_ = json.Unmarshal([]byte(`{"seq":3,"time_ms":5,"stream":"stdout","text":"hi","deployment_id":"dep_1","level":"warn"}`), &a)
	_ = json.Unmarshal([]byte(`{"seq":3,"timeMs":5,"stream":"stdout","text":"hi","deploymentId":"dep_1","level":"info"}`), &b)
	if a.TimeMs != 5 || a.DeploymentID != "dep_1" || a.Level != "warn" || b.TimeMs != 5 || b.Level != "info" {
		t.Errorf("parsed %+v %+v", a, b)
	}
	if got := sanitize("ok\x1b[31mred\x07\tend"); got != "ok[31mred\tend" {
		t.Errorf("sanitize: %q", got)
	}
}

func TestFindLinkWalksUp(t *testing.T) {
	dir := t.TempDir()
	if err := writeLink(dir, &link{ProjectName: "shop", ServiceID: "res_1"}); err != nil {
		t.Fatal(err)
	}
	deep := filepath.Join(dir, "a", "b")
	_ = os.MkdirAll(deep, 0o755)
	l, err := findLink(deep)
	if err != nil || l == nil || l.ServiceID != "res_1" {
		t.Fatalf("got %+v %v", l, err)
	}
}

func TestApplyDefaults(t *testing.T) {
	loadedConfig = &cliConfig{path: "cli.json", Settings: map[string]string{"lines": "7", "timeout": "1m"}}
	defer func() { loadedConfig = nil }()
	t.Setenv("KILD_TIMEOUT", "5s")
	var lines int
	var timeout time.Duration
	cmd := &cobra.Command{Use: "x"}
	cmd.Flags().IntVar(&lines, "lines", 100, "")
	cmd.Flags().DurationVar(&timeout, "timeout", time.Second, "")
	if err := applyDefaults(cmd); err != nil || lines != 7 || timeout != 5*time.Second {
		t.Fatalf("lines %d timeout %s err %v (env beats file, file beats default)", lines, timeout, err)
	}
	t.Setenv("KILD_TIMEOUT", "soon")
	cmd.Flags().Lookup("timeout").Changed = false
	var ce *cliError
	if err := applyDefaults(cmd); !errors.As(err, &ce) || !strings.Contains(ce.What, "KILD_TIMEOUT") {
		t.Fatalf("bad env value: %v", err)
	}
}
