package toolcache

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/toolcache/folders"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	"github.com/lu2000luk/kild/gen/kild/buildcache/v1/buildcachev1connect"
	"github.com/lu2000luk/kild/plugins/buildcache/fake"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// testService is a Service on bc/fake (real blob files in a temporary
// directory) served over HTTP, like a component the host dialled.
func testService(t *testing.T, h buildcachev1connect.BuildCacheServiceHandler, toolCaches bool) *Service {
	t.Helper()
	mux := http.NewServeMux()
	if h == nil {
		p, err := fake.New(&sdk.Env{InstanceID: "bc1", StateDir: t.TempDir(), Logger: slog.New(slog.DiscardHandler)})
		if err != nil {
			t.Fatal(err)
		}
		p.Mount(mux)
	} else {
		mux.Handle(buildcachev1connect.NewBuildCacheServiceHandler(h))
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cl := buildcachev1connect.NewBuildCacheServiceClient(srv.Client(), srv.URL)
	return New(Options{
		Config: config.NewResolver(config.NewMemStore(), nil),
		Instances: func(context.Context) []Instance {
			return []Instance{{ID: "bc1", Component: "bc/fake", Name: "Fake", ToolCaches: toolCaches}}
		},
		Client: func(id string) (buildcachev1connect.BuildCacheServiceClient, error) {
			if id != "bc1" {
				return nil, errors.New("no such instance")
			}
			return cl, nil
		},
	})
}

func set(t *testing.T, s *Service, ref config.Ref, key string, v any) {
	t.Helper()
	if err := s.o.Config.Set(ref, key, v, "test"); err != nil {
		t.Fatalf("set %s: %v", key, err)
	}
}

var instance = config.Ref{Scope: config.ScopeInstance}

// tok mints a token for project p1, reading and writing shared by default.
func tok(s *Service, edit func(c *Claims)) string {
	c := Claims{Workspace: "w1", Project: "p1", Instance: "bc1", Read: []string{ScopeShared}, Write: ScopeShared, Expires: time.Now().Add(time.Hour).Unix()}
	if edit != nil {
		edit(&c)
	}
	return s.Mint(c)
}

type req struct {
	method, path, token, body string
	basic                     bool
	hdr                       map[string]string
	length                    int64 // 0: from body; -1: chunked
	reader                    io.Reader
}

func do(t *testing.T, s *Service, q req) *httptest.ResponseRecorder {
	t.Helper()
	var body io.Reader = strings.NewReader(q.body)
	if q.reader != nil {
		body = q.reader
	}
	r := httptest.NewRequest(q.method, q.path, body)
	if q.length != 0 {
		r.ContentLength = q.length
	}
	if q.token != "" {
		if q.basic {
			r.SetBasicAuth("kild", q.token)
		} else {
			r.Header.Set("Authorization", "Bearer "+q.token)
		}
	}
	for k, v := range q.hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func want(t *testing.T, w *httptest.ResponseRecorder, status int, what string) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("%s: status %d, want %d (%s)", what, w.Code, status, strings.TrimSpace(w.Body.String()))
	}
}

// ---- recorded exchanges: one file per tool in testdata/exchanges ----

type exchange struct {
	Note string `json:"note"`
	Req  struct {
		Method  string            `json:"method"`
		Path    string            `json:"path"`
		Auth    string            `json:"auth"` // bearer, basic or none
		Headers map[string]string `json:"headers"`
		Body    string            `json:"body"`
	} `json:"req"`
	Status   int               `json:"status"`
	Headers  map[string]string `json:"headers"`  // each must be present with this value ("*": any)
	Body     string            `json:"body"`     // the body must contain it
	BodyIs   *string           `json:"bodyIs"`   // the body must be exactly it
	NoHeader []string          `json:"noHeader"` // headers that must be absent
}

