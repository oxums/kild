package functions

// Function tokens (token.go), through Kild's real data API as a function's
// runner reaches it. What is pinned:
//
//   - a function reaches what the canvas connects it to and nothing else; the refusal names the missing line (TestFunctionTokenScope)
//   - a reference to a store's read token gives reading only; a shared variable gives nothing
//   - a line that goes: refused at the next request, and an open one cut within functions.token.recheck (TestEdgeRemovedRevokes)
//   - the token is replaced at half its life, and at once when the runner or Kild started again; a development copy's too (TestTokenRenewal)
//   - a token in a log line, an error or a test's answer is masked before it is kept (TestTokenMasked)
//   - a fork's preview gets none, and what it holds opens nothing; not knowing counts as a fork (TestForkNoToken)
//   - a runner that cannot hand tokens over is told nothing, and a refused hand-over does not stop the deployment
//   - the address runners get serves the data API and nothing else, on loopback, and only to who shows the key
//   - a function's token in another function's request opens nothing
//   - one function whose token cannot be made does not stop the others'; a shorter functions.token.ttl counts at the next reconcile
//   - no manifest and no environment of a function has the token: runners write those to disk

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/dataapi"
	"github.com/lu2000luk/kild/core/domain"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

func (r *compRunner) SetDataApi(_ context.Context, req *connect.Request[functionv1.SetDataApiRequest]) (*connect.Response[functionv1.SetDataApiResponse], error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	*r.order = append(*r.order, "data api")
	if r.accessErr != nil {
		return nil, r.accessErr
	}
	if r.access == nil {
		r.access = map[string]*functionv1.DataAccess{}
	}
	r.address, r.doorKey = req.Msg.Address, req.Msg.Key
	for _, a := range req.Msg.Functions {
		r.access[a.FunctionId] = a
	}
	return connect.NewResponse(&functionv1.SetDataApiResponse{}), nil
}

func (r *compRunner) token(fid string) *functionv1.DataAccess {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.access[fid]
}

// dataWorld is a world whose environment has a store, a queue and a bucket
// beside the function, behind a real data API.
type dataWorld struct {
	*world
	mu   sync.Mutex
	doc  *domain.Document
	fork atomic.Int32 // 1: a fork; 2: it cannot be read
}

func newDataWorld(t *testing.T) *dataWorld {
	w := &dataWorld{world: newWorld(t)}
	w.r.caps.DataApi = true
	w.doc = domain.NewDocument()
	w.doc.Resources[fnID] = function(&Spec{})
	for id, k := range map[string]domain.ResourceKind{"res_kv": domain.KindKV, "res_q": domain.KindQueue, "res_b": domain.KindBucket, "res_secret": domain.KindKV} {
		w.doc.Resources[id] = &domain.Resource{Kind: k, Name: strings.TrimPrefix(id, "res_")}
	}
	key := func(env string) dataapi.Key {
		return dataapi.EnvKey(dataapi.Key{ID: "r1", Secret: []byte("0123456789abcdef0123456789abcdef")}, env)
	}
	lookup := func(_ context.Context, id string) (dataapi.Resource, error) {
		w.mu.Lock()
		defer w.mu.Unlock()
		r := w.doc.Resources[id]
		if r == nil {
			return dataapi.Resource{}, dataapi.ErrUnknown
		}
		return dataapi.Resource{ID: id, Env: w.env.ID, Project: w.proj.ID, Kind: r.Kind, Name: r.Name}, nil
	}
	api := dataapi.New(dataapi.Options{Config: w.cfg, Log: slog.New(slog.DiscardHandler), Lookup: lookup,
		Keys: func(_ context.Context, env string) ([]dataapi.Key, error) { return []dataapi.Key{key(env)}, nil },
		Grant: func(ctx context.Context, fn dataapi.Resource, ref string) (dataapi.Resource, []string, error) {
			id, verbs, err := w.s.Grant(ctx, fn.Env, fn.ID, ref)
			if err != nil {
				return dataapi.Resource{}, nil, err
			}
			res, err := lookup(ctx, id)
			return res, verbs, err
		},
		Recheck: func() time.Duration { return 20 * time.Millisecond },
	})
	answer := func(rw http.ResponseWriter, _ *http.Request, res dataapi.Resource) { _, _ = io.WriteString(rw, res.ID) }
	api.Handle("kv", http.MethodGet, "keys/{key...}", dataapi.VerbRead, answer)
	api.Handle("kv", http.MethodPut, "keys/{key...}", dataapi.VerbWrite, answer)
	api.Handle("kv", http.MethodGet, "watch", dataapi.VerbRead, func(rw http.ResponseWriter, r *http.Request, _ dataapi.Resource) {
		_, _ = io.WriteString(rw, "open\n")
		_ = http.NewResponseController(rw).Flush()
		<-r.Context().Done()
		if no := dataapi.Refused(r.Context()); no != nil {
			_, _ = io.WriteString(rw, no.Code)
		}
	})
	api.Handle("queues", http.MethodPost, "messages", dataapi.VerbPublish, answer)
	api.Handle("queues", http.MethodPost, "pull", dataapi.VerbConsume, answer)
	w.s.Data = &DataAPI{Handler: api, Origin: func(string) string { return "https://kild.example" },
		Mint: func(env, fid string, until time.Time) (string, error) {
			return dataapi.MintFunction(key(env), fid, until), nil
		},
		Head: func(context.Context, string) (*domain.Document, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			d := *w.doc
			return &d, nil
		},
		Fork: func(context.Context, string) (bool, error) {
			if w.fork.Load() == 2 {
				return false, errors.New("the store is locked")
			}
			return w.fork.Load() == 1, nil
		}}
	t.Cleanup(w.s.closeDoor)
	return w
}

