// Package kit holds what every model provider shares: explained HTTP errors,
// a retrying HTTP client, the model catalog (live list with a TTL cache and a
// fallback list), capabilities, the "Test connection" steps, model dropdown
// options and effort mapping. Provider packages keep only their wire format.
package kit

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"syscall"
	"time"

	"connectrpc.com/connect"
)

// Where names an instance in messages: its type and API URL, never the key.
type Where struct {
	Kind        string // "ai/openai"
	Name        string // "OpenAI"
	Base        string // the API URL in use
	DefaultBase string // the usual API URL, for "the URL is wrong" hints
	BillingURL  string // where to add credits or raise quota; may be empty
	TimeoutSecs int    // requestTimeoutSeconds in force
}

func (w Where) at() string { return fmt.Sprintf("%s at %s", w.Name, w.Base) }

// Error is an explained provider failure. Status is the HTTP status (0: the
// request never got an answer); Code is the connect code it maps to.
type Error struct {
	Status int
	Code   connect.Code
	Msg    string
}

func (e *Error) Error() string { return e.Msg }

// Connect turns any error into a connect error, keeping kit's code.
func Connect(err error) error {
	var ke *Error
	if errors.As(err, &ke) {
		return connect.NewError(ke.Code, errors.New(ke.Msg))
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return err
	}
	return connect.NewError(connect.CodeUnknown, err)
}

// APIMessage pulls the provider's own message out of an error body
// ({"error":{"message"}}, {"error":"…"}, {"message"}, Google's
// [{"error":…}]), shortened; an HTML page is said to be one.
func APIMessage(body string) string {
	body = strings.TrimSpace(body)
	if IsHTML(body) {
		return "an HTML page, not an API answer"
	}
	var v struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	raw := []byte(body)
	if strings.HasPrefix(body, "[") { // Google sometimes wraps errors in a list
		var list []json.RawMessage
		if json.Unmarshal(raw, &list) == nil && len(list) > 0 {
			raw = list[0]
		}
	}
	if json.Unmarshal(raw, &v) == nil {
		var inner struct {
			Message  string `json:"message"`
			Code     any    `json:"code"`
			Status   string `json:"status"`
			Metadata struct {
				Raw any `json:"raw"` // OpenRouter: what the model's own provider answered
			} `json:"metadata"`
		}
		var s string
		switch {
		case json.Unmarshal(v.Error, &inner) == nil && inner.Message != "":
			body = inner.Message
			if raw, ok := inner.Metadata.Raw.(string); ok && raw != "" {
				body += ": " + APIMessage(raw)
			}
		case json.Unmarshal(v.Error, &s) == nil && s != "":
			body = s
		case v.Message != "":
			body = v.Message
		}
	}
	if len(body) > 400 {
		body = body[:400] + "…"
	}
	if body == "" {
		body = "no details"
	}
	return body
}

// IsHTML reports an HTML page where JSON was expected (a wrong base URL
// pointing at a website, a proxy's login page).
func IsHTML(body string) bool {
	b := strings.ToLower(strings.TrimSpace(body))
	return strings.HasPrefix(b, "<!doctype html") || strings.HasPrefix(b, "<html")
}

