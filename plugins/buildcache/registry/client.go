package registry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// client speaks the parts of the OCI Distribution API that measuring and
// cleaning caches need, with Basic auth and the Bearer token challenge
// (https://distribution.github.io/distribution/spec/auth/token/) for external
// registries such as GHCR or Docker Hub.
type client struct {
	host, base string
	user, pass string
	hc         *http.Client

	mu     sync.Mutex
	tokens map[string]string // Bearer tokens by challenge scope
}

func newClient(cfg Config) *client {
	scheme := "https"
	if cfg.Insecure {
		scheme = "http"
	}
	return &client{host: cfg.Registry, base: scheme + "://" + cfg.Registry, user: cfg.Username, pass: cfg.Password,
		hc: &http.Client{Timeout: time.Duration(cfg.RequestTimeoutSeconds) * time.Second}, tokens: map[string]string{}}
}

// Manifest types BuildKit writes for registry caches: an image manifest
// (image-manifest=true) or an index (false), OCI or Docker flavoured.
var manifestTypes = strings.Join([]string{
	"application/vnd.oci.image.manifest.v1+json", "application/vnd.oci.image.index.v1+json",
	"application/vnd.docker.distribution.manifest.v2+json", "application/vnd.docker.distribution.manifest.list.v2+json",
}, ", ")

// do sends one request, answering a Bearer challenge once.
func (c *client) do(ctx context.Context, method, path, accept string) (*http.Response, error) {
	send := func(token string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, c.base+path, nil)
		if err != nil {
			return nil, err
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		switch {
		case token != "":
			req.Header.Set("Authorization", "Bearer "+token)
		case c.user != "":
			req.SetBasicAuth(c.user, c.pass)
		}
		res, err := c.hc.Do(req)
		if err != nil {
			return nil, c.netErr(err)
		}
		return res, nil
	}
	c.mu.Lock()
	scopeKey := method + " " + path
	token := c.tokens[scopeKey]
	c.mu.Unlock()
	res, err := send(token)
	if err != nil || res.StatusCode != http.StatusUnauthorized {
		return res, err
	}
	ch := parseChallenge(res.Header.Get("WWW-Authenticate"))
	if ch["realm"] == "" {
		return res, nil // Basic (or no) challenge: the caller reports the 401
	}
	drain(res)
	token, err = c.fetchToken(ctx, ch)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.tokens[scopeKey] = token
	c.mu.Unlock()
	return send(token)
}

var challengeRe = regexp.MustCompile(`(\w+)="([^"]*)"`)

// parseChallenge reads a Bearer WWW-Authenticate header; others give nil.
func parseChallenge(h string) map[string]string {
	scheme, rest, _ := strings.Cut(h, " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return nil
	}
	out := map[string]string{}
	for _, m := range challengeRe.FindAllStringSubmatch(rest, -1) {
		out[strings.ToLower(m[1])] = m[2]
	}
	return out
}

func (c *client) fetchToken(ctx context.Context, ch map[string]string) (string, error) {
	u, err := url.Parse(ch["realm"])
	if err != nil {
		return "", fmt.Errorf("the registry %s sent a token realm %q that is not a URL: %w", c.host, ch["realm"], err)
	}
	q := u.Query()
	for _, k := range []string{"service", "scope"} {
		if ch[k] != "" {
			q.Set(k, ch[k])
		}
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	if c.user != "" {
		req.SetBasicAuth(c.user, c.pass)
	}
	res, err := c.hc.Do(req)
	if err != nil {
		return "", c.netErr(err)
	}
	defer drain(res)
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the registry %s refused a token for %q (%s at %s): check username and password (for GHCR a token with read:packages and delete:packages)", c.host, ch["scope"], res.Status, u.Host)
	}
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&t); err != nil {
		return "", fmt.Errorf("read the token from %s: %w", u.Host, err)
	}
	if t.Token == "" {
		t.Token = t.AccessToken
	}
	return t.Token, nil
}

