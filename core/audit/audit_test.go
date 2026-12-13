package audit_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

func open(t *testing.T) (*sqlite.Store, *config.Resolver, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kild.db")
	cfg := config.NewResolver(config.NewMemStore(), nil)
	st, err := sqlite.Open(context.Background(), sqlite.Options{Path: path, Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, cfg, path
}

func TestRecordListAndFilters(t *testing.T) {
	st, cfg, _ := open(t)
	ctx := audit.WithClient(store.WithActor(context.Background(), "usr_a"), "203.0.113.9", "curl/8", "a@example.com", "")
	for _, e := range []audit.Entry{
		{Action: "member.removed", TargetKind: "user", TargetID: "usr_b", TargetName: "b@example.com", WorkspaceID: "ws_1", Before: map[string]any{"role": "admin"}},
		{Action: "member.added", TargetKind: "user", TargetID: "usr_c", WorkspaceID: "ws_2"},
		{Action: "sso.only_enabled", TargetKind: "instance"},
	} {
		if err := audit.RecordWith(ctx, cfg, st, e); err != nil {
			t.Fatal(err)
		}
	}
	all, err := st.ListAudit(ctx, audit.Filter{}, store.Page{})
	if err != nil || len(all.Items) != 3 {
		t.Fatalf("list: %v %d", err, len(all.Items))
	}
	first := all.Items[2]
	if first.ActorID != "usr_a" || first.ActorKind != "user" || first.IP != "203.0.113.9" || first.ActorName != "a@example.com" || all.Items[0].Action != "sso.only_enabled" {
		t.Fatalf("entry: %+v", first)
	}
	for _, c := range []struct {
		f    audit.Filter
		want int
	}{
		{audit.Filter{Action: "member.*"}, 2},
		{audit.Filter{Action: "member."}, 2},
		{audit.Filter{Action: "member.added"}, 1},
		{audit.Filter{WorkspaceID: "ws_1"}, 1},
		{audit.Filter{TargetID: "usr_c"}, 1},
		{audit.Filter{Query: "b@EXAMPLE"}, 1},
		{audit.Filter{Query: "100%"}, 0}, // LIKE wildcards are escaped
		{audit.Filter{Since: time.Now().Add(time.Hour)}, 0},
	} {
		got, err := st.ListAudit(ctx, c.f, store.Page{})
		if err != nil || len(got.Items) != c.want {
			t.Errorf("%+v: %v got %d want %d", c.f, err, len(got.Items), c.want)
		}
	}
	page, _ := st.ListAudit(ctx, audit.Filter{}, store.Page{Limit: 2})
	rest, _ := st.ListAudit(ctx, audit.Filter{}, store.Page{After: page.Next, Limit: 2})
	if len(page.Items) != 2 || page.Next == "" || len(rest.Items) != 1 || rest.Next != "" {
		t.Fatalf("paging: %d %q %d", len(page.Items), page.Next, len(rest.Items))
	}
}

func TestRecordInsideTxRollsBackWithTheChange(t *testing.T) {
	st, cfg, _ := open(t)
	ctx := context.Background()
	boom := errors.New("boom")
	err := st.Tx(ctx, func(tx store.Tx) error {
		if err := audit.RecordWith(ctx, cfg, tx, audit.Entry{Action: "volume.deleted"}); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	list, _ := st.ListAudit(ctx, audit.Filter{}, store.Page{})
	if len(list.Items) != 0 {
		t.Fatal("an entry survived a rolled-back transaction")
	}
	if err := audit.Record(ctx, st, audit.Entry{Action: "has space"}); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("bad action accepted: %v", err)
	}
}

func TestSecretsAreRedactedAndLargeValuesSummarised(t *testing.T) {
	st, cfg, _ := open(t)
	ctx := context.Background()
	err := audit.RecordWith(ctx, cfg, st, audit.Entry{Action: "sso.provider_updated",
		Before: map[string]any{"clientSecret": "s3cr3t", "nested": map[string]any{"api_key": "k", "name": "ok"}, "list": []any{map[string]any{"password": "p"}}},
		After:  map[string]any{"big": strings.Repeat("x", 20<<10)}})
	if err != nil {
		t.Fatal(err)
	}
	list, _ := st.ListAudit(ctx, audit.Filter{}, store.Page{})
	b := string(list.Items[0].Before)
	if strings.Contains(b, "s3cr3t") || strings.Contains(b, `"k"`) || strings.Contains(b, `"p"`) || !strings.Contains(b, `"name":"ok"`) {
		t.Fatalf("not redacted: %s", b)
	}
	var after map[string]any
	_ = json.Unmarshal(list.Items[0].After, &after)
	if after["truncated"] != true {
		t.Fatalf("large value kept: %d bytes", len(list.Items[0].After))
	}
}

func TestHashChainDetectsTampering(t *testing.T) {
	st, cfg, path := open(t)
	ctx := context.Background()
	for i := range 5 {
		if err := audit.RecordWith(ctx, cfg, st, audit.Entry{Action: "member.added", TargetID: string(rune('a' + i))}); err != nil {
			t.Fatal(err)
		}
	}
	res, err := audit.Verify(ctx, st, 2) // small batches cross page boundaries
	if err != nil || !res.OK || res.Checked != 5 {
		t.Fatalf("clean chain: %+v %v", res, err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`UPDATE audit_log SET target_id = 'evil' WHERE seq = 3`); err == nil {
		t.Fatal("an UPDATE of the audit log was allowed")
	}
	if _, err := db.Exec(`DELETE FROM audit_log WHERE seq = 3`); err != nil {
		t.Fatal(err)
	}
	res, _ = audit.Verify(ctx, st, 100)
	if res.OK || res.BrokenAt != 4 {
		t.Fatalf("deletion not detected: %+v", res)
	}
	// A rewritten row (trigger dropped by someone with file access) breaks its own hash.
	_, _ = db.Exec(`DROP TRIGGER audit_log_no_update`)
	_, _ = db.Exec(`INSERT INTO audit_log SELECT 3, 'aud_fake', time, actor_id, actor_kind, actor_name, token_id, ip, user_agent, action, target_kind, 'x', target_name, workspace_id, project_id, before_value, after_value, meta, prev_hash, hash FROM audit_log WHERE seq = 2`)
	_, _ = db.Exec(`UPDATE audit_log SET prev_hash = (SELECT hash FROM audit_log WHERE seq = 3) WHERE seq = 4`)
	res, _ = audit.Verify(ctx, st, 100)
	if res.OK || res.BrokenAt != 3 {
		t.Fatalf("forged row not detected: %+v", res)
	}
}

func TestPruneKeepsChainVerifiable(t *testing.T) {
	st, cfg, _ := open(t)
	ctx := context.Background()
	for range 3 {
		if err := audit.RecordWith(ctx, cfg, st, audit.Entry{Action: "x.y"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Set(config.Instance[0], "audit.retention.age", 1000, ""); err != nil {
		t.Fatal(err)
	}
	n, err := audit.Prune(ctx, st, cfg, time.Now().Add(time.Hour))
	if err != nil || n != 3 {
		t.Fatalf("prune: %d %v", n, err)
	}
	if err := audit.RecordWith(ctx, cfg, st, audit.Entry{Action: "x.z"}); err != nil {
		t.Fatal(err)
	}
	res, _ := audit.Verify(ctx, st, 100)
	list, _ := st.ListAudit(ctx, audit.Filter{}, store.Page{})
	if !res.OK || list.Items[0].Seq != 4 {
		t.Fatalf("after prune: %+v seq %d", res, list.Items[0].Seq)
	}
	if err := cfg.Set(config.Instance[0], "audit.retention.age", 0, ""); err != nil {
		t.Fatal(err)
	}
	if n, _ := audit.Prune(ctx, st, cfg, time.Now().Add(1000*time.Hour)); n != 0 {
		t.Fatal("retention 0 must keep everything")
	}
}
