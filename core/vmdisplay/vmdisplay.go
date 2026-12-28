// Package vmdisplay lets one person at a time look at the screen of a virtual
// machine and use its keyboard and mouse (D396).
//
// A viewer first opens a display (Open), which answers with an id or says who
// is looking already. Then it connects a WebSocket for each channel of SPICE,
// the protocol of the screen: first the main one, then picture, keyboard with
// mouse, and pointer. Kild passes their bytes on without reading them, but for
// the first message of each, which says what channel it is for: USB devices,
// smart cards, sound, the microphone and shared folders are refused.
//
// A display ends with its main connection. Who looks is asked again and again
// (Allowed), and somebody else can take over.
package vmdisplay

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/terminal"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/sdk/go/portfwd"
)

const group = "Virtual machines"

func opts(title, about string, more ...config.Option) []config.Option {
	return append([]config.Option{config.GroupOf(group), config.Desc(title, about), config.IsAdvanced()}, more...)
}

var (
	setCheck = config.NewDuration("vm.display.check_interval", 10*time.Second, opts("Display access check",
		"How often it is checked that whoever looks at the screen of a virtual machine still may. Somebody who lost access is disconnected.", config.UnitOf("ms"), config.Range(100, 3_600_000))...)
	setJoin = config.NewDuration("vm.display.join_timeout", 10*time.Second, opts("Display connection timeout",
		"How long a display that was opened waits for its viewer, and a connection for its first message.", config.UnitOf("ms"), config.Range(1000, 120_000))...)
	setOpen = config.NewDuration("vm.display.open_timeout", 30*time.Second, opts("Display start timeout",
		"How long the machine's server may take to connect a screen.", config.UnitOf("ms"), config.Range(1000, 600_000))...)
	setWrite = config.NewDuration("vm.display.write_timeout", 15*time.Second, opts("Display write timeout",
		"A viewer that takes longer than this to accept a piece of the picture is disconnected.", config.UnitOf("ms"), config.Range(1000, 600_000))...)
	setRead = config.NewInt("vm.display.read_limit", 64<<10, opts("Display message limit",
		"Largest message a viewer may send: keys and mouse are a few bytes. Bigger ones close the connection.", config.UnitOf("bytes"), config.Range(4<<10, 16<<20))...)
)

// Why a display ended: the reason in the close message of its connections.
const (
	TakenOver = "taken_over" // followed by ":" and who did
	NoAccess  = "no_access"
	Off       = "terminal_off" // terminal.enabled
	TimeUp    = "time_up"      // terminal.max_duration
	Stopping  = "restarting"   // the Kild server
	Unknown   = "unknown"      // no such display, or it ended before
	Closed    = "closed"       // the machine went off, or the viewer left
	NoAnswer  = "no_answer"    // the machine hung up before it said anything
	Slow      = "too_slow"
	NotOne    = "bad_channel"
	Failed    = "failed"
)

// closeCode is the WebSocket close code of a display that Kild ended.
const closeCode = websocket.StatusCode(4000)

// The channels of SPICE that are passed on.
const channelMain = 1

var channels = map[byte]string{channelMain: "main", 2: "display", 3: "inputs", 4: "cursor"}

// Stream is a connection to the machine's screen.
type Stream = portfwd.Stream

// Dial opens one; reset ends it at once.
type Dial func(ctx context.Context) (st *Stream, reset func(), err error)

// Display is one person looking at one machine.
type Display struct {
	ID, ResourceID, Name, EnvironmentID, ProjectID string
	Chain                                          config.Chain
	Who                                            *auth.Principal
	Started                                        time.Time
	Ctx                                            context.Context // of whoever opened it, for the audit log
	Dial                                           Dial

	mu     sync.Mutex
	first  *line           // the main connection to the machine, made by Open
	life   context.Context // ends with the display, and its lines to the machine with that
	cut    context.CancelFunc
	conns  map[byte]*websocket.Conn
	ended  string
	expiry *time.Timer
}

type line struct {
	st    *Stream
	reset func()
}

// Options is what the manager needs of the server.
type Options struct {
	Config *config.Resolver
	Logger *slog.Logger
	// Allowed is "" while d.Who may still look, else NoAccess or Off.
	Allowed func(ctx context.Context, d *Display) string
	// Happened is told of "opened" and "closed" (with why), for the audit log.
	Happened func(d *Display, what, why string)
}

// Manager keeps the displays that are open, by machine.
type Manager struct {
	o      Options
	mu     sync.Mutex
	open   map[string]*Display // by resource
	closed bool
}

func New(o Options) *Manager { return &Manager{o: o, open: map[string]*Display{}} }

func problem(status int, code, title, detail string) *terminal.Problem {
	return &terminal.Problem{Status: status, Code: code, Title: title, Detail: detail}
}

// InUse says that somebody looks already.
const InUse = "display_in_use"

