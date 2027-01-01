package chatops

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/envs"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/plugins/chat/fake"
)

// Commands with fields and their suggestions (D398).

func (w *world) ask(typ, id, chatUser, verb, focus string, fields map[string]string) Answer {
	return w.signed(fake.Request{Type: typ, ID: id, User: who(chatUser), Channel: fake.Who{ID: "ops", Name: "ops"}, Text: verb, Fields: fields, Focus: focus}, w.now())
}

// suggested are the names and values offered for a field.
func (w *world) suggested(chatUser, verb, focus string, fields map[string]string) (names, values []string) {
	w.t.Helper()
	a := w.ask("suggest", "s", chatUser, verb, focus, fields)
	var out struct {
		Choices []struct{ Name, Value string }
	}
	if err := json.Unmarshal(a.Body, &out); err != nil || a.Status != 200 {
		w.t.Fatalf("suggestions: %d %s", a.Status, a.Body)
	}
	for _, c := range out.Choices {
		names, values = append(names, c.Name), append(values, c.Value)
	}
	return names, values
}

// env adds an environment with resources by name.
func (w *world) env(p *domain.Project, name string, resources map[string]domain.ResourceKind) (*domain.Environment, map[string]string) {
	w.t.Helper()
	doc, ids := domain.NewDocument(), map[string]string{}
	for n, k := range resources {
		ids[n] = domain.NewID("res")
		doc.Resources[ids[n]] = &domain.Resource{Kind: k, Name: n, Hostname: strings.ToLower(strings.ReplaceAll(n, " ", "-"))}
	}
	e := &domain.Environment{ProjectID: p.ID, Name: name}
	must(w.t, w.st.CreateEnvironment(w.ctx, e, doc))
	return e, ids
}

// project adds a project in a workspace of its own that only owner sees.
func (w *world) project(owner *domain.User, name string) *domain.Project {
	w.t.Helper()
	ws := &domain.Workspace{Name: owner.Name + name, Slug: owner.Name + "-" + name}
	must(w.t, w.st.CreateWorkspace(w.ctx, ws, owner.ID))
	p := &domain.Project{WorkspaceID: ws.ID, Name: name}
	must(w.t, w.st.CreateProject(w.ctx, p))
	return p
}

func eq(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s: got %q, want %q", what, got, want)
	}
}

// A service and an environment that disagree do nothing, as fields and as text.
func TestFieldsDisagree(t *testing.T) {
	w := newWorld(t, map[string]any{"chat.production.confirm": false})
	w.link("ada", w.ada)
	w.api.h = func(*domain.User, string, string, any) (int, any) { return 200, map[string]string{"id": "dep_1"} }
	staging, ids := w.env(w.proj, "staging", map[string]domain.ResourceKind{"api": domain.KindService})
	blog := w.project(w.ada, "blog")
	other, _ := w.env(blog, "production", map[string]domain.ResourceKind{"web": domain.KindService})
	api := w.proj.ID + "/" + staging.ID + "/" + ids["api"]
	for i, f := range []map[string]string{
		{"service": api, "environment": "production"},
		{"service": "staging/api", "environment": w.proj.ID + "/" + w.prod.ID},
		{"service": api, "environment": blog.ID + "/" + other.ID},
		{"service": "api", "environment": "shop/production"},
	} {
		id := "f" + string(rune('0'+i))
		w.ask("command", id, "ada", "deploy", "", f)
		has(t, "disagree", text(w.reply(id).Message), "api is in shop/staging, not in ", "/production", "nothing was done")
	}
	w.cmd("t1", "ada", "deploy staging/api production")
	has(t, "as text", text(w.reply("t1").Message), "api is in shop/staging, not in ")
	w.cmd("t2", "ada", "deploy web nowhere")
	has(t, "unknown environment", text(w.reply("t2").Message), "No such environment", "nowhere")
	w.cmd("t3", "ada", "status web")
	has(t, "two of them", text(w.reply("t3").Message), "Which one?", "shop/production/web", "blog/production/web", "/status ")
	if got := w.api.seen(""); len(got) != 0 {
		t.Fatalf("something ran: %q", got)
	}
}