func (c *client) netErr(err error) error {
	var hint string
	switch {
	case errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "Client.Timeout"):
		hint = "it did not answer in time: check that it is up, or raise requestTimeoutSeconds"
	case strings.Contains(err.Error(), "server gave HTTP response to HTTPS client"):
		hint = "it speaks plain HTTP: turn on the insecure setting"
	case strings.Contains(err.Error(), "malformed HTTP response") || strings.Contains(err.Error(), "first record does not look like a TLS handshake"):
		hint = "the protocol does not match: turn the insecure setting off for HTTPS registries, on for plain HTTP"
	default:
		hint = "check that it is running and the registry setting (host:port) is right; for Kild's embedded registry, that registry.enabled is on"
	}
	return fmt.Errorf("could not reach the registry %s: %w. %s", c.host, err, hint)
}

// regErr turns a failed response into an error that says what to do.
func (c *client) regErr(res *http.Response, action string) error {
	defer drain(res)
	var body struct {
		Errors []struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	_ = json.NewDecoder(io.LimitReader(res.Body, 1<<16)).Decode(&body) // not JSON: the status says enough
	detail := res.Status
	if len(body.Errors) > 0 {
		detail += " " + body.Errors[0].Code + ": " + body.Errors[0].Message
	}
	hint := ""
	switch res.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		hint = " Set username and password to a login that may read and delete in this repository."
	case http.StatusMethodNotAllowed:
		hint = " The registry does not allow deleting manifests: enable deletes (for the distribution registry, REGISTRY_STORAGE_DELETE_ENABLED=true), or clean this cache in the registry's own UI."
	}
	if len(body.Errors) > 0 && body.Errors[0].Code == "UNSUPPORTED" && hint == "" {
		hint = " The registry does not support this: for deletes, enable them (for the distribution registry, REGISTRY_STORAGE_DELETE_ENABLED=true)."
	}
	return fmt.Errorf("%s on the registry %s: %s.%s", action, c.host, detail, hint)
}

func drain(res *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
	_ = res.Body.Close()
}

func (c *client) ping(ctx context.Context) error {
	res, err := c.do(ctx, http.MethodGet, "/v2/", "")
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		return c.regErr(res, "check the registry")
	}
	drain(res)
	return nil
}

// manifest returns the bytes a cache manifest references (itself, its config
// and its layers or child blobs) and its digest. A missing manifest (nothing
// exported yet, or already deleted) is 0 bytes and no digest.
func (c *client) manifest(ctx context.Context, repo, tag string) (uint64, string, error) {
	res, err := c.do(ctx, http.MethodGet, "/v2/"+repo+"/manifests/"+tag, manifestTypes)
	if err != nil {
		return 0, "", err
	}
	if res.StatusCode == http.StatusNotFound {
		drain(res)
		return 0, "", nil
	}
	if res.StatusCode != http.StatusOK {
		return 0, "", c.regErr(res, "read the cache manifest "+repo+":"+tag)
	}
	defer drain(res)
	body, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return 0, "", fmt.Errorf("read the cache manifest %s:%s from %s: %w", repo, tag, c.host, err)
	}
	var m struct {
		Config    *struct{ Size int64 }  `json:"config"`
		Layers    []struct{ Size int64 } `json:"layers"`
		Manifests []struct{ Size int64 } `json:"manifests"`
	}
	if err := json.Unmarshal(body, &m); err != nil {
		return 0, "", fmt.Errorf("the cache manifest %s:%s on %s is not JSON (%w): delete it in the registry and rebuild", repo, tag, c.host, err)
	}
	n := int64(len(body))
	if m.Config != nil {
		n += m.Config.Size
	}
	for _, l := range m.Layers {
		n += l.Size
	}
	for _, l := range m.Manifests {
		n += l.Size
	}
	dg := res.Header.Get("Docker-Content-Digest")
	if dg == "" {
		sum := sha256.Sum256(body)
		dg = "sha256:" + hex.EncodeToString(sum[:])
	}
	return uint64(max(n, 0)), dg, nil //nolint:gosec // clamped
}

// deleteManifest deletes a manifest by digest; already gone is fine.
func (c *client) deleteManifest(ctx context.Context, repo, digest string) error {
	res, err := c.do(ctx, http.MethodDelete, "/v2/"+repo+"/manifests/"+digest, "")
	if err != nil {
		return err
	}
	switch res.StatusCode {
	case http.StatusAccepted, http.StatusOK, http.StatusNoContent, http.StatusNotFound:
		drain(res)
		return nil
	}
	return c.regErr(res, "delete the cache manifest "+repo+"@"+digest)
}