// free is nil when d may take the machine's screen. m.mu is held.
func (m *Manager) free(d *Display, takeOver bool, resume string) error {
	cur := m.open[d.ResourceID]
	switch {
	case m.closed:
		return problem(503, Stopping, "Kild is restarting", "Try again in a moment. The machine runs on.")
	case cur == nil || takeOver || cur.ID == resume && cur.Who.User.ID == d.Who.User.ID:
		return nil
	case cur.Who.User.ID == d.Who.User.ID:
		return problem(409, InUse, "Open in another window", "You have the screen of "+d.Name+" open somewhere else, and it goes to one window at a time. Take over to continue here; the other one is disconnected.")
	}
	return problem(409, InUse, nameOf(cur.Who)+" is using this screen", "A screen goes to one person at a time, because everyone would move the same mouse. Take over to continue here; "+nameOf(cur.Who)+" is disconnected and told that it was you.")
}

func nameOf(p *auth.Principal) string {
	if p.User.Name != "" {
		return p.User.Name
	}
	return p.User.Email
}

// Open connects to the machine and gives d its screen. When somebody has it
// already, that is a *terminal.Problem with InUse, unless takeOver, or the
// same person continues a display whose connection broke (resume).
func (m *Manager) Open(ctx context.Context, d *Display, takeOver bool, resume string) error {
	m.mu.Lock()
	err := m.free(d, takeOver, resume)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	dctx, cancel := context.WithTimeout(ctx, setOpen.Get(m.o.Config, config.Instance))
	defer cancel()
	st, reset, err := d.Dial(dctx) // before the other one is sent away
	if dctx.Err() != nil && ctx.Err() == nil {
		if err == nil {
			reset()
		}
		return problem(504, "display_timeout", "The screen did not open in time", "The machine's server took longer than vm.display.open_timeout to connect it. Try again. If it stays, look at the console, and at the server's load.")
	}
	if err != nil {
		return err
	}
	d.life, d.cut = context.WithCancel(context.Background())
	d.ID, d.first, d.conns, d.Started = domain.NewID("dsp"), &line{st, reset}, map[byte]*websocket.Conn{}, time.Now()
	m.mu.Lock()
	if err := m.free(d, takeOver, resume); err != nil {
		m.mu.Unlock()
		d.cut()
		reset()
		return err
	}
	before := m.open[d.ResourceID]
	m.open[d.ResourceID] = d
	d.expiry = time.AfterFunc(setJoin.Get(m.o.Config, config.Instance), func() { m.end(d, Closed) })
	m.mu.Unlock()
	if before != nil {
		why := TakenOver + ":" + nameOf(d.Who)
		if before.Who.User.ID == d.Who.User.ID {
			why = TakenOver
		}
		m.end(before, why)
	}
	m.o.Happened(d, "opened", "")
	return nil
}

func (m *Manager) find(resourceID, id string) *Display {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d := m.open[resourceID]; d != nil && d.ID == id {
		return d
	}
	return nil
}

// end closes a display and its connections, once.
func (m *Manager) end(d *Display, why string) {
	m.mu.Lock()
	if m.open[d.ResourceID] == d {
		delete(m.open, d.ResourceID)
	}
	m.mu.Unlock()
	d.mu.Lock()
	if d.ended != "" {
		d.mu.Unlock()
		return
	}
	d.ended = why
	d.expiry.Stop()
	if d.first != nil {
		d.first.reset()
		d.first = nil
	}
	conns := d.conns
	d.conns = nil
	d.mu.Unlock()
	d.cut() // at once: a viewer that does not hang up must not go on typing
	for _, c := range conns {
		go hangUp(c, why) // waits for the other side
	}
	m.o.Happened(d, "closed", why)
}

// hangUp closes a connection with a reason, which has room for 123 bytes.
func hangUp(c *websocket.Conn, why string) {
	for len(why) > 120 {
		_, n := utf8.DecodeLastRuneInString(why)
		why = why[:len(why)-n]
	}
	_ = c.Close(closeCode, why)
}

// linkSize is the part of a connection's first message that Kild reads: "REDQ",
// two version numbers and a size (4 bytes each), then the id of the main
// connection (4), the channel's type and its number.
const linkSize = 22

func channelOf(b []byte) (byte, error) {
	if string(b[:4]) != "REDQ" {
		return 0, errors.New("it does not speak SPICE")
	}
	kind := b[20]
	if channels[kind] == "" || b[21] != 0 {
		return 0, fmt.Errorf("channel %d.%d is not passed on", kind, b[21])
	}
	if (kind == channelMain) != (binary.LittleEndian.Uint32(b[16:20]) == 0) {
		return 0, errors.New("the main channel comes first, and the others name it")
	}
	return kind, nil
}

// join is the place of a channel's connection in d, and the line to the machine
// that Open made, for the main one.
func (d *Display) join(kind byte, c *websocket.Conn) (*line, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ended != "" || d.conns[kind] != nil || kind != channelMain && d.conns[channelMain] == nil {
		return nil, false
	}
	l := d.first
	if kind == channelMain {
		if l == nil {
			return nil, false
		}
		d.first = nil
		d.expiry.Stop()
	}
	d.conns[kind] = c
	return l, true
}

