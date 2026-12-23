package microvm

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"connectrpc.com/connect"

	guestv1 "github.com/lu2000luk/kild/gen/kild/guest/v1"
	"github.com/lu2000luk/kild/plugins/container/container"
)

// machine is the Firecracker process of a VM.
type machine interface {
	Gone() <-chan struct{} // closed when it ended
	Kill()
	Grow(ctx context.Context, volume int) error // its disk file is longer now
	Resume(ctx context.Context) error           // after it was loaded or saved: until then it stands still
	Save(ctx context.Context, exit bool) error  // its memory and its disk, into its snapshot folder; exit: and it ends
	Console() []string                          // the last lines of the console
	Why() string                                // what the host knows about a sudden end; "": nothing
}

const (
	attemptTimeout = 500 * time.Millisecond // one try to reach a guest that boots
	attemptPause   = 10 * time.Millisecond
	sigkill        = 9
	crashCode      = 255 // the exit code of a VM that ended without one
	clockJump      = time.Second
)

// session drives one VM, from the guest's first answer to its end. One
// goroutine (loop) owns all of it; the others only read connections.
type session struct {
	v              *vmFile
	config         string // where v came from
	dir            runDir
	vm             machine
	net            *guestNet
	stdout, stderr io.Writer
	clock          func() (wall time.Time, mono time.Duration) // mono stands still while the host sleeps

	ctl      *guestConn
	in       chan incoming
	requests chan request
	redials  chan redial
	broken   bool               // ctl is, and a new one is on its way (redials)
	later    []*guestv1.ToGuest // what the new one is told first
	begun    time.Time

	prepared *guestv1.Prepared
	hello    *guestv1.Opened
	started  bool
	starting chan error // who waits for Started
	failed   error      // the guest refused or broke
	exited   *guestv1.Exited
	dead     string // why this side gave up on the guest
	killed   bool   // SIGKILL was asked for
	oomKills uint64
	missed   int  // pings without an answer
	heard    bool // since the last ping
	pings    uint64
	sizes    []int64 // of the volumes' files
	deadline <-chan time.Time
	lastWall time.Time
	lastMono time.Duration
	output   sync.WaitGroup

	// Around a snapshot (wake, save, claim).
	still    bool             // the VM or its workload stands still: it is told nothing but to go on
	held     bool             // it is ready, and waits for a claim or for being saved
	busy     bool             // with one of these; the next one has to wait
	saved    bool             // it ends because everything it was is saved
	asking   *guestv1.ToGuest // told again on each new connection until it is answered (ask)
	nudge    <-chan time.Time
	patience time.Duration
	limit    <-chan time.Time
	late     bool
	quiesced *guestv1.Quiesced
	warmed   *guestv1.WarmedUp
	renewed  bool
	saving   chan error
	saveErr  error
	outMu    sync.Mutex
	outStop  context.CancelFunc // cuts the connection that brings the output
}

type incoming struct {
	c   *guestConn
	m   *guestv1.FromGuest
	err error
}

type redial struct {
	c     *guestConn
	hello *guestv1.Opened
	err   error
}

type request struct {
	Op     string `json:"op"` // start | kill | state (an error unless the workload runs) | save | claim
	Signal int    `json:"signal,omitempty"`
	All    bool   `json:"all,omitempty"`
	Exit   bool   `json:"exit,omitempty"`    // save: the VM ends when it is saved
	Limit  int    `json:"limitMs,omitempty"` // save: who asked waits this long
	reply  chan error
}

type reply struct {
	Error string `json:"error,omitempty"`
}

func newSession(v *vmFile, dir runDir, vm machine, stdout, stderr io.Writer) *session {
	begun := time.Now()
	s := &session{v: v, dir: dir, vm: vm, stdout: stdout, stderr: stderr, begun: begun, in: make(chan incoming), requests: make(chan request), redials: make(chan redial), outStop: func() {},
		clock: func() (time.Time, time.Duration) { n := time.Now(); return n.Round(0), n.Sub(begun) }}
	for _, d := range v.Volumes {
		s.sizes = append(s.sizes, fileSize(d.Path))
	}
	return s
}

func fileSize(p string) int64 {
	st, err := os.Stat(p)
	if err != nil {
		return 0
	}
	return st.Size()
}

func ms(n int) time.Duration { return time.Duration(max(1, n)) * time.Millisecond }

