package pgha

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/store"
)

// Talking to the members' Patroni and to the voters. Every request goes
// through the container backend into the container, like the console does, so
// it needs no port on a machine and works on every node.

const askTimeout = 5 * time.Second // one answer; a member that needs longer counts as silent

const failedCopies = 3 // so many in a row are no accident

// line is how to talk to the parts of one shape. What that takes from the
// store is read once, however many are asked.
type line struct {
	keys *keys
	dial Dial
}

func (m *Manager) line(ctx context.Context, g *Group, s *Shape) (*line, error) {
	k, err := m.open(ctx, m.Store, g, s)
	if err != nil {
		return nil, err
	}
	d, err := m.World.Lines(ctx, g.EnvironmentID, idsOf(slices.Concat(s.Members, s.Voters)))
	return &line{k, d}, err
}

func idsOf(ps []Part) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.ID
	}
	return out
}

// ask sends one request to a part of shape s.
func (m *Manager) ask(ctx context.Context, g *Group, s *Shape, p Part, port uint32, method, path string, body any) (int, []byte, error) {
	l, err := m.line(ctx, g, s)
	if err != nil {
		return 0, nil, err
	}
	return l.ask(ctx, p, port, method, path, body)
}

func (l *line) ask(ctx context.Context, p Part, port uint32, method, path string, body any) (int, []byte, error) {
	limit := askTimeout
	if method != http.MethodGet { // a switchover answers when it is over
		limit = 90 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	t := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return l.dial(ctx, p.ID, port)
	}}
	url := "http://" + host(p.Name) + path
	if port != beatPort {
		var err error
		if t.TLSClientConfig, err = l.keys.client(p.Name, time.Now()); err != nil {
			return 0, nil, err
		}
		url = "https://" + host(p.Name) + path
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := (&http.Client{Transport: t}).Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%s does not answer: %w", p.Name, err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	return res.StatusCode, b, err
}

// lagBytes is a number, or "unknown".
type lagBytes struct{ N *int64 }

func (l *lagBytes) UnmarshalJSON(b []byte) error {
	var n int64
	if json.Unmarshal(b, &n) == nil {
		l.N = &n
	}
	return nil
}

// clusterView is GET /cluster.
type clusterView struct {
	Members []struct {
		Name     string   `json:"name"`
		Role     string   `json:"role"`
		State    string   `json:"state"`
		Timeline int      `json:"timeline"`
		Lag      lagBytes `json:"lag"`
	} `json:"members"`
}

// memberView is GET /patroni.
type memberView struct {
	State    string `json:"state"`
	Role     string `json:"role"`
	Started  string `json:"postmaster_start_time"`
	Timeline int    `json:"timeline"`
	Failsafe bool   `json:"failsafe_mode_is_active"`
	Unlocked bool   `json:"cluster_unlocked"`
	DCSSeen  int64  `json:"dcs_last_seen"`
	Log      struct {
		Location int64 `json:"location"`          // of a primary
		Received int64 `json:"received_location"` // of a replica
		Replayed int64 `json:"replayed_location"`
	} `json:"xlog"`
}