// connect sets the function's variables: the lines on the canvas.
func (w *dataWorld) connect(vars map[string]string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	fn := *w.doc.Resources[fnID]
	fn.Variables = map[string]domain.Variable{}
	for k, v := range vars {
		fn.Variables[k] = domain.Variable{Value: v}
	}
	d := *w.doc
	d.Resources = map[string]*domain.Resource{}
	for id, r := range w.doc.Resources {
		d.Resources[id] = r
	}
	d.Resources[fnID] = &fn
	w.doc = &d
}

// deploy puts one version of the function on the runner.
func (w *dataWorld) deploy() {
	w.Helper()
	w.put(w.deployment(function(&Spec{Artifact: w.upload(fnID, "app")}), domain.DeployActive))
}

// ask is what the function's runner passes on, with the token it was given.
func (w *dataWorld) ask(method, path string) (int, string) {
	w.Helper()
	a := w.r.token(fnID)
	return w.askWith(a.GetToken(), method, path)
}

// passOn is what the runner adds to a request of function id.
func (w *dataWorld) passOn(req *http.Request, id, token string) {
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set(doorHeader, w.r.doorKey)
	req.Header.Set(functionHeader, id)
}

func (w *dataWorld) askWith(token, method, path string) (int, string) {
	w.Helper()
	req, err := http.NewRequest(method, "http://"+w.r.address+path, nil)
	if err != nil {
		w.Fatal(err)
	}
	w.passOn(req, fnID, token)
	return w.send(req)
}

