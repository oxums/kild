package cibuild

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/plugins/internal/forge"
)

// API is one forge's REST API: forge.Client for JSON calls (what/why/fix
// errors, the token only on the API's own URLs) plus raw downloads.
type API struct {
	*forge.Client
	raw         *http.Client // follows no redirect: Download decides who gets the token
	rateMax     time.Duration
	retries     int
	FixLocation string // appended to "the token": where to make one
}

// NewAPI makes the client for one build. auth sets the token header.
func NewAPI(name, apiURL, tokenHelp string, auth func(http.Header), c *Config, log *slog.Logger) (*API, error) {
	pool, err := caPool(c.CACert)
	if err != nil {
		return nil, err
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if pool != nil {
		tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	rt := caHint{tr}
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	timeout := time.Duration(c.RequestTimeoutSeconds) * time.Second
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &API{
		Client: &forge.Client{Name: name, API: strings.TrimRight(apiURL, "/"), Auth: auth, Log: log, MaxBytes: 32 << 20, PerPage: 100, MaxPages: 20,
			TokenHelp: tokenHelp, PageParam: "per_page", HC: &http.Client{Timeout: timeout, Transport: rt, CheckRedirect: noRedirect}},
		raw:     &http.Client{Transport: rt, CheckRedirect: noRedirect},
		rateMax: time.Duration(c.RateLimitMaxWaitSecs) * time.Second, retries: c.RetryLimit,
	}, nil
}

// caHint adds the fix to TLS errors a private CA causes.
type caHint struct{ rt http.RoundTripper }

func (h caHint) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := h.rt.RoundTrip(r)
	if err != nil && untrusted(err) {
		err = fmt.Errorf("%w. Why: the server's TLS certificate is not signed by a CA this machine trusts. Fix: paste your CA's certificate (PEM) into the builder's caCert setting", err)
	}
	return res, err
}

func untrusted(err error) bool {
	var ua x509.UnknownAuthorityError
	var ci x509.CertificateInvalidError
	var hn x509.HostnameError
	return errors.As(err, &ua) || errors.As(err, &ci) || errors.As(err, &hn)
}

// RateLimited is a 429: wait Wait before asking again.
type RateLimited struct {
	Wait time.Duration
	Err  error
}

func (e *RateLimited) Error() string { return e.Err.Error() }
func (e *RateLimited) Unwrap() error { return e.Err }

// retryAfter reads Retry-After (seconds or a date), else RateLimit-Reset
// (GitLab: a Unix time), else a minute; capped at ceiling.
func retryAfter(h http.Header, now time.Time, ceiling time.Duration) time.Duration {
	d := time.Minute
	if s := strings.TrimSpace(h.Get("Retry-After")); s != "" {
		if n, err := strconv.Atoi(s); err == nil {
			d = time.Duration(n) * time.Second
		} else if t, err := http.ParseTime(s); err == nil {
			d = t.Sub(now)
		}
	} else if n, err := strconv.ParseInt(h.Get("RateLimit-Reset"), 10, 64); err == nil {
		d = time.Unix(n, 0).Sub(now)
	}
	return min(ceiling, max(d, time.Second))
}

// Get decodes one JSON answer; a 429 comes back as *RateLimited.
func (a *API) Get(ctx context.Context, what, path string, out any) (*forge.Resp, error) {
	return a.Call(ctx, forge.Call{Method: http.MethodGet, Path: path, Out: out, What: what})
}

// Call is forge.Client.Do with 429s typed.
func (a *API) Call(ctx context.Context, c forge.Call) (*forge.Resp, error) {
	rs, err := a.Do(ctx, c)
	if err != nil && rs != nil && rs.Status == http.StatusTooManyRequests {
		return rs, &RateLimited{Wait: retryAfter(rs.Header, time.Now(), a.rateMax), Err: err}
	}
	return rs, err
}

// Bytes reads a plain answer (a log) up to limit bytes, sending hdr.
func (a *API) Bytes(ctx context.Context, what, path string, hdr http.Header, limit int64) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.API+path, nil)
	if err != nil {
		return nil, 0, err
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	req.Header.Set("User-Agent", "kild")
	if a.Auth != nil {
		a.Auth(req.Header)
	}
	res, err := a.HC.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("%s: %w", what, err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode == http.StatusTooManyRequests {
		return nil, res.StatusCode, &RateLimited{Wait: retryAfter(res.Header, time.Now(), a.rateMax), Err: fmt.Errorf("%s: %s's rate limit is used up (429)", what, a.Name)}
	}
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusPartialContent {
		return nil, res.StatusCode, fmt.Errorf("%s: %s answered %s", what, a.Name, res.Status)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, limit))
	return b, res.StatusCode, err
}

