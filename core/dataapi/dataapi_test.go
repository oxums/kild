package dataapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

type rig struct {
	srv     *Server
	root    Key
	res     map[string]Resource
	lookups atomic.Int64
	now     time.Time
	cfg     *config.Resolver
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{root: Key{ID: "r1", Secret: []byte("0123456789abcdef0123456789abcdef")}, now: time.Unix(1_700_000_000, 0),
		res: map[string]Resource{
			"res_a": {ID: "res_a", Env: "env_1", Project: "prj_1", Kind: domain.KindQueue, Name: "orders"},
			"res_b": {ID: "res_b", Env: "env_1", Project: "prj_1", Kind: domain.KindQueue, Name: "emails"},
			"res_c": {ID: "res_c", Env: "env_2", Project: "prj_1", Kind: domain.KindQueue, Name: "orders"},
			"res_s": {ID: "res_s", Env: "env_1", Project: "prj_1", Kind: domain.KindService, Name: "web"},
		}}
	r.cfg = config.NewResolver(config.NewMemStore(), nil)
	r.srv = New(Options{Config: r.cfg, Now: func() time.Time { return r.now },
		Lookup: func(_ context.Context, id string) (Resource, error) {
			r.lookups.Add(1)
			x, ok := r.res[id]
			if !ok {
				return Resource{}, ErrUnknown
			}
			return x, nil
		},
		Keys: func(_ context.Context, env string) ([]Key, error) { return []Key{EnvKey(r.root, env)}, nil },
	})
	r.srv.Handle("queues", http.MethodPost, "pull", VerbConsume, func(w http.ResponseWriter, req *http.Request, res Resource) {
		if _, err := io.ReadAll(req.Body); err != nil {
			if MaxBodyError(err) {
				Problem(w, http.StatusRequestEntityTooLarge, "too_large", "Too large", "")
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(res.ID))
	})
	r.srv.Handle("queues", http.MethodPost, "messages", VerbPublish, func(w http.ResponseWriter, _ *http.Request, res Resource) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(res.ID))
	})
	return r
}

func (r *rig) token(id string, gen int64, verbs ...string) string {
	return Mint(EnvKey(r.root, r.res[id].Env), id, gen, verbs)
}

func (r *rig) do(t *testing.T, method, path, tok, body string) (int, map[string]any, http.Header) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	w := httptest.NewRecorder()
	r.srv.ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out, w.Header()
}

