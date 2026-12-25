package inspector

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/envs"
	"github.com/lu2000luk/kild/core/projdb"
	"github.com/lu2000luk/kild/core/router/edge"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

type rig struct {
	t      *testing.T
	ctx    context.Context
	st     *sqlite.Store
	cfg    *config.Resolver
	db     *projdb.Manager
	s      *Service
	pid    string
	env    string
	svc    string
	alerts atomic.Int64
	alert  atomic.Value // last alert body
	addr   map[string]string
	mu     sync.Mutex
}

func newRig(t *testing.T, set map[string]any) *rig {
	t.Helper()
	ctx := store.WithActor(context.Background(), "usr_t")
	cfg := config.NewResolver(config.NewMemStore(), nil)
	for k, v := range set {
		if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, k, v, ""); err != nil {
			t.Fatal(k, err)
		}
	}
	dir := t.TempDir()
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "k.db"), Config: cfg, Secrets: secrets.NewEphemeral()})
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
	r := &rig{t: t, ctx: ctx, st: st, cfg: cfg, db: db, pid: p.ID, env: "env_a", svc: "res_web", addr: map[string]string{}}
	r.s = New(Options{DB: db, Store: st, Sealer: st.Sealer(), Config: cfg, Log: slog.New(slog.DiscardHandler),
		Alert: func(_, _, body string) { r.alerts.Add(1); r.alert.Store(body) },
		ServiceAddr: func(_ context.Context, env, svc string) (string, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			if a := r.addr[env+"/"+svc]; a != "" {
				return a, nil
			}
			return "", fmt.Errorf("%s is not running", svc)
		}})
	return r
}

// run starts the writer and forwarder for the test.
func (r *rig) run() {
	ctx, cancel := context.WithCancel(r.ctx)
	done := make(chan struct{})
	go func() { r.s.Run(ctx); close(done) }()
	r.t.Cleanup(func() { cancel(); <-done })
}

// service starts an upstream and a recording listener in front of it; it answers the listener's URL.
func (r *rig) service(h http.HandlerFunc, rules ...CaptureRule) (string, *httptest.Server) {
	up := httptest.NewServer(h)
	r.t.Cleanup(up.Close)
	if len(rules) == 0 {
		rules = []CaptureRule{{Path: "/hooks/*"}}
	}
	addr, err := r.s.Route("rt_web", "127.0.0.1", Target{Project: r.pid, Env: r.env, Service: r.svc, Name: "web", Rules: rules,
		Endpoints: []string{strings.TrimPrefix(up.URL, "http://")}})
	if err != nil {
		r.t.Fatal(err)
	}
	r.mu.Lock()
	r.addr[r.env+"/"+r.svc] = strings.TrimPrefix(up.URL, "http://")
	r.mu.Unlock()
	return "http://" + addr, up
}

