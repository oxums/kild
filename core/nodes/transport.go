package nodes

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"path"
	"strings"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/nodes/link"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
)

// base0 is the URL calls to a node are made against; the host part is ignored.
const base0 = "http://kild-agent"

// Conn reaches a component of a node's agent by name ("gvisor"). It works for
// a node that is away too: its calls then fail with the reason.
func (s *Service) Conn(node, name string) component.Conn {
	return component.Conn{HTTPClient: s.Client(node), BaseURL: base0 + "/components/" + name}
}

// Client is the HTTP client of a node's agent.
func (s *Service) Client(node string) connect.HTTPClient { return &client{s: s, node: node} }

type client struct {
	s    *Service
	node string
}

// Unreachable: the call never left the server.
type Unreachable struct{ Node, Detail string }

func (e *Unreachable) Error() string { return e.Detail }
func (e *Unreachable) Problem() (int, string, string, string) {
	return 503, "node_unreachable", "Node not reachable", e.Detail
}

// Unknown: the connection ended after the call was sent, so it may or may not
// have happened on the node.
type Unknown struct {
	Node, Call string
	After      time.Duration // set when it was given up instead
}

func (e *Unknown) Error() string {
	if e.After > 0 {
		return fmt.Sprintf("node %s did not finish %s within %s (cluster.call.max_time), so its outcome is unknown: it may still finish on the machine. Look at the current state before trying again", e.Node, e.Call, e.After)
	}
	return fmt.Sprintf("the connection to node %s ended while %s was running, so its outcome is unknown: it may have finished on the machine. Look at the current state before trying again", e.Node, e.Call)
}
func (e *Unknown) Problem() (int, string, string, string) {
	return 502, "node_outcome_unknown", "Outcome unknown", e.Error()
}

func (s *Service) unreachable(node string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.notLoaded(); err != nil {
		return connect.NewError(connect.CodeUnavailable, &Unreachable{Node: node, Detail: connectMessage(err)})
	}
	m := s.members[node]
	if m == nil {
		return connect.NewError(connect.CodeNotFound, &Unreachable{Node: node, Detail: "the node this runs on was removed from Kild"})
	}
	when := "has never connected"
	if !m.lastSeen.IsZero() {
		when = "has been unreachable since " + since(m.lastSeen, s.now())
	}
	return connect.NewError(connect.CodeUnavailable, &Unreachable{Node: m.rec.Name,
		Detail: fmt.Sprintf("node %s %s. What runs there keeps running. Check that the machine is on and online, then look at its agent there: sudo journalctl -u kild-agent -n 50", m.rec.Name, when)})
}

// since is a time as short as it can be said: the clock alone within a day.
func since(t, now time.Time) string {
	t = t.UTC()
	if now.Sub(t) < 24*time.Hour {
		return t.Format("15:04") + " UTC"
	}
	return t.Format("2 Jan 15:04") + " UTC"
}

// readOnly are the calls that change nothing, so asking twice is harmless.
func readOnly(p string) bool {
	m := path.Base(p)
	for _, prefix := range []string{"Get", "List", "Validate", "Fingerprint", "Usage", "Describe"} {
		if strings.HasPrefix(m, prefix) {
			return true
		}
	}
	return m == "CheckRequirements" // not Checkpoint
}

// Do sends one call over a tunnel. A call that never left is sent again over
// another connection; one that may have arrived is repeated once only when it
// changes nothing, and is otherwise reported as "outcome unknown".
func (c *client) Do(r *http.Request) (*http.Response, error) {
	kind := r.Header.Get("Content-Type")
	stream := strings.HasPrefix(kind, "application/connect+") || strings.HasPrefix(kind, "application/grpc")
	limit := int64(link.SetMaxAnswer.Get(c.s.cfg, config.Instance)) << 20
	// A small compressed answer could unpack to any size, so nodes send plain ones.
	r.Header.Del("Accept-Encoding")
	r.Header.Del("Connect-Accept-Encoding")
	r.Header.Del("Grpc-Accept-Encoding")
	if stream {
		return c.stream(r, limit)
	}
	var body []byte
	if r.Body != nil {
		var err error
		if body, err = io.ReadAll(r.Body); err != nil {
			return nil, err
		}
		_ = r.Body.Close()
	}
	longest := time.Duration(0)
	if _, ok := r.Context().Deadline(); !ok {
		longest = dur(c.s.cfg, link.SetCallMax)
		ctx, cancel := context.WithTimeout(r.Context(), longest)
		defer cancel() // the whole answer is read by then
		r = r.WithContext(ctx)
	}
	repeat := readOnly(r.URL.Path)
	var last *tunnel
	for try := 0; ; try++ {
		t := c.s.pick(c.node, false, last)
		if t == nil && try > 0 {
			t = c.wait(r.Context(), last)
		}
		if t == nil {
			return nil, c.s.unreachable(c.node)
		}
		res, sent, err := once(t, r, body, limit)
		if err == nil {
			return res, nil
		}
		var big *tooBig
		if ctxErr := r.Context().Err(); errors.Is(ctxErr, context.DeadlineExceeded) && longest > 0 {
			return nil, connect.NewError(connect.CodeUnknown, &Unknown{Node: c.s.Name(c.node), Call: path.Base(r.URL.Path), After: longest})
		} else if ctxErr != nil {
			return nil, ctxErr
		} else if errors.As(err, &big) {
			return nil, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("node %s sent an answer larger than cluster.call.max_mib allows (%d MiB)", c.s.Name(c.node), limit>>20))
		}
		if sent && !repeat {
			return nil, connect.NewError(connect.CodeUnknown, &Unknown{Node: c.s.Name(c.node), Call: path.Base(r.URL.Path)})
		}
		if try > 0 {
			return nil, c.s.unreachable(c.node)
		}
		last = t
	}
}

