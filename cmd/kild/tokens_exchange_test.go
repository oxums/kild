package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeActions serves ACTIONS_ID_TOKEN_REQUEST_URL: checks the bearer and audience.
func fakeActions(t *testing.T, wantAud string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "bearer req-token" || r.URL.Query().Get("audience") != wantAud || r.URL.Query().Get("api-version") != "2.0" {
			http.Error(w, "bad request", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"count": 1, "value": "header.payload-for-" + wantAud + ".sig"})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", srv.URL+"/token?api-version=2.0")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "req-token")
	t.Setenv("GITHUB_ACTIONS", "")
}

// fakeExchange is a Kild server's /v1/tokens/exchange.
func fakeExchange(t *testing.T, calls *atomic.Int32, answer func(form url.Values) (int, any)) *apiClient {
	return testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/tokens/exchange" || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" || r.Header.Get("Authorization") != "" {
			http.Error(w, "unexpected "+r.URL.Path, http.StatusTeapot)
			return
		}
		calls.Add(1)
		_ = r.ParseForm()
		status, body := answer(r.PostForm)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	})
}

func TestExchangeInGitHubActions(t *testing.T) {
	fakeActions(t, "kild")
	var calls atomic.Int32
	c := fakeExchange(t, &calls, func(f url.Values) (int, any) {
		if f.Get("grant_type") != "urn:ietf:params:oauth:grant-type:token-exchange" || f.Get("subject_token") != "header.payload-for-kild.sig" ||
			f.Get("subject_token_type") != "urn:ietf:params:oauth:token-type:jwt" || f.Get("trust_id") != "trust_1" {
			return 400, map[string]any{"error": "invalid_request", "error_description": "bad form " + f.Encode()}
		}
		return 200, map[string]any{"access_token": "kild_fed_x", "token_type": "Bearer", "expires_in": 900, "kild_trust_id": "trust_1"}
	})
	c.token = ""
	res, err := exchangeOIDC(context.Background(), c, exchangeOpts{trustID: "trust_1", audience: "kild"})
	if err != nil || res.AccessToken != "kild_fed_x" || time.Until(res.ExpiresAt) < 14*time.Minute {
		t.Fatalf("exchange: %+v %v", res, err)
	}

	// Automatic: no token, KILD_TRUST_ID set → exchanged once, then cached for the job.
	t.Setenv("KILD_TRUST_ID", "trust_1")
	t.Setenv("RUNNER_TEMP", t.TempDir())
	for range 2 {
		c.token = ""
		if err := c.autoExchange(context.Background()); err != nil || c.token != "kild_fed_x" || !c.tokenEnv {
			t.Fatalf("auto exchange: %q %v", c.token, err)
		}
	}
	if n := calls.Load(); n != 2 { // one explicit + one automatic (the second automatic one hit the cache)
		t.Fatalf("exchanges: %d", n)
	}
	// A saved or given token wins: no exchange.
	c.token = "kild_pat_saved"
	if err := c.autoExchange(context.Background()); err != nil || c.token != "kild_pat_saved" || calls.Load() != 2 {
		t.Fatalf("token present: %q %v %d", c.token, err, calls.Load())
	}
}

func TestExchangeErrors(t *testing.T) {
	// Not in Actions and no KILD_OIDC_TOKEN: explain the permission.
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "")
	t.Setenv("GITHUB_ACTIONS", "true")
	var calls atomic.Int32
	c := fakeExchange(t, &calls, func(url.Values) (int, any) {
		return 409, map[string]any{"error": "invalid_target", "error_description": "2 trust rules accept this token.", "kild_what": "2 trust rules accept this token",
			"kild_why": "Kild won't guess.", "kild_fix": "pass trust_id", "kild_matches": []map[string]string{{"id": "trust_a", "name": "main"}, {"id": "trust_b", "name": "any"}}}
	})
	_, err := exchangeOIDC(context.Background(), c, exchangeOpts{})
	var ce *cliError
	if !errors.As(err, &ce) || ce.Code != "no_oidc_token" || !strings.Contains(ce.Cmd, "id-token: write") || !strings.Contains(ce.Why, "id-token permission") {
		t.Fatalf("no token: %+v", ce)
	}
	// Several rules: the fix lists KILD_TRUST_ID lines to copy.
	_, err = exchangeOIDC(context.Background(), c, exchangeOpts{oidcToken: "a.b.c"})
	if !errors.As(err, &ce) || ce.Code != "invalid_target" || !strings.Contains(ce.Cmd, "KILD_TRUST_ID=trust_a") || !strings.Contains(ce.Cmd, "trust_b") {
		t.Fatalf("409: %+v", ce)
	}
	// GitHub refuses (no permission): a clear error.
	fakeActions(t, "kild")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "wrong")
	_, err = exchangeOIDC(context.Background(), c, exchangeOpts{audience: "kild"})
	if !errors.As(err, &ce) || ce.Code != "oidc_request" {
		t.Fatalf("github refused: %+v", ce)
	}
}

func TestParseLifetimeAndGithubRule(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	for in, want := range map[string]time.Duration{"30d": 30 * 24 * time.Hour, "12h": 12 * time.Hour, "1.5d": 36 * time.Hour} {
		got, err := parseLifetime(in, now)
		if err != nil || got.Sub(now) != want {
			t.Errorf("%s: %v %v", in, got, err)
		}
	}
	for _, in := range []string{"-1d", "2020-01-01", "soon"} {
		if _, err := parseLifetime(in, now); err == nil {
			t.Errorf("%s accepted", in)
		}
	}
	for _, c := range []struct {
		f    trustCreateFlags
		want string
	}{
		{trustCreateFlags{github: "acme/shop"}, "repo:*:ref:refs/heads/main"},
		{trustCreateFlags{github: "https://github.com/acme/shop", tag: "v*"}, "repo:*:ref:refs/tags/v*"},
		{trustCreateFlags{github: "acme/shop", ghEnv: "prod:eu"}, "repo:*:environment:prod%3Aeu"},
		{trustCreateFlags{github: "acme/shop", pullRequest: true}, "repo:*:pull_request"},
	} {
		f, want := c.f, c.want
		sub, claims, err := githubRule(f)
		if err != nil || sub != want || claims["repository"] != "acme/shop" {
			t.Errorf("%+v: %q %v %v", f, sub, claims, err)
		}
	}
	if _, _, err := githubRule(trustCreateFlags{github: "acme"}); err == nil {
		t.Error("owner without repo accepted")
	}
	if _, _, err := githubRule(trustCreateFlags{github: "acme/shop", branch: "main", tag: "v1"}); err == nil {
		t.Error("two triggers accepted")
	}
}