// wait polls the list until n recordings are there.
func (r *rig) wait(q ListQuery, n int) []CaptureSummary {
	r.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		p, err := r.s.List(r.ctx, r.pid, r.env, q)
		if err == nil && len(p.Items) >= n {
			return p.Items
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("waited for %d recordings: %+v %v", n, p.Items, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (r *rig) get(id string) *Record {
	r.t.Helper()
	rec, err := r.s.Get(r.ctx, r.pid, r.env, id)
	if err != nil {
		r.t.Fatal(err)
	}
	return rec
}

func echo(w http.ResponseWriter, req *http.Request) {
	b, _ := io.ReadAll(req.Body)
	w.Header().Set("Content-Type", "text/plain")
	w.Header().Set("X-Got-Bytes", fmt.Sprint(len(b)))
	_, _ = w.Write([]byte("ok " + req.Method))
}

func post(t *testing.T, url string, body io.Reader, hdr ...string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, body)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(res.Body)
	_ = res.Body.Close()
	return res
}

// Edge case 1: a body over the limit is proxied whole, stored cut, and cannot be replayed.
func TestLargeBody(t *testing.T) {
	r := newRig(t, map[string]any{"inspector.body.max_bytes": 1024})
	r.run()
	var got atomic.Int64
	url, _ := r.service(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		got.Store(int64(len(b)))
	})
	big := bytes.Repeat([]byte("x"), 5000)
	if res := post(t, url+"/hooks/big", bytes.NewReader(big)); res.StatusCode != 200 {
		t.Fatal(res.Status)
	}
	if got.Load() != 5000 {
		t.Fatalf("the service got %d bytes, want the whole 5000", got.Load())
	}
	items := r.wait(ListQuery{Service: r.svc}, 1)
	if !items[0].Truncated || items[0].RequestBytes != 5000 {
		t.Fatalf("summary %+v", items[0])
	}
	rec := r.get(items[0].ID)
	if len(rec.Parts.ReqBody) != 1024 || rec.ReqSHA256 == "" {
		t.Fatalf("kept %d bytes, hash %q", len(rec.Parts.ReqBody), rec.ReqSHA256)
	}
	d := rec.View(RedactionFor(r.cfg, config.Instance), false, false, time.Now())
	if d.Replayable || !strings.Contains(d.NotReplayable, "inspector.body.max_bytes") {
		t.Fatalf("replayable %v: %q", d.Replayable, d.NotReplayable)
	}
	if _, err := r.s.Replay(r.ctx, rec, ReplayTarget{Env: r.env, Service: r.svc}, ReplayOptions{User: "u"}); !errors.Is(err, ErrTruncated) {
		t.Fatalf("replay of a cut body: %v", err)
	}
}

// Edge case 2: an upgrade or a streamed request passes through unrecorded; a
// streamed answer is passed on as it comes and its body is not kept.
func TestStreamingPassThrough(t *testing.T) {
	r := newRig(t, nil)
	r.run()
	url, _ := r.service(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Upgrade") != "" {
			c, rw, err := http.NewResponseController(w).Hijack()
			if err != nil {
				return
			}
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
			_ = rw.Flush()
			_ = c.Close()
			return
		}
		if strings.HasSuffix(req.URL.Path, "/sse") {
			w.Header().Set("Content-Type", "text/event-stream")
			for i := range 3 {
				_, _ = fmt.Fprintf(w, "data: %d\n\n", i)
				w.(http.Flusher).Flush()
			}
			return
		}
		_, _ = io.Copy(io.Discard, req.Body)
	})
	req, _ := http.NewRequest(http.MethodGet, url+"/hooks/ws", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %v %v", res, err)
	}
	pr, pw := io.Pipe()
	go func() { _, _ = pw.Write([]byte(`{"a":1}` + "\n")); _ = pw.Close() }()
	req, _ = http.NewRequest(http.MethodPost, url+"/hooks/stream", pr)
	req.Header.Set("Content-Type", "application/x-ndjson")
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != 200 {
		t.Fatalf("stream: %v %v", res, err)
	}
	res, err := http.Get(url + "/hooks/sse")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if !strings.Contains(string(body), "data: 2") {
		t.Fatalf("event stream not passed on: %q", body)
	}
	r.wait(ListQuery{Service: r.svc}, 1)
	time.Sleep(100 * time.Millisecond) // a second record would show up by now
	items := r.wait(ListQuery{Service: r.svc}, 1)
	if len(items) != 1 || items[0].Path != "/hooks/sse" || !items[0].Streamed {
		t.Fatalf("recorded %+v, want only the event stream, flagged", items)
	}
	if rec := r.get(items[0].ID); len(rec.Parts.RespBody) != 0 {
		t.Fatalf("a stream's body was kept: %q", rec.Parts.RespBody)
	}
}

// Edge case 3: a burst beyond the queue: every request is proxied and the drops are counted.
func TestRecordingNeverBlocks(t *testing.T) {
	r := newRig(t, map[string]any{"inspector.queue": 2})
	r.s = New(r.s.o) // the queue size is read at start
	var served atomic.Int64
	url, _ := r.service(func(w http.ResponseWriter, req *http.Request) { served.Add(1) })
	// The writer is not running: nothing drains the queue.
	for range 10 {
		if res := post(t, url+"/hooks/x", strings.NewReader("{}")); res.StatusCode != 200 {
			t.Fatal(res.Status)
		}
	}
	if served.Load() != 10 {
		t.Fatalf("served %d of 10", served.Load())
	}
	if d := r.s.Dropped(r.env, r.svc); d != 8 {
		t.Fatalf("dropped %d, want 8", d)
	}
	r.run()
	if items := r.wait(ListQuery{Service: r.svc}, 2); len(items) != 2 {
		t.Fatalf("recorded %d", len(items))
	}
	p, _ := r.s.List(r.ctx, r.pid, r.env, ListQuery{Service: r.svc})
	if p.Dropped != 8 {
		t.Fatalf("list says %d dropped", p.Dropped)
	}
}

// Edge case 5: the service is down: Kild's 502 is recorded, flagged failed.
func TestRecordsFailure(t *testing.T) {
	r := newRig(t, nil)
	r.run()
	url, up := r.service(echo)
	up.Close()
	res := post(t, url+"/hooks/down", strings.NewReader("{}"))
	if res.StatusCode != http.StatusBadGateway {
		t.Fatalf("status %d", res.StatusCode)
	}
	items := r.wait(ListQuery{Service: r.svc}, 1)
	if items[0].Status != 502 || !items[0].Failed || items[0].Error == "" {
		t.Fatalf("%+v", items[0])
	}
	if p, _ := r.s.List(r.ctx, r.pid, r.env, ListQuery{Service: r.svc, Status: "failed"}); len(p.Items) != 1 {
		t.Fatalf("failed filter: %+v", p.Items)
	}
}

