package main

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func noSleep(t *testing.T) *[]time.Duration {
	var waits []time.Duration
	old := deviceSleep
	deviceSleep = func(ctx context.Context, d time.Duration) error { waits = append(waits, d); return ctx.Err() }
	t.Cleanup(func() { deviceSleep = old })
	return &waits
}

func TestDeviceLinkPollsUntilApproved(t *testing.T) {
	waits := noSleep(t)
	t.Setenv("SSH_CONNECTION", "1") // never start a real browser in tests
	var polls atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Header.Get("Authorization") != "" {
			t.Error("a token was sent to a public endpoint")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/auth/device":
			if r.PostForm.Get("hostname") != "box" || r.PostForm.Get("scope") != "read deploy" || r.PostForm.Get("lifetime") != "3600" {
				t.Errorf("start form %v", r.PostForm)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"device_code": "kdc_X", "user_code": "WDJB-MJHT", "verification_uri": "https://k/cli/authorize",
				"verification_uri_complete": "https://k/cli/authorize?code=WDJB-MJHT", "expires_in": 600, "interval": 5})
		case "/v1/tokens/exchange":
			if r.PostForm.Get("grant_type") != grantDeviceCode || r.PostForm.Get("device_code") != "kdc_X" {
				t.Errorf("poll form %v", r.PostForm)
			}
			switch polls.Add(1) {
			case 1:
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"authorization_pending"}`))
			case 2:
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"slow_down"}`))
			default:
				_, _ = w.Write([]byte(`{"access_token":"kild_pat_new","expires_in":3600,"scope":"read deploy","kild_token_id":"tok_1","kild_token_name":"kild CLI on box",` +
					`"kild_expires_at":"2027-03-19T10:00:00Z","kild_user":{"id":"usr_1","email":"ada@example.com","name":"Ada","role":"admin"}}`))
			}
		}
	})
	c.token = "kild_pat_old"
	var shown deviceCode
	res, err := deviceLink(context.Background(), c, deviceLinkOpts{Scopes: []string{"read", "deploy"}, Lifetime: time.Hour, Hostname: "box", OnCode: func(d deviceCode) { shown = d }})
	if err != nil {
		t.Fatal(err)
	}
	if shown.UserCode != "WDJB-MJHT" || shown.Opened || shown.VerificationURIComplete == "" {
		t.Fatalf("shown %+v", shown)
	}
	if res.Token != "kild_pat_new" || res.TokenID != "tok_1" || res.User.Email != "ada@example.com" || res.ExpiresAt.Year() != 2027 || len(res.Scopes) != 2 {
		t.Fatalf("result %+v", res)
	}
	want := []time.Duration{5 * time.Second, 5 * time.Second, 10 * time.Second}
	if len(*waits) != 3 || (*waits)[0] != want[0] || (*waits)[1] != want[1] || (*waits)[2] != want[2] {
		t.Fatalf("waits %v, want %v", *waits, want)
	}
}
