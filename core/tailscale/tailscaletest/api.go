package tailscaletest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/tailscale"
)

// API is a stand-in for the part of Tailscale's API that makes auth keys, with the shapes
// of its published description. The OAuth client "client" with the secret Secret may use it.
type API struct {
	URL string

	mu      sync.Mutex
	keys    []*Key
	refusal string        // what every call about keys is refused with
	longer  time.Duration // keys work this much longer than asked for
	revokes int
	during  func() // while a key is made, before it is answered
}

// Secret is the OAuth client's.
const Secret = "tskey-client-fake-0123456789"

// Key is one that the stand-in made.
type Key struct {
	ID, Key, Note             string
	Tags                      []string
	Life                      time.Duration
	Reusable, Ephemeral, Auto bool
	Revoked                   bool
}

// NewAPI starts one.
func NewAPI(t testing.TB) *API {
	t.Helper()
	a := &API{}
	srv := httptest.NewServer(http.HandlerFunc(a.serve))
	t.Cleanup(srv.Close)
	a.URL = srv.URL
	return a
}

// Credentials are what a component's config holds for it.
func (a *API) Credentials() *tailscale.Credentials {
	return &tailscale.Credentials{OAuthClientID: "client", OAuthClientSecret: Secret, APIBase: a.URL}
}

// Keys are those it made, oldest first.
func (a *API) Keys() []Key {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []Key{}
	for _, k := range a.keys {
		out = append(out, *k)
	}
	return out
}

// Refuse has it refuse every call about keys, "" for none.
func (a *API) Refuse(why string) { a.mu.Lock(); a.refusal = why; a.mu.Unlock() }

// Longer has its keys work longer than asked for.
func (a *API) Longer(d time.Duration) { a.mu.Lock(); a.longer = d; a.mu.Unlock() }

// During runs f while it makes the next key.
func (a *API) During(f func()) { a.mu.Lock(); a.during = f; a.mu.Unlock() }

// Revokes counts the calls that revoke a key.
func (a *API) Revokes() int { a.mu.Lock(); defer a.mu.Unlock(); return a.revokes }

func (a *API) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	refusal := a.refusal // not what changes while it makes a key
	if f := a.during; f != nil && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/keys") {
		a.during = nil
		a.mu.Unlock()
		f()
		a.mu.Lock()
	}
	say := func(code int, v any) { w.WriteHeader(code); _ = json.NewEncoder(w).Encode(v) }
	no := func(code int, why string) { say(code, map[string]string{"message": why}) }
	if r.URL.Path == "/api/v2/oauth/token" {
		if r.FormValue("client_secret") != Secret {
			no(http.StatusUnauthorized, "API token invalid")
			return
		}
		say(http.StatusOK, map[string]any{"access_token": "tskey-api-fake", "token_type": "Bearer", "expires_in": 3600})
		return
	}
	id, one := strings.CutPrefix(r.URL.Path, "/api/v2/tailnet/-/keys/")
	revokes := one && r.Method == http.MethodDelete
	if revokes {
		a.revokes++
	}
	switch {
	case r.Header.Get("Authorization") != "Bearer tskey-api-fake":
		no(http.StatusUnauthorized, "API token invalid")
	case refusal != "":
		no(http.StatusForbidden, refusal)
	case revokes:
		i := slices.IndexFunc(a.keys, func(k *Key) bool { return k.ID == id })
		if i < 0 {
			no(http.StatusNotFound, "not found")
			return
		}
		a.keys[i].Revoked = true
		say(http.StatusOK, nil)
	case r.Method == http.MethodPost && r.URL.Path == "/api/v2/tailnet/-/keys":
		var in struct {
			Capabilities struct {
				Devices struct {
					Create struct {
						Reusable, Ephemeral, Preauthorized bool
						Tags                               []string
					}
				}
			}
			ExpirySeconds int
			Description   string
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil {
			no(http.StatusBadRequest, "not JSON")
			return
		}
		if in.ExpirySeconds == 0 {
			in.ExpirySeconds = 7776000
		}
		c, now := in.Capabilities.Devices.Create, time.Now().UTC().Truncate(time.Second)
		k := &Key{ID: fmt.Sprintf("k%dCNTRL", len(a.keys)+1), Note: in.Description, Tags: c.Tags, Life: time.Duration(in.ExpirySeconds) * time.Second, Reusable: c.Reusable, Ephemeral: c.Ephemeral, Auto: c.Preauthorized}
		k.Key = "tskey-auth-" + k.ID + "-FAKESECRET"
		a.keys = append(a.keys, k)
		say(http.StatusOK, map[string]any{"id": k.ID, "key": k.Key, "created": now, "expires": now.Add(k.Life + a.longer), "description": k.Note,
			"capabilities": map[string]any{"devices": map[string]any{"create": map[string]any{"reusable": c.Reusable, "ephemeral": c.Ephemeral, "preauthorized": c.Preauthorized, "tags": c.Tags}}}})
	default:
		no(http.StatusNotFound, "not found")
	}
}
