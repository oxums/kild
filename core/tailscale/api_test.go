package tailscale_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/tailscale"
	"github.com/lu2000luk/kild/core/tailscale/tailscaletest"
)

// A key is for one machine, for the tag, and for no longer than asked. One that is
// anything else is revoked and handed to nobody, and no message holds a secret.
func TestNewKey(t *testing.T) {
	ctx, a := context.Background(), tailscaletest.NewAPI(t)
	c := a.Credentials().API("make a client")
	k, err := c.NewKey(ctx, []string{"tag:kild-node"}, time.Hour, "kild node kjt-1")
	if err != nil {
		t.Fatal(err)
	}
	got := a.Keys()[0]
	if k.ID != got.ID || k.Key != got.Key || got.Life != time.Hour || got.Reusable || got.Ephemeral || !got.Auto || len(got.Tags) != 1 || got.Tags[0] != "tag:kild-node" || got.Note != "kild node kjt-1" || time.Until(k.Expires) > time.Hour {
		t.Fatalf("%+v of %+v", k, got)
	}
	if err := c.RevokeKey(ctx, k.ID); err != nil || !a.Keys()[0].Revoked {
		t.Errorf("revoked: %v, %+v", err, a.Keys()[0])
	}
	if err := c.RevokeKey(ctx, "kGoneCNTRL"); err != nil {
		t.Errorf("one that is gone: %v", err)
	}
	for _, bad := range []func() (*tailscale.AuthKey, error){
		func() (*tailscale.AuthKey, error) { return c.NewKey(ctx, nil, time.Hour, "") },
		func() (*tailscale.AuthKey, error) { return c.NewKey(ctx, []string{"tag:x"}, 0, "") }, // or it lasted 90 days
	} {
		if k, err := bad(); err == nil {
			t.Errorf("%+v", k)
		}
	}
	if n := len(a.Keys()); n != 1 {
		t.Errorf("%d keys", n)
	}

	a.Longer(24 * time.Hour)
	if k, err := c.NewKey(ctx, []string{"tag:x"}, time.Hour, ""); k != nil || err == nil || !strings.Contains(err.Error(), "longer than was asked for") || !a.Keys()[1].Revoked {
		t.Errorf("one that works longer: %+v, %v", k, err)
	}
	a.Refuse("calling actor does not have enough permissions")
	_, err = c.NewKey(ctx, []string{"tag:x"}, time.Hour, "")
	if tailscale.Code(err) != "credentials" || !strings.Contains(err.Error(), "enough permissions") || !strings.HasSuffix(err.Error(), "make a client") {
		t.Errorf("no scope: %v", err)
	}
	wrong := a.Credentials()
	wrong.OAuthClientSecret = "tskey-client-wrong-1"
	if _, err := wrong.API("").NewKey(ctx, []string{"tag:x"}, time.Hour, ""); tailscale.Code(err) != "credentials" || strings.Contains(err.Error(), "wrong-1") {
		t.Errorf("a wrong secret: %v", err)
	}

	// Whatever answers there gets no command into a root shell.
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte(`{"id":"k9","key":"tskey-auth-a; rm -rf /","expires":"` + time.Now().Add(time.Minute).UTC().Format(time.RFC3339) + `"}`))
		}
	}))
	defer evil.Close()
	if k, err := (&tailscale.Credentials{APIKey: "tskey-api-x", APIBase: evil.URL}).API("").NewKey(ctx, []string{"tag:x"}, time.Hour, ""); k != nil || err == nil || strings.Contains(err.Error(), "rm -rf") {
		t.Errorf("a command as a key: %+v, %v", k, err)
	}

	// A key that is anything else than what was asked for ends at once, and nobody gets it.
	const devices = `"capabilities":{"devices":{"create":{"reusable":%s,"tags":[%s]}}}`
	soon := `"expires":"` + time.Now().Add(time.Minute).UTC().Format(time.RFC3339) + `",`
	for _, c := range []struct {
		what, answer, why string
		revokes           int
	}{
		{"more tags", `{"id":"k1","key":"tskey-auth-k1-FAKESECRET",` + soon + fmt.Sprintf(devices, "false", `"tag:admin","tag:x"`) + `}`, "for other tags", 1},
		{"no tags", `{"id":"k1","key":"tskey-auth-k1-FAKESECRET",` + soon + fmt.Sprintf(devices, "false", "") + `}`, "for other tags", 1},
		{"more than once", `{"id":"k1","key":"tskey-auth-k1-FAKESECRET",` + soon + fmt.Sprintf(devices, "true", `"tag:x"`) + `}`, "more than once", 1},
		{"no end that can be read", `{"id":"k1","key":"tskey-auth-k1-FAKESECRET","expires":"",` + fmt.Sprintf(devices, "false", `"tag:x"`) + `}`, "cannot be read", 1},
		{"no name to revoke it by", `{"key":"tskey-auth-k1-FAKESECRET",` + soon + fmt.Sprintf(devices, "false", `"tag:x"`) + `}`, "does not name it", 0},
		{"nothing", ``, "cannot be read", 0},
	} {
		revokes := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/keys/k1") {
				revokes++
				return
			}
			_, _ = w.Write([]byte(c.answer))
		}))
		k, err := (&tailscale.Credentials{APIKey: "tskey-api-x", APIBase: srv.URL}).API("").NewKey(ctx, []string{"tag:x"}, time.Hour, "")
		srv.Close()
		if k != nil || err == nil || !strings.Contains(err.Error(), c.why) || strings.Contains(err.Error(), "FAKESECRET") || revokes != c.revokes {
			t.Errorf("%s: %+v, %v, revoked %d times", c.what, k, err, revokes)
		}
		if told := strings.Contains(err.Error(), "admin/settings/keys"); told == (c.revokes == 1) {
			t.Errorf("%s: who revokes it? %v", c.what, err)
		}
	}
	if (&tailscale.Credentials{OAuthClientID: "half"}).API("") != nil {
		t.Error("an id without its secret is no access")
	}
}

// A sign-in that ran out is told apart from none, with the way to renew it.
func TestSignInRanOut(t *testing.T) {
	past, later := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	st := func(state string, at *time.Time) *tailscale.Status {
		return &tailscale.Status{BackendState: state, Self: &tailscale.Peer{KeyExpiry: at}}
	}
	if err := st("NeedsLogin", &past).Up(); tailscale.Code(err) != "login" || !strings.Contains(err.Error(), "ran out") || !strings.Contains(err.Error(), "--force-reauth") {
		t.Errorf("%v", err)
	}
	for _, s := range []*tailscale.Status{st("NeedsLogin", nil), st("NeedsLogin", &later), {BackendState: "NeedsLogin"}} {
		if err := s.Up(); strings.Contains(err.Error(), "ran out") || s.Over() {
			t.Errorf("%v", err)
		}
	}
	if err := st("Running", &past).Up(); err != nil {
		t.Errorf("%v", err)
	}
}
