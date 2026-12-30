package webhooks

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
)

// fakeNotify records notifications (notify.Sender).
type fakeNotify struct {
	mu   sync.Mutex
	sent []notify.Notification
}

func (f *fakeNotify) Send(_ context.Context, n notify.Notification) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, n)
	return nil
}

func (f *fakeNotify) events() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, n := range f.sent {
		out = append(out, n.Event)
	}
	return out
}

// clock is an adjustable time source.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type env struct {
	t       *testing.T
	ctx     context.Context
	st      *sqlite.Store
	cfg     *config.Resolver
	s       *Service
	notify  *fakeNotify
	clock   *clock
	project *domain.Project
	envID   string
	path    string
	keys    *secrets.Keyring
}

func newEnv(t *testing.T, settings map[string]any) *env {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	master := make([]byte, 32)
	_, _ = rand.Read(master)
	keys, err := secrets.New(master)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, ctx: ctx, keys: keys, path: filepath.Join(t.TempDir(), "k.db"), notify: &fakeNotify{}, clock: &clock{t: time.Now()}}
	base := map[string]any{"outbound.allowed_hosts": "127.0.0.0/8,::1", "webhooks.retry.schedule": "1s,2s", "webhooks.allow_http": true}
	for k, v := range settings {
		base[k] = v
	}
	e.open(base)
	w := &domain.Workspace{Name: "W", Slug: "w"}
	if err := e.st.CreateWorkspace(ctx, w, ""); err != nil {
		t.Fatal(err)
	}
	e.project = &domain.Project{WorkspaceID: w.ID, Name: "shop"}
	if err := e.st.CreateProject(ctx, e.project); err != nil {
		t.Fatal(err)
	}
	en := &domain.Environment{ProjectID: e.project.ID, Name: "production"}
	if err := e.st.CreateEnvironment(ctx, en, nil); err != nil {
		t.Fatal(err)
	}
	e.envID = en.ID
	return e
}

// open (re)opens the store and a fresh Service on it: a restart.
func (e *env) open(settings map[string]any) {
	e.t.Helper()
	if e.st != nil {
		_ = e.st.Close()
	}
	st, err := sqlite.Open(e.ctx, sqlite.Options{Path: e.path, Secrets: e.keys})
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = st.Close() })
	if settings != nil {
		e.cfg = config.NewResolver(st.ConfigStore(), settings)
	}
	e.st = st
	e.s = New(Options{Store: st, Config: e.cfg, Logger: slog.New(slog.DiscardHandler), Notify: e.notify, Now: e.clock.now})
}

func (e *env) create(url string, events ...string) (*Webhook, string) {
	e.t.Helper()
	if len(events) == 0 {
		events = []string{"*"}
	}
	name := "hook"
	v, secret, err := e.s.Create(e.ctx, e.project.ID, WebhookInput{Name: &name, URL: &url, Events: &events})
	if err != nil {
		e.t.Fatal(err)
	}
	return v, secret
}

// deploy creates a deployment and walks it through states (each emits an event).
func (e *env) deploy(states ...domain.DeploymentState) *domain.Deployment {
	e.t.Helper()
	d := &domain.Deployment{EnvironmentID: e.envID, ResourceID: "res_1", Revision: 1}
	if err := e.st.CreateDeployment(e.ctx, d); err != nil {
		e.t.Fatal(err)
	}
	from := d.State
	for _, to := range states {
		if _, err := e.st.TransitionDeployment(e.ctx, d.ID, from, to, "", "ok"); err != nil {
			e.t.Fatal(err)
		}
		from = to
	}
	return d
}