// dial opens a control connection, trying until it works or limit is over.
func (s *session) dial(limit time.Duration) (*guestConn, *guestv1.Opened, error) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	for {
		actx, stop := context.WithTimeout(ctx, attemptTimeout)
		c, m, err := open(actx, s.dir.vsock(), &guestv1.Open{What: &guestv1.Open_Control{Control: &guestv1.Control{}}})
		stop()
		var ge guestError
		switch {
		case err == nil && m.GetOpened() == nil:
			_ = c.Close()
			return nil, nil, errSurprise
		case err == nil:
			return c, m.GetOpened(), nil
		case errors.As(err, &ge) && connect.CodeOf(err) != connect.CodeResourceExhausted: // it is there, and says no: another version. One that is only busy is asked again
			return nil, nil, err
		}
		select {
		case <-s.vm.Gone():
			return nil, nil, errGone
		case <-ctx.Done():
			return nil, nil, errSilent
		case <-time.After(attemptPause):
		}
	}
}

var (
	errGone   = errors.New("the VM ended")
	errSilent = errors.New("the guest did not answer")
)

// use makes c the control connection.
func (s *session) use(c *guestConn, hello *guestv1.Opened) {
	s.ctl, s.hello = c, hello
	go s.read(c)
}

func (s *session) read(c *guestConn) {
	for {
		m, err := c.recv()
		select {
		case s.in <- incoming{c, m, err}:
		case <-s.vm.Gone():
			return
		}
		if err != nil {
			return
		}
	}
}

func (s *session) tell(m *guestv1.ToGuest) error {
	if s.ctl == nil {
		return errGone
	}
	_ = s.ctl.SetWriteDeadline(time.Now().Add(ms(s.v.GraceMs))) // a guest that does not read must not stop this side
	err := s.ctl.send(m)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		_ = s.ctl.Close() // half a message is on it: read sees the end, and a new one is made
	}
	return err
}

// deliver tells the guest m, now or as soon as it can be reached again.
func (s *session) deliver(m *guestv1.ToGuest) {
	if s.broken || s.still || s.tell(m) != nil {
		s.later = append(s.later, m)
	}
}

func (s *session) deliverLater() {
	later := s.later
	s.later = nil
	for _, m := range later {
		s.deliver(m)
	}
}

// boot waits for the guest and hands it the workload, up to where it can start.
// One with saved memory goes on from there: the memory of a workload that ran
// already stands still until start, and that of a template is made this VM's own.
func (s *session) boot(net *guestNet) (*bootFile, error) {
	s.net = net
	l := s.v.Load
	if l == nil {
		ctl, hello, err := s.dial(ms(s.v.BootMs))
		if err != nil {
			return nil, s.explainBoot(err)
		}
		s.use(ctl, hello)
		b, err := s.prepare()
		if err == nil && s.v.Hold {
			err = s.runFirst(s.v.Warmup, s.v.WarmupMs, "warm-up")
		}
		return b, err
	}
	s.still = true
	if !l.Template {
		b := l.Boot
		return &b, nil
	}
	if err := s.wake(&guestv1.Renew{Template: true, MachineId: l.Machine, BootId: l.BootID}, 0); err != nil {
		return nil, s.explainBoot(err)
	}
	if s.v.Hold { // Claim does the rest
		b := l.Boot
		b.BootMs = time.Since(s.begun).Milliseconds()
		return &b, nil
	}
	return s.prepare()
}

// configured is the workload as the guest gets it.
func (s *session) configured() (*guestv1.Configure, error) {
	c, err := s.v.configure()
	if err != nil {
		return nil, fmt.Errorf("the VM's configuration is damaged: %w", err)
	}
	c.StopTimeoutMs = uint32(max(1, s.v.StopMs)) //nolint:gosec // bounded by the settings
	s.net.addTo(c)
	return c, nil
}

// prepare gives a guest that has no workload its workload, up to where it can start.
func (s *session) prepare() (*bootFile, error) {
	fail := func(err error) (*bootFile, error) { return nil, s.explainBoot(err) }
	c, err := s.configured()
	if err != nil {
		return nil, err
	}
	if err := s.tell(&guestv1.ToGuest{Msg: &guestv1.ToGuest_Configure{Configure: c}}); err != nil {
		return fail(err)
	}
	for i, f := range s.v.Files {
		for len(f) > 0 {
			n := min(len(f), chunkSize)
			if err := s.tell(&guestv1.ToGuest{Msg: &guestv1.ToGuest_FileData{FileData: &guestv1.FileData{Index: uint32(i), Data: f[:n]}}}); err != nil { //nolint:gosec // a slice index
				return fail(s.better(err))
			}
			f = f[n:]
		}
	}
	s.setClock()
	if err := s.tell(&guestv1.ToGuest{Msg: &guestv1.ToGuest_Prepare{Prepare: &guestv1.Prepare{}}}); err != nil {
		return fail(s.better(err))
	}
	s.deadline = time.After(ms(s.v.PrepareMs))
	s.loop(func() bool { return s.prepared != nil || s.failed != nil })
	s.deadline = nil
	if s.prepared == nil {
		if s.failed == nil {
			s.failed = errGone
		}
		return fail(s.failed)
	}
	p := s.prepared
	b := &bootFile{UID: p.Uid, GID: p.Gid, MemoryTotal: p.MemoryTotal, Kernel: printable(s.hello.GetKernel(), 100), Init: printable(s.hello.GetInitVersion(), 40), BootMs: time.Since(s.begun).Milliseconds()}
	for _, v := range p.Volumes {
		if int(v.Index) < len(s.v.Volumes) {
			b.Volumes = append(b.Volumes, bootVolume{Index: int(v.Index), Outcome: printable(v.Outcome, 20), Owner: printable(v.Owner, 30), Files: v.Files, Bytes: v.Bytes})
		}
	}
	return b, nil
}

