package api

import (
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"reflect"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/tokens"
)

// CLI browser sign-in: RFC 8628 device authorization (core/tokens/device.go, D178).

// deviceAuthOut is the RFC 8628 3.2 device authorization response.
type deviceAuthOut struct {
	DeviceCode              string `json:"device_code" doc:"Secret: poll POST /v1/tokens/exchange with it. Never show it."`
	UserCode                string `json:"user_code" doc:"Show it to the person, e.g. WDJB-MJHT, or 482915-073642 with peer_origin; the approval page shows it too."`
	VerificationURI         string `json:"verification_uri" doc:"Where to type the code: <dashboard>/cli/authorize."`
	VerificationURIComplete string `json:"verification_uri_complete" doc:"The same page with the code filled in: open this in the browser."`
	ExpiresIn               int    `json:"expires_in" doc:"Seconds the codes work (auth.cli.code_ttl)."`
	Interval                int    `json:"interval" doc:"Seconds to wait between polls (auth.cli.poll_interval)."`
}

func (s *Server) registerDevice() {
	s.mux.HandleFunc("POST /v1/auth/device", s.serveDeviceStart)
	reg := s.api.OpenAPI().Components.Schemas
	reqSchema := reg.Schema(reflect.TypeFor[tokens.DeviceStart](), true, "DeviceAuthorizationRequest")
	okSchema := reg.Schema(reflect.TypeFor[deviceAuthOut](), true, "DeviceAuthorizationResponse")
	errSchema := reg.Schema(reflect.TypeFor[exchangeErr](), true, "TokenExchangeError")
	errResp := func(d string) *huma.Response {
		return &huma.Response{Description: d, Content: map[string]*huma.MediaType{"application/json": {Schema: errSchema}}}
	}
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "start-device-authorization", Method: http.MethodPost, Path: "/v1/auth/device", Tags: []string{"CLI sign-in"},
		Summary: "Start a browser sign-in for a CLI or app (RFC 8628)", Security: public,
		Description: "Public. The OAuth 2.0 Device Authorization Grant, as `kild link` uses it: send the device's facts (shown on the approval page so the person can tell it is theirs) and get a " +
			"device_code (secret, for polling), a user_code to show, and verification_uri_complete to open in a browser. A signed-in person checks the code and approves at /cli/authorize; " +
			"meanwhile poll POST /v1/tokens/exchange with grant_type=" + tokens.GrantDeviceCode + " and device_code every `interval` seconds. The result is a personal token marked " +
			"source=cli, listed under Settings › API tokens › Linked CLIs. Body: application/x-www-form-urlencoded (RFC 8628) or JSON with the same names. " +
			"Errors follow RFC 6749 5.2 with what/why/fix. Settings: auth.cli.* (auth.cli.enabled turns it off: 403 unauthorized_client).",
		RequestBody: &huma.RequestBody{Content: map[string]*huma.MediaType{
			"application/x-www-form-urlencoded": {Schema: reqSchema}, "application/json": {Schema: reqSchema}}},
		Responses: map[string]*huma.Response{
			"200": {Description: "Codes to show and poll with", Content: map[string]*huma.MediaType{"application/json": {Schema: okSchema}}},
			"400": errResp("The request was refused (invalid_request, invalid_scope)"),
			"403": errResp("Browser sign-in for the CLI is turned off (auth.cli.enabled)"),
			"429": errResp("This address has too many codes waiting (auth.cli.max_pending_per_address; Retry-After)"),
		}})

	type codePath struct {
		Code string `path:"code" doc:"The user code as typed: case and dashes don't matter (WDJB-MJHT, wdjbmjht, 482915-073642)."`
	}
	type viewOut struct{ Body *tokens.DeviceView }
	huma.Register(s.api, huma.Operation{OperationID: "get-device-authorization", Method: http.MethodGet, Path: "/v1/auth/device/{code}", Tags: []string{"CLI sign-in"},
		Summary: "Show a waiting CLI sign-in",
		Description: "For the approval page: who asks (client, host, OS, version, address and whether it is the caller's network), what the token may do and when it expires. " +
			"Signed-in browser sessions only (API tokens get 403). Unknown codes count against auth.cli.code_attempts per person (429 after that)."},
		func(ctx context.Context, in *codePath) (*viewOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.p2.tokens.GetDevice(ctx, p, in.Code, s.clientIP(requestFrom(ctx)))
			if err != nil {
				return nil, s.deviceFail(err)
			}
			return &viewOut{v}, nil
		})

	type approveIn struct {
		Code string               `path:"code"`
		Body *tokens.ApproveInput `required:"false"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "approve-device-authorization", Method: http.MethodPost, Path: "/v1/auth/device/{code}/approve", Tags: []string{"CLI sign-in"},
		Summary: "Approve a CLI sign-in",
		Description: "The CLI collects a personal token for you on its next poll (the request then shows state linked and tokenId). Optionally narrow the scopes, shorten the lifetime " +
			"(capped by auth.token.max_lifetime) or rename the token. Only approve codes you started yourself. Signed-in browser sessions only; 409 when the request is no longer pending. " +
			"Recorded in the audit log as auth.cli.approved, and auth.cli.linked when the token is collected."},
		func(ctx context.Context, in *approveIn) (*viewOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			var body tokens.ApproveInput
			if in.Body != nil {
				body = *in.Body
			}
			v, err := s.p2.tokens.ApproveDevice(ctx, p, in.Code, s.clientIP(requestFrom(ctx)), body)
			if err != nil {
				return nil, s.deviceFail(err)
			}
			return &viewOut{v}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "deny-device-authorization", Method: http.MethodPost, Path: "/v1/auth/device/{code}/deny", Tags: []string{"CLI sign-in"},
		Summary:     "Deny a CLI sign-in",
		Description: "The CLI gets access_denied on its next poll and no token is made. Signed-in browser sessions only; 409 when the request is no longer pending. Audited as auth.cli.denied."},
		func(ctx context.Context, in *codePath) (*viewOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.p2.tokens.DenyDevice(ctx, p, in.Code, s.clientIP(requestFrom(ctx)))
			if err != nil {
				return nil, s.deviceFail(err)
			}
			return &viewOut{v}, nil
		})

	type renameIn struct {
		ID   string `path:"id"`
		Body struct {
			Name string `json:"name" minLength:"1" maxLength:"200"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "rename-token", Method: http.MethodPatch, Path: "/v1/me/tokens/{id}", Tags: []string{"Tokens"},
		Summary:     "Rename an API token",
		Description: "Changes only the name. A token may rename itself; renaming another token needs a signed-in session or a personal token with every scope."},
		func(ctx context.Context, in *renameIn) (*struct{ Body *domain.Token }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			t, err := s.p2.tokens.Rename(ctx, p, in.ID, in.Body.Name)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *domain.Token }{t}, nil
		})
}