func TestAdapterExchanges(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "exchanges", "*.json"))
	if err != nil || len(files) != len(adapters) {
		t.Fatalf("want one exchange file per tool with a protocol (%d), got %d: %v", len(adapters), len(files), err)
	}
	for _, f := range files {
		t.Run(strings.TrimSuffix(filepath.Base(f), ".json"), func(t *testing.T) {
			raw, err := os.ReadFile(f) //nolint:gosec // test data
			if err != nil {
				t.Fatal(err)
			}
			var steps []exchange
			if err := json.Unmarshal(raw, &steps); err != nil {
				t.Fatal(err)
			}
			s := testService(t, nil, true)
			token := tok(s, nil)
			for i, x := range steps {
				q := req{method: x.Req.Method, path: x.Req.Path, body: x.Req.Body, hdr: x.Req.Headers}
				switch x.Req.Auth {
				case "bearer", "":
					q.token = token
				case "basic":
					q.token, q.basic = token, true
				}
				w := do(t, s, q)
				what := x.Req.Method + " " + x.Req.Path
				if x.Note != "" {
					what += " (" + x.Note + ")"
				}
				if w.Code != x.Status {
					t.Fatalf("step %d, %s: status %d, want %d (%s)", i, what, w.Code, x.Status, strings.TrimSpace(w.Body.String()))
				}
				for k, v := range x.Headers {
					if got := w.Header().Get(k); got == "" || (v != "*" && got != v) {
						t.Errorf("step %d, %s: header %s is %q, want %q", i, what, k, got, v)
					}
				}
				for _, k := range x.NoHeader {
					if got := w.Header().Get(k); got != "" {
						t.Errorf("step %d, %s: header %s is %q, want none", i, what, k, got)
					}
				}
				if !strings.Contains(w.Body.String(), x.Body) {
					t.Errorf("step %d, %s: body %q does not contain %q", i, what, w.Body.String(), x.Body)
				}
				if x.BodyIs != nil && w.Body.String() != *x.BodyIs {
					t.Errorf("step %d, %s: body %q, want %q", i, what, w.Body.String(), *x.BodyIs)
				}
			}
		})
	}
}

// ---- the edge cases ----

func TestCASDigestCheck(t *testing.T) {
	s := testService(t, nil, true)
	tk := tok(s, nil)
	const shaOfX = "2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881"
	w := do(t, s, req{method: http.MethodPut, path: "/v1/cache/bazel/cas/" + shaOfX, token: tk, body: "not x"})
	want(t, w, http.StatusBadRequest, "a CAS body that does not match its hash")
	if !strings.Contains(w.Body.String(), "does not match") {
		t.Errorf("the message should say the body does not match: %q", w.Body.String())
	}
	want(t, do(t, s, req{method: http.MethodGet, path: "/v1/cache/bazel/cas/" + shaOfX, token: tk}), http.StatusNotFound, "nothing stored after a mismatch")
	want(t, do(t, s, req{method: http.MethodPut, path: "/v1/cache/bazel/cas/" + shaOfX, token: tk, body: "x"}), http.StatusOK, "the matching body")
	// An action cache entry is not content-addressed: any body.
	want(t, do(t, s, req{method: http.MethodPut, path: "/v1/cache/bazel/ac/" + shaOfX, token: tk, body: "anything"}), http.StatusOK, "an AC entry")
	want(t, do(t, s, req{method: http.MethodPut, path: "/v1/cache/bazel/cas/" + strings.ToUpper(shaOfX), token: tk, body: "x"}), http.StatusBadRequest, "an uppercase hash")
}