// better prefers the reason the guest gave for hanging up over the broken pipe it left.
func (s *session) better(err error) error {
	select {
	case in := <-s.in:
		var ge guestError
		if errors.As(in.err, &ge) {
			return in.err
		}
	case <-time.After(attemptTimeout):
	case <-s.vm.Gone():
	}
	return err
}

// explainBoot says why a VM did not get to where the workload can start.
func (s *session) explainBoot(err error) error {
	var ge guestError
	if errors.As(err, &ge) {
		return ge // kild-init's own words: a missing user, a damaged volume, a wrong path
	}
	if !errors.Is(err, errGone) { // give a VM that is going down the moment it needs
		select {
		case <-s.vm.Gone():
			err = errGone
		case <-time.After(attemptPause):
		}
	}
	lines := s.vm.Console()
	what := fmt.Sprintf("the VM did not answer within %s (bootTimeoutMs in the c/microvm settings). A machine that is very busy, or that is a virtual machine itself, may need longer", ms(s.v.BootMs))
	switch why := s.vm.Why(); {
	case s.dead != "":
		what = s.dead
	case errors.Is(err, errGone) && why != "":
		what = why
	case errors.Is(err, errGone):
		what = "the VM ended while it booted: " + crash(lines)
	case !errors.Is(err, errSilent):
		what = "the connection to the VM broke while it booted: " + err.Error()
	}
	for _, l := range lines[max(0, len(lines)-s.v.CrashLines):] {
		_, _ = fmt.Fprintf(s.stderr, "vm console: %s\n", l)
	}
	return errors.New(what)
}

// fcLog is a line of Firecracker's own log. It lands anywhere in the guest's console, also in the middle of a line.
var fcLog = regexp.MustCompile(`\d{4}-\d\d-\d\dT[\d:.]+ \[[^\]\n]*\][^\n]*\n?`)

// panicLine is the kernel's last word. A space of it can get lost where Firecracker's log cut the line.
var panicLine = regexp.MustCompile(`Kernel ?panic ?- ?not ?syncing: ?(.*)`)

// crash finds the kernel's reason in the console's last lines.
func crash(lines []string) string {
	lines = strings.FieldsFunc(fcLog.ReplaceAllString(strings.Join(lines, "\n"), ""), func(r rune) bool { return r == '\n' })
	for _, l := range lines {
		if m := panicLine.FindStringSubmatch(l); m != nil {
			return "its kernel panicked (" + m[1] + ")"
		}
	}
	for _, l := range slices.Backward(lines) {
		if _, why, ok := strings.Cut(l, "kild-init: "); ok {
			return why
		}
	}
	if len(lines) == 0 {
		return "it said nothing on its console"
	}
	return "its last console line was: " + lines[len(lines)-1]
}

// loop answers whatever comes until done says so or the VM is gone.
func (s *session) loop(done func() bool) {
	ping, grow, clock := time.NewTicker(ms(s.v.PingMs)), time.NewTicker(ms(s.v.GrowMs)), time.NewTicker(ms(s.v.ClockMs))
	defer ping.Stop()
	defer grow.Stop()
	defer clock.Stop()
	for !done() {
		select {
		case <-s.vm.Gone():
			return
		case in := <-s.in:
			s.incoming(in)
		case r := <-s.redials:
			s.redialled(r)
		case r := <-s.requests:
			s.request(r)
		case <-ping.C:
			s.ping()
		case <-grow.C:
			s.grow()
		case <-clock.C:
			s.setClock()
		case <-s.nudge:
			s.poke()
		case <-s.limit:
			s.limit, s.late = nil, true
		case s.saveErr = <-s.saving:
			s.saving = nil
		case <-s.deadline:
			s.deadline = nil
			switch {
			case s.exited != nil || s.dead != "":
			case s.prepared == nil:
				s.dead = fmt.Sprintf("the VM did not get its volumes and files ready within %s (prepareTimeoutMs in the c/microvm settings) and was switched off. A volume that is filled with many files of the image at its first start may need longer", ms(s.v.PrepareMs))
			default:
				s.dead = fmt.Sprintf("the VM did not end within %s after it was asked to and was switched off. What its workload wrote in the last seconds and did not sync may be lost", s.v.end())
			}
			s.vm.Kill()
		}
	}
}

