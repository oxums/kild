package statuspage

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/store"
)

// memRecords is an in-memory Records that pages like the store (by id).
type memRecords struct {
	mu sync.Mutex
	m  map[string]*store.Record
}

func (r *memRecords) PutRecord(_ context.Context, rec *store.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.m == nil {
		r.m = map[string]*store.Record{}
	}
	cp := *rec
	cp.Data = append([]byte(nil), rec.Data...)
	r.m[rec.Kind+"/"+rec.ID] = &cp
	return nil
}

func (r *memRecords) GetRecord(_ context.Context, kind, id string) (*store.Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if x := r.m[kind+"/"+id]; x != nil {
		cp := *x
		return &cp, nil
	}
	return nil, store.ErrNotFound
}

func (r *memRecords) ListRecords(_ context.Context, f store.RecordFilter, p store.Page) (store.List[*store.Record], error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*store.Record
	for _, x := range r.m {
		if x.Kind == f.Kind && x.ID > p.After {
			cp := *x
			out = append(out, &cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	l := store.List[*store.Record]{Items: out}
	if p.Limit > 0 && len(out) > p.Limit {
		l.Items, l.Next = out[:p.Limit], out[p.Limit-1].ID
	}
	return l, nil
}

func (r *memRecords) DeleteRecord(_ context.Context, kind, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.m[kind+"/"+id] == nil {
		return store.ErrNotFound
	}
	delete(r.m, kind+"/"+id)
	return nil
}

type fakeSender struct {
	mu   sync.Mutex
	toks map[string][]string // address → confirmation tokens mailed
}

func (f *fakeSender) Confirm(_ context.Context, sub *Subscriber, tok string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.toks == nil {
		f.toks = map[string][]string{}
	}
	f.toks[sub.Email] = append(f.toks[sub.Email], tok)
	return nil
}

func (f *fakeSender) last(addr string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := f.toks[addr]
	if len(t) == 0 {
		return ""
	}
	return t[len(t)-1]
}

func (f *fakeSender) count(addr string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.toks[addr])
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func testSubs(l Limits) (*Subscriptions, *fakeSender, *clock, *memRecords) {
	snd, clk, rec := &fakeSender{}, &clock{time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)}, &memRecords{}
	base := Limits{EmailOn: true, WebhookOn: true, EmailConfigured: true, Max: 100, ConfirmLifetime: 24 * time.Hour, PerAddress: 1000, Global: 1000, Window: time.Minute, Resend: 2 * time.Minute}
	if l.Max != 0 {
		base.Max = l.Max
	}
	if l.PerAddress != 0 {
		base.PerAddress, base.Global = l.PerAddress, l.Global
	}
	return &Subscriptions{Records: rec, Send: snd, Now: clk.now, Limits: func() Limits { return base }}, snd, clk, rec
}

func subscribeConfirmed(t *testing.T, s *Subscriptions, snd *fakeSender, addr string) *Subscriber {
	t.Helper()
	ctx := context.Background()
	if err := s.Subscribe(ctx, "email", addr, "", "1.2.3.4"); err != nil {
		t.Fatal(err)
	}
	s.Wait()
	sub, st, err := s.Confirm(ctx, snd.last(addr))
	if err != nil || st != LinkOK {
		t.Fatalf("confirm %s: %v %v", addr, st, err)
	}
	return sub
}

// Edge 5: the form answers the same whatever the address's state, and a
// confirmation link for a computable id with a guessed secret tells nothing.
func TestSubscribeNoEnumeration(t *testing.T) {
	ctx := context.Background()
	s, snd, clk, _ := testSubs(Limits{})
	sub := subscribeConfirmed(t, s, snd, "known@example.com")
	clk.t = clk.t.Add(time.Hour)
	for _, addr := range []string{"known@example.com", "new@example.com"} {
		if err := s.Subscribe(ctx, "email", addr, "", "1.2.3.4"); err != nil {
			t.Fatalf("%s: the answer differs: %v", addr, err)
		}
	}
	s.Wait()
	if n := snd.count("known@example.com"); n != 1 {
		t.Fatalf("a confirmed address got %d confirmation mails, want only the first", n)
	}
	guess := SubscriberID("email", "known@example.com") + "." + strings.Repeat("0", 64)
	if _, st := s.Peek(ctx, guess); st != LinkInvalid {
		t.Fatalf("a guessed link for a confirmed address answered %q: that tells who subscribed", st)
	}
	if sub.UnsubToken == "" || !strings.HasPrefix(sub.UnsubToken, sub.ID+".") || len(sub.UnsubToken) < len(sub.ID)+60 {
		t.Fatalf("unsubscribe token %q is not id plus a long secret", sub.UnsubToken)
	}
	if !s.Unsubscribe(ctx, sub.ID+"."+strings.Repeat("a", 64)) {
		t.Fatal("a wrong unsubscribe token must look the same as a right one")
	}
	if _, err := s.Records.GetRecord(ctx, SubscriberKind, sub.ID); err != nil {
		t.Fatal("a guessed unsubscribe token removed the subscriber")
	}
	if !s.Unsubscribe(ctx, sub.UnsubToken) {
		t.Fatal("unsubscribe failed")
	}
	if _, err := s.Records.GetRecord(ctx, SubscriberKind, sub.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("the real token did not remove the subscriber")
	}
}

// Edge 6: a confirmation link works once, then says already; expired links fail.
func TestConfirmOnce(t *testing.T) {
	ctx := context.Background()
	s, snd, clk, _ := testSubs(Limits{})
	if err := s.Subscribe(ctx, "email", "a@example.com", "", "c"); err != nil {
		t.Fatal(err)
	}
	s.Wait()
	tok := snd.last("a@example.com")
	if _, st, _ := s.Confirm(ctx, tok); st != LinkOK {
		t.Fatalf("first use: %s", st)
	}
	if _, st, _ := s.Confirm(ctx, tok); st != LinkAlready {
		t.Fatalf("second use: %s, want already", st)
	}
	if err := s.Subscribe(ctx, "email", "b@example.com", "", "c"); err != nil {
		t.Fatal(err)
	}
	s.Wait()
	clk.t = clk.t.Add(25 * time.Hour)
	if _, st, _ := s.Confirm(ctx, snd.last("b@example.com")); st != LinkInvalid {
		t.Fatalf("expired link: %s", st)
	}
	if n, _ := s.Purge(ctx); n != 1 {
		t.Fatalf("purge removed %d expired subscriptions, want 1", n)
	}
	if _, st, _ := s.Confirm(ctx, "garbage"); st != LinkInvalid {
		t.Fatalf("garbage: %s", st)
	}
}

// Edge 7: without SMTP the form says so with the setting to change.
func TestEmailNeedsSMTP(t *testing.T) {
	s, _, _, _ := testSubs(Limits{})
	s.Limits = func() Limits {
		return Limits{EmailOn: true, WebhookOn: true, Max: 10, PerAddress: 10, Global: 10, Window: time.Minute}
	}
	err := s.Subscribe(context.Background(), "email", "a@example.com", "", "c")
	var off *OffError
	if !errors.As(err, &off) || !strings.Contains(off.Fix, "notify.smtp.host") {
		t.Fatalf("got %v, want an OffError naming notify.smtp.host", err)
	}
}

// Edge 10: per-address and global limits; past them the form answers rate limited.
func TestSubscribeRateLimit(t *testing.T) {
	ctx := context.Background()
	s, _, clk, _ := testSubs(Limits{PerAddress: 2, Global: 3})
	for i, want := range []error{nil, nil, ErrRateLimited} {
		if err := s.Subscribe(ctx, "email", "x@example.com", "", "1.1.1.1"); !errors.Is(err, want) {
			t.Fatalf("attempt %d: %v, want %v", i+1, err, want)
		}
	}
	if err := s.Subscribe(ctx, "email", "y@example.com", "", "2.2.2.2"); err != nil {
		t.Fatal(err)
	}
	if err := s.Subscribe(ctx, "email", "z@example.com", "", "3.3.3.3"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("over the global limit: %v", err)
	}
	clk.t = clk.t.Add(time.Minute)
	if err := s.Subscribe(ctx, "email", "z@example.com", "", "3.3.3.3"); err != nil {
		t.Fatalf("a new window: %v", err)
	}
	s.Wait()
}

type recDeliverer struct {
	mu   sync.Mutex
	got  map[string][]string // address → message bodies
	fail map[string]error
	hook func()
}

func (d *recDeliverer) Deliver(_ context.Context, sub *Subscriber, m Message) error {
	d.mu.Lock()
	if d.got == nil {
		d.got = map[string][]string{}
	}
	d.got[sub.Email] = append(d.got[sub.Email], m.Body)
	err, hook := d.fail[sub.Email], d.hook
	d.hook = nil
	d.mu.Unlock()
	if hook != nil {
		hook()
	}
	return err
}

func noSleep(context.Context, time.Duration) error { return nil }

// Edge 8: updates queued before a drain collapse to the newest, and a newer
// update during a drain restarts it, so nobody gets the stale one after it.
func TestFanoutCollapse(t *testing.T) {
	ctx := context.Background()
	s, snd, clk, rec := testSubs(Limits{})
	for _, a := range []string{"a@example.com", "b@example.com", "c@example.com"} {
		subscribeConfirmed(t, s, snd, a)
	}
	f := FanoutLimits{Rate: 1000, Batch: 1, MaxFailures: 5}
	_ = s.Enqueue(ctx, Message{IncidentID: "inc1", Body: "first"})
	clk.t = clk.t.Add(time.Second)
	_ = s.Enqueue(ctx, Message{IncidentID: "inc1", Body: "second"})
	d := &recDeliverer{}
	if err := s.Drain(ctx, d, f, "me", noSleep); err != nil {
		t.Fatal(err)
	}
	for a, got := range d.got {
		if len(got) != 1 || got[0] != "second" {
			t.Fatalf("%s got %v, want only the newest", a, got)
		}
	}
	if len(d.got) != 3 {
		t.Fatalf("%d subscribers got it, want 3", len(d.got))
	}
	if _, err := rec.GetRecord(ctx, OutboxKind, "inc1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("the outbox stays after everyone got it")
	}

	// A newer update lands while the first page is going out.
	clk.t = clk.t.Add(time.Second)
	_ = s.Enqueue(ctx, Message{IncidentID: "inc1", Body: "third"})
	d = &recDeliverer{hook: func() {
		clk.t = clk.t.Add(time.Second)
		_ = s.Enqueue(ctx, Message{IncidentID: "inc1", Body: "fourth"})
	}}
	if err := s.Drain(ctx, d, f, "me", noSleep); err != nil {
		t.Fatal(err)
	}
	for a, got := range d.got {
		if got[len(got)-1] != "fourth" || strings.Contains(strings.Join(got, ","), "third,third") {
			t.Fatalf("%s got %v, want to end with the newest", a, got)
		}
		for _, b := range got[1:] {
			if b == "third" {
				t.Fatalf("%s got the stale update after the newer one: %v", a, got)
			}
		}
	}
	if len(d.got) != 3 {
		t.Fatalf("%d subscribers got the newest, want 3", len(d.got))
	}

	// A deleted incident stops its queue.
	_ = s.Enqueue(ctx, Message{IncidentID: "inc2", Body: "x"})
	s.Drop(ctx, "inc2")
	d = &recDeliverer{}
	_ = s.Drain(ctx, d, f, "me", noSleep)
	if len(d.got) != 0 {
		t.Fatalf("a dropped update was sent: %v", d.got)
	}
}

// Edge 9: a hard failure disables at once, transient ones after max_failures,
// and a success resets the count.
func TestSubscriberDisabled(t *testing.T) {
	ctx := context.Background()
	s, snd, clk, _ := testSubs(Limits{})
	hard := subscribeConfirmed(t, s, snd, "hard@example.com")
	soft := subscribeConfirmed(t, s, snd, "soft@example.com")
	f := FanoutLimits{Rate: 1000, Batch: 10, MaxFailures: 2}
	d := &recDeliverer{fail: map[string]error{
		"hard@example.com": &PermanentError{Err: errors.New("550 no such user")},
		"soft@example.com": errors.New("timeout"),
	}}
	read := func(id string) *Subscriber {
		sub, _ := s.get(ctx, id)
		return sub
	}
	_ = s.Enqueue(ctx, Message{IncidentID: "i", Body: "1"})
	_ = s.Drain(ctx, d, f, "me", noSleep)
	if h := read(hard.ID); !h.Disabled || !strings.Contains(h.DisabledReason, "550") {
		t.Fatalf("hard bounce: disabled=%v reason=%q", h.Disabled, h.DisabledReason)
	}
	if so := read(soft.ID); so.Disabled || so.Failures != 1 {
		t.Fatalf("one transient failure: disabled=%v failures=%d", so.Disabled, so.Failures)
	}
	d.fail = nil
	clk.t = clk.t.Add(time.Second)
	_ = s.Enqueue(ctx, Message{IncidentID: "i", Body: "2"})
	_ = s.Drain(ctx, d, f, "me", noSleep)
	if so := read(soft.ID); so.Failures != 0 {
		t.Fatalf("a success did not reset failures: %d", so.Failures)
	}
	if got := d.got["hard@example.com"]; len(got) != 1 {
		t.Fatalf("a disabled subscriber was sent to again: %v", got)
	}
	d.fail = map[string]error{"soft@example.com": errors.New("timeout")}
	for i := range 2 {
		clk.t = clk.t.Add(time.Second)
		_ = s.Enqueue(ctx, Message{IncidentID: "i", Body: string(rune('3' + i))})
		_ = s.Drain(ctx, d, f, "me", noSleep)
	}
	if so := read(soft.ID); !so.Disabled {
		t.Fatalf("two failures in a row with max 2: not disabled (failures %d)", so.Failures)
	}
	if sub, err := s.Enable(ctx, soft.ID); err != nil || sub.Disabled || sub.Failures != 0 {
		t.Fatalf("enable: %+v %v", sub, err)
	}
}

type fakeTarget struct {
	order    []string
	failPut  string
	switched map[string]string
}

func (t *fakeTarget) Put(_ context.Context, f File) (string, error) {
	t.order = append(t.order, f.Path)
	if f.Path == t.failPut {
		return "", errors.New("disk full")
	}
	return "h-" + f.Path, nil
}

func (t *fakeTarget) Switch(_ context.Context, files map[string]string, _ map[string]int64) error {
	t.order = append(t.order, "switch")
	t.switched = files
	return nil
}

// Edge 12: assets first, the index last, then one switch; no index, no switch.
func TestPublishOrder(t *testing.T) {
	ft := &fakeTarget{}
	files := []File{{Path: IndexFile, Data: []byte("x")}, {Path: "status.json"}, {Path: "cal-sans.woff2"}}
	if _, err := Publish(context.Background(), ft, files); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(ft.order, ","); got != "status.json,cal-sans.woff2,index.html,switch" {
		t.Fatalf("order %s", got)
	}
	ft = &fakeTarget{}
	if _, err := Publish(context.Background(), ft, []File{{Path: "a.css"}}); err == nil || ft.switched != nil {
		t.Fatal("a copy without index.html was switched to")
	}
}

// Edge 11: a failed upload never switches, retries back off, and the admins
// get one alert after alert_after failures and one when it works again.
func TestPublishFailure(t *testing.T) {
	ctx := context.Background()
	ft := &fakeTarget{failPut: IndexFile}
	var alerts []bool
	n := 0
	p := &Publisher{
		Target: func(context.Context) (Target, error) { return ft, nil },
		Render: func(context.Context) ([]File, string, error) {
			n++
			return []File{{Path: "status.json"}, {Path: IndexFile}}, "k" + string(rune('0'+n)), nil
		},
		Interval:   func() time.Duration { return 5 * time.Minute },
		AlertAfter: func() int { return 2 },
		Alert:      func(_ context.Context, failed bool, _ PublishState) { alerts = append(alerts, failed) },
	}
	for range 3 {
		if err := p.Once(ctx, false); err == nil {
			t.Fatal("want an error")
		}
	}
	if ft.switched != nil {
		t.Fatal("switched after a failed upload")
	}
	if st := p.State(); st.Failures != 3 || st.LastError == "" || !st.LastSuccess.IsZero() {
		t.Fatalf("state %+v", st)
	}
	if len(alerts) != 1 || !alerts[0] {
		t.Fatalf("alerts %v, want one failure alert", alerts)
	}
	if d := time.Until(p.after(errors.New("x"))); d < 100*time.Second || d > 5*time.Minute {
		t.Fatalf("backoff after 3 failures is %s, want 2 min (30 s doubling)", d)
	}
	ft.failPut = ""
	if err := p.Once(ctx, false); err != nil {
		t.Fatal(err)
	}
	if len(alerts) != 2 || alerts[1] {
		t.Fatalf("alerts %v, want one recovery alert", alerts)
	}
	ft.order = nil
	n-- // the same key: nothing changed
	if err := p.Once(ctx, false); err != nil || len(ft.order) != 0 {
		t.Fatalf("an unchanged page was uploaded again: %v %v", ft.order, err)
	}
}

// Edge 13: a custom domain still waiting for DNS or its certificate never
// replaces the working address in links.
func TestCustomDomainPending(t *testing.T) {
	def := "https://kild.example.com/status"
	if got := PageURL(def, []DomainState{{Host: "status.example.com", Step: "Not ready"}}); got != def {
		t.Fatalf("pending domain used: %s", got)
	}
	if got := PageURL(def, []DomainState{{Host: "a.example.com"}, {Host: "status.example.com", Ready: true}}); got != "https://status.example.com" {
		t.Fatalf("ready domain not used: %s", got)
	}
}
