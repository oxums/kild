package notify

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
)

type world struct {
	st      store.Store
	svc     *Service
	cfg     *config.Resolver
	ctx     context.Context
	project *domain.Project
	// owner (instance owner, workspace admin), member (workspace member),
	// viewer (project viewer only), outsider, admin (instance admin, no membership)
	owner, member, viewer, outsider, admin *domain.User
}

func baseSettings() map[string]any {
	return map[string]any{
		"notify.allow_http":      true,
		"outbound.allowed_hosts": "127.0.0.0/8",
		"jobs.retry.base":        "20ms",
		"jobs.retry.max":         "50ms",
		"jobs.poll.interval":     "50ms",
	}
}

func newWorld(t *testing.T, settings map[string]any, withJobs bool) *world {
	t.Helper()
	ctx := context.Background()
	cfg := config.NewResolver(nil, settings)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "k.db"), Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	w := &world{st: st, cfg: cfg, ctx: ctx}
	mk := func(name string, role domain.InstanceRole) *domain.User {
		u := &domain.User{Email: name + "@example.com", Name: name, Role: role}
		if err := st.CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		return u
	}
	w.owner, w.member, w.viewer = mk("owner", domain.InstanceOwner), mk("member", domain.InstanceUser), mk("viewer", domain.InstanceUser)
	w.outsider, w.admin = mk("outsider", domain.InstanceUser), mk("admin", domain.InstanceAdmin)
	ws := &domain.Workspace{Name: "Team", Slug: "team"}
	if err := st.CreateWorkspace(ctx, ws, w.owner.ID); err != nil {
		t.Fatal(err)
	}
	must(t, st.PutMembership(ctx, &domain.Membership{Scope: domain.MemberOfWorkspace, ScopeID: ws.ID, UserID: w.member.ID, Role: string(domain.WorkspaceMember)}))
	w.project = &domain.Project{WorkspaceID: ws.ID, Name: "Shop"}
	must(t, st.CreateProject(ctx, w.project))
	must(t, st.PutMembership(ctx, &domain.Membership{Scope: domain.MemberOfProject, ScopeID: w.project.ID, UserID: w.viewer.ID, Role: string(domain.ProjectViewer)}))

	var runner *jobs.Runner
	if withJobs {
		runner = jobs.New(st, cfg)
	}
	w.svc = New(Options{Store: st, Config: cfg, Jobs: runner,
		Redact: func(_ context.Context, _ string) (func(string) string, error) {
			return func(s string) string { return strings.ReplaceAll(s, "hunter2secret", "[REDACTED]") }, nil
		}})
	if runner != nil {
		runner.Start(ctx)
		t.Cleanup(func() { _ = runner.Stop(context.Background()) })
	}
	return w
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func ptr[T any](v T) *T { return &v }

func (w *world) inboxOf(t *testing.T, u *domain.User) []InboxItem {
	t.Helper()
	p, err := w.svc.Inbox(w.ctx, u.ID, false, store.Page{})
	must(t, err)
	return p.Items
}

// hook is an httptest receiver that records bodies and answers with codes in order (then 200).
type hook struct {
	*httptest.Server
	mu     sync.Mutex
	bodies [][]byte
	heads  []http.Header
	codes  []int
}

