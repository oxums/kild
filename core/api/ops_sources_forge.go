package api

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"golang.org/x/crypto/ssh"

	"github.com/lu2000luk/kild/core/config"
)

// Forge sources (g/gitlab, g/gitea, g/git; docs/29-p3-sources.md): signing an
// instance in with OAuth, and making an SSH deploy key for g/git. Everything
// else (instances, their settings) is the generic component API.
//
// OAuth is RFC 6749's authorization-code flow: the state is random, single
// use, bound to the admin who started it and short-lived (RFC 6749 §10.12).
// The component keeps the rotating token pair; the server never sees it.

var (
	setForgeOAuthStateTTL = config.NewDuration("sources.forge.oauth_state_ttl", 10*time.Minute, config.UnitOf("ms"), config.Range(60_000, 3_600_000),
		config.Desc("OAuth sign-in window", "How long a GitLab or Gitea sign-in link works after Sign in is pressed."))
	setForgeTimeout = config.NewDuration("sources.forge.timeout", 30*time.Second, config.UnitOf("ms"), config.Range(1000, 600_000),
		config.Desc("Forge request timeout", "How long a GitLab, Gitea or git source component may take to answer a sign-in or status request, or a repository picker."))
)

const forgeCallbackPath = "/v1/sources/oauth/callback"

type forgeOAuthState struct {
	instance, userID, redirect, origin string
	expires                            time.Time
}

type forgeOAuth struct {
	mu     sync.Mutex
	states map[string]forgeOAuthState
}

// ForgeOAuthStatus is a source instance's OAuth sign-in.
type ForgeOAuthStatus struct {
	Enabled   bool   `json:"enabled" doc:"The instance has an OAuth application (client id and secret)."`
	Connected bool   `json:"connected" doc:"Signed in: the component holds a token pair and refreshes it."`
	Login     string `json:"login" doc:"The account it is signed in as."`
}

// DeployKey is a fresh SSH key pair for a g/git instance.
type DeployKey struct {
	PrivateKey string `json:"privateKey" doc:"OpenSSH private key: paste it into the g/git instance's SSH private key field. Kild does not keep it."`
	PublicKey  string `json:"publicKey" doc:"Add it as a read-only deploy key on the repository's host."`
}