// A confirmation asked before the update holds names, a new one ids; both run.
func TestConfirmRecords(t *testing.T) {
	w := newWorld(t, nil)
	w.link("ada", w.ada)
	w.api.h = func(*domain.User, string, string, any) (int, any) { return 202, map[string]string{"id": "dep_1"} }
	old := confirmRec{Instance: inst, ChatUser: "u-ada", Verb: "deploy", Args: "web production", ExpiresAt: w.now().Add(time.Minute)}
	must(t, w.st.PutRecord(w.ctx, &store.Record{Kind: KindConfirm, ID: "cfm_old", Data: jsonRaw(old)}))
	w.press("p1", "ada", "confirm:cfm_old")
	has(t, "old record", text(w.reply("p1").Message), "Deploying web", "dep_1")

	w.cmd("i1", "ada", "sleep production")
	yes := w.reply("i1").Message.Buttons[0].ActionId
	r, err := w.st.GetRecord(w.ctx, KindConfirm, strings.TrimPrefix(yes, "confirm:"))
	must(t, err)
	has(t, "new record", string(r.Data), `"args":"`+w.proj.ID+"/"+w.prod.ID+`"`)
	w.prod.Name = "live" // renamed while the button waits
	must(t, w.st.UpdateEnvironment(w.ctx, w.prod))
	w.press("p2", "ada", yes)
	has(t, "confirmed", text(w.reply("p2").Message), "shop › live is going to sleep")
	w.cmd("i2", "ada", "deploy web")
	yes = w.reply("i2").Message.Buttons[0].ActionId
	w.advance(6 * time.Minute)
	w.press("p3", "ada", yes)
	has(t, "expired", text(w.reply("p3").Message), "Run /deploy again")
	if n := len(w.api.seen("ada POST")); n != 2 {
		t.Fatalf("%d calls, want the deploy and the sleep", n)
	}
}

// Two projects may have the same name: the answer gives ids that work.
func TestSameNames(t *testing.T) {
	w := newWorld(t, nil)
	w.link("ada", w.ada)
	w.api.h = func(*domain.User, string, string, any) (int, any) { return 200, map[string]string{} }
	twin := w.project(w.ada, "shop")
	e, ids := w.env(twin, "production", map[string]domain.ResourceKind{"web": domain.KindService, "Web app": domain.KindService})
	w.cmd("i1", "ada", "wake shop/production")
	has(t, "environment", text(w.reply("i1").Message), "Which one?", twin.ID+"/"+e.ID, "e.g. /wake prj_")
	w.cmd("i2", "ada", "wake "+twin.ID+"/"+e.ID)
	has(t, "by its ids", text(w.reply("i2").Message), "is waking up")
	w.cmd("i3", "ada", "deploy web")
	has(t, "service", text(w.reply("i3").Message), "Which one?", twin.ID+"/"+e.ID+"/"+ids["web"])

	names, _ := w.suggested("ada", "deploy", "service", map[string]string{"service": "web"})
	if len(names) != 3 || names[0] == names[1] || names[1] == names[2] || names[0] == names[2] {
		t.Fatalf("suggestions called the same must be told apart: %q", names)
	}
}

type channels []*notify.NotificationChannel

func (c channels) ChatChannels(context.Context) ([]*notify.NotificationChannel, error) { return c, nil }