func (s *session) incoming(in incoming) {
	if in.c != s.ctl {
		return // from a connection that was replaced
	}
	s.heard = true
	if in.err != nil {
		s.lost(in.err)
		return
	}
	switch m := in.m.Msg.(type) {
	case *guestv1.FromGuest_Prepared:
		s.prepared = m.Prepared
	case *guestv1.FromGuest_Started:
		s.started = true
		s.answerStart(nil)
	case *guestv1.FromGuest_Exited:
		if s.exited == nil {
			s.exited = m.Exited
			s.deadline = time.After(ms(s.v.GraceMs))
		}
		_ = s.ctl.Close() // the guest waits for this before it turns itself off
	case *guestv1.FromGuest_OomKill:
		s.oomKills = m.OomKill.Count
	case *guestv1.FromGuest_Grown:
		s.grown(m.Grown)
	case *guestv1.FromGuest_WarmedUp:
		s.warmed = m.WarmedUp
	case *guestv1.FromGuest_Quiesced:
		s.quiesced = m.Quiesced
	case *guestv1.FromGuest_Renewed:
		s.renewed = true
	}
}

// lost: the control connection ended. Until the workload runs, the guest's own
// Failure is final. After that a connection is made again: the workload runs on
// without it, and so does the loop, which still takes a kill.
func (s *session) lost(err error) {
	var ge guestError
	switch {
	case s.exited != nil:
	case errors.As(err, &ge) && s.asking.GetQuiesce() != nil: // it was not stopped, so it goes on
		s.quiesced = &guestv1.Quiesced{Error: ge.msg}
		s.redial(ms(s.v.SilenceMs))
	case errors.As(err, &ge) && s.asking != nil: // it cannot go on as somebody of its own, so it does not go on
		s.failed = ge
		s.vm.Kill()
	case errors.As(err, &ge) && !s.started:
		s.failed = ge
		s.answerStart(ge)
		if s.prepared != nil { // a command that is not there, say: the VM has nothing more to do
			s.vm.Kill()
		}
	case s.prepared == nil && s.asking == nil && !s.held:
		s.failed = err
	default:
		s.redial(ms(s.v.SilenceMs))
	}
}

// redial makes a new control connection, behind the loop.
func (s *session) redial(limit time.Duration) {
	s.broken = true
	if s.ctl != nil {
		_ = s.ctl.Close() // or the guest would count it among its connections for good
	}
	go func() {
		c, hello, err := s.dial(limit)
		select {
		case s.redials <- redial{c, hello, err}:
		case <-s.vm.Gone():
			if c != nil {
				_ = c.Close()
			}
		}
	}()
}

func (s *session) redialled(r redial) {
	if r.err != nil {
		if !errors.Is(r.err, errGone) {
			s.giveUp()
		}
		return
	}
	s.use(r.c, r.hello)
	s.broken, s.missed, s.heard = false, 0, true
	if s.asking != nil {
		_ = s.tell(s.asking)
		return // the rest once it is answered
	}
	if s.starting != nil { // asked again: the guest answers it again
		_ = s.tell(startMsg)
	}
	s.deliverLater()
}

var startMsg = &guestv1.ToGuest{Msg: &guestv1.ToGuest_Start{Start: &guestv1.Start{}}}

func (s *session) giveUp() {
	s.dead = fmt.Sprintf("the VM's kernel did not answer for %s (guestTimeoutMs in the c/microvm settings) and the VM was switched off: %s", ms(s.v.SilenceMs), crash(s.vm.Console()))
	s.answerStart(errors.New(s.dead))
	s.vm.Kill()
}

func (s *session) answerStart(err error) {
	if s.starting != nil {
		s.starting <- err
		s.starting = nil
	}
}

// ping asks the guest whether it is there. A tick counts as missed only when
// nothing at all came since the last one, so a moment without an answer, or a
// moment in which this process itself did not run, ends nothing.
func (s *session) ping() {
	wall, mono := s.clock()
	if !s.lastWall.IsZero() {
		if jump := wall.Sub(s.lastWall) - (mono - s.lastMono); jump > clockJump || jump < -clockJump {
			s.setClock() // the host slept, or its clock was corrected
		}
	}
	s.lastWall, s.lastMono = wall, mono
	if s.exited != nil || s.broken || s.still || s.asking != nil { // these have limits of their own
		return
	}
	if s.heard {
		s.missed = 0
	} else if s.pings > 0 {
		s.missed++
	}
	s.heard = false
	if time.Duration(s.missed)*ms(s.v.PingMs) >= ms(s.v.SilenceMs) && s.dead == "" {
		s.giveUp()
		return
	}
	s.sendPing()
}

