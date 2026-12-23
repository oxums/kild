package api_test

// Functions and Kild's services (D358), through the whole server. What is pinned:
//
//   - a function reads a key and writes an object with its own token, and the same token is refused outside its connections,
//     at the public address, and on every other part of the API (exit criterion of W3)
//   - objects of a bucket on the data API: write, read, list, delete; over the bucket's size, also when the length is not said;
//     an upload that breaks off is no object and replaces none
//   - a line that is removed and applied: refused at the next request
//   - SQL over HTTP is off: refused, naming the setting; the connection says so too
//   - the connections endpoint says what the function reaches, with code, and never the token

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/gen/kild/function/v1/functionv1connect"
	"github.com/lu2000luk/kild/sdk/go"
)

// dataRunner takes the functions' tokens.
type dataRunner struct {
	*partsRunner
	dmu     sync.Mutex
	address string
	key     string
	tokens  map[string]*functionv1.DataAccess
}

func (r *dataRunner) GetCapabilities(ctx context.Context, req *connect.Request[functionv1.GetCapabilitiesRequest]) (*connect.Response[functionv1.GetCapabilitiesResponse], error) {
	res, err := r.partsRunner.GetCapabilities(ctx, req)
	res.Msg.Capabilities.DataApi = true
	return res, err
}

func (r *dataRunner) SetDataApi(_ context.Context, req *connect.Request[functionv1.SetDataApiRequest]) (*connect.Response[functionv1.SetDataApiResponse], error) {
	r.dmu.Lock()
	defer r.dmu.Unlock()
	r.address, r.key = req.Msg.Address, req.Msg.Key
	for _, a := range req.Msg.Functions {
		r.tokens[a.FunctionId] = a
	}
	return connect.NewResponse(&functionv1.SetDataApiResponse{}), nil
}

func (r *dataRunner) of(id string) (address, token string) {
	r.dmu.Lock()
	defer r.dmu.Unlock()
	return r.address, r.tokens[id].GetToken()
}

// passOn is what the runner adds to a request of function id.
func (r *dataRunner) passOn(req *http.Request, id string) {
	r.dmu.Lock()
	defer r.dmu.Unlock()
	req.Header.Set("X-Kild-Door", r.key)
	req.Header.Set("X-Kild-Function", id)
}