func TestKeyValidation(t *testing.T) {
	s := testService(t, nil, true)
	tk := tok(s, nil)
	for _, p := range []string{
		"/v1/cache/ccache/a/../../etc/passwd",
		"/v1/cache/gradle/..",
		"/v1/cache/maven/a/./b",
		"/v1/cache/gradle/a%20b",
		"/v1/cache/ccache/a//b",
		"/v1/cache/go/a%5Cb",
		"/v1/cache/turbo/v8/artifacts/..",
		"/v1/cache/nx/v1/cache/a:b",
		"/v1/cache/bazel/cas/../ac",
		"/v1/cache/gradle/" + strings.Repeat("a", 513),
	} {
		for _, m := range []string{http.MethodGet, http.MethodPut} {
			w := do(t, s, req{method: m, path: p, token: tk, body: "x", hdr: map[string]string{OutputHeader: "ab"}})
			if w.Code != http.StatusBadRequest {
				t.Errorf("%s %s: status %d, want 400 (%s)", m, p, w.Code, strings.TrimSpace(w.Body.String()))
			}
		}
	}
	for _, k := range []string{"a", "ab/cdef", "v1.1/com.example/app/0123/buildinfo.xml", "A-Z_0.9"} {
		if !ValidKey(k) {
			t.Errorf("ValidKey(%q) = false, want true", k)
		}
	}
	if IsGatewayPath("/v1/cache/turbo") || IsGatewayPath("/v1/cache/nope/x") || !IsGatewayPath("/v1/cache/turbo/v8/artifacts/status") {
		t.Error("IsGatewayPath: only a known tool's paths below its root are the gateway's")
	}
}

func TestForkGetsNoCache(t *testing.T) {
	s := testService(t, nil, true)
	secrets, _, notes := s.ForBuild(context.Background(), Build{Workspace: "w1", Project: "p1", Environment: "e1", PR: "7", Fork: true, Timeout: time.Hour}, "https://kild.example")
	if len(secrets) != 0 {
		t.Fatalf("a fork pull request got secrets: %v", secrets)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "fork") {
		t.Errorf("the build log should say why: %v", notes)
	}
	read, write, why := s.ScopesFor(Build{Fork: true, PR: "7"})
	if read != nil || write != "" || why == "" {
		t.Errorf("ScopesFor(fork) = %v, %q, %q", read, write, why)
	}
}

func TestPRScopeWrite(t *testing.T) {
	s := testService(t, nil, true)
	trusted := tok(s, nil)
	read, write, _ := s.ScopesFor(Build{Workspace: "w1", Project: "p1", PR: "7"})
	if write != "pr-7" || len(read) != 2 || read[0] != "pr-7" || read[1] != ScopeShared {
		t.Fatalf("a pull request reads %v and writes %q, want [pr-7 shared] and pr-7", read, write)
	}
	pr := tok(s, func(c *Claims) { c.Read, c.Write = read, write })

	w := do(t, s, req{method: http.MethodPut, path: "/v1/cache/gradle/k1", token: pr, basic: true, body: "poison", hdr: map[string]string{ScopeHeader: ScopeShared}})
	want(t, w, http.StatusForbidden, "a pull request writing the shared scope")
	want(t, do(t, s, req{method: http.MethodPut, path: "/v1/cache/gradle/k1", token: pr, basic: true, body: "pr entry"}), http.StatusCreated, "a pull request writing its own scope")
	want(t, do(t, s, req{method: http.MethodGet, path: "/v1/cache/gradle/k1", token: trusted, basic: true}), http.StatusNotFound, "a trusted build does not see the pull request's entry")
	w = do(t, s, req{method: http.MethodGet, path: "/v1/cache/gradle/k1", token: pr, basic: true})
	want(t, w, http.StatusOK, "the pull request reads its own entry")
	if w.Body.String() != "pr entry" {
		t.Errorf("body %q", w.Body.String())
	}
	want(t, do(t, s, req{method: http.MethodPut, path: "/v1/cache/gradle/k2", token: trusted, basic: true, body: "shared entry"}), http.StatusCreated, "a trusted build writes shared")
	want(t, do(t, s, req{method: http.MethodGet, path: "/v1/cache/gradle/k2", token: pr, basic: true}), http.StatusOK, "a pull request reads shared")
	want(t, do(t, s, req{method: http.MethodGet, path: "/v1/cache/gradle/k2", token: pr, basic: true, hdr: map[string]string{ScopeHeader: "user-x"}}), http.StatusForbidden, "reading a scope the token does not cover")

	// A read-only token writes nothing.
	ro := tok(s, func(c *Claims) { c.Write = "" })
	want(t, do(t, s, req{method: http.MethodPut, path: "/v1/cache/gradle/k3", token: ro, basic: true, body: "x"}), http.StatusForbidden, "a read-only token")

	// toolcache.shared_write=protected: an unprotected environment writes its own scope.
	set(t, s, config.Ref{Scope: config.ScopeProject, ID: "p1"}, SetSharedWrite.Key, "protected")
	if _, w, _ := s.ScopesFor(Build{Workspace: "w1", Project: "p1", Environment: "e9"}); w != "env-e9" {
		t.Errorf("an unprotected environment writes %q, want env-e9", w)
	}
	if _, w, _ := s.ScopesFor(Build{Workspace: "w1", Project: "p1", Environment: "e1", Protected: true}); w != ScopeShared {
		t.Errorf("a protected environment writes %q, want shared", w)
	}
}