func (s *session) sendPing() {
	s.pings++
	_ = s.tell(&guestv1.ToGuest{Msg: &guestv1.ToGuest_Ping{Ping: &guestv1.Ping{Id: s.pings}}}) // a broken one shows in read
}

func (s *session) setClock() {
	if s.exited == nil && !s.still {
		wall, _ := s.clock()
		_ = s.tell(&guestv1.ToGuest{Msg: &guestv1.ToGuest_SetClock{SetClock: &guestv1.SetClock{UnixNs: wall.UnixNano()}}})
	}
}

// grow looks for volumes whose driver made their disk longer.
func (s *session) grow() {
	if s.exited != nil || s.prepared == nil || s.broken || s.still || s.asking != nil {
		return
	}
	for i, d := range s.v.Volumes {
		n := fileSize(d.Path)
		if n <= s.sizes[i] || d.ReadOnly {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), ms(s.v.GraceMs))
		err := s.vm.Grow(ctx, i)
		cancel()
		if err != nil {
			s.note("volume %s has a new size that the VM did not take: %v. It is tried again; a restart of the service takes it too", d.Name, err)
			continue
		}
		s.sizes[i] = n
		s.deliver(&guestv1.ToGuest{Msg: &guestv1.ToGuest_GrowVolume{GrowVolume: &guestv1.GrowVolume{Index: uint32(i)}}}) //nolint:gosec // a slice index
	}
}

func (s *session) grown(g *guestv1.Grown) {
	if int(g.Index) >= len(s.v.Volumes) {
		return
	}
	name := s.v.Volumes[g.Index].Name
	if g.Error != "" {
		s.note("volume %s: its disk is larger now and its filesystem did not grow: %s. A restart of the service tries again", name, printable(g.Error, 500))
		return
	}
	s.note("volume %s grew to %d MiB", name, g.SizeBytes>>20)
}

// note writes a line into the workload's log.
func (s *session) note(format string, a ...any) {
	_, _ = fmt.Fprintf(s.stderr, "kild: "+format+"\n", a...)
}

func (s *session) request(r request) {
	switch r.Op {
	case "start", "save", "claim":
		if s.busy {
			r.reply <- errBusy
			return
		}
		s.busy = true
		defer func() { s.busy = false }()
		switch r.Op {
		case "start":
			s.start(r.reply)
		case "claim":
			s.claim(r.reply)
		default:
			limit := ms(s.v.SaveMs)
			if r.Limit > 0 {
				limit = min(limit, ms(r.Limit))
			}
			r.reply <- s.save(r.Exit, limit)
		}
	case "kill":
		r.reply <- s.kill(r)
	case "state":
		if !s.started && !s.held || s.exited != nil {
			r.reply <- errNotRunning
			return
		}
		r.reply <- nil
	default:
		r.reply <- fmt.Errorf("the VM's monitor does not know %q", r.Op)
	}
}

func (s *session) kill(r request) error {
	if s.exited != nil {
		return errNotRunning
	}
	if s.held { // nothing of anybody's is in it
		s.killed = true
		s.vm.Kill()
		return nil
	}
	if r.Signal != sigkill {
		if !s.started {
			return nil // nothing to signal yet
		}
		s.deliver(&guestv1.ToGuest{Msg: &guestv1.ToGuest_Signal{Signal: &guestv1.Signal{Number: uint32(r.Signal), All: r.All}}}) //nolint:gosec // checked by the caller
		return nil
	}
	s.killed = true
	if !s.started || s.still { // one that stands still has written everything
		s.vm.Kill()
		return nil
	}
	// Not the VM: switching it off loses what its workload wrote and did not
	// sync, which a kill does not do to a container.
	if s.deadline == nil {
		s.deadline = time.After(s.v.end())
	}
	s.deliver(&guestv1.ToGuest{Msg: &guestv1.ToGuest_Signal{Signal: &guestv1.Signal{Number: sigkill, All: true}}})
	return nil // whether the guest heard it or not, the deadline ends it
}

// ask tells the guest something and serves the VM until done. A VM that was saved
// or loaded forgets its connections, one that was made a moment ago too, and
// neither side has to hear of it (virtio's transport reset). So the guest is
// asked on each new connection again, and one on which nothing comes back is
// given up soon. The guest does what it is asked twice only once.
func (s *session) ask(m *guestv1.ToGuest, limit time.Duration, done func() bool) error {
	s.asking, s.heard, s.late, s.patience = m, false, false, attemptTimeout
	s.nudge, s.limit = time.After(s.patience), time.After(limit)
	if !s.broken {
		_ = s.tell(m) // a broken connection shows in read, and the next one is told
		s.sendPing()
	}
	s.loop(func() bool { return done() || s.failed != nil || s.exited != nil || s.late })
	s.asking, s.nudge, s.limit, s.heard, s.missed = nil, nil, nil, true, 0
	switch {
	case done():
		if !s.broken {
			s.deliverLater()
		}
		return nil
	case s.failed != nil:
		return s.failed
	case s.exited != nil:
		return errNotRunning
	case s.late:
		return errSilent
	}
	return errGone
}