// look asks every member and voter of a group how it is, all at once. It
// remembers the answer and never fails: silence is an answer too.
func (m *Manager) look(ctx context.Context, g *Group) *sight {
	l, err := m.line(ctx, g, &g.Shape)
	if err != nil && !errors.Is(err, store.ErrNotFound) { // Kild's own trouble says nothing about the group
		if ctx.Err() == nil {
			m.Logger.Warn("a group can't be asked how it is", "resource", g.ResourceID, "err", err)
		}
		return m.sight(g.ResourceID)
	}
	if err != nil { // its environment was deleted: nobody answers
		l = &line{&keys{}, func(context.Context, string, uint32) (net.Conn, error) { return nil, err }}
	}
	s := &sight{at: time.Now().UTC(), gen: g.Gen, members: map[string]*memberSight{}, voters: map[string]bool{}}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, p := range g.Members {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var v memberView
			if _, b, err := l.ask(ctx, p, restPort, http.MethodGet, "/patroni", nil); err != nil || json.Unmarshal(b, &v) != nil {
				return
			}
			x := &memberSight{state: v.State, role: v.Role, timeline: v.Timeline, log: max(v.Log.Location, v.Log.Received, v.Log.Replayed), replayed: v.Log.Replayed}
			for _, f := range []string{"2006-01-02 15:04:05.999999-07:00", "2006-01-02 15:04:05.999999-07"} {
				if at, err := time.Parse(f, v.Started); err == nil {
					x.started = at
				}
			}
			var c clusterView
			if code, b, err := l.ask(ctx, p, restPort, http.MethodGet, "/cluster", nil); err == nil && code == http.StatusOK {
				_ = json.Unmarshal(b, &c)
			}
			mu.Lock()
			defer mu.Unlock()
			s.members[p.ID] = x
			s.failsafe = s.failsafe || v.Failsafe
			if len(c.Members) > 0 && v.DCSSeen >= s.fresh { // the member that heard from the voters last knows best
				s.fresh, s.cluster = v.DCSSeen, c
			}
		}()
	}
	for _, p := range g.Voters {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, _, err := l.ask(ctx, p, beatPort, http.MethodGet, "/health", nil)
			mu.Lock()
			defer mu.Unlock()
			s.voters[p.ID] = err == nil && code == http.StatusOK
		}()
	}
	wg.Wait()
	if ctx.Err() != nil { // the server stops: that nobody answered says nothing
		return m.sight(g.ResourceID)
	}
	s.settle(g)
	m.mu.Lock()
	old := m.seen[g.ResourceID]
	if old != nil && old.gen != s.gen {
		old = nil
	}
	if s.primary == "" { // since when there is none
		s.since = s.at
		if old != nil && !old.since.IsZero() {
			s.since = old.since
		}
	}
	for id, x := range s.members { // and since when a replica has got nothing
		x.moved = s.at
		if x.follows() {
			delete(m.tries, "copied:"+id)
			continue
		}
		var y *memberSight
		if old != nil {
			y = old.members[id]
		}
		if y == nil {
			continue
		}
		if x.failed = y.failed; y.state == "creating replica" && x.state == "stopped" {
			x.failed++
		}
		if s.primary != "" && len(s.cluster.Members) > 0 && x.state != "creating replica" && x.replayed <= y.replayed { // without the voters nobody says who follows (failsafe)
			x.replayed, x.moved, x.inside, x.help = y.replayed, y.moved, y.inside, y.help
		}
		if x.failed >= failedCopies && x.help == "" {
			n := cmpName(g, id)
			x.help = fmt.Sprintf("%s has begun its copy of the data %d times and never finished. It goes on trying. Its log says why, a full disk or a broken connection to the primary, say: kild logs %s.", n, x.failed, n)
		}
	}
	m.seen[g.ResourceID] = s
	m.mu.Unlock()
	return s
}

func (m *Manager) sight(resID string) *sight {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.seen[resID]
}

// sight is what a group looked like at one moment.
type sight struct {
	at      time.Time
	gen     int
	members map[string]*memberSight // by resource; missing: it did not answer
	voters  map[string]bool
	cluster clusterView
	fresh   int64

	primary  string // the member that takes writes; "": none does
	hidden   string // the one that does, when only Kild can't reach it
	since    time.Time
	timeline int
	started  time.Time // when its Postgres started
	failsafe bool
}

type memberSight struct {
	state, role string
	cluster     string // its role in the group: leader, sync_standby, replica…
	timeline    int
	lag         *int64
	log         int64 // how far it has the log, by its own word; 0: unknown
	started     time.Time

	failed   int       // how many copies of the data ended early, one after the other
	replayed int64     // how far it has read the log
	moved    time.Time // when that last changed, or it followed
	inside   string    // what scriptMark said of one that can't be asked
	help     string    // why it stays like that, and what to do (unstick)
}

