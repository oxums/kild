package chatops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	chatv1 "github.com/lu2000luk/kild/gen/kild/chat/v1"
	"github.com/lu2000luk/kild/gen/kild/chat/v1/chatv1connect"
	"github.com/lu2000luk/kild/plugins/chat/fake"
)

// The edge cases of docs/30-p3b-build.md, chat. The platform is chat/fake
// (fake.Memory behind a real connect server, signed requests as the platform
// signs them); the API is a recorded stand-in, since core/api's own tests
// cover the handlers the commands reach.

const inst = "chat1"

type comps struct {
	cl chatv1connect.ChatServiceClient
}

func (c comps) Instances(context.Context, string) ([]*domain.ComponentInstance, error) {
	return []*domain.ComponentInstance{{ID: inst, Kind: Kind, Component: "chat/fake", Name: "Fake", Enabled: true}}, nil
}

func (c comps) Chat(id string) (chatv1connect.ChatServiceClient, error) {
	if id != inst {
		return nil, errors.New("no instance " + id)
	}
	return c.cl, nil
}

// fakeAPI answers Service.API calls through h and records them.
type fakeAPI struct {
	mu    sync.Mutex
	calls []string // "user METHOD path"
	h     func(u *domain.User, method, path string, body any) (int, any)
}

func (f *fakeAPI) Call(_ context.Context, u *domain.User, method, path string, body any) (int, []byte) {
	f.mu.Lock()
	f.calls = append(f.calls, u.Name+" "+method+" "+path)
	h := f.h
	f.mu.Unlock()
	if h == nil {
		return 404, []byte(`{"title":"Not Found","status":404}`)
	}
	st, v := h(u, method, path, body)
	b, _ := json.Marshal(v)
	return st, b
}

func (f *fakeAPI) seen(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) || strings.Contains(c, " "+prefix) {
			out = append(out, c)
		}
	}
	return out
}

type sends struct {
	mu sync.Mutex
	ns []notify.Notification
}

func (s *sends) Send(_ context.Context, n notify.Notification) error {
	s.mu.Lock()
	s.ns = append(s.ns, n)
	s.mu.Unlock()
	return nil
}

func (s *sends) count(event string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, x := range s.ns {
		if x.Event == event {
			n++
		}
	}
	return n
}

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type world struct {
	t       *testing.T
	ctx     context.Context
	st      store.Store
	cfg     *config.Resolver
	mem     *fake.Memory
	cl      chatv1connect.ChatServiceClient
	api     *fakeAPI
	sent    *sends
	logs    *lockedBuf
	svc     *Service
	clockMu sync.Mutex
	clock   time.Time

	ada, bob, admin, off *domain.User
	proj                 *domain.Project
	prod                 *domain.Environment
	resID                string
}

func (w *world) now() time.Time {
	w.clockMu.Lock()
	defer w.clockMu.Unlock()
	return w.clock
}

func (w *world) advance(d time.Duration) {
	w.clockMu.Lock()
	w.clock = w.clock.Add(d)
	w.clockMu.Unlock()
}

func newWorld(t *testing.T, settings map[string]any) *world {
	t.Helper()
	ctx := context.Background()
	if settings == nil {
		settings = map[string]any{}
	}
	cfg := config.NewResolver(nil, settings)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "k.db"), Config: cfg})
	must(t, err)
	t.Cleanup(func() { _ = st.Close() })
	w := &world{t: t, ctx: ctx, st: st, cfg: cfg, clock: time.Now().UTC().Truncate(time.Second), api: &fakeAPI{}, sent: &sends{}, logs: &lockedBuf{}}

	w.mem = fake.NewMemory("", "ops", "deploys")
	w.mem.SetNow(w.now)
	mux := http.NewServeMux()
	mux.Handle(chatv1connect.NewChatServiceHandler(fake.Handler(w.mem)))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	w.cl = chatv1connect.NewChatServiceClient(srv.Client(), srv.URL)

	mk := func(name string, role domain.InstanceRole) *domain.User {
		u := &domain.User{Email: name + "@example.com", Name: name, Role: role}
		must(t, st.CreateUser(ctx, u))
		return u
	}
	w.ada, w.bob, w.admin = mk("ada", domain.InstanceUser), mk("bob", domain.InstanceUser), mk("root", domain.InstanceAdmin)
	off := time.Now().Add(-time.Hour)
	w.off = &domain.User{Email: "off@example.com", Name: "off", Role: domain.InstanceUser, DisabledAt: &off}
	must(t, st.CreateUser(ctx, w.off))

	ws := &domain.Workspace{Name: "Team", Slug: "team"}
	must(t, st.CreateWorkspace(ctx, ws, w.ada.ID))
	must(t, st.PutMembership(ctx, &domain.Membership{Scope: domain.MemberOfWorkspace, ScopeID: ws.ID, UserID: w.bob.ID, Role: string(domain.WorkspaceMember)}))
	w.proj = &domain.Project{WorkspaceID: ws.ID, Name: "shop"}
	must(t, st.CreateProject(ctx, w.proj))
	w.resID = domain.NewID("res")
	doc := domain.NewDocument()
	doc.Resources[w.resID] = &domain.Resource{Kind: domain.KindService, Name: "web", Hostname: "web"}
	w.prod = &domain.Environment{ProjectID: w.proj.ID, Name: "production", Protected: true}
	must(t, st.CreateEnvironment(ctx, w.prod, doc))

	w.svc = w.service()
	return w
}

