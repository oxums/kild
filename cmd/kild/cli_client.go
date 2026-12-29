package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/fixes"
	"github.com/lu2000luk/kild/core/iac"

	"github.com/lu2000luk/kild/core/initsys"
)

// Flags shared by every command that talks to a server.
var cf struct {
	server, token, profile, caFile string
	insecure                       bool
	timeout                        time.Duration
}

func clientFlags(c *cobra.Command) *cobra.Command {
	f := c.Flags()
	f.StringVar(&cf.server, "server", "", "Kild server URL, e.g. https://kild.example.com; env KILD_URL")
	f.StringVar(&cf.token, "token", "", "API token (kild_pat_…) instead of the saved one; env KILD_TOKEN")
	f.StringVar(&cf.profile, "profile", "", "old name of --instance; env KILD_PROFILE")
	_ = f.MarkHidden("profile")
	f.StringVar(&cf.caFile, "ca-file", "", "PEM file with the CA that signed the server's certificate (self-signed servers); env KILD_CA_FILE")
	f.BoolVar(&cf.insecure, "insecure", false, "skip TLS certificate verification (unsafe: anyone on the network can read your token; prefer --ca-file)")
	f.DurationVar(&cf.timeout, "timeout", 30*time.Second, "how long one request may take; env KILD_TIMEOUT")
	return c
}

// apiClient calls one Kild server.
type apiClient struct {
	base     *url.URL
	token    string
	tokenEnv bool // the token came from --token or KILD_TOKEN, not the saved instance
	hc       *http.Client
	timeout  time.Duration
	name     string    // the instance ID ("" for a bare --server)
	prof     *instance // the linked instance (nil for a bare --server); a local install not signed in to has no token
	cfg      *cliConfig
}

var errNotSignedIn = &cliError{What: "No instance is linked", Why: "This CLI has no linked Kild instance, and KILD_URL is not set.",
	Fix: "Link one (a browser sign-in; or set KILD_URL and KILD_TOKEN in CI):", Cmd: "kild link https://your-kild-server", Code: "not_signed_in"}

// lastClient is the client newClient built last: renewSavedToken renews its token.
var lastClient *apiClient

// newClient builds a client for the instance this command targets (pickInstance,
// cli_instances.go), or --server/KILD_URL. needAuth: a token is required.
func newClient(cmd *cobra.Command, needAuth bool) (*apiClient, error) {
	cfg, err := loadConfig()
	if err != nil {
		return nil, err
	}
	c := &apiClient{cfg: cfg, timeout: cf.timeout}
	server := cf.server
	if server != "" {
		c.name, c.prof = cfg.byURL(server)
	} else {
		if c.name, c.prof, err = pickInstance(cmd, cfg); err != nil {
			return nil, err
		}
		server = c.prof.URL
	}
	if c.base, err = parseServer(server); err != nil {
		return nil, err
	}
	switch {
	case cf.token != "":
		c.token, c.tokenEnv = cf.token, true
	case c.prof != nil && sameServer(c.prof.URL, c.base.String()):
		c.token = c.prof.Token // never send a saved token to a different server
	}
	if err := c.autoExchange(cmd.Context()); err != nil { // CI: KILD_TRUST_ID + an OIDC token (tokens_exchange.go)
		return nil, err
	}
	if needAuth && c.token == "" {
		if c.prof == nil {
			return nil, &cliError{What: "Not signed in to " + c.base.Host, Why: "No linked instance is at " + c.base.String() + " and KILD_TOKEN is not set.",
				Fix: "Link it (or set KILD_TOKEN):", Cmd: "kild link " + c.base.String(), Code: "not_signed_in"}
		}
		return nil, &cliError{What: "Not signed in to " + c.name, Why: c.name + " (" + c.base.String() + ") has no saved token: you signed out, or never signed in.",
			Fix: "Sign in:", Cmd: "kild login " + c.name, Code: "not_signed_in"}
	}
	if err := c.transport(); err != nil {
		return nil, err
	}
	lastClient = c
	return c, nil
}

