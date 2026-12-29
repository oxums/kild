package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/dataapi"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	"github.com/lu2000luk/kild/core/timetravel"
	"github.com/lu2000luk/kild/core/vars"
)

func TestTravelDays(t *testing.T) {
	for d, want := range map[time.Duration]string{7 * 24 * time.Hour: "7 days", 24 * time.Hour: "24h", 36 * time.Hour: "36h", 90 * time.Minute: "1h30m", 30 * time.Minute: "30m", 10 * time.Minute: "10m",
		time.Minute: "1m", 90 * time.Second: "1m30s", time.Hour + 5*time.Second: "1h0m5s"} {
		if got := travelDays(d); got != want {
			t.Errorf("%v: %q, want %q", d, got, want)
		}
	}
}

type lockedStore struct{ store.Store }

func (lockedStore) ListRecords(context.Context, store.RecordFilter, store.Page) (store.List[*store.Record], error) {
	return store.List[*store.Record]{}, errors.New("the database is locked")
}

// TestUnknownStays: while nobody can say whether an undo brings a service back,
// what it left behind stays, and no workflow is dropped.
func TestUnknownStays(t *testing.T) {
	s := &Server{log: slog.New(slog.DiscardHandler)}
	if s.mayReturn(context.Background(), "env_1", "res_1") {
		t.Error("something comes back although nothing goes back in time")
	}
	s.timetravel = timetravel.New(timetravel.Options{Store: lockedStore{}, Logger: s.log})
	if !s.mayReturn(context.Background(), "env_1", "res_1") {
		t.Error("it would be deleted")
	}
	if err := s.workflowsGone(context.Background(), "prj_1", "env_1", "res_1"); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Errorf("its runs: %v", err)
	}
	if _, err := s.travelNeeds(context.Background()); err == nil {
		t.Error("nothing is needed")
	}
}

