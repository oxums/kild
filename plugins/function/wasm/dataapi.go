package wasm

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

// The functions' way to Kild's data API (D358). The core hands over a token
// for each and replaces it before it ends; this passes them on to every
// process. They are in memory only: no file, log line or error has one.

// access is one function's way as a process takes it (Access in config.rs).
// The zero value takes away what it had.
type access struct {
	Token  string `json:"token"`
	Ends   int64  `json:"ends"` // Unix milliseconds
	Origin string `json:"origin"`
}

// door is where the data API is, and what opens it.
type door struct {
	Address string `json:"address,omitempty"`
	Key     string `json:"key,omitempty"`
}

// merge puts changes over what to has.
func merge(to, changes map[string]access) {
	for id, a := range changes {
		if a.Token == "" {
			delete(to, id)
		} else {
			to[id] = a
		}
	}
}

func (s *service) SetDataApi(_ context.Context, req *connect.Request[functionv1.SetDataApiRequest]) (*connect.Response[functionv1.SetDataApiResponse], error) {
	way, changes, err := readAccess(req.Msg)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if err := s.r.setAccess(way, changes); err != nil {
		return nil, unavailable("the function runner did not take the functions' new tokens for Kild's data API (%w). When it starts again it gets them before its functions: try again in a moment", err)
	}
	return connect.NewResponse(&functionv1.SetDataApiResponse{}), nil
}

// readAccess checks a request. A process stops on what it cannot read, so
// nothing unchecked may reach it. The errors name the field and never its
// value, which may be a token in the wrong place.
func readAccess(m *functionv1.SetDataApiRequest) (way door, changes map[string]access, err error) {
	at, err := netip.ParseAddrPort(m.Address)
	ip := at.Addr().Unmap()
	if err != nil || !ip.IsLoopback() || ip.Zone() != "" || at.Port() == 0 {
		return way, nil, errors.New("/address: must be a loopback address of this server with its port, such as 127.0.0.1:40123, because requests to it pass no egress rule")
	}
	if m.Key == "" || strings.ContainsFunc(m.Key, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return way, nil, errors.New("/key: must be visible ASCII without spaces, because it is sent as a header")
	}
	changes = map[string]access{}
	for i, f := range m.Functions {
		u, err := url.Parse(f.Origin)
		switch {
		case f.FunctionId == "":
			return way, nil, fmt.Errorf("/functions/%d/functionId: required", i)
		case f.Token != "" && f.EndsAtMs <= 0:
			return way, nil, fmt.Errorf("/functions/%d/endsAtMs: must say when the token ends, in Unix milliseconds", i)
		case f.Origin != "" && (err != nil || u.Host == "" || f.Origin != "http://"+u.Host && f.Origin != "https://"+u.Host):
			return way, nil, fmt.Errorf("/functions/%d/origin: must be http:// or https:// and a host, without a path, such as https://kild.example.com", i)
		}
		changes[f.FunctionId] = access{f.Token, f.EndsAtMs, f.Origin}
	}
	return door{netip.AddrPortFrom(ip, at.Port()).String(), m.Key}, changes, nil
}

// setAccess remembers changes and gives them to every process.
func (r *Runner) setAccess(way door, changes map[string]access) error {
	now := time.Now().UnixMilli()
	r.mu.Lock()
	r.door = way
	merge(r.access, changes)
	maps.DeleteFunc(r.access, func(id string, a access) bool { return r.fns[id] == nil && a.Ends < now }) // a deploy that never came
	r.mu.Unlock()
	return r.share()
}

// share gives every process what it does not have yet, also one that was
// replaced: it still runs calls. An error means the functions go without.
func (r *Runner) share() error {
	r.mu.Lock()
	procs := slices.Collect(maps.Keys(r.procs))
	r.mu.Unlock()
	errs := make([]error, len(procs))
	var all sync.WaitGroup
	for i, p := range procs {
		all.Go(func() { errs[i] = r.giveAccess(p) })
	}
	all.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, err := range errs {
		if err != nil && !procs[i].retired { // a retired one may end at any time
			return err
		}
	}
	return nil
}

func (r *Runner) giveAccess(p *proc) error {
	p.accessMu.Lock()
	defer p.accessMu.Unlock()
	return r.syncAccess(p)
}

// syncAccess makes what p has equal to r.access. p.accessMu is held: what is
// sent was read under it, so nothing older follows something newer.
func (r *Runner) syncAccess(p *proc) error {
	c := command{Op: "api", Functions: map[string]access{}}
	r.mu.Lock()
	c.door = r.door
	for id, a := range r.access {
		if p.access[id] != a {
			c.Functions[id] = a
		}
	}
	for id := range p.access {
		if _, ok := r.access[id]; !ok {
			c.Functions[id] = access{}
		}
	}
	same := len(c.Functions) == 0 && p.door == c.door
	r.mu.Unlock()
	if same {
		return nil
	}
	if err := r.order(p, c); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	p.door = c.door
	merge(p.access, c.Functions)
	return nil
}

// unload has p forget a function. Its token goes with it there, so one that
// came for its next deploy meanwhile is given again.
func (r *Runner) unload(p *proc, id string) error {
	p.accessMu.Lock()
	defer p.accessMu.Unlock()
	err := r.order(p, command{Op: "remove", Function: id})
	r.mu.Lock()
	delete(p.access, id)
	r.mu.Unlock()
	if err != nil {
		return err
	}
	return r.syncAccess(p)
}
