package api_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/component/index"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/events"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store/sqlite"
	livev1 "github.com/lu2000luk/kild/gen/kild/live/v1"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	_ "github.com/lu2000luk/kild/plugins/buildcache/fake"
	_ "github.com/lu2000luk/kild/plugins/builder/fake"
	_ "github.com/lu2000luk/kild/plugins/container/fake" // c/fake for the component tests
	_ "github.com/lu2000luk/kild/plugins/ingress/fake"
	_ "github.com/lu2000luk/kild/plugins/network/fake"
	_ "github.com/lu2000luk/kild/plugins/source/fake"
	_ "github.com/lu2000luk/kild/plugins/volume/fake"
)

type harness struct {
	t    *testing.T
	srv  *httptest.Server
	api  *api.Server
	cfg  *config.Resolver
	host *component.Host
	st   *sqlite.Store
	dir  string
	keys *secrets.Keyring
}

func newHarness(t *testing.T, opts ...func(*api.Options)) *harness {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	dir := t.TempDir()
	master, _, _, err := secrets.LoadMasterKey(dir, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	keys, err := secrets.New(master)
	if err != nil {
		t.Fatal(err)
	}
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "k.db"), Secrets: keys})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.NewResolver(st.ConfigStore(), nil)
	inst := config.Ref{Scope: config.ScopeInstance}
	for k, v := range map[string]any{
		"auth.argon2.memory": 8 * 1024, "auth.argon2.time": 1,
		"deploy.health.poll_interval": 50, "deploy.cutover.settle": 0, "deploy.stop.grace": 100, "deploy.supervise.interval": 100,
		"live.flush.interval": 5, "jobs.poll.interval": 50,
		"component.supervisor.backoff.base": 20, "component.supervisor.backoff.max": 200,
		"telemetry.otlp.grpc_listen": "127.0.0.1:0", "telemetry.otlp.http_listen": "127.0.0.1:0", // never :4317/:4318 in tests
		"ai.prices.url": "", // never fetch models.dev in tests
	} {
		if err := cfg.Set(inst, k, v, ""); err != nil {
			t.Fatal(k, err)
		}
	}
	bus, err := events.New(ctx, st, cfg)
	if err != nil {
		t.Fatal(err)
	}
	runner := jobs.New(st, cfg)
	host := component.New(component.Options{Store: api.ComponentStore{St: st}, Config: cfg, StateDir: filepath.Join(dir, "components"),
		Logger: slog.New(slog.DiscardHandler), Pins: index.Pins(api.IndexRecords{Store: st})})
	host.RegisterBuiltins()
	o := api.Options{Store: st, Config: cfg, Bus: bus, Jobs: runner, Host: host, Version: "test", Logger: slog.New(slog.DiscardHandler),
		Keys: keys, DataDir: dir}
	for _, f := range opts {
		f(&o)
	}
	srv, err := api.New(o)
	if err != nil {
		t.Fatal(err)
	}
	runner.Start(ctx)
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	srv.Start(ctx)
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer scancel()
		_ = srv.Shutdown(sctx)
		hs.Close()
		_ = runner.Stop(sctx)
		_ = host.Close(sctx)
		cancel()
		bus.Close()
		_ = st.Close()
	})
	return &harness{t: t, srv: hs, api: srv, cfg: cfg, host: host, st: st, dir: dir, keys: keys}
}