func TestFunctionDataAccess(t *testing.T) {
	run := &dataRunner{partsRunner: &partsRunner{fns: map[string]*functionv1.Deployment{}}, tokens: map[string]*functionv1.DataAccess{}}
	h := newHarness(t, func(o *api.Options) {
		o.Host.Register(component.Definition{ID: "f/data", Mode: component.ModeInProc, Factory: func(*sdk.Env) (*sdk.Plugin, error) {
			return &sdk.Plugin{Info: sdk.Info{ID: "f/data", Kind: "function", Version: "0.1.0", DisplayName: "Data", Contracts: map[string][]string{"function": {"1.0"}}},
				Configure: func(context.Context, json.RawMessage) error { return nil },
				Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
					mux.Handle(functionv1connect.NewFunctionServiceHandler(run, opts...))
				}}, nil
		}})
	})
	h.fakes()
	reg, err := registry.Open(registry.Options{Dir: filepath.Join(h.dir, "registry"), Config: h.cfg})
	if err != nil {
		t.Fatal(err)
	}
	h.api.SetRegistry(reg)
	ids := map[string]string{}
	for _, comp := range []string{"f/data", "s/fake"} {
		ctx := store.WithActor(context.Background(), "system")
		snap, err := h.host.Create(ctx, component.CreateRequest{ID: domain.NewID(domain.PrefixComponent), Component: comp, Name: comp})
		if err != nil {
			t.Fatal(err)
		}
		if comp == "s/fake" {
			if err := h.st.SetDefaultComponentInstance(ctx, "s", snap.ID); err != nil {
				t.Fatal(err)
			}
		}
		ids[comp] = snap.ID
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if s, err := h.host.Get(snap.ID); err == nil && s.State == component.StateServing {
				break
			} else if time.Now().After(deadline) {
				t.Fatalf("%s does not serve: %+v %v", comp, s, err)
			}
		}
	}
	owner := h.setupOwner()
	envID := owner.project("shop").Environment.ID
	env := "/v1/environments/" + envID
	create := func(name, kind string, more map[string]any) {
		t.Helper()
		in := map[string]any{"name": name, "kind": kind}
		for k, v := range more {
			in[k] = v
		}
		owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "create", "input": in}, nil)
	}
	create("sessions", "kv", nil)
	create("private", "kv", nil)
	create("media", "bucket", map[string]any{"config": map[string]any{"maxBytes": 1 << 20}})
	create("main-db", "service", map[string]any{"source": map[string]string{"image": "postgres:17"}})
	create("orders", "database", map[string]any{"source": map[string]string{"image": "postgres:17"}}) // what the templates make
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) { // until then its variables, and so a line to it, do not exist
		head, err := h.st.GetRevision(context.Background(), envID, 0)
		if err != nil {
			t.Fatal(err)
		}
		ready := false
		for _, r := range head.Document.Resources {
			ready = ready || r.Name == "media" && r.Variables["BUCKET"].Value != ""
		}
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the bucket never got its variables")
		}
	}
	var made partsFn
	owner.ok("POST", env+"/functions", map[string]any{"name": "hook", "runner": ids["f/data"]}, &made)
	id := made.Function.ID
	set := func(vars map[string]any) {
		t.Helper()
		owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"variables": vars}}, nil)
		owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	}
	set(map[string]any{"SESSIONS": "${{ sessions.KV_TOKEN }}", "MEDIA_BUCKET": "${{ media.BUCKET }}", "DB": "${{ main-db.KILD_PRIVATE_DOMAIN }}", "ORDERS": "${{ orders.KILD_PRIVATE_DOMAIN }}"})

	var address, token string
	for deadline := time.Now().Add(20 * time.Second); token == ""; time.Sleep(20 * time.Millisecond) {
		if address, token = run.of(id); time.Now().After(deadline) {
			t.Fatal("the function never got a token")
		}
	}
	asked := func(base, tok, method, path string, body io.Reader) (int, string) {
		t.Helper()
		req, err := http.NewRequest(method, base+path, body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		if base != h.srv.URL {
			run.passOn(req, id)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(res.Body)
		if strings.Contains(string(b), tok) {
			t.Errorf("%s %s: the answer has the token", method, path)
		}
		return res.StatusCode, string(b)
	}
	door := "http://" + address
	const kv, media = "/v1/data/kv/sessions/keys/", "/v1/data/buckets/media/objects"
	unsaid := func(n int) io.Reader { return io.MultiReader(bytes.NewReader(make([]byte, n))) } // no Content-Length
	for _, c := range []struct {
		what, base, method, path string
		body                     io.Reader
		status                   int
		has                      string
	}{
		{"writes a key", door, "PUT", kv + "greeting", strings.NewReader("hello"), 200, ""},
		{"reads it", door, "GET", kv + "greeting", nil, 200, "hello"},
		{"writes an object", door, "PUT", media + "/notes/a%20b.txt", strings.NewReader("from a function"), 200, "notes/a b.txt"},
		{"reads it", door, "GET", media + "/notes/a%20b.txt", nil, 200, "from a function"},
		{"lists", door, "GET", media + "?prefix=notes/", nil, 200, "notes/a b.txt"},
		{"another object", door, "PUT", media + "/gone.txt", unsaid(5), 200, "gone.txt"},
		{"deletes it", door, "DELETE", media + "/gone.txt", nil, 204, ""},
		{"and it is gone", door, "GET", media + "/gone.txt", nil, 404, ""},
		{"more than the bucket holds", door, "PUT", media + "/big", bytes.NewReader(make([]byte, 2<<20)), 507, "quota_exceeded"},
		{"more than it holds, not saying how much", door, "PUT", media + "/big", unsaid(2 << 20), 507, "quota_exceeded"},
		{"a store it is not connected to", door, "GET", "/v1/data/kv/private/keys/a", nil, 403, "not_connected"},
		{"SQL while it is off", door, "POST", "/v1/data/sql/main-db", strings.NewReader(`{"query":"select 1"}`), 403, "dataapi.sql.enabled"},
		{"SQL of a database while it is off", door, "POST", "/v1/data/sql/orders", strings.NewReader(`{"query":"select 1"}`), 403, "dataapi.sql.enabled"},
		{"at the public address", h.srv.URL, "GET", kv + "greeting", nil, 403, "token_inside_only"},
		{"the rest of the API, at the public address", h.srv.URL, "GET", "/v1/projects", nil, 401, ""},
		{"the rest of the API, at its own", door, "GET", "/v1/projects", nil, 404, "not_found"},
	} {
		if code, body := asked(c.base, token, c.method, c.path, c.body); code != c.status && (c.status != 200 || code/100 != 2) || !strings.Contains(body, c.has) {
			t.Errorf("%s: %s %s: %d %s, want %d with %q", c.what, c.method, c.path, code, body, c.status, c.has)
		}
	}

	// An upload without a length that breaks off is no object, and leaves the one that was there.
	broken := func(length int64) {
		t.Helper()
		req, _ := http.NewRequest("PUT", door+media+"/notes/a%20b.txt", io.MultiReader(strings.NewReader("half of"), iotest.ErrReader(errors.New("the line broke"))))
		req.ContentLength = length
		req.Header.Set("Authorization", "Bearer "+token)
		run.passOn(req, id)
		if res, err := http.DefaultClient.Do(req); err == nil {
			_ = res.Body.Close()
			if res.StatusCode < 400 {
				t.Errorf("half an upload (length %d) is %d", length, res.StatusCode)
			}
		}
	}
	broken(-1)
	broken(100)
	time.Sleep(200 * time.Millisecond) // the server notices by itself
	if code, body := asked(door, token, "GET", media+"/notes/a%20b.txt", nil); code != 200 || body != "from a function" {
		t.Errorf("after uploads that broke off: %d %q", code, body)
	}

	res, raw := owner.raw("GET", "/v1/functions/"+id+"/connections", nil)
	var view struct {
		API         string
		Token       struct{ State, Reason string }
		Languages   []struct{ ID, Label string }
		Connections []struct {
			Name, Kind, Engine, State, Reason, URL string
			Access, Variables                      []string
			Snippets                               []struct{ Action, Language, Code string }
		}
	}
	if err := json.Unmarshal(raw, &view); err != nil || res.StatusCode != 200 {
		t.Fatalf("connections: %d %s", res.StatusCode, raw)
	}
	if strings.Contains(string(raw), "kdt_") || strings.Contains(string(raw), token) {
		t.Error("the connections have a token in them")
	}
	if view.API != "http://kild.internal" || view.Token.State != "ready" || len(view.Languages) != 4 || len(view.Connections) != 4 {
		t.Fatalf("connections: %s", raw)
	}
	for i, want := range []struct {
		name, state string
		snippets    int
	}{{"main-db", "sql_off", 8}, {"media", "ready", 12}, {"orders", "sql_off", 8}, {"sessions", "ready", 12}} {
		c := view.Connections[i]
		if c.Name != want.name || c.State != want.state || len(c.Snippets) != want.snippets || len(c.Access) != 2 || len(c.Variables) != 1 {
			t.Errorf("connection %d: %+v, want %+v", i, c, want)
		}
	}
	if !strings.Contains(view.Connections[0].Reason, "dataapi.sql.enabled") {
		t.Errorf("why SQL does not work: %q", view.Connections[0].Reason)
	}

	set(map[string]any{"SESSIONS": nil})
	if code, body := asked(door, token, "GET", kv+"greeting", nil); code != 403 || !strings.Contains(body, "not_connected") {
		t.Errorf("after the line is gone: %d %s", code, body)
	}
	other := h.user(owner, "ben@example.com", "user")
	if res, _ := other.raw("GET", "/v1/functions/"+id+"/connections", nil); res.StatusCode != 404 && res.StatusCode != 403 {
		t.Errorf("someone without access to the project: %d", res.StatusCode)
	}
}
