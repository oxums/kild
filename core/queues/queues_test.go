package queues

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dataapi"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/projdb"
	"github.com/lu2000luk/kild/core/queue"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	queuev1 "github.com/lu2000luk/kild/gen/kild/queue/v1"
)

type qrig struct {
	t   *testing.T
	ctx context.Context
	st  store.Store
	cfg *config.Resolver
	svc *Service
	db  *projdb.Manager
	pid string

	mu    sync.Mutex
	clock time.Time
}

func newQRig(t *testing.T) *qrig {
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
	r := &qrig{t: t, ctx: ctx, st: st, cfg: cfg, db: db, pid: p.ID, clock: time.Now()}
	r.svc = New(Options{Store: st, Config: cfg, Log: slog.New(slog.DiscardHandler), DB: db, Now: r.now,
		Head: func(ctx context.Context, env string) (*domain.Document, error) {
			rev, err := st.GetRevision(ctx, env, 0)
			if err != nil {
				return nil, err
			}
			return rev.Document, nil
		},
		Envs: func(ctx context.Context) []string {
			envs, _ := st.ListEnvironments(ctx, p.ID)
			out := make([]string, len(envs))
			for i, e := range envs {
				out[i] = e.ID
			}
			return out
		},
		EnvOf: func(ctx context.Context, id string) (string, error) {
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
		},
	})
	return r
}

func (r *qrig) now() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.clock
}

func (r *qrig) advance(d time.Duration) {
	r.mu.Lock()
	r.clock = r.clock.Add(d)
	r.mu.Unlock()
}

func (r *qrig) set(key string, v any) {
	r.t.Helper()
	if err := r.cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, "test"); err != nil {
		r.t.Fatal(err)
	}
}

func queueRes(name string, cfg map[string]any) *domain.Resource {
	sp, _ := json.Marshal(map[string]any{"config": cfg})
	return &domain.Resource{Kind: domain.KindQueue, Name: name, Spec: sp}
}

func (r *qrig) env(name string, res map[string]*domain.Resource) *domain.Environment {
	r.t.Helper()
	doc := domain.NewDocument()
	for id, x := range res {
		doc.Resources[id] = x
	}
	e := &domain.Environment{ProjectID: r.pid, Name: name}
	if err := r.st.CreateEnvironment(r.ctx, e, doc); err != nil {
		r.t.Fatal(err)
	}
	return e
}

// apply writes doc as e's next revision with mutate applied.
func (r *qrig) apply(e *domain.Environment, mutate func(doc *domain.Document)) {
	r.t.Helper()
	rev, err := r.st.GetRevision(r.ctx, e.ID, 0)
	if err != nil {
		r.t.Fatal(err)
	}
	doc := rev.Document
	mutate(doc)
	if _, err := r.st.AppendRevision(r.ctx, e.ID, rev.Number, doc, "test"); err != nil {
		r.t.Fatal(err)
	}
}

func (r *qrig) reconcile(e *domain.Environment) {
	r.t.Helper()
	if err := r.svc.Reconcile(r.ctx, e.ID); err != nil {
		r.t.Fatal(err)
	}
}

func (r *qrig) publish(id string, bodies ...string) {
	r.t.Helper()
	q, err := r.svc.Get(r.ctx, id)
	if err != nil {
		r.t.Fatal(err)
	}
	msgs := make([]*queuev1.OutMessage, len(bodies))
	for i, b := range bodies {
		msgs[i] = &queuev1.OutMessage{Body: []byte(b), ContentType: "text/plain"}
	}
	if _, err := q.Backend.Publish(r.ctx, connect.NewRequest(&queuev1.PublishRequest{Queue: q.StoreName(), Messages: msgs})); err != nil {
		r.t.Fatal(err)
	}
}

