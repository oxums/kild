package kvs

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dataapi"
	kvv1 "github.com/lu2000luk/kild/gen/kild/kv/v1"
	"github.com/lu2000luk/kild/plugins/kv/builtin"
)

// The key-value routes of the data API (D273), under /v1/data/kv/{id}/.
// sdk/kv has the clients; site guides/kv the reference. Keys travel in the
// path (percent-encoded; "/" may stay literal), the namespace in ?ns=.

// Register adds the key-value routes to the data API.
func (s *Service) Register(d *dataapi.Server) {
	d.Handle("kv", http.MethodGet, "keys/{key...}", dataapi.VerbRead, s.dataGet)
	d.Handle("kv", http.MethodPut, "keys/{key...}", dataapi.VerbWrite, s.dataPut)
	d.Handle("kv", http.MethodDelete, "keys/{key...}", dataapi.VerbWrite, s.dataDelete)
	d.Handle("kv", http.MethodGet, "keys", dataapi.VerbRead, s.dataList)
	d.Handle("kv", http.MethodPost, "bulk/get", dataapi.VerbRead, s.dataBulkGet)
	d.Handle("kv", http.MethodPost, "bulk", dataapi.VerbWrite, s.dataBulk)
	d.Handle("kv", http.MethodPost, "incr/{key...}", dataapi.VerbWrite, s.dataIncr)
	d.Handle("kv", http.MethodPost, "expire/{key...}", dataapi.VerbWrite, s.dataExpire)
	d.Handle("kv", http.MethodGet, "watch", dataapi.VerbRead, s.dataWatch)
	d.Handle("kv", http.MethodGet, "", dataapi.VerbRead, s.dataStats)
}

// kvFor resolves the store a checked token named.
func (s *Service) kvFor(w http.ResponseWriter, r *http.Request, res dataapi.Resource) *KV {
	if !Flag.On(s.cfg, chain(res.Project, res.Env)) {
		dataapi.Problem(w, http.StatusNotFound, "feature_off", "Key-value stores are turned off",
			"An admin turned flags.kv off for this project or instance. Turn it on: kild config set flags.kv true.")
		return nil
	}
	k, err := s.Get(r.Context(), res.ID)
	if err != nil {
		s.writeErr(w, r, err)
		return nil
	}
	return k
}

// writeErr turns a store error into a problem that says what, why and the fix.
func (s *Service) writeErr(w http.ResponseWriter, r *http.Request, err error) {
	msg := Message(err)
	switch {
	case errors.Is(err, ErrNotKV):
		dataapi.Problem(w, http.StatusNotFound, "not_found", "No such key-value store", "The token's resource is not a key-value store in its environment's head revision. Connect the service to the store again and redeploy it.")
		return
	case errors.Is(err, ErrNoStore):
		w.Header().Set("Retry-After", "5")
		dataapi.Problem(w, http.StatusServiceUnavailable, "store_unavailable", "Key-value store unavailable", msg)
		return
	case r.Context().Err() != nil:
		return // the client left; nothing to tell
	}
	status, code, title := Status(err)
	if status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "1")
	}
	if status == http.StatusInternalServerError {
		s.log.Warn("key-value data API", "path", r.URL.Path, "err", err)
	}
	dataapi.Problem(w, status, code, title, msg)
}

// Status maps a store error's code to an HTTP status, a problem code and a title.
func Status(err error) (int, string, string) {
	switch connect.CodeOf(err) {
	case connect.CodeInvalidArgument:
		return http.StatusBadRequest, "invalid", "Invalid request"
	case connect.CodeNotFound:
		if isKeyMissing(err) {
			return http.StatusNotFound, "not_found", "No such key"
		}
		return http.StatusServiceUnavailable, "not_ready", "The store is not ready yet"
	case connect.CodeFailedPrecondition:
		if strings.Contains(Message(err), "64-bit") {
			return http.StatusConflict, "overflow", "The counter would overflow"
		}
		return http.StatusConflict, "not_a_number", "Not a number"
	case connect.CodeResourceExhausted:
		return http.StatusInsufficientStorage, "kv_full", "The store is full"
	case connect.CodeOutOfRange:
		return http.StatusGone, "too_old", "Those changes are gone"
	case connect.CodeUnimplemented:
		return http.StatusNotImplemented, "unsupported", "The store cannot do this"
	case connect.CodeAborted:
		return http.StatusConflict, "busy", "The key kept changing"
	case connect.CodeUnavailable, connect.CodeDeadlineExceeded:
		return http.StatusServiceUnavailable, "store_unavailable", "Key-value store unavailable"
	}
	return http.StatusInternalServerError, "internal", "Key-value error"
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) // the client may have left
}

