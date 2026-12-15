package dbx

// The explorers of databases whose API is JSON over HTTP (CouchDB, Qdrant).
// Their console takes one request per run, written the way both projects' own
// consoles and docs write them (Fauxton, Qdrant's Web UI console):
//
//	GET /_all_dbs
//	POST /orders/_find
//	{"selector": {"status": "open"}, "limit": 20}
//
// The method is optional (GET), the body is JSON. Read-only mode is enforced
// before sending: GET and HEAD, plus the POST endpoints each engine lists as
// reads (searches and queries), run; anything else needs Write mode.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

type httpAPI struct {
	t      *target
	base   string
	header http.Header
	hc     *http.Client
	limit  int64 // most response bytes read
}

func newHTTPAPI(t *target, header http.Header) *httpAPI {
	scheme := "http"
	if t.u.Scheme == "https" {
		scheme = "https"
	}
	// Big enough for a full page of full cells, so the caps in Options cut, not this.
	limit := int64(t.o.MaxRows+1)*int64(t.o.MaxCellBytes) + 1<<20
	return &httpAPI{t: t, base: scheme + "://" + t.host, header: header, limit: limit,
		hc: &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 1}}}
}

func (a *httpAPI) close() { a.hc.CloseIdleConnections() }

// apiError is a non-2xx answer.
type apiError struct {
	status int
	msg    string
}

func (e *apiError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.status, e.msg) }

// call sends one request and decodes the JSON answer into out (when not nil).
func (a *httpAPI) call(ctx context.Context, method, path string, body []byte, out any) (int, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, rd)
	if err != nil {
		return 0, err
	}
	for k, v := range a.header {
		req.Header[k] = v
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := a.hc.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(res.Body, a.limit+1))
	if err != nil {
		return res.StatusCode, err
	}
	if int64(len(raw)) > a.limit {
		return res.StatusCode, a.t.wrap(CodeQueryFailed, "The answer is too large to show",
			fmt.Sprintf("The database answered with more than %d bytes.", a.limit),
			"Ask for fewer results (a limit in the body), or raise db.explorer.max_rows / db.explorer.max_cell_bytes.", nil)
	}
	if res.StatusCode >= 300 {
		return res.StatusCode, &apiError{status: res.StatusCode, msg: apiMessage(raw)}
	}
	if out != nil && len(bytes.TrimSpace(raw)) > 0 {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber() // Qdrant point ids are u64: a float64 would round them
		if err := d.Decode(out); err != nil {
			return res.StatusCode, fmt.Errorf("the answer is not JSON: %w", err)
		}
	}
	return res.StatusCode, nil
}

// apiMessage reads the error out of CouchDB ({"error","reason"}) and Qdrant
// ({"status":{"error"}}) answers, else the first bytes of the body.
func apiMessage(raw []byte) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) == nil {
		if r, ok := m["reason"].(string); ok {
			if e, ok := m["error"].(string); ok && e != "" {
				return e + ": " + r
			}
			return r
		}
		if st, ok := m["status"].(map[string]any); ok {
			if e, ok := st["error"].(string); ok {
				return e
			}
		}
	}
	s := strings.TrimSpace(string(raw))
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

// httpError maps a failed call to what happened, why and how to fix it.
func httpError(t *target, err error, connecting bool) *Error {
	var ae *apiError
	if errors.As(err, &ae) {
		switch {
		case ae.status == http.StatusUnauthorized || (connecting && ae.status == http.StatusForbidden):
			return t.authFailed(err)
		case ae.status == http.StatusForbidden:
			return t.permission(err)
		case ae.status == http.StatusNotFound:
			return t.notFound("Nothing at that path", ae.msg, "Check the path's spelling (database, collection and document names are case-sensitive), or refresh the object list.", err)
		case ae.status == http.StatusBadRequest || ae.status == http.StatusUnprocessableEntity || ae.status == http.StatusMethodNotAllowed:
			return t.syntax(err)
		case ae.status == http.StatusRequestTimeout || ae.status == http.StatusGatewayTimeout:
			return t.timeout(err)
		}
		return t.failed(err, "")
	}
	if e, ok := t.generic(err, connecting); ok {
		return e
	}
	if connecting {
		return t.unreachable(err)
	}
	return t.failed(err, "")
}