func (r *qrig) stats(project, id string) (*queuev1.StatsResponse, error) {
	res, err := r.svc.eng.Stats(r.ctx, connect.NewRequest(&queuev1.StatsRequest{Queue: Name(project, id)}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// TestDeleteWithMessages (edge 12): deleting a queue keeps its messages for
// queue.delete_grace (the dashboard shows the count first); undoing the
// delete inside it brings them back; past it they are erased.
func TestDeleteWithMessages(t *testing.T) {
	r := newQRig(t)
	e := r.env("production", map[string]*domain.Resource{"res_q1": queueRes("orders", nil)})
	r.reconcile(e)
	r.publish("res_q1", "a", "b", "c")
	keep := r.doc(e).Resources["res_q1"]

	r.apply(e, func(doc *domain.Document) { delete(doc.Resources, "res_q1") })
	r.reconcile(e)
	rec, err := r.svc.Record(r.ctx, "res_q1")
	if err != nil || rec.DeletedAt == nil {
		t.Fatalf("after delete the record should be a tombstone: %+v %v", rec, err)
	}
	if st, err := r.stats(r.pid, "res_q1"); err != nil || st.Ready != 3 {
		t.Fatalf("messages inside the grace period: %v %v, want 3 kept", st, err)
	}

	r.apply(e, func(doc *domain.Document) { doc.Resources["res_q1"] = keep }) // undo
	r.reconcile(e)
	if rec, _ := r.svc.Record(r.ctx, "res_q1"); rec == nil || rec.DeletedAt != nil {
		t.Fatalf("undo should clear the tombstone: %+v", rec)
	}
	if st, err := r.stats(r.pid, "res_q1"); err != nil || st.Ready != 3 {
		t.Fatalf("after undo: %v %v, want the 3 messages back", st, err)
	}

	r.apply(e, func(doc *domain.Document) { delete(doc.Resources, "res_q1") })
	r.reconcile(e)
	r.advance(SetGrace.Get(r.cfg, nil) + time.Minute)
	r.reconcile(e)
	if _, err := r.stats(r.pid, "res_q1"); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("past the grace period the queue should be erased: %v", err)
	}
	if _, err := r.svc.Record(r.ctx, "res_q1"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the record should be gone: %v", err)
	}
}

func (r *qrig) doc(e *domain.Environment) *domain.Document {
	r.t.Helper()
	rev, err := r.st.GetRevision(r.ctx, e.ID, 0)
	if err != nil {
		r.t.Fatal(err)
	}
	return rev.Document
}

// TestPreviewEmpty (edge 18): a preview or cloned environment gets its own,
// empty queue (resource ids are per environment), never the base's messages.
func TestPreviewEmpty(t *testing.T) {
	r := newQRig(t)
	base := r.env("production", map[string]*domain.Resource{"res_q1": queueRes("orders", nil)})
	r.reconcile(base)
	r.publish("res_q1", "a", "b")
	preview := r.env("pr-7", map[string]*domain.Resource{"res_q2": queueRes("orders", nil)})
	r.reconcile(preview)
	st, err := r.stats(r.pid, "res_q2")
	if err != nil || st.Ready != 0 || st.Published != 0 {
		t.Fatalf("the preview's queue: %v %v, want empty", st, err)
	}
	if st, _ := r.stats(r.pid, "res_q1"); st.Ready != 2 {
		t.Errorf("the base keeps its messages: %d", st.Ready)
	}
}

// TestSettingsApplied: a queue's config is applied on reconcile, over the defaults.
func TestSettingsApplied(t *testing.T) {
	r := newQRig(t)
	r.set(SetDedup.Key, 60_000)
	e := r.env("production", map[string]*domain.Resource{"res_q1": queueRes("orders", map[string]any{"visibility": 5000, "maxAttempts": 2})})
	r.reconcile(e)
	q, err := r.svc.Get(r.ctx, "res_q1")
	if err != nil {
		t.Fatal(err)
	}
	if q.Settings.VisibilityMs != 5000 || q.Settings.MaxAttempts != 2 || q.Settings.DedupWindowMs != 60_000 {
		t.Errorf("settings: %+v", q.Settings)
	}
	r.apply(e, func(doc *domain.Document) { doc.Resources["res_q1"] = queueRes("orders", map[string]any{"visibility": 7000}) })
	r.reconcile(e)
	rec, _ := r.svc.Record(r.ctx, "res_q1")
	if !strings.Contains(string(rec.Settings), "7000") {
		t.Errorf("a changed config is applied: %s", rec.Settings)
	}
}

// TestLongPollWaiters (edge 13, the data API side): waiting pulls past
// queue.pull.max_waiters get 429 with Retry-After; a pull that does not wait
// is never refused; a waiting pull ends when its client leaves.
func TestLongPollWaiters(t *testing.T) {
	r := newQRig(t)
	r.set(SetMaxWaiters.Key, 1)
	e := r.env("production", map[string]*domain.Resource{"res_q1": queueRes("orders", nil)})
	r.reconcile(e)
	res := dataapi.Resource{ID: "res_q1", Env: e.ID, Project: r.pid, Kind: domain.KindQueue, Name: "orders"}

	ctx, cancel := context.WithCancel(r.ctx)
	done := make(chan int)
	go func() {
		req := httptest.NewRequestWithContext(ctx, "POST", "/v1/data/queues/res_q1/pull", strings.NewReader(`{"waitMs":20000}`))
		w := httptest.NewRecorder()
		r.svc.dataPull(w, req, res)
		done <- w.Code
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.svc.mu.Lock()
		n := r.svc.waiters
		r.svc.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the first pull never started waiting")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := r.svc.Consumers("res_q1"); len(got) != 1 || !got[0].Waiting {
		t.Errorf("the waiting pull is listed as a consumer: %+v", got)
	}
	req := httptest.NewRequest("POST", "/v1/data/queues/res_q1/pull", strings.NewReader(`{"waitMs":1000}`))
	w := httptest.NewRecorder()
	r.svc.dataPull(w, req, res)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), "queue.pull.max_waiters") {
		t.Errorf("second waiting pull: %d %s", w.Code, w.Body.String())
	}
	req = httptest.NewRequest("POST", "/v1/data/queues/res_q1/pull", strings.NewReader(`{}`))
	w = httptest.NewRecorder()
	r.svc.dataPull(w, req, res)
	if w.Code != http.StatusOK {
		t.Errorf("a pull that does not wait: %d %s", w.Code, w.Body.String())
	}
	start := time.Now()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a cancelled long poll did not end")
	}
	if time.Since(start) > 3*time.Second {
		t.Errorf("cancel took %s", time.Since(start))
	}
	r.svc.mu.Lock()
	n := r.svc.waiters
	r.svc.mu.Unlock()
	if n != 0 {
		t.Errorf("waiter slots leaked: %d", n)
	}
}

