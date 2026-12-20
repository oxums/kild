package kvs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dataapi"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/projdb"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	"github.com/lu2000luk/kild/plugins/kv/builtin"
)

type rig struct {
	t    *testing.T
	ctx  context.Context
	st   store.Store
	cfg  *config.Resolver
	svc  *Service
	pid  string
	root dataapi.Key
	srv  *httptest.Server

	mu    sync.Mutex
	clock time.Time
}

func newRig(t *testing.T) *rig {
	t.Helper()
	ctx := store.WithActor(context.Background(), "usr_t")
	cfg := config.NewResolver(config.NewMemStore(), nil)
	dir := t.TempDir()
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "k.db"), Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ws := &domain.Workspace{Name: "Team"}
	if err := st.CreateWorkspace(ctx, ws, ""); err != nil {
		t.Fatal(err)
	}
	p := &domain.Project{WorkspaceID: ws.ID, Name: "shop"}
	if err := st.CreateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	db := projdb.New(projdb.Options{Dir: filepath.Join(dir, "appdata"), Config: cfg})
	t.Cleanup(func() { _ = db.Close() })
	r := &rig{t: t, ctx: ctx, st: st, cfg: cfg, pid: p.ID, clock: time.Now(), root: dataapi.Key{ID: "r1", Secret: []byte("0123456789abcdef0123456789abcdef")}}
	envOf := func(ctx context.Context, id string) (string, error) {
		envs, err := st.ListEnvironments(ctx, p.ID)
		if err != nil {
			return "", err
		}
		for _, e := range envs {
			if rev, err := st.GetRevision(ctx, e.ID, 0); err == nil && rev.Document.Resources[id] != nil {
				return e.ID, nil
			}
		}
		return "", store.ErrNotFound
	}
	head := func(ctx context.Context, env string) (*domain.Document, error) {
		rev, err := st.GetRevision(ctx, env, 0)
		if err != nil {
			return nil, err
		}
		return rev.Document, nil
	}
	r.svc = New(Options{Store: st, Config: cfg, Log: slog.New(slog.DiscardHandler), DB: db, Now: r.now, Head: head, EnvOf: envOf,
		Envs: func(ctx context.Context) []string {
			envs, _ := st.ListEnvironments(ctx, p.ID)
			out := make([]string, len(envs))
			for i, e := range envs {
				out[i] = e.ID
			}
			return out
		}})
	d := dataapi.New(dataapi.Options{Config: cfg, Log: slog.New(slog.DiscardHandler),
		Lookup: func(ctx context.Context, id string) (dataapi.Resource, error) {
			env, err := envOf(ctx, id)
			if err != nil {
				return dataapi.Resource{}, dataapi.ErrUnknown
			}
			doc, err := head(ctx, env)
			if err != nil {
				return dataapi.Resource{}, err
			}
			res := doc.Resources[id]
			return dataapi.Resource{ID: id, Env: env, Project: p.ID, Kind: res.Kind, Name: res.Name, Generation: ConfigOf(res).TokenGeneration, Spec: res.Spec}, nil
		},
		Keys: func(_ context.Context, env string) ([]dataapi.Key, error) {
			return []dataapi.Key{dataapi.EnvKey(r.root, env)}, nil
		},
	})
	r.svc.Register(d)
	r.srv = httptest.NewServer(d)
	t.Cleanup(r.srv.Close)
	return r
}

func (r *rig) now() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.clock
}

func (r *rig) advance(d time.Duration) {
	r.mu.Lock()
	r.clock = r.clock.Add(d)
	r.mu.Unlock()
}

func (r *rig) set(key string, v any) {
	r.t.Helper()
	if err := r.cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, "test"); err != nil {
		r.t.Fatal(err)
	}
}

func kvRes(name string, cfg map[string]any) *domain.Resource {
	sp, _ := json.Marshal(map[string]any{"config": cfg})
	return &domain.Resource{Kind: domain.KindKV, Name: name, Spec: sp}
}

