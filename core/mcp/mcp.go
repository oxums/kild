// Package mcp serves the Model Context Protocol over Streamable HTTP
// (docs/10 "MCP server", D108): one POST endpoint, JSON-RPC 2.0, answering
// with application/json.
//
// It follows the stateless revision 2026-07-28 (no initialize handshake, no
// sessions; each request carries its version in MCP-Protocol-Version and in
// _meta, plus Mcp-Method and Mcp-Name headers the server checks against the
// body; server/discover; resultType, ttlMs and cacheScope on results) and
// also serves clients on the previous, handshake-based revisions
// (2025-11-25, 2025-06-18, 2025-03-26): it answers initialize, accepts
// notifications with 202, ignores Mcp-Session-Id and answers GET and DELETE
// with 405, as the 2026-07-28 transport's backward-compatibility section
// asks. Sources: modelcontextprotocol.io/specification/2026-07-28 (changelog,
// basic/transports/streamable-http, basic/versioning, server/discover).
//
// What the tools are and who may call them is the Backend's business; this
// package only speaks the protocol.
package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
)

// Protocol versions, newest first.
const (
	Modern = "2026-07-28"
	Legacy = "2025-11-25"
)

// Supported lists every version served.
var Supported = []string{Modern, Legacy, "2025-06-18", "2025-03-26"}

// JSON-RPC and MCP error codes.
const (
	CodeParse          = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternal       = -32603
	CodeHeaderMismatch = -32020
	CodeUnsupported    = -32022
)

// Tool is one tool as tools/list shows it.
type Tool struct {
	Name        string          `json:"name"`
	Title       string          `json:"title,omitempty"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema"`
	// OutputSchema, when set, is what structuredContent of a successful call conforms to.
	OutputSchema json.RawMessage `json:"outputSchema,omitempty"`
	Annotations  *Annotations    `json:"annotations,omitempty"`
}

// Annotations are hints for clients (MCP ToolAnnotations).
type Annotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    bool   `json:"readOnlyHint"`
	DestructiveHint bool   `json:"destructiveHint"`
	IdempotentHint  bool   `json:"idempotentHint"`
	OpenWorldHint   bool   `json:"openWorldHint"`
}

// Result is a tools/call result.
type Result struct {
	Text       string
	Structured any
	IsError    bool
}

// Backend lists and calls tools for one request's caller.
type Backend interface {
	Tools(ctx context.Context) ([]Tool, error)
	Call(ctx context.Context, name string, args json.RawMessage) (*Result, error)
}

