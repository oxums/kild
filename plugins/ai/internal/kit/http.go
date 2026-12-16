package kit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
)

// Client sends requests to one provider instance, retrying rate limits and
// server errors with exponential backoff (or the server's Retry-After).
type Client struct {
	Where
	Retries int                 // extra attempts after the first
	Backoff time.Duration       // first wait; doubles each retry
	Header  func(*http.Request) // auth and extra headers
	Doer    *http.Client        // nil: http.DefaultClient
}

func retryable(status int) bool {
	return status == 408 || status == 409 || status == 429 || status == 500 || status == 502 || status == 503 || status == 504 || status == 529
}

// RetryAfter reads a Retry-After header (seconds or an HTTP date), or
// OpenAI's retry-after-ms.
func RetryAfter(h http.Header) time.Duration {
	if ms, err := strconv.Atoi(h.Get("Retry-After-Ms")); err == nil && ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	v := h.Get("Retry-After")
	if v == "" {
		return 0
	}
	if s, err := strconv.ParseFloat(v, 64); err == nil && s > 0 {
		return time.Duration(s * float64(time.Second))
	}
	if t, err := http.ParseTime(v); err == nil {
		return time.Until(t)
	}
	return 0
}

// Do sends method base+path with body (nil: none) and returns a 2xx answer,
// or an explained *Error. model names the model in messages ("" for listing).
func (c *Client) Do(ctx context.Context, method, path string, body []byte, model string) (*http.Response, error) {
	hc := c.Doer
	if hc == nil {
		hc = http.DefaultClient
	}
	target := strings.TrimRight(c.Base, "/") + path
	wait := c.Backoff
	if wait <= 0 {
		wait = time.Second
	}
	for attempt := 0; ; attempt++ {
		var rd io.Reader
		if body != nil {
			rd = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, target, rd)
		if err != nil {
			return nil, &Error{Code: connect.CodeInvalidArgument, Msg: "API URL " + strconv.Quote(c.Base) + " is not a valid URL (" + err.Error() + "): fix baseUrl on this " + c.Kind + " instance"}
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if c.Header != nil {
			c.Header(req)
		}
		res, err := hc.Do(req)
		var after time.Duration
		var failure error
		switch {
		case err != nil:
			failure = c.Transport(err)
			if ctx.Err() != nil || !transient(err) {
				return nil, failure
			}
		case res.StatusCode/100 == 2:
			return res, nil
		default:
			b, _ := io.ReadAll(io.LimitReader(res.Body, 8192))
			_ = res.Body.Close()
			after = RetryAfter(res.Header)
			failure = c.HTTP(res.StatusCode, string(b), model, after)
			if !retryable(res.StatusCode) || IsQuota(string(b)) {
				return nil, failure
			}
		}
		if attempt >= c.Retries {
			return nil, failure
		}
		d := wait + time.Duration(rand.Int64N(int64(wait)/2+1)) // jitter
		if after > 0 {
			d = after
		}
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) < d {
			return nil, failure // the wait would outlast the turn
		}
		select {
		case <-ctx.Done():
			return nil, failure
		case <-time.After(d):
		}
		wait *= 2
	}
}

// transient: worth another attempt (resets, timeouts of one attempt), not a
// wrong host or refused connection.
func transient(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	return has(err.Error(), "reset", "eof", "broken pipe", "timeout", "temporarily", "http2")
}

// GetJSON is Do for a GET whose answer is JSON, decoded into v.
func (c *Client) GetJSON(ctx context.Context, path string, v any) error {
	res, err := c.Do(ctx, http.MethodGet, path, nil, "")
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	if err != nil {
		return c.Transport(err)
	}
	if IsHTML(string(b)) {
		return c.HTTP(res.StatusCode, string(b), "", 0)
	}
	if err := json.Unmarshal(b, v); err != nil {
		return &Error{Status: res.StatusCode, Code: connect.CodeUnknown, Msg: c.at() + " answered " + path + " with something that is not the expected JSON (" + err.Error() + "): the API URL may point at a different service; check baseUrl on this " + c.Kind + " instance"}
	}
	return nil
}