// ErrExpired marks artifacts the forge no longer keeps: the deployment is skipped.
var ErrExpired = errors.New("artifacts expired")

// Download saves url to dst: the token goes to the API's host only, never to
// a host it redirects to (object storage, a CDN). The size is capped at
// limit; want (when above 0) and digest ("sha256:<hex>", when set) must
// match what arrived. It returns the archive's SHA-256.
func (a *API) Download(ctx context.Context, what, u, dst string, limit, want int64, digest string) (string, error) {
	apiURL, err := url.Parse(a.API)
	if err != nil {
		return "", err
	}
	var res *http.Response
	for hop, tries := 0, 0; ; {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return "", fmt.Errorf("%s: bad URL %q: %w", what, u, err)
		}
		req.Header.Set("User-Agent", "kild")
		if req.URL.Scheme == apiURL.Scheme && strings.EqualFold(req.URL.Host, apiURL.Host) && a.Auth != nil {
			a.Auth(req.Header)
		}
		res, err = a.raw.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", fmt.Errorf("%s from %s: %w. Check this machine reaches it, then retry the deployment", what, req.URL.Host, err)
		}
		switch {
		case res.StatusCode >= 300 && res.StatusCode < 400 && res.Header.Get("Location") != "":
			_ = res.Body.Close()
			loc, err := req.URL.Parse(res.Header.Get("Location"))
			if hop++; err != nil || hop > 5 || (loc.Scheme != "https" && loc.Scheme != req.URL.Scheme) {
				return "", fmt.Errorf("%s: %s redirected to an unusable location (or more than 5 times). Retry the deployment; if it keeps happening, check the server's object storage settings", what, a.Name)
			}
			u = loc.String()
			continue
		case res.StatusCode == http.StatusTooManyRequests && tries < a.retries:
			_ = res.Body.Close()
			tries++
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(retryAfter(res.Header, time.Now(), a.rateMax)):
			}
			continue
		}
		break
	}
	defer func() { _ = res.Body.Close() }()
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound, http.StatusGone:
		return "", fmt.Errorf("%w: %s: %s answered %s", ErrExpired, what, a.Name, res.Status)
	case http.StatusUnauthorized, http.StatusForbidden:
		return "", connect.NewError(connect.CodePermissionDenied, fmt.Errorf("%s: %s answered %s. Why: the token expired, or lacks the scope or role to download artifacts. Fix: %s", what, a.Name, res.Status, a.TokenHelp))
	default:
		return "", fmt.Errorf("%s: %s answered %s. Retry the deployment in a few minutes", what, a.Name, res.Status)
	}
	f, err := os.Create(dst)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(res.Body, limit+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	sum := "sha256:" + hex.EncodeToString(h.Sum(nil))
	switch {
	case err != nil:
		return "", fmt.Errorf("%s: the download broke off after %d bytes (%w). Retry the deployment", what, n, err)
	case n > limit:
		return "", fmt.Errorf("%s: the archive is larger than %d MB: raise maxArtifactMB, or keep less in the artifact", what, limit>>20)
	case want > 0 && n != want:
		return "", fmt.Errorf("%s: %d bytes arrived but %s announced %d: the download was cut or changed on the way. Retry the deployment", what, n, a.Name, want)
	case digest != "" && !strings.EqualFold(digest, sum):
		return "", fmt.Errorf("%s: the archive's checksum is %s but %s announced %s: the download was corrupted or changed on the way. Retry the deployment", what, sum, a.Name, digest)
	}
	return sum, nil
}