func (r *rig) env(name string, res map[string]*domain.Resource) *domain.Environment {
	r.t.Helper()
	doc := domain.NewDocument()
	for id, x := range res {
		doc.Resources[id] = x
	}
	e := &domain.Environment{ProjectID: r.pid, Name: name}
	if err := r.st.CreateEnvironment(r.ctx, e, doc); err != nil {
		r.t.Fatal(err)
	}
	if err := r.svc.Reconcile(r.ctx, e.ID); err != nil {
		r.t.Fatal(err)
	}
	return e
}

// token mints a token for id in env with verbs (default read and write).
func (r *rig) token(env, id string, verbs ...string) string {
	if len(verbs) == 0 {
		verbs = []string{dataapi.VerbRead, dataapi.VerbWrite}
	}
	return dataapi.Mint(dataapi.EnvKey(r.root, env), id, 0, verbs)
}

// noRedirect shows a redirect instead of following it (a followed PUT loses its body).
var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

type resp struct {
	code int
	hdr  http.Header
	body []byte
}

func (x resp) json(t *testing.T) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(x.body, &out); err != nil {
		t.Fatalf("not JSON (%d): %s", x.code, x.body)
	}
	return out
}

func (r *rig) do(tok, method, path string, body string, hdr ...string) resp {
	r.t.Helper()
	req, err := http.NewRequestWithContext(r.ctx, method, r.srv.URL+path, strings.NewReader(body))
	if err != nil {
		r.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	res, err := noRedirect.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return resp{res.StatusCode, res.Header, b}
}

// TestDataRoutes calls every key-value route of the data API through the
// token check: put, get with ETag, conditional writes, list, bulk, incr,
// expire, delete, stats and the read-only token.
func TestDataRoutes(t *testing.T) {
	r := newRig(t)
	e := r.env("production", map[string]*domain.Resource{"res_k1": kvRes("sessions", nil)})
	tok := r.token(e.ID, "res_k1")
	base := "/v1/data/kv/res_k1"

	put := r.do(tok, "PUT", base+"/keys/user/42", `{"name":"ada"}`, "Content-Type", "application/json")
	if put.code != 200 || put.hdr.Get("ETag") == "" {
		t.Fatalf("put: %d %s", put.code, put.body)
	}
	got := r.do(tok, "GET", base+"/keys/user/42", "")
	if got.code != 200 || string(got.body) != `{"name":"ada"}` || got.hdr.Get("Content-Type") != "application/json" || got.hdr.Get("ETag") != put.hdr.Get("ETag") {
		t.Fatalf("get: %d %s %v", got.code, got.body, got.hdr)
	}
	// A key with characters that need escaping round-trips.
	if x := r.do(tok, "PUT", base+"/keys/a%20b%3Fc%23d%25", "v"); x.code != 200 {
		t.Fatalf("escaped key: %d %s", x.code, x.body)
	}
	if x := r.do(tok, "GET", base+"/keys/a%20b%3Fc%23d%25", ""); x.code != 200 || string(x.body) != "v" {
		t.Errorf("escaped key read: %d %s", x.code, x.body)
	}
	// Conditional writes: a stale If-Match is 412 with the current version.
	if x := r.do(tok, "PUT", base+"/keys/user/42", "x", "If-Match", `"2"`); x.code != http.StatusPreconditionFailed || x.json(t)["currentVersion"] != float64(1) {
		t.Errorf("stale If-Match: %d %s", x.code, x.body)
	}
	if x := r.do(tok, "PUT", base+"/keys/user/42", "x", "If-Match", put.hdr.Get("ETag")); x.code != 200 {
		t.Errorf("current If-Match: %d %s", x.code, x.body)
	}
	if x := r.do(tok, "PUT", base+"/keys/user/42", "y", "If-None-Match", "*"); x.code != http.StatusPreconditionFailed {
		t.Errorf("If-None-Match on an existing key: %d %s", x.code, x.body)
	}
	if x := r.do(tok, "PUT", base+"/keys/user/43", "y", "If-Match", "*"); x.code != http.StatusPreconditionFailed {
		t.Errorf("If-Match: * on a missing key: %d %s", x.code, x.body)
	}
	if x := r.do(tok, "PUT", base+"/keys/new", "y", "If-None-Match", "*"); x.code != 200 {
		t.Errorf("If-None-Match on a new key: %d %s", x.code, x.body)
	}
	// List by prefix, with a cursor.
	for _, k := range []string{"user/1", "user/2", "user/3"} {
		r.do(tok, "PUT", base+"/keys/"+k, "1", "Content-Type", "text/plain")
	}
	l := r.do(tok, "GET", base+"/keys?prefix=user/&limit=2&values=1", "").json(t)
	if keys := l["keys"].([]any); len(keys) != 2 || l["cursor"] == nil || keys[0].(map[string]any)["text"] != "1" {
		t.Fatalf("list page 1: %v", l)
	}
	l2 := r.do(tok, "GET", base+"/keys?prefix=user/&limit=2&cursor="+l["cursor"].(string), "").json(t)
	if keys := l2["keys"].([]any); len(keys) != 2 || l2["cursor"] != nil {
		t.Errorf("list page 2: %v", l2)
	}
	// Bulk: all or nothing.
	bad := r.do(tok, "POST", base+"/bulk", `{"ops":[{"op":"put","key":"b1","text":"x"},{"op":"delete","key":"user/1","ifVersion":1}]}`)
	if bad.code != http.StatusPreconditionFailed || bad.json(t)["index"] != float64(1) {
		t.Errorf("failed bulk: %d %s", bad.code, bad.body)
	}
	if x := r.do(tok, "GET", base+"/keys/b1", ""); x.code != 404 {
		t.Errorf("a failed bulk wrote nothing: %d", x.code)
	}
	if x := r.do(tok, "POST", base+"/bulk", `{"ops":[{"op":"put","key":"b1","value":{"a":1}},{"op":"delete","key":"user/1"}]}`); x.code != 200 {
		t.Errorf("bulk: %d %s", x.code, x.body)
	}
	bg := r.do(tok, "POST", base+"/bulk/get", `{"keys":["b1","user/1"]}`).json(t)
	entries := bg["entries"].([]any)
	if entries[0].(map[string]any)["value"] == nil || entries[1].(map[string]any)["found"] != false {
		t.Errorf("bulk get: %v", bg)
	}
	// Incr, explicit delta 0 included.
	if x := r.do(tok, "POST", base+"/incr/hits", `{"delta":5}`).json(t); x["value"] != float64(5) {
		t.Errorf("incr: %v", x)
	}
	if x := r.do(tok, "POST", base+"/incr/hits", `{"delta":0}`).json(t); x["value"] != float64(5) {
		t.Errorf("incr by 0: %v", x)
	}
	if x := r.do(tok, "POST", base+"/incr/hits", ``).json(t); x["value"] != float64(6) {
		t.Errorf("incr without a body: %v", x)
	}
	if x := r.do(tok, "POST", base+"/incr/b1", `{}`); x.code != http.StatusConflict || x.json(t)["code"] != "not_a_number" {
		t.Errorf("incr of JSON object: %d %s", x.code, x.body)
	}
	// Expire and delete.
	if x := r.do(tok, "POST", base+"/expire/new", `{"ttl":60}`).json(t); x["expiresAt"].(float64) <= 0 {
		t.Errorf("expire: %v", x)
	}
	if x := r.do(tok, "POST", base+"/expire/nope", `{"ttl":60}`); x.code != 404 {
		t.Errorf("expire of a missing key: %d", x.code)
	}
	if x := r.do(tok, "DELETE", base+"/keys/new", "").json(t); x["deleted"] != true {
		t.Errorf("delete: %v", x)
	}
	if x := r.do(tok, "DELETE", base+"/keys/new", "").json(t); x["deleted"] != false {
		t.Errorf("deleting twice is fine: %v", x)
	}
	if x := r.do(tok, "GET", base+"/keys/new", ""); x.code != 404 || x.json(t)["code"] != "not_found" {
		t.Errorf("deleted key: %d %s", x.code, x.body)
	}
	if x := r.do(tok, "GET", base, "").json(t); x["keys"] == nil || x["version"].(float64) < 10 {
		t.Errorf("stats: %v", x)
	}
	// Bad keys are refused with the rule.
	if x := r.do(tok, "PUT", base+"/keys/a//b", "x"); x.code != 400 || x.json(t)["code"] != "invalid_path" {
		t.Errorf("a key with //: %d %s", x.code, x.body)
	}
	if x := r.do(tok, "PUT", base+"/keys/"+strings.Repeat("k", 600), "x"); x.code != 400 || !strings.Contains(x.json(t)["detail"].(string), "512") {
		t.Errorf("a long key: %d %s", x.code, x.body)
	}
	// Namespaces are separate.
	r.do(tok, "PUT", base+"/keys/k?ns=tenant-a", "a")
	if x := r.do(tok, "GET", base+"/keys/k", ""); x.code != 404 {
		t.Errorf("a namespace's key outside it: %d", x.code)
	}
	if x := r.do(tok, "GET", base+"/keys/k?ns=tenant-a", ""); x.code != 200 || string(x.body) != "a" {
		t.Errorf("namespace read: %d %s", x.code, x.body)
	}
	// The read token reads, never writes.
	ro := r.token(e.ID, "res_k1", dataapi.VerbRead)
	if x := r.do(ro, "GET", base+"/keys/b1", ""); x.code != 200 {
		t.Errorf("read token reads: %d", x.code)
	}
	if x := r.do(ro, "PUT", base+"/keys/b1", "x"); x.code != http.StatusForbidden {
		t.Errorf("read token writes: %d", x.code)
	}
}

// TestBadTTL (edge 9): a ttl of 0, a negative or a non-number is refused
// with what to send; no ttl uses the resource's defaultTtl.
func TestBadTTL(t *testing.T) {
	r := newRig(t)
	e := r.env("production", map[string]*domain.Resource{"res_k1": kvRes("cache", map[string]any{"defaultTtl": 60_000})})
	tok := r.token(e.ID, "res_k1")
	for _, ttl := range []string{"0", "-5", "soon", "1.5"} {
		if x := r.do(tok, "PUT", "/v1/data/kv/res_k1/keys/a?ttl="+ttl, "x"); x.code != 400 || x.json(t)["code"] != "invalid_ttl" {
			t.Errorf("ttl %q: %d %s", ttl, x.code, x.body)
		}
	}
	if x := r.do(tok, "POST", "/v1/data/kv/res_k1/bulk", `{"ops":[{"op":"put","key":"a","text":"x","ttl":-1}]}`); x.code != 400 {
		t.Errorf("negative ttl in a bulk: %d %s", x.code, x.body)
	}
	x := r.do(tok, "PUT", "/v1/data/kv/res_k1/keys/a", "x").json(t)
	want := float64(r.now().Add(time.Minute).UnixMilli())
	if x["expiresAt"] != want {
		t.Errorf("defaultTtl: %v, want expiresAt %v", x, want)
	}
	if x := r.do(tok, "PUT", "/v1/data/kv/res_k1/keys/a?ttl=5", "x").json(t); x["expiresAt"] != float64(r.now().Add(5*time.Second).UnixMilli()) {
		t.Errorf("explicit ttl: %v", x)
	}
	if x := r.do(tok, "PUT", "/v1/data/kv/res_k1/keys/a", "x", "Kild-Keep-Ttl", "1").json(t); x["expiresAt"] != float64(r.now().Add(5*time.Second).UnixMilli()) {
		t.Errorf("keep ttl: %v", x)
	}
	r.advance(6 * time.Second)
	if x := r.do(tok, "GET", "/v1/data/kv/res_k1/keys/a", ""); x.code != 404 {
		t.Errorf("an expired key reads as missing: %d", x.code)
	}
}

// TestValueTooLarge: the store's valueMaxBytes is checked before the store (413, naming the fix).
func TestValueTooLarge(t *testing.T) {
	r := newRig(t)
	e := r.env("production", map[string]*domain.Resource{"res_k1": kvRes("cache", map[string]any{"valueMaxBytes": 10})})
	tok := r.token(e.ID, "res_k1")
	if x := r.do(tok, "PUT", "/v1/data/kv/res_k1/keys/a", strings.Repeat("x", 11)); x.code != 413 || !strings.Contains(x.json(t)["detail"].(string), "valueMaxBytes") {
		t.Errorf("too large: %d %s", x.code, x.body)
	}
	if x := r.do(tok, "PUT", "/v1/data/kv/res_k1/keys/a", strings.Repeat("x", 10)); x.code != 200 {
		t.Errorf("at the limit: %d %s", x.code, x.body)
	}
}

// TestKVFullAPI (edge 12, the API side): a full file answers 507 kv_full naming the setting.
func TestKVFullAPI(t *testing.T) {
	r := newRig(t)
	r.set(builtin.SetFileMax.Key, 1<<20)
	e := r.env("production", map[string]*domain.Resource{"res_k1": kvRes("cache", nil)})
	tok := r.token(e.ID, "res_k1")
	big := strings.Repeat("x", 200<<10)
	var last resp
	for i := range 20 {
		last = r.do(tok, "PUT", "/v1/data/kv/res_k1/keys/k"+string(rune('a'+i)), big)
		if last.code != 200 {
			break
		}
	}
	if last.code != http.StatusInsufficientStorage || last.json(t)["code"] != "kv_full" || !strings.Contains(string(last.body), "kv.file.max_bytes") {
		t.Fatalf("a full store: %d %s", last.code, last.body)
	}
}

// TestImportIdempotent (edge 10): an import puts every line unconditionally,
// so running it twice gives the same keys; bad lines are skipped and named;
// an export reads back what was imported.
func TestImportIdempotent(t *testing.T) {
	r := newRig(t)
	e := r.env("production", map[string]*domain.Resource{"res_k1": kvRes("cache", nil)})
	r.set(SetBulkMax.Key, 2) // several batches
	k, err := r.svc.Get(r.ctx, "res_k1")
	if err != nil {
		t.Fatal(err)
	}
	past := r.now().Add(-time.Hour).UnixMilli()
	src := strings.Join([]string{
		`{"key":"a","value":{"n":1}}`,
		`{"key":"b","text":"hello"}`,
		`{"key":"c","data":"AAEC/w==","contentType":"application/octet-stream"}`,
		`{"ns":"t1","key":"d","text":"in t1"}`,
		`not json`,
		`{"key":"/bad","text":"x"}`,
		`{"key":"old","text":"x","expiresAt":` + jsonInt(past) + `}`,
		``,
		`{"key":"e","text":"x","data":"eA=="}`,
	}, "\n")
	for run := range 2 {
		n, skipped, err := r.svc.Import(r.ctx, k, "", strings.NewReader(src))
		if err != nil || n != 4 || len(skipped) != 4 {
			t.Fatalf("run %d: %d %v %v", run, n, skipped, err)
		}
		if skipped[0].Line != 5 || skipped[3].Line != 9 {
			t.Errorf("skipped lines: %+v", skipped)
		}
	}
	var buf bytes.Buffer
	if n, err := r.svc.Export(r.ctx, k, nil, &buf); err != nil || n != 4 {
		t.Fatalf("export: %d %v", n, err)
	}
	sc := bufio.NewScanner(&buf)
	var lines []Line
	for sc.Scan() {
		var l Line
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, l)
	}
	if len(lines) != 4 || *lines[0].Ns != "" || lines[0].Key != "a" || string(lines[0].Value) != `{"n":1}` || *lines[2].Data != "AAEC/w==" || *lines[3].Ns != "t1" {
		t.Errorf("export: %+v", lines)
	}
	ns := "t1"
	buf.Reset()
	if n, err := r.svc.Export(r.ctx, k, &ns, &buf); err != nil || n != 1 {
		t.Errorf("export of one namespace: %d %v", n, err)
	}
	// Round trip into a second store.
	e2 := r.env("staging", map[string]*domain.Resource{"res_k2": kvRes("cache", nil)})
	_ = e2
	k2, err := r.svc.Get(r.ctx, "res_k2")
	if err != nil {
		t.Fatal(err)
	}
	var all bytes.Buffer
	if _, err := r.svc.Export(r.ctx, k, nil, &all); err != nil {
		t.Fatal(err)
	}
	if n, skipped, err := r.svc.Import(r.ctx, k2, "", &all); err != nil || n != 4 || len(skipped) != 0 {
		t.Errorf("round trip: %d %v %v", n, skipped, err)
	}
	_ = e
}

