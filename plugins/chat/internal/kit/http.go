package kit

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"time"

	"connectrpc.com/connect"
)

// API is a platform's REST API.
type API struct {
	Name   string // "Discord", in messages
	Base   string // no trailing slash
	Client *http.Client
	Auth   func(r *http.Request) // nil: no credentials (Discord's interaction webhooks)
}

// Answer is a platform's HTTP answer.
type Answer struct {
	Status int
	Header http.Header
	Body   []byte
}

// Do sends one JSON request to Base+path (or to url when it is absolute)
// and returns the answer whatever its status. Only a failure to reach the
// platform is an error.
func (a *API) Do(ctx context.Context, method, path string, in any) (*Answer, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("encode the %s request: %w", a.Name, err))
		}
		body = bytes.NewReader(b)
	}
	u := path
	if len(path) > 0 && path[0] == '/' {
		u = a.Base + path
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s address: %w", a.Name, err))
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	req.Header.Set("User-Agent", "Kild (https://github.com/oxums/kild, 1.0)")
	if a.Auth != nil {
		a.Auth(req)
	}
	c := a.Client
	if c == nil {
		c = &http.Client{Timeout: 15 * time.Second}
	}
	res, err := c.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, connect.NewError(connect.CodeDeadlineExceeded, fmt.Errorf("%s did not answer in time (%v): Kild retries by itself", a.Name, ctx.Err()))
		}
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("could not reach %s (%v): check this server's internet connection and DNS (curl -sI %s); Kild retries by itself", a.Name, err, a.Base))
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	return &Answer{Status: res.StatusCode, Header: res.Header, Body: b}, nil
}

// RetryAfter reads a 429's wait: the Retry-After header, else the JSON
// body's retry_after (Discord, seconds as a float), else one second.
func (a *Answer) RetryAfter() time.Duration {
	if v, err := strconv.ParseFloat(a.Header.Get("Retry-After"), 64); err == nil && v >= 0 {
		return time.Duration(v * float64(time.Second))
	}
	var b struct {
		RetryAfter float64 `json:"retry_after"`
	}
	if json.Unmarshal(a.Body, &b) == nil && b.RetryAfter > 0 {
		return time.Duration(b.RetryAfter * float64(time.Second))
	}
	return time.Second
}

// RateLimited is the error for a 429: CodeResourceExhausted with
// Retry-After (whole seconds, rounded up) in the metadata.
func RateLimited(name string, wait time.Duration) error {
	e := connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("%s is rate limiting the bot for %s: Kild waits and sends again, collapsing updates of one message into the newest", name, wait.Round(time.Millisecond)))
	e.Meta().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
	return e
}

// Errorf is a connect error with code.
func Errorf(code connect.Code, format string, a ...any) error {
	return connect.NewError(code, fmt.Errorf(format, a...))
}
