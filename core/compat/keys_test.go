package compat_test

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/compat"
	"github.com/lu2000luk/kild/core/compat/internal/compattest"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

const (
	kv    = domain.KindKV
	queue = domain.KindQueue
)

// loaded is a rig with a store and a queue whose keys are read, without Run.
func loaded(t *testing.T) (r *compattest.Rig, env string) {
	t.Helper()
	r = compattest.New(t)
	if err := r.Compat.Load(r.Ctx); err != nil {
		t.Fatal(err)
	}
	env = r.Env("production", map[string]*domain.Resource{
		"res_kv": compattest.Res(kv, "cache", compattest.On(nil)), "res_q": compattest.Res(queue, "jobs", compattest.On(nil)),
	})
	return r, env
}

// primaries fails unless exactly one of a resource's keys is primary, and returns the keys.
func primaries(t *testing.T, r *compattest.Rig, id string) []*compat.Key {
	t.Helper()
	keys, n := r.Compat.Keys(id), 0
	for _, k := range keys {
		if k.Primary {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%s has %d primary keys of %d, want exactly 1", id, n, len(keys))
	}
	return keys
}

// TestFirstKeyIsStable: a deployment may use the first key before it was
// stored, so storing it, and a restart, must not change it.
func TestFirstKeyIsStable(t *testing.T) {
	r, env := loaded(t)
	before := map[string]*compat.Key{"res_kv": r.Key("res_kv"), "res_q": r.Key("res_q")}
	if len(r.Compat.Keys("res_kv")) != 0 {
		t.Fatal("the first key should not be stored before the reconcile")
	}
	if k := before["res_q"]; !strings.HasPrefix(k.ID, "KILD") || len(k.ID) != 20 || len(k.Plain()) != 40 {
		t.Errorf("an AWS access key pair is 20 and 40 characters, got %q and %d", k.ID, len(k.Plain()))
	}
	if err := r.Compat.Reconcile(r.Ctx, env); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		for id, want := range before {
			if got := r.Key(id); got.ID != want.ID || got.Plain() != want.Plain() {
				t.Errorf("%s: the first key changed", id)
			}
			primaries(t, r, id)
		}
		r.Reopen()
		if r.Compat.Primary(kv, r.Project, env, "res_kv") != nil {
			t.Error("before Load the key is not known: another one may be primary")
		}
		if err := r.Compat.Load(r.Ctx); err != nil {
			t.Fatal(err)
		}
	}
	other := r.Env("preview", map[string]*domain.Resource{"res_kv2": compattest.Res(kv, "cache", compattest.On(nil))})
	if a, b := r.Key("res_kv2"), before["res_kv"]; a.ID == b.ID || a.Plain() == b.Plain() || a.EnvironmentID != other {
		t.Error("another environment's first key must be its own")
	}
}

// TestSecretsAreSealed: the stored record holds no readable secret.
func TestSecretsAreSealed(t *testing.T) {
	r, env := loaded(t)
	if err := r.Compat.Reconcile(r.Ctx, env); err != nil {
		t.Fatal(err)
	}
	l, err := r.Store.ListRecords(r.Ctx, store.RecordFilter{Kind: compat.KindKey}, store.Page{Limit: 10})
	if err != nil || len(l.Items) != 2 {
		t.Fatalf("records: %v %v", l, err)
	}
	for _, rec := range l.Items {
		for _, id := range []string{"res_kv", "res_q"} {
			if strings.Contains(string(rec.Data), r.Key(id).Plain()) {
				t.Errorf("record %s holds the secret of %s in the clear", rec.ID, id)
			}
		}
	}
}

