package nodematch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/oxums/kild/core/store"
)

// KindHold is the record of what running work asked for.
const KindHold = "node.hold"

// Ops is the part of the store the book uses.
type Ops interface {
	PutRecord(ctx context.Context, r *store.Record) error
	ListRecords(ctx context.Context, f store.RecordFilter, p store.Page) (store.List[*store.Record], error)
	DeleteRecord(ctx context.Context, kind, id string) error
}

// Book keeps what running work asked for on each machine, until it ends. It is a count for
// choosing, not a limit. Every hold is in the store before its work begins, so that a restart
// of Kild, or a crash at any moment, forgets none:
//
//   - Who took it releases it when its work ends, however that is.
//   - Sweep asks each kind of work which of its owners still run (Watch) and releases what
//     the others left behind: after every start of Kild, and every nodes.match.recheck.
type Book struct {
	st  Ops
	log *slog.Logger
	now func() time.Time

	mu      sync.Mutex // also around the store: one decision at a time, so that the next one sees this one's hold
	loaded  bool
	holds   map[Owner]Hold
	turns   map[string]uint64 // node: when it was last chosen. Not saved: after a restart the turns begin anew
	turn    uint64
	last    time.Time // of the newest hold. None has the same: the newest one counts (Machine.left)
	ended   []Hold    // At is when. Only until the measurements know it, and not saved: after a restart they begin anew
	watch   map[string]func(ctx context.Context, ids []string) (map[string]bool, error)
	changed []func()
}

// NewBook makes a Book that reads the store when it is first asked.
func NewBook(st Ops, log *slog.Logger) *Book {
	return &Book{st: st, log: log, now: time.Now, holds: map[Owner]Hold{}, turns: map[string]uint64{}, watch: map[string]func(context.Context, []string) (map[string]bool, error){}}
}

// Watch says how to find out which owners of a kind still run. An owner that running leaves out does not.
// Call it before Kild serves; a kind nobody watches keeps its holds.
func (b *Book) Watch(kind string, running func(ctx context.Context, ids []string) (map[string]bool, error)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.watch[kind] = running
}

// OnRelease calls f whenever something was released, so that who waits for a machine looks again.
func (b *Book) OnRelease(f func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.changed = append(b.changed, f)
}

func recordID(o Owner) string { return o.Kind + ":" + o.ID }

// load reads what earlier starts of Kild left. Callers hold mu.
func (b *Book) load(ctx context.Context) error {
	if b.loaded {
		return nil
	}
	found := map[Owner]Hold{}
	p := store.Page{Limit: 500}
	for {
		l, err := b.st.ListRecords(ctx, store.RecordFilter{Kind: KindHold}, p)
		if err != nil {
			return fmt.Errorf("what running work holds on the nodes could not be read from the database: %w", err)
		}
		for _, r := range l.Items {
			var h Hold
			if err := json.Unmarshal(r.Data, &h); err != nil || recordID(h.Owner) != r.ID {
				b.log.Error("a hold on a node cannot be read and does not count", "id", r.ID, "err", err)
				continue
			}
			h.old = true
			found[h.Owner] = h
			if h.At.After(b.last) {
				b.last = h.At
			}
		}
		if l.Next == "" {
			break
		}
		p.After = l.Next
	}
	b.holds, b.loaded = found, true
	return nil
}

// fill gives machines what is held there and their turn. Callers hold mu.
func (b *Book) fill(machines []Machine, not Owner) {
	by := map[string][]Hold{}
	for o, h := range b.holds {
		if o != not {
			by[h.Node] = append(by[h.Node], h)
		}
	}
	var ended []Hold
	for i := range machines {
		m := &machines[i]
		m.Held, m.Turn, m.ended = by[m.ID], b.turns[m.ID], nil
		for _, h := range b.ended {
			if h.Node == m.ID && h.At.After(m.Since) {
				m.ended = append(m.ended, h)
			}
		}
		ended = append(ended, m.ended...)
	}
	b.ended = ended
}

// Look decides without taking anything.
func (b *Book) Look(ctx context.Context, q Question, machines []Machine) (Answer, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.load(ctx); err != nil {
		return Answer{}, err
	}
	b.fill(machines, Owner{})
	return Match(q, machines), nil
}

// Take decides and holds what is asked for on the best machine, as one: of two that want the last
// free one, the second sees what the first got. machines is called when it is this one's turn, so it
// must not wait for anything slow. Without a machine that fits nothing is held, and the answer says why.
// An owner that holds something already, as after a crash, gets a new decision in its place.
// On an error nothing may begin: whether it is saved is not known then.
func (b *Book) Take(ctx context.Context, by Owner, q Question, machines func() []Machine) (Answer, error) {
	b.mu.Lock()
	a, freed, err := b.take(ctx, by, q, machines)
	tell := slices.Clone(b.changed)
	b.mu.Unlock()
	if freed {
		for _, f := range tell {
			f()
		}
	}
	return a, err
}