// TestTravelRenewsTokens: what an undo starts again gets the tokens its stores
// and queues have now, wherever it had one of them. All else is as it was.
func TestTravelRenewsTokens(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	master, _, _, err := secrets.LoadMasterKey(dir, func(string) string { return "" })
	must(err)
	keys, err := secrets.New(master)
	must(err)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "k.db"), Secrets: keys})
	must(err)
	t.Cleanup(func() { _ = st.Close() })
	ws := &domain.Workspace{Name: "Team"}
	must(st.CreateWorkspace(ctx, ws, ""))
	icon := domain.Icon{Kind: domain.IconLucide, Value: "box"}
	proj := &domain.Project{WorkspaceID: ws.ID, Name: "shop", Icon: icon}
	must(st.CreateProject(ctx, proj))
	doc := domain.NewDocument()
	doc.Resources["res_web"] = &domain.Resource{Kind: domain.KindService, Name: "web", Icon: icon}
	doc.Resources["res_cache"] = &domain.Resource{Kind: domain.KindKV, Name: "cache", Icon: icon, Spec: json.RawMessage(`{"config":{"tokenGeneration":2}}`)}
	doc.Resources["res_jobs"] = &domain.Resource{Kind: domain.KindQueue, Name: "jobs", Icon: icon}
	env := &domain.Environment{ProjectID: proj.ID, Name: "production"}
	must(st.CreateEnvironment(ctx, env, doc))

	root := dataapi.Key{ID: "one", Secret: []byte("the root key")}
	key, verbs := dataapi.EnvKey(root, env.ID), []string{"read", "write"}
	old, now := dataapi.Mint(key, "res_cache", 1, verbs), dataapi.Mint(key, "res_cache", 2, verbs)
	others := strings.Join([]string{now,
		dataapi.Mint(key, "res_jobs", 0, verbs), // nobody revoked it
		dataapi.Mint(key, "res_gone", 0, verbs),
		dataapi.Mint(dataapi.EnvKey(root, "env_other"), "res_cache", 1, verbs), // from somewhere else
		strings.Replace(old, ".", "A.", 1),                                     // not a token
		dataapi.MintFunction(key, "res_cache", time.Now().Add(time.Hour)),
	}, " ")
	text := func(token string) string { return "redis://:" + token + "@kv:6379 " + others + " " + token + "/0-9_a" }

	open := vars.NewOpener(st.Sealer(), st, env.ID)
	seal := func(name, text string) string {
		s, err := vars.Seal(ctx, st.Sealer(), st, proj.ID, env.ID, "deploy.res_web", name, text)
		must(err)
		return s
	}
	made := func(s deploy.Snapshot) *domain.Deployment {
		s.ProjectID = proj.ID
		return &domain.Deployment{ID: "dep_1", EnvironmentID: env.ID, ResourceID: "res_web", Snapshot: mustJSON(s)}
	}
	renewed := func(d *domain.Deployment) *domain.Deployment {
		t.Helper()
		var out *domain.Deployment
		must(st.Tx(ctx, func(tx store.Tx) (err error) {
			out, err = travelHost{&Server{st: st, qr: &queuesState{root: root}}}.renewed(ctx, tx, d)
			return err
		}))
		return out
	}

	d := made(deploy.Snapshot{Image: "web:1", Env: map[string]string{"URL": text(old), "PORT": "80"}, SecretEnv: map[string]string{"TOKEN": seal("TOKEN", text(old)), "KEY": seal("KEY", "k"), "FOREIGN": seal("another name", text(old))},
		Files: []deploy.SnapFile{{Path: "/plain", Content: []byte(text(old))}, {Path: "/secret", Mode: 0o600, Sealed: seal("file:/secret", text(old))}, {Path: "/bytes", Content: []byte{0xff, 0, 0xfe}, Size: 3}}})
	before := string(d.Snapshot)
	got := renewed(d)
	if string(d.Snapshot) != before || got.ID != d.ID || got.ResourceID != d.ResourceID {
		t.Fatal("the deployment itself was changed")
	}
	is, was := deploy.ReadSnapshot(got), deploy.ReadSnapshot(d)
	for what, s := range map[string][2]string{"TOKEN": {"TOKEN", is.SecretEnv["TOKEN"]}, "a secret file": {"file:/secret", is.Files[1].Sealed}} {
		if v, err := open(ctx, "deploy.res_web", s[0], s[1]); err != nil || v != text(now) || !secrets.IsSealed(s[1]) {
			t.Errorf("%s: %q, %v", what, v, err)
		}
	}
	if is.Env["URL"] != text(now) || string(is.Files[0].Content) != text(now) {
		t.Errorf("%q and %q", is.Env["URL"], is.Files[0].Content)
	}
	is.Env["URL"], is.SecretEnv["TOKEN"], is.Files[0], is.Files[1].Sealed = was.Env["URL"], was.SecretEnv["TOKEN"], was.Files[0], was.Files[1].Sealed
	if string(mustJSON(is)) != string(mustJSON(was)) {
		t.Errorf("more was changed: %s", mustJSON(is))
	}
	if d := made(deploy.Snapshot{Env: map[string]string{"URL": text(now)}, SecretEnv: map[string]string{"KEY": seal("KEY", others)}}); renewed(d) != d {
		t.Error("a deployment without a revoked token was changed")
	}
}

