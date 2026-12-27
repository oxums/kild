package kit

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
)

func TestMapEffort(t *testing.T) {
	for _, c := range []struct {
		want   string
		native []string
		got    string
	}{
		{"high", []string{"low", "medium", "high"}, "high"},
		{"max", []string{"low", "medium", "high"}, "high"},
		{"max", []string{"minimal", "low", "medium", "high", "xhigh"}, "xhigh"},
		{"minimal", []string{"low", "medium", "high", "xhigh", "max"}, "low"},
		{"none", []string{"minimal", "low"}, "minimal"},
		{"medium", []string{"low", "high"}, "high"}, // a tie goes up
		{"", []string{"low"}, ""},
		{"turbo", []string{"low"}, "turbo"}, // unknown: the provider judges
		{"high", nil, "high"},
	} {
		if g := MapEffort(c.want, c.native); g != c.got {
			t.Errorf("MapEffort(%q, %v) = %q, want %q", c.want, c.native, g, c.got)
		}
	}
}

func TestExplained(t *testing.T) {
	w := Where{Kind: "ai/openai", Name: "OpenAI", Base: "https://api.example.test/v1", DefaultBase: "https://api.openai.com/v1", TimeoutSecs: 600}
	for _, c := range []struct {
		status int
		body   string
		code   connect.Code
		says   string
	}{
		{401, `{"error":{"message":"Incorrect API key"}}`, connect.CodePermissionDenied, "refused the API key"},
		{400, `{"error":{"code":400,"message":"API key not valid.","status":"INVALID_ARGUMENT"}}`, connect.CodePermissionDenied, "refused the API key"},
		{404, `{"error":{"message":"The model gpt-x does not exist"}}`, connect.CodeNotFound, `has no model "gpt-x"`},
		{404, `404 page not found`, connect.CodeNotFound, "API URL is probably wrong"},
		{200, `<!DOCTYPE html><html>`, connect.CodeFailedPrecondition, "web page instead of the API"},
		{429, `{"error":{"message":"Rate limit reached"}}`, connect.CodeResourceExhausted, "wait 3s"},
		{429, `{"error":{"message":"You exceeded your current quota","code":"insufficient_quota"}}`, connect.CodeFailedPrecondition, "billing or quota"},
		{402, `{"error":{"message":"Insufficient credits"}}`, connect.CodeFailedPrecondition, "add credits"},
		{529, `{"error":{"message":"Overloaded"}}`, connect.CodeUnavailable, "overloaded"},
		{400, `{"error":{"message":"prompt is too long: maximum context length"}}`, connect.CodeInvalidArgument, "longer than the model's context"},
		{400, `{"error":{"message":"messages.0.content.1.pdf.source.base64.data: The PDF specified is password protected."}}`, connect.CodeInvalidArgument, "remove it from the message"},
		{400, `{"error":{"message":"messages.0.content.1.image.source.base64.data: image exceeds 5 MB maximum: 6234234 bytes > 5242880 bytes"}}`, connect.CodeInvalidArgument, "a smaller image"},
		{400, `{"error":{"message":"Provider returned error","code":400,"metadata":{"provider_name":"Anthropic","raw":"{\"type\":\"error\",\"error\":{\"message\":\"max_tokens: too large\"}}"}}}`, connect.CodeInvalidArgument, "Provider returned error: max_tokens: too large"},
	} {
		e := w.HTTP(c.status, c.body, "gpt-x", 3*time.Second)
		if e.Code != c.code || !strings.Contains(e.Msg, c.says) || !strings.Contains(e.Msg, w.Base) {
			t.Errorf("%d %s: %v %q; want %v saying %q and naming the URL", c.status, c.body, e.Code, e.Msg, c.code, c.says)
		}
	}
	dns := w.Transport(&net.DNSError{Err: "no such host", Name: "api.example.test", IsNotFound: true})
	if !strings.Contains(dns.Msg, "could not find api.example.test") {
		t.Errorf("dns: %s", dns.Msg)
	}
	if e := w.Transport(errors.New("dial tcp: connect: connection refused")); !strings.Contains(e.Msg, "nothing is listening") {
		t.Errorf("refused: %s", e.Msg)
	}
	if e := w.Transport(errContext()); e.Code != connect.CodeDeadlineExceeded || !strings.Contains(e.Msg, "requestTimeoutSeconds") {
		t.Errorf("timeout: %s", e.Msg)
	}
	h := http.Header{}
	h.Set("Retry-After", "2")
	if RetryAfter(h) != 2*time.Second {
		t.Errorf("Retry-After: %v", RetryAfter(h))
	}
}

func errContext() error { return fmt.Errorf("stream: %w", context.DeadlineExceeded) }