// service builds a Service over the world (a second one is a restart).
func (w *world) service() *Service {
	return New(&Service{Store: w.st, Config: w.cfg, Components: comps{w.cl}, API: w.api, Notify: w.sent,
		Redact: func(context.Context, string) (func(string) string, error) {
			return func(s string) string { return strings.ReplaceAll(s, "hunter2", "[REDACTED]") }, nil
		},
		PublicURL: func() string { return "https://kild.example.com" },
		Log:       slog.New(slog.NewTextHandler(w.logs, nil)), Now: w.now})
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// signed sends a request as the platform does, signed at the world's clock.
func (w *world) signed(q fake.Request, at time.Time) Answer {
	body, _ := json.Marshal(q)
	ts := at.Unix()
	return w.svc.Ingest(w.ctx, inst, http.MethodPost, map[string]string{"x-fake-timestamp": strconv.FormatInt(ts, 10), "x-fake-signature": fake.Sign("", ts, body)}, body)
}

func who(chatUser string) fake.Who { return fake.Who{ID: "u-" + chatUser, Name: chatUser} }

func (w *world) cmd(id, chatUser, text string) Answer {
	return w.signed(fake.Request{Type: "command", ID: id, User: who(chatUser), Team: fake.Who{ID: "t1", Name: "Team"}, Channel: fake.Who{ID: "ops", Name: "ops"}, Text: text}, w.now())
}

func (w *world) press(id, chatUser, action string) Answer {
	return w.signed(fake.Request{Type: "button", ID: id, User: who(chatUser), Team: fake.Who{ID: "t1", Name: "Team"}, Channel: fake.Who{ID: "ops", Name: "ops"}, Action: action, Message: "m1"}, w.now())
}

// reply is the answer given to interaction id (after w.svc.Wait).
func (w *world) reply(id string) *fake.Reply {
	w.t.Helper()
	w.svc.Wait()
	for _, r := range w.mem.Replies() {
		if r.Token == "rt_"+id {
			return &r
		}
	}
	w.t.Fatalf("no answer to %s; replies: %+v", id, w.mem.Replies())
	return nil
}

// link links a chat user to u through the one-time link.
func (w *world) link(chatUser string, u *domain.User) {
	w.t.Helper()
	tok := w.linkToken(chatUser)
	_, err := w.svc.ConfirmLink(w.ctx, u, tok)
	must(w.t, err)
}

func (w *world) linkToken(chatUser string) string {
	w.t.Helper()
	m, err := w.svc.startLink(w.ctx, inst, "fake", &chatv1.Interaction{UserId: "u-" + chatUser, UserName: chatUser, TeamId: "t1", TeamName: "Team"})
	must(w.t, err)
	u, err := url.Parse(m.Link)
	if err != nil || u.Query().Get("token") == "" {
		w.t.Fatalf("no token in the link answer: %+v", m)
	}
	return u.Query().Get("token")
}

func has(t *testing.T, what, got string, want ...string) {
	t.Helper()
	for _, s := range want {
		if !strings.Contains(got, s) {
			t.Fatalf("%s: want %q in %q", what, s, got)
		}
	}
}

func text(m *chatv1.Message) string { return m.GetTitle() + "\n" + m.GetText() }

// crq is a change request the fake API keeps.
type crq struct {
	mu      sync.Mutex
	state   string
	decider string
	posts   atomic.Int32
	slow    time.Duration
}

func (c *crq) handle(u *domain.User, method, path string, _ any) (int, any) {
	switch {
	case method == http.MethodGet && path == "/v1/change-requests/crq_1":
		c.mu.Lock()
		defer c.mu.Unlock()
		v := map[string]any{"id": "crq_1", "state": c.state}
		if c.decider != "" {
			v["decider"] = map[string]string{"name": c.decider}
		}
		return 200, v
	case method == http.MethodPost && strings.HasPrefix(path, "/v1/change-requests/crq_1/"):
		c.posts.Add(1)
		time.Sleep(c.slow)
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.state != "open" {
			return 409, map[string]any{"status": 409, "title": "Conflict", "detail": "already decided"}
		}
		c.state, c.decider = map[bool]string{true: "approved", false: "rejected"}[strings.HasSuffix(path, "/approve")], u.Name
		return 200, map[string]any{}
	}
	return 404, map[string]any{"status": 404, "title": "Not Found"}
}

// 1. A forged or unsigned request is refused before anything is parsed or run.
func TestSignatureRejected(t *testing.T) {
	w := newWorld(t, nil)
	body := []byte(`{"type":"command","id":"x1","user":{"id":"u-ada"},"channel":{"id":"ops"},"text":"help"}`)
	ts := strconv.FormatInt(w.now().Unix(), 10)
	for name, h := range map[string]map[string]string{
		"unsigned": {},
		"forged":   {"x-fake-timestamp": ts, "x-fake-signature": fake.Sign("another-secret", w.now().Unix(), body)},
		"tampered": {"x-fake-timestamp": ts, "x-fake-signature": fake.Sign("", w.now().Unix(), []byte(`{"type":"ping"}`))},
	} {
		a := w.svc.Ingest(w.ctx, inst, http.MethodPost, h, body)
		if a.Status != http.StatusUnauthorized {
			t.Fatalf("%s: status %d, want 401", name, a.Status)
		}
	}
	w.svc.Wait()
	if got := w.svc.Refused(); got != 3 {
		t.Fatalf("refused %d, want 3", got)
	}
	if len(w.mem.Replies()) != 0 {
		t.Fatalf("a refused request was answered: %+v", w.mem.Replies())
	}
	l, err := w.st.ListRecords(w.ctx, store.RecordFilter{Kind: KindPending}, store.Page{Limit: 10})
	must(t, err)
	if len(l.Items) != 0 {
		t.Fatal("a refused request was remembered")
	}
	if a := w.svc.Ingest(w.ctx, "nope", http.MethodPost, nil, body); a.Status != 404 {
		t.Fatalf("unknown instance: %d", a.Status)
	}
}

// 2. The platform delivers an interaction again: it is acknowledged again and runs once.
func TestInteractionDedupe(t *testing.T) {
	w := newWorld(t, nil)
	w.link("ada", w.ada)
	c := &crq{state: "open"}
	w.api.h = c.handle
	for range 3 {
		if a := w.cmd("i1", "ada", "approve crq_1"); a.Status != 200 {
			t.Fatalf("ack %d %s", a.Status, a.Body)
		}
	}
	w.svc.Wait()
	if n := c.posts.Load(); n != 1 {
		t.Fatalf("approved %d times, want once", n)
	}
	if n := len(w.mem.Replies()); n != 1 {
		t.Fatalf("%d answers, want 1", n)
	}
}

// 4. The reply token expired before the answer was ready: a public answer is
// posted in the channel; a private one is not, the channel is told to run it again.
func TestExpiredReplyToken(t *testing.T) {
	w := newWorld(t, nil)
	w.link("ada", w.ada)
	release := make(chan struct{})
	c := &crq{state: "open"}
	w.api.h = func(u *domain.User, m, p string, b any) (int, any) {
		<-release
		if strings.Contains(p, "/logs") {
			return 200, []map[string]string{{"text": "the secret answer is 42"}}
		}
		return c.handle(u, m, p, b)
	}
	w.cmd("i1", "ada", "approve crq_1")
	w.cmd("i2", "ada", "logs web production")
	w.mem.Expire("rt_i1")
	w.advance(20 * time.Minute) // past the 15 minute reply window
	close(release)
	w.svc.Wait()
	posted := w.mem.Posted("ops")
	if len(posted) != 2 {
		t.Fatalf("posted %d in the channel, want 2: %+v", len(posted), posted)
	}
	all := text(posted[0].Message) + text(posted[1].Message)
	has(t, "channel", all, "Approved", "run it again")
	if strings.Contains(all, "42") {
		t.Fatal("a private log excerpt was posted in the channel")
	}
}

// 5. Two people press Approve at once: one approval, and the second is told who approved.
func TestApproveRace(t *testing.T) {
	w := newWorld(t, nil)
	w.link("ada", w.ada)
	w.link("bob", w.bob)
	c := &crq{state: "open", slow: 50 * time.Millisecond}
	w.api.h = c.handle
	var wg sync.WaitGroup
	for i, u := range []string{"ada", "bob"} {
		wg.Add(1)
		go func() { defer wg.Done(); w.press("p"+strconv.Itoa(i), u, "approve:crq_1") }()
	}
	wg.Wait()
	a, b := w.reply("p0"), w.reply("p1")
	if n := c.posts.Load(); n != 1 {
		t.Fatalf("%d approve calls, want 1", n)
	}
	both := text(a.Message) + "\n" + text(b.Message)
	has(t, "answers", both, "Approved", "No longer waiting", "already approved by "+c.decider)
	if !a.Private || !b.Private {
		t.Fatal("button answers are private")
	}
}

// 7. A chat user does what their Kild account may do: nothing unlinked or
// disabled, and the API's own refusal (checked at the press, as the presser).
func TestPermissionChecked(t *testing.T) {
	w := newWorld(t, nil)
	c := &crq{state: "open"}
	w.api.h = func(u *domain.User, m, p string, b any) (int, any) {
		if u.ID == w.bob.ID && m == http.MethodPost {
			return 403, map[string]any{"status": 403, "title": "Forbidden", "detail": "approving needs the approver role in production"}
		}
		return c.handle(u, m, p, b)
	}
	w.press("p1", "eve", "approve:crq_1")
	has(t, "unlinked", text(w.reply("p1").Message), "Link your Kild account first", "/link")
	if len(w.api.seen("")) != 0 {
		t.Fatal("an unlinked chat user reached the API")
	}
	w.link("off", w.off)
	w.press("p2", "off", "approve:crq_1")
	has(t, "disabled", text(w.reply("p2").Message), "The Kild account off", "disabled", "root")
	w.link("bob", w.bob)
	w.press("p3", "bob", "approve:crq_1")
	has(t, "forbidden", text(w.reply("p3").Message), "Forbidden", "approver role", "for the account bob.")
	if got := text(w.reply("p3").Message); strings.Contains(got, "@example.com") {
		t.Fatalf("the whole channel reads this, so no e-mail address: %s", got)
	}
	if got := w.api.seen("bob POST"); len(got) != 1 {
		t.Fatalf("the press must run as the presser: %v", w.api.calls)
	}
	if c.state != "open" {
		t.Fatal("a refused approval changed the request")
	}
}

// 8. One chat user links to one Kild account.
func TestOneLinkPerChatUser(t *testing.T) {
	w := newWorld(t, nil)
	t1, t2 := w.linkToken("carl"), w.linkToken("carl")
	_, err := w.svc.ConfirmLink(w.ctx, w.ada, t1)
	must(t, err)
	if _, err := w.svc.ConfirmLink(w.ctx, w.bob, t2); !errors.Is(err, ErrAlreadyLinked) {
		t.Fatalf("a second Kild account took the chat user: %v", err)
	}
	w.cmd("i1", "carl", "link")
	r := w.reply("i1")
	has(t, "link again", text(r.Message), "Already linked", "ada", "/unlink")
	if !r.Private {
		t.Fatal("link answers are private")
	}
	w.cmd("i2", "carl", "unlink")
	has(t, "unlink", text(w.reply("i2").Message), "Unlinked")
	if _, _, err := w.svc.Linked(w.ctx, inst, "u-carl"); !errors.Is(err, ErrUnlinked) {
		t.Fatalf("still linked: %v", err)
	}
}

// 9. The bot was removed from a channel: the channel is marked broken and admins are told once.
func TestChannelBroken(t *testing.T) {
	w := newWorld(t, nil)
	w.mem.Remove("ops")
	for range 2 {
		if _, err := w.svc.Post(w.ctx, inst, "ops", &chatv1.Message{Text: "hello"}); err == nil {
			t.Fatal("posting in a channel without the bot worked")
		}
	}
	b, err := w.svc.BrokenChannels(w.ctx)
	must(t, err)
	if len(b) != 1 || b[0].Channel != "ops" || b[0].Error == "" {
		t.Fatalf("broken: %+v", b)
	}
	if n := w.sent.count("chat.channel_broken"); n != 1 {
		t.Fatalf("admins told %d times, want once", n)
	}
	// A restart remembers it and does not tell again.
	w.svc = w.service()
	w.svc.loadBroken(w.ctx)
	_, _ = w.svc.Post(w.ctx, inst, "ops", &chatv1.Message{Text: "hello"})
	if n := w.sent.count("chat.channel_broken"); n != 1 {
		t.Fatalf("told again after a restart: %d", n)
	}
	// Another channel still works.
	if _, err := w.svc.Post(w.ctx, inst, "deploys", &chatv1.Message{Text: "hello"}); err != nil {
		t.Fatal(err)
	}
}

// 10. Rate limits are waited out (Retry-After), and a channel that stays
// limited gives up after chat.send.attempts.
func TestSendBackoff(t *testing.T) {
	w := newWorld(t, map[string]any{"chat.send.attempts": 3})
	w.mem.RateLimit(2, 20*time.Millisecond)
	start := time.Now()
	if _, err := w.svc.Post(w.ctx, inst, "ops", &chatv1.Message{Text: "one"}); err != nil {
		t.Fatal(err)
	}
	if w.mem.Calls() != 3 || time.Since(start) < 40*time.Millisecond {
		t.Fatalf("calls %d in %s: want 3, after two waits", w.mem.Calls(), time.Since(start))
	}
	w.mem.RateLimit(10, time.Millisecond)
	_, err := w.svc.Post(w.ctx, inst, "ops", &chatv1.Message{Text: "two"})
	if err == nil || !strings.Contains(err.Error(), "gave up after 3") {
		t.Fatalf("want gave up after 3, got %v", err)
	}
	if b, _ := w.svc.BrokenChannels(w.ctx); len(b) != 0 {
		t.Fatal("a rate limit is not a broken channel")
	}
}

// TestSendCollapse: edits of one message waiting behind a rate limit
// collapse into the newest, and the edit goes to the remembered message.
func TestSendCollapse(t *testing.T) {
	w := newWorld(t, nil)
	w.mem.RateLimit(1, 100*time.Millisecond)
	first := make(chan error, 1)
	go func() {
		_, err := w.svc.enqueue(w.ctx, &post{instance: inst, channel: "ops", collapse: "dep:1", upsert: "m|dep:1", msg: &chatv1.Message{Text: "queued"}}, true)
		first <- err
	}()
	time.Sleep(20 * time.Millisecond) // the head is waiting out the 429
	var wg sync.WaitGroup
	for _, s := range []string{"building", "deploying", "active"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = w.svc.enqueue(w.ctx, &post{instance: inst, channel: "ops", collapse: "dep:1", upsert: "m|dep:1", msg: &chatv1.Message{Text: s}}, true)
		}()
		time.Sleep(5 * time.Millisecond)
	}
	wg.Wait()
	must(t, <-first)
	p := w.mem.Posted("ops")
	if len(p) != 1 {
		t.Fatalf("one deployment is one message, got %d", len(p))
	}
	if p[0].Message.Text != "active" || p[0].Updates != 1 {
		t.Fatalf("want one edit to the newest state, got %q after %d edits", p[0].Message.Text, p[0].Updates)
	}
}