func TestExpiredTokenIsAMiss(t *testing.T) {
	s := testService(t, nil, true)
	old := tok(s, func(c *Claims) { c.Expires = time.Now().Add(-time.Hour).Unix() })
	paths := map[string]string{
		"turbo": "v8/artifacts/abc", "nx": "v1/cache/abc", "bazel": "ac/" + strings.Repeat("a", 64),
		"gradle": "abc", "maven": "v1.1/g/a/c/buildinfo.xml", "ccache": "ab/cdef", "sccache": "a/b/c", "go": "abc", "moon": "ac/" + strings.Repeat("a", 64),
	}
	for _, tl := range Tools {
		p, ok := paths[tl.ID]
		if !tl.Remote {
			p = folders.Path + "x/amd64/abc"
		} else if !ok {
			t.Fatalf("no path for %s", tl.ID)
		}
		w := do(t, s, req{method: http.MethodGet, path: Base + tl.ID + "/" + p, token: old, basic: tl.ID == "gradle" || tl.ID == "maven"})
		want(t, w, http.StatusUnauthorized, tl.ID+" with an expired token")
		if !strings.Contains(w.Header().Get("WWW-Authenticate"), "invalid_token") {
			t.Errorf("%s: WWW-Authenticate %q", tl.ID, w.Header().Get("WWW-Authenticate"))
		}
		if !strings.Contains(w.Body.String(), "expired") {
			t.Errorf("%s: the message should say the token expired: %q", tl.ID, w.Body.String())
		}
	}
	w := do(t, s, req{method: http.MethodGet, path: "/v1/cache/turbo/v8/artifacts/abc", token: "ktc1.bogus.sig"})
	want(t, w, http.StatusUnauthorized, "a forged token")
	var e struct{ Code string }
	if json.Unmarshal(w.Body.Bytes(), &e) != nil || e.Code != "unauthenticated" {
		t.Errorf("Turborepo errors are JSON with a code: %q", w.Body.String())
	}
}