// TestRotateAndRevoke: rotate keeps the old key working, revoke ends one, and
// a revoked first key does not come back after a restart.
func TestRotateAndRevoke(t *testing.T) {
	r, env := loaded(t)
	res, first := r.Resource("res_kv"), r.Key("res_kv")
	fresh, old, err := r.Compat.Rotate(r.Ctx, res, "usr_t")
	if err != nil || old != first.ID || !fresh.Primary {
		t.Fatalf("rotate: %+v old %s, %v", fresh, old, err)
	}
	if n := len(primaries(t, r, "res_kv")); n != 2 {
		t.Fatalf("%d keys after rotate, want 2", n)
	}
	for _, k := range []*compat.Key{first, fresh} {
		if r.Compat.ByPassword(k.Plain()) != k.ID {
			t.Errorf("%s should still sign in", k.Name)
		}
	}
	if r.Key("res_kv").ID != fresh.ID {
		t.Error("the variables should carry the new key")
	}

	// Revoking the first (derived) key, then a restart: it stays revoked.
	revoked, primary, err := r.Compat.Revoke(r.Ctx, res, first.ID, "usr_t")
	if err != nil || revoked.ID != first.ID || primary != nil {
		t.Fatalf("revoke of a key that is not primary: %+v %+v %v", revoked, primary, err)
	}
	r.Reopen()
	if err := r.Compat.Load(r.Ctx); err != nil {
		t.Fatal(err)
	}
	if err := r.Compat.Reconcile(r.Ctx, env); err != nil {
		t.Fatal(err)
	}
	if r.Compat.ByPassword(first.Plain()) != "" || r.Key("res_kv").ID != fresh.ID {
		t.Error("the revoked first key came back after a restart")
	}
	if _, _, no := r.Compat.Check(r.Ctx, first.ID, kv, compat.Via{Env: env}); no == nil || no.Code != "key" {
		t.Errorf("a revoked key: %+v", no)
	}

	// Revoking the primary with no other key makes a new one.
	_, primary, err = r.Compat.Revoke(r.Ctx, res, fresh.ID, "usr_t")
	if err != nil || primary == nil || primary.ID == first.ID || primary.ID == fresh.ID {
		t.Fatalf("revoke of the last key: %+v %v", primary, err)
	}
	if keys := primaries(t, r, "res_kv"); len(keys) != 1 || r.Compat.ByPassword(primary.Plain()) != primary.ID {
		t.Errorf("after revoking the last key: %d keys", len(keys))
	}
	if _, _, err := r.Compat.Revoke(r.Ctx, res, fresh.ID, "usr_t"); !errors.Is(err, compat.ErrNoKey) {
		t.Errorf("revoking twice: %v", err)
	}
}

// TestRevokePrimaryPicksAWriter: the new primary is the newest key that may
// write; a read-only one would break the services that write.
func TestRevokePrimaryPicksAWriter(t *testing.T) {
	r, _ := loaded(t)
	res, first := r.Resource("res_kv"), r.Key("res_kv")
	var ids []string
	for _, p := range []string{compat.PermReadWrite, compat.PermReadWrite, compat.PermRead} {
		r.Advance(time.Second)
		k, err := r.Compat.NewKey(r.Ctx, res, "", p, "usr_t")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, k.ID)
	}
	_, primary, err := r.Compat.Revoke(r.Ctx, res, first.ID, "usr_t")
	if err != nil || primary == nil || primary.ID != ids[1] {
		t.Fatalf("primary %+v, want the newest writer %s (%v)", primary, ids[1], err)
	}
	primaries(t, r, "res_kv")
}