// 12. A restart while a command runs: the interaction is answered "interrupted" after it.
func TestPendingAfterRestart(t *testing.T) {
	w := newWorld(t, nil)
	w.link("ada", w.ada)
	ctx, cancel := context.WithCancel(w.ctx)
	w.svc.Start(ctx)
	release := make(chan struct{})
	c := &crq{state: "open"}
	w.api.h = func(u *domain.User, m, p string, b any) (int, any) { <-release; return c.handle(u, m, p, b) }
	w.cmd("i1", "ada", "approve crq_1")
	cancel() // the server stops while the command runs
	close(release)
	w.svc.Wait()
	if len(w.mem.Replies()) != 0 {
		t.Fatal("answered while shutting down")
	}
	w.svc = w.service()
	ctx2, cancel2 := context.WithCancel(w.ctx)
	defer func() { cancel2(); w.svc.Wait() }()
	w.svc.Start(ctx2) // answers what was pending before Start returns
	var r *fake.Reply
	for _, x := range w.mem.Replies() {
		if x.Token == "rt_i1" {
			r = &x
		}
	}
	if r == nil {
		t.Fatal("the interrupted interaction was not answered")
	}
	has(t, "after restart", text(r.Message), "Interrupted", "run it again")
	l, err := w.st.ListRecords(w.ctx, store.RecordFilter{Kind: KindPending}, store.Page{Limit: 10})
	must(t, err)
	if len(l.Items) != 0 {
		t.Fatal("the pending record stayed")
	}
}