func (s *Server) registerSourcesForge() {
	fo := &forgeOAuth{states: map[string]forgeOAuthState{}}
	tags := []string{"Sources"}
	type instIn struct {
		Instance string `path:"instance" doc:"A g/gitlab or g/gitea instance id."`
	}

	huma.Register(s.api, huma.Operation{OperationID: "get-source-oauth", Method: http.MethodGet, Path: "/v1/sources/{instance}/oauth", Tags: tags,
		Summary: "A forge source's OAuth sign-in"},
		func(ctx context.Context, in *instIn) (*struct{ Body ForgeOAuthStatus }, error) {
			if err := s.forgeInstance(ctx, in.Instance); err != nil {
				return nil, s.fail(err)
			}
			var st ForgeOAuthStatus
			if err := s.forgeCall(ctx, in.Instance, http.MethodGet, "/oauth/status", nil, &st); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body ForgeOAuthStatus }{st}, nil
		})

	type startOut struct {
		Body struct {
			URL string `json:"url" doc:"Open it in the browser; the forge sends the admin back to this server."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "start-source-oauth", Method: http.MethodPost, Path: "/v1/sources/{instance}/oauth/start", Tags: tags,
		Summary:     "Start signing a forge source in with OAuth",
		Description: "Returns the forge's consent page. Register this server's callback (" + forgeCallbackPath + " under build.callback_url, else build.public_url) as the OAuth application's redirect URI."},
		func(ctx context.Context, in *instIn) (*startOut, error) {
			if err := s.forgeInstance(ctx, in.Instance); err != nil {
				return nil, s.fail(err)
			}
			p, _ := me(ctx)
			state := randHex(24)
			redirect := s.forgeCallbackBase(ctx) + forgeCallbackPath
			var res struct {
				URL string `json:"url"`
			}
			if err := s.forgeCall(ctx, in.Instance, http.MethodPost, "/oauth/url", map[string]string{"RedirectURI": redirect, "State": state}, &res); err != nil {
				return nil, s.fail(err)
			}
			fo.mu.Lock()
			now := time.Now()
			for k, v := range fo.states {
				if now.After(v.expires) {
					delete(fo.states, k)
				}
			}
			fo.states[state] = forgeOAuthState{instance: in.Instance, userID: p.User.ID, redirect: redirect, origin: requestBase(ctx),
				expires: now.Add(setForgeOAuthStateTTL.Get(s.cfg, config.Instance))}
			fo.mu.Unlock()
			out := &startOut{}
			out.Body.URL = res.URL
			return out, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "forget-source-oauth", Method: http.MethodPost, Path: "/v1/sources/{instance}/oauth/forget", Tags: tags,
		Summary: "Sign a forge source out", Description: "Drops the token pair the component holds. Revoke the application on the forge too if it should lose access now."},
		func(ctx context.Context, in *instIn) (*struct{}, error) {
			if err := s.forgeInstance(ctx, in.Instance); err != nil {
				return nil, s.fail(err)
			}
			return nil, s.fail(s.forgeCall(ctx, in.Instance, http.MethodPost, "/oauth/forget", nil, nil))
		})

	s.mux.HandleFunc("GET "+forgeCallbackPath, func(w http.ResponseWriter, r *http.Request) {
		fail := func(status int, detail string) {
			writeProblem(w, status, "source_oauth_failed", "Signing the source in failed", detail)
		}
		q := r.URL.Query()
		fo.mu.Lock()
		st, ok := fo.states[q.Get("state")]
		if to := sessionOrigin(r, st.origin); ok && to != "" {
			fo.mu.Unlock()
			http.Redirect(w, r, to+r.URL.RequestURI(), http.StatusFound) // landed at the callback address: finish in the session that started it
			return
		}
		delete(fo.states, q.Get("state"))
		fo.mu.Unlock()
		if !ok || time.Now().After(st.expires) {
			fail(http.StatusBadRequest, "This sign-in link is unknown or expired (it works once, within sources.forge.oauth_state_ttl). Press Sign in again in Settings → GitLab, Gitea & git.")
			return
		}
		if p := principalFrom(r.Context()); p == nil || p.User.ID != st.userID {
			fail(http.StatusForbidden, "Finish signing in in the browser session that started it, signed in to Kild as the same admin.")
			return
		}
		if e := q.Get("error"); e != "" {
			fail(http.StatusBadRequest, fmt.Sprintf("The forge refused the sign-in (%s: %s). Press Sign in again and approve the access request.", e, q.Get("error_description")))
			return
		}
		if q.Get("code") == "" {
			fail(http.StatusBadRequest, "The forge sent no code. Press Sign in again.")
			return
		}
		var res struct {
			Login string `json:"login"`
		}
		if err := s.forgeCall(r.Context(), st.instance, http.MethodPost, "/oauth/exchange", map[string]string{"Code": q.Get("code"), "RedirectURI": st.redirect}, &res); err != nil {
			fail(http.StatusBadGateway, err.Error())
			return
		}
		s.log.Info("source signed in with OAuth", "instance", st.instance, "login", res.Login)
		http.Redirect(w, r, "/settings?section=sources.forge&signedIn="+url.QueryEscape(st.instance), http.StatusFound)
	})

	huma.Register(s.api, huma.Operation{OperationID: "create-deploy-key", Method: http.MethodPost, Path: "/v1/sources/deploy-keys", Tags: tags,
		Summary:     "Make an SSH deploy key for g/git",
		Description: "A new ed25519 key pair. Kild does not store it: put the private key into a g/git instance and the public key on the repository host."},
		func(ctx context.Context, _ *empty) (*struct{ Body DeployKey }, error) {
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			k, err := newDeployKey("kild-deploy-key")
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body DeployKey }{k}, nil
		})
}

// newDeployKey makes an ed25519 key pair in OpenSSH formats.
func newDeployKey(comment string) (DeployKey, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return DeployKey{}, err
	}
	block, err := ssh.MarshalPrivateKey(priv, comment)
	if err != nil {
		return DeployKey{}, err
	}
	spub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return DeployKey{}, err
	}
	return DeployKey{
		PrivateKey: string(pem.EncodeToMemory(block)),
		PublicKey:  strings.TrimSpace(string(ssh.MarshalAuthorizedKey(spub))) + " " + comment,
	}, nil
}

// forgeInstance checks the caller may manage components and the instance is an OAuth-capable forge.
func (s *Server) forgeInstance(ctx context.Context, id string) error {
	if err := s.admin(ctx); err != nil {
		return err
	}
	snap, err := s.host.Get(id)
	if err != nil {
		return problem(http.StatusNotFound, "not_found", "No such source", fmt.Sprintf("No component instance %q. List them with GET /v1/components.", id))
	}
	if snap.Component != "g/gitlab" && snap.Component != "g/gitea" {
		return problem(http.StatusBadRequest, "not_a_forge", "This source has no OAuth sign-in",
			fmt.Sprintf("%s is %s; OAuth sign-in exists for g/gitlab and g/gitea. Use a token in the instance settings instead.", id, snap.Component))
	}
	return nil
}

// forgeCall sends a request to a source instance's own routes (plugins/internal/forge MountOAuth).
func (s *Server) forgeCall(ctx context.Context, inst, method, path string, body, out any) error {
	bad := func(msg string) error {
		return problem(http.StatusBadGateway, "source_failed", "The source component could not do that", msg)
	}
	conn, err := s.host.Conn(inst)
	if err != nil {
		return bad(fmt.Sprintf("the source %s is not running (%v); start it in Settings → Components", inst, err))
	}
	ctx, cancel := context.WithTimeout(ctx, setForgeTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, conn.BaseURL+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := conn.HTTPClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return bad(fmt.Sprintf("the source did not answer within sources.forge.timeout (%s); retry, or raise it", setForgeTimeout.Get(s.cfg, config.Instance)))
		}
		return bad(err.Error())
	}
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return err
	}
	if res.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		if e.Error == "" && res.StatusCode == http.StatusNotFound {
			return bad("this source component has no OAuth routes; update Kild")
		}
		return bad(firstNonEmpty(e.Error, fmt.Sprintf("the source component answered %d", res.StatusCode)))
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	return json.Unmarshal(data, out)
}