// httpRequest is one console request.
type httpRequest struct {
	method string
	path   string // with the query
	body   []byte
}

var httpMethods = setOf("GET", "HEAD", "POST", "PUT", "PATCH", "DELETE")

// parseHTTPRequest reads "[METHOD] /path" and an optional JSON body after it,
// on the same line or the next ones.
func parseHTTPRequest(text string) (httpRequest, error) {
	word := func(s string) (string, string) {
		s = strings.TrimLeft(s, " \t\r\n")
		if i := strings.IndexAny(s, " \t\r\n"); i >= 0 {
			return s[:i], s[i:]
		}
		return s, ""
	}
	r := httpRequest{method: "GET"}
	first, rest := word(text)
	if httpMethods[strings.ToUpper(first)] {
		r.method = strings.ToUpper(first)
		first, rest = word(rest)
	}
	if first == "" {
		return httpRequest{}, errors.New("no path; write the request as METHOD /path, e.g. GET /_all_dbs")
	}
	r.path = first
	if !strings.HasPrefix(r.path, "/") && !strings.Contains(r.path, "://") && strings.ToUpper(r.path) == r.path && strings.Trim(r.path, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") == "" {
		return httpRequest{}, fmt.Errorf("%s is not a method the explorer sends; use GET, HEAD, POST, PUT, PATCH or DELETE", r.path)
	}
	if strings.Contains(r.path, "://") {
		return httpRequest{}, errors.New("give only the path (/collections), not a full URL: the explorer always talks to this database")
	}
	if !strings.HasPrefix(r.path, "/") {
		r.path = "/" + r.path
	}
	if _, err := url.ParseRequestURI(r.path); err != nil {
		return httpRequest{}, fmt.Errorf("the path %q is not valid: %v", r.path, err)
	}
	if rest = strings.TrimSpace(rest); rest != "" {
		if !json.Valid([]byte(rest)) {
			return httpRequest{}, errors.New("the body after the path is not valid JSON (a space in the path must be written %20)")
		}
		r.body = []byte(rest)
	}
	return r, nil
}