// poke gives up a connection on which nothing came since the last time.
func (s *session) poke() {
	switch {
	case s.broken: // a new one is on its way
	case s.heard:
		s.heard = false
		s.sendPing()
	default:
		_ = s.ctl.Close()
		s.patience *= 2 // a machine that is very slow gets through in the end
	}
	s.nudge = time.After(s.patience)
}

// runFirst runs a command in the guest before the workload.
func (s *session) runFirst(args []string, limitMs int, what string) error {
	if len(args) == 0 {
		return nil
	}
	s.warmed = nil
	err := s.ask(&guestv1.ToGuest{Msg: &guestv1.ToGuest_WarmUp{WarmUp: &guestv1.WarmUp{Args: args, TimeoutMs: uint32(max(1, limitMs))}}}, ms(limitMs)+ms(s.v.SilenceMs), func() bool { return s.warmed != nil }) //nolint:gosec // bounded by the settings
	if err != nil {
		return fmt.Errorf("run the %s: %w", what, err)
	}
	said := "It wrote nothing"
	if o := printable(s.warmed.Output, 1000); o != "" {
		said = "It wrote: " + o
	}
	switch cmd := printable(strings.Join(args, " "), 200); {
	case s.warmed.TimedOut:
		return fmt.Errorf("the %s `%s` did not end within %s and was stopped. %s", what, cmd, ms(limitMs), said)
	case s.warmed.Code != 0:
		return fmt.Errorf("the %s `%s` ended with exit code %d. %s", what, cmd, s.warmed.Code, said)
	}
	return nil
}

// wake lets a VM go on that was loaded or saved. Before anything in it does, it
// gets random numbers of its own and the time, and is told who it is.
func (s *session) wake(r *guestv1.Renew, hookMs int) error {
	ctx, cancel := context.WithTimeout(context.Background(), ms(s.v.GraceMs))
	err := s.vm.Resume(ctx)
	cancel()
	if err != nil {
		return fmt.Errorf("let the VM go on: %w", err)
	}
	s.redial(ms(s.v.BootMs))
	return s.renew(r, ms(s.v.BootMs)+ms(hookMs))
}

func (s *session) renew(r *guestv1.Renew, limit time.Duration) error {
	wall, _ := s.clock()
	r.Entropy, r.UnixNs = make([]byte, 64), wall.UnixNano()
	_, _ = rand.Read(r.Entropy) // never fails (crypto/rand)
	s.renewed = false
	if err := s.ask(&guestv1.ToGuest{Msg: &guestv1.ToGuest_Renew{Renew: r}}, limit, func() bool { return s.renewed }); err != nil {
		return err
	}
	s.still = false
	s.cutOutput()
	s.setClock() // what was sent above may be a moment old by now
	s.deliverLater()
	return nil
}

// cutOutput ends the connection that brings the output: it is from before the
// VM went on, and only this side still has it.
func (s *session) cutOutput() {
	s.outMu.Lock()
	defer s.outMu.Unlock()
	s.outStop()
}

func (s *session) start(reply chan error) {
	switch {
	case s.failed != nil:
		reply <- s.failed
	case s.starting != nil || s.started || s.held:
		reply <- errors.New("the VM cannot start its workload twice")
	case s.v.Hold:
		s.held = true
		reply <- nil
	case s.v.Load != nil && !s.v.Load.Template:
		reply <- s.goOn()
	default:
		if s.v.Load != nil {
			if err := s.runFirst(s.v.Hook, s.v.HookMs, "resume hook"); err != nil {
				s.failed = err
				s.vm.Kill()
				reply <- err
				return
			}
		}
		s.launch(reply)
	}
}

// launch starts the workload; reply hears of it.
func (s *session) launch(reply chan error) {
	s.showOutput()
	s.starting = reply
	if !s.broken {
		_ = s.tell(startMsg) // a broken connection shows in read, and the next one is told
	}
}