func newHook(t *testing.T, codes ...int) *hook {
	h := &hook{codes: codes}
	h.Server = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		defer h.mu.Unlock()
		code := 200
		if len(h.codes) > 0 {
			code, h.codes = h.codes[0], h.codes[1:]
		}
		if code == 200 {
			h.bodies, h.heads = append(h.bodies, b), append(h.heads, r.Header.Clone())
		}
		rw.WriteHeader(code)
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *hook) count() int { h.mu.Lock(); defer h.mu.Unlock(); return len(h.bodies) }

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if f() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestRoutingInboxAndChannels(t *testing.T) {
	w := newWorld(t, baseSettings(), true)
	ctx := w.ctx
	slack := newHook(t)
	critHook := newHook(t)
	mine := newHook(t)
	other := newHook(t)

	// Team rules on the project.
	_, err := w.svc.CreateChannel(ctx, ScopeProject, w.project.ID, NotificationChannelInput{Name: ptr("#ops"), Type: ptr(TypeSlack), URL: ptr(slack.URL), Events: &[]string{"alert.*"}, MinSeverity: ptr(Info)})
	must(t, err)
	_, err = w.svc.CreateChannel(ctx, ScopeProject, w.project.ID, NotificationChannelInput{Name: ptr("pager"), Type: ptr(TypeWebhook), URL: ptr(critHook.URL), MinSeverity: ptr(Critical)})
	must(t, err)
	// Personal rules.
	_, err = w.svc.CreateChannel(ctx, ScopeUser, w.member.ID, NotificationChannelInput{Name: ptr("only critical in-app"), Type: ptr(TypeInapp), MinSeverity: ptr(Critical)})
	must(t, err)
	_, err = w.svc.CreateChannel(ctx, ScopeUser, w.viewer.ID, NotificationChannelInput{Name: ptr("other project"), Type: ptr(TypeDiscord), URL: ptr(other.URL), ProjectIDs: &[]string{"prj_other"}, MinSeverity: ptr(Info)})
	must(t, err)
	_, err = w.svc.CreateChannel(ctx, ScopeUser, w.owner.ID, NotificationChannelInput{Name: ptr("my alerts"), Type: ptr(TypeDiscord), URL: ptr(mine.URL), Events: &[]string{"alert.firing"}, MinSeverity: ptr(Warning)})
	must(t, err)
	_, err = w.svc.CreateChannel(ctx, ScopeUser, w.outsider.ID, NotificationChannelInput{Name: ptr("snoop"), Type: ptr(TypeDiscord), URL: ptr(other.URL), MinSeverity: ptr(Info)})
	must(t, err)

	must(t, w.svc.Send(ctx, Notification{Event: "alert.firing", Severity: Warning, Title: "CPU high", Body: "db at 97%, password hunter2secret",
		ProjectID: w.project.ID, Fields: map[string]string{"Value": "97% hunter2secret"}}))

	// In-app default (warning): owner and viewer; member's own in-app channel wants critical only; outsider and the unaffiliated admin get nothing.
	for _, c := range []struct {
		u    *domain.User
		want int
	}{{w.owner, 1}, {w.viewer, 1}, {w.member, 0}, {w.outsider, 0}, {w.admin, 0}} {
		if got := len(w.inboxOf(t, c.u)); got != c.want {
			t.Errorf("%s inbox: %d entries, want %d", c.u.Name, got, c.want)
		}
	}
	it := w.inboxOf(t, w.owner)[0]
	if strings.Contains(it.Body, "hunter2secret") || strings.Contains(it.Fields["Value"], "hunter2secret") || it.Fields["Project"] != "Shop" {
		t.Errorf("inbox entry not redacted or missing project: %+v", it)
	}
	eventually(t, "slack and personal deliveries", func() bool { return slack.count() == 1 && mine.count() == 1 })
	time.Sleep(200 * time.Millisecond)
	if critHook.count() != 0 || other.count() != 0 {
		t.Errorf("filtered channels got deliveries: critical=%d other=%d", critHook.count(), other.count())
	}
	var sl map[string]any
	must(t, json.Unmarshal(slack.bodies[0], &sl))
	if att := sl["attachments"].([]any)[0].(map[string]any); att["color"] != "#ff9f0a" {
		t.Errorf("slack colour = %v", att["color"])
	}
	_, body, err := Format(nil, TypeSlack, Notification{Event: "test", Title: "<!channel> does not answer", Body: "<!here>", Fields: map[string]string{"Instance": "<!everyone>"}})
	must(t, err)
	for _, call := range []string{"channel", "here", "everyone"} { // another Kild names itself, and is no reason to call everybody
		if strings.Contains(string(body), `\u003c!`+call) {
			t.Errorf("a name calls %s: %s", call, body)
		}
	}
	const masked = "[Sign in](https://elsewhere.example)" // Discord would show the words and hide the address
	_, body, err = Format(nil, TypeDiscord, Notification{Event: "test", Title: masked, Body: masked, Fields: map[string]string{masked: masked}})
	must(t, err)
	if strings.Contains(string(body), "[Sign in](") || strings.Count(string(body), "https://elsewhere.example") != 4 {
		t.Errorf("a link without its address: %s", body)
	}
	if strings.Contains(string(slack.bodies[0]), "hunter2secret") {
		t.Error("slack body not redacted")
	}

	// Outbox event for webhooks on the project topic, carrying the notification.
	evs, err := w.st.EventsAfter(ctx, 0, []string{domain.TopicProject(w.project.ID)}, 0)
	must(t, err)
	idx := slices.IndexFunc(evs, func(e domain.Event) bool { return e.Kind == "alert.firing" })
	if idx < 0 {
		t.Fatal("no alert.firing outbox event on the project topic")
	}
	var payload Notification
	must(t, json.Unmarshal(evs[idx].Payload, &payload))
	if payload.Title != "CPU high" || payload.ProjectID != w.project.ID {
		t.Errorf("outbox payload = %+v", payload)
	}
	// Live inbox event on the user topic.
	uevs, err := w.st.EventsAfter(ctx, 0, []string{domain.TopicUser(w.owner.ID)}, 0)
	must(t, err)
	if !slices.ContainsFunc(uevs, func(e domain.Event) bool { return e.Kind == EvInboxCreated }) {
		t.Error("no notification.created on the owner's topic")
	}

	// Below the default severity: nobody, except explicit UserIDs that may read the project, as every admin may.
	must(t, w.svc.Send(ctx, Notification{Event: "deployment.live", Severity: Info, Title: "live", ProjectID: w.project.ID, UserIDs: []string{w.viewer.ID, w.outsider.ID, w.admin.ID}}))
	if len(w.inboxOf(t, w.viewer)) != 2 || len(w.inboxOf(t, w.owner)) != 1 || len(w.inboxOf(t, w.outsider)) != 0 || len(w.inboxOf(t, w.admin)) != 1 {
		t.Error("explicit UserIDs routing wrong")
	}
	// Critical: the critical webhook fires, member's in-app channel accepts.
	must(t, w.svc.Send(ctx, Notification{Event: "deployment.failed", Title: "build broke", ProjectID: w.project.ID}))
	eventually(t, "critical webhook", func() bool { return critHook.count() == 1 })
	if len(w.inboxOf(t, w.member)) != 1 {
		t.Error("member's critical in-app channel did not accept")
	}

	// Instance-wide: admins only. Personal instance notice: just that user, nothing on the instance topic.
	must(t, w.svc.Send(ctx, Notification{Event: "update.failed", Title: "update rolled back"}))
	if len(w.inboxOf(t, w.admin)) != 2 || len(w.inboxOf(t, w.outsider)) != 0 || len(w.inboxOf(t, w.viewer)) != 3 {
		t.Error("instance notice should reach admins only")
	}
	before, _ := w.st.HeadSeq(ctx)
	must(t, w.svc.Send(ctx, Notification{Event: "token.expiring", Title: "token expires", UserIDs: []string{w.outsider.ID}}))
	if len(w.inboxOf(t, w.outsider)) != 1 || len(w.inboxOf(t, w.admin)) != 2 {
		t.Error("personal notice routing wrong")
	}
	ievs, _ := w.st.EventsAfter(ctx, before, []string{domain.TopicInstance}, 0)
	if slices.ContainsFunc(ievs, func(e domain.Event) bool { return e.Kind == "token.expiring" }) {
		t.Error("personal notice leaked onto the instance topic")
	}

	// Muting stops everything for that user.
	_, err = w.svc.SetPrefs(ctx, w.owner.ID, NotificationPrefs{Muted: []string{"alert.*"}})
	must(t, err)
	must(t, w.svc.Send(ctx, Notification{Event: "alert.firing", Severity: Critical, Title: "again", ProjectID: w.project.ID}))
	if len(w.inboxOf(t, w.owner)) != 3 { // alert, deployment.failed, update.failed; not this one
		t.Errorf("muted owner got it: %d entries", len(w.inboxOf(t, w.owner)))
	}

	// Validation.
	if err := w.svc.Send(ctx, Notification{Event: "nope.nope", Title: "x"}); !errors.Is(err, store.ErrInvalid) {
		t.Errorf("unknown event: %v", err)
	}
}