// fakes starts a quick fake component of every kind a deployment needs, each
// the default of its kind, as kild dev does. Tests that deploy call it. The kinds in but get none.
func (h *harness) fakes(but ...string) {
	h.t.Helper()
	ctx := store.WithActor(context.Background(), "system")
	var ids []string
	for _, f := range []struct{ id, cfg string }{
		{"c/fake", `{"pullSeconds":0.01,"startSeconds":0.05,"stopSeconds":0.01,"healthSeconds":0.2,"logLinesPerMinute":0,"tickMillis":20}`},
		{"b/fake", `{"stepSeconds":0.01,"linesPerStep":1}`},
		{"bc/fake", ``}, {"net/fake", ``}, {"n/fake", `{"certSeconds":0,"accessLogsPerMinute":0}`}, {"g/fake", ``}, {"v/fake", ``},
	} {
		kind, _, _ := strings.Cut(f.id, "/")
		if slices.Contains(but, kind) {
			continue
		}
		var raw json.RawMessage
		if f.cfg != "" {
			raw = json.RawMessage(f.cfg)
		}
		snap, err := h.host.Create(ctx, component.CreateRequest{ID: domain.NewID(domain.PrefixComponent), Component: f.id, Name: f.id, Config: raw})
		if err != nil {
			h.t.Fatal(f.id, err)
		}
		if err := h.st.SetDefaultComponentInstance(ctx, kind, snap.ID); err != nil {
			h.t.Fatal(f.id, err)
		}
		ids = append(ids, snap.ID)
	}
	// They start in the background; calls fail as unavailable until each serves
	// (slow runners, e.g. Windows CI, took longer than the first test request).
	deadline := time.Now().Add(20 * time.Second)
	for _, id := range ids {
		for {
			s, err := h.host.Get(id)
			if err == nil && s.State == component.StateServing {
				break
			}
			if time.Now().After(deadline) {
				h.t.Fatalf("fake component %s not serving: %+v %v", id, s, err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// client is one browser: a cookie jar against the test server.
type client struct {
	h   *harness
	hc  *http.Client
	hdr http.Header
}

func (h *harness) client() *client {
	jar, _ := cookiejar.New(nil)
	return &client{h: h, hc: &http.Client{Jar: jar, Timeout: 20 * time.Second}, hdr: http.Header{}}
}

// do sends a JSON request and decodes the answer into out (if non-nil). Extra headers as "Name: value".
func (c *client) do(method, path string, body, out any, headers ...string) *http.Response {
	c.h.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.h.srv.URL+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range c.hdr {
		req.Header[k] = v
	}
	for _, h := range headers {
		k, v, _ := strings.Cut(h, ":")
		req.Header.Set(strings.TrimSpace(k), strings.TrimSpace(v))
	}
	if host := req.Header.Get("Host"); host != "" { // as a proxy passes it on; the client keeps its cookies for the server's address
		req.Host = host
		for _, k := range c.hc.Jar.Cookies(req.URL) {
			req.AddCookie(k)
		}
	}
	res, err := c.hc.Do(req)
	if err != nil {
		c.h.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, _ := io.ReadAll(res.Body)
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			c.h.t.Fatalf("%s %s: decode %s: %v", method, path, raw, err)
		}
	}
	res.Body = io.NopCloser(bytes.NewReader(raw))
	return res
}

func (c *client) ok(method, path string, body, out any, headers ...string) {
	c.h.t.Helper()
	res := c.do(method, path, body, out, headers...)
	if res.StatusCode >= 300 {
		raw, _ := io.ReadAll(res.Body)
		c.h.t.Fatalf("%s %s: %d %s", method, path, res.StatusCode, raw)
	}
}

type problem struct {
	Status    int    `json:"status"`
	Code      string `json:"code"`
	Title     string `json:"title"`
	Detail    string `json:"detail"`
	Conflicts []struct {
		ResourceID string `json:"resourceId"`
		Path       string `json:"path"`
	} `json:"conflicts"`
}

func (c *client) fails(want int, code, method, path string, body any, headers ...string) problem {
	c.h.t.Helper()
	var p problem
	res := c.do(method, path, body, &p, headers...)
	if res.StatusCode != want || (code != "" && p.Code != code) {
		raw, _ := io.ReadAll(res.Body)
		c.h.t.Fatalf("%s %s: got %d %s, want %d %s", method, path, res.StatusCode, raw, want, code)
	}
	if ct := res.Header.Get("Content-Type"); !strings.Contains(ct, "problem+json") {
		c.h.t.Fatalf("%s %s: content type %q", method, path, ct)
	}
	return p
}

// setupOwner redeems the setup token and returns the signed-in owner.
func (h *harness) setupOwner() *client {
	h.t.Helper()
	tok, err := h.api.Auth.EnsureSetupToken(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	c := h.client()
	var st struct{ SetupComplete bool }
	c.ok("GET", "/v1/setup", nil, &st)
	if st.SetupComplete {
		h.t.Fatal("setup already complete")
	}
	typo := tok[:len(tok)-1] + "x"
	if typo == tok {
		typo = tok[:len(tok)-1] + "y"
	}
	for token, want := range map[string]bool{tok: true, typo: false, "nonsense": false} {
		var chk struct{ Valid bool }
		c.ok("POST", "/v1/setup/check", map[string]string{"token": token}, &chk)
		if chk.Valid != want {
			h.t.Fatalf("setup check %q = %v, want %v", token, chk.Valid, want)
		}
	}
	var sess struct {
		User struct{ ID, Role string }
	}
	c.ok("POST", "/v1/setup", map[string]string{"token": tok, "name": "Ada", "email": "ada@example.com", "password": "correct horse battery"}, &sess)
	if sess.User.Role != "owner" {
		h.t.Fatalf("setup role %q", sess.User.Role)
	}
	var done struct{ Valid bool }
	if c.ok("POST", "/v1/setup/check", map[string]string{"token": tok}, &done); done.Valid {
		h.t.Fatal("setup token still valid after setup")
	}
	return c
}

// user creates a local account (as owner) and returns it signed in.
func (h *harness) user(owner *client, email, role string) *client {
	h.t.Helper()
	owner.ok("POST", "/v1/users", map[string]string{"email": email, "password": "correct horse battery", "role": role}, nil)
	c := h.client()
	c.ok("POST", "/v1/session", map[string]string{"email": email, "password": "correct horse battery"}, nil)
	return c
}

type created struct {
	Project     struct{ ID, WorkspaceID string }
	Environment struct{ ID string }
}

func (c *client) project(name string) created {
	var out created
	c.ok("POST", "/v1/projects", map[string]any{"name": name}, &out)
	return out
}

type changeset struct {
	ID      string
	Changes []struct {
		ID, ResourceID, Op, Path, Summary string
	}
}

func (c *client) stageService(envID, name string) (string, changeset) {
	var cs changeset
	c.ok("POST", "/v1/environments/"+envID+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{
		"name": name, "kind": "service", "source": map[string]string{"image": "nginx:1"}, "config": map[string]any{"healthcheckPath": "/health"}, "position": map[string]float64{"x": 10, "y": 20}}}, &cs)
	for _, ch := range cs.Changes {
		if ch.Op == "create" && strings.Contains(ch.Summary, name) {
			return ch.ResourceID, cs
		}
	}
	c.h.t.Fatalf("no create change in %+v", cs)
	return "", cs
}

// ---- live socket helpers ----

type socket struct {
	t    *testing.T
	conn *websocket.Conn
}

func (c *client) dial() *socket {
	c.h.t.Helper()
	u, _ := url.Parse(c.h.srv.URL)
	hdr := http.Header{}
	for _, ck := range c.hc.Jar.Cookies(u) {
		hdr.Add("Cookie", ck.Name+"="+ck.Value)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(c.h.srv.URL, "http")+"/v1/live", &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		c.h.t.Fatal(err)
	}
	s := &socket{t: c.h.t, conn: conn}
	c.h.t.Cleanup(func() { _ = conn.CloseNow() })
	if f := s.read(); f.GetHello() == nil {
		c.h.t.Fatalf("first frame %v", f)
	}
	return s
}

func (s *socket) send(f *livev1.ClientFrame) {
	s.t.Helper()
	b, _ := proto.Marshal(f)
	if err := s.conn.Write(context.Background(), websocket.MessageBinary, b); err != nil {
		s.t.Fatal(err)
	}
}

func (s *socket) read() *livev1.ServerFrame {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, b, err := s.conn.Read(ctx)
	if err != nil {
		s.t.Fatal(err)
	}
	var f livev1.ServerFrame
	if err := proto.Unmarshal(b, &f); err != nil {
		s.t.Fatal(err)
	}
	return &f
}

func (s *socket) subscribe(topics ...string) *livev1.Ack {
	s.t.Helper()
	s.send(&livev1.ClientFrame{Ref: 7, Msg: &livev1.ClientFrame_Subscribe{Subscribe: &livev1.Subscribe{Topics: topics}}})
	for {
		if a := s.read().GetAck(); a != nil && a.Ref == 7 {
			return a
		}
	}
}

// ---- tests ----

// TestP0ExitFlow: setup token → owner → project → fake service via changeset
// → apply → deployment reaches Active → status events arrive over the socket.
func TestP0ExitFlow(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("shop")

	ws := owner.dial()
	if ack := ws.subscribe("env."+p.Environment.ID, "user"); !ack.Ok || len(ack.Denied) > 0 {
		t.Fatalf("ack %v", ack)
	}
	resID, _ := owner.stageService(p.Environment.ID, "Web app")
	// The caller's own draft shows in place on the canvas (staged adds included).
	var staged struct{ Resources []struct{ ID string } }
	owner.ok("GET", "/v1/environments/"+p.Environment.ID+"/view", nil, &staged)
	if len(staged.Resources) != 1 || staged.Resources[0].ID != resID {
		t.Fatalf("view with a staged add: %+v", staged)
	}

	var applied struct {
		Revision    int64
		Deployments []struct{ ID, ResourceID, State string }
	}
	owner.ok("POST", "/v1/environments/"+p.Environment.ID+"/changeset/apply", map[string]any{"message": "Add web", "deploy": true}, &applied)
	if applied.Revision != 2 || len(applied.Deployments) != 1 || applied.Deployments[0].ResourceID != resID {
		t.Fatalf("apply: %+v", applied)
	}

	var states []string
	created := false
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		f := ws.read()
		for _, ev := range f.GetBatch().GetEvents() {
			if ev.Kind == "resource.created" && ev.Id == resID {
				created = true
			}
			if st := ev.GetStatus(); st != nil && st.ResourceId == resID {
				states = append(states, st.State)
			}
		}
		if n := len(states); n > 0 && states[n-1] == "active" {
			break
		}
	}
	if !created || len(states) == 0 || states[0] != "queued" || states[len(states)-1] != "active" {
		t.Fatalf("created=%v states=%v", created, states)
	}

	var deps []struct{ State, Title string }
	owner.ok("GET", "/v1/resources/"+resID+"/deployments", nil, &deps)
	if len(deps) != 1 || deps[0].State != "active" || deps[0].Title != "Add web" {
		t.Fatalf("deployments %+v", deps)
	}
	var view struct {
		Resources []struct {
			ID, Hostname, InternalHost string
			Status                     *struct{ State string }
		}
		Changeset *changeset
	}
	owner.ok("GET", "/v1/environments/"+p.Environment.ID+"/view", nil, &view)
	if len(view.Resources) != 1 || view.Resources[0].Hostname != "web-app" || view.Resources[0].Status.State != "active" || view.Changeset != nil {
		t.Fatalf("view %+v", view)
	}
	var logs []struct{ Text string }
	owner.ok("GET", "/v1/resources/"+resID+"/logs", nil, &logs)
	if len(logs) == 0 {
		t.Fatal("no deploy logs")
	}
}

// A revision announces the whole environment: the dashboard replaces its copy with the event's JSON.
func TestRevisionEventCarriesTheEnvironment(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("revs")
	owner.stageService(p.Environment.ID, "api")
	owner.ok("POST", "/v1/environments/"+p.Environment.ID+"/changeset/apply", map[string]any{"deploy": false}, nil)
	evs, err := h.st.EventsAfter(context.Background(), 0, []string{domain.TopicEnv(p.Environment.ID)}, 0)
	if err != nil {
		t.Fatal(err)
	}
	var env *domain.Environment
	for _, ev := range evs {
		if ev.Kind == "environment.updated" {
			env = &domain.Environment{}
			if err := json.Unmarshal(ev.Payload, env); err != nil {
				t.Fatal(err)
			}
		}
	}
	if env == nil || env.ID != p.Environment.ID || env.ProjectID != p.Project.ID || env.Name == "" || env.HeadRevision == 0 {
		t.Fatalf("environment.updated carried %+v", env)
	}
}

// Config schemas travel once per kind in the view, never per resource (D87): a
// schema is ~29 KB, and per resource it overflowed the live socket's frames.
func TestLiveResourceEventsStaySmall(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("small")
	envID := p.Environment.ID
	owner.stageService(envID, "api")
	owner.ok("POST", "/v1/environments/"+envID+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{"name": "db", "kind": "database"}}, nil)
	owner.ok("POST", "/v1/environments/"+envID+"/changeset/apply", map[string]any{"deploy": false}, nil)
	evs, err := h.st.EventsAfter(context.Background(), 0, []string{domain.TopicEnv(envID)}, 0)
	if err != nil {
		t.Fatal(err)
	}
	total, seen := 0, map[string]bool{}
	for _, ev := range evs {
		if !strings.HasPrefix(ev.Kind, "resource.") && ev.Kind != "changeset.updated" {
			continue
		}
		seen[ev.Kind] = true
		total += len(ev.Payload)
		t.Logf("%s %s: %d bytes", ev.Kind, ev.SubjectID, len(ev.Payload))
		if len(ev.Payload) > 8<<10 || strings.Contains(string(ev.Payload), `"configSchema"`) {
			t.Errorf("%s is %d bytes (configSchema in it: %v); resources must not carry their kind's schema", ev.Kind, len(ev.Payload), strings.Contains(string(ev.Payload), `"configSchema"`))
		}
	}
	if !seen["resource.created"] || !seen["changeset.updated"] || total > 24<<10 {
		t.Fatalf("events %v, %d bytes in all", seen, total)
	}
	var view struct {
		Resources     []map[string]json.RawMessage
		ConfigSchemas map[string]json.RawMessage
	}
	owner.ok("GET", "/v1/environments/"+envID+"/view", nil, &view)
	if len(view.ConfigSchemas) != 2 || len(view.ConfigSchemas["service"]) == 0 || len(view.ConfigSchemas["database"]) == 0 {
		t.Fatalf("configSchemas has %d kinds", len(view.ConfigSchemas))
	}
	for _, r := range view.Resources {
		if r["configSchema"] != nil {
			t.Fatal("a view resource carries configSchema")
		}
	}
}

func TestApplyConflictAndPreconditions(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	other := h.user(owner, "bob@example.com", "admin")
	p := owner.project("conflicts")
	env := "/v1/environments/" + p.Environment.ID
	resID, _ := owner.stageService(p.Environment.ID, "api")
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil)

	// Both stage a rename of the same field; Bob applies first.
	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": resID, "patch": map[string]any{"name": "api-ada"}}, nil)
	other.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": resID, "patch": map[string]any{"name": "api-bob"}}, nil)
	other.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	pr := owner.fails(409, "changeset_conflict", "POST", env+"/changeset/apply", map[string]any{"deploy": false})
	if len(pr.Conflicts) != 1 || pr.Conflicts[0].ResourceID != resID || pr.Conflicts[0].Path != "/name" {
		t.Fatalf("conflicts %+v", pr.Conflicts)
	}

	// Discarding the clashing field leaves nothing staged.
	var cs changeset
	owner.ok("GET", env+"/changeset", nil, &cs)
	if len(cs.Changes) != 1 || cs.Changes[0].Path != "name" {
		t.Fatalf("draft %+v", cs)
	}
	if res := owner.do("DELETE", env+"/changeset/changes/"+url.PathEscape(cs.Changes[0].ID), nil, nil); res.StatusCode != 204 {
		t.Fatalf("discard: %d", res.StatusCode)
	}

	// If-Match: refuse instead of replaying onto a newer head.
	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": resID, "patch": map[string]any{"variables": map[string]any{"PORT": "8080"}}}, nil)
	owner.fails(412, "precondition_failed", "POST", env+"/changeset/apply", map[string]any{"deploy": false}, `If-Match: "r1"`)
	res := owner.do("GET", env+"/view", nil, nil)
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil, "If-Match: "+res.Header.Get("ETag"))

	// Deleting needs confirmation.
	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "delete", "resourceId": resID}, nil)
	owner.fails(428, "confirmation_required", "POST", env+"/changeset/apply", map[string]any{"deploy": true})
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true, "confirmDestructive": true}, nil)

	// The document CAS (IaC): a stale If-Match is refused.
	var doc struct {
		Number   int64
		Document json.RawMessage
	}
	res = owner.do("GET", env+"/document", nil, &doc)
	owner.fails(412, "precondition_failed", "PUT", env+"/document", map[string]any{"document": doc.Document}, `If-Match: "r1"`)
	owner.ok("PUT", env+"/document", map[string]any{"document": doc.Document, "message": "noop"}, nil, "If-Match: "+res.Header.Get("ETag"))

	// Project deletion needs the name.
	owner.fails(428, "confirmation_required", "DELETE", "/v1/projects/"+p.Project.ID, nil)
	if res := owner.do("DELETE", "/v1/projects/"+p.Project.ID+"?confirm=conflicts", nil, nil); res.StatusCode != 204 {
		t.Fatalf("delete project: %d", res.StatusCode)
	}
}