// 15. Deploy on a protected environment asks again with an expiring button
// only the caller can press, and runs once.
func TestProductionConfirm(t *testing.T) {
	w := newWorld(t, nil)
	w.link("ada", w.ada)
	w.link("bob", w.bob)
	var deploys atomic.Int32
	w.api.h = func(_ *domain.User, m, p string, _ any) (int, any) {
		if m == http.MethodPost && p == "/v1/resources/"+w.resID+"/redeploy" {
			deploys.Add(1)
			return 202, map[string]string{"id": "dep_1"}
		}
		return 404, map[string]any{"status": 404, "title": "Not Found"}
	}
	ask := func(id string) string {
		w.cmd(id, "ada", "deploy web production")
		m := w.reply(id).Message
		has(t, "confirm", text(m), "Confirm", "protected")
		if len(m.Buttons) != 2 || !strings.HasPrefix(m.Buttons[0].ActionId, "confirm:") {
			t.Fatalf("buttons: %+v", m.Buttons)
		}
		return m.Buttons[0].ActionId
	}
	yes := ask("i1")
	if deploys.Load() != 0 {
		t.Fatal("deployed before the confirmation")
	}
	w.press("p1", "bob", yes)
	has(t, "someone else", text(w.reply("p1").Message), "Not yours")
	w.advance(6 * time.Minute)
	w.press("p2", "ada", yes)
	has(t, "expired", text(w.reply("p2").Message), "expired")
	yes = ask("i2")
	w.press("p3", "ada", yes)
	has(t, "confirmed", text(w.reply("p3").Message), "Deploying web", "dep_1")
	w.press("p4", "ada", yes)
	has(t, "twice", text(w.reply("p4").Message), "Already handled")
	if n := deploys.Load(); n != 1 {
		t.Fatalf("deployed %d times, want once", n)
	}
	// With chat.production.confirm off it runs at once.
	w2 := newWorld(t, map[string]any{"chat.production.confirm": false})
	w2.link("ada", w2.ada)
	w2.api.h = func(_ *domain.User, m, p string, _ any) (int, any) { return 202, map[string]string{"id": "dep_2"} }
	w2.cmd("i1", "ada", "deploy web production")
	has(t, "no confirm", text(w2.reply("i1").Message), "Deploying web", "dep_2")
}