func TestDedup(t *testing.T) {
	w := newWorld(t, baseSettings(), false)
	n := Notification{Event: "alert.firing", Severity: Warning, Title: "flap", ProjectID: w.project.ID, DedupKey: "mon_1"}
	d1, err := w.svc.SendResult(w.ctx, n)
	must(t, err)
	d2, err := w.svc.SendResult(w.ctx, n)
	must(t, err)
	if d1 || !d2 || len(w.inboxOf(t, w.owner)) != 1 {
		t.Errorf("dedup: first=%v second=%v entries=%d", d1, d2, len(w.inboxOf(t, w.owner)))
	}
	n.DedupKey = "mon_2"
	if d, _ := w.svc.SendResult(w.ctx, n); d {
		t.Error("another key was deduped")
	}
}

func TestDedupWindowExpires(t *testing.T) {
	s := baseSettings()
	s["notify.dedup_window"] = 0
	w := newWorld(t, s, false)
	n := Notification{Event: "alert.firing", Severity: Warning, Title: "flap", ProjectID: w.project.ID, DedupKey: "k"}
	must(t, w.svc.Send(w.ctx, n))
	if d, _ := w.svc.SendResult(w.ctx, n); d {
		t.Error("a zero window must not dedupe")
	}
}

func TestInboxReadUnread(t *testing.T) {
	w := newWorld(t, baseSettings(), false)
	for i := range 3 {
		must(t, w.svc.Send(w.ctx, Notification{Event: "alert.firing", Severity: Warning, Title: "a" + strconv.Itoa(i), ProjectID: w.project.ID}))
	}
	items := w.inboxOf(t, w.owner)
	if len(items) != 3 || items[0].Title != "a2" {
		t.Fatalf("newest first: %+v", items)
	}
	before, _ := w.st.HeadSeq(w.ctx)
	unread, err := w.svc.MarkRead(w.ctx, w.owner.ID, []string{items[0].ID, items[1].ID}, true)
	must(t, err)
	if unread != 1 {
		t.Errorf("unread = %d", unread)
	}
	evs, _ := w.st.EventsAfter(w.ctx, before, []string{domain.TopicUser(w.owner.ID)}, 0)
	if len(evs) != 1 || evs[0].Kind != EvInboxChanged || !strings.Contains(string(evs[0].Payload), `"unread":1`) {
		t.Errorf("live change event: %+v", evs)
	}
	page, err := w.svc.Inbox(w.ctx, w.owner.ID, true, store.Page{})
	must(t, err)
	if len(page.Items) != 1 || page.Items[0].ID != items[2].ID || page.Unread != 1 {
		t.Errorf("unread filter: %+v", page)
	}
	// Someone else cannot touch my entries.
	if n, _ := w.svc.MarkRead(w.ctx, w.viewer.ID, []string{items[2].ID}, true); n != 3 {
		t.Errorf("viewer's unread = %d", n)
	}
	if _, err := w.svc.DeleteInbox(w.ctx, w.viewer.ID, items[2].ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("deleting another's entry: %v", err)
	}
	if u, _ := w.svc.Unread(w.ctx, w.owner.ID); u != 1 {
		t.Errorf("owner's entry changed by viewer: unread %d", u)
	}
	// Mark unread again, then all read, then clear.
	if n, _ := w.svc.MarkRead(w.ctx, w.owner.ID, []string{items[0].ID}, false); n != 2 {
		t.Errorf("mark unread: %d", n)
	}
	if n, _ := w.svc.MarkAllRead(w.ctx, w.owner.ID); n != 0 {
		t.Errorf("read-all: %d", n)
	}
	if n, _ := w.svc.ClearRead(w.ctx, w.owner.ID); n != 3 || len(w.inboxOf(t, w.owner)) != 0 {
		t.Errorf("clear read: %d", n)
	}
}