func TestPermissionsThroughAPI(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("private")
	eve := h.user(owner, "eve@example.com", "user")

	eve.fails(404, "not_found", "GET", "/v1/projects/"+p.Project.ID, nil)
	eve.fails(404, "not_found", "GET", "/v1/environments/"+p.Environment.ID+"/view", nil)
	eve.fails(404, "not_found", "POST", "/v1/environments/"+p.Environment.ID+"/changeset/changes", map[string]any{"op": "delete", "resourceId": "res_x"})
	var list struct{ Projects []struct{ ID string } }
	eve.ok("GET", "/v1/projects", nil, &list)
	for _, x := range list.Projects {
		if x.ID == p.Project.ID {
			t.Fatal("eve sees the owner's project")
		}
	}
	eve.fails(403, "forbidden", "GET", "/v1/components", nil)
	eve.fails(403, "forbidden", "PUT", "/v1/config/instance/ui.motion.speed", map[string]any{"value": 2})
	eve.ok("PUT", "/v1/config/user/ui.motion.speed", map[string]any{"value": 2}, nil)
	eve.fails(422, "", "PUT", "/v1/config/user/ui.motion.speed", map[string]any{"value": 99})

	// Live: the env topic is denied, the user topic is not.
	ws := eve.dial()
	ack := ws.subscribe("env."+p.Environment.ID, "user", "project."+p.Project.ID)
	if !ack.Ok || len(ack.Denied) != 2 {
		t.Fatalf("ack %v", ack)
	}
	// Stream: all topics denied → 403.
	eve.fails(403, "", "GET", "/v1/live/stream?topic=env."+p.Environment.ID, nil)

	// Signed out: RFC 9457 401.
	anon := h.client()
	anon.fails(401, "unauthenticated", "GET", "/v1/projects", nil)
	anon.fails(401, "invalid_credentials", "POST", "/v1/session", map[string]string{"email": "ada@example.com", "password": "nope"})
	anon.hdr.Set("Authorization", "Bearer kild_pat_garbage")
	anon.fails(401, "unauthenticated", "GET", "/v1/session", nil)
}