// A rollback goes back to the deployment its question named, also when another one went live while
// the question waited, and only someone who may see that deployment is asked.
func TestRollbackKeepsItsTarget(t *testing.T) {
	w := newWorld(t, nil)
	w.link("ada", w.ada)
	w.link("bob", w.bob)
	live := []*domain.Deployment{} // newest first
	goesLive := func(id string) {
		for _, d := range live {
			d.State = domain.DeployRemoved
		}
		d := &domain.Deployment{ID: id, EnvironmentID: w.prod.ID, ResourceID: w.resID, State: domain.DeployActive}
		must(t, w.st.Tx(w.ctx, func(tx store.Tx) error { return tx.CreateDeployment(w.ctx, d) }))
		live = append([]*domain.Deployment{d}, live...)
	}
	view := func(d *domain.Deployment) map[string]any {
		return map[string]any{"id": d.ID, "state": d.State, "environmentId": d.EnvironmentID, "resourceId": d.ResourceID, "title": "Title of " + d.ID}
	}
	w.api.h = func(u *domain.User, m, p string, _ any) (int, any) {
		if u.ID == w.bob.ID {
			return 404, map[string]any{"status": 404, "title": "Not Found"}
		}
		if m == http.MethodGet && strings.HasPrefix(p, "/v1/resources/"+w.resID+"/deployments") {
			out := []any{}
			for _, d := range live {
				out = append(out, view(d))
			}
			return 200, out
		}
		for _, d := range live {
			if m == http.MethodGet && p == "/v1/deployments/"+d.ID {
				return 200, view(d)
			}
		}
		return 201, map[string]string{"id": "dep_new", "title": "Rollback"}
	}
	goesLive("dep_good")
	goesLive("dep_bad")
	runs := 0
	confirm := func(id, chatUser string, question *chatv1.Message) {
		t.Helper()
		goesLive("dep_worse_" + id) // while the question waits
		w.press(id, chatUser, question.Buttons[0].ActionId)
		has(t, "confirmed", text(w.reply(id).Message), "Rolling back")
		runs++
		if got := w.api.seen("ada POST"); len(got) != runs || got[runs-1] != "ada POST /v1/deployments/dep_good/rollback" {
			t.Fatalf("want dep_good back, got %q", got)
		}
		has(t, "question", text(question), "Confirm: rollback web in shop/production", "Title of dep_good", "dep_good")
	}
	w.cmd("i1", "ada", "rollback web production")
	r := w.reply("i1")
	if r.Private {
		t.Fatal("a typed command's question is in the channel, like the other ones")
	}
	confirm("p1", "ada", r.Message)

	w.press("p2", "ada", "rollback:dep_good") // the button on dep_bad's message
	r = w.reply("p2")
	if !r.Private {
		t.Fatal("a button's question is for who pressed it")
	}
	confirm("p3", "ada", r.Message)

	w.press("p4", "bob", "rollback:dep_good")
	if r = w.reply("p4"); len(r.Message.Buttons) != 0 || strings.Contains(text(r.Message), "dep_good") {
		t.Fatalf("someone who may not see it was asked: %+v", r.Message)
	}
}