func TestSuggest(t *testing.T) {
	w := newWorld(t, nil)
	if names, _ := w.suggested("eve", "deploy", "service", nil); len(names) != 1 || !strings.Contains(names[0], "Link your Kild account first: run /link") {
		t.Fatalf("unlinked: %q", names)
	}
	w.link("ada", w.ada)
	w.link("bob", w.bob)
	w.link("off", w.off)
	if names, _ := w.suggested("off", "deploy", "service", nil); len(names) != 1 || !strings.Contains(names[0], "disabled") {
		t.Fatalf("disabled: %q", names)
	}
	staging, ids := w.env(w.proj, "staging", map[string]domain.ResourceKind{"api": domain.KindService, "db": domain.KindDatabase, "files": domain.KindBucket})
	blog := w.project(w.ada, "blog")
	_, _ = w.env(blog, "production", map[string]domain.ResourceKind{"api": domain.KindService})
	secret := w.project(w.admin, "secret")
	hidden, _ := w.env(secret, "production", map[string]domain.ResourceKind{"api": domain.KindService})

	// Only what the user sees; bob is not in blog, nobody but root in secret.
	names, values := w.suggested("bob", "deploy", "service", nil)
	eq(t, "bob", names, "web · shop / production", "api · shop / staging", "db · shop / staging")
	if values[1] != w.proj.ID+"/"+staging.ID+"/"+ids["api"] || len(values[1]) > 100 {
		t.Fatalf("value %q: want the ids, in Discord's 100 characters", values[1])
	}
	names, _ = w.suggested("bob", "status", "service", map[string]string{"service": "FILES"})
	eq(t, "status shows buckets too", names, "files · shop / staging")

	// Every word counts, the other field narrows, and the channel's project comes first.
	names, _ = w.suggested("ada", "deploy", "service", map[string]string{"service": "api sho"})
	eq(t, "words", names, "api · shop / staging")
	names, _ = w.suggested("ada", "deploy", "service", map[string]string{"service": "a", "environment": "production"})
	eq(t, "narrowed by name", names, "api · blog / production") // web has no a
	names, _ = w.suggested("ada", "deploy", "service", map[string]string{"service": "", "environment": w.proj.ID + "/" + w.prod.ID})
	eq(t, "narrowed by a picked environment", names, "web · shop / production")
	names, _ = w.suggested("ada", "deploy", "environment", map[string]string{"service": "api"})
	eq(t, "environments with the service", names, "staging · shop", "production · blog")
	names, values = w.suggested("ada", "sleep", "environment", map[string]string{"environment": "stag"})
	eq(t, "environments", names, "staging · shop")
	eq(t, "environment values", values, w.proj.ID+"/"+staging.ID)
	w.svc.Subs = channels{{Scope: "project", ScopeID: blog.ID, ChatInstance: inst, ChatChannel: "ops"}}
	names, _ = w.suggested("ada", "deploy", "environment", map[string]string{"service": "api"})
	eq(t, "the channel's project first", names, "production · blog", "staging · shop")

	// Open requests of what the user sees.
	past := w.now().Add(-time.Minute)
	for _, r := range []*envs.ChangeRequest{
		{ID: "crq_1", EnvironmentID: staging.ID, State: envs.RequestOpen, Kind: envs.KindDeploy, ResourceIDs: []string{ids["api"]}, Message: "Fix\nthe cart"},
		{ID: "crq_2", EnvironmentID: w.prod.ID, State: envs.RequestOpen, Changes: 3},
		{ID: "crq_3", EnvironmentID: w.prod.ID, State: envs.RequestApproved, Changes: 1},
		{ID: "crq_4", EnvironmentID: w.prod.ID, State: envs.RequestOpen, Changes: 1, ExpiresAt: &past},
		{ID: "crq_5", EnvironmentID: hidden.ID, State: envs.RequestOpen, Changes: 1},
	} {
		must(t, w.st.Tx(w.ctx, func(tx store.Tx) error { return envs.SaveRequest(w.ctx, tx, r) }))
	}
	names, values = w.suggested("bob", "approve", "request", nil)
	eq(t, "requests", names, "3 changes · shop / production", "Deploy api · shop / staging · Fix the cart")
	eq(t, "request values", values, "crq_2", "crq_1")

	// Nothing about a suggestion is remembered or answered later.
	w.svc.Wait()
	l, err := w.st.ListRecords(w.ctx, store.RecordFilter{Kind: KindPending}, store.Page{Limit: 10})
	must(t, err)
	if len(l.Items) != 0 || len(w.mem.Replies()) != 0 || len(w.api.seen("")) != 0 {
		t.Fatal("a suggestion was remembered, answered twice or ran something")
	}
}