// Serve is the WebSocket of one channel. who has to be the person who opened the display.
func (m *Manager) Serve(w http.ResponseWriter, r *http.Request, origins []string, resourceID, id string, who *auth.Principal) {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: origins})
	if err != nil {
		return // Accept answered
	}
	defer func() { _ = c.CloseNow() }()
	d := m.find(resourceID, id)
	if d == nil || who == nil || who.User.ID != d.Who.User.ID {
		hangUp(c, Unknown)
		return
	}
	c.SetReadLimit(int64(setRead.Get(m.o.Config, config.Instance)))
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	var first []byte
	hello, stop := context.WithTimeout(ctx, setJoin.Get(m.o.Config, config.Instance))
	for len(first) < linkSize && err == nil {
		var p []byte
		_, p, err = c.Read(hello)
		first = append(first, p...)
	}
	stop()
	if err != nil {
		return
	}
	kind, err := channelOf(first)
	if err != nil {
		m.o.Logger.Warn("refused a connection to a screen", "vm", resourceID, "err", err)
		hangUp(c, NotOne)
		return
	}
	l, ok := d.join(kind, c)
	if !ok {
		hangUp(c, Unknown)
		return
	}
	defer func() {
		d.mu.Lock()
		if d.conns[kind] == c {
			delete(d.conns, kind)
		}
		d.mu.Unlock()
	}()
	why := Closed
	if kind == channelMain {
		defer func() { m.end(d, why) }()
	} else {
		l = &line{}
		dctx, dcancel := context.WithTimeout(ctx, setOpen.Get(m.o.Config, config.Instance))
		l.st, l.reset, err = d.Dial(dctx)
		dcancel()
		if err != nil {
			m.o.Logger.Warn("connect to a screen", "vm", resourceID, "channel", channels[kind], "err", err)
			hangUp(c, Failed)
			return
		}
	}
	defer l.reset()
	defer context.AfterFunc(d.life, l.reset)()
	why = m.pass(ctx, cancel, c, l, first)
	d.mu.Lock()
	if d.ended != "" {
		why = d.ended
	}
	d.mu.Unlock()
	hangUp(c, why)
}

// pass copies both ways until one side ends. Each direction holds one message:
// a side that does not read stops the other one from being read.
func (m *Manager) pass(ctx context.Context, cancel context.CancelFunc, c *websocket.Conn, l *line, first []byte) string {
	stop := context.AfterFunc(ctx, l.reset)
	defer stop()
	send := func(p []byte) error {
		return l.st.Send(&containerv1.PortForwardRequest{Msg: &containerv1.PortForwardRequest_Data{Data: p}})
	}
	go func() {
		defer cancel()
		for p := first; ; {
			err := send(p)
			if err == nil {
				_, p, err = c.Read(ctx)
			}
			if err != nil {
				return
			}
		}
	}()
	for heard := false; ; heard = true {
		msg, err := l.st.Receive()
		if err != nil && !heard && ctx.Err() == nil {
			return NoAnswer
		}
		if err != nil {
			return Closed
		}
		wctx, done := context.WithTimeout(ctx, setWrite.Get(m.o.Config, config.Instance))
		err = c.Write(wctx, websocket.MessageBinary, msg.GetData())
		late := errors.Is(wctx.Err(), context.DeadlineExceeded)
		done()
		if late {
			return Slow
		}
		if err != nil {
			return Closed
		}
	}
}

// Run checks again and again that whoever looks still may, until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(setCheck.Get(m.o.Config, config.Instance)):
		}
		m.Check(ctx)
	}
}

// Check ends the displays of people who may not look any more, and of those
// whose connection broke without a word.
func (m *Manager) Check(ctx context.Context) {
	m.mu.Lock()
	all := make([]*Display, 0, len(m.open))
	for _, d := range m.open {
		all = append(all, d)
	}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, d := range all {
		wg.Go(func() {
			if why := m.o.Allowed(ctx, d); why != "" {
				m.end(d, why)
				return
			}
			go func() { // a slow one must not hold up the next check of the others
				if !m.alive(ctx, d) {
					m.end(d, Closed)
				}
			}()
		})
	}
	wg.Wait()
}

// alive is false when the viewer does not answer: its network is gone, and the
// screen would stay taken.
func (m *Manager) alive(ctx context.Context, d *Display) bool {
	d.mu.Lock()
	c := d.conns[channelMain]
	d.mu.Unlock()
	if c == nil {
		return true // not joined yet: expiry looks after that
	}
	ctx, cancel := context.WithTimeout(ctx, setWrite.Get(m.o.Config, config.Instance))
	defer cancel()
	return c.Ping(ctx) == nil || context.Cause(ctx) == context.Canceled
}

// Close ends every display: the server stops.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	all := make([]*Display, 0, len(m.open))
	for _, d := range m.open {
		all = append(all, d)
	}
	m.mu.Unlock()
	for _, d := range all {
		m.end(d, Stopping)
	}
}