// TestResourceToken (edge 15): a token reaches its own resource only (another
// gets 403, even with a valid signature); a rotated generation gets 401; a
// token minted for another environment's key or edited gets 401; verbs are
// enforced; and checking needs no store read (Lookup and Keys are memory).
func TestResourceToken(t *testing.T) {
	r := newRig(t)
	both := []string{VerbPublish, VerbConsume}

	if code, _, _ := r.do(t, "POST", "/v1/data/queues/res_a/pull", r.token("res_a", 0, both...), "{}"); code != http.StatusOK {
		t.Fatalf("own resource: %d, want 200", code)
	}
	code, body, _ := r.do(t, "POST", "/v1/data/queues/res_b/pull", r.token("res_a", 0, both...), "{}")
	if code != http.StatusForbidden || body["code"] != "token_other_resource" {
		t.Errorf("token of res_a on res_b: %d %v, want 403 token_other_resource", code, body["code"])
	}
	if !strings.Contains(body["detail"].(string), "orders") {
		t.Errorf("the 403 should name the token's resource: %v", body["detail"])
	}
	// rotation: the resource moved to generation 1
	x := r.res["res_a"]
	x.Generation = 1
	r.res["res_a"] = x
	code, body, _ = r.do(t, "POST", "/v1/data/queues/res_a/pull", r.token("res_a", 0, both...), "{}")
	if code != http.StatusUnauthorized || body["code"] != "token_revoked" || !strings.Contains(body["detail"].(string), "Redeploy") {
		t.Errorf("rotated token: %d %v, want 401 token_revoked saying to redeploy", code, body)
	}
	if code, _, _ := r.do(t, "POST", "/v1/data/queues/res_a/pull", r.token("res_a", 1, both...), "{}"); code != http.StatusOK {
		t.Errorf("new generation: %d, want 200", code)
	}
	// a token signed with another environment's key: the env keys differ
	forged := Mint(EnvKey(r.root, "env_2"), "res_a", 1, both)
	if code, body, _ := r.do(t, "POST", "/v1/data/queues/res_a/pull", forged, "{}"); code != http.StatusUnauthorized || body["code"] != "token_invalid" {
		t.Errorf("token signed with env_2's key used on env_1's queue: %d %v, want 401 token_invalid", code, body["code"])
	}
	// an edited payload (resource swapped, signature kept)
	good := r.token("res_a", 1, both...)
	p, m, _ := strings.Cut(strings.TrimPrefix(good, "kdt_"), ".")
	swapped := Mint(Key{ID: "r1", Secret: []byte("x")}, "res_b", 0, both)
	sp, _, _ := strings.Cut(strings.TrimPrefix(swapped, "kdt_"), ".")
	_ = p
	if code, _, _ := r.do(t, "POST", "/v1/data/queues/res_b/pull", "kdt_"+sp+"."+m, "{}"); code != http.StatusUnauthorized {
		t.Errorf("payload swapped under a valid signature: %d, want 401", code)
	}
	// verbs: a publish-only token cannot consume
	pub := r.token("res_b", 0, VerbPublish)
	if code, _, _ := r.do(t, "POST", "/v1/data/queues/res_b/messages", pub, "x"); code != http.StatusCreated {
		t.Errorf("publish token publishing: %d, want 201", code)
	}
	if code, body, _ := r.do(t, "POST", "/v1/data/queues/res_b/pull", pub, "{}"); code != http.StatusForbidden || body["code"] != "token_verb" {
		t.Errorf("publish token pulling: %d %v, want 403 token_verb", code, body["code"])
	}
	// a token for a service used on the queue route: 403 (other resource), and on its own id: 404 (not a queue)
	svc := r.token("res_s", 0, both...)
	if code, _, _ := r.do(t, "POST", "/v1/data/queues/res_s/pull", svc, "{}"); code != http.StatusNotFound {
		t.Errorf("a service's token on the queue route: %d, want 404", code)
	}
	// missing, malformed, unknown
	if code, body, h := r.do(t, "POST", "/v1/data/queues/res_a/pull", "", "{}"); code != http.StatusUnauthorized || body["code"] != "token_missing" || h.Get("WWW-Authenticate") == "" {
		t.Errorf("no token: %d %v", code, body["code"])
	}
	if code, _, _ := r.do(t, "POST", "/v1/data/queues/res_a/pull", "kild_pat_abc", "{}"); code != http.StatusUnauthorized {
		t.Errorf("a user token on the data API: %d, want 401", code)
	}
	gone := Mint(EnvKey(r.root, "env_1"), "res_gone", 0, both)
	if code, body, _ := r.do(t, "POST", "/v1/data/queues/res_gone/pull", gone, "{}"); code != http.StatusUnauthorized || body["code"] != "token_unknown_resource" {
		t.Errorf("token of a deleted resource: %d %v", code, body["code"])
	}
	if code, _, _ := r.do(t, "GET", "/v1/data/nothing", good, ""); code != http.StatusNotFound {
		t.Errorf("unknown route: %d, want 404", code)
	}
	if n := r.lookups.Load(); n == 0 {
		t.Error("lookups were not counted")
	}
}