func (w *dataWorld) send(req *http.Request) (int, string) {
	w.Helper()
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		w.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func TestFunctionTokenScope(t *testing.T) {
	w := newDataWorld(t)
	w.connect(map[string]string{"KV": "${{ kv.KV_TOKEN }}", "JOBS": "${{ q.QUEUE_PUBLISH_TOKEN }}"})
	w.deploy()
	if got := w.order[len(w.order)-2:]; got[0] != "data api" || !strings.HasPrefix(got[1], "deploy ") {
		t.Errorf("order %v: the token has to be there before the function runs", w.order)
	}
	a := w.r.token(fnID)
	if host, _, err := net.SplitHostPort(w.r.address); err != nil || !net.ParseIP(host).IsLoopback() || a.Origin != "https://kild.example" {
		t.Errorf("address %q, origin %q", w.r.address, a.Origin)
	}
	for _, m := range w.r.deploys {
		if raw := m.String(); strings.Contains(raw, "kdt_") || strings.Contains(raw, a.Token) {
			t.Errorf("the manifest has the token, and runners write manifests to disk: %s", raw)
		}
	}
	for _, c := range []struct {
		method, path string
		status       int
		has          string
	}{
		{"GET", "/v1/data/kv/kv/keys/a", 200, "res_kv"},
		{"PUT", "/v1/data/kv/KV/keys/a", 200, "res_kv"}, // names are the same in any case
		{"GET", "/v1/data/kv/res_kv/keys/a", 200, "res_kv"},
		{"POST", "/v1/data/queues/q/messages", 200, "res_q"},
		{"POST", "/v1/data/queues/q/pull", 403, "fn may not consume here"}, // the variable is the publish token
		{"GET", "/v1/data/kv/secret/keys/a", 403, "fn is not connected to secret"},
		{"GET", "/v1/data/kv/res_secret/keys/a", 403, "Draw a line from fn to it on the canvas"},
		{"GET", "/v1/data/kv/res_b/keys/a", 403, "not_connected"},
		{"GET", "/v1/projects", 404, "not_found"}, // the door is the data API and nothing else
		{"GET", "/healthz", 404, "not_found"},
		{"GET", "/", 404, "not_found"},
	} {
		if code, body := w.ask(c.method, c.path); code != c.status || !strings.Contains(body, c.has) {
			t.Errorf("%s %s: %d %s, want %d with %q", c.method, c.path, code, body, c.status, c.has)
		}
	}

	// Who asks is the runner's word, and the key is the proof of it.
	for _, c := range []struct{ key, id, code string }{
		{"", fnID, "only_runners"},
		{w.r.doorKey[1:], fnID, "only_runners"},
		{w.r.doorKey, "", "only_runners"},
		{w.r.doorKey, "res_other", "token_other_function"},
		{w.r.doorKey, fnID + devSuffix, ""}, // the development copy is the function
	} {
		req, _ := http.NewRequest("GET", "http://"+w.r.address+"/v1/data/kv/kv/keys/a", nil)
		w.passOn(req, c.id, a.Token)
		req.Header.Set(doorHeader, c.key)
		if code, body := w.send(req); c.code == "" && code != 200 || c.code != "" && (code != 403 || !strings.Contains(body, `"`+c.code+`"`)) || strings.Contains(body, w.r.doorKey) {
			t.Errorf("key %q, function %q: %d %s, want %s", c.key, c.id, code, body, c.code)
		}
	}

	// A new line works without a deployment; the read token's gives reading only.
	w.connect(map[string]string{"KV": "${{ secret.KV_READ_TOKEN }}"})
	if code, _ := w.ask("GET", "/v1/data/kv/secret/keys/a"); code != 200 {
		t.Errorf("a new line: %d", code)
	}
	if code, _ := w.ask("PUT", "/v1/data/kv/secret/keys/a"); code != 403 {
		t.Errorf("writing with the read token's line: %d", code)
	}

	// What draws no line gives nothing: a shared variable, and a plain id in a text.
	w.mu.Lock()
	w.doc.SharedVariables = map[string]domain.Variable{"KV": {Value: "${{ kv.KV_TOKEN }}"}}
	w.mu.Unlock()
	w.connect(map[string]string{"KV": "${{ shared.KV }}", "TEXT": "res_kv kv"})
	if code, _ := w.ask("GET", "/v1/data/kv/kv/keys/a"); code != 403 {
		t.Errorf("through a shared variable: %d", code)
	}
}

func TestEdgeRemovedRevokes(t *testing.T) {
	w := newDataWorld(t)
	w.connect(map[string]string{"KV": "${{ kv.KV_TOKEN }}"})
	w.deploy()
	req, _ := http.NewRequest("GET", "http://"+w.r.address+"/v1/data/kv/kv/watch", nil)
	w.passOn(req, fnID, w.r.token(fnID).Token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	first := make([]byte, 5)
	if _, err := io.ReadFull(res.Body, first); err != nil {
		t.Fatal(err)
	}
	w.connect(nil)
	since := time.Now()
	if code, body := w.ask("GET", "/v1/data/kv/kv/keys/a"); code != 403 || !strings.Contains(body, "not_connected") {
		t.Errorf("the next request: %d %s", code, body)
	}
	rest, _ := io.ReadAll(res.Body)
	if string(rest) != "not_connected" || time.Since(since) > 5*time.Second {
		t.Errorf("the open request ended with %q after %v", rest, time.Since(since))
	}
}

func TestTokenRenewal(t *testing.T) {
	w := newDataWorld(t)
	w.connect(map[string]string{"KV": "${{ kv.KV_TOKEN }}"})
	w.deploy()
	first := w.r.token(fnID)
	if left := time.Until(time.UnixMilli(first.EndsAtMs)); left > 15*time.Minute || left < 14*time.Minute {
		t.Errorf("a new token is good for %v, want functions.token.ttl", left)
	}
	w.reconcile()
	if w.r.token(fnID) != first {
		t.Error("a fresh token was replaced")
	}
	// Past half its life.
	w.r.mu.Lock()
	w.r.access[fnID] = &functionv1.DataAccess{FunctionId: fnID, Token: first.Token, EndsAtMs: time.Now().Add(7 * time.Minute).UnixMilli()}
	w.r.mu.Unlock()
	w.reconcile()
	second := w.r.token(fnID)
	if left := time.Until(time.UnixMilli(second.EndsAtMs)); left < 14*time.Minute {
		t.Errorf("a token at half its life was not replaced: %v left", left)
	}
	if code, _ := w.ask("GET", "/v1/data/kv/kv/keys/a"); code != 200 {
		t.Errorf("the new token: %d", code)
	}
	// A shorter life counts for what is out there too.
	mustSet(t, w.cfg, SetTokenTTL.Key, 60_000)
	w.reconcile()
	if left := time.Until(time.UnixMilli(w.r.token(fnID).EndsAtMs)); left > time.Minute {
		t.Errorf("after functions.token.ttl went to a minute, a token is good for %v", left)
	}
	mustSet(t, w.cfg, SetTokenTTL.Key, 900_000)
	// The runner lost it.
	w.r.mu.Lock()
	clear(w.r.access)
	w.r.mu.Unlock()
	w.reconcile()
	if w.r.token(fnID) == nil {
		t.Error("a runner that started again got no token")
	}
	// Kild started again: another port, and the runner has the old one.
	old := w.r.address
	w.s.closeDoor()
	w.reconcile()
	if w.r.address == old {
		t.Error("the runner still has the old address")
	}
	if code, _ := w.ask("GET", "/v1/data/kv/kv/keys/a"); code != 200 {
		t.Errorf("at the new address: %d", code)
	}
	if p := w.s.tokenPause(); p > 4*time.Minute {
		t.Errorf("the reconciler rests %v, so a token could end before it is replaced", p)
	}
}

func TestTokenMasked(t *testing.T) {
	w := newDataWorld(t)
	w.deploy()
	tok := w.r.token(fnID).Token
	var mu sync.Mutex
	var kept []string
	w.s.Logs = func(_, _, _ string, lines ...string) {
		mu.Lock()
		defer mu.Unlock()
		kept = append(kept, lines...)
	}
	w.r.invoke = func(_ context.Context, req *functionv1.InvokeRequest) (*functionv1.InvokeResponse, error) {
		lines := []*functionv1.LogLine{{Text: "env: KILD_TOKEN=" + tok + " done", Attrs: map[string]string{"auth": "Bearer " + tok}}}
		w.r.mu.Lock()
		w.r.logs[req.InvocationId] = lines
		w.r.mu.Unlock()
		return &functionv1.InvokeResponse{Status: 500, Body: []byte(`{"token":"` + tok + `"}`), Error: "panicked at " + tok, Logs: lines,
			Headers: []*functionv1.Header{{Name: "x-token", Value: tok}}}, nil
	}
	res, err := w.s.Invoke(w.ctx, w.env.ID, fnID, Request{Method: "GET", Path: "/", Trigger: TriggerTest})
	if err != nil {
		t.Fatal(err)
	}
	if string(res.Body) != `{"token":"kdt_***"}` || res.Header.Get("x-token") != "kdt_***" || res.Error != "panicked at kdt_***" || strings.Contains(strings.Join(res.Logs, ""), tok) {
		t.Errorf("a test's answer: %s %v %q %v", res.Body, res.Header, res.Error, res.Logs)
	}
	c, err := w.s.Client("f/test")
	if err != nil {
		t.Fatal(err)
	}
	logs, err := c.Logs(w.ctx, connect.NewRequest(&functionv1.LogsRequest{InvocationId: lastInvocation(w.r)}))
	if err != nil || len(logs.Msg.Lines) != 1 || logs.Msg.Lines[0].Text != "env: KILD_TOKEN=kdt_*** done" || logs.Msg.Lines[0].Attrs["auth"] != "Bearer kdt_***" {
		t.Errorf("the runner's log lines: %v %v", logs, err)
	}
	mu.Lock()
	defer mu.Unlock()
	all := strings.Join(kept, "\n")
	if strings.Contains(all, tok) || !strings.Contains(all, "kdt_***") {
		t.Errorf("kept lines: %s", all)
	}
}

func lastInvocation(r *compRunner) (id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k := range r.logs {
		id = k
	}
	return id
}

func TestForkNoToken(t *testing.T) {
	w := newDataWorld(t)
	w.connect(map[string]string{"KV": "${{ kv.KV_TOKEN }}"})
	w.deploy()
	tok := w.r.token(fnID).Token // from before anyone knew: the worst case
	mustSet(t, w.cfg, SetTokenRecheck.Key, 1000)
	for _, how := range []int32{1, 2} { // a fork; not known
		w.fork.Store(how)
		w.s.forks.Clear()
		if code, body := w.askWith(tok, "GET", "/v1/data/kv/kv/keys/a"); code < 400 {
			t.Errorf("fork state %d: %d %s", how, code, body)
		}
	}
	w.fork.Store(1)
	w.s.forks.Clear()
	w.deploy()
	if a := w.r.token(fnID); a == nil || a.Token != "" || a.EndsAtMs != 0 || a.Origin != "" {
		t.Errorf("a fork's function got %v, want the old token taken away", a)
	}
	w.r.mu.Lock()
	clear(w.r.access)
	n := len(w.order)
	w.r.mu.Unlock()
	w.reconcile()
	if strings.Contains(strings.Join(w.order[n:], " "), "data api") {
		t.Errorf("a fork without a token is sent one at each reconcile: %v", w.order[n:])
	}
	if state, why := w.s.TokenState(w.ctx, w.env.ID, "f/test"); state != "fork" || !strings.Contains(why, "forks") {
		t.Errorf("state %q %q", state, why)
	}
}

func TestTokenHandOver(t *testing.T) {
	w := newDataWorld(t)
	w.r.accessErr = connect.NewError(connect.CodeInternal, errors.New("no memory for kdt_abc.def"))
	w.deploy() // goes on without one
	if w.r.has(fnID) == nil || w.r.token(fnID) != nil {
		t.Error("a hand-over that failed stopped the deployment, or did not fail")
	}
	w.r.accessErr = nil
	w.reconcile()
	if w.r.token(fnID) == nil {
		t.Error("the reconciler did not try again")
	}

	w = newDataWorld(t)
	w.r.caps.DataApi = false
	w.deploy()
	w.reconcile()
	if strings.Contains(strings.Join(w.order, " "), "data api") {
		t.Error("a runner without data_api was called")
	}
	if state, why := w.s.TokenState(w.ctx, w.env.ID, "f/test"); state != "unsupported" || !strings.Contains(why, "variables") {
		t.Errorf("state %q %q", state, why)
	}
}

// TestTokenOthersGoOn: a function whose token cannot be made keeps what it has,
// and the others on its runner get theirs.
func TestTokenOthersGoOn(t *testing.T) {
	w := newDataWorld(t)
	w.deploy()
	mint := w.s.Data.Mint
	w.s.Data.Mint = func(env, fid string, until time.Time) (string, error) {
		if fid == "res_bad" {
			return "", errors.New("no key for the environment")
		}
		return mint(env, fid, until)
	}
	w.r.mu.Lock()
	clear(w.r.access)
	w.r.mu.Unlock()
	if err := w.s.giveTokens(w.ctx, "f/test", tokenFor{"res_bad", w.env.ID, w.proj.ID}, tokenFor{fnID, w.env.ID, w.proj.ID}); err != nil {
		t.Fatal(err)
	}
	if w.r.token("res_bad") != nil || w.r.token(fnID).GetToken() == "" {
		t.Errorf("handed over: %v", w.r.access)
	}
}

func TestSnippets(t *testing.T) {
	for _, c := range []struct {
		kind   domain.ResourceKind
		engine string
		verbs  []string
		n      int // actions
		path   string
	}{
		{domain.KindKV, "", []string{dataapi.VerbRead, dataapi.VerbWrite}, 3, "/v1/data/kv/my%20data/keys"},
		{domain.KindKV, "", []string{dataapi.VerbRead}, 2, "/v1/data/kv/my%20data/keys"},
		{domain.KindQueue, "", []string{dataapi.VerbPublish}, 1, "/v1/data/queues/my%20data/messages"},
		{domain.KindBucket, "", []string{dataapi.VerbRead, dataapi.VerbWrite}, 3, "/v1/data/buckets/my%20data/objects"},
		{domain.KindService, "postgres", []string{dataapi.VerbRead, dataapi.VerbWrite}, 2, "/v1/data/sql/my%20data"},
		{domain.KindService, "mysql", []string{dataapi.VerbRead, dataapi.VerbWrite}, 2, "/v1/data/sql/my%20data"},
		{domain.KindService, "redis", []string{dataapi.VerbRead, dataapi.VerbWrite}, 0, ""},
	} {
		got, err := Snippets(Connection{ID: "res_x", Resource: &domain.Resource{Kind: c.kind, Name: "my data"}, Verbs: c.verbs}, c.engine)
		if err != nil || len(got) != c.n*len(SnippetLanguages) {
			t.Errorf("%s %s: %d snippets %v, want %d in %d languages", c.kind, c.engine, len(got), err, c.n, len(SnippetLanguages))
		}
		for _, s := range got {
			if !strings.Contains(s.Code, c.path) || !strings.Contains(s.Code, "KILD_TOKEN") || strings.Contains(s.Code, "<no value>") || strings.Contains(s.Code, "{{") {
				t.Errorf("%s %s:\n%s", s.Language, s.Action, s.Code)
			}
		}
	}
}