func TestTokenLeeway(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	now := time.Unix(1_800_000_000, 0)
	c := Claims{Workspace: "w", Project: "p", Instance: "i", Read: []string{"shared"}, Write: "shared", Expires: now.Unix()}
	tk := Mint(key, c)
	if _, err := Verify(key, tk, now.Add(29*time.Second), 30*time.Second); err != nil {
		t.Errorf("29 s past expiry, inside the 30 s leeway: %v", err)
	}
	if _, err := Verify(key, tk, now.Add(31*time.Second), 30*time.Second); !errors.Is(err, ErrExpired) {
		t.Errorf("31 s past expiry: %v, want ErrExpired", err)
	}
	if _, err := Verify(key, tk, now.Add(time.Second), 0); !errors.Is(err, ErrExpired) {
		t.Errorf("no leeway: %v, want ErrExpired", err)
	}
	if _, err := Verify([]byte("another key"), tk, now, time.Minute); !errors.Is(err, ErrToken) {
		t.Errorf("another key: %v, want ErrToken", err)
	}
	body, _, _ := strings.Cut(strings.TrimPrefix(tk, tokenPrefix), ".")
	raw, _ := base64.RawURLEncoding.DecodeString(body)
	forged := strings.Replace(string(raw), `"wr":"shared"`, `"wr":"pr-1"`, 1)
	if _, err := Verify(key, tokenPrefix+base64.RawURLEncoding.EncodeToString([]byte(forged))+"."+strings.SplitN(tk, ".", 3)[2], now, time.Minute); !errors.Is(err, ErrToken) {
		t.Errorf("edited claims: %v, want ErrToken", err)
	}

	// At the gateway, toolcache.token.leeway applies.
	s := testService(t, nil, true)
	set(t, s, instance, SetLeeway.Key, int64(60_000))
	late := tok(s, func(c *Claims) { c.Expires = time.Now().Add(-30 * time.Second).Unix() })
	want(t, do(t, s, req{method: http.MethodGet, path: "/v1/cache/gradle/k", token: late, basic: true}), http.StatusNotFound, "30 s late with a 60 s leeway (a miss, not a 401)")
}

func TestQuotaFull(t *testing.T) {
	s := testService(t, nil, true)
	set(t, s, config.Ref{Scope: config.ScopeProject, ID: "p1"}, SetQuota.Key, int64(100))
	tk := tok(s, nil)
	want(t, do(t, s, req{method: http.MethodPut, path: "/v1/cache/turbo/v8/artifacts/a1", token: tk, body: strings.Repeat("a", 80)}), http.StatusAccepted, "80 of 100 bytes")
	w := do(t, s, req{method: http.MethodPut, path: "/v1/cache/turbo/v8/artifacts/a2", token: tk, body: strings.Repeat("b", 30)})
	want(t, w, http.StatusInsufficientStorage, "Turborepo past the quota")
	if !strings.Contains(w.Body.String(), "toolcache.quota.max_bytes") {
		t.Errorf("the message should name the setting: %q", w.Body.String())
	}
	want(t, do(t, s, req{method: http.MethodPut, path: "/v1/cache/gradle/a3", token: tk, basic: true, body: strings.Repeat("c", 30)}), http.StatusRequestEntityTooLarge, "Gradle past the quota (413: not cacheable, never a failed build)")
	want(t, do(t, s, req{method: http.MethodPut, path: "/v1/cache/turbo/v8/artifacts/a4", token: tk, body: strings.Repeat("d", 20)}), http.StatusAccepted, "exactly at the quota")
	w = do(t, s, req{method: http.MethodGet, path: "/v1/cache/turbo/v8/artifacts/status", token: tk})
	want(t, w, http.StatusOK, "status")
	if !strings.Contains(w.Body.String(), "over_limit") {
		t.Errorf("a full cache reports over_limit: %q", w.Body.String())
	}
	want(t, do(t, s, req{method: http.MethodGet, path: "/v1/cache/turbo/v8/artifacts/a1", token: tk}), http.StatusOK, "reads still work when full")
	select {
	case k := <-s.pruneKick:
		if k != [2]string{"w1", "p1"} {
			t.Errorf("pruned %v", k)
		}
	default:
		t.Error("a full quota should ask the prune loop to prune the project")
	}
	if st := s.Stats("p1")["turbo"]; st.QuotaHit == 0 || st.Refused == 0 {
		t.Errorf("the cache screen should see the quota hit: %+v", st)
	}
	if _, err := s.Prune(context.Background(), "w1", "p1"); err != nil {
		t.Fatal(err)
	}
	cl, _ := s.o.Client("bc1")
	res, err := cl.BlobStat(context.Background(), connect.NewRequest(&buildcachev1.BlobStatRequest{Key: &buildcachev1.BlobKey{WorkspaceId: "w1", ProjectId: "p1"}}))
	if err != nil {
		t.Fatal(err)
	}
	if res.Msg.Bytes > 90 {
		t.Errorf("pruned to %d bytes, want at most 90 (90%% of the quota)", res.Msg.Bytes)
	}
}