// Info describes the server.
type Info struct {
	Name, Version, Instructions string
	Description, WebsiteURL     string // serverInfo's description and websiteUrl (2025-11-25 on); empty: left out
	TTLMs                       int64  // tools/list freshness hint
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func write(w http.ResponseWriter, status int, id json.RawMessage, result any, e *rpcError) {
	if id == nil {
		id = json.RawMessage("null")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(response{JSONRPC: "2.0", ID: id, Result: result, Error: e})
}

// decodeHeader undoes the =?base64?…?= sentinel encoding.
func decodeHeader(v string) string {
	if inner, ok := strings.CutPrefix(v, "=?base64?"); ok {
		if inner, ok = strings.CutSuffix(inner, "?="); ok {
			if b, err := base64.StdEncoding.DecodeString(inner); err == nil {
				return string(b)
			}
		}
	}
	return v
}

// Serve answers one HTTP request on the MCP endpoint.
func Serve(w http.ResponseWriter, r *http.Request, b Backend, info Info, maxBody int64) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		write(w, http.StatusMethodNotAllowed, nil, nil, &rpcError{Code: CodeInvalidRequest,
			Message: "This MCP endpoint takes POST only (Streamable HTTP " + Modern + "); there is no GET stream and no session to delete."})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil || int64(len(body)) > maxBody {
		write(w, http.StatusRequestEntityTooLarge, nil, nil, &rpcError{Code: CodeInvalidRequest, Message: fmt.Sprintf("the request is larger than %d bytes (mcp.max_body)", maxBody)})
		return
	}
	var req request
	if err := json.Unmarshal(body, &req); err != nil || req.JSONRPC != "2.0" || req.Method == "" {
		msg := "not a JSON-RPC 2.0 request"
		if strings.HasPrefix(strings.TrimSpace(string(body)), "[") {
			msg = "batches are not supported: send one JSON-RPC message per POST"
		}
		write(w, http.StatusBadRequest, nil, nil, &rpcError{Code: CodeParse, Message: msg})
		return
	}
	if req.ID == nil { // a notification (notifications/initialized, cancelled…)
		w.WriteHeader(http.StatusAccepted)
		return
	}
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Version   string          `json:"protocolVersion"` // initialize
		Meta      map[string]any  `json:"_meta"`
	}
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			write(w, http.StatusBadRequest, req.ID, nil, &rpcError{Code: CodeInvalidParams, Message: "params: " + err.Error()})
			return
		}
	}
	version := r.Header.Get("MCP-Protocol-Version")
	if version == "" {
		version = "2025-03-26" // clients before 2025-06-18 sent no header
	}
	if req.Method != "initialize" && !slices.Contains(Supported, version) {
		write(w, http.StatusBadRequest, req.ID, nil, &rpcError{Code: CodeUnsupported, Message: "Unsupported protocol version",
			Data: map[string]any{"supported": Supported, "requested": version}})
		return
	}
	modern := version == Modern
	if modern {
		if e := checkHeaders(r, req.Method, params.Name, params.Meta, version); e != nil {
			write(w, http.StatusBadRequest, req.ID, nil, e)
			return
		}
	}
	ctx := r.Context()
	serverInfo := map[string]any{"name": info.Name, "version": info.Version}
	if info.Description != "" {
		serverInfo["description"] = info.Description
	}
	if info.WebsiteURL != "" {
		serverInfo["websiteUrl"] = info.WebsiteURL
	}
	meta := map[string]any{"io.modelcontextprotocol/serverInfo": serverInfo}
	switch req.Method {
	case "initialize":
		v := params.Version
		if !slices.Contains(Supported[1:], v) {
			v = Legacy
		}
		write(w, http.StatusOK, req.ID, map[string]any{"protocolVersion": v, "capabilities": map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo": serverInfo, "instructions": info.Instructions}, nil)
	case "server/discover":
		write(w, http.StatusOK, req.ID, map[string]any{"resultType": "complete", "supportedVersions": Supported,
			"capabilities": map[string]any{"tools": map[string]any{}}, "_meta": meta, "instructions": info.Instructions,
			"ttlMs": info.TTLMs, "cacheScope": "private"}, nil)
	case "ping":
		write(w, http.StatusOK, req.ID, map[string]any{}, nil)
	case "tools/list":
		tools, err := b.Tools(ctx)
		if err != nil {
			write(w, http.StatusOK, req.ID, nil, &rpcError{Code: CodeInternal, Message: err.Error()})
			return
		}
		write(w, http.StatusOK, req.ID, map[string]any{"resultType": "complete", "tools": tools, "ttlMs": info.TTLMs, "cacheScope": "private", "_meta": meta}, nil)
	case "tools/call":
		if params.Name == "" {
			write(w, http.StatusOK, req.ID, nil, &rpcError{Code: CodeInvalidParams, Message: "params.name is required"})
			return
		}
		args := params.Arguments
		if len(args) == 0 || string(args) == "null" {
			args = json.RawMessage(`{}`)
		}
		res, err := b.Call(ctx, params.Name, args)
		if err != nil {
			var unknown *UnknownToolError
			if errors.As(err, &unknown) {
				write(w, http.StatusOK, req.ID, nil, &rpcError{Code: CodeInvalidParams, Message: err.Error()})
				return
			}
			res = &Result{Text: err.Error(), IsError: true}
		}
		out := map[string]any{"resultType": "complete", "content": []map[string]any{{"type": "text", "text": res.Text}}, "isError": res.IsError, "_meta": meta}
		if res.Structured != nil {
			// Any JSON value since 2026-07-28; earlier revisions take an object only.
			if _, obj := res.Structured.(map[string]any); modern || obj || isStruct(res.Structured) {
				out["structuredContent"] = res.Structured
			}
		}
		write(w, http.StatusOK, req.ID, out, nil)
	case "resources/list", "prompts/list", "resources/templates/list": // none offered; answered so generic clients don't fail
		key := map[string]string{"resources/list": "resources", "prompts/list": "prompts", "resources/templates/list": "resourceTemplates"}[req.Method]
		write(w, http.StatusOK, req.ID, map[string]any{"resultType": "complete", key: []any{}, "ttlMs": info.TTLMs, "cacheScope": "private"}, nil)
	default:
		status := http.StatusOK
		if modern {
			status = http.StatusNotFound
		}
		write(w, status, req.ID, nil, &rpcError{Code: CodeMethodNotFound, Message: "Method not found: " + req.Method})
	}
}

func checkHeaders(r *http.Request, method, name string, meta map[string]any, version string) *rpcError {
	mismatch := func(msg string) *rpcError {
		return &rpcError{Code: CodeHeaderMismatch, Message: "Header mismatch: " + msg}
	}
	if h := r.Header.Get("Mcp-Method"); h != method {
		return mismatch(fmt.Sprintf("Mcp-Method header %q does not match body method %q", h, method))
	}
	if method == "tools/call" || method == "prompts/get" {
		if h := decodeHeader(r.Header.Get("Mcp-Name")); h != name {
			return mismatch(fmt.Sprintf("Mcp-Name header %q does not match body value %q", h, name))
		}
	}
	if v, ok := meta["io.modelcontextprotocol/protocolVersion"].(string); ok && v != version {
		return mismatch(fmt.Sprintf("MCP-Protocol-Version header %q does not match _meta protocolVersion %q", version, v))
	}
	return nil
}

// isStruct: v encodes as a JSON object (a Go struct or a pointer to one).
func isStruct(v any) bool {
	b, err := json.Marshal(v)
	return err == nil && len(b) > 0 && b[0] == '{'
}

// UnknownToolError is a call to a tool the caller cannot see.
type UnknownToolError struct{ Name string }

func (e *UnknownToolError) Error() string {
	return fmt.Sprintf("no tool %q: call tools/list for the tools this token and session may use", e.Name)
}
