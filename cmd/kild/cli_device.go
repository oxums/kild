package main

// Browser sign-in for `kild link` (RFC 8628 device authorization grant, D178)
// and the token self-renewal that keeps a linked CLI signed in while it is used.
// Library functions only: the link and login commands call them.
//
// Client behaviour follows RFC 8628: 3.1/3.2 (request codes), 3.3 (show the
// code, open verification_uri_complete, always print the link too, as gh and
// Vercel do, since SSH sessions and headless boxes can't open a browser), 3.4/3.5
// (poll at `interval`, add 5 seconds on slow_down, stop on access_denied and
// expired_token). A 404 means a server older than the browser sign-in: the
// caller falls back to email and password.
//
// Must not import core/api, core/store, core/deploy, core/agent or plugins/
// (the slim client build forbids them), so the wire types are restated here.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const grantDeviceCode = "urn:ietf:params:oauth:grant-type:device_code"

// defaultRenewBefore is cli.token.renew_before's default: rotate a CLI token
// once it is within this of expiry (a 90-day token renews after 60 days of use).
const defaultRenewBefore = 30 * 24 * time.Hour

// errDeviceUnavailable: the server has no browser sign-in (older than it, or
// auth.cli.enabled is off). The caller signs in with email and password instead.
var errDeviceUnavailable = errors.New("browser sign-in unavailable")

// deviceLinkOpts configures deviceLink.
type deviceLinkOpts struct {
	Scopes    []string      // empty: the server's auth.cli.default_scopes (everything by default)
	Lifetime  time.Duration // 0: the server's auth.cli.token_lifetime
	NoBrowser bool          // only print the link (--no-browser)
	Hostname  string        // "": os.Hostname()
	// OnCode is called once with the code to show, after the browser was
	// (maybe) opened and before polling starts. nil: a plain message on stderr.
	OnCode func(deviceCode)
}

// deviceCode is what the person must see: the code and where to approve it.
type deviceCode struct {
	UserCode                string // WDJB-MJHT: the page shows it too; the person compares them
	VerificationURI         string // <dashboard>/cli/authorize
	VerificationURIComplete string // the same with ?code=: the link to open
	ExpiresAt               time.Time
	Interval                time.Duration
	Opened                  bool // a browser was started (the link should still be printed)
}

// deviceUser is who approved the sign-in; the token acts as them.
type deviceUser struct {
	ID    string `json:"id"`
	Email string `json:"email"`
	Name  string `json:"name"`
	Role  string `json:"role"`
}

// deviceLinkResult is the token deviceLink got.
type deviceLinkResult struct {
	Token     string // the secret: store it (cli.json, 0600) and never print it
	TokenID   string
	TokenName string // "kild CLI on LAPTOP-7" unless renamed on the approval page
	ExpiresAt time.Time
	Scopes    []string // empty: everything the user may do
	User      deviceUser
}

