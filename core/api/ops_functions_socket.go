package api

// The Test tab's WebSocket mode: an authenticated bridge from the editor to
// a function's WebSocket. A browser can neither send headers with a
// WebSocket nor learn why a handshake failed (the error event carries no
// detail, by design: WHATWG WebSockets §"feedback from the protocol"), so
// the editor connects here instead and Kild makes the handshake itself, with
// the user's path, headers and subprotocols, through the same runner path the
// function's domains use (functions.OpenSocket, Relay). Every message is a
// JSON text frame, so text and binary messages, close codes Kild cannot put
// on the wire (1005, 1006) and refusals all reach the transcript intact.

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/functions"
)

// testSocketIn is a client message of the test socket.
type testSocketIn struct {
	Type      string            `json:"type"` // open, send, close
	Path      string            `json:"path,omitempty"`
	Query     string            `json:"query,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	Protocols []string          `json:"protocols,omitempty"`
	Data      string            `json:"data,omitempty"`
	Binary    bool              `json:"binary,omitempty"` // data is base64
	Code      int               `json:"code,omitempty"`
	Reason    string            `json:"reason,omitempty"`
}

// testSocketOut is a server message of the test socket.
type testSocketOut struct {
	Type       string                `json:"type"` // open, refused, message, closed, error
	Protocol   string                `json:"protocol,omitempty"`
	Status     int                   `json:"status,omitempty"`
	Headers    map[string]string     `json:"headers,omitempty"`
	Body       string                `json:"body,omitempty"`
	Data       string                `json:"data,omitempty"`
	Binary     bool                  `json:"binary,omitempty"`
	At         int64                 `json:"at,omitempty"`
	Code       int                   `json:"code,omitempty"`
	Reason     string                `json:"reason,omitempty"`
	By         string                `json:"by,omitempty"`
	Invocation *functions.Invocation `json:"invocation,omitempty"`
	ErrCode    string                `json:"errorCode,omitempty"`
	Title      string                `json:"title,omitempty"`
	Detail     string                `json:"detail,omitempty"`
}

func (s *Server) registerFunctionSocket() {
	s.mux.HandleFunc("GET /v1/functions/{id}/test-socket", s.serveTestSocket)
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "test-function-socket", Method: http.MethodGet, Path: "/v1/functions/{id}/test-socket", Tags: []string{"Functions"},
		Summary: "Test a function's WebSocket (WebSocket)",
		Description: "Upgrades to a WebSocket that bridges to the serving deployment's WebSocket handler (needs the deploy right on its environment), for the editor's Test tab: " +
			"Kild makes the handshake with your path, headers and subprotocols, so failures come back explained. Every message is a JSON text frame. " +
			"Client: `{\"type\":\"open\",\"path\":\"/chat\",\"query\":\"room=1\",\"headers\":{},\"protocols\":[]}` first, then `{\"type\":\"send\",\"data\":\"hi\"}` " +
			"(`\"binary\":true` with base64 data) and `{\"type\":\"close\",\"code\":1000,\"reason\":\"\"}`. " +
			"Server: `{\"type\":\"open\",\"protocol\",\"headers\"}` once the function accepted, or `{\"type\":\"refused\",\"status\",\"headers\",\"body\",\"binary\",\"invocation\"}` with what it answered instead; " +
			"`{\"type\":\"message\",\"data\",\"binary\",\"at\"}` for each of its messages; `{\"type\":\"closed\",\"code\",\"reason\",\"by\",\"invocation\"}` at the end (by: client, function or kild); " +
			"`{\"type\":\"error\",\"errorCode\",\"title\",\"detail\"}` when it cannot start. The session is recorded as a test invocation. " +
			"Real clients connect to the function itself: its domains, /fn/{id}/… when public, or /v1/functions/{id}/invoke/… with a token. " +
			"Browsers authenticate with the session cookie; other clients send `Authorization: Bearer`.",
		Parameters: []*huma.Param{{Name: "id", In: "path", Required: true, Schema: &huma.Schema{Type: "string"}}},
		Responses:  map[string]*huma.Response{"101": {Description: "Switching to the WebSocket protocol."}},
	})
}