// settle puts the answers together. A primary is a member that is one by its
// own word and holds the lead by the voters'. While no voter answers, its own
// word has to do: Patroni stops a primary that may not go on.
func (s *sight) settle(g *Group) {
	for _, c := range s.cluster.Members {
		p := g.named(c.Name)
		if p == nil {
			continue
		}
		x := s.members[p.ID]
		if x == nil {
			continue
		}
		x.cluster = c.Role
		if c.Role != "leader" {
			x.lag = c.Lag.N
			if c.State != "" && x.state == "running" {
				x.state = c.State // streaming, or reading the archive
			}
		}
	}
	var alone []string
	for _, p := range g.Members {
		x := s.members[p.ID]
		if x == nil || !primaryRole(x.role) || x.state != "running" {
			continue
		}
		if x.cluster == "leader" {
			s.primary = p.ID
		}
		alone = append(alone, p.ID)
	}
	if s.primary == "" && len(alone) == 1 && s.failsafe {
		s.primary = alone[0]
	}
	if s.primary == "" && slices.ContainsFunc(g.Members, func(p Part) bool { x := s.members[p.ID]; return x != nil && x.state == "streaming" }) {
		for _, c := range s.cluster.Members { // somebody gets what the leader writes, though it does not answer
			if p := g.named(c.Name); p != nil && c.Role == "leader" && s.members[p.ID] == nil {
				s.hidden = p.ID
			}
		}
	}
	if x := s.members[s.primary]; x != nil {
		s.timeline, s.started = x.timeline, x.started
	}
}

func primaryRole(r string) bool { return r == "primary" || r == "master" }

// full says that every member has the data and gets what is new.
func (s *sight) full(g *Group) bool {
	return s != nil && s.gen == g.Gen && !slices.ContainsFunc(g.Members, func(p Part) bool { x := s.members[p.ID]; return x == nil || !x.follows() })
}

// configure sends the configuration all members share to one of them, which
// hands it to the voters.
func (m *Manager) configure(ctx context.Context, g *Group) error {
	d := dynamic(&g.Shape, tuning(m.Config, m.chainOf(ctx, g)))
	l, err := m.line(ctx, g, &g.Shape)
	if err != nil {
		return err
	}
	slots, _ := d["slots"].(obj)
	for _, n := range l.slots(ctx, g) {
		if _, keep := slots[n]; !keep {
			slots[n] = nil // null takes it out
		}
	}
	var last error
	for _, p := range g.Members {
		code, b, err := l.ask(ctx, p, restPort, http.MethodPatch, "/config", d)
		if err == nil && code == http.StatusOK {
			_, err := m.change(ctx, g.ResourceID, func(_ store.Tx, cur *Group) (bool, error) {
				if cur.Gen != g.Gen {
					return false, nil
				}
				cur.Sent = m.wanted(ctx, cur)
				return cur.Sent != g.Sent, nil
			})
			return err
		}
		if err == nil {
			err = fmt.Errorf("%s answered %d to the new configuration: %s", p.Name, code, short(string(b)))
		}
		last = err
	}
	return last
}

// slots are those the members were told to keep.
func (l *line) slots(ctx context.Context, g *Group) []string {
	for _, p := range g.Members {
		var c struct {
			Slots map[string]any `json:"slots"`
		}
		if code, b, err := l.ask(ctx, p, restPort, http.MethodGet, "/config", nil); err == nil && code == http.StatusOK && json.Unmarshal(b, &c) == nil {
			return sortedKeys(c.Slots)
		}
	}
	return nil
}

// wanted is a hash of the configuration the members should have.
func (m *Manager) wanted(ctx context.Context, g *Group) string {
	b, _ := json.Marshal(dynamic(&g.Shape, tuning(m.Config, m.chainOf(ctx, g))))
	return sum(b)
}

func short(s string) string {
	s = strings.TrimSpace(s)
	return s[:min(len(s), 300)]
}
