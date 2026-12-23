package microvm

import (
	"context"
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
)

// machine is the Firecracker process of a VM.
type machine interface {
	Gone() <-chan struct{} // closed when it ended
	Kill()
	Grow(ctx context.Context, volume int) error // its disk file is longer now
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
	dir            runDir
	vm             machine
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
	Op     string `json:"op"` // start | kill | state (an error unless the workload runs)
	Signal int    `json:"signal,omitempty"`
	All    bool   `json:"all,omitempty"`
	reply  chan error
}

type reply struct {
	Error string `json:"error,omitempty"`
}

func newSession(v *vmFile, dir runDir, vm machine, stdout, stderr io.Writer) *session {
	begun := time.Now()
	s := &session{v: v, dir: dir, vm: vm, stdout: stdout, stderr: stderr, begun: begun, in: make(chan incoming), requests: make(chan request), redials: make(chan redial),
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
	_ = s.ctl.SetWriteDeadline(time.Now().Add(ms(s.v.GraceMs))) // a guest that does not read must not stop this side
	err := s.ctl.send(m)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		_ = s.ctl.Close() // half a message is on it: read sees the end, and a new one is made
	}
	return err
}

// deliver tells the guest m, now or as soon as it can be reached again.
func (s *session) deliver(m *guestv1.ToGuest) {
	if s.broken || s.tell(m) != nil {
		s.later = append(s.later, m)
	}
}

// boot waits for the guest and hands it the workload, up to where it can start.
func (s *session) boot(net *guestNet) (*bootFile, error) {
	fail := func(err error) (*bootFile, error) { return nil, s.explainBoot(err) }
	ctl, hello, err := s.dial(ms(s.v.BootMs))
	if err != nil {
		return fail(err)
	}
	s.use(ctl, hello)
	c, err := s.v.configure()
	if err != nil {
		return nil, fmt.Errorf("the VM's configuration is damaged: %w", err)
	}
	c.StopTimeoutMs = uint32(max(1, s.v.StopMs)) //nolint:gosec // bounded by the settings
	net.addTo(c)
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
	s.output.Add(1)
	go s.copyOutput()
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
	}
}

// lost: the control connection ended. Until the workload runs, the guest's own
// Failure is final. After that a connection is made again: the workload runs on
// without it, and so does the loop, which still takes a kill.
func (s *session) lost(err error) {
	var ge guestError
	switch {
	case s.exited != nil:
	case errors.As(err, &ge) && !s.started:
		s.failed = ge
		s.answerStart(ge)
		if s.prepared != nil { // a command that is not there, say: the VM has nothing more to do
			s.vm.Kill()
		}
	case s.prepared == nil:
		s.failed = err
	default:
		s.broken = true
		_ = s.ctl.Close() // or the guest would count it among its connections for good
		go func() {
			c, hello, err := s.dial(ms(s.v.SilenceMs))
			select {
			case s.redials <- redial{c, hello, err}:
			case <-s.vm.Gone():
				if c != nil {
					_ = c.Close()
				}
			}
		}()
	}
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
	if s.starting != nil { // asked again: the guest answers it again
		_ = s.tell(startMsg)
	}
	later := s.later
	s.later = nil
	for _, m := range later {
		s.deliver(m)
	}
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
	if s.exited != nil || s.broken { // a broken connection has a limit of its own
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
	s.pings++
	_ = s.tell(&guestv1.ToGuest{Msg: &guestv1.ToGuest_Ping{Ping: &guestv1.Ping{Id: s.pings}}}) // a broken one shows in read
}

func (s *session) setClock() {
	if s.exited == nil {
		wall, _ := s.clock()
		_ = s.tell(&guestv1.ToGuest{Msg: &guestv1.ToGuest_SetClock{SetClock: &guestv1.SetClock{UnixNs: wall.UnixNano()}}})
	}
}

// grow looks for volumes whose driver made their disk longer.
func (s *session) grow() {
	if s.exited != nil || s.prepared == nil || s.broken {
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
	case "start":
		if s.failed != nil {
			r.reply <- s.failed
			return
		}
		if s.starting != nil || s.started {
			r.reply <- errors.New("the VM cannot start its workload twice")
			return
		}
		s.starting = r.reply
		if !s.broken {
			_ = s.tell(startMsg) // a broken connection shows in read, and the next one is told
		}
	case "kill":
		r.reply <- s.kill(r)
	case "state":
		if !s.started || s.exited != nil {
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
	if r.Signal != sigkill {
		if !s.started {
			return nil // nothing to signal yet
		}
		s.deliver(&guestv1.ToGuest{Msg: &guestv1.ToGuest_Signal{Signal: &guestv1.Signal{Number: uint32(r.Signal), All: r.All}}}) //nolint:gosec // checked by the caller
		return nil
	}
	s.killed = true
	if !s.started {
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

// errNotRunning is in runc's words: containerd's shim knows them.
var errNotRunning = errors.New("container not running")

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
		ctx, cancel := context.WithTimeout(context.Background(), ms(s.v.SilenceMs))
		c, _, err := open(ctx, s.dir.vsock(), &guestv1.Open{What: &guestv1.Open_Output{Output: &guestv1.Output{}}})
		cancel()
		if err == nil {
			err = copyFrames(c, s.stdout, s.stderr)
			_ = c.Close()
			if err == nil {
				return
			}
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
	case s.killed:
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