func jsonInt(n int64) string { b, _ := json.Marshal(n); return string(b) }

// TestPreviewEmpty (edge 17, the core half): a preview environment's store
// (a new resource id) starts empty, never with the base's keys.
func TestPreviewEmpty(t *testing.T) {
	r := newRig(t)
	base := r.env("production", map[string]*domain.Resource{"res_k1": kvRes("sessions", nil)})
	r.do(r.token(base.ID, "res_k1"), "PUT", "/v1/data/kv/res_k1/keys/a", "secret")
	pr := r.env("pr-7", map[string]*domain.Resource{"res_k2": kvRes("sessions", nil)})
	tok := r.token(pr.ID, "res_k2")
	if x := r.do(tok, "GET", "/v1/data/kv/res_k2/keys/a", ""); x.code != 404 {
		t.Errorf("the preview's store has the base's key: %d", x.code)
	}
	if x := r.do(tok, "GET", "/v1/data/kv/res_k2", "").json(t); x["keys"] != float64(0) {
		t.Errorf("the preview's store: %v", x)
	}
	if x := r.do(tok, "GET", "/v1/data/kv/res_k1/keys/a", ""); x.code != http.StatusForbidden {
		t.Errorf("the preview's token on the base's store: %d", x.code)
	}
}

// TestWatchSSE (edge 15 over HTTP): the stream sends ids that resume with
// Last-Event-ID; a since older than the log is 410 before the stream starts.
func TestWatchSSE(t *testing.T) {
	r := newRig(t)
	r.set(builtin.SetWatchBuffer.Key, 16)
	e := r.env("production", map[string]*domain.Resource{"res_k1": kvRes("sessions", nil)})
	tok := r.token(e.ID, "res_k1")
	base := "/v1/data/kv/res_k1"
	r.do(tok, "PUT", base+"/keys/a", "1")
	r.do(tok, "PUT", base+"/keys/b", "2")

	read := func(hdr ...string) (int, []string) {
		ctx, cancel := context.WithTimeout(r.ctx, 5*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, "GET", r.srv.URL+base+"/watch", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode != 200 {
			return res.StatusCode, nil
		}
		var ids []string
		sc := bufio.NewScanner(res.Body)
		for sc.Scan() && len(ids) < 2 {
			if id, ok := strings.CutPrefix(sc.Text(), "id: "); ok {
				ids = append(ids, id)
			}
		}
		return 200, ids
	}
	code, ids := read("Last-Event-ID", "0")
	if code != 200 || len(ids) != 2 || ids[0] != "1" || ids[1] != "2" {
		t.Fatalf("watch from 0: %d %v", code, ids)
	}
	code, ids = read("Last-Event-ID", "1")
	if code != 200 || len(ids) < 1 || ids[0] != "2" {
		t.Fatalf("resume after 1: %d %v", code, ids)
	}
	for i := range 40 {
		r.do(tok, "PUT", base+"/keys/c", jsonInt(int64(i)))
	}
	if x := r.do(tok, "GET", base+"/watch?since=1", ""); x.code != http.StatusGone || x.json(t)["code"] != "too_old" {
		t.Errorf("since too old: %d %s", x.code, x.body)
	}
}