// take is Take. freed: what the owner held before is free now. Callers hold mu.
func (b *Book) take(ctx context.Context, by Owner, q Question, machines func() []Machine) (a Answer, freed bool, err error) {
	if err := b.load(ctx); err != nil {
		return Answer{}, false, err
	}
	list := machines()
	b.fill(list, by)
	a = Match(q, list)
	id := a.Best()
	was, had := b.holds[by]
	if id == "" {
		if had {
			err = b.drop(ctx, by)
		}
		return a, had && err == nil, err
	}
	m := &list[slices.IndexFunc(list, func(m Machine) bool { return m.ID == id })]
	at := b.now().UTC()
	if !at.After(b.last) {
		at = b.last.Add(1)
	}
	b.last = at
	h := Hold{Owner: by, Node: id, At: at}
	h.Parts, h.Cards = q.ask(m)
	data, err := json.Marshal(h)
	if err != nil {
		return Answer{}, false, err
	}
	if err := b.st.PutRecord(ctx, &store.Record{Kind: KindHold, ID: recordID(by), Scope: "node", ScopeID: id, Data: data}); err != nil {
		// It may be saved all the same. Held in memory it counts until Sweep finds that nobody runs.
		if !had {
			b.holds[by] = h
		}
		return Answer{}, false, fmt.Errorf("what it needs on %s could not be held, because the database did not save it: %w", m.label(), err)
	}
	if had {
		b.end(was)
	}
	b.turn++
	b.holds[by], b.turns[id] = h, b.turn
	return a, had && was.Node != id, nil
}

// Release lets go of what an owner held. Calling it again does nothing. On an error it stays
// held, and Sweep releases it later.
func (b *Book) Release(ctx context.Context, by Owner) error {
	b.mu.Lock()
	err := b.load(ctx)
	_, held := b.holds[by]
	if err == nil && held {
		err = b.drop(ctx, by)
	}
	tell := slices.Clone(b.changed)
	b.mu.Unlock()
	if err == nil && held {
		for _, f := range tell {
			f()
		}
	}
	return err
}

// drop forgets a hold, in the store first. Callers hold mu.
func (b *Book) drop(ctx context.Context, by Owner) error {
	if err := b.st.DeleteRecord(context.WithoutCancel(ctx), KindHold, recordID(by)); err != nil && !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("what it held on a node could not be released yet, because the database did not answer: %w", err)
	}
	b.end(b.holds[by])
	delete(b.holds, by)
	return nil
}

// end remembers what ended until the measurements know it. Callers hold mu.
func (b *Book) end(h Hold) {
	if len(h.Parts) > 0 {
		h.At = b.now()
		b.ended = append(b.ended, h)
	}
}

// Held is what running work holds on each machine, by node.
func (b *Book) Held() map[string][]Hold {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string][]Hold{}
	for _, h := range b.holds {
		out[h.Node] = append(out[h.Node], h)
	}
	return out
}

// Sweep releases what work left behind that does not run any more. young: a hold of this start of Kild
// that is newer may belong to work that is only just beginning, and is left alone.
func (b *Book) Sweep(ctx context.Context, young time.Duration) error {
	b.mu.Lock()
	if err := b.load(ctx); err != nil {
		b.mu.Unlock()
		return err
	}
	ask := map[string][]string{}
	seen := map[Owner]time.Time{}
	for o, h := range b.holds {
		if b.watch[o.Kind] != nil && (h.old || b.now().Sub(h.At) >= young) {
			ask[o.Kind] = append(ask[o.Kind], o.ID)
			seen[o] = h.At
		}
	}
	watch, tell := maps.Clone(b.watch), slices.Clone(b.changed)
	b.mu.Unlock()
	released := false
	var failed error
	for kind, ids := range ask { // without the lock: who answers may be in Take itself
		runs, err := watch[kind](ctx, ids)
		if err != nil {
			failed = fmt.Errorf("which of %d holds of the kind %s are still needed is not known, so all stay: %w", len(ids), kind, err)
			continue
		}
		b.mu.Lock()
		for _, id := range ids {
			o := Owner{Kind: kind, ID: id}
			// One that was taken anew meanwhile is somebody's.
			if h, ok := b.holds[o]; ok && !runs[id] && h.At.Equal(seen[o]) {
				if err := b.drop(ctx, o); err != nil {
					failed = err
					continue
				}
				released = true
				b.log.Info("released what work that ended held on a node", "node", h.Node, "kind", kind, "id", id)
			}
		}
		b.mu.Unlock()
	}
	if released {
		for _, f := range tell {
			f()
		}
	}
	return failed
}