// goOn lets a workload go on from its saved memory.
func (s *session) goOn() error {
	c, err := s.configured()
	l := s.v.Load
	if err == nil && l.Mark != "" {
		if err = container.WriteDurable(l.Mark, nil); err != nil {
			err = fmt.Errorf("note that the snapshot is used: %w", err)
		}
	}
	if err == nil {
		err = s.wake(&guestv1.Renew{MachineId: l.Machine, BootId: l.BootID, Hostname: c.Hostname, Network: c.Network, Env: c.Env, Hook: s.v.Hook, HookTimeoutMs: uint32(max(1, s.v.HookMs))}, s.v.HookMs) //nolint:gosec // bounded by the settings
	}
	if err != nil {
		s.failed = s.explainBoot(err)
		s.vm.Kill()
		return s.failed
	}
	s.prepared, s.started = &guestv1.Prepared{}, true
	s.showOutput()
	return nil
}

// save writes the VM into its snapshot folder. exit: it ends then. Otherwise,
// and when it cannot be saved within limit, it goes on: whoever asked is not
// there any more after that, and would find a workload gone that it takes for running.
func (s *session) save(exit bool, limit time.Duration) error {
	if s.exited != nil || s.deadline != nil || !s.started && !s.held {
		return errNotRunning
	}
	end := time.Now().Add(limit)
	if err := s.quiesce(); err != nil {
		return err
	}
	tooLong := fmt.Errorf("the VM could not be saved within %s (saveTimeoutMs in the c/microvm settings, and sandbox.save_timeout for a sandbox). It needs about a second per GiB of memory on a fast disk", limit.Round(time.Millisecond))
	if time.Until(end) <= 0 { // its workload stands still, and the VM does not yet
		if err := s.renew(&guestv1.Renew{SameVm: true}, ms(s.v.GraceMs)); err != nil {
			s.dead = "the workload did not go on after it could not be saved, and its VM was switched off: " + err.Error()
			s.vm.Kill()
			return errors.Join(tooLong, errors.New(s.dead))
		}
		return tooLong
	}
	_ = s.ctl.Close() // the VM forgets it
	s.ctl, s.broken = nil, true
	ctx, cancel := context.WithDeadline(context.Background(), end)
	defer cancel()
	result := make(chan error, 1)
	s.saving = result
	go func() { result <- s.vm.Save(ctx, exit) }()
	s.loop(func() bool { return s.saving == nil })
	err := s.saveErr
	if s.saving != nil { // the VM is gone, as it should be with exit
		s.saving, err = nil, <-result
	}
	select {
	case <-s.vm.Gone():
		if err == nil && exit {
			s.saved = true
			return nil
		}
		return errors.Join(errors.New("the VM ended while it was being saved"), err)
	default:
	}
	if errors.Is(err, context.DeadlineExceeded) {
		err = fmt.Errorf("%w: %w", tooLong, err)
	}
	if werr := s.wake(&guestv1.Renew{SameVm: true}, 0); werr != nil {
		s.dead = "the VM did not go on after it was saved, and was switched off: " + werr.Error()
		s.vm.Kill()
		return errors.Join(err, errors.New(s.dead))
	}
	return err
}

// quiesce makes the workload stand still. When it cannot, the workload goes on.
func (s *session) quiesce() error {
	s.quiesced = nil
	err := s.ask(&guestv1.ToGuest{Msg: &guestv1.ToGuest_Quiesce{Quiesce: &guestv1.Quiesce{}}}, ms(s.v.SaveMs), func() bool { return s.quiesced != nil })
	switch {
	case errors.Is(err, errSilent):
		s.dead = fmt.Sprintf("the VM did not write its files to its disks within %s (saveTimeoutMs in the c/microvm settings) and was switched off: a disk of this machine does not answer", ms(s.v.SaveMs))
		s.vm.Kill()
		return errors.New(s.dead)
	case err != nil:
		return err
	case s.quiesced.Error != "":
		return errors.New(printable(s.quiesced.Error, 1000))
	}
	s.still = true
	return nil
}

// claim gives a VM that waits its workload: what is in the VM's file now.
func (s *session) claim(reply chan error) {
	if !s.held || s.failed != nil {
		reply <- errors.New("the VM does not wait for a workload")
		return
	}
	if err := s.take(); err != nil {
		s.failed = err
		s.vm.Kill()
		reply <- err
		return
	}
	s.launch(reply)
}

func (s *session) take() error {
	var v vmFile
	if err := readJSON(s.config, &v); err != nil {
		return err
	}
	s.held, s.begun = false, time.Now()
	s.v.Configure, s.v.Files, s.v.Hook, s.v.HookMs = v.Configure, v.Files, v.Hook, v.HookMs
	if s.prepared != nil { // it was made ready as the template it was meant to be
		if err := s.quiesce(); err != nil {
			return err
		}
		if err := s.renew(&guestv1.Renew{Template: true, MachineId: newID(), BootId: newUUID()}, ms(s.v.BootMs)); err != nil {
			return err
		}
		s.prepared = nil
	}
	b, err := s.prepare()
	if err != nil {
		return err
	}
	if err := writeJSON(s.dir.boot(), b); err != nil {
		return err
	}
	return s.runFirst(s.v.Hook, s.v.HookMs, "resume hook")
}