func readErr(w http.ResponseWriter, err error) {
	if dataapi.MaxBodyError(err) {
		dataapi.Problem(w, http.StatusRequestEntityTooLarge, "too_large", "Request too large",
			"The body is over dataapi.body.max_bytes. Put large values in a bucket and keep their key here, send fewer operations per bulk, or raise the setting.")
		return
	}
	dataapi.Problem(w, http.StatusBadRequest, "invalid", "Could not read the body", err.Error())
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		if dataapi.MaxBodyError(err) {
			readErr(w, err)
			return false
		}
		if errors.Is(err, io.EOF) {
			err = errors.New("the body is empty")
		}
		dataapi.Problem(w, http.StatusBadRequest, "invalid", "The body is not valid JSON", err.Error()+". Send a JSON object as in the data API reference.")
		return false
	}
	return true
}

// keyArgs reads and checks the namespace (?ns=) and, when withKey, the key in the path.
func (s *Service) keyArgs(w http.ResponseWriter, r *http.Request, k *KV, withKey bool) (ns, key string, ok bool) {
	ns = r.URL.Query().Get("ns")
	if why := builtin.ValidNamespace(ns); why != "" {
		dataapi.Problem(w, http.StatusBadRequest, "invalid_namespace", "Invalid namespace", why+".")
		return "", "", false
	}
	if !withKey {
		return ns, "", true
	}
	key = r.PathValue("key")
	if why := builtin.ValidKey(key, int(k.Settings.KeyMaxBytes)); why != "" {
		dataapi.Problem(w, http.StatusBadRequest, "invalid_key", "Invalid key", why+".")
		return "", "", false
	}
	return ns, key, true
}

// ttlArg reads a ttl in whole seconds (1 or more); present reports whether it was given.
func ttlArg(v string) (ms int64, present bool, err error) {
	if v == "" {
		return 0, false, nil
	}
	n, perr := strconv.ParseInt(v, 10, 64)
	if perr != nil || n < 1 || n > 10*365*24*3600 {
		return 0, true, fmt.Errorf("ttl %q: give whole seconds from 1 to 315360000 (ten years); leave it out for no expiry, or call /expire/{key} with ttl 0 to clear one", v)
	}
	return n * 1000, true, nil
}

// expiresAt is the absolute expiry of a put: its ttl, or the store's defaultTtl, or never.
func (s *Service) expiresAt(k *KV, ttlMs int64, given bool) int64 {
	switch {
	case given:
		return s.now().UnixMilli() + ttlMs
	case k.Config.DefaultTTL > 0:
		return s.now().UnixMilli() + k.Config.DefaultTTL
	}
	return 0
}

// etag reads If-Match: a quoted version ("12"), a bare one (12), or "*"; 0 when absent.
func etag(h string) (v uint64, any bool, err error) {
	h = strings.TrimSpace(h)
	switch {
	case h == "":
		return 0, false, nil
	case h == "*":
		return 0, true, nil
	case strings.HasPrefix(h, "W/"):
		return 0, false, errors.New("If-Match takes a strong entity tag: send the ETag of a GET as it came, without W/")
	}
	n, perr := strconv.ParseUint(strings.Trim(h, `"`), 10, 64)
	if perr != nil || n == 0 || strings.Contains(h, ",") {
		return 0, false, fmt.Errorf("If-Match %q: send one version as the ETag of a GET gave it, like \"12\"", h)
	}
	return n, false, nil
}

func versionTag(v uint64) string { return `"` + strconv.FormatUint(v, 10) + `"` }