// transport (re)builds the HTTP client from the TLS settings.
func (c *apiClient) transport() error {
	tlsCfg, err := c.tlsConfig()
	if err != nil {
		return err
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = tlsCfg
	tr.ResponseHeaderTimeout = c.timeout
	c.hc = &http.Client{Transport: tr}
	return nil
}

func (c *apiClient) tlsConfig() (*tls.Config, error) {
	caFile, insecure, pin := cf.caFile, cf.insecure, ""
	if c.prof != nil && sameServer(c.prof.URL, c.base.String()) {
		caFile, insecure, pin = firstNonEmpty(caFile, c.prof.CAFile), insecure || c.prof.Insecure, c.prof.CertPin
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if pin != "" && !insecure { // a pinned self-signed certificate: exactly that one, like ssh known_hosts
		cfg.InsecureSkipVerify = true //nolint:gosec // VerifyPeerCertificate checks the pinned fingerprint instead
		cfg.VerifyPeerCertificate = pinVerifier(pin)
	}
	if insecure {
		cfg.InsecureSkipVerify = true //nolint:gosec // only on the explicit --insecure flag, with a warning
		if !flagJSON {
			stderr.step("", gWarn, "TLS verification is off (--insecure): anyone on the network path can read your token. Use --ca-file instead.")
		}
	}
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, &cliError{What: "Can't read the CA file", Why: err.Error(), Fix: "Pass the path of a PEM certificate file:", Cmd: "--ca-file /path/to/ca.pem", Code: "ca_file"}
		}
		pool, _ := x509.SystemCertPool()
		if pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, &cliError{What: "The CA file has no certificates", Why: caFile + " holds no PEM \"CERTIFICATE\" block.",
				Fix: "Export the server's CA certificate as PEM (on the server: openssl s_client -showcerts -connect host:443) and pass it:", Cmd: "--ca-file ca.pem", Code: "ca_file"}
		}
		cfg.RootCAs = pool
	}
	return cfg, nil
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

// parseServer accepts "kild.example.com", "localhost:7680" or a full URL.
// Without a scheme, local addresses get http and everything else https.
func parseServer(s string) (*url.URL, error) {
	s = strings.TrimSpace(s)
	if !strings.Contains(s, "://") {
		host := s
		if h, _, err := net.SplitHostPort(s); err == nil {
			host = h
		}
		if ip := net.ParseIP(host); host == "localhost" || (ip != nil && (ip.IsLoopback() || ip.IsPrivate())) {
			s = "http://" + s
		} else {
			s = "https://" + s
		}
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, &cliError{What: "Not a server address", Why: fmt.Sprintf("%q is not an http(s) URL.", s), Fix: "Pass the address you open the dashboard at, e.g.:", Cmd: "kild link https://kild.example.com", Code: "bad_url"}
	}
	u.Path, u.RawQuery, u.Fragment = strings.TrimRight(u.Path, "/"), "", ""
	return u, nil
}

// relink is the command that links this instance at another address.
func (c *apiClient) relink(addr string) string {
	if c.name != "" {
		return "kild link " + c.name + " " + addr
	}
	return "kild link " + addr
}

func sameServer(a, b string) bool {
	return strings.TrimRight(strings.ToLower(a), "/") == strings.TrimRight(strings.ToLower(b), "/")
}

func userAgent() string {
	return fmt.Sprintf("kild-cli/%s (%s/%s)", versionString(), runtime.GOOS, runtime.GOARCH)
}

func (c *apiClient) url(path string, q url.Values) string {
	u := *c.base
	u.Path += path
	u.RawQuery = q.Encode()
	return u.String()
}

func (c *apiClient) newRequest(ctx context.Context, method, path string, q url.Values, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.url(path, q), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent())
	req.Header.Set("Accept", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	return req, nil
}

