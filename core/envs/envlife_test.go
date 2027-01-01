package envs

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/domain"
)

func TestLifetime(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	exp := now.Add(48 * time.Hour)
	l := &Lifetime{Mode: LifetimeFixed, Days: 2, Action: ExpireSleep, ExpiresAt: &exp}
	warn := 24 * time.Hour
	if got := l.Due(l.Deadline(now), now, warn); got != StepNone {
		t.Fatalf("two days out: %v", got)
	}
	if got := l.Due(l.Deadline(now), now.Add(25*time.Hour), warn); got != StepWarn {
		t.Fatalf("within the warning: %v", got)
	}
	w := now.Add(25 * time.Hour)
	l.WarnedAt = &w
	if got := l.Due(l.Deadline(now), now.Add(26*time.Hour), warn); got != StepNone {
		t.Fatalf("warned once already: %v", got)
	}
	if got := l.Due(l.Deadline(now), exp, warn); got != StepExpire {
		t.Fatalf("at the deadline: %v", got)
	}
	l.Extend(3, exp, exp)
	if !l.ExpiresAt.Equal(exp.Add(72*time.Hour)) || l.WarnedAt != nil {
		t.Fatalf("extend: %v %v", l.ExpiresAt, l.WarnedAt)
	}

	idle := &Lifetime{Mode: LifetimeIdle, Days: 5, Action: ExpireDelete}
	last := now.Add(-4 * 24 * time.Hour)
	if d := idle.Deadline(last); !d.Equal(last.Add(5 * 24 * time.Hour)) {
		t.Fatalf("idle deadline %v", d)
	}
	idle.Extend(7, now, idle.Deadline(last))
	if d := idle.Deadline(last); !d.Equal(last.Add(5 * 24 * time.Hour).Add(7 * 24 * time.Hour)) {
		t.Fatalf("idle deadline after extend %v", d)
	}
	off := &Lifetime{Off: true}
	if off.Validate() != nil || off.Due(now, now, warn) != StepNone {
		t.Fatal("an off lifetime never expires")
	}
}

func doc(res map[string]*domain.Resource) *domain.Document {
	d := domain.NewDocument()
	d.Resources = res
	return d
}

func TestRedact(t *testing.T) {
	old := doc(map[string]*domain.Resource{"res_a": {Kind: domain.KindService, Name: "web", Variables: map[string]domain.Variable{
		"KEPT": {Value: "x"}, "CHANGED": {Value: "secret1"}, "GONE": {Value: "y"}}}})
	head := doc(map[string]*domain.Resource{"res_a": {Kind: domain.KindService, Name: "web", Variables: map[string]domain.Variable{
		"KEPT": {Value: "x"}, "CHANGED": {Value: "secret2"}}}})
	r := Redact(old, head)
	m := r.Marks["res_a"]
	if m["KEPT"] != VarSame || m["CHANGED"] != VarChanged || m["GONE"] != VarGone {
		t.Fatalf("marks %v", m)
	}
	raw, _ := json.Marshal(r)
	for _, v := range []string{"secret1", `"x"`, `"y"`} {
		if json.Valid(raw) && contains(string(raw), v) {
			t.Fatalf("value %s leaked: %s", v, raw)
		}
	}
	if old.Resources["res_a"].Variables["CHANGED"].Value != "secret1" {
		t.Fatal("Redact changed its input")
	}
	diff := RedactDiff(domain.Diff(old, head))
	raw, _ = json.Marshal(diff)
	if contains(string(raw), "secret1") || contains(string(raw), "secret2") {
		t.Fatalf("diff leaked a value: %s", raw)
	}
}

func contains(s, sub string) bool { return len(sub) > 0 && len(s) >= len(sub) && indexOf(s, sub) >= 0 }

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestStartOrder(t *testing.T) {
	d := doc(map[string]*domain.Resource{
		"res_web":    {Kind: domain.KindService, Name: "web", DependsOn: []domain.Dependency{{Service: "res_api"}}},
		"res_api":    {Kind: domain.KindService, Name: "api", DependsOn: []domain.Dependency{{Service: "res_db"}}},
		"res_db":     {Kind: domain.KindDatabase, Name: "db"},
		"res_cache":  {Kind: domain.KindDatabase, Name: "cache"},
		"res_vol":    {Kind: domain.KindVolume, Name: "data"},
		"res_worker": {Kind: domain.KindService, Name: "worker"},
		"res_box":    {Kind: domain.KindVM, Name: "box"}, // only a person stops a machine
	})
	got := StartOrder(d)
	want := []string{"res_cache", "res_db", "res_api", "res_worker", "res_web"} // databases first, then by dependency depth, then name
	if !slices.Equal(got, want) {
		t.Fatalf("order %v, want %v", got, want)
	}
}

func TestDatabasesPairing(t *testing.T) {
	src := doc(map[string]*domain.Resource{
		"res_pg":  {Kind: domain.KindDatabase, Name: "Postgres", Volumes: []domain.VolumeAttachment{{Volume: "res_v1", MountPath: "/var/lib/postgresql/data"}}},
		"res_v1":  {Kind: domain.KindVolume, Name: "pg data"},
		"res_rd":  {Kind: domain.KindDatabase, Name: "Redis"}, // no volume: nothing to copy
		"res_web": {Kind: domain.KindService, Name: "web"},
	})
	dst := doc(map[string]*domain.Resource{
		"res_pg2": {Kind: domain.KindDatabase, Name: "postgres", Volumes: []domain.VolumeAttachment{{Volume: "res_v2", MountPath: "/var/lib/postgresql/data"}},
			Variables: map[string]domain.Variable{"POSTGRES_PASSWORD": {Value: "p"}, "SEALED_PASSWORD": {Value: "c", Sealed: true}}},
		"res_v2": {Kind: domain.KindVolume, Name: "pg data"},
	})
	pairs := Databases(src, dst)
	if len(pairs) != 1 || pairs[0].TargetID != "res_pg2" || pairs[0].Volumes["res_v1"] != "res_v2" {
		t.Fatalf("pairs %+v", pairs)
	}
	if got := RotatedVariables(dst.Resources["res_pg2"], []string{"POSTGRES_PASSWORD", "SEALED_PASSWORD", "MYSQL_ROOT_PASSWORD"}); !slices.Equal(got, []string{"POSTGRES_PASSWORD"}) {
		t.Fatalf("rotated %v", got)
	}
	now := time.Now()
	if id := SnapshotPick([]string{"old", "young"}, []int64{now.Add(-3 * time.Hour).UnixMilli(), now.Add(-10 * time.Minute).UnixMilli()}, now, time.Hour); id != "young" {
		t.Fatalf("picked %q", id)
	}
	if id := SnapshotPick([]string{"young"}, []int64{now.UnixMilli()}, now, 0); id != "" {
		t.Fatal("max age 0 must always take a fresh snapshot")
	}
}