// deviceSleep waits between polls (tests replace it).
var deviceSleep = func(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// deviceLink signs the CLI in through the browser against c's server (c needs
// no token) and returns a new personal token. It blocks until the person
// approves or denies, the code expires, or ctx ends (Ctrl+C). Errors are
// *cliError; errors.Is(err, errDeviceUnavailable) means "fall back to password".
func deviceLink(ctx context.Context, c *apiClient, o deviceLinkOpts) (*deviceLinkResult, error) {
	host := o.Hostname
	if host == "" {
		host, _ = os.Hostname()
	}
	form := url.Values{"client_id": {"kild-cli"}, "client_name": {"kild CLI"}, "hostname": {host}, "os": {runtime.GOOS},
		"arch": {runtime.GOARCH}, "version": {versionString()}}
	if len(o.Scopes) > 0 {
		form.Set("scope", strings.Join(o.Scopes, " "))
	}
	if o.Lifetime > 0 {
		form.Set("lifetime", strconv.FormatInt(int64(o.Lifetime/time.Second), 10))
	}
	var start struct {
		DeviceCode              string `json:"device_code"`
		UserCode                string `json:"user_code"`
		VerificationURI         string `json:"verification_uri"`
		VerificationURIComplete string `json:"verification_uri_complete"`
		ExpiresIn               int    `json:"expires_in"`
		Interval                int    `json:"interval"`
	}
	status, oe, err := c.postForm(ctx, "/v1/auth/device", form, &start)
	switch {
	case err != nil:
		return nil, err
	case status == http.StatusNotFound || status == http.StatusMethodNotAllowed:
		return nil, &cliError{What: "This server has no browser sign-in", Why: c.base.Host + " runs a Kild version older than browser sign-in for the CLI.",
			Fix: "Sign in with email and password instead; updating the server (sudo kild update) enables browser sign-in.", Code: "device_unsupported", err: errDeviceUnavailable}
	case oe != nil && oe.Error == "unauthorized_client":
		ce := oe.cliErr("Browser sign-in is turned off on " + c.base.Host)
		ce.err = errDeviceUnavailable
		return nil, ce
	case oe != nil:
		return nil, oe.cliErr("Can't start the browser sign-in")
	case start.DeviceCode == "" || start.UserCode == "":
		return nil, &cliError{What: "Unexpected answer from " + c.base.Host, Why: "POST /v1/auth/device returned no codes.", Fix: "Check the CLI and server versions match (kild version, kild status).", Code: "bad_response"}
	}
	interval := 5 * time.Second // RFC 8628 3.2: 5 seconds when absent
	if start.Interval > 0 {
		interval = time.Duration(start.Interval) * time.Second
	}
	dc := deviceCode{UserCode: start.UserCode, VerificationURI: start.VerificationURI, VerificationURIComplete: firstNonEmpty(start.VerificationURIComplete, start.VerificationURI),
		ExpiresAt: time.Now().Add(time.Duration(start.ExpiresIn) * time.Second), Interval: interval}
	if !o.NoBrowser {
		dc.Opened = openLink(dc.VerificationURIComplete) == nil
	}
	if o.OnCode != nil {
		o.OnCode(dc)
	} else {
		fmt.Fprintf(os.Stderr, "Authorize in your browser:\n    %s\nCheck that the page shows the code  %s\n", dc.VerificationURIComplete, dc.UserCode)
	}
	return c.pollDevice(ctx, start.DeviceCode, dc)
}

// pollDevice polls the token endpoint until the code is approved, denied or expired.
func (c *apiClient) pollDevice(ctx context.Context, deviceCode string, dc deviceCode) (*deviceLinkResult, error) {
	form := url.Values{"grant_type": {grantDeviceCode}, "device_code": {deviceCode}, "client_id": {"kild-cli"}}
	wait, lastErr := dc.Interval, error(nil)
	for {
		if err := deviceSleep(ctx, wait); err != nil {
			return nil, &cliError{What: "Sign-in cancelled", Why: "Nothing was saved; the code stops working on its own.", Fix: "Run the command again to get a new code.", Code: "cancelled", err: err}
		}
		if !time.Now().Before(dc.ExpiresAt) {
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, &cliError{What: "The code expired", Why: "Nobody approved " + dc.UserCode + " in the browser in time.", Fix: "Run the command again for a new code.", Code: "expired_token"}
		}
		var out struct {
			AccessToken string     `json:"access_token"`
			ExpiresIn   int        `json:"expires_in"`
			Scope       string     `json:"scope"`
			TokenID     string     `json:"kild_token_id"`
			TokenName   string     `json:"kild_token_name"`
			ExpiresAt   *time.Time `json:"kild_expires_at"`
			User        deviceUser `json:"kild_user"`
		}
		status, oe, err := c.postForm(ctx, "/v1/tokens/exchange", form, &out)
		if err != nil {
			if ctx.Err() != nil {
				continue // the next deviceSleep reports the cancel
			}
			lastErr, wait = err, dc.Interval // a network blip: keep trying until the code expires
			continue
		}
		lastErr = nil
		if oe == nil {
			if out.AccessToken == "" {
				return nil, &cliError{What: "Unexpected answer from " + c.base.Host, Why: "The token endpoint returned no token.", Fix: "Check the CLI and server versions match (kild status).", Code: "bad_response"}
			}
			res := &deviceLinkResult{Token: out.AccessToken, TokenID: out.TokenID, TokenName: out.TokenName, Scopes: strings.Fields(out.Scope), User: out.User,
				ExpiresAt: time.Now().Add(time.Duration(out.ExpiresIn) * time.Second)}
			if out.ExpiresAt != nil {
				res.ExpiresAt = *out.ExpiresAt
			}
			return res, nil
		}
		switch oe.Error {
		case "authorization_pending":
			wait = dc.Interval
		case "slow_down":
			dc.Interval += 5 * time.Second // RFC 8628 3.5
			wait = max(dc.Interval, oe.retryAfter)
		case "access_denied":
			return nil, oe.cliErr("Sign-in denied in the browser")
		case "expired_token":
			return nil, oe.cliErr("The code expired")
		default:
			if status == http.StatusTooManyRequests {
				wait = max(dc.Interval, oe.retryAfter)
				continue
			}
			return nil, oe.cliErr("Sign-in failed")
		}
	}
}

// oauthErr is an RFC 6749 5.2 error with Kild's what/why/fix.
type oauthErr struct {
	Error      string `json:"error"`
	Desc       string `json:"error_description"`
	What       string `json:"kild_what"`
	Why        string `json:"kild_why"`
	Fix        string `json:"kild_fix"`
	retryAfter time.Duration
}

func (e *oauthErr) cliErr(what string) *cliError {
	return &cliError{What: firstNonEmpty(e.What, what), Why: firstNonEmpty(e.Why, e.Desc), Fix: e.Fix, Code: e.Error}
}

// postForm posts a form to an OAuth-style endpoint. A 2xx decodes into out;
// an RFC 6749 error comes back as oauthErr; 404/405 come back as the status
// alone (no such endpoint); anything else is a *cliError.
func (c *apiClient) postForm(ctx context.Context, path string, form url.Values, out any) (int, *oauthErr, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	req, err := c.newRequest(ctx, http.MethodPost, path, nil, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Del("Authorization") // public endpoints: never send a saved token along
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := c.hc.Do(req)
	if err != nil {
		return 0, nil, c.transportErr(err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 256<<10))
	if res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusMethodNotAllowed {
		return res.StatusCode, nil, nil
	}
	if res.StatusCode >= 300 {
		var e oauthErr
		if json.Unmarshal(raw, &e) != nil || e.Error == "" {
			res.Body = io.NopCloser(strings.NewReader(string(raw)))
			return res.StatusCode, nil, c.problemErr(res)
		}
		if s, err := strconv.Atoi(res.Header.Get("Retry-After")); err == nil {
			e.retryAfter = time.Duration(s) * time.Second
		}
		return res.StatusCode, &e, nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return res.StatusCode, nil, &cliError{What: "Unexpected answer from " + c.base.Host, Why: "POST " + path + " did not return JSON (" + err.Error() + ").",
			Fix: "Check that the address is a Kild server and that the CLI and server versions match (kild version, kild status).", Code: "bad_response", err: err}
	}
	return res.StatusCode, nil, nil
}

// openLink opens u in a browser on this machine. It refuses (returns an error)
// where a browser can't show up for the person: an SSH session, or Linux
// without a display. Callers print the link either way.
func openLink(u string) error {
	if os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_TTY") != "" {
		return errors.New("an SSH session: the browser would open on the remote machine")
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	case "darwin":
		cmd = exec.Command("open", u)
	default:
		if os.Getenv("WSL_DISTRO_NAME") != "" { // WSL: the Windows browser
			if p, err := exec.LookPath("wslview"); err == nil {
				cmd = exec.Command(p, u)
			} else {
				cmd = exec.Command("cmd.exe", "/c", "start", "", strings.ReplaceAll(u, "&", "^&"))
			}
			break
		}
		if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
			return errors.New("no display")
		}
		cmd = exec.Command("xdg-open", u)
	}
	return cmd.Start()
}