// do sends a JSON request and decodes the JSON answer into out (when not nil).
func (c *apiClient) do(ctx context.Context, method, path string, q url.Values, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var body io.Reader
	if in != nil {
		raw, _ := json.Marshal(in)
		body = bytes.NewReader(raw)
	}
	req, err := c.newRequest(ctx, method, path, q, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.hc.Do(req)
	if err != nil {
		return c.transportErr(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode >= 400 {
		return c.problemErr(res)
	}
	if out == nil || res.StatusCode == http.StatusNoContent {
		return nil
	}
	if err := json.NewDecoder(res.Body).Decode(out); err != nil {
		return &cliError{What: "Unexpected answer from " + c.base.Host, Why: method + " " + path + " did not return the JSON kild expected (" + err.Error() + ").",
			Fix: "Check that the address is a Kild server and that the CLI and server versions match (kild version, kild status).", Code: "bad_response", err: err}
	}
	return nil
}

// stream opens a long-lived GET (no overall timeout; headers must arrive within --timeout).
func (c *apiClient) stream(ctx context.Context, path string, q url.Values, accept string) (*http.Response, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path, q, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	res, err := c.hc.Do(req)
	if err != nil {
		return nil, c.transportErr(err)
	}
	if res.StatusCode >= 400 {
		defer func() { _ = res.Body.Close() }()
		return nil, c.problemErr(res)
	}
	return res, nil
}

// ---- error catalogue ----

// transportErr explains why the server could not be reached.
func (c *apiClient) transportErr(err error) error {
	host, server := c.base.Host, c.base.String()
	var dns *net.DNSError
	var unknownCA x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var invalid x509.CertificateInvalidError
	var rec tls.RecordHeaderError
	var ne net.Error
	e := &cliError{err: err}
	var own *cliError
	switch {
	case errors.Is(err, context.Canceled):
		return err
	case errors.As(err, &own): // a pinned certificate that changed (pinVerifier)
		return own
	case errors.As(err, &dns):
		e.What, e.Code = "Can't find "+c.base.Hostname(), "dns"
		e.Why = "The DNS lookup failed: " + dns.Err + "."
		e.Fix = "Check the address for typos and that this machine is online (try opening " + server + " in a browser). Then:"
		e.Cmd = c.relink("https://<the right address>")
	case isRefused(err):
		e.What, e.Code = "Nothing is listening at "+host, "refused"
		e.Why = "The connection was refused: Kild is not running there, or it listens on another port (the default is 7680)."
		e.Fix = "Start the server (on Linux: " + initsys.Host().Hint("start", "kild") + "), or use the right port, e.g.:"
		e.Cmd = c.relink("http://" + c.base.Hostname() + ":7680")
	case errors.As(err, &unknownCA):
		e.What, e.Code = host+"'s certificate isn't trusted", "tls_unknown_ca"
		e.Why = "It is signed by an authority this computer doesn't know (a self-signed certificate or a private CA). kild never skips verification on its own."
		e.Fix = "Link it again to see its fingerprint and pin it, or trust its CA's PEM file (or set KILD_CA_FILE):"
		e.Cmd = c.relink(server) + "\n" + c.relink(server) + " --ca-file ca.pem"
	case errors.As(err, &hostErr):
		e.What, e.Code = "The certificate is not for "+c.base.Hostname(), "tls_hostname"
		e.Why = hostErr.Error() + "."
		e.Fix = "Use the hostname the certificate was issued for, or fix the server's certificate (kild doctor on the server checks DNS and certificates)."
	case errors.As(err, &invalid):
		e.What, e.Code = host+"'s certificate is not valid", "tls_invalid"
		e.Why = invalid.Error() + "."
		e.Fix = "If it expired, renew it on the server (Kild renews its own certificates; check the server's clock and run kild doctor there)."
	case errors.As(err, &rec), strings.Contains(err.Error(), "HTTP response to HTTPS client"):
		e.What, e.Code = host+" doesn't speak HTTPS", "tls_plain_http"
		e.Why = "The server answered in plain HTTP on that port."
		e.Fix = "Use http:// for it:"
		e.Cmd = c.relink("http://" + host)
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		e.What, e.Code = host+" took too long to answer", "timeout"
		e.Why = fmt.Sprintf("No answer within %s: the server is overloaded, starting, or a firewall drops the traffic.", c.timeout)
		e.Fix = "Check the server is up, or wait longer:"
		e.Cmd = "--timeout 2m   (or KILD_TIMEOUT=2m)"
	default:
		e.What, e.Code = "Can't reach "+server, "unreachable"
		e.Why = err.Error()
		e.Fix = "Check the address and your network connection."
	}
	return e
}

func isRefused(err error) bool {
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var se syscall.Errno
	if errors.As(err, &se) && runtime.GOOS == "windows" && se == 10061 { // WSAECONNREFUSED
		return true
	}
	return strings.Contains(err.Error(), "connection refused") || strings.Contains(err.Error(), "actively refused")
}

// problemDoc is an RFC 9457 problem as Kild sends it.
type problemDoc struct {
	Title      string      `json:"title"`
	Detail     string      `json:"detail"`
	Status     int         `json:"status"`
	Code       string      `json:"code"`
	RetryAfter int         `json:"retryAfterSeconds"`
	Hint       *fixes.Hint `json:"hint"`
	Docs       string      `json:"docs"`
	Errors     []struct {
		Message  string          `json:"message"`
		Location string          `json:"location"`
		Value    json.RawMessage `json:"value"`
	} `json:"errors"`
}

// problemErr turns an error answer into what (title) / why (detail) / fix (from code).
func (c *apiClient) problemErr(res *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	var p problemDoc
	if json.Unmarshal(raw, &p) != nil || (p.Title == "" && p.Code == "") {
		e := &cliError{What: fmt.Sprintf("%s answered %s", c.base.Host, res.Status), Code: "http_" + fmt.Sprint(res.StatusCode)}
		body := strings.TrimSpace(string(raw))
		switch {
		case strings.Contains(body, "HTTP request to an HTTPS server"):
			e.Why, e.Fix, e.Cmd = "That port expects HTTPS.", "Use https:// for it:", c.relink("https://"+c.base.Host)
		case res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusMethodNotAllowed:
			e.Why = "That address does not look like a Kild server, or the server is older than this CLI (" + versionString() + ")."
			e.Fix = "Check the address (the one you open the dashboard at) and update the server if it is old."
		default:
			e.Why = "The answer was not a Kild error document: a proxy or load balancer in front of Kild may have answered. " + truncate(body, 200)
			e.Fix = "Check the proxy's logs and that it forwards to Kild."
		}
		return e
	}
	e := &cliError{What: p.Title, Why: p.Detail, Code: p.Code, Docs: p.Docs}
	for _, d := range p.Errors {
		e.Why += "\n" + strings.TrimSpace(d.Location+" "+d.Message)
	}
	switch p.Code {
	case "iac_invalid": // the problems as data, for a TypeScript file's own lines (iac.go)
		ie := &iac.Error{}
		for _, d := range p.Errors {
			var x iac.Problem
			if json.Unmarshal(d.Value, &x) == nil && x.Message != "" {
				ie.Problems = append(ie.Problems, x)
			}
		}
		if len(ie.Problems) > 0 {
			e.err = ie
		}
	case "unauthenticated":
		e.Why = "Your saved token for " + c.base.Host + " was refused: it was revoked or has expired."
		if c.tokenEnv {
			e.Why = "The token from --token or KILD_TOKEN was refused: it was revoked, has expired, or belongs to another server."
		}
		e.Fix, e.Cmd = "Sign in again:", "kild login "+firstNonEmpty(c.name, c.base.String())
	case "invalid_credentials":
		e.Why = "The server didn't accept that email and password."
		e.Fix = "Check both (passwords are case-sensitive). Forgot it? An admin makes you a link to set a new one, under Team, Users. The owner runs this on the server:"
		e.Cmd = "sudo " + resetCommand
	case "rate_limited":
		wait := p.RetryAfter
		if wait == 0 {
			_, _ = fmt.Sscan(res.Header.Get("Retry-After"), &wait)
		}
		e.Fix = fmt.Sprintf("Wait %s and try again.", time.Duration(wait)*time.Second)
	case "forbidden":
		e.Fix = "Ask an admin of the workspace or project for access (or sign in as an account that has it: kild login " + c.name + ")."
	case "not_found":
		if p.Title == "No such endpoint" { // the route itself is missing: an older server
			e.What = c.base.Host + " doesn't support this yet"
			e.Fix = "The server is older than this CLI (" + versionString() + "). Update Kild on the server, or use a CLI of the server's version (kild status shows it)."
			e.Code = "unsupported"
			break
		}
		e.Fix, e.Cmd = "Check the name or id, or attach this directory again:", "kild attach"
	case "account_disabled":
		e.Fix = "Ask an admin to enable your account under Team, Users."
	case "unavailable":
		e.Fix = "The server is starting or shutting down. Try again in a moment."
	case "internal":
		e.Fix = "Try again. If it keeps failing, read the server's logs (on its host: " + initsys.Host().Logs("kild", 100) + ") or run: kild doctor --remote"
	case "timeout":
		e.Fix = "Try again; the server may be busy."
	}
	if h := p.Hint; h != nil { // a known failure (D146): its cause and steps, the first command on its own line
		e.Why = strings.TrimSpace(e.Why + "\n" + h.Title + ": " + h.Why)
		var fix []string
		for _, st := range h.Steps {
			switch {
			case st.Command != "" && e.Cmd == "":
				e.Cmd = st.Command
				fix = append(fix, st.Text)
			case st.Command != "":
				fix = append(fix, strings.TrimSpace(st.Text+": "+st.Command))
			default:
				fix = append(fix, st.Text)
			}
		}
		e.Fix = strings.Join(slices.DeleteFunc(fix, func(s string) bool { return s == "" }), ". ")
	}
	return e
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// decodeJSON reads a JSON answer outside do (uploads).
func decodeJSON(r io.Reader, v any) error {
	if err := json.NewDecoder(r).Decode(v); err != nil {
		return &cliError{What: "Unexpected answer from the server", Why: "It was not the JSON kild expected (" + err.Error() + ").",
			Fix: "Check that the CLI and server versions match (kild status).", Code: "bad_response", err: err}
	}
	return nil
}