// Edge case 6: masked for viewers in the view, in curl, and in an export
// (the view's JSON); shown with reveal; the list of masked names is a setting.
func TestMasking(t *testing.T) {
	r := newRig(t, map[string]any{"inspector.redact.headers": "Authorization,Stripe-Signature,X-Custom-Secret"})
	r.run()
	url, _ := r.service(echo)
	post(t, url+"/hooks/pay?token=s3cr3t-q&plain=1", strings.NewReader(`{"id":1}`),
		"Authorization", "Bearer s3cr3t-auth", "Stripe-Signature", "t=1,v1=s3cr3t-sig", "X-Custom-Secret", "s3cr3t-custom", "Cookie", "c=1")
	rec := r.get(r.wait(ListQuery{Service: r.svc}, 1)[0].ID)
	red := RedactionFor(r.cfg, Chain(r.pid, r.env))
	d := rec.View(red, false, false, time.Now())
	export, _ := json.Marshal(d)
	cmd := Curl(d, "https://web.example.com")
	for _, out := range []string{string(export), cmd} {
		if strings.Contains(out, "s3cr3t") {
			t.Fatalf("a secret is shown: %s", out)
		}
	}
	if !strings.Contains(string(export), "c=1") { // Cookie is not in this instance's list
		t.Fatalf("an unlisted header was masked: %s", export)
	}
	shown := rec.View(red, true, false, time.Now())
	all, _ := json.Marshal(shown)
	for _, want := range []string{"s3cr3t-auth", "s3cr3t-sig", "s3cr3t-custom", "s3cr3t-q"} {
		if !strings.Contains(string(all), want) {
			t.Fatalf("reveal lacks %s: %s", want, all)
		}
	}
	if !strings.Contains(cmd, "curl -X POST 'https://web.example.com/hooks/pay?") || !strings.Contains(cmd, `--data-binary '{"id":1}'`) {
		t.Fatalf("curl: %s", cmd)
	}
}

// Edge case 7: a replay that comes back to a capture stops at the hop limit.
func TestReplayLoop(t *testing.T) {
	r := newRig(t, map[string]any{"inspector.replay.max_hops": 2})
	r.run()
	url, _ := r.service(echo)
	// A request already carrying the hop limit is refused and recorded.
	if res := post(t, url+"/hooks/x", strings.NewReader("{}"), HeaderReplay, "2"); res.StatusCode != http.StatusLoopDetected {
		t.Fatalf("status %d", res.StatusCode)
	}
	items := r.wait(ListQuery{Service: r.svc}, 1)
	if !items[0].Loop {
		t.Fatalf("%+v", items[0])
	}
	// A replay of a request one hop below the limit would reach it: refused before sending.
	post(t, url+"/hooks/y", strings.NewReader("{}"), HeaderReplay, "1")
	items = r.wait(ListQuery{Service: r.svc}, 2)
	rec := r.get(items[0].ID)
	if _, err := r.s.Replay(r.ctx, rec, ReplayTarget{Env: r.env, Service: r.svc}, ReplayOptions{User: "u"}); !errors.Is(err, ErrLoop) {
		t.Fatalf("replay at the limit: %v", err)
	}
}

// Edge case 10: a capture URL target or a replay address that resolves to a
// local address is refused by the outbound guard.
func TestForwardSSRF(t *testing.T) {
	r := newRig(t, map[string]any{"inspector.forward.attempts": 1})
	var hits atomic.Int64
	local := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer local.Close()
	u := &CaptureURL{Env: r.env, Project: r.pid, Targets: []CaptureForwardTarget{{URL: local.URL + "/in"}}}
	token, err := r.s.SaveURL(r.ctx, u, false)
	if err != nil {
		t.Fatal(err)
	}
	res := httptest.NewRecorder()
	r.s.ServeHTTP(res, httptest.NewRequest(http.MethodPost, PathPrefix+token+"/a", strings.NewReader("{}")))
	if res.Code != 200 {
		t.Fatal(res.Code, res.Body.String())
	}
	var ans struct{ ID string }
	_ = json.Unmarshal(res.Body.Bytes(), &ans)
	r.s.ForwardDue(r.ctx, r.pid)
	fw, err := r.s.Forwards(r.ctx, r.pid, ans.ID)
	if err != nil || len(fw) != 1 || fw[0].State != "failed" || !strings.Contains(fw[0].Error, "outbound.allowed_hosts") {
		t.Fatalf("forwards %+v %v", fw, err)
	}
	rec := r.get(ans.ID)
	if _, err := r.s.Replay(r.ctx, rec, ReplayTarget{URL: local.URL}, ReplayOptions{User: "u"}); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 0 {
		t.Fatal("a private address was reached")
	}
	p, _ := r.s.List(r.ctx, r.pid, r.env, ListQuery{Source: URLSource(u.ID)})
	if len(p.Items) != 2 || !p.Items[0].Failed || !strings.Contains(p.Items[0].Error, "private or reserved") {
		t.Fatalf("the refused replay is recorded with why: %+v", p.Items)
	}
}