// A version that is kept for its workflow runs (D434) is the one to go back to, not the one before it.
func TestRollbackToKeptVersion(t *testing.T) {
	w := newWorld(t, map[string]any{"chat.production.confirm": false})
	w.link("ada", w.ada)
	var list []*domain.Deployment // newest first
	for _, d := range []*domain.Deployment{{ID: "dep_1", State: domain.DeployRemoved}, {ID: "dep_2", State: domain.DeployDraining, Step: "held"}, {ID: "dep_3", State: domain.DeployFailed},
		{ID: "dep_4", State: domain.DeployActive}} {
		d.EnvironmentID, d.ResourceID = w.prod.ID, w.resID
		must(t, w.st.Tx(w.ctx, func(tx store.Tx) error { return tx.CreateDeployment(w.ctx, d) }))
		list = append([]*domain.Deployment{d}, list...)
	}
	w.api.h = func(_ *domain.User, m, _ string, _ any) (int, any) {
		if m == http.MethodGet {
			return 200, list
		}
		return 201, map[string]string{"id": "dep_new", "title": "Rollback"}
	}
	if got := w.svc.previous(w.ctx, list[0]); got != "dep_2" {
		t.Errorf("the button goes back to %q", got)
	}
	w.cmd("i1", "ada", "rollback web production")
	has(t, "rollback", text(w.reply("i1").Message), "Rolling back")
	if got := w.api.seen("ada POST"); len(got) != 1 || got[0] != "ada POST /v1/deployments/dep_2/rollback" {
		t.Errorf("the command goes back with %q", got)
	}
}

// 16. Log excerpts are masked, private by default, and hidden when masking is impossible.
func TestLogScrub(t *testing.T) {
	w := newWorld(t, nil)
	w.link("ada", w.ada)
	w.api.h = func(_ *domain.User, _, p string, _ any) (int, any) {
		if strings.HasPrefix(p, "/v1/resources/"+w.resID+"/logs?limit=") {
			return 200, []map[string]string{{"text": "connecting with password hunter2"}, {"text": "ready"}}
		}
		return 404, map[string]any{"status": 404, "title": "Not Found"}
	}
	w.cmd("i1", "ada", "logs web production")
	r := w.reply("i1")
	if strings.Contains(r.Message.Text, "hunter2") || !strings.Contains(r.Message.Text, "[REDACTED]") {
		t.Fatalf("not masked: %q", r.Message.Text)
	}
	if !r.Private {
		t.Fatal("log excerpts are private by default")
	}
	if got := w.api.seen("ada GET"); len(got) != 1 || !strings.HasSuffix(got[0], "limit=30") {
		t.Fatalf("want one call for chat.logs.max_lines lines: %v", got)
	}
	w.svc.Redact = func(context.Context, string) (func(string) string, error) { return nil, errors.New("vault sealed") }
	w.cmd("i2", "ada", "logs web production")
	r = w.reply("i2")
	if strings.Contains(r.Message.Text, "hunter2") || !strings.Contains(r.Message.Text, "hidden") {
		t.Fatalf("must fail closed: %q", r.Message.Text)
	}
}