// errNotRunning is in runc's words: containerd's shim knows them.
var errNotRunning = errors.New("container not running")

var errBusy = errors.New("the VM is being saved or resumed right now. Ask again in a moment")

// showOutput starts to hand on what the workload writes.
func (s *session) showOutput() {
	s.output.Add(1)
	go s.copyOutput()
}

// copyOutput hands on what the workload writes. It reads no faster than it can
// write, so a workload that floods its log is slowed down, and nothing else is.
func (s *session) copyOutput() {
	defer s.output.Done()
	for {
		select {
		case <-s.vm.Gone():
			return
		default:
		}
		cut, stop := context.WithCancel(context.Background())
		s.outMu.Lock()
		s.outStop = stop
		s.outMu.Unlock()
		ctx, cancel := context.WithTimeout(cut, ms(s.v.SilenceMs))
		c, _, err := open(ctx, s.dir.vsock(), &guestv1.Open{What: &guestv1.Open_Output{Output: &guestv1.Output{}}})
		cancel()
		if err == nil {
			undo := closeOn(cut, c)
			err = copyFrames(c, s.stdout, s.stderr)
			undo()
			_ = c.Close()
		}
		stop()
		if err == nil {
			return
		}
		select {
		case <-s.vm.Gone():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func copyFrames(c *guestConn, stdout, stderr io.Writer) error {
	for {
		m, err := c.recv()
		if err != nil {
			return err
		}
		switch m := m.Msg.(type) {
		case *guestv1.FromGuest_Stdout:
			_, err = stdout.Write(m.Stdout)
		case *guestv1.FromGuest_Stderr:
			_, err = stderr.Write(m.Stderr)
		case *guestv1.FromGuest_End:
			return nil
		default:
			return errSurprise
		}
		if err != nil && !errors.Is(err, syscall.EPIPE) { // nobody logs any more: the workload runs on
			return err
		}
	}
}

// run serves the VM until it is gone and says how it ended.
func (s *session) run() endFile {
	s.loop(func() bool { return false })
	s.answerStart(errors.New("the VM ended: " + crash(s.vm.Console())))
	drained := make(chan struct{})
	go func() { s.output.Wait(); close(drained) }()
	select {
	case <-drained:
	case <-time.After(ms(s.v.StopMs)):
	}
	switch {
	case s.exited != nil:
		end := endFile{Code: int(s.exited.Code) & 0xff, OOM: s.exited.OomKilled}
		if e := printable(s.exited.Error, 1000); e != "" {
			end.Message = "the workload ended, but the VM could not put everything away: " + e
		}
		return end
	case s.dead != "":
		return endFile{Code: 128 + sigkill, Message: s.dead}
	case s.killed || s.saved:
		return endFile{Code: 128 + sigkill}
	case s.failed != nil:
		return endFile{Code: crashCode, Message: s.failed.Error()}
	}
	lines := s.vm.Console()
	msg := s.vm.Why()
	if msg == "" {
		msg = "the VM ended by itself: " + crash(lines)
	}
	for _, l := range lines[max(0, len(lines)-s.v.CrashLines):] {
		_, _ = fmt.Fprintf(s.stderr, "vm console: %s\n", l)
	}
	return endFile{Code: crashCode, OOM: s.oomKills > 0 && strings.Contains(msg, "Out of memory"), Message: msg}
}

// console keeps the end of what a guest wrote to its console, and hands the
// first left bytes of it to file (nil: to nobody).
type console struct {
	mu   sync.Mutex
	most int
	buf  []byte
	file io.Writer
	left int
}

func (c *console) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.buf = append(c.buf, p[max(0, len(p)-c.most):]...)
	if len(c.buf) > 2*c.most { // moved seldom, so a flood costs a copy per most bytes and not per write
		c.buf = append(c.buf[:0], c.buf[len(c.buf)-c.most:]...)
	}
	if c.file != nil {
		n := min(len(p), c.left)
		c.left -= n
		if _, err := c.file.Write(p[:n]); err != nil { // the disk is full, say: the VM runs on without it
			c.file = nil
		} else if c.left == 0 {
			_, _ = io.WriteString(c.file, "\n[the file is full: consoleFileMiB in the c/microvm settings]\n")
			c.file = nil
		}
	}
	return len(p), nil
}

func (c *console) lines() []string {
	c.mu.Lock()
	text := string(c.buf[max(0, len(c.buf)-c.most):])
	c.mu.Unlock()
	var out []string
	for _, l := range strings.Split(text, "\n") {
		if l = printable(l, 500); l != "" {
			out = append(out, l)
		}
	}
	return out
}
