package rotation_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dbx"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/rotation"
	"github.com/lu2000luk/kild/core/rotation/rotationtest"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
)

var t0 = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

type world struct {
	h   *rotationtest.Host
	e   *rotation.Engine
	cfg *config.Resolver
	ctx context.Context
}

func newWorld() *world {
	h := rotationtest.New(t0)
	cfg := config.NewResolver(config.NewMemStore(), nil)
	e := rotation.New(h, cfg, nil)
	e.Now = func() time.Time { return h.Now }
	e.Sleep = func(context.Context, time.Duration) {}
	return &world{h: h, e: e, cfg: cfg, ctx: context.Background()}
}

func (w *world) set(t *testing.T, key string, v any) {
	t.Helper()
	if err := w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, ""); err != nil {
		t.Fatal(err)
	}
}

func (w *world) start(t *testing.T, env, owner, name string) string {
	t.Helper()
	r, err := w.e.Start(w.ctx, rotation.StartRequest{EnvironmentID: env, Owner: owner, Name: name, Rotator: domain.RotatorRandom, Trigger: rotation.TriggerManual, By: "usr_1"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	return r.ID
}

// step runs one job of the run, moving the clock to when it is booked.
func (w *world) step(id string) error {
	if at, ok := w.h.Booked[id]; ok && at.After(w.h.Now) {
		w.h.Now = at
	}
	return w.e.Advance(w.ctx, id)
}

// drive runs the run's jobs until it ends, calling check after each.
func (w *world) drive(t *testing.T, id string, check func()) *rotation.Run {
	t.Helper()
	for range 400 {
		if r := w.h.Run(id); r.Terminal() {
			return r
		}
		_ = w.step(id) // an error retries the job, as the queue would
		if check != nil {
			check()
		}
	}
	t.Fatalf("run %s did not end: %+v", id, w.h.Run(id).RunView)
	return nil
}

// until steps the run until ok says so.
func (w *world) until(t *testing.T, id string, ok func(r *rotation.Run) bool) *rotation.Run {
	t.Helper()
	for range 100 {
		r := w.h.Run(id)
		if ok(r) {
			return r
		}
		if r.Terminal() {
			t.Fatalf("run ended before the condition: %+v", r.RunView)
		}
		_ = w.step(id)
	}
	t.Fatalf("condition never held: %+v", w.h.Run(id).RunView)
	return nil
}

func (w *world) working(t *testing.T, env string) func() {
	return func() {
		t.Helper()
		if err := w.h.Working(env, "api", "worker"); err != nil {
			t.Fatal(err)
		}
	}
}

func head(w *world, env string) *domain.Revision { return w.h.Envs[env].Head() }

// Exit check: a Postgres template's password rotates against the fake
// engine, and the dependents redeploy in order (API before Worker, which
// takes API's URL); Web, which doesn't use it, is left alone.
func TestPostgresTemplateRotation(t *testing.T) {
	w := newWorld()
	env := w.h.PostgresTemplate("env_1", "prj_1")
	id := w.start(t, "env_1", "db", "POSTGRES_PASSWORD")
	r := w.drive(t, id, w.working(t, "env_1"))
	if r.State != rotation.StateSucceeded || r.Error != "" {
		t.Fatalf("state %s: %s", r.State, r.Error)
	}
	if r.Strategy != dbx.StrategyAlternate || r.Login != "app" || r.NewLogin != "app_kild" {
		t.Fatalf("strategy %s %s → %s", r.Strategy, r.Login, r.NewLogin)
	}
	if want := []string{"api@2", "worker@2"}; !slices.Equal(w.h.Deploys, want) {
		t.Fatalf("deploys %v, want %v (the database itself is not restarted: %v)", w.h.Deploys, want, r.Skipped)
	}
	user, pw := w.h.Creds("env_1", 2)
	if user != "app_kild" || pw == "old-pass" || len(pw) != 32 {
		t.Fatalf("switched to %s / %d chars", user, len(pw))
	}
	if _, ok := env.DB.Accepts("app", "old-pass"); ok {
		t.Fatal("the old login still works after finish")
	}
	if who, ok := env.DB.Accepts("app_kild", pw); !ok || who != "app" {
		t.Fatalf("new login acts as %q (ok %v); objects must stay owned by app", who, ok)
	}
	rot := head(w, "env_1").Document.Resources["db"].Variables["POSTGRES_PASSWORD"].Rotation
	if rot == nil || rot.RotatedAt == nil || rot.BaseLogin != "app" || rot.Clone != "app_kild" || rot.Rotator != domain.RotatorDatabase {
		t.Fatalf("metadata %+v", rot)
	}
	if !slices.Contains(w.h.Audits, "secret.rotation.succeeded") || !slices.Contains(w.h.Notices, rotation.EventRotated+"|") {
		t.Fatalf("audits %v notices %v", w.h.Audits, w.h.Notices)
	}

	// The next rotation alternates back to app, which was retired: no new login.
	id2 := w.start(t, "env_1", "db", "POSTGRES_PASSWORD")
	r2 := w.drive(t, id2, w.working(t, "env_1"))
	if r2.State != rotation.StateSucceeded || r2.NewLogin != "app" {
		t.Fatalf("second: %s → %s (%s)", r2.State, r2.NewLogin, r2.Error)
	}
	if len(env.DB.Logins) != 3 {
		t.Fatalf("logins %v: alternation must reuse its two logins", env.DB.Logins)
	}
}

// Edge case 1: a crash at any save, set included (between set and switch),
// resumes; set runs again harmlessly and every running service can log in
// at every point.
func TestResumeAfterSet(t *testing.T) {
	for crash := 1; crash <= 40; crash++ {
		w := newWorld()
		env := w.h.PostgresTemplate("env_1", "prj_1")
		w.h.CrashAt = crash
		r, err := w.e.Start(w.ctx, rotation.StartRequest{EnvironmentID: "env_1", Owner: "db", Name: "POSTGRES_PASSWORD", Trigger: rotation.TriggerManual})
		if errors.Is(err, rotationtest.ErrCrash) {
			continue // crashed before the run existed: nothing to resume
		}
		if err != nil {
			t.Fatal(err)
		}
		got := w.drive(t, r.ID, w.working(t, "env_1"))
		if got.State != rotation.StateSucceeded {
			t.Fatalf("crash at save %d: %s (%s)", crash, got.State, got.Error)
		}
		if env.DB.Sets > 2 {
			t.Fatalf("crash at save %d: set ran %d times", crash, env.DB.Sets)
		}
	}
	// The crash right after the database took the password: set runs twice, same result.
	w := newWorld()
	env := w.h.PostgresTemplate("env_1", "prj_1")
	env.DB.OnSet = func() {
		if env.DB.Sets == 1 {
			w.h.CrashAt = w.h.Saves + 1
		}
	}
	id := w.start(t, "env_1", "db", "POSTGRES_PASSWORD")
	if r := w.drive(t, id, w.working(t, "env_1")); r.State != rotation.StateSucceeded || env.DB.Sets != 2 {
		t.Fatalf("%s after %d sets: %s", r.State, env.DB.Sets, r.Error)
	}
}

// Edge case 2: the database is unreachable at create, or the new password
// does not log in: the run fails and nothing changed.
func TestFailBeforeSwitch(t *testing.T) {
	t.Run("unreachable", func(t *testing.T) {
		w := newWorld()
		env := w.h.PostgresTemplate("env_1", "prj_1")
		env.DB.Down = true
		r := w.drive(t, w.start(t, "env_1", "db", "POSTGRES_PASSWORD"), nil)
		if r.State != rotation.StateFailed || !strings.Contains(r.Error, "nothing was changed") {
			t.Fatalf("%s: %s", r.State, r.Error)
		}
		if len(env.Revs) != 1 || env.DB.Sets != 0 || len(w.h.Deploys) != 0 {
			t.Fatalf("changed something: %d revisions, %d sets, deploys %v", len(env.Revs), env.DB.Sets, w.h.Deploys)
		}
	})
	t.Run("login refused", func(t *testing.T) {
		w := newWorld()
		env := w.h.PostgresTemplate("env_1", "prj_1")
		env.DB.RefuseLogins = true
		r := w.drive(t, w.start(t, "env_1", "db", "POSTGRES_PASSWORD"), nil)
		if r.State != rotation.StateFailed || len(env.Revs) != 1 {
			t.Fatalf("%s with %d revisions: %s", r.State, len(env.Revs), r.Error)
		}
		if env.DB.Logins["app_kild"].Password != "" {
			t.Fatal("the clone keeps the never-used password after the undo")
		}
		env.DB.RefuseLogins = false
		if err := w.h.Working("env_1", "api", "worker"); err != nil {
			t.Fatal(err)
		}
	})
}

// Edge case 3 and the second exit check: a dependent is unhealthy after the
// switch, so the old value returns and every dependent redeploys with it.
func TestRollbackOnUnhealthy(t *testing.T) {
	w := newWorld()
	env := w.h.PostgresTemplate("env_1", "prj_1")
	w.h.Unhealthy["worker"] = true
	r := w.drive(t, w.start(t, "env_1", "db", "POSTGRES_PASSWORD"), w.working(t, "env_1"))
	if r.State != rotation.StateRolledBack || !strings.Contains(r.Error, "Worker did not run healthy") {
		t.Fatalf("%s: %s", r.State, r.Error)
	}
	if want := []string{"api@2", "worker@2", "api@3", "worker@3"}; !slices.Equal(w.h.Deploys, want) {
		t.Fatalf("deploys %v, want %v", w.h.Deploys, want)
	}
	if u, p := w.h.Creds("env_1", 3); u != "app" || p != "old-pass" {
		t.Fatalf("revision 3 has %s / %s, want the old login back", u, p)
	}
	if _, ok := env.DB.Accepts("app", "old-pass"); !ok {
		t.Fatal("the old login no longer works")
	}
	if rot := head(w, "env_1").Document.Resources["db"].Variables["POSTGRES_PASSWORD"].Rotation; rot.RotatedAt != nil {
		t.Fatalf("a rolled back rotation still counts as one: %v", rot.RotatedAt)
	}
	if !slices.Contains(w.h.Notices, rotation.EventFailed+"|") {
		t.Fatalf("notices %v", w.h.Notices)
	}
}

// Edge case 4: after the grace period a paused service still runs the old
// value: finish waits (the old login keeps working), warns once at the
// maximum, and retires it when the service is redeployed.
func TestFinishWaitsForOldUsers(t *testing.T) {
	w := newWorld()
	env := w.h.PostgresTemplate("env_1", "prj_1")
	env.Paused["worker"] = true
	id := w.start(t, "env_1", "db", "POSTGRES_PASSWORD")
	r := w.until(t, id, func(r *rotation.Run) bool { return r.Step == rotation.StepFinish && len(r.OldUsers) > 0 })
	if !slices.Equal(r.OldUsers, []string{"Worker"}) || r.State != rotation.StateWaiting {
		t.Fatalf("old users %v, state %s", r.OldUsers, r.State)
	}
	if _, ok := env.DB.Accepts("app", "old-pass"); !ok {
		t.Fatal("retired while a paused service uses it")
	}
	w.h.Now = r.GraceUntil.Add(8 * 24 * time.Hour) // past rotation.grace.max_wait (7 days)
	_ = w.e.Advance(w.ctx, id)
	_ = w.e.Advance(w.ctx, id)
	n := 0
	for _, s := range w.h.Notices {
		if strings.HasPrefix(s, rotation.EventWaiting+"|") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("warned %d times: %v", n, w.h.Notices)
	}
	env.Paused["worker"] = false
	env.Running["worker"] = env.Head().Number // resumed and redeployed by hand
	if r := w.drive(t, id, nil); r.State != rotation.StateSucceeded {
		t.Fatalf("%s: %s", r.State, r.Error)
	}
	if _, ok := env.DB.Accepts("app", "old-pass"); ok {
		t.Fatal("not retired after the last user moved on")
	}
}

// The old value is in use again before it was retired: somebody took the revision
// back, or the environment went back in time (D379). Retiring it now would lock every
// service out.
func TestOldValueInUseAgain(t *testing.T) {
	w := newWorld()
	env := w.h.PostgresTemplate("env_1", "prj_1")
	before := head(w, "env_1").Document
	id := w.start(t, "env_1", "db", "POSTGRES_PASSWORD")
	grace := w.until(t, id, func(r *rotation.Run) bool { return r.Step == rotation.StepFinish }).GraceUntil
	busy := "env_1 is travelling in time."
	w.h.BusyFn = func(_ string, ids []string) string {
		if len(ids) > 0 {
			t.Errorf("asked for %v", ids)
		}
		return busy
	}
	w.h.Now = grace
	_ = w.e.Advance(w.ctx, id)
	if r := w.h.Run(id); r.State != rotation.StateWaiting || !strings.Contains(r.Waiting, "travelling") {
		t.Fatalf("%s %q", r.State, r.Waiting)
	}
	busy = ""
	n := w.h.Commit("env_1", func(doc *domain.Document) { *doc = *before }).Number
	for _, s := range []string{"api", "worker"} {
		env.Running[s] = n
	}
	r := w.drive(t, id, w.working(t, "env_1"))
	if r.State != rotation.StateSucceeded || len(r.Warnings) == 0 || !strings.Contains(r.Warnings[len(r.Warnings)-1], "not retired") {
		t.Fatalf("%s %q", r.State, r.Warnings)
	}
	if _, ok := env.DB.Accepts("app", "old-pass"); !ok {
		t.Fatal("the value in use was retired")
	}
}

// Edge case 5: two rotations on one database run one after the other.
func TestOnePerDatabase(t *testing.T) {
	w := newWorld()
	env := w.h.PostgresTemplate("env_1", "prj_1")
	api := env.Revs[0].Document.Resources["api"]
	api.Variables["REPORT_USER"] = domain.Variable{Value: "report"}
	api.Variables["REPORT_PASSWORD"] = domain.Variable{Value: rotationtest.Seal("env_1", "api", "REPORT_PASSWORD", "r-old"), Sealed: true,
		Rotation: &domain.VariableRotation{Rotator: domain.RotatorDatabase, Database: "db"}}
	env.DB.Logins["report"] = &rotationtest.Login{Password: "r-old"}
	first := w.start(t, "env_1", "db", "POSTGRES_PASSWORD")
	second := w.start(t, "env_1", "api", "REPORT_PASSWORD")
	_ = w.step(second)
	if r := w.h.Run(second); r.State != rotation.StateWaiting || !strings.Contains(r.Waiting, "one rotation per database") {
		t.Fatalf("second: %s %q", r.State, r.Waiting)
	}
	if r := w.drive(t, first, nil); r.State != rotation.StateSucceeded {
		t.Fatalf("first: %s %s", r.State, r.Error)
	}
	if r := w.drive(t, second, nil); r.State != rotation.StateSucceeded || r.NewLogin != "report_kild" {
		t.Fatalf("second: %s %s %s", r.State, r.NewLogin, r.Error)
	}
	if _, err := w.e.Start(w.ctx, rotation.StartRequest{EnvironmentID: "env_1", Owner: "db", Name: "POSTGRES_PASSWORD"}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.e.Start(w.ctx, rotation.StartRequest{EnvironmentID: "env_1", Owner: "db", Name: "POSTGRES_PASSWORD"}); !errors.Is(err, rotation.ErrBusy) {
		t.Fatalf("a second run of one variable: %v", err)
	}
}

// Edge case 6: a deploy or a canary in progress holds the rotation, at
// create and at switch; it goes on once that is done.
func TestWaitsForDeploy(t *testing.T) {
	w := newWorld()
	env := w.h.PostgresTemplate("env_1", "prj_1")
	busy := "API is deploying now (building)."
	w.h.BusyFn = func(string, []string) string { return busy }
	id := w.start(t, "env_1", "db", "POSTGRES_PASSWORD")
	_ = w.step(id)
	if r := w.h.Run(id); r.Step != rotation.StepCreate || !strings.Contains(r.Waiting, "deploying") {
		t.Fatalf("%s %q", r.Step, r.Waiting)
	}
	busy = ""
	w.until(t, id, func(r *rotation.Run) bool { return r.Step == rotation.StepSwitch })
	busy = "A canary release of API is running."
	_ = w.step(id)
	if r := w.h.Run(id); r.Step != rotation.StepSwitch || !strings.Contains(r.Waiting, "canary") || len(env.Revs) != 1 {
		t.Fatalf("%s %q, %d revisions", r.Step, r.Waiting, len(env.Revs))
	}
	busy = ""
	if r := w.drive(t, id, w.working(t, "env_1")); r.State != rotation.StateSucceeded {
		t.Fatalf("%s %s", r.State, r.Error)
	}
}

// Edge case 7: an edit by hand during the run wins: the run stops with a
// conflict, its pending value is dropped and the clone's password ends.
func TestManualEditConflict(t *testing.T) {
	w := newWorld()
	env := w.h.PostgresTemplate("env_1", "prj_1")
	w.h.BeforeSwitch = func(*rotation.Run) {
		w.h.BeforeSwitch = nil
		w.h.Commit("env_1", func(doc *domain.Document) {
			doc.Resources["db"].Variables["POSTGRES_PASSWORD"] = domain.Variable{Value: rotationtest.Seal("env_1", "db", "POSTGRES_PASSWORD", "by-hand"), Sealed: true}
		})
	}
	r := w.drive(t, w.start(t, "env_1", "db", "POSTGRES_PASSWORD"), nil)
	if r.State != rotation.StateFailed || !strings.Contains(r.Error, "changed by hand") {
		t.Fatalf("%s: %s", r.State, r.Error)
	}
	if got := w.h.Value("env_1", env.Head(), "db", "POSTGRES_PASSWORD"); got != "by-hand" || len(env.Revs) != 2 {
		t.Fatalf("head %q after %d revisions", got, len(env.Revs))
	}
	if r.Pending != "" || env.DB.Logins["app_kild"].Password != "" {
		t.Fatal("the pending value outlived the conflict")
	}
}

// Edge case 8: every resource that references the secret, directly, by a
// chain or through a shared variable, is a dependent; others are not.
func TestDependentsFromReferences(t *testing.T) {
	doc := domain.NewDocument()
	doc.Resources["db"] = &domain.Resource{Kind: domain.KindDatabase, Name: "Postgres", Variables: map[string]domain.Variable{
		"POSTGRES_PASSWORD": {Value: "x", Sealed: true}, "POSTGRES_USER": {Value: "app"}}}
	doc.Resources["api"] = &domain.Resource{Kind: domain.KindService, Name: "API", Variables: map[string]domain.Variable{
		"URL": {Value: "postgres://${{ Postgres.POSTGRES_USER }}:${{ Postgres.POSTGRES_PASSWORD }}@h/db"}}}
	doc.Resources["worker"] = &domain.Resource{Kind: domain.KindService, Name: "Worker", Variables: map[string]domain.Variable{"DB": {Value: "${{ API.URL }}"}}}
	doc.Resources["cron"] = &domain.Resource{Kind: domain.KindCron, Name: "Nightly", SharedVariables: []string{"REPORT_DB"}}
	doc.Resources["web"] = &domain.Resource{Kind: domain.KindService, Name: "Web", Variables: map[string]domain.Variable{"API": {Value: "${{ API.KILD_PRIVATE_DOMAIN }}"}}}
	doc.SharedVariables = map[string]domain.Variable{"REPORT_DB": {Value: "${{ Postgres.POSTGRES_PASSWORD }}"}}
	got := rotation.Dependents(doc, "db", "POSTGRES_PASSWORD")
	if want := []string{"api", "cron", "db", "worker"}; !slices.Equal(got, want) {
		t.Fatalf("dependents %v, want %v", got, want)
	}
	waves := rotation.Waves(doc, []string{"api", "cron", "worker"})
	pos := map[string]int{}
	for i, w := range waves {
		for _, id := range w {
			pos[id] = i
		}
	}
	if len(pos) != 3 || pos["api"] >= pos["worker"] {
		t.Fatalf("waves %v: api must come before worker", waves)
	}
	if got := rotation.Dependents(doc, "api", "URL"); !slices.Equal(got, []string{"api", "worker"}) {
		t.Fatalf("api's own variable: %v", got)
	}
}

// hookWorld is a world whose API_TOKEN is made by a hook at url.
func hookWorld(t *testing.T, url string) (*world, string) {
	w := newWorld()
	doc := domain.NewDocument()
	secret := outbound.NewSecret()
	doc.Resources["api"] = &domain.Resource{Kind: domain.KindService, Name: "API", Variables: map[string]domain.Variable{
		"API_TOKEN": {Value: rotationtest.Seal("env_1", "api", "API_TOKEN", "tok-old"), Sealed: true, Rotation: &domain.VariableRotation{
			Rotator: domain.RotatorHook, Hook: url, HookSecret: rotationtest.Seal("env_1", rotation.HookSecretOwner("api"), "API_TOKEN", secret)}}}}
	w.h.AddEnv("env_1", "prj_1", doc, nil)
	return w, secret
}

type hookServer struct {
	mu     sync.Mutex
	calls  []http.Header
	steps  []string
	answer func(n int, step string) (int, string)
}

func (s *hookServer) ServeHTTP(rw http.ResponseWriter, req *http.Request) {
	var b rotation.HookBody
	raw, _ := io.ReadAll(req.Body)
	_ = json.Unmarshal(raw, &b)
	s.mu.Lock()
	s.calls = append(s.calls, req.Header.Clone())
	s.steps = append(s.steps, b.Step)
	n := len(s.calls)
	s.mu.Unlock()
	code, body := s.answer(n, b.Step)
	rw.WriteHeader(code)
	_, _ = io.WriteString(rw, body)
}

// Edge case 9: a hook that answers 500, times out or returns no value is
// retried with the same idempotency key, then the run ends before switch.
func TestHookFailures(t *testing.T) {
	t.Run("500 then ok", func(t *testing.T) {
		hs := &hookServer{answer: func(n int, step string) (int, string) {
			if n <= 2 {
				return 500, "oops"
			}
			return 200, `{"value":"tok-new"}`
		}}
		srv := httptest.NewServer(hs)
		defer srv.Close()
		w, _ := hookWorld(t, srv.URL)
		w.e.HTTP = srv.Client()
		id := w.start(t, "env_1", "api", "API_TOKEN")
		r := w.drive(t, id, nil)
		if r.State != rotation.StateSucceeded {
			t.Fatalf("%s: %s", r.State, r.Error)
		}
		if want := []string{"create", "create", "create", "set", "test", "finish"}; !slices.Equal(hs.steps, want) {
			t.Fatalf("steps %v", hs.steps)
		}
		for i := range 3 {
			if h := hs.calls[i]; h.Get("Webhook-Id") != id+".create" || h.Get("Idempotency-Key") != id+".create" || h.Get("Webhook-Signature") == "" {
				t.Fatalf("call %d headers %v", i, h)
			}
		}
		if got := w.h.Value("env_1", head(w, "env_1"), "api", "API_TOKEN"); got != "tok-new" {
			t.Fatalf("value %q", got)
		}
	})
	for name, ans := range map[string]func(int, string) (int, string){
		"always 500": func(int, string) (int, string) { return 500, "" },
		"no value":   func(int, string) (int, string) { return 200, `{"value":"  "}` },
	} {
		t.Run(name, func(t *testing.T) {
			hs := &hookServer{answer: ans}
			srv := httptest.NewServer(hs)
			defer srv.Close()
			w, _ := hookWorld(t, srv.URL)
			w.e.HTTP = srv.Client()
			r := w.drive(t, w.start(t, "env_1", "api", "API_TOKEN"), nil)
			if r.State != rotation.StateFailed || len(hs.calls) != 3 || len(w.h.Envs["env_1"].Revs) != 1 {
				t.Fatalf("%s after %d calls, %d revisions: %s", r.State, len(hs.calls), len(w.h.Envs["env_1"].Revs), r.Error)
			}
		})
	}
	t.Run("timeout", func(t *testing.T) {
		release := make(chan struct{})
		hs := &hookServer{answer: func(int, string) (int, string) { <-release; return 200, `{"value":"late"}` }}
		srv := httptest.NewServer(hs)
		defer srv.Close()
		defer close(release)
		w, _ := hookWorld(t, srv.URL)
		w.e.HTTP = srv.Client()
		w.set(t, "rotation.hook.timeout", 1000)
		w.set(t, "rotation.hook.attempts", 1)
		r := w.drive(t, w.start(t, "env_1", "api", "API_TOKEN"), nil)
		if r.State != rotation.StateFailed || !strings.Contains(r.Error, "rotation.hook.timeout") {
			t.Fatalf("%s: %s", r.State, r.Error)
		}
	})
}

// Edge case 10: a hook URL on a local address is refused at connect time
// (the outbound guard), so nothing reaches it; saving one asks for https.
func TestHookSSRF(t *testing.T) {
	hs := &hookServer{answer: func(int, string) (int, string) { return 200, `{"value":"x"}` }}
	srv := httptest.NewServer(hs)
	defer srv.Close()
	w, _ := hookWorld(t, srv.URL)
	w.e.HTTP = outbound.Client(w.cfg)
	r := w.drive(t, w.start(t, "env_1", "api", "API_TOKEN"), nil)
	if r.State != rotation.StateFailed || len(hs.calls) != 0 {
		t.Fatalf("%s after %d calls: %s", r.State, len(hs.calls), r.Error)
	}
	if _, err := outbound.CheckURL(srv.URL, false); err == nil {
		t.Fatal("a plain http hook URL was accepted")
	}
	u, _ := url.Parse(srv.URL)
	if _, err := outbound.CheckURL("https://user:pw@"+u.Host, false); err == nil {
		t.Fatal("credentials in the hook URL were accepted")
	}
}

// Edge case 11: a clone login that exists and is not Kild's is a clear
// conflict (nothing touched); one Kild made before is reused.
func TestRoleCollision(t *testing.T) {
	w := newWorld()
	env := w.h.PostgresTemplate("env_1", "prj_1")
	env.DB.Logins["app_kild"] = &rotationtest.Login{Password: "someone-elses"}
	r := w.drive(t, w.start(t, "env_1", "db", "POSTGRES_PASSWORD"), nil)
	if r.State != rotation.StateFailed || !strings.Contains(r.Error, "Kild did not make it") {
		t.Fatalf("%s: %s", r.State, r.Error)
	}
	if env.DB.Logins["app_kild"].Password != "someone-elses" || env.DB.Sets != 0 {
		t.Fatal("touched a login Kild did not make")
	}

	w = newWorld()
	env = w.h.PostgresTemplate("env_1", "prj_1")
	pw := env.Revs[0].Document.Resources["db"].Variables["POSTGRES_PASSWORD"]
	pw.Rotation.BaseLogin, pw.Rotation.Clone = "app", "app_kild" // Kild made it in an earlier rotation
	env.Revs[0].Document.Resources["db"].Variables["POSTGRES_PASSWORD"] = pw
	env.DB.Logins["app_kild"] = &rotationtest.Login{ActsAs: "app"}
	if r := w.drive(t, w.start(t, "env_1", "db", "POSTGRES_PASSWORD"), w.working(t, "env_1")); r.State != rotation.StateSucceeded || r.NewLogin != "app_kild" {
		t.Fatalf("%s → %s: %s", r.State, r.NewLogin, r.Error)
	}
}

// Edge case 12: a PgBouncer pooler takes the credentials from the database's
// unpooled URL: it is redeployed with the new ones, before the services
// that connect through it.
func TestPoolerReload(t *testing.T) {
	w := newWorld()
	env := w.h.PostgresTemplate("env_1", "prj_1")
	doc := env.Revs[0].Document
	doc.Resources["db"].Variables["DATABASE_UNPOOLED_URL"] = domain.Variable{Value: "postgresql://${{ POSTGRES_USER }}:${{ POSTGRES_PASSWORD }}@postgres.internal:5432/app"}
	doc.Resources["pool"] = &domain.Resource{Kind: domain.KindService, Name: "Postgres-pooler", Variables: map[string]domain.Variable{
		"DATABASE_URL": {Value: "${{ Postgres.DATABASE_UNPOOLED_URL }}"}}}
	api := doc.Resources["api"]
	api.Variables["DATABASE_URL"] = domain.Variable{Value: "postgresql://${{ Postgres.POSTGRES_USER }}:${{ Postgres.POSTGRES_PASSWORD }}@postgres-pooler.internal:6432/app"}
	api.DependsOn = []domain.Dependency{{Service: "pool"}}
	env.Running["pool"] = 1
	r := w.drive(t, w.start(t, "env_1", "db", "POSTGRES_PASSWORD"), w.working(t, "env_1"))
	if r.State != rotation.StateSucceeded {
		t.Fatalf("%s: %s", r.State, r.Error)
	}
	if i, j := slices.Index(w.h.Deploys, "pool@2"), slices.Index(w.h.Deploys, "api@2"); i < 0 || j < i {
		t.Fatalf("deploys %v: the pooler reloads first", w.h.Deploys)
	}
	if env.Running["pool"] != 2 {
		t.Fatal("the pooler still runs the old credentials")
	}
}

// Edge case 13 (engine level): MySQL from 8.0.14 keeps both passwords;
// older MySQL and MariaDB copy the grants to a second login.
func TestEngineStrategy(t *testing.T) {
	for _, c := range []struct{ version, want, newLogin string }{
		{"8.0.36", dbx.StrategyDual, "app"},
		{"5.7.44-log", dbx.StrategyCopy, "app_kild"},
		{"10.11.6-MariaDB-1:10.11.6+maria~ubu2204", dbx.StrategyCopy, "app_kild"},
	} {
		t.Run(c.version, func(t *testing.T) {
			w := newWorld()
			env := w.h.PostgresTemplate("env_1", "prj_1")
			env.DB.Kind, env.DB.Ver, env.DB.AdminLogin = string(dbx.MySQL), c.version, "root"
			pw := env.Revs[0].Document.Resources["db"].Variables["POSTGRES_PASSWORD"]
			pw.Rotation.UserVar = "POSTGRES_USER"
			env.Revs[0].Document.Resources["db"].Variables["POSTGRES_PASSWORD"] = pw
			r := w.drive(t, w.start(t, "env_1", "db", "POSTGRES_PASSWORD"), w.working(t, "env_1"))
			if r.State != rotation.StateSucceeded || r.Strategy != c.want || r.NewLogin != c.newLogin {
				t.Fatalf("%s %s → %s: %s", r.State, r.Strategy, r.NewLogin, r.Error)
			}
			if _, ok := env.DB.Accepts("app", "old-pass"); ok {
				t.Fatal("the old password still works")
			}
			dual := r.Strategy == dbx.StrategyDual
			if slices.Contains(r.Skipped, "db") == dual {
				t.Fatalf("skipped %v", r.Skipped)
			}
		})
	}
}

// Edge case 14: a schedule due in a freeze window is deferred and
// announced once a day; it starts when the window ends.
func TestScheduleInFreeze(t *testing.T) {
	w := newWorld()
	doc := domain.NewDocument()
	doc.Resources["api"] = &domain.Resource{Kind: domain.KindService, Name: "API", Variables: map[string]domain.Variable{
		"API_KEY": {Value: rotationtest.Seal("env_1", "api", "API_KEY", "k"), Sealed: true, Rotation: &domain.VariableRotation{Rotator: domain.RotatorRandom, EveryDays: 30}}}}
	w.h.AddEnv("env_1", "prj_1", doc, nil)
	w.h.Now = t0.Add(31 * 24 * time.Hour)
	frozen := errors.New("the window holidays holds deploys until Jan 2")
	w.h.GateFn = func(string) error { return frozen }
	w.e.Tick(w.ctx)
	w.h.Now = w.h.Now.Add(time.Hour)
	w.e.Tick(w.ctx)
	if runs, _ := w.h.Runs(w.ctx, "", false); len(runs) != 0 {
		t.Fatalf("started in a freeze: %v", runs)
	}
	n := 0
	for _, s := range w.h.Notices {
		if strings.HasPrefix(s, rotation.EventDeferred+"|") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("announced %d times: %v", n, w.h.Notices)
	}
	list, err := w.e.Secrets(w.ctx, "env_1")
	if err != nil || len(list) != 1 || !strings.Contains(list[0].Deferred, "holidays") || list[0].NextDue == nil {
		t.Fatalf("secrets %+v %v", list, err)
	}
	w.h.GateFn = nil
	w.e.Tick(w.ctx)
	runs, _ := w.h.Runs(w.ctx, "", false)
	if len(runs) != 1 || runs[0].Trigger != rotation.TriggerSchedule {
		t.Fatalf("runs %v", runs)
	}
	w.e.Tick(w.ctx) // running: not started twice
	if runs, _ := w.h.Runs(w.ctx, "", false); len(runs) != 1 {
		t.Fatalf("started twice: %d", len(runs))
	}
}

// Edge case 15: a PR environment's copy of the database rotates on its own;
// the base environment and its database are untouched.
func TestPerEnvironment(t *testing.T) {
	w := newWorld()
	base := w.h.PostgresTemplate("env_main", "prj_1")
	pr := w.h.PostgresTemplate("env_pr", "prj_1")
	if r := w.drive(t, w.start(t, "env_pr", "db", "POSTGRES_PASSWORD"), w.working(t, "env_pr")); r.State != rotation.StateSucceeded {
		t.Fatalf("%s: %s", r.State, r.Error)
	}
	if len(base.Revs) != 1 || base.DB.Sets != 0 || len(base.DB.Logins) != 2 {
		t.Fatalf("base changed: %d revisions, %d sets", len(base.Revs), base.DB.Sets)
	}
	if len(pr.Revs) != 2 {
		t.Fatalf("pr: %d revisions", len(pr.Revs))
	}
	for _, d := range w.h.Deploys {
		if strings.HasPrefix(d, "web") {
			t.Fatalf("deploys %v", w.h.Deploys)
		}
	}
}

// Edge case 16: a sealed value with no rotation metadata is aged from the
// last revision that changed it; a history cut short says "at least".
func TestAgeFromRevisions(t *testing.T) {
	w := newWorld()
	doc := domain.NewDocument()
	doc.Resources["api"] = &domain.Resource{Kind: domain.KindService, Name: "API", Variables: map[string]domain.Variable{
		"OLD":  {Value: rotationtest.Seal("env_1", "api", "OLD", "a"), Sealed: true},
		"NEW":  {Value: rotationtest.Seal("env_1", "api", "NEW", "b"), Sealed: true},
		"PORT": {Value: "1"}}}
	w.h.AddEnv("env_1", "prj_1", doc, nil)
	for i := 1; i <= 5; i++ { // unrelated edits
		w.h.Now = t0.Add(time.Duration(i) * 24 * time.Hour)
		w.h.Commit("env_1", func(d *domain.Document) {
			d.Resources["api"].Variables["PORT"] = domain.Variable{Value: strings.Repeat("1", i+1)}
		})
	}
	changed := t0.Add(6 * 24 * time.Hour)
	w.h.Now = changed
	w.h.Commit("env_1", func(d *domain.Document) {
		d.Resources["api"].Variables["NEW"] = domain.Variable{Value: rotationtest.Seal("env_1", "api", "NEW", "c"), Sealed: true}
	})
	w.h.Now = t0.Add(185 * 24 * time.Hour) // secrets.age.warn is 180 days
	list, err := w.e.Secrets(w.ctx, "env_1")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]rotation.SecretView{}
	for _, s := range list {
		got[s.Name] = s
	}
	if !got["OLD"].Since.Equal(t0) || got["OLD"].AgeDays != 185 || !got["OLD"].Warn || got["OLD"].AtLeast {
		t.Fatalf("OLD %+v", got["OLD"])
	}
	if !got["NEW"].Since.Equal(changed) || got["NEW"].Warn {
		t.Fatalf("NEW %+v", got["NEW"])
	}

	// A history longer than rotation.age.revision_scan: at least this old.
	w = newWorld()
	w.h.AddEnv("env_1", "prj_1", doc, nil)
	for i := 1; i <= 12; i++ {
		w.h.Now = t0.Add(time.Duration(i) * time.Hour)
		w.h.Commit("env_1", func(d *domain.Document) {
			d.Resources["api"].Variables["PORT"] = domain.Variable{Value: strings.Repeat("2", i)}
		})
	}
	w.set(t, "rotation.age.revision_scan", 10)
	list, _ = w.e.Secrets(w.ctx, "env_1")
	if len(list) != 2 || !list[0].AtLeast {
		t.Fatalf("%+v", list)
	}
}

// Edge case 17: the pending and previous values leave the record when a
// run ends: succeeded, cancelled or failed.
func TestPendingWiped(t *testing.T) {
	check := func(t *testing.T, w *world, id, state string) {
		t.Helper()
		r := w.h.Run(id)
		raw := w.h.Raw(id)
		if r.State != state || strings.Contains(raw, `"pending"`) || strings.Contains(raw, `"previous"`) || strings.Contains(raw, "old-pass") {
			t.Fatalf("%s: %s", r.State, raw)
		}
	}
	w := newWorld()
	w.h.PostgresTemplate("env_1", "prj_1")
	id := w.start(t, "env_1", "db", "POSTGRES_PASSWORD")
	w.drive(t, id, nil)
	check(t, w, id, rotation.StateSucceeded)

	w = newWorld()
	w.h.PostgresTemplate("env_1", "prj_1")
	id = w.start(t, "env_1", "db", "POSTGRES_PASSWORD")
	w.until(t, id, func(r *rotation.Run) bool { return r.Step == rotation.StepTest })
	if _, err := w.e.Cancel(w.ctx, id); err != nil {
		t.Fatal(err)
	}
	w.drive(t, id, nil)
	check(t, w, id, rotation.StateCancelled)
	if len(w.h.Envs["env_1"].Revs) != 1 {
		t.Fatal("a run cancelled before switch changed the environment")
	}

	w = newWorld()
	w.h.PostgresTemplate("env_1", "prj_1").DB.RefuseLogins = true
	id = w.start(t, "env_1", "db", "POSTGRES_PASSWORD")
	w.drive(t, id, nil)
	check(t, w, id, rotation.StateFailed)
}

// Edge case 18: a generated password sits in DATABASE_URL as is.
func TestPasswordURLSafe(t *testing.T) {
	alpha := rotation.SetAlphabet.Get(config.NewResolver(config.NewMemStore(), nil), config.Instance)
	if err := rotation.CheckAlphabet(alpha); err != nil {
		t.Fatal(err)
	}
	for range 200 {
		pw, err := rotation.Password(32, alpha)
		if err != nil || len(pw) != 32 {
			t.Fatalf("%q %v", pw, err)
		}
		if url.QueryEscape(pw) != pw || url.PathEscape(pw) != pw || url.UserPassword("u", pw).String() != "u:"+pw {
			t.Fatalf("%q needs escaping", pw)
		}
	}
	for _, bad := range []string{"abc", "ABCDEFGHIJKLMNOPQRSTUVWXYZ@:/", "abcdefghijklmnop+"} {
		if rotation.CheckAlphabet(bad) == nil {
			t.Fatalf("alphabet %q accepted", bad)
		}
	}
}