// Edge case 11 and the brief's encodings: compressed bodies are stored raw
// and shown decoded; multipart is split; binary is base64; brotli says why.
func TestEncodedBody(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte(`{"event":"paid"}`))
	_ = zw.Close()
	b := ShowBody(gz.Bytes(), int64(gz.Len()), "application/json", "gzip")
	if !b.Decoded || b.Kind != "json" || b.Text != `{"event":"paid"}` {
		t.Fatalf("gzip: %+v", b)
	}
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	_ = mw.WriteField("name", "ada")
	fw, _ := mw.CreateFormFile("file", "a.bin")
	_, _ = fw.Write([]byte{0, 1, 2, 255})
	_ = mw.Close()
	b = ShowBody(mp.Bytes(), int64(mp.Len()), mw.FormDataContentType(), "")
	if b.Kind != "multipart" || len(b.Parts) != 2 || b.Parts[0].Text != "ada" || b.Parts[1].Base64 != base64.StdEncoding.EncodeToString([]byte{0, 1, 2, 255}) || b.Parts[1].Filename != "a.bin" {
		t.Fatalf("multipart: %+v", b)
	}
	b = ShowBody([]byte{0x89, 'P', 'N', 'G', 0}, 5, "image/png", "")
	if b.Kind != "binary" || b.Base64 == "" {
		t.Fatalf("binary: %+v", b)
	}
	b = ShowBody([]byte{1, 2, 3}, 3, "application/json", "br")
	if !strings.Contains(b.Note, "does not decode") {
		t.Fatalf("br: %+v", b)
	}
	b = ShowBody([]byte("a=1&token=x"), 11, "application/x-www-form-urlencoded", "")
	if b.Kind != "form" || len(b.Form) != 2 {
		t.Fatalf("form: %+v", b)
	}
	// Through the proxy: the raw bytes are kept, the replay sends them as they came.
	r := newRig(t, nil)
	r.run()
	var got []byte
	var mu sync.Mutex
	url, _ := r.service(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		got, _ = io.ReadAll(req.Body)
		mu.Unlock()
	})
	post(t, url+"/hooks/z", bytes.NewReader(gz.Bytes()), "Content-Encoding", "gzip", "Content-Type", "application/json")
	rec := r.get(r.wait(ListQuery{Service: r.svc}, 1)[0].ID)
	if !bytes.Equal(rec.Parts.ReqBody, gz.Bytes()) {
		t.Fatal("the stored body is not the raw one")
	}
	if _, err := r.s.Replay(r.ctx, rec, ReplayTarget{Env: r.env, Service: r.svc}, ReplayOptions{User: "u"}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !bytes.Equal(got, gz.Bytes()) {
		t.Fatal("the replay changed the body")
	}
}

// Edge case 12: pages are keyset pages, so pruning between two reads never
// skips or repeats a row.
func TestPruneWhileReading(t *testing.T) {
	r := newRig(t, nil)
	now := time.Now()
	var rs []*Record
	for i := range 30 {
		at := now.Add(time.Duration(i) * time.Millisecond)
		rs = append(rs, &Record{ID: fmt.Sprintf("%013x%010d", at.UnixMilli(), i), Project: r.pid, Env: r.env, Service: r.svc, Source: RuleSource(r.svc, "/h"),
			At: at, KeepUntil: at.Add(time.Hour), Method: "POST", Path: "/h"})
	}
	// The ten oldest expire.
	for _, x := range rs[:10] {
		x.KeepUntil = now.Add(-time.Minute)
	}
	if err := r.s.insert(r.ctx, r.pid, rs); err != nil {
		t.Fatal(err)
	}
	first, err := r.s.List(r.ctx, r.pid, r.env, ListQuery{Service: r.svc, Limit: 10})
	if err != nil || len(first.Items) != 10 || first.Next == "" {
		t.Fatalf("%+v %v", first, err)
	}
	if err := r.s.Prune(r.ctx, r.pid); err != nil {
		t.Fatal(err)
	}
	second, _ := r.s.List(r.ctx, r.pid, r.env, ListQuery{Service: r.svc, Limit: 10, Before: first.Next})
	if len(second.Items) != 10 || second.Items[0].ID != rs[19].ID || second.Items[9].ID != rs[10].ID {
		t.Fatalf("second page %+v", second.Items)
	}
	if second.Next != "" {
		third, _ := r.s.List(r.ctx, r.pid, r.env, ListQuery{Service: r.svc, Limit: 10, Before: second.Next})
		if len(third.Items) != 0 {
			t.Fatalf("pruned rows came back: %+v", third.Items)
		}
	}
}