func TestCapabilityFalse(t *testing.T) {
	s := testService(t, nil, false)
	if _, err := s.Pick(context.Background(), Chain("w1", "p1")); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Pick: %v, want ErrUnavailable", err)
	}
	secrets, _, notes := s.ForBuild(context.Background(), Build{Workspace: "w1", Project: "p1", Environment: "e1", Timeout: time.Hour}, "https://kild.example")
	if len(secrets) != 0 || len(notes) != 1 || !strings.Contains(notes[0], "bc/local") {
		t.Errorf("a store without tool caches: secrets %v, notes %v (the note should say how to fix it)", secrets, notes)
	}
	set(t, s, instance, SetInstance.Key, "bc9")
	if _, err := s.Pick(context.Background(), Chain("w1", "p1")); err == nil || !strings.Contains(err.Error(), "bc9") {
		t.Errorf("a named instance that is not running: %v", err)
	}
}

// old is a build cache component from before tool caches: every Blob call
// is Unimplemented, though it may still declare tool_caches.
type old struct {
	buildcachev1connect.UnimplementedBuildCacheServiceHandler
}

func TestOldBuildcacheComponent(t *testing.T) {
	s := testService(t, old{}, true)
	if _, err := s.Pick(context.Background(), Chain("w1", "p1")); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Pick: %v, want ErrUnavailable", err)
	}
	tk := tok(s, nil)
	want(t, do(t, s, req{method: http.MethodGet, path: "/v1/cache/turbo/v8/artifacts/a1", token: tk}), http.StatusNotFound, "a read is a miss")
	w := do(t, s, req{method: http.MethodPut, path: "/v1/cache/turbo/v8/artifacts/a1", token: tk, body: "x"})
	want(t, w, http.StatusServiceUnavailable, "a write")
	if !strings.Contains(w.Body.String(), "bc/local") {
		t.Errorf("the message should say how to fix it: %q", w.Body.String())
	}
	w = do(t, s, req{method: http.MethodGet, path: "/v1/cache/turbo/v8/artifacts/status", token: tk})
	if !strings.Contains(w.Body.String(), "disabled") {
		t.Errorf("Turborepo's status: %q, want disabled", w.Body.String())
	}
	if _, err := s.Clear(context.Background(), "w1", "p1", "turbo"); err == nil {
		t.Error("Clear on an old component should fail with the reason")
	}
}

// unread fails the test if the gateway reads the body.
type unread struct{ t *testing.T }

func (u unread) Read([]byte) (int, error) {
	u.t.Error("the body was read before the size was refused")
	return 0, io.EOF
}

func TestBlobTooLarge(t *testing.T) {
	s := testService(t, nil, true)
	set(t, s, instance, SetMaxBlob.Key, int64(1<<20))
	tk := tok(s, nil)
	for _, tl := range []struct{ id, path string }{{"turbo", "v8/artifacts/big"}, {"gradle", "big"}, {"maven", "v1.1/g/a/c/big"}, {"bazel", "ac/" + strings.Repeat("b", 64)}, {"nx", "v1/cache/big"}} {
		w := do(t, s, req{method: http.MethodPut, path: Base + tl.id + "/" + tl.path, token: tk, basic: tl.id == "gradle" || tl.id == "maven", reader: unread{t}, length: 2 << 20})
		want(t, w, http.StatusRequestEntityTooLarge, tl.id+": a 2 MiB upload over a 1 MiB limit")
		if !strings.Contains(w.Body.String(), "toolcache.blob.max_bytes") {
			t.Errorf("%s: the message should name the setting: %q", tl.id, w.Body.String())
		}
	}
	// A chunked upload has no length: the store stops it at the limit.
	w := do(t, s, req{method: http.MethodPut, path: "/v1/cache/gradle/chunked", token: tk, basic: true, body: strings.Repeat("z", 1<<20+1), length: -1})
	want(t, w, http.StatusRequestEntityTooLarge, "a chunked upload over the limit")
	want(t, do(t, s, req{method: http.MethodGet, path: "/v1/cache/gradle/chunked", token: tk, basic: true}), http.StatusNotFound, "nothing kept")
}