// TestRateAndBodyLimits: dataapi.rate per token gives 429 with Retry-After
// past the burst and recovers with time; dataapi.body.max_bytes gives 413.
func TestRateAndBodyLimits(t *testing.T) {
	r := newRig(t)
	if err := r.cfg.Set(config.Ref{Scope: config.ScopeInstance}, SetRate.Key, 3, "test"); err != nil {
		t.Fatal(err)
	}
	if err := r.cfg.Set(config.Ref{Scope: config.ScopeInstance}, SetBodyMax.Key, 1024, "test"); err != nil {
		t.Fatal(err)
	}
	tok := r.token("res_a", 0, VerbConsume)
	for i := range 3 {
		if code, _, _ := r.do(t, "POST", "/v1/data/queues/res_a/pull", tok, "{}"); code != http.StatusOK {
			t.Fatalf("request %d within the burst: %d", i, code)
		}
	}
	code, body, h := r.do(t, "POST", "/v1/data/queues/res_a/pull", tok, "{}")
	if code != http.StatusTooManyRequests || h.Get("Retry-After") == "" || !strings.Contains(body["detail"].(string), "dataapi.rate") {
		t.Errorf("past the rate: %d %v Retry-After=%q", code, body["detail"], h.Get("Retry-After"))
	}
	other := r.token("res_b", 0, VerbConsume)
	if code, _, _ := r.do(t, "POST", "/v1/data/queues/res_b/pull", other, "{}"); code != http.StatusOK {
		t.Errorf("another token is not limited by the first: %d", code)
	}
	r.now = r.now.Add(time.Second)
	if code, _, _ := r.do(t, "POST", "/v1/data/queues/res_a/pull", tok, "{}"); code != http.StatusOK {
		t.Errorf("after a second the bucket refilled: %d", code)
	}
	r.now = r.now.Add(time.Minute)
	if code, _, _ := r.do(t, "POST", "/v1/data/queues/res_a/pull", tok, strings.Repeat("x", 2048)); code != http.StatusRequestEntityTooLarge {
		t.Errorf("a body over dataapi.body.max_bytes: %d, want 413", code)
	}
}

func TestParse(t *testing.T) {
	k := Key{ID: "r1", Secret: []byte("k")}
	tok := Mint(k, "res_x", 7, []string{VerbPublish, VerbConsume})
	p, err := Parse(tok)
	if err != nil || p.Resource != "res_x" || p.Generation != 7 || len(p.Verbs) != 2 || !p.Verify([]Key{k}) {
		t.Fatalf("round trip: %+v %v", p, err)
	}
	if p.Verify([]Key{{ID: "r2", Secret: []byte("k")}}) {
		t.Error("a token verified with a key of another id")
	}
	for _, bad := range []string{"", "kdt_", "kdt_abc", "kdt_@@@.abc", "kdt_" + strings.Repeat("A", 10) + "." + strings.Repeat("B", 43)} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("Parse(%q) accepted", bad)
		}
	}
}

// TestLoadRoot: the root key is made once, sealed, and the same after a reload.
func TestLoadRoot(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	master, _, _, err := secrets.LoadMasterKey(dir, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	keys, err := secrets.New(master)
	if err != nil {
		t.Fatal(err)
	}
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "k.db"), Config: config.NewResolver(config.NewMemStore(), nil), Secrets: keys})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	a, err := LoadRoot(ctx, st)
	if err != nil || len(a.Secret) != 32 {
		t.Fatalf("first load: %v %d", err, len(a.Secret))
	}
	b, err := LoadRoot(ctx, st)
	if err != nil || string(a.Secret) != string(b.Secret) || a.ID != b.ID {
		t.Fatalf("second load differs: %v", err)
	}
	rec, err := st.GetRecord(ctx, rootKind, rootID)
	if err != nil || strings.Contains(string(rec.Data), string(a.Secret)) {
		t.Errorf("the root key is stored in the clear or missing: %v", err)
	}
	if string(EnvKey(a, "env_1").Secret) == string(EnvKey(a, "env_2").Secret) {
		t.Error("two environments share a signing key")
	}
}