// wait gives a node that just lost its connection a moment to come back.
func (c *client) wait(ctx context.Context, not *tunnel) *tunnel {
	ctx, cancel := context.WithTimeout(ctx, dur(c.s.cfg, link.SetCallTimeout))
	defer cancel()
	for {
		if t := c.s.pick(c.node, false, not); t != nil {
			return t
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// once sends a unary call and reads its whole answer. sent reports whether the
// node may have seen it.
func once(t *tunnel, r *http.Request, body []byte, limit int64) (_ *http.Response, sent bool, _ error) {
	if err := t.cc.Reserve(); err != nil {
		return nil, false, err
	}
	var wrote atomic.Bool
	ctx := httptrace.WithClientTrace(r.Context(), &httptrace.ClientTrace{WroteHeaders: func() { wrote.Store(true) }})
	out := r.Clone(ctx)
	out.Body, out.GetBody, out.ContentLength = io.NopCloser(bytes.NewReader(body)), nil, int64(len(body))
	res, err := t.cc.RoundTrip(out)
	if err != nil {
		return nil, wrote.Load(), err
	}
	if err := plainAnswer(res); err != nil {
		_ = res.Body.Close()
		return nil, true, err
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	_ = res.Body.Close()
	if err != nil {
		return nil, true, err
	}
	if int64(len(b)) > limit {
		return nil, true, &tooBig{}
	}
	res.Body = io.NopCloser(bytes.NewReader(b))
	return res, true, nil
}

type tooBig struct{}

func (*tooBig) Error() string { return "the answer is too large" }

func plainAnswer(res *http.Response) error {
	for _, h := range []string{"Content-Encoding", "Connect-Content-Encoding", "Grpc-Encoding"} {
		if v := res.Header.Get(h); v != "" && v != "identity" {
			return fmt.Errorf("the node sent a compressed answer (%s) nobody asked for", Clean(v, 32))
		}
	}
	return nil
}

func (c *client) stream(r *http.Request, limit int64) (*http.Response, error) {
	var t *tunnel
	for { // a connection without room is passed over before anything is sent
		next := c.s.pick(c.node, true, t)
		if next == nil {
			return nil, c.s.unreachable(c.node)
		}
		if next.cc.Reserve() == nil {
			t = next
			break
		}
		if t != nil {
			return nil, c.s.unreachable(c.node)
		}
		t = next
	}
	fail := func() error {
		return connect.NewError(connect.CodeUnknown, &Unknown{Node: c.s.Name(c.node), Call: path.Base(r.URL.Path)})
	}
	res, err := t.cc.RoundTrip(r)
	if err != nil {
		if ctxErr := r.Context().Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fail()
	}
	if err := plainAnswer(res); err != nil {
		_ = res.Body.Close()
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if k := res.Header.Get("Content-Type"); !strings.HasPrefix(k, "application/connect+") && !strings.HasPrefix(k, "application/grpc") { // an error page, not a stream
		res.Body = struct {
			io.Reader
			io.Closer
		}{io.LimitReader(res.Body, limit), res.Body}
		return res, nil
	}
	res.Body = &frames{ReadCloser: res.Body, limit: limit, lost: func(err error) error {
		if r.Context().Err() != nil || t.live() {
			return err // cancelled, or this stream's own end
		}
		return fail()
	}}
	return res, nil
}

// frames reads a stream's messages through, checking the length each one
// claims (a flag byte and four bytes of size, in Connect and gRPC alike) before
// anyone makes room for it.
type frames struct {
	io.ReadCloser
	limit int64
	lost  func(error) error
	head  [5]byte
	have  int
	left  int64
}

func (f *frames) Read(p []byte) (int, error) {
	n, err := f.ReadCloser.Read(p)
	for b := p[:n]; len(b) > 0; {
		if f.left > 0 {
			k := min(f.left, int64(len(b)))
			f.left -= k
			b = b[k:]
			continue
		}
		k := copy(f.head[f.have:], b)
		f.have += k
		b = b[k:]
		if f.have == len(f.head) {
			f.have, f.left = 0, int64(binary.BigEndian.Uint32(f.head[1:]))
			if f.left > f.limit || f.head[0]&1 != 0 {
				return 0, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("the node sent a message of %d MiB or a compressed one; cluster.call.max_mib allows %d MiB", f.left>>20, f.limit>>20))
			}
		}
	}
	if err != nil && !errors.Is(err, io.EOF) {
		err = f.lost(err)
	}
	return n, err
}

func (t *tunnel) update(ctx context.Context, version string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, err := t.pulse.Update(ctx, connect.NewRequest(&nodev1.UpdateRequest{Version: version}))
	return err
}

// connectMessage is an error's own words, without the code in front.
func connectMessage(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}