func (s *Server) serveTestSocket(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: originHosts(s.origins)})
	if err != nil {
		return // Accept answered
	}
	ctx := r.Context()
	fail := func(code, title, detail string) {
		_ = wsjson.Write(ctx, conn, testSocketOut{Type: "error", ErrCode: code, Title: title, Detail: detail})
		_ = conn.Close(websocket.StatusPolicyViolation, code)
	}
	p := principalFrom(ctx)
	if p == nil {
		fail("unauthenticated", "Not signed in", "Sign in again, then connect.")
		return
	}
	e, _, _, err := s.fnResource(ctx, p, authz.Deploy, id)
	if err != nil {
		var pr *Problem
		if errors.As(s.fail(err), &pr) {
			fail(pr.Code, pr.Title, pr.Detail)
		} else {
			fail("internal", "Couldn't open the test socket", err.Error())
		}
		return
	}
	var open testSocketIn
	octx, cancel := context.WithTimeout(ctx, functions.SetGatewayHeaderTimeout.Get(s.cfg, config.Instance))
	err = wsjson.Read(octx, conn, &open)
	cancel()
	if err != nil || open.Type != "open" {
		fail("invalid", "No open message", `Send {"type":"open","path":"/"} first.`)
		return
	}
	req := functions.Request{Trigger: functions.TriggerTest, Method: http.MethodGet, Path: open.Path, Query: strings.TrimPrefix(open.Query, "?"), Header: http.Header{}}
	for k, v := range open.Headers {
		if ck := http.CanonicalHeaderKey(k); !strings.HasPrefix(ck, "Sec-Websocket-") && ck != "Connection" && ck != "Upgrade" {
			req.Header.Set(k, v)
		}
	}
	functions.StripTriggerHeaders(req.Header)
	if req.Path == "" || req.Path[0] != '/' {
		req.Path = "/" + req.Path
	}
	sock, refused, err := s.fn.OpenSocket(ctx, e.ID, id, req, open.Protocols)
	if err != nil {
		fail("not_deployed", "Not deployed", err.Error())
		return
	}
	if refused != nil {
		out := testSocketOut{Type: "refused", Status: refused.Status, Headers: map[string]string{}, Invocation: &refused.Invocation}
		for k := range refused.Header {
			out.Headers[strings.ToLower(k)] = refused.Header.Get(k)
		}
		if utf8.Valid(refused.Body) {
			out.Body = string(refused.Body)
		} else {
			out.Body, out.Binary = base64.StdEncoding.EncodeToString(refused.Body), true
		}
		_ = wsjson.Write(ctx, conn, out)
		_ = conn.Close(websocket.StatusNormalClosure, "")
		return
	}
	out := testSocketOut{Type: "open", Protocol: sock.Protocol, Status: http.StatusSwitchingProtocols, Headers: map[string]string{}}
	for k := range sock.Header {
		out.Headers[strings.ToLower(k)] = sock.Header.Get(k)
	}
	if err := wsjson.Write(ctx, conn, out); err != nil {
		sock.Abort(ctx, http.StatusSwitchingProtocols, "the test client left before the session started")
		return
	}
	conn.SetReadLimit(int64(sock.MaxMessage())*4/3 + 1024) // base64 inside JSON
	inv := s.fn.Relay(ctx, sock, testPeer{conn})
	if ws := inv.WebSocket; ws != nil { // fails harmlessly when the client is gone
		_ = wsjson.Write(ctx, conn, testSocketOut{Type: "closed", Code: ws.CloseCode, Reason: ws.CloseReason, By: ws.ClosedBy, Invocation: inv})
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}
}

// testPeer is the test socket as Relay's client side.
type testPeer struct{ conn *websocket.Conn }

func (p testPeer) Read(ctx context.Context) (functions.Frame, error) {
	for {
		var m testSocketIn
		if err := wsjson.Read(ctx, p.conn, &m); err != nil {
			if errors.Is(err, websocket.ErrMessageTooBig) {
				return functions.Frame{}, &functions.Close{Code: int(websocket.StatusMessageTooBig), Reason: "the test message is over functions.websocket.max_message_bytes"}
			}
			return functions.Frame{}, &functions.Close{Code: int(websocket.StatusAbnormalClosure), Reason: "the test client disconnected"}
		}
		switch m.Type {
		case "send":
			if !m.Binary {
				return functions.Frame{Data: []byte(m.Data)}, nil
			}
			if b, err := base64.StdEncoding.DecodeString(m.Data); err == nil {
				return functions.Frame{Binary: true, Data: b}, nil
			}
		case "close":
			code := m.Code
			if code == 0 {
				code = int(websocket.StatusNormalClosure)
			}
			return functions.Frame{}, &functions.Close{Code: code, Reason: m.Reason}
		}
	}
}

func (p testPeer) Write(ctx context.Context, f functions.Frame) error {
	out := testSocketOut{Type: "message", Data: string(f.Data), Binary: f.Binary, At: time.Now().UnixMilli()}
	if f.Binary {
		out.Data = base64.StdEncoding.EncodeToString(f.Data)
	}
	return wsjson.Write(ctx, p.conn, out)
}

// Close: the closed message goes out once the session is recorded (serveTestSocket).
func (testPeer) Close(functions.Close) {}