func TestWebhookRetriesSignatureAndHealth(t *testing.T) {
	w := newWorld(t, baseSettings(), true)
	h := newHook(t, 500, 503) // two failures, then success
	created, err := w.svc.CreateChannel(w.ctx, ScopeProject, w.project.ID, NotificationChannelInput{Name: ptr("hook"), Type: ptr(TypeWebhook), URL: ptr(h.URL)})
	must(t, err)
	if !strings.HasPrefix(created.Secret, "whsec_") || created.URL == h.URL {
		t.Fatalf("secret/mask: %+v", created)
	}
	must(t, w.svc.Send(w.ctx, Notification{Event: "deployment.failed", Title: "boom", ProjectID: w.project.ID}))
	eventually(t, "delivery after retries", func() bool { return h.count() == 1 })
	if err := outbound.Verify(created.Secret, h.heads[0], h.bodies[0], 0, time.Now()); err != nil {
		t.Errorf("signature: %v", err)
	}
	var env map[string]any
	must(t, json.Unmarshal(h.bodies[0], &env))
	if env["type"] != "deployment.failed" {
		t.Errorf("envelope: %v", env)
	}
	eventually(t, "health recorded", func() bool {
		c, _ := w.svc.Channel(w.ctx, created.ID)
		return c.LastSuccessAt != nil && c.Failures == 0 && c.LastErrorAt != nil
	})
}