func TestTokensThroughAPI(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("ci")
	var tok struct {
		Token  struct{ ID string }
		Secret string
	}
	owner.fails(422, "", "POST", "/v1/me/tokens", map[string]any{"type": "pat", "name": "forever"})
	owner.ok("POST", "/v1/me/tokens", map[string]any{"type": "prj", "name": "deploy", "environmentId": p.Environment.ID,
		"expiresAt": time.Now().Add(time.Hour).Format(time.RFC3339)}, &tok)
	bot := h.client()
	bot.hdr.Set("Authorization", "Bearer "+tok.Secret)
	bot.ok("GET", "/v1/environments/"+p.Environment.ID+"/view", nil, nil)
	bot.fails(404, "not_found", "GET", "/v1/projects/"+p.Project.ID, nil) // a project token reaches only its environment
	bot.fails(403, "forbidden", "POST", "/v1/me/tokens", map[string]any{"type": "pat", "name": "x", "expiresAt": time.Now().Add(time.Hour).Format(time.RFC3339)})
	if res := owner.do("DELETE", "/v1/me/tokens/"+tok.Token.ID, nil, nil); res.StatusCode != 204 {
		t.Fatalf("revoke %d", res.StatusCode)
	}
	bot.fails(401, "unauthenticated", "GET", "/v1/environments/"+p.Environment.ID+"/view", nil)
}