// An upload that breaks off is never kept, also when it did not say its size: the next build would unpack half an entry.
func TestBlobCutOff(t *testing.T) {
	s := testService(t, nil, true)
	tk := tok(s, nil)
	const path = "/v1/cache/gradle/half"
	for range 100 {
		for _, cut := range []error{io.ErrUnexpectedEOF, errors.New("connection reset")} {
			w := do(t, s, req{method: http.MethodPut, path: path, token: tk, basic: true, reader: io.MultiReader(strings.NewReader("half"), iotest.ErrReader(cut)), length: -1})
			want(t, w, http.StatusBadRequest, cut.Error())
		}
	}
	time.Sleep(100 * time.Millisecond) // the store hears of the last one after its answer
	want(t, do(t, s, req{method: http.MethodGet, path: path, token: tk, basic: true}), http.StatusNotFound, "nothing kept")
}

func TestTurboArtifactTag(t *testing.T) {
	s := testService(t, nil, true)
	tk := tok(s, nil)
	tag := "c2lnbmF0dXJl" // turbo's HMAC of the artifact, opaque to the cache
	want(t, do(t, s, req{method: http.MethodPut, path: "/v1/cache/turbo/v8/artifacts/h1?teamId=kild", token: tk, body: "artifact",
		hdr: map[string]string{"x-artifact-tag": tag, "x-artifact-duration": "1500"}}), http.StatusAccepted, "upload")
	w := do(t, s, req{method: http.MethodGet, path: "/v1/cache/turbo/v8/artifacts/h1?teamId=kild", token: tk})
	want(t, w, http.StatusOK, "download")
	if w.Header().Get("x-artifact-tag") != tag || w.Header().Get("x-artifact-duration") != "1500" {
		t.Errorf("the tag and duration come back: %v", w.Header())
	}
	w = do(t, s, req{method: http.MethodPost, path: "/v1/cache/turbo/v8/artifacts", token: tk, body: `{"hashes":["h1","h2"]}`})
	want(t, w, http.StatusOK, "query")
	var q map[string]*struct {
		Size           uint64 `json:"size"`
		TaskDurationMs int64  `json:"taskDurationMs"`
		Tag            string `json:"tag"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &q); err != nil {
		t.Fatal(err)
	}
	if q["h1"] == nil || q["h1"].Tag != tag || q["h1"].TaskDurationMs != 1500 || q["h1"].Size != 8 || q["h2"] != nil {
		t.Errorf("query: %s", w.Body.String())
	}
	want(t, do(t, s, req{method: http.MethodPut, path: "/v1/cache/turbo/v8/artifacts/h3", token: tk, body: "x", hdr: map[string]string{"x-artifact-tag": strings.Repeat("t", 601)}}), http.StatusBadRequest, "a tag over 600 characters")
	if st := s.Stats("p1")["turbo"]; st.Hits != 1 || st.SavedMs != 1500 {
		t.Errorf("a hit counts the time it saved: %+v", st)
	}
}

func TestAdapterHead(t *testing.T) {
	s := testService(t, nil, true)
	tk := tok(s, nil)
	want(t, do(t, s, req{method: http.MethodHead, path: "/v1/cache/maven/v1.1/g/a/c/buildinfo.xml", token: tk, basic: true}), http.StatusNotFound, "HEAD before the upload")
	want(t, do(t, s, req{method: http.MethodPut, path: "/v1/cache/maven/v1.1/g/a/c/buildinfo.xml", token: tk, basic: true, body: "<build/>"}), http.StatusCreated, "upload")
	w := do(t, s, req{method: http.MethodHead, path: "/v1/cache/maven/v1.1/g/a/c/buildinfo.xml", token: tk, basic: true})
	want(t, w, http.StatusOK, "HEAD after the upload")
	if w.Body.Len() != 0 || w.Header().Get("Content-Length") != "8" || w.Header().Get("ETag") == "" {
		t.Errorf("HEAD: body %q, headers %v", w.Body.String(), w.Header())
	}
	etag := w.Header().Get("ETag")
	w = do(t, s, req{method: http.MethodGet, path: "/v1/cache/maven/v1.1/g/a/c/buildinfo.xml", token: tk, basic: true, hdr: map[string]string{"If-None-Match": etag}})
	want(t, w, http.StatusNotModified, "a matching If-None-Match")
	if w.Body.Len() != 0 {
		t.Errorf("304 with a body: %q", w.Body.String())
	}
	want(t, do(t, s, req{method: http.MethodGet, path: "/v1/cache/maven/v1.1/g/a/c/buildinfo.xml", token: tk, basic: true, hdr: map[string]string{"If-None-Match": `"other"`}}), http.StatusOK, "another ETag")
	want(t, do(t, s, req{method: http.MethodPut, path: "/v1/cache/maven/v1.1/g/a/c/buildinfo.xml", token: tk, basic: true, body: "<again/>", hdr: map[string]string{"If-None-Match": "*"}}), http.StatusPreconditionFailed, "If-None-Match: * on an existing entry")
	want(t, do(t, s, req{method: http.MethodHead, path: "/v1/cache/turbo/v8/artifacts/none", token: tk}), http.StatusNotFound, "Turborepo HEAD for a miss")
	want(t, do(t, s, req{method: http.MethodPut, path: "/v1/cache/nx/v1/cache/n1", token: tk, body: "a"}), http.StatusAccepted, "Nx upload")
	want(t, do(t, s, req{method: http.MethodPut, path: "/v1/cache/nx/v1/cache/n1", token: tk, body: "b"}), http.StatusConflict, "Nx never overwrites")
	want(t, do(t, s, req{method: http.MethodPost, path: "/v1/cache/gradle/k", token: tk, basic: true}), http.StatusMethodNotAllowed, "a method outside the protocol")
}

// TestCutOffMain: a token has no record, so one that was made in a session of the main instance carries
// when, and counts for nothing once that was cut off later.
func TestCutOffMain(t *testing.T) {
	s := testService(t, nil, true)
	var cut time.Time
	var broken error
	s.o.MainCutAt = func(context.Context) (time.Time, error) { return cut, broken }
	made := time.Now().Add(-time.Minute)
	get := func(token string) *httptest.ResponseRecorder {
		return do(t, s, req{method: http.MethodGet, path: "/v1/cache/gradle/k", token: token, basic: true})
	}
	through, own := tok(s, func(c *Claims) { c.Main = made.Unix() }), tok(s, nil)
	want(t, get(through), http.StatusNotFound, "never cut off (a miss)")
	cut = made.Add(-time.Second)
	want(t, get(through), http.StatusNotFound, "cut off before it was made")
	for _, cut = range []time.Time{made, made.Add(time.Second)} {
		want(t, get(through), http.StatusUnauthorized, "cut off since")
		want(t, get(own), http.StatusNotFound, "made with the password")
	}
	broken = errors.New("database is locked")
	want(t, get(through), http.StatusServiceUnavailable, "it cannot be asked")
	want(t, get(own), http.StatusNotFound, "made with the password, and nobody has to ask")
}