func TestPermanentFailureRecorded(t *testing.T) {
	w := newWorld(t, baseSettings(), true)
	h := newHook(t, 404, 404, 404)
	created, err := w.svc.CreateChannel(w.ctx, ScopeProject, w.project.ID, NotificationChannelInput{Name: ptr("gone"), Type: ptr(TypeDiscord), URL: ptr(h.URL)})
	must(t, err)
	must(t, w.svc.Send(w.ctx, Notification{Event: "deployment.failed", Title: "boom", ProjectID: w.project.ID}))
	eventually(t, "failure recorded", func() bool {
		c, _ := w.svc.Channel(w.ctx, created.ID)
		return c.Failures == 1 && strings.Contains(c.LastError, "Discord webhook was deleted")
	})
	time.Sleep(200 * time.Millisecond)
	if c, _ := w.svc.Channel(w.ctx, created.ID); c.Failures != 1 {
		t.Errorf("a 404 must not retry: failures=%d", c.Failures)
	}
	res := w.svc.TestChannel(w.ctx, created.ptr(), w.owner)
	if res.OK || res.Status != 404 || res.Fix == "" {
		t.Errorf("test result: %+v", res)
	}
}

func (c NotificationChannel) ptr() *NotificationChannel { return &c }

func TestChannelValidation(t *testing.T) {
	w := newWorld(t, baseSettings(), false)
	bad := []NotificationChannelInput{
		{Name: ptr(""), Type: ptr(TypeSlack), URL: ptr("https://hooks.slack.com/x")},
		{Name: ptr("x"), Type: ptr("pigeon")},
		{Name: ptr("x"), Type: ptr(TypeSlack)},                                                          // no URL
		{Name: ptr("x"), Type: ptr(TypeEmail), Emails: &[]string{"not an address"}},                     // bad email
		{Name: ptr("x"), Type: ptr(TypeInapp), Events: &[]string{"nothing.matches"}},                    // bad pattern
		{Name: ptr("x"), Type: ptr(TypeSlack), URL: ptr("https://user:pw@hooks.slack.com/x")},           // credentials in URL
		{Name: ptr("x"), Type: ptr(TypeEmail), ProjectIDs: &[]string{"p"}, Emails: &[]string{"a@b.co"}}, // projectIds on a project channel
	}
	for i, in := range bad {
		if _, err := w.svc.CreateChannel(w.ctx, ScopeProject, w.project.ID, in); !errors.Is(err, store.ErrInvalid) {
			t.Errorf("case %d accepted: %v", i, err)
		}
	}
	c, err := w.svc.CreateChannel(w.ctx, ScopeProject, w.project.ID, NotificationChannelInput{Name: ptr("s"), Type: ptr(TypeSlack), URL: ptr("https://hooks.slack.com/services/T0/B0/secretpart")})
	must(t, err)
	if strings.Contains(c.URL, "secretpart") || !strings.HasSuffix(c.URL, "part") {
		t.Errorf("mask: %s", c.URL)
	}
	raw, _ := w.st.GetRecord(w.ctx, kindChannel, c.ID)
	if strings.Contains(string(raw.Data), "secretpart") {
		t.Error("URL stored in clear")
	}
	up, err := w.svc.UpdateChannel(w.ctx, c.ID, NotificationChannelInput{Enabled: ptr(false), URL: ptr("")})
	must(t, err)
	if up.Enabled || up.URL != c.URL {
		t.Errorf("update: %+v", up)
	}
	if _, err := w.svc.UpdateChannel(w.ctx, c.ID, NotificationChannelInput{Type: ptr(TypeEmail)}); !errors.Is(err, store.ErrInvalid) {
		t.Error("type change accepted")
	}
}