// renewedToken is a rotated CLI token.
type renewedToken struct {
	Token     string // the new secret: save it in place of the old one
	TokenID   string
	ExpiresAt time.Time
}

// renewCLIToken rotates the token c uses (tokenID) when it expires within
// renewBefore (cli.token.renew_before; 0: defaultRenewBefore). It returns nil,
// nil when no renewal is due. The server keeps the old secret working for
// tokens.rotate.grace, so a crash between rotating and saving loses nothing
// for that long. The new token keeps the name, scopes, lifetime length and the
// "Linked CLIs" mark. Call it after a successful command, at most once per run.
func renewCLIToken(ctx context.Context, c *apiClient, tokenID string, expiresAt time.Time, renewBefore time.Duration) (*renewedToken, error) {
	if renewBefore <= 0 {
		renewBefore = defaultRenewBefore
	}
	if tokenID == "" || c.token == "" || expiresAt.IsZero() || time.Until(expiresAt) > renewBefore {
		return nil, nil
	}
	if !time.Now().Before(expiresAt) {
		return nil, &cliError{What: "The saved token expired", Why: "It was not renewed in time (the CLI renews it while in use, within cli.token.renew_before of expiry).",
			Fix: "Sign in again:", Cmd: strings.TrimSpace("kild login " + c.name), Code: "token_expired"}
	}
	var out struct {
		Token *struct {
			ID        string    `json:"id"`
			ExpiresAt time.Time `json:"expiresAt"`
		} `json:"token"`
		Secret string `json:"secret"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/me/tokens/"+url.PathEscape(tokenID)+"/rotate", nil, struct{}{}, &out); err != nil {
		return nil, err
	}
	if out.Token == nil || out.Secret == "" {
		return nil, &cliError{What: "Unexpected answer from " + c.base.Host, Why: "Token rotation returned no new token.", Fix: "Check the CLI and server versions match (kild status).", Code: "bad_response"}
	}
	return &renewedToken{Token: out.Secret, TokenID: out.Token.ID, ExpiresAt: out.Token.ExpiresAt}, nil
}
