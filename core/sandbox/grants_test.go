package sandbox_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/sandbox"
	"github.com/lu2000luk/kild/core/store"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
)

// moody is the network of a farm, and its store. next is what becomes of the coming Attach calls: "cut" does it and loses
// the answer, "lost" loses the call, "dies" does it and the server dies, "" does it, as all do after these.
type moody struct {
	sandbox.Components
	store.Store
	next  []string
	full  bool // the store cannot write
	fill  bool // the next Attach fills it
	blind bool // it cannot read one sandbox

	during func()        // runs once while the next Attach is on its way back
	listed chan struct{} // hears of every listing
}

func (m *moody) ListRecords(ctx context.Context, f store.RecordFilter, p store.Page) (store.List[*store.Record], error) {
	l, err := m.Store.ListRecords(ctx, f, p)
	select {
	case m.listed <- struct{}{}:
	default:
	}
	return l, err
}

func (m *moody) GetRecord(ctx context.Context, kind, id string) (*store.Record, error) {
	if m.blind {
		return nil, errors.New("the connection is gone")
	}
	return m.Store.GetRecord(ctx, kind, id)
}

func (m *moody) Tx(ctx context.Context, fn func(store.Tx) error) error {
	if m.full {
		return errors.New("the disk is full")
	}
	return m.Store.Tx(ctx, fn)
}

func (m *moody) Network(id string) (networkv1connect.NetworkServiceClient, error) {
	n, err := m.Components.Network(id)
	return moodyNet{n, m}, err
}

type moodyNet struct {
	networkv1connect.NetworkServiceClient
	m *moody
}

func (n moodyNet) Attach(ctx context.Context, r *connect.Request[networkv1.AttachRequest]) (*connect.Response[networkv1.AttachResponse], error) {
	how := ""
	if len(n.m.next) > 0 {
		how, n.m.next = n.m.next[0], n.m.next[1:]
	}
	if n.m.fill {
		n.m.full, n.m.fill = true, false
	}
	if how == "lost" {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("nobody there"))
	}
	res, err := n.NetworkServiceClient.Attach(ctx, r)
	if f := n.m.during; f != nil {
		n.m.during = nil
		f()
	}
	switch how {
	case "dies":
		panic(how)
	case "cut":
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("connection reset"))
	}
	return res, err
}