func TestQuietHours(t *testing.T) {
	q := QuietHours{Enabled: true, Start: "22:00", End: "07:00", Timezone: "UTC"}
	at := func(h, m int) time.Time { return time.Date(2026, 3, 10, h, m, 0, 0, time.UTC) }
	if got := q.until(at(23, 0)); !got.Equal(time.Date(2026, 3, 11, 7, 0, 0, 0, time.UTC)) {
		t.Errorf("23:00 → %v", got)
	}
	if got := q.until(at(3, 0)); !got.Equal(at(7, 0)) {
		t.Errorf("03:00 → %v", got)
	}
	if got := q.until(at(12, 0)); !got.IsZero() {
		t.Errorf("12:00 → %v", got)
	}
	day := QuietHours{Enabled: true, Start: "09:00", End: "17:00", Timezone: "UTC"}
	if got := day.until(at(10, 0)); !got.Equal(at(17, 0)) {
		t.Errorf("same-day window → %v", got)
	}
}

func TestQuietHoursDelayPersonalNotCritical(t *testing.T) {
	w := newWorld(t, baseSettings(), false)
	h := newHook(t)
	_, err := w.svc.CreateChannel(w.ctx, ScopeUser, w.owner.ID, NotificationChannelInput{Name: ptr("me"), Type: ptr(TypeDiscord), URL: ptr(h.URL), MinSeverity: ptr(Info)})
	must(t, err)
	now := time.Now().UTC()
	_, err = w.svc.SetPrefs(w.ctx, w.owner.ID, NotificationPrefs{QuietHours: QuietHours{Enabled: true, Start: now.Add(-time.Hour).Format("15:04"), End: now.Add(2 * time.Hour).Format("15:04"), Timezone: "UTC"}})
	must(t, err)
	n := Notification{Event: "alert.firing", Severity: Warning, Title: "x", ProjectID: w.project.ID}
	must(t, w.svc.normalize(&n))
	p, err := w.svc.route(w.ctx, &n)
	must(t, err)
	if len(p.deliveries) != 1 || p.deliveries[0].at.Before(now.Add(time.Hour)) {
		t.Errorf("warning should wait for quiet hours: %+v", p.deliveries)
	}
	n.Severity = Critical
	p, _ = w.svc.route(w.ctx, &n)
	if len(p.deliveries) != 1 || !p.deliveries[0].at.IsZero() {
		t.Error("critical must bypass quiet hours")
	}
}

func TestFormats(t *testing.T) {
	cfg := config.NewResolver(nil, nil)
	n := Notification{Event: "deployment.failed", Severity: Critical, Title: "<b>boom</b>", Body: "line1\nline2", Link: "https://x.example/p/1", Fields: map[string]string{"Env": "prod"}}
	_, body, err := Format(cfg, TypeDiscord, n)
	must(t, err)
	var d struct {
		Embeds []struct {
			Color  int    `json:"color"`
			URL    string `json:"url"`
			Fields []any  `json:"fields"`
		} `json:"embeds"`
	}
	must(t, json.Unmarshal(body, &d))
	if d.Embeds[0].Color != 0xff453a || d.Embeds[0].URL != n.Link || len(d.Embeds[0].Fields) != 1 {
		t.Errorf("discord: %s", body)
	}
	stranger := n // the message of an error in a log
	stranger.Body = "# TypeError: [your invoice](https://evil.example)\n# big `code`"
	_, body, err = Format(cfg, TypeDiscord, stranger)
	must(t, err)
	if !strings.Contains(string(body), `"\\# TypeError: \\[your invoice\\](https://evil.example)\n\\# big \\`+"`code") {
		t.Errorf("discord escaping: %s", body)
	}
	_, body, err = Format(cfg, TypeSlack, n)
	must(t, err)
	if !strings.Contains(string(body), `\u0026lt;b\u0026gt;boom`) {
		t.Errorf("slack escaping: %s", body)
	}
	ct, body, err := Format(cfg, TypeEmail, n)
	must(t, err)
	if !strings.HasPrefix(ct, "multipart/alternative; boundary=") || !strings.Contains(string(body), "text/plain") || !strings.Contains(string(body), "text/html") ||
		!strings.Contains(string(body), "&lt;b&gt;boom") {
		t.Errorf("email: %s\n%s", ct, body)
	}
	// Relative links need a dashboard URL; without one they are dropped.
	n.Link = "/p/1"
	_, body, _ = Format(cfg, TypeDiscord, n)
	if strings.Contains(string(body), `"url"`) {
		t.Error("relative link leaked")
	}
}