func TestKeyLimit(t *testing.T) {
	r, _ := loaded(t)
	r.Set(compat.SetMaxKeys.Key, 2)
	res := r.Resource("res_kv")
	k, err := r.Compat.NewKey(r.Ctx, res, "second", compat.PermRead, "usr_t")
	if err != nil {
		t.Fatal(err)
	}
	for what, f := range map[string]func() error{
		"new key": func() error { _, err := r.Compat.NewKey(r.Ctx, res, "", compat.PermRead, ""); return err },
		"rotate":  func() error { _, _, err := r.Compat.Rotate(r.Ctx, res, ""); return err },
	} {
		if err := f(); !errors.Is(err, compat.ErrTooManyKeys) {
			t.Errorf("%s over the limit: %v", what, err)
		} else {
			compattest.Has(t, what, err.Error(), "compat.keys.max", "Revoke")
		}
	}
	if _, _, err := r.Compat.Revoke(r.Ctx, res, k.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.Compat.Rotate(r.Ctx, res, ""); err != nil {
		t.Errorf("a revoked key should make room: %v", err)
	}
}

// TestPruneAfterGrace: a deleted store's keys stay for its grace period, and
// a document that cannot be read erases nothing.
func TestPruneAfterGrace(t *testing.T) {
	r, env := loaded(t)
	if err := r.Compat.Reconcile(r.Ctx, env); err != nil {
		t.Fatal(err)
	}
	first := r.Key("res_kv")
	r.Compat.Record(compat.Request{Resource: r.Resource("res_kv"), Op: "GET", Result: compat.ResultOK})
	r.Apply(env, map[string]*domain.Resource{"res_kv": nil})
	r.Compat.Prune(r.Ctx)
	if len(r.Compat.Keys("res_kv")) != 1 {
		t.Fatal("the keys went before the grace period ended")
	}
	r.Kept.Store(false)
	r.Fail(errors.New("disk I/O error"))
	r.Compat.Prune(r.Ctx)
	r.Fail(nil)
	if len(r.Compat.Keys("res_kv")) != 1 || len(r.Compat.Keys("res_q")) != 1 {
		t.Fatal("a failed read erased keys")
	}
	r.Compat.Prune(r.Ctx)
	if len(r.Compat.Keys("res_kv")) != 0 || r.Compat.ByPassword(first.Plain()) != "" {
		t.Error("the keys should be erased after the grace period")
	}
	if len(r.Compat.Keys("res_q")) != 1 {
		t.Error("the queue still exists: its key must stay")
	}
}

// TestLastUsed: written at most once per interval, and shown at once.
func TestLastUsed(t *testing.T) {
	r, env := loaded(t)
	if err := r.Compat.Reconcile(r.Ctx, env); err != nil {
		t.Fatal(err)
	}
	stored := func() *time.Time {
		c := compat.New(compat.Options{Store: r.Store, Config: r.Cfg})
		if err := c.Load(r.Ctx); err != nil {
			t.Fatal(err)
		}
		return c.Keys("res_kv")[0].LastUsedAt
	}
	id := r.Key("res_kv").ID
	r.Compat.Used(id)
	if r.Compat.Keys("res_kv")[0].LastUsedAt == nil || stored() != nil {
		t.Error("a use shows at once, and is not written yet")
	}
	r.Compat.TouchAll(r.Ctx)
	first := stored()
	if first == nil {
		t.Fatal("the last use was not written")
	}
	r.Advance(time.Second)
	r.Compat.Used(id)
	r.Compat.TouchAll(r.Ctx)
	if !stored().Equal(*first) {
		t.Error("written again within compat.key_touch_interval")
	}
	r.Advance(compat.SetTouch.Get(r.Cfg, nil))
	r.Compat.Used(id)
	r.Compat.TouchAll(r.Ctx)
	if stored().Equal(*first) {
		t.Error("not written after compat.key_touch_interval")
	}
}

// TestKeysConcurrently changes, uses and lists keys from many goroutines:
// there is always exactly one primary key, and none is lost.
func TestKeysConcurrently(t *testing.T) {
	r, env := loaded(t)
	r.Set(compat.SetMaxKeys.Key, 1000)
	res := r.Resource("res_kv")
	var wg sync.WaitGroup
	var mu sync.Mutex
	var made []string
	stop := make(chan struct{})
	for range 4 {
		wg.Go(func() {
			for range 5 {
				k, _, err := r.Compat.Rotate(r.Ctx, res, "")
				if err != nil {
					t.Error(err)
					return
				}
				x, err := r.Compat.NewKey(r.Ctx, res, "", compat.PermRead, "")
				if err != nil {
					t.Error(err)
					return
				}
				if _, _, err := r.Compat.Revoke(r.Ctx, res, x.ID, ""); err != nil {
					t.Error(err)
				}
				mu.Lock()
				made = append(made, k.ID)
				mu.Unlock()
			}
		})
	}
	var bg sync.WaitGroup
	bg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			k := r.Compat.Primary(kv, r.Project, env, "res_kv")
			if k == nil {
				t.Error("no primary key for a moment")
				return
			}
			r.Compat.Used(k.ID)
			r.Compat.TouchAll(r.Ctx)
			_ = r.Compat.Reconcile(r.Ctx, env)
		}
	})
	wg.Wait()
	close(stop)
	bg.Wait()
	keys := primaries(t, r, "res_kv")
	if len(keys) != 21 { // the first one and 20 rotations
		t.Errorf("%d keys, want 21", len(keys))
	}
	for _, id := range made {
		if !slices.ContainsFunc(keys, func(k *compat.Key) bool { return k.ID == id }) {
			t.Errorf("key %s was lost", id)
		}
	}
}