// segments splits the request path (without the query) into unescaped parts.
func (r httpRequest) segments() []string {
	p, _, _ := strings.Cut(r.path, "?")
	var out []string
	for _, s := range strings.Split(strings.Trim(p, "/"), "/") {
		if u, err := url.PathUnescape(s); err == nil {
			s = u
		}
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// httpRules is what one engine counts as a read and as dangerous.
type httpRules struct {
	readPost  func(seg []string) bool
	dangerous func(r httpRequest, seg []string) string // a reason, or ""
}

func classifyHTTP(text string, rules httpRules) Classification {
	r, err := parseHTTPRequest(text)
	if err != nil {
		return Classification{Write: true, Reason: "Kild can't read this request, so it treats it as a write."}
	}
	seg := r.segments()
	if why := rules.dangerous(r, seg); why != "" {
		return Classification{Write: true, Dangerous: true, Reason: why}
	}
	switch {
	case r.method == "GET" || r.method == "HEAD":
		return Classification{}
	case r.method == "POST" && rules.readPost(seg):
		return Classification{}
	case r.method == "DELETE":
		return Classification{Write: true, Reason: "DELETE removes what the path names."}
	}
	return Classification{Write: true, Reason: r.method + " " + r.path + " changes data or server state."}
}

// runHTTP runs a console request after the read-only check.
func (a *httpAPI) runHTTP(ctx context.Context, text string, write bool, rules httpRules, prepare func(*httpRequest)) (*Result, error) {
	r, err := parseHTTPRequest(text)
	if err != nil {
		return nil, a.t.wrap(CodeSyntax, "The request isn't one the explorer can send", err.Error(),
			"Write one request: METHOD /path on the first line, then an optional JSON body, for example POST /orders/_find {\"selector\": {}}.", err)
	}
	if !write {
		if cl := classifyHTTP(text, rules); cl.Write {
			return nil, a.t.readOnly(cl.Reason, nil)
		}
	}
	if prepare != nil {
		prepare(&r)
	}
	ctx, cancel := context.WithTimeout(ctx, a.t.o.StatementTimeout)
	defer cancel()
	start := time.Now()
	var out any
	status, err := a.call(ctx, r.method, r.path, r.body, &out)
	if err != nil {
		return nil, httpError(a.t, err, false)
	}
	res := jsonResult(out, a.t.o)
	res.Command = fmt.Sprintf("%s %d", r.method, status)
	res.ElapsedMs = elapsed(start)
	return res, nil
}

// jsonResult makes a table of a JSON answer: the documents or points in it
// when it holds a list, else one row of its fields.
func jsonResult(v any, o Options) *Result {
	rows := jsonRows(v)
	cv := conv{max: o.MaxCellBytes}
	res := mapsResult(rows, &cv, o.MaxRows, "_id", "_rev", "id")
	res.Truncated = res.Truncated || cv.truncated
	return res
}

// jsonRows finds the list an answer carries: CouchDB's docs (_find) and rows
// (_all_docs, views; their doc when included), Qdrant's result (or its points,
// hits, collections, groups or snapshots).
func jsonRows(v any) []map[string]any {
	if m, ok := v.(map[string]any); ok {
		if r, ok := m["result"]; ok {
			if rm, ok := r.(map[string]any); ok {
				for _, k := range []string{"points", "hits", "collections", "groups", "snapshots", "aliases"} {
					if l, ok := rm[k].([]any); ok {
						return listRows(l)
					}
				}
				return []map[string]any{rm}
			}
			if l, ok := r.([]any); ok {
				return listRows(l)
			}
			return []map[string]any{{"result": r}}
		}
		for _, k := range []string{"docs", "rows", "results"} {
			if l, ok := m[k].([]any); ok {
				return listRows(l)
			}
		}
		return []map[string]any{m}
	}
	if l, ok := v.([]any); ok {
		return listRows(l)
	}
	if v == nil {
		return nil
	}
	return []map[string]any{{"value": v}}
}

func listRows(l []any) []map[string]any {
	out := make([]map[string]any, 0, len(l))
	for _, e := range l {
		switch x := e.(type) {
		case map[string]any:
			if d, ok := x["doc"].(map[string]any); ok { // CouchDB include_docs
				x = d
			}
			out = append(out, x)
		default:
			out = append(out, map[string]any{"value": x})
		}
	}
	return out
}

// mapsResult makes a table whose columns are the rows' keys: first the ones
// named in first (when present), then the rest in sorted order.
func mapsResult(rows []map[string]any, cv *conv, maxRows int, first ...string) *Result {
	res := &Result{Columns: []Column{}, Rows: [][]any{}}
	if len(rows) > maxRows {
		rows, res.Truncated = rows[:maxRows], true
	}
	seen := map[string]bool{}
	var rest []string
	for _, r := range rows {
		for k := range r {
			if !seen[k] {
				seen[k] = true
				rest = append(rest, k)
			}
		}
	}
	sort.Strings(rest)
	var cols []string
	for _, k := range first {
		if seen[k] {
			cols = append(cols, k)
			delete(seen, k)
		}
	}
	for _, k := range rest {
		if seen[k] {
			cols = append(cols, k)
		}
	}
	for _, k := range cols {
		res.Columns = append(res.Columns, Column{Name: k})
	}
	for _, r := range rows {
		row := make([]any, len(cols))
		for i, k := range cols {
			if v, ok := r[k]; ok {
				row[i] = cv.value(v)
			}
		}
		res.Rows = append(res.Rows, row)
	}
	return res
}