func mismatch(w http.ResponseWriter, key string, current uint64, extra map[string]any) {
	body := map[string]any{"status": http.StatusPreconditionFailed, "code": "version_mismatch", "title": "The key changed", "currentVersion": current}
	if current == 0 {
		body["detail"] = fmt.Sprintf("%q is not there (any more), so a write conditioned on its version did nothing. Read it again, then retry; use If-None-Match: * to create it.", key)
	} else {
		body["detail"] = fmt.Sprintf("%q is at version %d now, so the conditional write did nothing: someone else wrote it first. Read it again (GET), merge, and retry with If-Match: \"%d\".", key, current, current)
	}
	for k, v := range extra {
		body[k] = v
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(http.StatusPreconditionFailed)
	_ = json.NewEncoder(w).Encode(body) // the client may have left
}

// GET /keys/{key}: the raw value.
func (s *Service) dataGet(w http.ResponseWriter, r *http.Request, res dataapi.Resource) {
	k := s.kvFor(w, r, res)
	if k == nil {
		return
	}
	ns, key, ok := s.keyArgs(w, r, k, true)
	if !ok {
		return
	}
	out, err := Call(r.Context(), s, k, func() (*connect.Response[kvv1.GetResponse], error) {
		return k.Backend.Get(r.Context(), connect.NewRequest(&kvv1.GetRequest{Store: k.StoreName(), Ns: ns, Key: key}))
	})
	if err != nil {
		if isKeyMissing(err) {
			dataapi.Problem(w, http.StatusNotFound, "not_found", "No such key", fmt.Sprintf("%q is not in this store%s, or it expired. PUT it first.", key, nsNote(ns)))
			return
		}
		s.writeErr(w, r, err)
		return
	}
	e := out.Msg.Entry
	h := w.Header()
	ct := e.ContentType
	if ct == "" {
		ct = "application/octet-stream"
	}
	h.Set("Content-Type", ct)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox")
	h.Set("ETag", versionTag(e.Version))
	h.Set("Kild-Version", strconv.FormatUint(e.Version, 10))
	if e.ExpiresAtMs > 0 {
		h.Set("Kild-Expires-At", strconv.FormatInt(e.ExpiresAtMs, 10))
	}
	h.Set("Content-Length", strconv.Itoa(len(e.Value)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(e.Value) // the client may have left
	}
}

func nsNote(ns string) string {
	if ns == "" {
		return ""
	}
	return " (namespace " + strconv.Quote(ns) + ")"
}

// PUT /keys/{key}: the raw body is the value.
func (s *Service) dataPut(w http.ResponseWriter, r *http.Request, res dataapi.Resource) {
	k := s.kvFor(w, r, res)
	if k == nil {
		return
	}
	ns, key, ok := s.keyArgs(w, r, k, true)
	if !ok {
		return
	}
	ttl, given, err := ttlArg(r.URL.Query().Get("ttl"))
	if err != nil {
		dataapi.Problem(w, http.StatusBadRequest, "invalid_ttl", "Invalid expiry", err.Error())
		return
	}
	ifv, ifAny, err := etag(r.Header.Get("If-Match"))
	if err != nil {
		dataapi.Problem(w, http.StatusBadRequest, "invalid", "Bad If-Match", err.Error())
		return
	}
	inm := strings.TrimSpace(r.Header.Get("If-None-Match"))
	if inm != "" && inm != "*" {
		dataapi.Problem(w, http.StatusBadRequest, "invalid", "Bad If-None-Match", "Only If-None-Match: * is understood (create the key only if it is absent).")
		return
	}
	if inm != "" && (ifv > 0 || ifAny) {
		dataapi.Problem(w, http.StatusBadRequest, "invalid", "Two conditions", "Send If-Match (only at this version) or If-None-Match: * (only if absent), not both.")
		return
	}
	keep := r.Header.Get("Kild-Keep-Ttl") == "1" || strings.EqualFold(r.Header.Get("Kild-Keep-Ttl"), "true")
	if keep && given {
		dataapi.Problem(w, http.StatusBadRequest, "invalid", "Two expiries", "Send ttl or Kild-Keep-Ttl: 1, not both.")
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		readErr(w, err)
		return
	}
	if uint64(len(body)) > k.Settings.ValueMaxBytes {
		dataapi.Problem(w, http.StatusRequestEntityTooLarge, "value_too_large", "Value too large",
			fmt.Sprintf("The value is %d bytes, over this store's limit of %d (its valueMaxBytes, or kv.value.max_bytes). Put large values in a bucket and keep their key here, or raise the limit in the store's settings.", len(body), k.Settings.ValueMaxBytes))
		return
	}
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/octet-stream"
	}
	p := &kvv1.PutRequest{Store: k.StoreName(), Ns: ns, Key: key, Value: body, ContentType: ct, IfVersion: ifv, IfAbsent: inm == "*", KeepTtl: keep}
	if !keep {
		p.ExpiresAtMs = s.expiresAt(k, ttl, given)
	}
	var out *connect.Response[kvv1.PutResponse]
	for attempt := 0; ; attempt++ {
		if ifAny { // If-Match: * means "only if it exists": compare with the version it has now
			cur, err := Call(r.Context(), s, k, func() (*connect.Response[kvv1.GetResponse], error) {
				return k.Backend.Get(r.Context(), connect.NewRequest(&kvv1.GetRequest{Store: k.StoreName(), Ns: ns, Key: key}))
			})
			if isKeyMissing(err) {
				mismatch(w, key, 0, nil)
				return
			}
			if err != nil {
				s.writeErr(w, r, err)
				return
			}
			p.IfVersion = cur.Msg.Entry.Version
		}
		out, err = Call(r.Context(), s, k, func() (*connect.Response[kvv1.PutResponse], error) {
			return k.Backend.Put(r.Context(), connect.NewRequest(p))
		})
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		if out.Msg.Applied || !ifAny || out.Msg.Version == 0 || attempt >= 3 {
			break
		}
	}
	if !out.Msg.Applied {
		mismatch(w, key, out.Msg.Version, nil)
		return
	}
	w.Header().Set("ETag", versionTag(out.Msg.Version))
	writeJSON(w, http.StatusOK, map[string]any{"version": out.Msg.Version, "expiresAt": out.Msg.ExpiresAtMs})
}

// DELETE /keys/{key}.
func (s *Service) dataDelete(w http.ResponseWriter, r *http.Request, res dataapi.Resource) {
	k := s.kvFor(w, r, res)
	if k == nil {
		return
	}
	ns, key, ok := s.keyArgs(w, r, k, true)
	if !ok {
		return
	}
	ifv, ifAny, err := etag(r.Header.Get("If-Match"))
	if err != nil || ifAny {
		dataapi.Problem(w, http.StatusBadRequest, "invalid", "Bad If-Match", "Send the version to delete at, as the ETag of a GET gave it (like \"12\"), or no If-Match.")
		return
	}
	out, err := Call(r.Context(), s, k, func() (*connect.Response[kvv1.DeleteResponse], error) {
		return k.Backend.Delete(r.Context(), connect.NewRequest(&kvv1.DeleteRequest{Store: k.StoreName(), Ns: ns, Key: key, IfVersion: ifv}))
	})
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	if !out.Msg.Applied {
		mismatch(w, key, out.Msg.Version, nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": out.Msg.Deleted})
}

// WireEntry is a key on the wire: a JSON value as JSON, text as text, anything else as base64.
type WireEntry struct {
	Key         string          `json:"key"`
	Ns          string          `json:"ns,omitempty"`
	Found       *bool           `json:"found,omitempty"`
	Version     uint64          `json:"version"`
	ExpiresAt   int64           `json:"expiresAt"`
	Size        uint64          `json:"size"`
	ContentType string          `json:"contentType,omitempty"`
	Value       json.RawMessage `json:"value,omitempty"`
	Text        *string         `json:"text,omitempty"`
	Data        *string         `json:"data,omitempty"`
}

// Encode puts a value in the field that keeps it readable: value (JSON), text, or data (base64).
func Encode(ct string, v []byte) (value json.RawMessage, text, data *string) {
	mt, _, _ := mime.ParseMediaType(ct)
	switch {
	case (mt == "application/json" || strings.HasSuffix(mt, "+json")) && len(v) > 0 && json.Valid(v):
		return v, nil, nil
	case strings.HasPrefix(mt, "text/") && utf8.Valid(v):
		t := string(v)
		return nil, &t, nil
	}
	d := base64.StdEncoding.EncodeToString(v)
	return nil, nil, &d
}

func wire(e *kvv1.Entry, values bool) WireEntry {
	out := WireEntry{Key: e.Key, Ns: e.Ns, Version: e.Version, ExpiresAt: e.ExpiresAtMs, Size: e.Size, ContentType: e.ContentType}
	if values {
		out.Value, out.Text, out.Data = Encode(e.ContentType, e.Value)
	}
	return out
}

// Decode reads a value from its wire fields: exactly one of value, text and data.
func Decode(value json.RawMessage, text, data *string, ct string) ([]byte, string, error) {
	n := 0
	if len(value) > 0 {
		n++
	}
	if text != nil {
		n++
	}
	if data != nil {
		n++
	}
	switch {
	case n != 1:
		return nil, "", errors.New("give exactly one of value (a JSON value), text (a string) and data (base64 bytes)")
	case len(value) > 0:
		if ct == "" {
			ct = "application/json"
		}
		return value, ct, nil
	case text != nil:
		if ct == "" {
			ct = "text/plain; charset=utf-8"
		}
		return []byte(*text), ct, nil
	}
	b, err := base64.StdEncoding.DecodeString(*data)
	if err != nil {
		return nil, "", fmt.Errorf("data is not standard base64 (%v)", err)
	}
	if ct == "" {
		ct = "application/octet-stream"
	}
	return b, ct, nil
}

// cursor wraps a store's cursor so any key travels safely in a query string.
func encCursor(c string) string {
	if c == "" {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString([]byte(c))
}

func decCursor(c string) (string, error) {
	if c == "" {
		return "", nil
	}
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return "", errors.New("the cursor is damaged: pass it as the previous page gave it, or start again without one")
	}
	return string(b), nil
}

// GET /keys: a page of keys by prefix.
func (s *Service) dataList(w http.ResponseWriter, r *http.Request, res dataapi.Resource) {
	k := s.kvFor(w, r, res)
	if k == nil {
		return
	}
	ns, _, ok := s.keyArgs(w, r, k, false)
	if !ok {
		return
	}
	q := r.URL.Query()
	limit, maxL := 100, SetListMax.Get(s.cfg, k.Chain())
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxL {
			dataapi.Problem(w, http.StatusBadRequest, "invalid", "Bad limit", fmt.Sprintf("limit is 1 to %d (kv.list.max); %q is not.", maxL, v))
			return
		}
		limit = n
	}
	cur, err := decCursor(q.Get("cursor"))
	if err != nil {
		dataapi.Problem(w, http.StatusBadRequest, "invalid", "Bad cursor", err.Error())
		return
	}
	values := q.Get("values") == "1" || q.Get("values") == "true"
	out, err := Call(r.Context(), s, k, func() (*connect.Response[kvv1.ListResponse], error) {
		return k.Backend.List(r.Context(), connect.NewRequest(&kvv1.ListRequest{Store: k.StoreName(), Ns: ns, Prefix: q.Get("prefix"), Cursor: cur, Limit: uint32(limit), Values: values})) //nolint:gosec // bounded
	})
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	keys := make([]WireEntry, len(out.Msg.Entries))
	for i, e := range out.Msg.Entries {
		keys[i] = wire(e, values)
		keys[i].Ns = ""
	}
	body := map[string]any{"keys": keys}
	if out.Msg.Cursor != "" {
		body["cursor"] = encCursor(out.Msg.Cursor)
	}
	if out.Msg.Version > 0 {
		body["version"] = out.Msg.Version
	}
	writeJSON(w, http.StatusOK, body)
}

// POST /bulk/get: several keys of one namespace at once.
func (s *Service) dataBulkGet(w http.ResponseWriter, r *http.Request, res dataapi.Resource) {
	k := s.kvFor(w, r, res)
	if k == nil {
		return
	}
	ns, _, ok := s.keyArgs(w, r, k, false)
	if !ok {
		return
	}
	var in struct {
		Keys []string `json:"keys"`
	}
	if !decode(w, r, &in) {
		return
	}
	if limit := SetBulkMax.Get(s.cfg, k.Chain()); len(in.Keys) == 0 || len(in.Keys) > limit {
		dataapi.Problem(w, http.StatusBadRequest, "invalid", "Wrong number of keys", fmt.Sprintf("A bulk read names 1 to %d keys (kv.bulk.max); this one names %d. Split it, or raise the setting.", limit, len(in.Keys)))
		return
	}
	for i, key := range in.Keys {
		if why := builtin.StoreKey(key, int(k.Settings.KeyMaxBytes)); why != "" {
			dataapi.Problem(w, http.StatusBadRequest, "invalid_key", "Invalid key", fmt.Sprintf("Key %d: %s.", i, why))
			return
		}
	}
	out, err := Call(r.Context(), s, k, func() (*connect.Response[kvv1.BatchGetResponse], error) {
		return k.Backend.BatchGet(r.Context(), connect.NewRequest(&kvv1.BatchGetRequest{Store: k.StoreName(), Ns: ns, Keys: in.Keys}))
	})
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	entries := make([]WireEntry, len(out.Msg.Entries))
	for i, e := range out.Msg.Entries {
		found := e.Version > 0
		entries[i] = WireEntry{Key: in.Keys[i], Found: &found}
		if found {
			entries[i] = wire(e, true)
			entries[i].Ns, entries[i].Found = "", &found
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

// BulkOp is one operation of POST /bulk.
type BulkOp struct {
	Op          string          `json:"op"`
	Key         string          `json:"key"`
	Value       json.RawMessage `json:"value,omitempty"`
	Text        *string         `json:"text,omitempty"`
	Data        *string         `json:"data,omitempty"`
	ContentType string          `json:"contentType,omitempty"`
	TTL         *int64          `json:"ttl,omitempty"`
	IfVersion   uint64          `json:"ifVersion,omitempty"`
	IfAbsent    bool            `json:"ifAbsent,omitempty"`
}

// ops turns bulk operations into store ops, checking each; the error names the index.
func (s *Service) ops(k *KV, ns string, in []BulkOp) ([]*kvv1.Op, int, error) {
	out := make([]*kvv1.Op, len(in))
	for i, o := range in {
		if why := builtin.StoreKey(o.Key, int(k.Settings.KeyMaxBytes)); why != "" {
			return nil, http.StatusBadRequest, fmt.Errorf("op %d: %s", i, why)
		}
		switch o.Op {
		case "put":
			v, ct, err := Decode(o.Value, o.Text, o.Data, o.ContentType)
			if err != nil {
				return nil, http.StatusBadRequest, fmt.Errorf("op %d: %w", i, err)
			}
			if uint64(len(v)) > k.Settings.ValueMaxBytes {
				return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("op %d: the value is %d bytes, over this store's limit of %d (valueMaxBytes, or kv.value.max_bytes); nothing in this bulk was written", i, len(v), k.Settings.ValueMaxBytes)
			}
			if o.IfAbsent && o.IfVersion > 0 {
				return nil, http.StatusBadRequest, fmt.Errorf("op %d: set ifVersion or ifAbsent, not both", i)
			}
			var ttl int64
			if o.TTL != nil {
				t, _, err := ttlArg(strconv.FormatInt(*o.TTL, 10))
				if err != nil {
					return nil, http.StatusBadRequest, fmt.Errorf("op %d: %w", i, err)
				}
				ttl = t
			}
			out[i] = &kvv1.Op{Op: &kvv1.Op_Put{Put: &kvv1.PutRequest{Ns: ns, Key: o.Key, Value: v, ContentType: ct, IfVersion: o.IfVersion, IfAbsent: o.IfAbsent,
				ExpiresAtMs: s.expiresAt(k, ttl, o.TTL != nil)}}}
		case "delete":
			out[i] = &kvv1.Op{Op: &kvv1.Op_Delete{Delete: &kvv1.DeleteRequest{Ns: ns, Key: o.Key, IfVersion: o.IfVersion}}}
		default:
			return nil, http.StatusBadRequest, fmt.Errorf("op %d: op is %q; use put or delete", i, o.Op)
		}
	}
	return out, 0, nil
}

// POST /bulk: puts and deletes, all applied or none.
func (s *Service) dataBulk(w http.ResponseWriter, r *http.Request, res dataapi.Resource) {
	k := s.kvFor(w, r, res)
	if k == nil {
		return
	}
	ns, _, ok := s.keyArgs(w, r, k, false)
	if !ok {
		return
	}
	var in struct {
		Ops []BulkOp `json:"ops"`
	}
	if !decode(w, r, &in) {
		return
	}
	if limit := SetBulkMax.Get(s.cfg, k.Chain()); len(in.Ops) == 0 || len(in.Ops) > limit {
		dataapi.Problem(w, http.StatusBadRequest, "invalid", "Wrong number of operations", fmt.Sprintf("A bulk holds 1 to %d operations (kv.bulk.max); this one has %d. Split it, or raise the setting.", limit, len(in.Ops)))
		return
	}
	ops, status, err := s.ops(k, ns, in.Ops)
	if err != nil {
		code := "invalid"
		if status == http.StatusRequestEntityTooLarge {
			code = "value_too_large"
		}
		dataapi.Problem(w, status, code, "Invalid operation", err.Error()+".")
		return
	}
	out, err := Call(r.Context(), s, k, func() (*connect.Response[kvv1.BulkResponse], error) {
		return k.Backend.Bulk(r.Context(), connect.NewRequest(&kvv1.BulkRequest{Store: k.StoreName(), Ops: ops}))
	})
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	if !out.Msg.Applied {
		i := int(out.Msg.FailedIndex)
		key := ""
		if i >= 0 && i < len(in.Ops) {
			key = in.Ops[i].Key
		}
		mismatch(w, key, out.Msg.CurrentVersion, map[string]any{"index": i})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"versions": out.Msg.Versions})
}

// POST /incr/{key}: add delta to a whole number.
func (s *Service) dataIncr(w http.ResponseWriter, r *http.Request, res dataapi.Resource) {
	k := s.kvFor(w, r, res)
	if k == nil {
		return
	}
	ns, key, ok := s.keyArgs(w, r, k, true)
	if !ok {
		return
	}
	var in struct {
		Delta *int64 `json:"delta"`
		TTL   *int64 `json:"ttl"`
	}
	if r.ContentLength != 0 && !decode(w, r, &in) {
		return
	}
	delta := int64(1)
	if in.Delta != nil {
		delta = *in.Delta
	}
	var exp int64
	if in.TTL != nil {
		t, _, err := ttlArg(strconv.FormatInt(*in.TTL, 10))
		if err != nil {
			dataapi.Problem(w, http.StatusBadRequest, "invalid_ttl", "Invalid expiry", err.Error())
			return
		}
		exp = s.expiresAt(k, t, true)
	} else {
		exp = s.expiresAt(k, 0, false)
	}
	out, err := Call(r.Context(), s, k, func() (*connect.Response[kvv1.IncrResponse], error) {
		return k.Backend.Incr(r.Context(), connect.NewRequest(&kvv1.IncrRequest{Store: k.StoreName(), Ns: ns, Key: key, Delta: delta, ExpiresAtMs: exp}))
	})
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	w.Header().Set("ETag", versionTag(out.Msg.Version))
	writeJSON(w, http.StatusOK, map[string]any{"value": out.Msg.Value, "version": out.Msg.Version})
}

// POST /expire/{key}: set (ttl seconds) or clear (ttl 0) a key's expiry.
func (s *Service) dataExpire(w http.ResponseWriter, r *http.Request, res dataapi.Resource) {
	k := s.kvFor(w, r, res)
	if k == nil {
		return
	}
	ns, key, ok := s.keyArgs(w, r, k, true)
	if !ok {
		return
	}
	var in struct {
		TTL *int64 `json:"ttl"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.TTL == nil {
		dataapi.Problem(w, http.StatusBadRequest, "invalid_ttl", "No ttl", `Send {"ttl": seconds}, or {"ttl": 0} so the key never expires.`)
		return
	}
	var exp int64
	if *in.TTL != 0 {
		t, _, err := ttlArg(strconv.FormatInt(*in.TTL, 10))
		if err != nil {
			dataapi.Problem(w, http.StatusBadRequest, "invalid_ttl", "Invalid expiry", err.Error())
			return
		}
		exp = s.now().UnixMilli() + t
	}
	out, err := Call(r.Context(), s, k, func() (*connect.Response[kvv1.ExpireResponse], error) {
		return k.Backend.Expire(r.Context(), connect.NewRequest(&kvv1.ExpireRequest{Store: k.StoreName(), Ns: ns, Key: key, ExpiresAtMs: exp}))
	})
	if err != nil {
		if isKeyMissing(err) {
			dataapi.Problem(w, http.StatusNotFound, "not_found", "No such key", fmt.Sprintf("%q is not in this store%s, or it expired already.", key, nsNote(ns)))
			return
		}
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"version": out.Msg.Version, "expiresAt": out.Msg.ExpiresAtMs})
}

// GET /: key count, size and version.
func (s *Service) dataStats(w http.ResponseWriter, r *http.Request, res dataapi.Resource) {
	k := s.kvFor(w, r, res)
	if k == nil {
		return
	}
	out, err := Call(r.Context(), s, k, func() (*connect.Response[kvv1.StatsResponse], error) {
		return k.Backend.Stats(r.Context(), connect.NewRequest(&kvv1.StatsRequest{Store: k.StoreName()}))
	})
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	body := map[string]any{"sizeBytes": out.Msg.SizeBytes, "version": out.Msg.Version}
	if out.Msg.KeysKnown {
		body["keys"] = out.Msg.Keys
	}
	writeJSON(w, http.StatusOK, body)
}

var eventNames = map[kvv1.EventType]string{kvv1.EventType_EVENT_TYPE_PUT: "put", kvv1.EventType_EVENT_TYPE_DELETE: "delete",
	kvv1.EventType_EVENT_TYPE_EXPIRE: "expire", kvv1.EventType_EVENT_TYPE_CLEAR: "clear", kvv1.EventType_EVENT_TYPE_RESYNC: "resync"}

// GET /watch: changes as server-sent events. id is the version, so an
// EventSource (or sdk/kv) resumes with Last-Event-ID; a quiet stream gets
// "id: <version>" plus a comment every kv.watch.heartbeat, which moves the
// resume point without an event.
func (s *Service) dataWatch(w http.ResponseWriter, r *http.Request, res dataapi.Resource) {
	k := s.kvFor(w, r, res)
	if k == nil {
		return
	}
	ns, _, ok := s.keyArgs(w, r, k, false)
	if !ok {
		return
	}
	q := r.URL.Query()
	since := q.Get("since")
	if since == "" {
		since = r.Header.Get("Last-Event-ID")
	}
	var from uint64
	given := since != ""
	if given {
		n, err := strconv.ParseUint(since, 10, 64)
		if err != nil {
			dataapi.Problem(w, http.StatusBadRequest, "invalid", "Bad since", fmt.Sprintf("since %q: give the version of the last event you saw (its id), or leave it out to watch from now.", since))
			return
		}
		from = n
	}
	caps, err := k.Backend.GetCapabilities(r.Context(), connect.NewRequest(&kvv1.GetCapabilitiesRequest{}))
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	if !caps.Msg.Capabilities.GetWatch() {
		dataapi.Problem(w, http.StatusNotImplemented, "no_watch", "This store cannot watch",
			fmt.Sprintf("%s keeps its keys in %s, which has no change feed. Poll GET /keys (its version moves on every write), or bind the resource to the built-in store.", k.Name, caps.Msg.Capabilities.GetStore()))
		return
	}
	release, ok := s.watcher(k)
	if !ok {
		w.Header().Set("Retry-After", "5")
		dataapi.Problem(w, http.StatusTooManyRequests, "too_many_watchers", "Too many watchers",
			fmt.Sprintf("%s already has %d open watch streams (kv.watch.max). Share one watch per process, or raise the setting.", k.Name, SetWatchMax.Get(s.cfg, k.Chain())))
		return
	}
	defer release()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	beat := SetWatchHeartbeat.Get(s.cfg, config.Instance)
	evs := make(chan *kvv1.WatchResponse, 64)
	done := make(chan error, 1)
	go func() {
		done <- k.Backend.Watch(ctx, &kvv1.WatchRequest{Store: k.StoreName(), Ns: ns, Prefix: q.Get("prefix"), Since: from, FromSince: given, HeartbeatMs: uint32(beat.Milliseconds())}, //nolint:gosec // bounded
			func(ev *kvv1.WatchResponse) error {
				select {
				case evs <- ev:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
	}()
	// The store refuses a since it no longer covers at once: wait a moment for
	// that answer so it can still be a 410 instead of an event.
	var first *kvv1.WatchResponse
	select {
	case err := <-done:
		if err != nil {
			s.writeErr(w, r, err)
		}
		return
	case first = <-evs:
	case <-time.After(250 * time.Millisecond):
	}
	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	timeout := SetWatchWriteTimeout.Get(s.cfg, config.Instance)
	write := func(b string) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(timeout)) // not every ResponseWriter supports it
		if _, err := io.WriteString(w, b); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	if !write(": watching\n\n") {
		return
	}
	defer func() {
		if no := dataapi.Refused(r.Context()); no != nil { // the function lost its connection, or its token ended
			data, _ := json.Marshal(map[string]any{"status": no.Status, "code": no.Code, "title": no.Title, "detail": no.Detail})
			write(fmt.Sprintf("event: error\ndata: %s\n\n", data))
		}
	}()
	emit := func(ev *kvv1.WatchResponse) bool {
		if ev.Type == kvv1.EventType_EVENT_TYPE_PING {
			return write(fmt.Sprintf("id: %d\n: ping\n\n", ev.Version))
		}
		data, _ := json.Marshal(map[string]any{"key": ev.Key, "ns": ev.Ns, "version": ev.Version, "expiresAt": ev.ExpiresAtMs})
		return write(fmt.Sprintf("id: %d\nevent: %s\ndata: %s\n\n", ev.Version, eventNames[ev.Type], data))
	}
	if first != nil && !emit(first) {
		return
	}
	for {
		select {
		case ev := <-evs:
			if !emit(ev) {
				return
			}
			if ev.Type == kvv1.EventType_EVENT_TYPE_RESYNC {
				return
			}
		case err := <-done:
			for { // drain what the store sent before it stopped
				select {
				case ev := <-evs:
					if !emit(ev) {
						return
					}
					continue
				default:
				}
				break
			}
			if err != nil && ctx.Err() == nil {
				status, code, title := Status(err)
				data, _ := json.Marshal(map[string]any{"status": status, "code": code, "title": title, "detail": Message(err)})
				write(fmt.Sprintf("event: error\ndata: %s\n\n", data))
			}
			return
		case <-ctx.Done():
			return
		}
	}
}
