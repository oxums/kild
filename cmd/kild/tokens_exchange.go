package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// OIDC federation on the CLI side: get the CI job's OIDC token and exchange it
// at POST /v1/tokens/exchange (RFC 8693) for a short-lived Kild token.

const defaultAudience = "kild"

type exchangeResult struct {
	AccessToken   string    `json:"access_token"`
	TokenType     string    `json:"token_type"`
	ExpiresIn     int       `json:"expires_in"`
	Scope         string    `json:"scope,omitempty"`
	TokenID       string    `json:"kild_token_id"`
	TrustID       string    `json:"kild_trust_id"`
	ProjectID     string    `json:"kild_project_id"`
	EnvironmentID string    `json:"kild_environment_id,omitempty"`
	ExpiresAt     time.Time `json:"expiresAt"`
}

type exchangeOpts struct {
	trustID, audience, scope, oidcToken string
}

// noAutoExchange: set by kild auth exchange, which exchanges explicitly.
var noAutoExchange bool

func init() {
	authCmd := &cobra.Command{
		Use:   "auth",
		Short: "Authenticate CI with OIDC instead of a stored token",
		Args:  cobra.NoArgs,
	}
	var o exchangeOpts
	var githubEnv, export bool
	exchange := &cobra.Command{
		Use:   "exchange",
		Short: "Exchange the CI job's OIDC token for a short-lived Kild token",
		Long: `Gets this CI job's OIDC token and exchanges it for a Kild token under a project's trust
rule (kild tokens trust create). Nothing long-lived is stored in CI.

Where the OIDC token comes from:
  GitHub Actions   requested with ACTIONS_ID_TOKEN_REQUEST_URL/_TOKEN (the job needs
                   permissions: id-token: write) for --audience
  anything else    --oidc-token <jwt|-> or KILD_OIDC_TOKEN (GitLab: id_tokens; CircleCI:
                   $CIRCLE_OIDC_TOKEN_V2; Buildkite: buildkite-agent oidc request-token)

Prints the token on stdout (for $(…)), or with --github-env adds KILD_TOKEN to later
steps (masked in logs). Simpler still: set KILD_URL and KILD_TRUST_ID in the workflow and
every kild command exchanges on its own when KILD_TOKEN is unset.`,
		Example: `  kild auth exchange --trust-id trust_01J… --github-env
  export KILD_TOKEN="$(kild auth exchange --trust-id trust_01J…)"
  KILD_OIDC_TOKEN="$GITLAB_OIDC_TOKEN" kild auth exchange --json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			noAutoExchange = true
			c, err := newClient(cmd, false)
			if err != nil {
				return err
			}
			res, err := exchangeOIDC(cmd.Context(), c, o)
			if err != nil {
				return err
			}
			return printExchange(res, githubEnv, export)
		},
	}
	f := exchange.Flags()
	f.StringVar(&o.trustID, "trust-id", "", "the trust rule to use (needed when several match); env KILD_TRUST_ID")
	f.StringVar(&o.audience, "audience", defaultAudience, "audience to request the OIDC token for (the rule's audience); env KILD_AUDIENCE")
	f.StringVar(&o.scope, "scope", "", "narrower scopes, space-separated (default: the rule's); env KILD_SCOPE")
	f.StringVar(&o.oidcToken, "oidc-token", "", "the OIDC token itself (- reads stdin) instead of asking GitHub Actions; env KILD_OIDC_TOKEN")
	f.BoolVar(&githubEnv, "github-env", false, "append KILD_TOKEN to $GITHUB_ENV for later steps and mask it in logs")
	f.BoolVar(&export, "export", false, "print `export KILD_TOKEN=…` for eval")
	authCmd.AddCommand(cli(clientFlags(exchange)))
	root.AddCommand(authCmd)
}

func printExchange(res *exchangeResult, githubEnv, export bool) error {
	switch {
	case githubEnv:
		path := os.Getenv("GITHUB_ENV")
		if path == "" {
			return &cliError{What: "GITHUB_ENV is not set", Why: "--github-env only works inside a GitHub Actions step.", Fix: "Outside Actions, capture the token instead:", Cmd: `export KILD_TOKEN="$(kild auth exchange)"`, Code: "usage"}
		}
		fmt.Println("::add-mask::" + res.AccessToken) // before anything could print it
		fh, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
		if err != nil {
			return &cliError{What: "Can't write GITHUB_ENV", Why: err.Error(), Fix: "Capture the token instead:", Cmd: `echo "KILD_TOKEN=$(kild auth exchange)" >> "$GITHUB_ENV"`, Code: "github_env"}
		}
		defer func() { _ = fh.Close() }()
		if _, err := fmt.Fprintf(fh, "KILD_TOKEN=%s\n", res.AccessToken); err != nil {
			return err
		}
		if flagJSON {
			res.AccessToken = ""
			return printJSON(res)
		}
		stderr.step("auth", gOK, fmt.Sprintf("KILD_TOKEN is set for the next steps%s", stderr.paint(rDim, stderr.dot()+"expires in "+(time.Duration(res.ExpiresIn)*time.Second).String()+stderr.dot()+res.TrustID)))
		return nil
	case flagJSON:
		return printJSON(res)
	case export:
		fmt.Printf("export KILD_TOKEN=%s\n", res.AccessToken)
	default:
		fmt.Println(res.AccessToken)
	}
	stderr.step("auth", gOK, fmt.Sprintf("Exchanged the OIDC token%s", stderr.paint(rDim, stderr.dot()+"expires in "+(time.Duration(res.ExpiresIn)*time.Second).String()+stderr.dot()+res.TrustID)))
	return nil
}

// oidcToken finds the job's OIDC token: given, or requested from GitHub Actions.
func oidcToken(ctx context.Context, hc *http.Client, o exchangeOpts) (string, error) {
	if o.oidcToken != "" {
		return readArg(o.oidcToken)
	}
	reqURL, reqTok := os.Getenv("ACTIONS_ID_TOKEN_REQUEST_URL"), os.Getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN")
	if reqURL == "" || reqTok == "" {
		e := &cliError{What: "No OIDC token to exchange", Code: "no_oidc_token",
			Why: "Not in a GitHub Actions job that may request one (ACTIONS_ID_TOKEN_REQUEST_URL is unset), and no --oidc-token or KILD_OIDC_TOKEN.",
			Fix: "In GitHub Actions give the job the permission (other CI: pass the token with KILD_OIDC_TOKEN):", Cmd: "permissions:\n  id-token: write"}
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			e.Why = "This GitHub Actions job may not request OIDC tokens: ACTIONS_ID_TOKEN_REQUEST_URL is unset because the workflow lacks the id-token permission (pull requests from forks never get it)."
		}
		return "", e
	}
	sep := "&"
	if !strings.Contains(reqURL, "?") {
		sep = "?"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL+sep+"audience="+url.QueryEscape(firstNonEmpty(o.audience, defaultAudience)), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "bearer "+reqTok)
	req.Header.Set("Accept", "application/json")
	res, err := hc.Do(req)
	if err != nil {
		return "", &cliError{What: "Can't reach GitHub's OIDC token service", Why: err.Error(), Fix: "Re-run the job; GitHub's token service may be briefly down (githubstatus.com).", Code: "oidc_request", err: err}
	}
	defer func() { _ = res.Body.Close() }()
	var body struct {
		Value string `json:"value"`
	}
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if res.StatusCode != http.StatusOK || json.Unmarshal(raw, &body) != nil || body.Value == "" {
		return "", &cliError{What: "GitHub refused the OIDC token request", Why: fmt.Sprintf("%s: %s", res.Status, truncate(strings.TrimSpace(string(raw)), 200)),
			Fix: "Check the job has permissions: id-token: write and re-run it.", Code: "oidc_request"}
	}
	return body.Value, nil
}

// exchangeOIDC gets the OIDC token and exchanges it at the server.
func exchangeOIDC(ctx context.Context, c *apiClient, o exchangeOpts) (*exchangeResult, error) {
	hc := c.hc
	if hc == nil {
		tlsCfg, err := c.tlsConfig()
		if err != nil {
			return nil, err
		}
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.TLSClientConfig = tlsCfg
		hc = &http.Client{Transport: tr, Timeout: c.timeout}
	}
	jwt, err := oidcToken(ctx, &http.Client{Timeout: c.timeout}, o)
	if err != nil {
		return nil, err
	}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:token-exchange"}, "subject_token": {jwt},
		"subject_token_type": {"urn:ietf:params:oauth:token-type:jwt"}}
	if o.trustID != "" {
		form.Set("trust_id", o.trustID)
	}
	if o.scope != "" {
		form.Set("scope", o.scope)
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url("/v1/tokens/exchange", nil), strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent())
	res, err := hc.Do(req)
	if err != nil {
		return nil, c.transportErr(err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 256<<10))
	if res.StatusCode != http.StatusOK {
		var e struct {
			Error   string                      `json:"error"`
			Desc    string                      `json:"error_description"`
			What    string                      `json:"kild_what"`
			Why     string                      `json:"kild_why"`
			Fix     string                      `json:"kild_fix"`
			Matches []struct{ ID, Name string } `json:"kild_matches"`
		}
		if json.Unmarshal(raw, &e) != nil || e.Error == "" {
			res.Body = io.NopCloser(strings.NewReader(string(raw)))
			return nil, c.problemErr(res)
		}
		ce := &cliError{What: firstNonEmpty(e.What, "Token exchange refused ("+e.Error+")"), Why: firstNonEmpty(e.Why, e.Desc), Fix: e.Fix, Code: e.Error}
		if len(e.Matches) > 0 {
			ce.Fix = "Choose the rule with KILD_TRUST_ID (or --trust-id):"
			for _, m := range e.Matches {
				ce.Cmd += "KILD_TRUST_ID=" + m.ID + "   # " + m.Name + "\n"
			}
		}
		return nil, ce
	}
	var out exchangeResult
	if err := json.Unmarshal(raw, &out); err != nil || out.AccessToken == "" {
		return nil, &cliError{What: "Unexpected answer from the token exchange", Why: truncate(string(raw), 200), Fix: "Check the CLI and server versions match (kild status).", Code: "bad_response"}
	}
	out.ExpiresAt = time.Now().Add(time.Duration(out.ExpiresIn) * time.Second)
	return &out, nil
}

// autoExchange: with no token but KILD_TRUST_ID and an OIDC source (GitHub
// Actions or KILD_OIDC_TOKEN), exchange once and cache the token for the job
// (in RUNNER_TEMP, or the temp dir) until shortly before it expires.
func (c *apiClient) autoExchange(ctx context.Context) error {
	trust := os.Getenv("KILD_TRUST_ID")
	if noAutoExchange || c.token != "" || trust == "" {
		return nil
	}
	if os.Getenv("KILD_OIDC_TOKEN") == "" && os.Getenv("ACTIONS_ID_TOKEN_REQUEST_URL") == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(c.base.String() + "|" + trust + "|" + os.Getenv("KILD_SCOPE")))
	cache := filepath.Join(firstNonEmpty(os.Getenv("RUNNER_TEMP"), os.TempDir()), "kild-oidc-"+hex.EncodeToString(sum[:8])+".json")
	var cached exchangeResult
	if raw, err := os.ReadFile(cache); err == nil && json.Unmarshal(raw, &cached) == nil && time.Until(cached.ExpiresAt) > time.Minute {
		c.token, c.tokenEnv = cached.AccessToken, true
		return nil
	}
	res, err := exchangeOIDC(ctx, c, exchangeOpts{trustID: trust, audience: firstNonEmpty(os.Getenv("KILD_AUDIENCE"), defaultAudience),
		scope: os.Getenv("KILD_SCOPE"), oidcToken: os.Getenv("KILD_OIDC_TOKEN")})
	if err != nil {
		if ce, ok := err.(*cliError); ok {
			ce.What = "Automatic OIDC sign-in failed: " + ce.What
		}
		return err
	}
	if os.Getenv("GITHUB_ACTIONS") == "true" && !flagJSON {
		fmt.Println("::add-mask::" + res.AccessToken)
	}
	if raw, err := json.Marshal(res); err == nil {
		_ = os.WriteFile(cache, raw, 0o600)
	}
	c.token, c.tokenEnv = res.AccessToken, true
	return nil
}