// deviceFail adds Retry-After to a rate-limited lookup.
func (s *Server) deviceFail(err error) error {
	var de *tokens.DeviceError
	if errors.As(err, &de) && de.RetryAfter > 0 {
		p := problem(de.Status, de.Code, de.Title, de.Detail)
		p.RetryAfter = int(de.RetryAfter.Seconds()) + 1
		return huma.ErrorWithHeaders(p, http.Header{"Retry-After": {strconv.Itoa(p.RetryAfter)}})
	}
	return s.fail(err)
}

func (s *Server) serveDeviceStart(w http.ResponseWriter, r *http.Request) {
	var in tokens.DeviceStart
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch ct {
	case "application/json":
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
			writeExchangeErr(w, &tokens.ExchangeError{Status: 400, Code: "invalid_request", What: "The body is not valid JSON", Why: err.Error(),
				Fix: "send a JSON object with client_name, hostname, os, arch, version and optionally scope and lifetime, or use application/x-www-form-urlencoded."})
			return
		}
	case "application/x-www-form-urlencoded", "":
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		if err := r.ParseForm(); err != nil {
			writeExchangeErr(w, &tokens.ExchangeError{Status: 400, Code: "invalid_request", What: "The form body can't be read", Why: err.Error(), Fix: "send application/x-www-form-urlencoded fields."})
			return
		}
		f := r.PostForm
		life, _ := strconv.ParseInt(f.Get("lifetime"), 10, 64)
		in = tokens.DeviceStart{ClientID: f.Get("client_id"), ClientName: f.Get("client_name"), Hostname: f.Get("hostname"), OS: f.Get("os"),
			Arch: f.Get("arch"), Version: f.Get("version"), Scope: f.Get("scope"), Lifetime: life, PeerOrigin: f.Get("peer_origin"), PeerAddress: f.Get("peer_address")}
	default:
		writeExchangeErr(w, &tokens.ExchangeError{Status: 400, Code: "invalid_request", What: "Unsupported Content-Type " + ct,
			Why: "Device authorization takes a form (RFC 8628) or JSON.", Fix: "send Content-Type: application/x-www-form-urlencoded or application/json."})
		return
	}
	in.IP, in.UserAgent = s.clientIP(r), r.UserAgent()
	g, err := s.p2.tokens.StartDevice(r.Context(), in)
	if err != nil {
		var xe *tokens.ExchangeError
		if !errors.As(err, &xe) {
			s.log.Error("device authorization", "err", err)
			xe = &tokens.ExchangeError{Status: 500, Code: "server_error", What: "The sign-in could not start on the server", Why: "It has been logged.", Fix: "retry; if it keeps failing, an admin checks the server logs (journalctl -u kild)."}
		}
		writeExchangeErr(w, xe)
		return
	}
	uri := s.dashboardBase(r) + "/cli/authorize"
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(deviceAuthOut{DeviceCode: g.DeviceCode, UserCode: g.UserCode, VerificationURI: uri,
		VerificationURIComplete: uri + "?code=" + g.UserCode, ExpiresIn: g.ExpiresIn, Interval: g.Interval})
}

// dashboardBase is server.public_url, else the address the request came to.
func (s *Server) dashboardBase(r *http.Request) string {
	if u := s.publicURL(); u != "" {
		return u
	}
	scheme := "http"
	if r.TLS != nil || (setTrustForwarded.Get(s.cfg, config.Instance) && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")) {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}