func (e *env) dispatch() {
	e.t.Helper()
	if _, err := e.s.DispatchOnce(e.ctx); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) deliveries(webhookID string) []*WebhookDelivery {
	e.t.Helper()
	l, err := e.st.ListRecords(e.ctx, store.RecordFilter{Kind: kindDelivery, ScopeIDs: []string{webhookID}}, store.Page{Limit: 1000})
	if err != nil {
		e.t.Fatal(err)
	}
	var out []*WebhookDelivery
	for _, r := range l.Items {
		d, err := deliveryFrom(r)
		if err != nil {
			e.t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

// runScheduled runs the scheduled attempt of a delivery, as its job would.
func (e *env) runScheduled(id string) *WebhookDelivery {
	e.t.Helper()
	d, err := e.s.getDelivery(e.ctx, e.st, id)
	if err != nil {
		e.t.Fatal(err)
	}
	if d.Token == "" {
		e.t.Fatalf("delivery %s has no scheduled attempt (status %s)", id, d.Status)
	}
	out, err := e.s.attempt(e.ctx, id, d.Token)
	if err != nil {
		e.t.Fatal(err)
	}
	return out
}

type received struct {
	header http.Header
	body   []byte
}

// receiver answers with codes in turn (the last one repeats) and records requests.
func receiver(t *testing.T, codes ...int) (*httptest.Server, func() []received) {
	var mu sync.Mutex
	var got []received
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, received{r.Header.Clone(), b})
		mu.Unlock()
		i := int(n.Add(1)) - 1
		code := codes[min(i, len(codes)-1)]
		if code == 503 || code == 429 {
			w.Header().Set("Retry-After", "120")
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []received { mu.Lock(); defer mu.Unlock(); return append([]received(nil), got...) }
}

func TestSignedDeliveryEndToEnd(t *testing.T) {
	e := newEnv(t, map[string]any{"jobs.poll.interval": 20})
	srv, got := receiver(t, 200)
	hook, secret := e.create(srv.URL, "deployment.*")
	e.dispatch() // initialises the cursor at the head
	runner := jobs.New(e.st, e.cfg)
	// A second service on the same store just to own the job handler of this runner.
	s := New(Options{Store: e.st, Config: e.cfg, Jobs: runner, Logger: slog.New(slog.DiscardHandler), Now: e.clock.now})
	runner.Start(e.ctx)
	t.Cleanup(func() { _ = runner.Stop(context.Background()) })

	e.deploy(domain.DeployBuilding, domain.DeployDeploying, domain.DeployActive)
	if _, err := s.DispatchOnce(e.ctx); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for len(got()) < 4 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	reqs := got()
	if len(reqs) != 4 {
		t.Fatalf("got %d requests, want 4 (created, building, deploying, live)", len(reqs))
	}
	types := map[string]bool{}
	for _, r := range reqs {
		if err := outbound.Verify(secret, r.header, r.body, 0, time.Now()); err != nil {
			t.Fatalf("signature does not verify: %v", err)
		}
		var env struct {
			Type string         `json:"type"`
			Data DeploymentData `json:"data"`
		}
		if err := json.Unmarshal(r.body, &env); err != nil {
			t.Fatal(err)
		}
		types[env.Type] = true
		if env.Data.Project.Name != "shop" || env.Data.Environment.Name != "production" || env.Data.Deployment == nil || env.Data.Deployment.Snapshot != nil {
			t.Fatalf("bad data: %+v", env.Data)
		}
	}
	for _, want := range []string{"deployment.created", "deployment.building", "deployment.deploying", "deployment.live"} {
		if !types[want] {
			t.Errorf("missing %s in %v", want, types)
		}
	}
	waitFor(t, func() bool {
		ds := e.deliveries(hook.ID)
		for _, d := range ds {
			if d.Status != StatusSucceeded {
				return false
			}
		}
		return len(ds) == 4
	})
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestEventMappingFromDeploymentState(t *testing.T) {
	e := newEnv(t, nil)
	srv, _ := receiver(t, 200)
	hook, _ := e.create(srv.URL, "deployment.failed", "deployment.crashed")
	e.dispatch()
	e.deploy(domain.DeployBuilding, domain.DeployFailed)                                               // created, building, failed
	e.deploy(domain.DeployBuilding, domain.DeployDeploying, domain.DeployActive, domain.DeployCrashed) // …, crashed
	e.deploy(domain.DeployWaiting, domain.DeployCancelled)                                             // waiting is not mapped
	e.dispatch()
	var got []string
	for _, d := range e.deliveries(hook.ID) {
		got = append(got, d.EventType)
	}
	if strings.Join(got, ",") != "deployment.failed,deployment.crashed" {
		t.Fatalf("deliveries %v", got)
	}
	// Environment filter: another environment's events are not delivered.
	other := &domain.Environment{ProjectID: e.project.ID, Name: "staging"}
	if err := e.st.CreateEnvironment(e.ctx, other, nil); err != nil {
		t.Fatal(err)
	}
	envs := []string{other.ID}
	if _, err := e.s.Update(e.ctx, hook.ID, WebhookInput{Environments: &envs}); err != nil {
		t.Fatal(err)
	}
	e.deploy(domain.DeployFailed)
	e.dispatch()
	if n := len(e.deliveries(hook.ID)); n != 2 {
		t.Fatalf("environment filter let through: %d deliveries", n)
	}
}

func TestCursorSurvivesRestart(t *testing.T) {
	e := newEnv(t, nil)
	srv, _ := receiver(t, 200)
	hook, _ := e.create(srv.URL, "deployment.created")
	e.dispatch()
	e.deploy()
	e.deploy()
	e.dispatch()
	e.deploy() // committed while "down"
	e.open(nil)
	e.deploy()
	e.dispatch()
	e.dispatch() // nothing new
	ds := e.deliveries(hook.ID)
	if len(ds) != 4 {
		t.Fatalf("got %d deliveries, want exactly 4", len(ds))
	}
	seen := map[uint64]bool{}
	for _, d := range ds {
		if seen[d.EventSeq] {
			t.Fatalf("event %d delivered twice", d.EventSeq)
		}
		seen[d.EventSeq] = true
	}
}

func TestRetryScheduleAndRedeliverKeepsID(t *testing.T) {
	e := newEnv(t, map[string]any{"webhooks.retry.schedule": "5s,5m"})
	srv, got := receiver(t, 500, 502, 500, 200)
	hook, _ := e.create(srv.URL)
	e.dispatch()
	e.deploy()
	e.dispatch()
	d := e.deliveries(hook.ID)[0]
	start := e.clock.now()

	d = e.runScheduled(d.ID)
	if d.Status != StatusRetrying || !d.NextAttemptAt.Equal(start.Add(5*time.Second)) {
		t.Fatalf("after attempt 1: %s next %v", d.Status, d.NextAttemptAt)
	}
	d = e.runScheduled(d.ID)
	if d.Status != StatusRetrying || !d.NextAttemptAt.Equal(start.Add(5*time.Minute)) {
		t.Fatalf("after attempt 2: %s next %v", d.Status, d.NextAttemptAt)
	}
	d = e.runScheduled(d.ID)
	if d.Status != StatusFailed || d.Token != "" || d.NextAttemptAt != nil || len(d.Attempts) != 3 {
		t.Fatalf("schedule exhausted: %s attempts %d", d.Status, len(d.Attempts))
	}
	if a := d.Attempts[2]; a.StatusCode != 500 || a.ErrorCode != "http" || !strings.Contains(a.Error, "Kild will retry") {
		t.Fatalf("attempt log: %+v", a)
	}
	d, err := e.s.Redeliver(e.ctx, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != StatusSucceeded || len(d.Attempts) != 4 || !d.Attempts[3].Manual {
		t.Fatalf("redelivery: %s %d", d.Status, len(d.Attempts))
	}
	ids := map[string]bool{}
	for _, r := range got() {
		ids[r.header.Get(outbound.HeaderID)] = true
	}
	if len(ids) != 1 || !ids[d.ID] {
		t.Fatalf("webhook-id not stable: %v (delivery %s)", ids, d.ID)
	}
	// A stale scheduled job (superseded token) does nothing.
	if out, err := e.s.attempt(e.ctx, d.ID, "stale"); err != nil || len(out.Attempts) != 4 {
		t.Fatalf("stale job ran: %v", err)
	}
}

func TestRetryAfterHonoured(t *testing.T) {
	e := newEnv(t, map[string]any{"webhooks.retry.schedule": "5s"})
	srv, _ := receiver(t, 503)
	hook, _ := e.create(srv.URL)
	e.dispatch()
	e.deploy()
	e.dispatch()
	d := e.runScheduled(e.deliveries(hook.ID)[0].ID)
	if want := e.clock.now().Add(120 * time.Second); d.Status != StatusRetrying || !d.NextAttemptAt.Equal(want) {
		t.Fatalf("next attempt %v, want %v (Retry-After 120)", d.NextAttemptAt, want)
	}
	if got := parseRetryAfter(e.clock.now().Add(90*time.Second).UTC().Format(http.TimeFormat), e.clock.now()); got < 89*time.Second || got > 90*time.Second {
		t.Fatalf("HTTP-date Retry-After: %v", got)
	}
}

func TestGoneDisablesAndNotifies(t *testing.T) {
	e := newEnv(t, nil)
	srv, _ := receiver(t, 410)
	hook, _ := e.create(srv.URL)
	e.dispatch()
	e.deploy()
	e.dispatch()
	d := e.runScheduled(e.deliveries(hook.ID)[0].ID)
	if d.Status != StatusFailed {
		t.Fatalf("410 should not be retried: %s", d.Status)
	}
	ep, _ := e.s.Get(e.ctx, hook.ID)
	if !ep.Paused || ep.PausedBy != PausedByGone {
		t.Fatalf("endpoint not paused by 410: %+v", ep)
	}
	if got := e.notify.events(); len(got) != 1 || got[0] != "webhook.paused" {
		t.Fatalf("notifications %v", got)
	}
	// Paused: no new deliveries.
	e.deploy()
	e.dispatch()
	if n := len(e.deliveries(hook.ID)); n != 1 {
		t.Fatalf("paused endpoint got %d deliveries", n)
	}
}

func TestAutoPauseAfterSustainedFailure(t *testing.T) {
	e := newEnv(t, map[string]any{"webhooks.retry.schedule": "1s,1s,1s", "webhooks.pause.after": int((2 * time.Hour).Milliseconds())})
	srv, _ := receiver(t, 500)
	hook, _ := e.create(srv.URL)
	e.dispatch()
	e.deploy()
	e.dispatch()
	id := e.deliveries(hook.ID)[0].ID
	e.runScheduled(id)
	e.clock.add(time.Hour)
	e.runScheduled(id)
	if ep, _ := e.s.Get(e.ctx, hook.ID); ep.Paused {
		t.Fatal("paused too early")
	}
	e.clock.add(90 * time.Minute)
	d := e.runScheduled(id)
	ep, _ := e.s.Get(e.ctx, hook.ID)
	if !ep.Paused || ep.PausedBy != PausedByFailures || d.Status != StatusFailed {
		t.Fatalf("not paused after 2.5h of failures: %+v status %s", ep, d.Status)
	}
	if got := e.notify.events(); len(got) != 1 || got[0] != "webhook.paused" {
		t.Fatalf("notifications %v", got)
	}
	if _, err := e.s.Resume(e.ctx, hook.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := e.s.ResendFailed(e.ctx, hook.ID, time.Time{}); err != nil || n != 1 {
		t.Fatalf("resend failed: %d %v", n, err)
	}
	if d, _ := e.s.Delivery(e.ctx, id); d.Status != StatusPending || d.Token == "" {
		t.Fatalf("resent delivery: %s", d.Status)
	}
}

func TestPrivateAddressBlocked(t *testing.T) {
	e := newEnv(t, map[string]any{"outbound.allowed_hosts": ""})
	srv, got := receiver(t, 200)
	hook, _ := e.create(srv.URL)
	d, err := e.s.SendTest(e.ctx, hook.ID)
	if err != nil {
		t.Fatal(err)
	}
	a := d.Attempts[0]
	if a.OK || a.ErrorCode != "blocked" || !strings.Contains(a.Error, "outbound.allowed_hosts") || len(got()) != 0 {
		t.Fatalf("private address not blocked helpfully: %+v", a)
	}
}

func TestSendTestAndSecretRotation(t *testing.T) {
	e := newEnv(t, nil)
	srv, got := receiver(t, 204)
	hook, first := e.create(srv.URL)
	if _, second, err := e.s.RotateSecret(e.ctx, hook.ID); err != nil {
		t.Fatal(err)
	} else {
		d, err := e.s.SendTest(e.ctx, hook.ID)
		if err != nil || d.Status != StatusSucceeded || d.EventType != TypeTest {
			t.Fatalf("test: %v %+v", err, d)
		}
		r := got()[0]
		for _, sec := range []string{first, second} { // both verify during the overlap
			if err := outbound.Verify(sec, r.header, r.body, 0, time.Now()); err != nil {
				t.Fatalf("secret does not verify after rotation: %v", err)
			}
		}
		rev, err := e.s.RevealSecret(e.ctx, hook.ID)
		if err != nil || rev.Secret != second || rev.Previous != first {
			t.Fatalf("reveal: %v", err)
		}
	}
	// Stored record never holds a plain secret.
	r, _ := e.st.GetRecord(e.ctx, kindEndpoint, hook.ID)
	if strings.Contains(string(r.Data), "whsec_") {
		t.Fatal("secret stored in plain text")
	}
}

func TestFormatsAutoDetected(t *testing.T) {
	cases := map[string]string{
		"https://hooks.slack.com/services/T0/B0/x":         FormatSlack,
		"https://discord.com/api/webhooks/1/abc":           FormatDiscord,
		"https://canary.discordapp.com/api/webhooks/1/abc": FormatDiscord,
		"https://discord.com/channels/1":                   FormatStandard,
		"https://example.com/hook":                         FormatStandard,
	}
	for u, want := range cases {
		if got := EffectiveFormat(FormatAuto, u); got != want {
			t.Errorf("%s: %s, want %s", u, got, want)
		}
	}
	if EffectiveFormat(FormatStandard, "https://hooks.slack.com/x") != FormatStandard {
		t.Error("an explicit format must win")
	}
	ev := &event{Type: "deployment.failed", Time: time.Now(), Title: "api failed to deploy in production", Body: "exit 1",
		Severity: notify.Critical, Fields: map[string]string{"State": "failed"}, Link: "/p/x"}
	cfg := config.NewResolver(nil, nil)
	b, _ := render(cfg, FormatSlack, ev)
	if !json.Valid(b) || !strings.Contains(string(b), ev.Title) || !strings.Contains(string(b), "blocks") {
		t.Fatalf("slack: %s", b)
	}
	var discord struct {
		Embeds []struct {
			Title string `json:"title"`
		} `json:"embeds"`
	}
	b, _ = render(cfg, FormatDiscord, ev)
	if json.Unmarshal(b, &discord) != nil || len(discord.Embeds) != 1 || !strings.Contains(discord.Embeds[0].Title, ev.Title) {
		t.Fatalf("discord: %s", b)
	}
}

func TestValidation(t *testing.T) {
	e := newEnv(t, map[string]any{"webhooks.allow_http": false})
	name := "x"
	for _, in := range []WebhookInput{
		{Name: &name, URL: ptr("http://example.com"), Events: &[]string{"*"}},           // http refused
		{Name: &name, URL: ptr("https://example.com"), Events: &[]string{"nope.thing"}}, // unknown type
		{Name: &name, URL: ptr("https://example.com"), Events: &[]string{}},             // none
		{Name: &name, URL: ptr("https://example.com"), Events: &[]string{"*"}, Headers: &map[string]string{"webhook-id": "x"}},
	} {
		if _, _, err := e.s.Create(e.ctx, e.project.ID, in); err == nil {
			t.Errorf("accepted %+v", in)
		}
	}
	if _, err := ParseSchedule("5s,soon"); err == nil {
		t.Error("bad schedule accepted")
	}
	if !KnownPattern("deployment.*") || !KnownPattern("alert.firing") || KnownPattern("nothing.*") {
		t.Error("pattern check")
	}
}

func ptr[T any](v T) *T { return &v }

// A deployment whose app does not listen yet is not announced as live.
func TestTitleOfAStartingDeployment(t *testing.T) {
	for msg, want := range map[string]string{"Running": "web is live in production", "Starting: nothing listens on port 80 yet": "web is deployed in production and starts"} {
		out := event{Type: "deployment.live"}
		describeDeployment(&out, Ref{Name: "web"}, Ref{Name: "production"}, &domain.Deployment{State: domain.DeployActive, Message: msg})
		if out.Title != want || out.Body != msg {
			t.Errorf("%q: %q, %q", msg, out.Title, out.Body)
		}
	}
}

// Falling asleep and waking up are events of their own, by hand or by itself,
// and a wake is no deployment that went live.
func TestSleepEvents(t *testing.T) {
	e := newEnv(t, nil)
	srv, _ := receiver(t, 200)
	deploys, _ := e.create(srv.URL, "deployment.live")
	sleeps, _ := e.create(srv.URL, "sleep.*")
	old, _ := e.create(srv.URL, "deployment.sleeping") // its name before
	if strings.Join(old.Events, ",") != "sleep.asleep.*" {
		t.Fatalf("the old name became %v", old.Events)
	}
	e.dispatch()
	d := e.deploy(domain.DeployDeploying, domain.DeployActive)
	for _, by := range []string{"system", "usr_1"} {
		ctx := store.WithActor(e.ctx, by)
		if _, err := e.st.TransitionDeployment(ctx, d.ID, domain.DeployActive, domain.DeploySleeping, "", "zzz"); err != nil {
			t.Fatal(err)
		}
		if _, err := e.st.TransitionDeployment(ctx, d.ID, domain.DeploySleeping, domain.DeployActive, "", "Running (woke up in 1s)"); err != nil {
			t.Fatal(err)
		}
	}
	e.dispatch()
	for id, want := range map[string]string{
		deploys.ID: "deployment.live",
		sleeps.ID:  "sleep.asleep.auto,sleep.asleep.manual,sleep.awake.auto,sleep.awake.manual",
		old.ID:     "sleep.asleep.auto,sleep.asleep.manual",
	} {
		var got []string
		for _, d := range e.deliveries(id) {
			got = append(got, d.EventType)
		}
		slices.Sort(got)
		if strings.Join(got, ",") != want {
			t.Errorf("got %v, want %s", got, want)
		}
	}
}