// Edge case 13: the client leaves mid-body: recorded as incomplete, not replayable.
func TestClientAbort(t *testing.T) {
	r := newRig(t, nil)
	r.run()
	url, _ := r.service(func(w http.ResponseWriter, req *http.Request) { _, _ = io.Copy(io.Discard, req.Body) })
	c, err := net.Dial("tcp", strings.TrimPrefix(url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fmt.Fprintf(c, "POST /hooks/abort HTTP/1.1\r\nHost: web\r\nContent-Length: 1000\r\nContent-Type: application/json\r\n\r\n{\"partial\":")
	time.Sleep(50 * time.Millisecond)
	_ = c.Close()
	items := r.wait(ListQuery{Service: r.svc}, 1)
	if !items[0].Incomplete {
		t.Fatalf("%+v", items[0])
	}
	if d := r.get(items[0].ID).View(Redaction{}, false, false, time.Now()); d.Replayable {
		t.Fatal("an incomplete request is replayable")
	}
}

// Edge case 14 and the brief's ErrFull: a full file stops recording with an
// alert that says what, why and the fix; requests still reach the service.
func TestStoreFailure(t *testing.T) {
	r := newRig(t, map[string]any{"inspector.file.max_bytes": 1 << 20, "inspector.body.max_bytes": 600 << 10})
	r.run()
	var served atomic.Int64
	url, _ := r.service(func(w http.ResponseWriter, req *http.Request) { _, _ = io.Copy(io.Discard, req.Body); served.Add(1) })
	for range 6 {
		if res := post(t, url+"/hooks/fill", bytes.NewReader(bytes.Repeat([]byte("y"), 500<<10))); res.StatusCode != 200 {
			t.Fatal(res.Status)
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for r.alerts.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if served.Load() != 6 {
		t.Fatalf("served %d of 6", served.Load())
	}
	body, _ := r.alert.Load().(string)
	for _, want := range []string{"full", "Requests still reach the service", "inspector.file.max_bytes", "keepCount"} {
		if !strings.Contains(body, want) {
			t.Fatalf("alert lacks %q: %s", want, body)
		}
	}
	if r.s.Dropped(r.env, r.svc) == 0 {
		t.Fatal("no drop counted")
	}
	if r.alerts.Load() != 1 {
		t.Fatalf("%d alerts, want one per pause", r.alerts.Load())
	}
}

// Edge case 15: removing a capture rule removes its managed rule (Drop closes
// the listener; the api test checks the route hook) and the target id is the edge's.
func TestManagedRuleLifecycle(t *testing.T) {
	if CaptureTarget != edge.CaptureTarget {
		t.Fatalf("target ids differ: %s and %s", CaptureTarget, edge.CaptureTarget)
	}
	rs := RouterRules([]CaptureRule{{Path: "/stripe"}, {Path: "/hooks/*"}})
	if len(rs) != 2 || rs[0].When.Op != "equals" || rs[1].When.Op != "glob" || rs[1].Then.Type != "route" || rs[1].Then.Service != CaptureTarget {
		t.Fatalf("%+v", rs)
	}
	r := newRig(t, nil)
	url, _ := r.service(echo)
	if r.s.Listening("rt_web") == "" {
		t.Fatal("no listener")
	}
	r.s.Drop("rt_web")
	if r.s.Listening("rt_web") != "" {
		t.Fatal("listener kept after its rules went")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := http.Get(url + "/hooks/x")
		if err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the listener still answers")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Edge case 16: a PR environment copies the capture rules and none of the recordings.
func TestPreviewCopiesRulesOnly(t *testing.T) {
	r := newRig(t, nil)
	r.run()
	url, _ := r.service(echo)
	post(t, url+"/hooks/x", strings.NewReader("{}"))
	r.wait(ListQuery{Service: r.svc}, 1)
	spec, _ := json.Marshal(map[string]any{"config": map[string]any{"capture": []CaptureRule{{Path: "/hooks/*", KeepCount: 7}}}})
	doc := &domain.Document{Resources: map[string]*domain.Resource{r.svc: {Kind: domain.KindService, Name: "web", Spec: spec}}}
	cp, _ := envs.Copy(doc, envs.CopyOptions{DomainSuffix: "pr-1"})
	var copied []CaptureRule
	for _, res := range cp.Resources {
		copied = append(copied, RulesOf(res)...)
	}
	if len(copied) != 1 || copied[0].Path != "/hooks/*" || copied[0].KeepCount != 7 {
		t.Fatalf("copied rules %+v", copied)
	}
	p, err := r.s.List(r.ctx, r.pid, "env_pr1", ListQuery{Service: r.svc})
	if err != nil || len(p.Items) != 0 {
		t.Fatalf("the copy sees recordings: %+v %v", p.Items, err)
	}
}

// The brief: retention by count and by age, per rule.
func TestRetention(t *testing.T) {
	r := newRig(t, nil)
	r.run()
	url, _ := r.service(echo, CaptureRule{Path: "/hooks/*", KeepCount: 3})
	for i := range 5 {
		post(t, fmt.Sprintf("%s/hooks/%d", url, i), strings.NewReader("{}"))
		r.wait(ListQuery{Service: r.svc, Search: fmt.Sprintf("/hooks/%d", i)}, 1)
	}
	p, _ := r.s.List(r.ctx, r.pid, r.env, ListQuery{Service: r.svc})
	if len(p.Items) != 3 || p.Items[0].Path != "/hooks/4" || p.Items[2].Path != "/hooks/2" {
		t.Fatalf("by count: %+v", p.Items)
	}
	r.s.o.Now = func() time.Time { return time.Now().Add(8 * 24 * time.Hour) } // past inspector.keep.age (7 days)
	r.s.PruneAll(r.ctx)
	if p, _ := r.s.List(r.ctx, r.pid, r.env, ListQuery{Service: r.svc}); len(p.Items) != 0 {
		t.Fatalf("by age: %+v", p.Items)
	}
}

// The brief: capture URLs are unguessable and revocable.
func TestCaptureURLRevocable(t *testing.T) {
	r := newRig(t, nil)
	u := &CaptureURL{Env: r.env, Project: r.pid, Name: "stripe"}
	tok, err := r.s.SaveURL(r.ctx, u, false)
	if err != nil {
		t.Fatal(err)
	}
	u2 := &CaptureURL{Env: r.env, Project: r.pid}
	tok2, _ := r.s.SaveURL(r.ctx, u2, false)
	if len(tok) != 52 || tok == tok2 {
		t.Fatalf("tokens %q %q", tok, tok2)
	}
	hit := func(token string) int {
		res := httptest.NewRecorder()
		r.s.ServeHTTP(res, httptest.NewRequest(http.MethodPost, PathPrefix+token, strings.NewReader("{}")))
		return res.Code
	}
	other := tok[:51] + "a"
	if other == tok {
		other = tok[:51] + "b"
	}
	if a, b, c := hit(tok), hit(other), hit(""); a != 200 || b != 404 || c != 404 {
		t.Fatal("lookup", a, b, c)
	}
	newTok, err := r.s.SaveURL(r.ctx, u, true)
	if err != nil {
		t.Fatal(err)
	}
	if hit(tok) != 404 || hit(newTok) != 200 {
		t.Fatal("rotate: the old address still works")
	}
	if shown, _ := r.s.OpenToken(r.ctx, u); shown != newTok {
		t.Fatal("the stored token is not the new one")
	}
	if err := r.s.DeleteURL(r.ctx, r.env, u.ID); err != nil {
		t.Fatal(err)
	}
	if hit(newTok) != 404 {
		t.Fatal("delete: the address still works")
	}
	// A restart loads the addresses from the records.
	fresh := New(r.s.o)
	if err := fresh.LoadURLs(r.ctx); err != nil {
		t.Fatal(err)
	}
	res := httptest.NewRecorder()
	fresh.ServeHTTP(res, httptest.NewRequest(http.MethodPost, PathPrefix+tok2, strings.NewReader("{}")))
	if res.Code != 200 {
		t.Fatal("after a restart", res.Code)
	}
	// The limit per environment.
	r.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "inspector.capture_urls.max", 1, "") //nolint:errcheck // a test setting
	if _, err := r.s.SaveURL(r.ctx, &CaptureURL{Env: r.env, Project: r.pid}, false); !errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), "inspector.capture_urls.max") {
		t.Fatalf("over the limit: %v", err)
	}
}

// The brief: a replay strips signatures and credentials by default, keeps
// them only when asked, and signs again with a fresh timestamp when asked.
func TestReplaySignatures(t *testing.T) {
	r := newRig(t, nil)
	r.run()
	var last atomic.Value
	url, _ := r.service(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		h := req.Header.Clone()
		h.Set("X-Body", string(b))
		last.Store(h)
	})
	post(t, url+"/hooks/pay", strings.NewReader(`{"id":"evt_1"}`), "Stripe-Signature", "t=1,v1=old", "Authorization", "Bearer x", "X-Plain", "1")
	rec := r.get(r.wait(ListQuery{Service: r.svc}, 1)[0].ID)
	send := func(o ReplayOptions) http.Header {
		t.Helper()
		o.User = "u"
		rep, err := r.s.Replay(r.ctx, rec, ReplayTarget{Env: r.env, Service: r.svc, Label: "web"}, o)
		if err != nil || rep.Status != 200 || !rep.Has(FlagReplay) || rep.ReplayOf != rec.ID {
			t.Fatalf("replay %+v %v", rep, err)
		}
		return last.Load().(http.Header)
	}
	h := send(ReplayOptions{})
	if h.Get("Stripe-Signature") != "" || h.Get("Authorization") != "" || h.Get("X-Plain") != "1" || h.Get(HeaderReplay) != "1" || h.Get("X-Kild-Replay-Of") != rec.ID {
		t.Fatalf("strip: %v", h)
	}
	if h = send(ReplayOptions{Signatures: SigKeep}); h.Get("Stripe-Signature") != "t=1,v1=old" || h.Get("Authorization") != "Bearer x" {
		t.Fatalf("keep: %v", h)
	}
	h = send(ReplayOptions{Signatures: SigResign, Scheme: "stripe", Secret: "whsec_test"})
	sig := h.Get("Stripe-Signature")
	ts, v1, _ := strings.Cut(strings.TrimPrefix(sig, "t="), ",v1=")
	if v1 != hmacHex("whsec_test", ts+"."+`{"id":"evt_1"}`) || h.Get("Authorization") != "" {
		t.Fatalf("resign: %v", h)
	}
	for _, scheme := range []string{"github", "slack"} {
		h = send(ReplayOptions{Signatures: SigResign, Scheme: scheme, Secret: "k"})
		if h.Get("X-Hub-Signature-256") == "" && h.Get("X-Slack-Signature") == "" {
			t.Fatalf("%s: %v", scheme, h)
		}
	}
	if _, err := r.s.Replay(r.ctx, rec, ReplayTarget{Env: r.env, Service: r.svc}, ReplayOptions{Signatures: SigResign, Scheme: "stripe", User: "u"}); err == nil || !strings.Contains(err.Error(), "secret") {
		t.Fatalf("resign without a secret: %v", err)
	}
	if sig := DetectSignature(rec.Parts.ReqHeader, time.Now().Add(-10*time.Minute), time.Now()); sig == nil || sig.Provider != "stripe" || !strings.Contains(sig.Note, "refused") {
		t.Fatalf("detect: %+v", sig)
	}
}

// The brief: replays are rate-limited per user.
func TestReplayRateLimit(t *testing.T) {
	r := newRig(t, map[string]any{"inspector.replay.per_minute": 2})
	now := time.Now()
	r.s.o.Now = func() time.Time { return now }
	for i := range 2 {
		if err := r.s.allowReplay("ada"); err != nil {
			t.Fatal(i, err)
		}
	}
	if err := r.s.allowReplay("ada"); !errors.Is(err, ErrRateLimited) || !strings.Contains(err.Error(), "inspector.replay.per_minute") {
		t.Fatalf("third: %v", err)
	}
	if err := r.s.allowReplay("bob"); err != nil {
		t.Fatal("another user is limited too")
	}
	now = now.Add(61 * time.Second)
	if err := r.s.allowReplay("ada"); err != nil {
		t.Fatal("after a minute:", err)
	}
}

// The brief: concurrent captures on one project file are all kept.
func TestConcurrentCaptures(t *testing.T) {
	r := newRig(t, nil)
	r.run()
	u := &CaptureURL{Env: r.env, Project: r.pid}
	tok, err := r.s.SaveURL(r.ctx, u, false)
	if err != nil {
		t.Fatal(err)
	}
	url, _ := r.service(echo)
	srv := httptest.NewServer(r.s)
	defer srv.Close()
	var wg sync.WaitGroup
	var bad atomic.Int64
	var first atomic.Value // what the first failure got, to tell why
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			target := srv.URL + PathPrefix + tok + "/n"
			if i%2 == 0 {
				target = url + "/hooks/n"
			}
			res, err := http.Post(target, "application/json", strings.NewReader(fmt.Sprintf(`{"n":%d}`, i)))
			if err != nil {
				bad.Add(1)
				first.CompareAndSwap(nil, fmt.Sprintf("%s: %v", target, err))
				return
			}
			b, _ := io.ReadAll(res.Body)
			_ = res.Body.Close()
			if res.StatusCode != 200 {
				bad.Add(1)
				first.CompareAndSwap(nil, fmt.Sprintf("%s: %s %s", target, res.Status, b))
			}
		}()
	}
	wg.Wait()
	if bad.Load() != 0 {
		t.Fatalf("%d requests failed, the first with %v", bad.Load(), first.Load())
	}
	r.wait(ListQuery{Service: r.svc}, 20)
	if p, _ := r.s.List(r.ctx, r.pid, r.env, ListQuery{Source: URLSource(u.ID)}); len(p.Items) != 20 {
		t.Fatalf("capture URL kept %d of 20", len(p.Items))
	}
}