func TestIdempotencyKey(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	var a, b created
	r1 := owner.do("POST", "/v1/projects", map[string]any{"name": "once"}, &a, "Idempotency-Key: k-1")
	r2 := owner.do("POST", "/v1/projects", map[string]any{"name": "once"}, &b, "Idempotency-Key: k-1")
	if r1.StatusCode != 201 || r2.StatusCode != 201 || a.Project.ID == "" || a.Project.ID != b.Project.ID || r2.Header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("replay: %d %d %q %q", r1.StatusCode, r2.StatusCode, a.Project.ID, b.Project.ID)
	}
	owner.fails(422, "idempotency_key_reused", "POST", "/v1/projects", map[string]any{"name": "other"}, "Idempotency-Key: k-1")
	owner.fails(409, "name_taken", "POST", "/v1/projects", map[string]any{"name": "ONCE"})

	// What is kept for the repeat is encrypted: many answers show a secret, once.
	var who struct{ User struct{ ID string } }
	owner.ok("GET", "/v1/session", nil, &who)
	now := time.Now()
	kept, _, err := h.st.ClaimIdempotencyKey(context.Background(), &store.IdempotencyKey{Owner: who.User.ID, Key: "k-1", CreatedAt: now, ExpiresAt: now.Add(time.Minute)})
	if err != nil || !kept.Done || !secrets.IsSealed(string(kept.Body)) {
		t.Errorf("kept in clear: %v %+v", err, kept)
	}
}