// What was taken back closes, whatever becomes of the call that says so. And what did not open for sure is shut.
func TestGrantsClose(t *testing.T) {
	const host = "repo.example.com"
	w, f := newFarm(t)
	m := &moody{Components: w.c, Store: w.st}
	project := &networkv1.EgressPolicy{}
	var noWay error // why the project's policy cannot be had
	starts := func() {
		w.m = sandbox.New(sandbox.Options{Store: m, Config: w.cfg, Components: m, Logger: slog.New(slog.DiscardHandler), Now: func() time.Time { return w.now }, Nodes: f,
			FreeMemory: func() (uint64, bool) { return 0, true },
			Egress:     func(context.Context, string, string) (*networkv1.EgressPolicy, error) { return project, noWay }})
	}
	starts()
	w.m.Reap(w.ctx) // it looks at all of them once
	grants := func(id string) []string {
		n, err := w.c.Network(w.c.inst[1].ID)
		must(t, err)
		l, err := n.ListAttachments(w.ctx, connect.NewRequest(&networkv1.ListAttachmentsRequest{}))
		must(t, err)
		i := slices.IndexFunc(l.Msg.Attachments, func(a *networkv1.Attachment) bool { return a.WorkloadId == id })
		return l.Msg.Attachments[i].GetEgress().GetGrantDomains()
	}
	for _, c := range []struct {
		name string
		do   func(id string) error
		fail bool // it says that something went wrong
		open bool // before the reaper comes
	}{
		{"more, and the answer is lost", func(id string) error {
			m.next = []string{"cut"}
			return w.m.SetGrants(w.ctx, id, []string{host})
		}, true, false},
		{"more, the answer is lost, and nobody is there to take it back", func(id string) error {
			m.next = []string{"cut", "lost"}
			return w.m.SetGrants(w.ctx, id, []string{host})
		}, true, true},
		{"more, and nobody hears it", func(id string) error {
			m.next = []string{"lost", "lost"}
			return w.m.SetGrants(w.ctx, id, []string{host})
		}, true, false},
		{"more, with a full disk", func(id string) error {
			m.full = true
			return w.m.SetGrants(w.ctx, id, []string{host})
		}, true, false},
		{"more, and the disk is full by then", func(id string) error {
			m.fill = true
			return w.m.SetGrants(w.ctx, id, []string{host})
		}, true, false},
		{"less, and nobody hears it", func(id string) error {
			must(t, w.m.SetGrants(w.ctx, id, []string{host}))
			m.next = []string{"lost"}
			return w.m.SetGrants(w.ctx, id, nil)
		}, true, true},
		{"less, and nobody hears it the first time", func(id string) error {
			must(t, w.m.SetGrants(w.ctx, id, []string{host}))
			m.next = []string{"lost"}
			if w.m.SetGrants(w.ctx, id, nil) == nil {
				t.Error("it says that all is well")
			}
			return w.m.SetGrants(w.ctx, id, nil)
		}, false, false},
		{"less, with a full disk", func(id string) error {
			must(t, w.m.SetGrants(w.ctx, id, []string{host}))
			m.full = true
			return w.m.SetGrants(w.ctx, id, nil)
		}, true, false},
		{"more, and the server dies before that is written down", func(id string) (err error) {
			m.next = []string{"dies"}
			defer func() { err = fmt.Errorf("%v", recover()); starts() }()
			return w.m.SetGrants(w.ctx, id, []string{host})
		}, true, true},
		{"less, nobody hears it, and the disk is full", func(id string) error {
			must(t, w.m.SetGrants(w.ctx, id, []string{host}))
			m.next, m.full = []string{"lost"}, true
			return w.m.SetGrants(w.ctx, id, nil)
		}, true, true},
		{"less, with a full disk, and it starts again after a pause", func(id string) error {
			must(t, w.m.SetGrants(w.ctx, id, []string{host}))
			m.full = true
			err := w.m.SetGrants(w.ctx, id, nil)
			m.full = false
			_, perr := w.m.Pause(w.ctx, id)
			must(t, perr)
			_, perr = w.m.Resume(w.ctx, id, 0)
			must(t, perr)
			return err
		}, true, false},
		{"less, while the project has no way out", func(id string) error {
			must(t, w.m.SetGrants(w.ctx, id, []string{host}))
			noWay = deploy.NoWayOut{Err: errors.New("the gateway starts")}
			return w.m.SetGrants(w.ctx, id, nil)
		}, true, false},
		{"less, and the record cannot be read", func(id string) error {
			must(t, w.m.SetGrants(w.ctx, id, []string{host}))
			m.blind = true
			return w.m.SetGrants(w.ctx, id, nil)
		}, true, true},
		{"less and then more, and the record cannot be read", func(id string) error {
			must(t, w.m.SetGrants(w.ctx, id, []string{host}))
			m.blind = true
			_ = w.m.SetGrants(w.ctx, id, nil)
			return w.m.SetGrants(w.ctx, id, []string{host})
		}, true, true},
	} {
		sb := w.make(t, sandbox.SandboxCreate{Name: "limited", EgressAllow: []string{"github.com"}})
		open := func() bool { return slices.Contains(grants(sb.ID), host) }
		if err := c.do(sb.ID); (err != nil) != c.fail {
			t.Errorf("%s: %v", c.name, err)
		}
		if open() != c.open {
			t.Errorf("%s: open %v", c.name, open())
		}
		m.next, m.full, m.fill, m.blind, noWay = nil, false, false, false, nil
		w.m.Reap(w.ctx)
		if open() {
			t.Errorf("%s: still open after the reaper", c.name)
		}
		if err := w.m.SetGrants(w.ctx, sb.ID, []string{host}); err != nil || !open() {
			t.Errorf("%s: allowed again, it is open %v, %v", c.name, open(), err)
		}
		must(t, w.m.Delete(w.ctx, sb.ID))
	}

	// The project's own list changes while hosts are open: they close when it does not cover them, also when the record cannot
	// be read at that moment, and when nobody ran to see it.
	sb := w.make(t, sandbox.SandboxCreate{Name: "limited", EgressAllow: []string{"github.com"}})
	opens := func(when string, want ...string) {
		t.Helper()
		if !slices.Equal(grants(sb.ID), want) {
			t.Errorf("%s: open %v, want %v", when, grants(sb.ID), want)
		}
	}
	covers := func(hosts ...string) {
		project = &networkv1.EgressPolicy{Allowlist: true, AllowDomains: append(hosts, "github.com")}
	}
	const cdn, new = "cdn.example.com", "new.example.com"
	must(t, w.m.SetGrants(w.ctx, sb.ID, []string{host, cdn, new}))
	covers(cdn, new)
	w.m.EgressChanged()
	w.m.Reap(w.ctx)
	opens("changed", cdn, new)
	covers(new)
	w.m.EgressChanged()
	m.blind = true
	w.m.Reap(w.ctx)
	m.blind = false
	opens("changed, and it cannot be read", cdn, new)
	w.m.Reap(w.ctx)
	opens("changed, and it can be read again", new)
	covers()
	starts()
	w.m.Reap(w.ctx)
	opens("changed while nobody ran")

	// It changes while the very first host is being opened, with the old list.
	project = &networkv1.EgressPolicy{}
	first := w.make(t, sandbox.SandboxCreate{Name: "limited", EgressAllow: []string{"github.com"}})
	looked := make(chan struct{})
	m.listed = make(chan struct{}, 1)
	m.during = func() {
		covers()
		w.m.EgressChanged()
		go func() { w.m.Reap(w.ctx); close(looked) }()
		<-m.listed
	}
	must(t, w.m.SetGrants(w.ctx, first.ID, []string{host}))
	<-looked
	if g := grants(first.ID); len(g) != 0 {
		t.Errorf("changed while the first one opened: open %v", g)
	}

	// A way out that starts is no rule, and one that never can be is.
	for never, status := range map[bool]int{false: 503, true: 409} {
		noWay = deploy.NoWayOut{Err: errors.New("no gateway"), Never: never}
		var p *sandbox.Problem
		if err := w.m.Grantable(w.ctx, sb.ID, host); !errors.As(err, &p) || p.Status != status {
			t.Errorf("never %v: %v", never, err)
		}
	}
}