// A capture URL answers at once and forwards with retries until a 2xx.
func TestCaptureURLForwards(t *testing.T) {
	r := newRig(t, map[string]any{"inspector.forward.backoff": 100})
	var n atomic.Int64
	_, _ = r.service(func(w http.ResponseWriter, req *http.Request) {
		if n.Add(1) < 3 {
			w.WriteHeader(503)
		}
	})
	u := &CaptureURL{Env: r.env, Project: r.pid, Status: 202, Targets: []CaptureForwardTarget{{Service: r.svc, Path: "/in"}}}
	tok, err := r.s.SaveURL(r.ctx, u, false)
	if err != nil {
		t.Fatal(err)
	}
	r.run()
	res := httptest.NewRecorder()
	r.s.ServeHTTP(res, httptest.NewRequest(http.MethodPost, PathPrefix+tok, strings.NewReader("{}")))
	if res.Code != 202 {
		t.Fatal(res.Code)
	}
	var ans struct{ ID string }
	_ = json.Unmarshal(res.Body.Bytes(), &ans)
	deadline := time.Now().Add(10 * time.Second)
	for {
		fw, _ := r.s.Forwards(r.ctx, r.pid, ans.ID)
		if len(fw) == 1 && fw[0].State == "done" {
			if fw[0].Attempts != 3 {
				t.Fatalf("%+v", fw)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("forward not done: %+v", fw)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestValidateRules(t *testing.T) {
	errs := ValidateRules([]CaptureRule{{Path: "x"}, {Path: "/a?b"}, {Path: "/ok"}, {Path: "/ok"}, {Path: "/n", KeepCount: -1}}, 3)
	if len(errs) != 5 {
		t.Fatalf("%d: %v", len(errs), errs)
	}
}

// A lower number of recordings deletes only what somebody was told: one that
// comes from a project file leaves the others until they reach their age.
func TestLowerCount(t *testing.T) {
	r := newRig(t, nil)
	r.run()
	url, _ := r.service(echo)
	for i := range 5 {
		post(t, fmt.Sprintf("%s/hooks/%d", url, i), strings.NewReader("{}"))
		r.wait(ListQuery{Service: r.svc, Search: fmt.Sprintf("/hooks/%d", i)}, 1)
	}
	count := func() int {
		p, err := r.s.List(r.ctx, r.pid, r.env, ListQuery{Service: r.svc})
		if err != nil {
			t.Fatal(err)
		}
		return len(p.Items)
	}
	ref := config.Ref{Scope: config.ScopeProject, ID: r.pid}
	now, err := r.cfg.With(ref, SetKeepCount.Key, 2)
	if err != nil {
		t.Fatal(err)
	}
	ls, err := r.s.Less(r.ctx, now, r.cfg, false)
	if err != nil || len(ls) != 1 || ls[0].Count != 3 || ls[0].Resource != r.svc || ls[0].Bytes == 0 || count() != 5 {
		t.Fatalf("%+v %v, %d are left", ls, err, count())
	}
	was, _ := r.cfg.With(ref, SetKeepCount.Key, nil)
	if err := r.cfg.Set(ref, SetKeepCount.Key, 2, ""); err != nil {
		t.Fatal(err)
	}
	post(t, url+"/hooks/more", strings.NewReader("{}")) // nobody was asked yet: one comes, one goes
	r.wait(ListQuery{Service: r.svc, Search: "/hooks/more"}, 1)
	if n := count(); n != 5 {
		t.Fatalf("%d are left, want 5", n)
	}
	if _, err := r.s.Less(r.ctx, r.cfg, was, true); err != nil || count() != 2 {
		t.Fatalf("%d are left (%v), want 2", count(), err)
	}
}