// 17. Opening the link binds nothing; confirming as the signed-in user binds once.
func TestLinkConfirm(t *testing.T) {
	w := newWorld(t, nil)
	tok := w.linkToken("carl")
	v, err := w.svc.ViewLink(w.ctx, tok)
	must(t, err)
	if v.ChatUserName != "carl" || v.TeamName != "Team" {
		t.Fatalf("view: %+v", v)
	}
	if _, _, err := w.svc.Linked(w.ctx, inst, "u-carl"); !errors.Is(err, ErrUnlinked) {
		t.Fatal("viewing the link bound it")
	}
	id, err := w.svc.ConfirmLink(w.ctx, w.ada, tok)
	must(t, err)
	if id.UserID != w.ada.ID {
		t.Fatalf("bound to %s", id.UserID)
	}
	if _, err := w.svc.ConfirmLink(w.ctx, w.ada, tok); !errors.Is(err, ErrLinkGone) {
		t.Fatalf("a link works once: %v", err)
	}
	for _, bad := range []string{"", "nope", tok + "x"} {
		if _, err := w.svc.ViewLink(w.ctx, bad); !errors.Is(err, ErrLinkGone) {
			t.Fatalf("token %q: %v", bad, err)
		}
	}
	old := w.linkToken("dora")
	w.advance(11 * time.Minute)
	if _, err := w.svc.ConfirmLink(w.ctx, w.bob, old); !errors.Is(err, ErrLinkGone) {
		t.Fatalf("an expired link worked: %v", err)
	}
	if n := w.sent.count("chat.linked"); n != 1 {
		t.Fatalf("chat.linked sent %d times", n)
	}
}

// 18. A request outside the signature window is refused as a replay, and the
// log names the clock as a possible cause with the fix.
func TestClockSkewMessage(t *testing.T) {
	w := newWorld(t, nil)
	a := w.signed(fake.Request{Type: "command", ID: "i1", User: who("ada"), Channel: fake.Who{ID: "ops"}, Text: "help"}, w.now().Add(-10*time.Minute))
	if a.Status != http.StatusUnauthorized {
		t.Fatalf("status %d", a.Status)
	}
	has(t, "log", w.logs.String(), "clock", "timedatectl")
	a = w.signed(fake.Request{Type: "command", ID: "i2", User: who("ada"), Channel: fake.Who{ID: "ops"}, Text: "help"}, w.now().Add(-time.Minute))
	if a.Status != 200 {
		t.Fatalf("inside the window: %d", a.Status)
	}
	w.svc.Wait()
}

type chatSubs []*notify.NotificationChannel

func (s chatSubs) ChatChannels(context.Context) ([]*notify.NotificationChannel, error) { return s, nil }

// A deployment's message follows its app: starting while nothing listens on its port, live once
// it does. A change of what an older deployment says posts nothing.
func TestDeploymentMessageFollowsTheApp(t *testing.T) {
	w := newWorld(t, nil)
	w.svc.Subs = chatSubs{{Scope: "project", ScopeID: w.proj.ID, Enabled: true, ChatInstance: inst, ChatChannel: "deploys", ChatDeployments: true}}
	event := func(kind, id string, st domain.DeploymentState, msg string) {
		b, _ := json.Marshal(domain.Deployment{ID: id, EnvironmentID: w.prod.ID, ResourceID: w.resID, State: st, Message: msg})
		w.svc.deploymentChanged(w.ctx, domain.Event{Topic: domain.TopicEnv(w.prod.ID), Kind: kind, Payload: b})
	}
	shows := func(word, severity string) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			if p := w.mem.Posted("deploys"); len(p) == 1 && p[0].Message.Title == "web › production: "+word && p[0].Message.Severity == severity {
				return
			}
		}
		t.Fatalf("no single message says %s (%s): %+v", word, severity, w.mem.Posted("deploys"))
	}
	event("deployment.updated", "dep_0", domain.DeployActive, "Restarted: The process exited with code 1 (restart 1)")
	event("deployment.state", "dep_1", domain.DeployActive, "Starting: nothing listens on port 80 yet")
	shows("starting", "info")
	event("deployment.updated", "dep_1", domain.DeployActive, "Not answering: nothing listens on port 80")
	shows("not answering", "warning")
	event("deployment.updated", "dep_1", domain.DeployActive, "Running")
	shows("live", "success")
}

// follow starts Kild, again after a stop, with the project's deployments announced in "deploys".
func (w *world) follow() (stop func()) {
	s := w.service()
	s.Subs = chatSubs{{Scope: "project", ScopeID: w.proj.ID, Enabled: true, ChatInstance: inst, ChatChannel: "deploys", ChatDeployments: true}}
	ctx, cancel := context.WithCancel(w.ctx)
	s.Start(ctx)
	w.svc = s
	return func() { cancel(); s.Wait() }
}