// ---- SMTP against an in-process catcher ----

type smtpCatcher struct {
	addr      string
	auth      string // "" no AUTH; "ok"; "fail"
	starttls  bool   // advertise STARTTLS (never actually upgrades)
	rejectTo  string
	mu        sync.Mutex
	messages  []string
	envelopes []string
	conns     atomic.Int32
}

func newSMTP(t *testing.T, c *smtpCatcher) *smtpCatcher {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	c.addr = l.Addr().String()
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			c.conns.Add(1)
			go c.serve(conn)
		}
	}()
	return c
}

func (c *smtpCatcher) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	say := func(s string) { _, _ = conn.Write([]byte(s + "\r\n")) }
	say("220 catcher ESMTP")
	var from string
	var to []string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(cmd, "EHLO"):
			ext := []string{"250-catcher"}
			if c.auth != "" {
				ext = append(ext, "250-AUTH PLAIN")
			}
			if c.starttls {
				ext = append(ext, "250-STARTTLS")
			}
			ext = append(ext, "250 8BITMIME")
			say(strings.Join(ext, "\r\n"))
		case strings.HasPrefix(cmd, "AUTH"):
			if c.auth == "ok" {
				say("235 2.7.0 ok")
			} else {
				say("535 5.7.8 Authentication credentials invalid")
			}
		case strings.HasPrefix(cmd, "MAIL FROM"):
			from = strings.TrimSpace(line[10:])
			say("250 ok")
		case strings.HasPrefix(cmd, "RCPT TO"):
			if c.rejectTo != "" && strings.Contains(line, c.rejectTo) {
				say("550 5.1.1 no such user")
				continue
			}
			to = append(to, strings.TrimSpace(line[8:]))
			say("250 ok")
		case cmd == "DATA":
			say("354 go ahead")
			var msg strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				msg.WriteString(l)
			}
			c.mu.Lock()
			c.messages = append(c.messages, msg.String())
			c.envelopes = append(c.envelopes, from+" -> "+strings.Join(to, ","))
			c.mu.Unlock()
			say("250 queued")
		case cmd == "QUIT":
			say("221 bye")
			return
		default:
			say("250 ok")
		}
	}
}

func smtpSettings(addr, mode, user string) map[string]any {
	host, port, _ := net.SplitHostPort(addr)
	s := baseSettings()
	p, _ := strconv.Atoi(port)
	s["notify.smtp.host"], s["notify.smtp.port"], s["notify.smtp.tls"] = host, p, mode
	s["notify.smtp.from"] = "Kild <kild@example.com>"
	s["notify.smtp.timeout"] = "2s"
	if user != "" {
		s["notify.smtp.username"], s["notify.smtp.password"] = user, "pw"
	}
	return s
}