// TestTravelAsRan: what takes effect at once is as of the moment, and what needs
// a deployment or a restart (D74) is as what ran then had it.
func TestTravelAsRan(t *testing.T) {
	const id = "res_web"
	type edit func(r *domain.Resource, spec map[string]any)
	all := func(list ...edit) edit {
		return func(r *domain.Resource, spec map[string]any) {
			for _, f := range list {
				f(r, spec)
			}
		}
	}
	on := func(f func(r *domain.Resource)) edit { return func(r *domain.Resource, _ map[string]any) { f(r) } }
	image := func(v string) edit {
		return func(_ *domain.Resource, spec map[string]any) { spec["source"] = map[string]any{"image": v} }
	}
	config := func(k string, v any) edit {
		return func(_ *domain.Resource, spec map[string]any) { spec["config"].(map[string]any)[k] = v }
	}
	vars := func(kv ...string) edit {
		return on(func(r *domain.Resource) {
			r.Variables = map[string]domain.Variable{}
			for i := 0; i < len(kv); i += 2 {
				r.Variables[kv[i]] = domain.Variable{Value: kv[i+1]}
			}
		})
	}
	name := func(v string) edit { return on(func(r *domain.Resource) { r.Name = v }) }
	disk := func(v string) edit { return on(func(r *domain.Resource) { r.Volumes[0].Volume = v }) }
	live := func(v string) edit { return on(func(r *domain.Resource) { r.Files[0].Content = v }) }
	fixed := func(v string) edit { return on(func(r *domain.Resource) { r.Files[1].Content = v }) }
	icon := on(func(r *domain.Resource) { r.Icon.Value = "rocket" })
	doc := func(f edit) *domain.Document {
		r := &domain.Resource{Kind: domain.KindService, Name: "web", Icon: domain.Icon{Kind: domain.IconLucide, Value: "box"}, Volumes: []domain.VolumeAttachment{{Volume: "res_disk", MountPath: "/data"}},
			Files: []domain.FileMount{{ID: "file_1", Path: "/etc/live.conf", Content: "one", OnChange: "signal"}, {ID: "file_2", Path: "/etc/fixed.conf", Content: "one"}}}
		spec := map[string]any{"config": map[string]any{}}
		all(image("web:1"), vars("A", "one"), f)(r, spec)
		r.Spec = mustJSON(spec)
		return &domain.Document{Resources: map[string]*domain.Resource{id: r, "res_api": {Kind: domain.KindService, Name: "api"}}}
	}
	for what, c := range map[string]struct {
		ran, now, want edit // want nil: the settings of the moment are those that ran
		behind         bool // the settings were ahead of what ran
	}{
		"the same":                     {all(), all(), nil, true},
		"what takes effect at once":    {all(), all(icon, config("routerRules", []any{"x"}), config("autoDeploy", false)), nil, true},
		"the version, not the icon":    {image("web:0"), icon, all(image("web:0"), icon), true},
		"a limit, not the rules":       {config("cpuLimit", 1), all(config("cpuLimit", 2), config("routerRules", []any{"x"})), all(config("cpuLimit", 1), config("routerRules", []any{"x"})), true},
		"a limit that is new":          {func(_ *domain.Resource, spec map[string]any) { delete(spec, "config") }, all(config("cpuLimit", 2), config("routerRules", []any{"x"})), config("routerRules", []any{"x"}), true},
		"variables":                    {vars("A", "one", "OLD", "1"), vars("A", "two", "NEW", "1"), vars("A", "one", "OLD", "1"), true},
		"the first variables":          {vars(), vars("A", "two"), vars(), true},
		"a volume":                     {disk("res_old"), all(icon), all(disk("res_old"), icon), true},
		"a name":                       {name("shop"), all(), name("shop"), true},
		"a name that is taken":         {name("api"), all(), nil, true},
		"only its spelling":            {name("WEB"), all(), nil, true},
		"a file it reloaded":           {live("one"), live("two"), nil, false},
		"a file it never got":          {live("one"), live("two"), live("one"), true},
		"a file that needs a restart":  {fixed("one"), fixed("two"), fixed("one"), false},
		"a part of a group":            {image("web:0"), on(func(r *domain.Resource) { r.HA = &domain.HAPart{Of: "res_db"} }), nil, true},
		"it was a part of a group":     {all(image("web:0"), on(func(r *domain.Resource) { r.HA = &domain.HAPart{Of: "res_db"} })), all(), nil, true},
		"it was not in those settings": {nil, icon, nil, true},
	} {
		t.Run(what, func(t *testing.T) {
			ran := &domain.Document{Resources: map[string]*domain.Resource{}}
			if c.ran != nil {
				ran = doc(c.ran)
			}
			now := doc(c.now)
			before := string(mustJSON(now))
			got, want := travelHost{}.AsRan(now, ran, id, c.behind), "null"
			if c.want != nil {
				want = string(mustJSON(doc(c.want).Resources[id]))
			}
			if s := string(mustJSON(got)); s != want {
				t.Errorf("\n%s, want\n%s", s, want)
			}
			if string(mustJSON(now)) != before {
				t.Error("the settings themselves were changed")
			}
		})
	}
}