func has(s string, words ...string) bool {
	s = strings.ToLower(s)
	for _, w := range words {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

// IsQuota reports a 429/402/403 that is about money, not speed (no retry helps).
func IsQuota(body string) bool {
	return has(body, "insufficient_quota", "quota", "billing", "credit", "payment")
}

// HTTP explains a non-2xx answer. model is the model the call named ("" for
// listing); retryAfter is the server's Retry-After, if any.
func (w Where) HTTP(status int, body, model string, retryAfter time.Duration) *Error {
	msg := APIMessage(body)
	keyFix := fmt.Sprintf("check API key on this %s instance (Settings → Components → %s), or the key you brought in Settings → AI", w.Kind, w.Name)
	urlFix := fmt.Sprintf("check API URL (baseUrl) on this %s instance", w.Kind)
	if w.DefaultBase != "" {
		urlFix += "; " + w.Name + "'s is " + w.DefaultBase
	}
	forModel := ""
	if model != "" {
		forModel = " for model " + model
	}
	e := &Error{Status: status}
	switch {
	case IsHTML(body):
		e.Code, e.Msg = connect.CodeFailedPrecondition, fmt.Sprintf("%s answered %d with a web page instead of the API: the API URL is probably wrong (%s)", w.at(), status, urlFix)
	case status == 401 || (status == 403 && !IsQuota(body) && !has(body, "location", "region", "country")) ||
		(status == 400 && has(body, "api_key_invalid", "api key not valid", "api key expired")): // Google answers 400 for a bad key
		e.Code, e.Msg = connect.CodePermissionDenied, fmt.Sprintf("%s refused the API key (%d: %s): %s", w.at(), status, msg, keyFix)
	case status == 403:
		e.Code, e.Msg = connect.CodePermissionDenied, fmt.Sprintf("%s refused the request (%d: %s): the account or its region may not have access; %s", w.at(), status, msg, keyFix)
	case status == 402 || (status == 429 && IsQuota(body)):
		fix := "add credits or raise the spending limit of the account that owns the key"
		if w.BillingURL != "" {
			fix += " (" + w.BillingURL + ")"
		}
		e.Code, e.Msg = connect.CodeFailedPrecondition, fmt.Sprintf("%s refused the request for billing or quota (%d: %s): %s", w.at(), status, msg, fix)
	case status == 404 && model != "" && (has(msg, "model") || strings.Contains(msg, model)):
		e.Code, e.Msg = connect.CodeNotFound, fmt.Sprintf("%s has no model %q (%s): pick one of its models in Default model on this %s instance, or in Settings → AI", w.at(), model, msg, w.Kind)
	case status == 404 || status == 405:
		e.Code, e.Msg = connect.CodeNotFound, fmt.Sprintf("%s has no such API path (%d: %s)%s: the API URL is probably wrong; %s", w.at(), status, msg, forModel, urlFix)
	case status == 429:
		wait := "wait a moment"
		if retryAfter > 0 {
			wait = fmt.Sprintf("it asks to wait %s", retryAfter.Round(time.Second))
		}
		e.Code, e.Msg = connect.CodeResourceExhausted, fmt.Sprintf("%s is rate limiting%s (%s): %s and retry, raise maxRetries on this %s instance to wait it out automatically, or raise the account's rate limits", w.at(), forModel, msg, wait, w.Kind)
	case status == 408 || status == 504:
		e.Code, e.Msg = connect.CodeDeadlineExceeded, fmt.Sprintf("%s timed out%s (%d: %s): retry, or raise requestTimeoutSeconds on this %s instance", w.at(), forModel, status, msg, w.Kind)
	case status == 400 && has(msg, "safety", "content filter", "content_filter", "content policy", "blocked"):
		e.Code, e.Msg = connect.CodeInvalidArgument, fmt.Sprintf("%s's content filter refused the request%s (%s): rephrase the request", w.at(), forModel, msg)
	case status == 400 || status == 413 || status == 422:
		hint := "the request shape or a setting is not accepted by this model"
		if has(msg, "image", "pdf", "the document", "file data", "file_data", "password") && !has(msg, "context", "tokens") { // "image exceeds 5 MB maximum"
			hint = "the model can't take an attached file: remove it from the message, or attach it in another form (a smaller image, a PDF without a password)"
		} else if has(msg, "context", "too long", "too many tokens", "maximum") {
			hint = "the conversation is longer than the model's context; start a new conversation or pick a model with a larger context"
		} else if has(msg, "effort", "reasoning") {
			hint = "this model does not take that effort level; pick another effort, or turn off reasoningEffort on this " + w.Kind + " instance"
		} else if has(msg, "model") {
			hint = "check the model name"
		}
		e.Code, e.Msg = connect.CodeInvalidArgument, fmt.Sprintf("%s refused the request%s (%d: %s): %s", w.at(), forModel, status, msg, hint)
	case status == 529 || status == 503 || status >= 500:
		e.Code, e.Msg = connect.CodeUnavailable, fmt.Sprintf("%s is overloaded or failing%s (%d: %s): this is on the provider's side; retry in a minute, or raise maxRetries on this %s instance", w.at(), forModel, status, msg, w.Kind)
	default:
		e.Code, e.Msg = connect.CodeUnknown, fmt.Sprintf("%s answered %d%s (%s)", w.at(), status, forModel, msg)
	}
	return e
}

// Transport explains a request that got no answer.
func (w Where) Transport(err error) *Error {
	host := w.Base
	if u, perr := url.Parse(w.Base); perr == nil && u.Host != "" {
		host = u.Host
	}
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var unknownAuth x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	e := &Error{Code: connect.CodeUnavailable}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		e.Code, e.Msg = connect.CodeDeadlineExceeded, fmt.Sprintf("%s did not finish within %d s: raise requestTimeoutSeconds on this %s instance if turns are long, or check that the server is not stuck", w.at(), w.TimeoutSecs, w.Kind)
	case errors.Is(err, context.Canceled):
		e.Code, e.Msg = connect.CodeCanceled, fmt.Sprintf("the call to %s was cancelled", w.at())
	case errors.As(err, &dns):
		e.Msg = fmt.Sprintf("could not find %s (DNS: %v): check the API URL (baseUrl) on this %s instance for typos, and that this server has internet access and working DNS", host, dns, w.Kind)
	case errors.Is(err, syscall.ECONNREFUSED) || has(err.Error(), "connection refused", "actively refused"):
		e.Msg = fmt.Sprintf("nothing is listening at %s (connection refused): check the host and port in the API URL (baseUrl) on this %s instance, and that the server is running", host, w.Kind)
	case errors.As(err, &cert) || errors.As(err, &unknownAuth) || errors.As(err, &hostErr) || has(err.Error(), "x509", "certificate"):
		e.Msg = fmt.Sprintf("the TLS certificate of %s was not accepted (%v): use the provider's real https URL, or install the proxy's CA on this server", host, err)
	case has(err.Error(), "no route to host", "network is unreachable", "i/o timeout"):
		e.Msg = fmt.Sprintf("could not reach %s (%v): this server seems to have no internet access, or a firewall blocks it", host, err)
	default:
		e.Msg = fmt.Sprintf("could not reach %s (%v): check this server's internet access and the API URL (baseUrl) on this %s instance", w.at(), err, w.Kind)
	}
	return e
}