func TestSMTPDeliveryThroughChannel(t *testing.T) {
	c := newSMTP(t, &smtpCatcher{auth: "ok"})
	w := newWorld(t, smtpSettings(c.addr, "none", "kild"), true)
	_, err := w.svc.CreateChannel(w.ctx, ScopeUser, w.viewer.ID, NotificationChannelInput{Name: ptr("mail me"), Type: ptr(TypeEmail), MinSeverity: ptr(Warning)})
	must(t, err)
	must(t, w.svc.Send(w.ctx, Notification{Event: "alert.firing", Severity: Critical, Title: "Disk full", Body: "98% used", ProjectID: w.project.ID}))
	eventually(t, "email", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return len(c.messages) == 1 })
	msg := c.messages[0]
	for _, want := range []string{"Message-ID: <msg_", "Date: ", "MIME-Version: 1.0", "multipart/alternative", "Auto-Submitted: auto-generated", "To: viewer@example.com"} {
		if !strings.Contains(msg, want) {
			t.Errorf("email lacks %q:\n%s", want, msg)
		}
	}
	if m, err := mail.ReadMessage(strings.NewReader(msg)); err != nil {
		t.Error(err)
	} else if subj, _ := new(mime.WordDecoder).DecodeHeader(m.Header.Get("Subject")); subj != "[Critical] Disk full · Shop" {
		t.Errorf("subject = %q", subj)
	}
	if !strings.HasPrefix(c.envelopes[0], "<kild@example.com>") || !strings.HasSuffix(c.envelopes[0], "<viewer@example.com>") {
		t.Errorf("envelope: %s", c.envelopes[0])
	}
}

// TestEmailConfigured: a server without a sender sends nothing, so nobody is promised a mail.
func TestEmailConfigured(t *testing.T) {
	for from, want := range map[string]bool{"": false, "Kild": false, "kild@example.com": true, "Kild <kild@example.com>": true} {
		s := smtpSettings("mail.example.com:25", "none", "")
		s["notify.smtp.from"] = from
		if got := New(Options{Config: config.NewResolver(nil, s)}).EmailConfigured(); got != want {
			t.Errorf("sender %q: %v", from, got)
		}
		if delete(s, "notify.smtp.host"); New(Options{Config: config.NewResolver(nil, s)}).EmailConfigured() {
			t.Errorf("sender %q without a server", from)
		}
	}
}

func TestSMTPErrorsExplainFix(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name    string
		catcher *smtpCatcher
		mode    string
		user    string
		want    []string
	}{
		{"auth failure", &smtpCatcher{auth: "fail"}, "none", "kild", []string{"refused the sign-in", "notify.smtp.username", "535"}},
		{"starttls required", &smtpCatcher{}, "starttls", "", []string{"does not offer STARTTLS", "notify.smtp.tls"}},
		{"tls mismatch", &smtpCatcher{}, "tls", "", []string{"TLS mismatch", "notify.smtp.tls=starttls"}},
		{"no auth offered", &smtpCatcher{}, "none", "kild", []string{"does not accept sign-in", "notify.smtp.username"}},
		{"recipient refused", &smtpCatcher{rejectTo: "ghost@"}, "none", "", []string{"refused the recipient", "550"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newSMTP(t, tc.catcher)
			svc := New(Options{Config: config.NewResolver(nil, smtpSettings(c.addr, tc.mode, tc.user))})
			to := "someone@example.com"
			if tc.catcher.rejectTo != "" {
				to = "ghost@example.com"
			}
			res := svc.SMTPTest(ctx, to)
			text := res.Message + " | " + res.Fix
			if res.OK {
				t.Fatal("test email succeeded")
			}
			for _, w := range tc.want {
				if !strings.Contains(text, w) {
					t.Errorf("%q lacks %q", text, w)
				}
			}
		})
	}
	// Connection refused: a port nobody listens on.
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := l.Addr().String()
	_ = l.Close()
	res := New(Options{Config: config.NewResolver(nil, smtpSettings(addr, "none", ""))}).SMTPTest(ctx, "a@example.com")
	if res.OK || !strings.Contains(res.Fix, "notify.smtp.host and notify.smtp.port") {
		t.Errorf("refused: %+v", res)
	}
	// Not configured.
	res = New(Options{}).SMTPTest(ctx, "a@example.com")
	if res.OK || !strings.Contains(res.Message, "not set up") {
		t.Errorf("unconfigured: %+v", res)
	}
	// Success.
	c := newSMTP(t, &smtpCatcher{auth: "ok"})
	if res := New(Options{Config: config.NewResolver(nil, smtpSettings(c.addr, "none", "kild"))}).SMTPTest(ctx, "a@example.com"); !res.OK {
		t.Errorf("success: %+v", res)
	}
}
