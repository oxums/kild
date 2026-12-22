package sqlapi

import (
	"context"
	"errors"
	"math"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/lu2000luk/kild/core/dataapi"
)

// target is one function's login in one database, and how it is used.
type target struct {
	Database
	role, password                string
	schemas                       string
	connections                   int
	timeout, idle, grace, regrant time.Duration
}

// serverLimit is how many connections the database lets the role have: twice
// ours, because one that was closed takes a moment to go, and one to stop a
// statement from.
func (t target) serverLimit() int { return 2*t.connections + 1 }

// engine is what the two families do differently.
type engine struct {
	// ensure makes the role, or puts it right. note is something its owner should know.
	ensure  func(ctx context.Context, t target) (note string, err error)
	connect func(ctx context.Context, t target) (session, error)
	revoke  func(ctx context.Context, t target) error
}

// session is one connection as the role. Only close may be called while
// nothing else is going on.
type session interface {
	begin(ctx context.Context, readOnly bool) error
	// run puts the statement's rows into a. When ctx ends, the statement has ended in the database too.
	run(ctx context.Context, st statement, a *answer) error
	commit(ctx context.Context) error
	// rest ends the transaction and makes the connection as good as new. false: it closed it instead.
	rest() bool
	close()
}

// pool is one function's connections to one database. They are never shared
// with another function.
type pool struct {
	s      *Server
	e      engine
	t      target
	res    dataapi.Resource
	ctx    context.Context // ends its requests
	cancel context.CancelFunc
	slots  chan struct{} // one for each connection in use
	lock   chan struct{} // the database's
	made   int           // times the role was put right; lock is held
	at     time.Time     // the last time; lock is held

	mu      sync.Mutex
	retired bool
	resting []*rested
	granted time.Time
}

type rested struct {
	session
	born  time.Time
	timer *time.Timer
}

// pool finds the function's connections, or starts anew when the database or a
// setting changed. The caller calls s.work.Done after. nil: the server is closed.
func (s *Server) pool(res dataapi.Resource, function string, e engine, t target) *pool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.work.Add(1)
	key := [2]string{res.ID, function}
	p := s.pools[key]
	if p != nil && p.t == t {
		return p
	}
	if p != nil {
		s.work.Go(p.retire) // what runs on it may end
	}
	ctx, cancel := context.WithCancel(context.Background())
	p = &pool{s: s, e: e, t: t, res: res, ctx: ctx, cancel: cancel, slots: make(chan struct{}, t.connections), lock: s.lock(res.ID)}
	s.pools[key] = p
	return p
}

// run runs the request. n is the statement that failed, from 1; 0: none did.
func (p *pool) run(ctx context.Context, q request, a *answer) (n int, err error) {
	n, err = p.once(ctx, q, a)
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == pgDenied && !a.started && p.mayGrant() {
		// Perhaps a table that is newer than the role. Everything was undone, so it can run again.
		if _, no := p.ensure(ctx, math.MaxInt); no == nil {
			a.clear()
			return p.once(ctx, q, a)
		}
	}
	return n, err
}

func (p *pool) mayGrant() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if time.Since(p.granted) < p.t.regrant {
		return false
	}
	p.granted = time.Now()
	return true
}

func (p *pool) once(ctx context.Context, q request, a *answer) (int, error) {
	select {
	case p.slots <- struct{}{}:
	case <-ctx.Done():
		return 0, busy(p.t)
	}
	c, err := p.open(ctx, q.ReadOnly)
	if err != nil {
		<-p.slots
		return 0, err
	}
	// The answer does not wait for this, the next request on this connection does.
	defer p.s.work.Go(func() {
		defer func() { <-p.slots }()
		if c.rest() {
			p.keep(c)
		}
	})
	for i, st := range q.Queries {
		if err := c.run(ctx, st, a); err != nil {
			return i + 1, err
		}
	}
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err := c.commit(ctx); err != nil {
		if !answered(err) {
			return 0, &problem{Status: http.StatusGatewayTimeout, Code: "sql_outcome_unknown", Title: "Kild does not know whether the changes were kept", cause: err,
				Detail: "The connection to the database broke, or dataapi.sql.timeout passed, after Kild had asked it to keep the changes and before it answered. Read the data to see, before you send the request again."}
		}
		return 0, err
	}
	return 0, nil
}

