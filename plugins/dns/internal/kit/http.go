package kit

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
)

// API is a provider's REST API.
type API struct {
	Name   string // "Cloudflare", in messages
	Base   string // "https://api.cloudflare.com/client/v4", no trailing slash
	Client *http.Client
	// Perm is what the credentials need, in the provider's words.
	Perm string
	// Where is where the credentials are made, for the fix.
	Where string
	Auth  func(r *http.Request)
	// Detail reads the provider's error body into a message; "" falls back to the status.
	Detail func(status int, body []byte) string
	// Code overrides the error code for a status and body (Route 53 throttles
	// with 400); 0 keeps the default.
	Code func(status int, body []byte) connect.Code
	// Encode and Decode default to JSON.
	ContentType string
	Encode      func(v any) ([]byte, error)
	Decode      func(b []byte, v any) error
	Now         func() time.Time
}

// Do sends one request. in is encoded when not nil; out is decoded when not
// nil and the answer is 2xx. Every failure is a connect error with what,
// why and the fix.
func (a *API) Do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		enc := a.Encode
		if enc == nil {
			enc = json.Marshal
		}
		b, err := enc(in)
		if err != nil {
			return connect.NewError(connect.CodeInternal, fmt.Errorf("encode the %s request: %w", a.Name, err))
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.Base+path, body)
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s address %q: %w: fix the API address in the provider's settings", a.Name, a.Base, err))
	}
	if in != nil {
		ct := a.ContentType
		if ct == "" {
			ct = "application/json"
		}
		req.Header.Set("Content-Type", ct)
	}
	req.Header.Set("Accept", "application/json, application/xml")
	if a.Auth != nil {
		a.Auth(req)
	}
	c := a.Client
	if c == nil {
		c = &http.Client{Timeout: 30 * time.Second}
	}
	res, err := c.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return connect.NewError(connect.CodeDeadlineExceeded, fmt.Errorf("%s did not answer in time (%v): Kild retries by itself; if it keeps happening, check this server's internet connection", a.Name, ctx.Err()))
		}
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("could not reach %s at %s (%v): check this server's internet connection and DNS resolver (curl -sI %s); Kild retries by itself", a.Name, a.Base, err, a.Base))
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if res.StatusCode/100 == 2 {
		if out == nil || len(bytes.TrimSpace(b)) == 0 {
			return nil
		}
		dec := a.Decode
		if dec == nil {
			dec = json.Unmarshal
		}
		if err := dec(b, out); err != nil {
			return connect.NewError(connect.CodeInternal, fmt.Errorf("%s answered something Kild cannot read (%v): update Kild; if it is current, report it", a.Name, err))
		}
		return nil
	}
	return a.fail(res, b)
}

func (a *API) fail(res *http.Response, b []byte) error {
	detail := ""
	if a.Detail != nil {
		detail = a.Detail(res.StatusCode, b)
	}
	if detail == "" {
		detail = strings.TrimSpace(string(b))
		if len(detail) > 300 {
			detail = detail[:300] + "…"
		}
	}
	if detail == "" {
		detail = res.Status
	}
	code := connect.Code(0)
	if a.Code != nil {
		code = a.Code(res.StatusCode, b)
	}
	if code == 0 {
		switch s := res.StatusCode; {
		case s == http.StatusUnauthorized:
			code = connect.CodeUnauthenticated
		case s == http.StatusForbidden:
			code = connect.CodePermissionDenied
		case s == http.StatusNotFound:
			code = connect.CodeNotFound
		case s == http.StatusTooManyRequests:
			code = connect.CodeResourceExhausted
		case s >= 500:
			code = connect.CodeUnavailable
		default:
			code = connect.CodeInvalidArgument
		}
	}
	var err *connect.Error
	switch code {
	case connect.CodeUnauthenticated:
		err = connect.NewError(code, fmt.Errorf("%s refused the credentials (%s): make a new one in %s with %s, and paste it in this provider's settings", a.Name, detail, a.Where, a.Perm))
	case connect.CodePermissionDenied:
		err = connect.NewError(code, fmt.Errorf("%s says these credentials may not do this (%s): they need %s; edit them in %s", a.Name, detail, a.Perm, a.Where))
	case connect.CodeResourceExhausted:
		wait := RetryAfter(res.Header, a.now())
		msg := "Kild waits and retries by itself"
		if wait > 0 {
			msg = fmt.Sprintf("Kild retries in %s by itself", wait.Round(time.Second))
		}
		err = connect.NewError(code, fmt.Errorf("%s is rate limiting this account (%s): %s; if it keeps happening, raise dns.reconcile.interval", a.Name, detail, msg))
		if wait > 0 {
			err.Meta().Set("Retry-After", strconv.Itoa(int(wait.Seconds()+0.999)))
		}
	case connect.CodeUnavailable:
		err = connect.NewError(code, fmt.Errorf("%s is having trouble (%s): Kild retries by itself; check the provider's status page if it lasts", a.Name, detail))
	case connect.CodeNotFound:
		err = connect.NewError(code, fmt.Errorf("%s does not know it (%s): check that the zone exists in this account and the credentials can see it", a.Name, detail))
	default:
		err = connect.NewError(code, fmt.Errorf("%s refused the change (%s)", a.Name, detail))
	}
	return err
}

func (a *API) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// RetryAfter reads how long to wait from Retry-After (seconds or a date) or
// a RateLimit-Reset epoch (Hetzner, DigitalOcean); 0 when neither is there.
func RetryAfter(h http.Header, now time.Time) time.Duration {
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return time.Duration(n) * time.Second
		}
		if t, err := http.ParseTime(v); err == nil && t.After(now) {
			return t.Sub(now)
		}
	}
	if v := strings.TrimSpace(h.Get("RateLimit-Reset")); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			if n > 1_000_000_000 { // an epoch
				if d := time.Unix(n, 0).Sub(now); d > 0 {
					return d
				}
				return 0
			}
			return time.Duration(n) * time.Second // seconds left (the IETF draft)
		}
	}
	return 0
}