func TestStreams(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("streams")
	u, _ := url.Parse(h.srv.URL)
	cookie := ""
	for _, ck := range owner.hc.Jar.Cookies(u) {
		cookie = ck.Name + "=" + ck.Value
	}
	open := func(accept string) *http.Response {
		req, _ := http.NewRequest("GET", h.srv.URL+"/v1/live/stream?topic=env."+p.Environment.ID, nil)
		req.Header.Set("Accept", accept)
		req.Header.Set("Cookie", cookie)
		res, err := http.DefaultClient.Do(req)
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("stream %s: %v %v", accept, res, err)
		}
		t.Cleanup(func() { _ = res.Body.Close() })
		return res
	}

	// SSE: hello, then the staged change as changeset.updated.
	sse := bufio.NewReader(open("text/event-stream").Body)
	waitLine := func(r *bufio.Reader, want string) {
		t.Helper()
		done := make(chan bool, 1)
		go func() {
			for {
				line, err := r.ReadString('\n')
				if err != nil {
					done <- false
					return
				}
				if strings.TrimSpace(line) == want {
					done <- true
					return
				}
			}
		}()
		select {
		case ok := <-done:
			if !ok {
				t.Fatalf("stream ended before %q", want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("timeout waiting for %q", want)
		}
	}
	waitLine(sse, "event: hello")

	// Protobuf: length-prefixed ServerFrames, Hello first.
	pb := open("application/x-protobuf").Body
	var n uint32
	if err := binary.Read(pb, binary.BigEndian, &n); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(pb, buf); err != nil {
		t.Fatal(err)
	}
	var f livev1.ServerFrame
	if err := proto.Unmarshal(buf, &f); err != nil || f.GetHello() == nil {
		t.Fatalf("first protobuf frame: %v %v", &f, err)
	}

	owner.stageService(p.Environment.ID, "worker")
	waitLine(sse, "event: changeset.updated")
}

func TestComponentsCrashAndRestart(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	type view struct {
		Instance struct {
			ID, State string
			Restarts  int
		}
		Transitions []struct{ From, To string }
	}
	var inst struct{ ID, State, Component string }
	owner.ok("POST", "/v1/components", map[string]any{"component": "c/fake", "name": "Fake", "isDefault": true,
		"config": map[string]any{"pullSeconds": 0.01, "startSeconds": 0.01, "stopSeconds": 0.01, "healthSeconds": 0.01, "tickMillis": 20}}, &inst)
	if inst.Component != "c/fake" {
		t.Fatalf("created %+v", inst)
	}
	waitState := func(want string, restarts int) view {
		t.Helper()
		var v view
		for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			owner.ok("GET", "/v1/components/"+inst.ID, nil, &v)
			if v.Instance.State == want && v.Instance.Restarts >= restarts {
				return v
			}
		}
		t.Fatalf("component never reached %s (restarts ≥ %d): %+v", want, restarts, v)
		return v
	}
	waitState("serving", 0)
	owner.fails(428, "confirmation_required", "POST", "/v1/components/"+inst.ID+"/crash", nil)
	owner.ok("POST", "/v1/components/"+inst.ID+"/crash?confirm=true", nil, nil)
	v := waitState("serving", 1)
	// The history is filled by the event bridge, which may trail the live state.
	sawBackoff := func() bool {
		for _, tr := range v.Transitions {
			if tr.To == "backoff" {
				return true
			}
		}
		return false
	}
	for deadline := time.Now().Add(15 * time.Second); !sawBackoff(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no backoff transition: %+v", v.Transitions)
		}
		owner.ok("GET", "/v1/components/"+inst.ID, nil, &v)
	}
	owner.ok("POST", "/v1/components/"+inst.ID+"/restart", nil, nil)
	owner.fails(422, "", "PUT", "/v1/components/"+inst.ID+"/config", map[string]any{"config": map[string]any{"cpuCores": -5}})
	var list []struct {
		ID        string
		IsDefault bool
	}
	owner.ok("GET", "/v1/components", nil, &list)
	if len(list) != 1 || !list[0].IsDefault {
		t.Fatalf("list %+v", list)
	}
	_ = fmt.Sprint()

	// Component events also land on the instance topic, which every user reads: only admins see them.
	countComponentEvents := func(c *client) int {
		var evs struct{ Items []struct{ Kind string } }
		c.ok("GET", "/v1/events?topic=instance&limit=1000", nil, &evs)
		n := 0
		for _, e := range evs.Items {
			if strings.HasPrefix(e.Kind, "component.") {
				n++
			}
		}
		return n
	}
	eve := h.user(owner, "eve@example.com", "user")
	if n := countComponentEvents(owner); n == 0 {
		t.Fatal("owner sees no component events on the instance topic")
	}
	if n := countComponentEvents(eve); n != 0 {
		t.Fatalf("a non-admin sees %d component events on the instance topic", n)
	}
}

func TestOpenAPI(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	var spec struct {
		OpenAPI string                     `json:"openapi"`
		Paths   map[string]json.RawMessage `json:"paths"`
	}
	c.ok("GET", "/v1/openapi.json", nil, &spec)
	if !strings.HasPrefix(spec.OpenAPI, "3.1") {
		t.Fatalf("openapi %q", spec.OpenAPI)
	}
	for _, p := range []string{"/v1/setup", "/v1/session", "/v1/projects", "/v1/environments/{id}/changeset/apply", "/v1/live", "/v1/live/stream", "/v1/components/{id}/crash", "/v1/config/{scope}/{key}", "/v1/events"} {
		if _, ok := spec.Paths[p]; !ok {
			t.Errorf("missing %s", p)
		}
	}
	if res := c.do("GET", "/v1/docs", nil, nil); res.StatusCode != 200 {
		t.Fatalf("docs %d", res.StatusCode)
	}
}