// TestCheck: every reason a key may not use its store, and case 15, a key of another environment.
func TestCheck(t *testing.T) {
	r, env := loaded(t)
	r.Env("preview", map[string]*domain.Resource{"res_other": compattest.Res(kv, "cache", compattest.On(nil))})
	for _, e := range []string{env, r.Resource("res_other").Env} {
		if err := r.Compat.Reconcile(r.Ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	id := r.Key("res_kv").ID
	code := func(key string, v compat.Via) string {
		t.Helper()
		_, _, no := r.Compat.Check(r.Ctx, key, kv, v)
		if no == nil {
			return ""
		}
		if no.Msg == "" {
			t.Errorf("refusal %s says nothing", no.Code)
		}
		return no.Code
	}
	in, out := compat.Via{Env: env}, compat.Via{Client: addr("203.0.113.9")}
	for what, x := range map[string][2]string{
		"own key":              {code(id, in), ""},
		"other environment":    {code(r.Key("res_other").ID, in), "key"},
		"a queue's key":        {code(r.Key("res_q").ID, in), "key"},
		"unknown":              {code("kvk_nope", in), "key"},
		"from outside, closed": {code(id, out), "private"},
	} {
		if x[0] != x[1] {
			t.Errorf("%s: %q, want %q", what, x[0], x[1])
		}
	}
	r.Apply(env, map[string]*domain.Resource{"res_kv": compattest.Res(kv, "cache", compattest.On(map[string]any{"public": true, "addresses": []string{"203.0.113.0/24", "2001:db8::1"}}))})
	for a, want := range map[string]string{"203.0.113.9": "", "::ffff:203.0.113.9": "", "2001:db8::1": "", "198.51.100.1": "address"} {
		if got := code(id, compat.Via{Client: addr(a)}); got != want {
			t.Errorf("address %s: %q, want %q", a, got, want)
		}
	}
	if got := code(id, compat.Via{}); got != "address" {
		t.Errorf("an unknown address with a list set: %q", got)
	}
	r.Fail(errors.New("disk I/O error"))
	if got := code(id, in); got != "unavailable" {
		t.Errorf("a failed read is %q: open connections would close for it", got)
	}
	r.Fail(nil)
	r.Set(compat.SetKV.Key, false)
	if _, _, no := r.Compat.Check(r.Ctx, id, kv, in); no == nil || no.Code != "off" || !strings.Contains(no.Msg, "kild config set kv.compat.enabled true") {
		t.Errorf("turned off by an admin: %+v", no)
	}
	r.Set(compat.SetKV.Key, true)
	r.Apply(env, map[string]*domain.Resource{"res_kv": compattest.Res(kv, "cache", nil)})
	if got := code(id, in); got != "off" {
		t.Errorf("turned off in the settings: %q", got)
	}
}
