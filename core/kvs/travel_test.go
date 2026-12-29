package kvs

import (
	"bufio"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// TestExchange: another store in the place of a running one, and back.
func TestExchange(t *testing.T) {
	r := newRig(t)
	e := r.env("production", map[string]*domain.Resource{"res_k1": kvRes("sessions", nil)})
	tok, base := r.token(e.ID, "res_k1"), "/v1/data/kv/res_k1"
	read := func(want string) {
		t.Helper()
		x := r.do(tok, "GET", base+"/keys/a", "")
		if string(x.body) != want {
			t.Fatalf("a = %q (%d), want %q", x.body, x.code, want)
		}
	}
	r.do(tok, "PUT", base+"/keys/a", "1")
	const copyID, spare = "kvd_01jabcdefghjkmnpqrstvwxyz1", "kvd_01jabcdefghjkmnpqrstvwxyz2"
	for _, id := range []string{copyID, spare} {
		if n, err := r.svc.CopyStore(r.ctx, r.pid, "res_k1", id); err != nil || n == 0 {
			t.Fatalf("copy: %d bytes, %v", n, err)
		}
	}
	if err := r.svc.CheckStore(r.ctx, r.pid, copyID); err != nil {
		t.Fatal(err)
	}
	r.do(tok, "PUT", base+"/keys/a", "2")
	etag := r.do(tok, "GET", base+"/keys/a", "").hdr.Get("ETag")

	req, _ := http.NewRequestWithContext(r.ctx, "GET", r.srv.URL+base+"/watch", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	watch, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = watch.Body.Close() }()
	ended := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(watch.Body)
		for sc.Scan() {
			if strings.HasPrefix(sc.Text(), "data: ") {
				ended <- sc.Text()
				return
			}
		}
		ended <- "the stream ended without a word"
	}()

	exchange := func(next Record, fail error) *Record {
		t.Helper()
		defer r.svc.Lock(e.ID)()
		var before *Record
		err := r.st.Tx(r.ctx, func(tx store.Tx) error {
			var err error
			if before, err = r.svc.Exchange(r.ctx, tx, next); err != nil {
				return err
			}
			return fail
		})
		if !errors.Is(err, fail) {
			t.Fatal(err)
		}
		if fail == nil {
			r.svc.Exchanged(before, next)
		}
		return before
	}
	rec, err := r.svc.Record(r.ctx, "res_k1")
	if err != nil {
		t.Fatal(err)
	}
	next := *rec
	next.Data = copyID
	exchange(next, errors.New("the transaction failed"))
	read("2")
	before := exchange(next, nil)
	read("1")
	if x := r.do(tok, "PUT", base+"/keys/a", "3", "If-Match", etag); x.code != http.StatusPreconditionFailed {
		t.Fatalf("an ETag of the store before still counts: %d %s", x.code, x.body)
	}
	select {
	case s := <-ended:
		if !strings.Contains(s, "too_old") {
			t.Fatalf("the open watch got %s, want too_old", s)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the watch of the store before stays open and will never hear of a change")
	}

	// Reconcile and a restart keep it, and a store in use cannot be dropped.
	if err := r.svc.Reconcile(r.ctx, e.ID); err != nil {
		t.Fatal(err)
	}
	read("1")
	r.svc.mu.Lock()
	clear(r.svc.recs)
	r.svc.mu.Unlock()
	read("1")
	if err := r.svc.DropStore(r.ctx, r.pid, copyID); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("dropping a store in use: %v", err)
	}
	if err := r.svc.DropStore(r.ctx, r.pid, spare); err != nil || r.svc.CheckStore(r.ctx, r.pid, spare) == nil {
		t.Fatalf("dropping one nobody uses: %v", err)
	}
	r.do(tok, "PUT", base+"/keys/b", "new")
	exchange(*before, nil)
	read("2")
	if x := r.do(tok, "GET", base+"/keys/b", ""); x.code != http.StatusNotFound {
		t.Fatalf("a key written after going back is there after the undo: %d", x.code)
	}
}

// TestHeldStore: a deleted store outlives its grace period while going back can be undone.
func TestHeldStore(t *testing.T) {
	r := newRig(t)
	e := r.env("production", map[string]*domain.Resource{"res_k1": kvRes("sessions", nil)})
	r.do(r.token(e.ID, "res_k1"), "PUT", "/v1/data/kv/res_k1/keys/a", "1")
	held := map[string]bool{"res_k1": true}
	r.svc.o.Held = func(_ context.Context, id string) (bool, error) { return held[id], nil }
	if _, err := r.st.AppendRevision(r.ctx, e.ID, 1, domain.NewDocument(), "delete it"); err != nil {
		t.Fatal(err)
	}
	pass := func(want bool) {
		t.Helper()
		if err := r.svc.Reconcile(r.ctx, e.ID); err != nil {
			t.Fatal(err)
		}
		if err := r.svc.CheckStore(r.ctx, r.pid, "res_k1"); (err == nil) != want {
			t.Fatalf("there: %v, want %v (%v)", err == nil, want, err)
		}
	}
	pass(true)
	r.advance(SetGrace.Get(r.cfg, nil) + time.Hour)
	pass(true)
	held["res_k1"] = false
	pass(false)
}