// deploy makes a deployment whose app does not listen yet.
func (w *world) deploy() *domain.Deployment {
	w.t.Helper()
	d := &domain.Deployment{EnvironmentID: w.prod.ID, ResourceID: w.resID, State: domain.DeployActive, Message: "Starting: nothing listens on port 80 yet"}
	must(w.t, w.st.Tx(w.ctx, func(tx store.Tx) error { return tx.CreateDeployment(w.ctx, d) }))
	return d
}

// listens says that it does now, as core/deploy says it.
func (w *world) listens(d *domain.Deployment) {
	w.t.Helper()
	d.Message = "Running"
	must(w.t, w.st.Tx(w.ctx, func(tx store.Tx) error {
		if err := tx.UpdateDeploymentProgress(w.ctx, d); err != nil {
			return err
		}
		return tx.Emit(store.NewEvent(w.ctx, domain.TopicEnv(w.prod.ID), "deployment.updated", d.ID, d))
	}))
}

func (w *world) until(what string, ok func() bool) {
	w.t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			w.t.Fatalf("%s: %+v", what, w.mem.Posted("deploys"))
		}
	}
}

// shows waits until these are all messages of the channel, by the state they say.
func (w *world) shows(words ...string) {
	w.t.Helper()
	want := "web › production: " + strings.Join(words, "\nweb › production: ")
	w.until("the channel does not show "+strings.Join(words, ", "), func() bool {
		var got []string
		for _, p := range w.mem.Posted("deploys") {
			got = append(got, p.Message.Title)
		}
		return strings.Join(got, "\n") == want
	})
}

// A deployment's message is not left behind: not by what happens while it is on its way, nor by a
// restart before it or its edit went out. Each deployment stays one message.
func TestDeploymentMessageIsNotLeftBehind(t *testing.T) {
	w := newWorld(t, nil)
	limited := func(wait time.Duration, do func()) { // do's message meets a rate limit
		t.Helper()
		calls := w.mem.Calls()
		w.mem.RateLimit(1, wait)
		do()
		w.until("nothing was sent", func() bool { return w.mem.Calls() > calls })
	}
	stop := w.follow()
	var d *domain.Deployment
	limited(500*time.Millisecond, func() { d = w.deploy() })
	w.listens(d) // while the first message waits
	w.shows("live")

	d = w.deploy()
	w.shows("live", "starting")
	limited(time.Minute, func() { w.listens(d) })
	stop() // before the edit went out
	stop = w.follow()
	w.shows("live", "live")

	limited(time.Minute, func() { d = w.deploy() })
	stop() // before the first message went out
	w.listens(d)
	stop = w.follow()
	w.shows("live", "live", "live")

	w.deploy() // behind all that the last start had to do
	w.shows("live", "live", "live", "starting")
	stop()
	for i, edits := range []int{1, 1, 0, 0} {
		if p := w.mem.Posted("deploys")[i]; p.Updates != edits {
			t.Errorf("message %d was edited %d times, want %d", i+1, p.Updates, edits)
		}
	}
}

// What was given up, as the channel took nothing, is not news after a restart.
func TestDeploymentMessageGivenUp(t *testing.T) {
	w := newWorld(t, map[string]any{"chat.send.attempts": 1})
	w.mem.RateLimit(1000, time.Millisecond)
	stop := w.follow()
	ends, stays := w.deploy(), w.deploy()
	w.listens(stays)
	ends, err := w.st.TransitionDeployment(w.ctx, ends.ID, domain.DeployActive, domain.DeployCrashed, "", "It crashed")
	must(t, err)
	for _, d := range []*domain.Deployment{ends, stays} {
		w.until("its last state was not given up", func() bool {
			ref, _ := w.svc.message(w.ctx, key(inst, "deploys", d.ID))
			return ref.Shows == showsOf(d)
		})
	}
	stop()
	w.mem.RateLimit(0, 0)
	stop = w.follow()
	defer stop()
	w.deploy() // behind all that the start had to do
	w.shows("starting")
}

// late is a platform that has a new message long before it says so.
type late struct {
	chatv1connect.ChatServiceClient
	has, says chan struct{}
}

func (l late) Send(ctx context.Context, r *connect.Request[chatv1.SendRequest]) (*connect.Response[chatv1.SendResponse], error) {
	res, err := l.ChatServiceClient.Send(ctx, r)
	close(l.has)
	<-l.says
	return res, errors.Join(err, ctx.Err())
}

// Kild stops between a message and the platform's answer: it waits for that, or it would post the message again.
func TestDeploymentMessageAnsweredLate(t *testing.T) {
	w := newWorld(t, nil)
	platform := w.cl
	l := late{platform, make(chan struct{}), make(chan struct{})}
	w.cl = l
	stop := w.follow()
	d := w.deploy()
	<-l.has
	go stop()
	<-w.svc.ctx.Done()
	close(l.says)
	w.svc.Settle()
	if ref, err := w.svc.message(w.ctx, key(inst, "deploys", d.ID)); err != nil || ref.MessageID == "" {
		t.Errorf("nobody knows the message: %+v, %v", ref, err)
	}
	w.cl = platform
	w.listens(d)
	stop = w.follow()
	defer stop()
	w.shows("live")
}