// TestDataRoutes: publish (raw and batch, binary), pull, ack with stale
// receipts, nack and extend through the HTTP handlers.
func TestDataRoutes(t *testing.T) {
	r := newQRig(t)
	e := r.env("production", map[string]*domain.Resource{"res_q1": queueRes("orders", map[string]any{"visibility": 1000})})
	r.reconcile(e)
	res := dataapi.Resource{ID: "res_q1", Env: e.ID, Project: r.pid, Kind: domain.KindQueue, Name: "orders"}
	call := func(h dataapi.Handler, body string, hdr map[string]string) (int, map[string]any) {
		req := httptest.NewRequest("POST", "/", strings.NewReader(body))
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h(w, req, res)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	bin := string([]byte{0, 1, 2, 255})
	if code, out := call(r.svc.dataPublish, bin, map[string]string{"Content-Type": "application/octet-stream"}); code != 201 || out["id"] == "" {
		t.Fatalf("raw publish: %d %v", code, out)
	}
	if code, out := call(r.svc.dataBatch, `{"messages":[{"body":{"n":1}},{"data":"aGk="}]}`, nil); code != 201 || len(out["ids"].([]any)) != 2 {
		t.Fatalf("batch: %d %v", code, out)
	}
	if code, _ := call(r.svc.dataBatch, `{"messages":[{"body":{"n":1}},{}]}`, nil); code != 400 {
		t.Errorf("a batch with an empty message: %d, want 400 and nothing stored", code)
	}
	code, out := call(r.svc.dataPull, `{"max":10}`, nil)
	if code != 200 {
		t.Fatalf("pull: %d %v", code, out)
	}
	msgs := out["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("pulled %d, want 3 (the bad batch stored nothing)", len(msgs))
	}
	first := msgs[0].(map[string]any)
	if first["data"] != "AAEC/w==" {
		t.Errorf("binary body round trip: %v", first)
	}
	if second := msgs[1].(map[string]any); second["body"] == nil {
		t.Errorf("a JSON body comes back as JSON: %v", second)
	}
	r1 := first["receipt"].(string)
	r2 := msgs[1].(map[string]any)["receipt"].(string)
	r3 := msgs[2].(map[string]any)["receipt"].(string)
	if code, out := call(r.svc.dataAck, `{"receipts":["`+r1+`"]}`, nil); code != 200 || out["results"].([]any)[0] != "acked" {
		t.Errorf("ack: %d %v", code, out)
	}
	if code, out := call(r.svc.dataAck, `{"receipts":["`+r1+`"]}`, nil); code != 200 || out["results"].([]any)[0] != "gone" {
		t.Errorf("acking twice is fine (gone): %d %v", code, out)
	}
	if code, out := call(r.svc.dataExtend, `{"receipt":"`+r2+`","visibilityMs":60000}`, nil); code != 200 || out["visibleUntil"] == nil {
		t.Errorf("extend: %d %v", code, out)
	}
	if code, out := call(r.svc.dataNack, `{"receipt":"`+r3+`","delayMs":0,"error":"boom"}`, nil); code != 200 || out["dead"] != false {
		t.Errorf("nack: %d %v", code, out)
	}
	// r3 was given back: its receipt is stale for an ack once it is pulled again
	r.advance(2 * time.Second)
	if code, out := call(r.svc.dataPull, `{"max":10}`, nil); code != 200 || len(out["messages"].([]any)) != 1 {
		t.Fatalf("redelivery: %d %v", code, out)
	}
	if code, out := call(r.svc.dataAck, `{"receipts":["`+r3+`"]}`, nil); code != 409 || out["results"].([]any)[0] != "stale" {
		t.Errorf("stale receipt: %d %v, want 409 with results", code, out)
	}
	if code, out := call(r.svc.dataNack, `{"receipt":"`+r3+`"}`, nil); code != 409 {
		t.Errorf("nack with a stale receipt: %d %v, want 409", code, out)
	}
	req := httptest.NewRequest("GET", "/", nil)
	w := httptest.NewRecorder()
	r.svc.dataStats(w, req, res)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"inflight":2`) {
		t.Errorf("stats: %d %s", w.Code, w.Body.String())
	}
	if code, out := call(r.svc.dataPublish, "x", map[string]string{"Kild-Delay": "soon"}); code != 400 || !strings.Contains(out["detail"].(string), "Kild-Delay") {
		t.Errorf("a bad header: %d %v", code, out)
	}
}

// TestPushTargetStates (edge 14): a target that is not running is waited for
// without using an attempt; a failing target nacks with backoff; a deleted
// target pauses delivery and says so; a 2xx acks.
func TestPushTargetStates(t *testing.T) {
	r := newQRig(t)
	r.svc.o.Now, r.svc.eng.Now = nil, nil // real time: retries must come due
	r.set(SetPushIdle.Key, 100)
	r.set(SetPushPoll.Key, 20)
	var asleep atomic.Bool
	asleep.Store(true)
	var status atomic.Int64
	status.Store(500)
	var got sync.Map
	r.svc.o.Target = func(_ context.Context, _, resID string, _ Push) (Sender, error) {
		if resID == "res_gone" {
			return nil, ErrTargetGone
		}
		if asleep.Load() {
			return nil, errors.New("web is not running: deploy it, or resume it if it was paused")
		}
		return func(_ context.Context, d Delivery) (int, error) {
			got.LoadOrStore(d.Message.Id, d.Message.Attempts)
			return int(status.Load()), nil
		}, nil
	}
	svc := &domain.Resource{Kind: domain.KindService, Name: "web"}
	e := r.env("production", map[string]*domain.Resource{
		"res_web": svc,
		"res_q1":  queueRes("orders", map[string]any{"push": []map[string]any{{"target": "res_web"}}, "retry": map[string]any{"base": 10, "max": 10}, "maxAttempts": 5}),
		"res_q2":  queueRes("emails", map[string]any{"push": []map[string]any{{"target": "res_nope"}}}),
	})
	ctx, cancel := context.WithCancel(r.ctx)
	defer cancel()
	go r.svc.Run(ctx)
	waitFor(t, func() bool { _, ok := r.svc.cached("res_q1"); return ok })
	r.publish("res_q1", "hello")

	waitFor(t, func() bool { return pushState(r.svc, "res_q1", "res_web").State == "waiting" })
	if m := pushState(r.svc, "res_q1", "res_web").Message; !strings.Contains(m, "not running") || !strings.Contains(m, "no attempt") {
		t.Errorf("waiting message: %q", m)
	}
	if st, _ := r.stats(r.pid, "res_q1"); st.Inflight != 0 || st.Ready != 1 {
		t.Errorf("nothing is pulled while the target sleeps: %+v", st)
	}
	asleep.Store(false) // woke up, but answers 500
	waitFor(t, func() bool { return pushState(r.svc, "res_q1", "res_web").Failed >= 2 })
	if v, ok := got.Load(firstKey(&got)); !ok || v.(uint32) != 1 {
		t.Errorf("the first delivery is attempt 1 (the sleep used none): %v", v)
	}
	if ps := pushState(r.svc, "res_q1", "res_web"); !strings.Contains(ps.LastError, "500") {
		t.Errorf("last error: %q", ps.LastError)
	}
	status.Store(204)
	waitFor(t, func() bool { return pushState(r.svc, "res_q1", "res_web").Delivered == 1 })
	waitFor(t, func() bool { st, _ := r.stats(r.pid, "res_q1"); return st.Ready+st.Inflight == 0 })

	if ps := pushState(r.svc, "res_q2", "res_nope"); ps.State != "paused" || !strings.Contains(ps.Message, "deleted") {
		t.Errorf("a missing target pauses delivery and says so: %+v", ps)
	}
	// the target is deleted while the queue pushes to it
	r.apply(e, func(doc *domain.Document) { delete(doc.Resources, "res_web") })
	r.reconcile(e)
	if ps := pushState(r.svc, "res_q1", "res_web"); ps.State != "paused" || !strings.Contains(ps.Message, "deleted") {
		t.Errorf("deleted target: %+v", ps)
	}
	r.publish("res_q1", "kept")
	time.Sleep(200 * time.Millisecond)
	if st, _ := r.stats(r.pid, "res_q1"); st.Ready != 1 {
		t.Errorf("messages wait while paused: %+v", st)
	}
}

func firstKey(m *sync.Map) any {
	var k any
	m.Range(func(key, _ any) bool { k = key; return false })
	return k
}

func pushState(s *Service, q, target string) PushState {
	for _, p := range s.PushStates(q) {
		if p.Target == target {
			return p
		}
	}
	return PushState{}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestOldFunctionQueues (edge 20): names that are not queue resources stay
// on the table queue and work as before; a name that is a queue resource
// goes to it; table messages of that name move into it exactly once, even
// when a move is interrupted and run again.
func TestOldFunctionQueues(t *testing.T) {
	r := newQRig(t)
	r.svc.o.Now, r.svc.eng.Now = nil, nil // the table queue runs on real time
	e := r.env("production", map[string]*domain.Resource{"res_q1": queueRes("orders", nil)})
	r.reconcile(e)
	table := &queue.Table{Store: r.st, Config: r.cfg}
	router := &Router{Legacy: table, Service: func() *Service { return r.svc }}

	// an old queue: the table
	if _, err := router.Send(r.ctx, queue.Scoped(e.ID, "jobs"), []string{`{"a":1}`}, 0, 0); err != nil {
		t.Fatal(err)
	}
	ms, err := router.Receive(r.ctx, queue.Scoped(e.ID, "jobs"), 10, time.Minute)
	if err != nil || len(ms) != 1 {
		t.Fatalf("table receive: %v %v", ms, err)
	}
	if err := router.Ack(r.ctx, queue.Scoped(e.ID, "jobs"), ms[0]); err != nil {
		t.Errorf("table ack: %v", err)
	}
	if st, _ := r.stats(r.pid, "res_q1"); st.Published != 0 {
		t.Errorf("a table queue's message reached the resource: %+v", st)
	}

	// the queue resource, by name and by id
	if _, err := router.Send(r.ctx, queue.Scoped(e.ID, "orders"), []string{"x"}, 0, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := router.Send(r.ctx, queue.Scoped(e.ID, "res_q1"), []string{"y"}, 0, 0); err != nil {
		t.Fatal(err)
	}
	ms, err = router.Receive(r.ctx, queue.Scoped(e.ID, "orders"), 10, time.Minute)
	if err != nil || len(ms) != 2 || ms[0].Receipt == "" {
		t.Fatalf("resource receive: %+v %v", ms, err)
	}
	if n, err := router.Extend(r.ctx, queue.Scoped(e.ID, "orders"), ms, time.Minute); n != 2 || err != nil {
		t.Errorf("resource extend: %d %v", n, err)
	}
	if err := router.Nack(r.ctx, queue.Scoped(e.ID, "orders"), ms[1], 0, "retry"); err != nil {
		t.Errorf("resource nack: %v", err)
	}
	if n, err := router.Extend(r.ctx, queue.Scoped(e.ID, "orders"), ms, time.Minute); n != 1 || err != nil {
		t.Errorf("extending one that was given back: %d %v, want the other one only", n, err)
	}
	if err := router.Ack(r.ctx, queue.Scoped(e.ID, "orders"), ms[1]); !queue.IsLost(err) {
		t.Errorf("acking a given-back message: %v, want lost (store.ErrConflict)", err)
	}

	// a batch the table delivered before the resource had its name
	if _, err := table.Send(r.ctx, queue.Scoped(e.ID, "orders"), []string{"early"}, 0, 0); err != nil {
		t.Fatal(err)
	}
	early, err := table.Receive(r.ctx, queue.Scoped(e.ID, "orders"), 10, time.Minute)
	if err != nil || len(early) != 1 {
		t.Fatal(early, err)
	}
	if n, err := router.Extend(r.ctx, queue.Scoped(e.ID, "orders"), early, time.Minute); n != 1 || err != nil {
		t.Errorf("extending the table's: %d %v", n, err)
	}
	if err := router.Ack(r.ctx, queue.Scoped(e.ID, "orders"), early[0]); err != nil {
		t.Errorf("acking the table's: %v", err)
	}

	// table messages waiting under the resource's name: moved once
	for i := range 3 {
		if _, err := table.Send(r.ctx, queue.Scoped(e.ID, "orders"), []string{string(rune('a' + i))}, 0, 0); err != nil {
			t.Fatal(err)
		}
	}
	before, _ := r.stats(r.pid, "res_q1")
	// an interrupted move: published, but the table delete never happened
	rows, err := r.st.ReceiveQueueMessages(r.ctx, queue.Scoped(e.ID, "orders"), "crash", 10, time.Now(), time.Millisecond)
	if err != nil || len(rows) != 3 {
		t.Fatal(rows, err)
	}
	q, _ := r.svc.Get(r.ctx, "res_q1")
	for _, m := range rows {
		if _, err := q.Backend.Publish(r.ctx, connect.NewRequest(&queuev1.PublishRequest{Queue: q.StoreName(), DedupWindowMs: u32(moveDedup.Milliseconds()),
			Messages: []*queuev1.OutMessage{{Body: []byte(m.Body), DedupId: "legacy:" + m.ID, DelayMs: -1}}})); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(5 * time.Millisecond) // the crashed lease runs out
	args, _ := json.Marshal(moveArgs{Env: e.ID, Name: "orders", Queue: "res_q1"})
	for range 2 {
		if err := r.svc.MoveJob(r.ctx, &domain.Job{ID: "job_1", Args: args}); err != nil {
			t.Fatal(err)
		}
	}
	after, _ := r.stats(r.pid, "res_q1")
	if after.Published-before.Published != 3 {
		t.Errorf("moved %d messages, want 3 (deduplicated across the crash)", after.Published-before.Published)
	}
	if left, _ := r.st.QueueStats(r.ctx, e.ID+"/", time.Now().Add(time.Hour)); len(left) > 0 && left[0].Ready+left[0].Inflight > 0 {
		t.Errorf("table messages left behind: %+v", left)
	}

	// the reconcile books the move by itself
	if _, err := table.Send(r.ctx, queue.Scoped(e.ID, "orders"), []string{"late"}, 0, 0); err != nil {
		t.Fatal(err)
	}
	r.reconcile(e)
	jobs, err := r.st.ListJobs(r.ctx, store.JobFilter{}, store.Page{Limit: 10})
	if err != nil || len(jobs.Items) == 0 || jobs.Items[0].Kind != JobMove {
		t.Errorf("reconcile booked no move: %+v %v", jobs, err)
	}
}

// TestStatsSampling (edge 16 at the service level): samples turn counter
// deltas into rates and age the oldest message; a reset store gives 0, not a negative rate.
func TestStatsSampling(t *testing.T) {
	t0 := time.Unix(1000, 0)
	prev := SampleOf(t0, &queuev1.StatsResponse{Published: 10, Acked: 4}, nil)
	cur := SampleOf(t0.Add(10*time.Second), &queuev1.StatsResponse{Ready: 3, Published: 30, Acked: 14, OldestReadyMs: t0.UnixMilli()}, &prev)
	if cur.Published != 2 || cur.Acked != 1 || cur.OldestAgeMs != 10_000 {
		t.Errorf("rates: %+v", cur)
	}
	reset := SampleOf(t0.Add(20*time.Second), &queuev1.StatsResponse{Published: 1}, &cur)
	if reset.Published != 0 {
		t.Errorf("a reset counter gives %v", reset.Published)
	}
	var rg ring
	for i := range 5 {
		rg.add(Sample{Ready: uint64(i)}, 3)
	}
	l := rg.list()
	if len(l) != 3 || l[0].Ready != 2 || l[2].Ready != 4 {
		t.Errorf("ring keeps the newest 3 in order: %+v", l)
	}
}