// open is a connection with an open transaction.
func (p *pool) open(ctx context.Context, readOnly bool) (*rested, error) {
	for c := p.take(nil); c != nil; c = p.take(nil) {
		// An old one goes, so that a function that never pauses also comes by ensure,
		// and by what changed for new sessions of the database (db.quota.read_only).
		if time.Since(c.born) > p.t.regrant {
			c.close()
			continue
		}
		err := c.begin(ctx, readOnly)
		if err == nil {
			return c, nil
		}
		c.close()
		if ctx.Err() != nil {
			return nil, err
		}
		// The database restarted or ended it. Nothing ran on it yet, so take another.
	}
	made, err := p.ensure(ctx, 0)
	if err != nil {
		return nil, unavailable(ctx, err)
	}
	c, err := p.e.connect(ctx, p.t)
	if loginRefused(err) {
		// Somebody changed or dropped the role, or restored a backup without it.
		if _, err = p.ensure(ctx, made); err == nil {
			c, err = p.e.connect(ctx, p.t)
		}
	}
	if err != nil {
		return nil, unavailable(ctx, err)
	}
	if err := c.begin(ctx, readOnly); err != nil {
		c.close()
		return nil, unavailable(ctx, err)
	}
	return &rested{session: c, born: time.Now()}, nil
}

// ensure puts the role right, unless that was done more than after times
// already and, when after is 0, within dataapi.sql.grant_interval. One role of a
// database at a time: two GRANTs on one table at once fail in Postgres ("tuple
// concurrently updated"). The lock is ours and not the database's, where a
// statement could take it too.
func (p *pool) ensure(ctx context.Context, after int) (int, error) {
	select {
	case p.lock <- struct{}{}:
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	defer func() { <-p.lock }()
	if p.made > after && (after > 0 || time.Since(p.at) < p.t.regrant) {
		return p.made, nil
	}
	note, err := p.e.ensure(ctx, p.t)
	var pe *pgconn.PgError
	if errors.As(err, &pe) && ctx.Err() == nil {
		note, err = p.e.ensure(ctx, p.t) // the owner changed a table meanwhile
	}
	if err != nil {
		return 0, err
	}
	p.made++
	p.at = time.Now()
	if note != "" {
		p.s.mu.Lock()
		again := p.s.noted[p.res.ID]
		p.s.noted[p.res.ID] = true
		p.s.mu.Unlock()
		if !again {
			p.s.o.Log.Warn("sql over http: "+note, "database", p.res.ID)
		}
	}
	return p.made, nil
}

// keep holds a clean connection for the next request, for a while.
func (p *pool) keep(r *rested) {
	p.mu.Lock()
	if p.retired {
		p.mu.Unlock()
		r.close()
		return
	}
	r.timer = time.AfterFunc(p.t.idle, func() {
		if p.take(r) != nil {
			r.close()
		}
	})
	p.resting = append(p.resting, r)
	p.mu.Unlock()
}

// take removes a resting connection, the last one used when it is nil. nil: it is gone.
func (p *pool) take(r *rested) *rested {
	p.mu.Lock()
	defer p.mu.Unlock()
	i := len(p.resting) - 1
	if r != nil {
		i = slices.Index(p.resting, r)
	}
	if i < 0 {
		return nil
	}
	r = p.resting[i]
	p.resting = slices.Delete(p.resting, i, i+1)
	r.timer.Stop()
	return r
}

// retire closes what rests, now and from now on.
func (p *pool) retire() {
	p.mu.Lock()
	p.retired = true
	p.mu.Unlock()
	for c := p.take(nil); c != nil; c = p.take(nil) {
		c.close()
	}
}
