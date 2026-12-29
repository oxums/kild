// Package terminal is the web terminal (docs/06-networking.md "SSH gateway
// and web terminal", D45): shell sessions in a service's running container,
// carried over one WebSocket per terminal, that survive a dropped connection.
//
// A session owns the backend's Exec stream. Its output goes into a replay
// buffer (terminal.replay_bytes) with an absolute byte offset; a client
// attaches from the offset it already has, so a reconnect or a reloaded tab
// picks up where it was. One client is attached at a time; a newer one takes
// over. Sessions end when the shell exits, after terminal.idle_timeout
// without input, terminal.reconnect_grace without a client, or
// terminal.max_duration.
//
// Wire protocol of GET /v1/resources/{id}/shell (documented in the API):
//   - binary frames are terminal bytes: input from the client, output from the server;
//   - text frames are JSON control messages: the client sends
//     {"type":"resize","cols":120,"rows":32}, {"type":"ping"} and
//     {"type":"close"}; the server sends "session", "exit", "error",
//     "detached" and "pong" (see ServerMsg).
package terminal

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

var (
	// SetEnabled turns shells off for a scope (e.g. production).
	SetEnabled = config.NewBool("terminal.enabled", true,
		config.Desc("Shell access", "Allow the web terminal, `kild shell` and SSH shells and commands in this scope's services. Turn off to keep everyone out of running containers (e.g. production); the file browser has its own switch."),
		config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment))
	setShells = config.NewString("terminal.shells", "/bin/bash,/bin/ash,/bin/sh",
		config.Desc("Fallback shells", "Comma-separated programs a new session tries in order after the image's own shell (its user's login shell, then $SHELL; see terminal.shell); the first one the image has wins. Images without any shell need a debug container (not yet supported)."),
		config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment), config.IsAdvanced())
	setTerm = config.NewString("terminal.term", "xterm-256color",
		config.Desc("TERM", "The TERM variable sessions get. The web terminal (wterm) speaks xterm-256color."), config.IsAdvanced())
	setIdle = config.NewDuration("terminal.idle_timeout", 30*time.Minute,
		config.Desc("Idle timeout", "A session with no input for this long ends (its shell is killed). 0: never."),
		config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment))
	setGrace = config.NewDuration("terminal.reconnect_grace", 2*time.Minute,
		config.Desc("Reconnect grace", "How long a session keeps running with no client attached, so a dropped connection or a reloaded tab can pick it up again."))
	setMaxDuration = config.NewDuration("terminal.max_duration", 12*time.Hour,
		config.Desc("Longest session", "Sessions end after this long, active or not. 0: no limit."),
		config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment))
	setMaxPerUser = config.NewInt("terminal.max_sessions_per_user", 8,
		config.Desc("Sessions per person", "Open shell sessions one person may have at once, across all services."), config.Range(1, 1000))
	setReplay = config.NewInt("terminal.replay_bytes", 256<<10,
		config.Desc("Replay buffer", "Recent output each session keeps for a reconnecting client. Older output is skipped (the client is told)."),
		config.UnitOf("bytes"), config.Range(4<<10, 64<<20), config.IsAdvanced())
	setFilterOSC = config.NewBool("terminal.filter_osc", true,
		config.Desc("Filter clipboard and link sequences", "Drop OSC 52 (write the browser's clipboard) and OSC 8 (hyperlinks) from shell output, so a program in the container cannot reach outside the terminal."),
		config.IsAdvanced())
	setProbe = config.NewDuration("terminal.shell_probe", 5*time.Second,
		config.Desc("Shell probe", "Before a session opens, each shell in terminal.shells is tried with `-c 'exit 0'`; this is how long that check may take before the shell counts as present."),
		config.IsAdvanced())
	setReap = config.NewDuration("terminal.reap_interval", 5*time.Second,
		config.Desc("Session check interval", "How often idle, detached and expired sessions are looked for."), config.IsAdvanced(), config.NeedsRestart())
)

// Session is one shell in one replica.
type Session struct {
	ID           string
	Owner        string // user id; "guest:<id>" for a guest (core/termshare). Guarded by mu: a hand-over changes it.
	OwnerName    string
	EnvID        string
	ProjectID    string
	ResourceID   string
	ResourceName string
	Replica      int
	Handle       string
	Shell        string
	Source       string // web, cli
	Started      time.Time
	// AuditCtx carries who opened it (address, user agent) for the audit entries.
	AuditCtx context.Context

	m      *Manager
	chain  config.Chain
	stream *connect.BidiStreamForClient[containerv1.ExecRequest, containerv1.ExecResponse]
	cancel context.CancelFunc
	gone   chan struct{} // closed after done, once the shell is gone from the container too
	// sending holds one token while a message is on its way to the shell. That can be for ever:
	// a program that does not read what is typed keeps the stream full.
	sending chan struct{}

	mu         sync.Mutex
	buf        []byte // the newest replay bytes
	end        int64  // bytes written since the start; buf holds [end-len(buf), end)
	notify     chan struct{}
	attached   *attachment
	detachedAt time.Time
	lastInput  time.Time
	done       chan struct{}
	exitCode   int32
	reason     string // why it ended: exited, idle, detached, max_duration, closed, error
	by         string // guests: who of the team ended it
	byCtx      context.Context
	filter     oscFilter
	strict     *guestFilter // guests: an allow list instead of filter
	until      time.Time    // guests: when the session ends whatever happens
	untilTimer *time.Timer
	hooks      *GuestHooks
}

// GuestHooks tie a guest's session to the share it came from (core/termshare).
// They are called outside the session's locks.
type GuestHooks struct {
	// Changed: a client attached or left.
	Changed func()
	// Ended is called once: the shell is gone, or somebody took it over ("claimed").
	// ctx is of who did it (by), or of who opened the session when nobody did.
	Ended func(ctx context.Context, reason, by string, code int32)
	// Explain may replace the reason of a shell that ended by itself, before anybody hears it.
	Explain func(reason string, code int32) string
	// Describe says a reason in words, for the guest.
	Describe func(reason, by string) (title, detail string)
	// Warn is how long before the end the guest is warned.
	Warn time.Duration
}

type attachment struct {
	kick chan kicked
}

// kicked is why a client lost its session to another one.
type kicked struct {
	reason, by, title, detail string
}

// Manager keeps the open sessions.
type Manager struct {
	cfg   *config.Resolver
	log   *slog.Logger
	audit func(s *Session, event, detail string)

	shells shellCache // the shell found per workload (shell.go)

	mu       sync.Mutex
	sessions map[string]*Session
	stop     chan struct{}
	once     sync.Once
}

// Options wire a Manager.
type Options struct {
	Config *config.Resolver
	Logger *slog.Logger
	// Audit records "opened" and "closed" (detail: why). Called outside locks.
	Audit func(s *Session, event, detail string)
}

// NewManager starts the session reaper; Close stops it and ends every session.
func NewManager(o Options) *Manager {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Audit == nil {
		o.Audit = func(*Session, string, string) {}
	}
	m := &Manager{cfg: o.Config, log: o.Logger.With("area", "terminal"), audit: o.Audit, sessions: map[string]*Session{}, stop: make(chan struct{})}
	go m.reap()
	return m
}

// Close ends every session.
func (m *Manager) Close() {
	m.once.Do(func() { close(m.stop) })
	m.mu.Lock()
	all := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		all = append(all, s)
	}
	m.mu.Unlock()
	for _, s := range all {
		s.End("server shutting down")
	}
	limit := time.After(5 * time.Second) // a machine that does not answer keeps nobody from stopping
	for _, s := range all {
		select {
		case <-s.gone:
		case <-limit:
			return
		}
	}
}

// StartParams describe a new session.
type StartParams struct {
	Owner, OwnerName                      string
	EnvID, ProjectID, ResourceID, ResName string
	Workload                              *Workload
	Chain                                 config.Chain // config lookups (environment scope)
	Cols, Rows                            uint32
	Source                                string
	AuditCtx                              context.Context // kept for the "closed" entry; nil: background
	Shell                                 string          // run this instead of terminal.shell or the detected one (sandbox.shell); "": auto
	Until                                 time.Time       // guests: the end of the session
	Guest                                 *GuestHooks     // set for guests: strict output filter, no entry in the owner's list
}

// Start opens a shell in the workload's replica.
func (m *Manager) Start(ctx context.Context, p StartParams) (*Session, error) {
	if !SetEnabled.Get(m.cfg, p.Chain) {
		return nil, problem(403, "shell_disabled", "Shell access is off here",
			"terminal.enabled is off for this environment, so nobody can open shells in it. An admin can turn it on in Settings → Config (terminal.enabled).")
	}
	if !p.Workload.Caps.GetExecTty() {
		return nil, problem(409, "unsupported", "No terminals on this backend",
			fmt.Sprintf("The container backend %s cannot run interactive commands (no exec_tty capability).", p.Workload.BackendID))
	}
	limit := setMaxPerUser.Get(m.cfg, config.Instance)
	m.mu.Lock()
	n := 0
	for _, s := range m.sessions {
		if s.ownedBy(p.Owner) {
			n++
		}
	}
	m.mu.Unlock()
	if n >= limit {
		return nil, problem(429, "too_many_sessions", "Too many open shells",
			fmt.Sprintf("You have %d shell sessions open, the most allowed (terminal.max_sessions_per_user). Close one (type exit, or close its tab), or ask an admin to raise the limit.", n))
	}
	if p.Cols == 0 || p.Rows == 0 {
		p.Cols, p.Rows = 80, 24
	}
	sctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	_, env, _ := m.ShellParams(p.Chain)
	stream, msgs, shell, err := m.Open(sctx, p.Workload, p.Chain, p.Shell, true, p.Cols, p.Rows, env)
	if err != nil {
		cancel()
		return nil, err
	}
	now := time.Now()
	s := &Session{ID: newID(), Owner: p.Owner, OwnerName: p.OwnerName, EnvID: p.EnvID, ProjectID: p.ProjectID, ResourceID: p.ResourceID,
		ResourceName: p.ResName, Replica: p.Workload.Replica.Index, Handle: p.Workload.Replica.Handle, Shell: shell, Source: p.Source,
		Started: now, m: m, chain: p.Chain, stream: stream, cancel: cancel, sending: make(chan struct{}, 1), notify: make(chan struct{}), done: make(chan struct{}),
		gone: make(chan struct{}), lastInput: now, detachedAt: now, AuditCtx: p.AuditCtx}
	if s.AuditCtx == nil {
		s.AuditCtx = context.Background()
	}
	if p.Guest != nil {
		s.hooks, s.strict, s.until = p.Guest, &guestFilter{}, p.Until
		if !p.Until.IsZero() {
			s.mu.Lock()
			s.untilTimer = time.AfterFunc(time.Until(p.Until), s.timeUp)
			s.mu.Unlock()
		}
	}
	m.mu.Lock()
	m.sessions[s.ID] = s
	m.mu.Unlock()
	if p.Guest == nil { // a share writes its own entries
		m.audit(s, "opened", shell)
	}
	go s.pump(msgs)
	return s, nil
}

// ShellParams are the shells to try, the environment and the probe time for a scope.
func (m *Manager) ShellParams(chain config.Chain) ([][]string, map[string]string, time.Duration) {
	var shells [][]string
	for _, sh := range strings.Split(setShells.Get(m.cfg, chain), ",") {
		if sh = strings.TrimSpace(sh); sh != "" {
			shells = append(shells, []string{sh})
		}
	}
	if len(shells) == 0 {
		shells = [][]string{{"/bin/sh"}}
	}
	return shells, map[string]string{"TERM": setTerm.Get(m.cfg, config.Instance)}, setProbe.Get(m.cfg, config.Instance)
}

// Recv is one message (or the end) of an Exec stream.
type Recv struct {
	Msg *containerv1.ExecResponse
	Err error
}

// OpenShell starts the first of shells the image has. Its output arrives on
// the channel, which closes after the stream ends, and after a terminal's program
// that the caller left (ctx) has been ended too.
func OpenShell(ctx context.Context, wl *Workload, shells [][]string, tty bool, cols, rows uint32, env map[string]string, probe time.Duration) (
	*connect.BidiStreamForClient[containerv1.ExecRequest, containerv1.ExecResponse], <-chan Recv, string, error) {
	var last error
	id := ""
	switch {
	case !tty:
	case wl.VM(): // its serial console, which everybody who opens it shares (D368)
		shells = [][]string{nil}
	default:
		id = newID()
		with := map[string]string{idVar: id}
		maps.Copy(with, env)
		env = with
	}
	for _, cmd := range shells {
		// A missing shell shows as a start error or (crun, runc) as an exit with
		// 126, 127 or 255, sometimes only seconds later: ask it first, without a TTY.
		// Only when there is a fallback: an explicit command (SSH exec) must run once.
		if len(shells) > 1 {
			if err := probeShell(ctx, wl, cmd, probe); err != nil {
				last = err
				if missingProgram(err) || errors.Is(err, errShellMissing) {
					continue
				}
				return nil, nil, "", startProblem(cmd[0], err)
			}
		}
		stream := wl.Backend.Exec(ctx)
		if err := stream.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Start{Start: &containerv1.ExecStart{
			Handle: wl.Replica.Handle, Command: cmd, Tty: tty, Cols: cols, Rows: rows, Env: env}}}); err != nil {
			return nil, nil, "", startProblem(firstWord(cmd), sendErr(stream, err))
		}
		// Once an answer has begun, net/http looks at ctx only after the last of the input. This ends the call at once.
		context.AfterFunc(ctx, func() { _ = stream.CloseResponse() })
		msgs := make(chan Recv, 64)
		go func() {
			defer close(msgs)
			ended, alone := false, false
			for {
				m, err := stream.Receive()
				if x, ok := m.GetMsg().(*containerv1.ExecResponse_ExitCode); ok {
					ended, alone = x.ExitCode >= 0, x.ExitCode < 0 // -1: the backend is out of it, the program maybe not
				}
				// Asked before the reader hears of err, and leaves. A stream that broke by itself is no
				// reason to end the program: a VM that is saved cuts it, and the program goes on after.
				alone = alone || ctx.Err() != nil
				msgs <- Recv{m, err}
				if err != nil {
					if id != "" && alone && !ended {
						hangUp(ctx, wl, id)
					}
					return
				}
			}
		}()
		return stream, msgs, firstWord(cmd), nil
	}
	return nil, nil, "", problem(409, "no_shell", "No shell in this image",
		fmt.Sprintf("None of %s exists in the container (%s). Add one to the image (e.g. `RUN apk add bash`), or set terminal.shells to a program it has.",
			joinShells(shells), connectMsg(last)))
}

// firstWord is the program of a command; a machine's console has none.
func firstWord(cmd []string) string {
	if len(cmd) == 0 {
		return "console"
	}
	return cmd[0]
}

var errShellMissing = errors.New("not in the image")

// probeShell runs `cmd -c 'exit 0'`: nil when it exits 0 (or the check takes
// longer than probe), errShellMissing for 126, 127 or 255, else the call's error.
func probeShell(ctx context.Context, wl *Workload, cmd []string, probe time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, probe)
	defer cancel()
	stream := wl.Backend.Exec(ctx)
	defer func() { _ = stream.CloseResponse() }()
	if err := stream.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Start{Start: &containerv1.ExecStart{
		Handle: wl.Replica.Handle, Command: append(append([]string{}, cmd...), "-c", "exit 0")}}}); err != nil {
		return sendErr(stream, err)
	}
	if stream.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_CloseStdin{CloseStdin: true}}) == nil {
		_ = stream.CloseRequest()
	}
	for {
		m, err := stream.Receive()
		if err != nil {
			if ctx.Err() != nil {
				return nil // slow, not missing: let the real session find out
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if ec, ok := m.GetMsg().(*containerv1.ExecResponse_ExitCode); ok {
			switch ec.ExitCode {
			case 126, 127, 255:
				return fmt.Errorf("%s: %w (exit %d)", cmd[0], errShellMissing, ec.ExitCode)
			}
			return nil
		}
	}
}

// sendErr is why a send failed: once the call has ended a send only says EOF,
// and the reason (a node that is out of reach) is in the answer.
func sendErr(s *connect.BidiStreamForClient[containerv1.ExecRequest, containerv1.ExecResponse], err error) error {
	if errors.Is(err, io.EOF) {
		if _, why := s.Receive(); why != nil {
			return why
		}
	}
	return err
}

func joinShells(s [][]string) string {
	out := make([]string, len(s))
	for i, c := range s {
		out[i] = c[0]
	}
	return strings.Join(out, ", ")
}

func missingProgram(err error) bool {
	msg := strings.ToLower(connectMsg(err))
	return strings.Contains(msg, "no such file") || strings.Contains(msg, "not found") || strings.Contains(msg, "is it installed") ||
		strings.Contains(msg, "executable file")
}

func startProblem(shell string, err error) error {
	switch connect.CodeOf(err) {
	case connect.CodeFailedPrecondition:
		return problem(409, "not_running", "The container is not running", connectMsg(err)+". Check the runtime logs, then try again.")
	case connect.CodeNotFound:
		return problem(409, "not_running", "The container is gone", connectMsg(err)+". It was replaced or stopped; reopen the shell to pick the current one.")
	case connect.CodeUnavailable:
		return problem(503, "backend", "Container backend unreachable", connectMsg(err))
	}
	return problem(502, "backend", "Could not start "+shell, connectMsg(err))
}

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return "sh_" + hex.EncodeToString(b)
}

// Get returns an open session of owner.
func (m *Manager) Get(id, owner string) (*Session, error) {
	m.mu.Lock()
	s := m.sessions[id]
	m.mu.Unlock()
	if s == nil || !s.ownedBy(owner) {
		return nil, problem(404, "session_ended", "That session has ended",
			"It exited, timed out or was closed (sessions are kept terminal.reconnect_grace after the last client leaves). Open a new one.")
	}
	return s, nil
}

// List returns owner's open sessions (all when owner is empty).
func (m *Manager) List(owner string) []*Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*Session
	for _, s := range m.sessions {
		if owner == "" || s.ownedBy(owner) {
			out = append(out, s)
		}
	}
	return out
}

func (m *Manager) reap() {
	t := time.NewTicker(setReap.Get(m.cfg, config.Instance))
	defer t.Stop()
	for {
		select {
		case <-m.stop:
			return
		case now := <-t.C:
			for _, s := range m.List("") {
				s.expire(now)
			}
		}
	}
}

func (s *Session) ownedBy(owner string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Owner == owner
}

// expire ends the session when a limit is reached. It looks and ends under one lock, so
// a guest's limit never ends the shell of somebody who took it over in that moment.
func (s *Session) expire(now time.Time) {
	s.mu.Lock()
	why := s.expired(now)
	if why != "" && s.reason == "" {
		s.reason = why
	}
	s.mu.Unlock()
	if why != "" {
		s.stop(why)
	}
}

// expired is the limit that is reached, or "". Called with mu held.
func (s *Session) expired(now time.Time) string {
	if !s.until.IsZero() && !now.Round(0).Before(s.until) { // by the clock on the wall: untilTimer stands still while the machine sleeps
		return "time_up"
	}
	if d := setMaxDuration.Get(s.m.cfg, s.chain); d > 0 && now.Sub(s.Started) > d {
		return "max_duration"
	}
	if d := setIdle.Get(s.m.cfg, s.chain); d > 0 && now.Sub(s.lastInput) > d {
		return "idle"
	}
	if s.attached == nil && now.Sub(s.detachedAt) > setGrace.Get(s.m.cfg, config.Instance) {
		return "detached"
	}
	return ""
}

// pump moves the shell's output into the replay buffer.
func (s *Session) pump(msgs <-chan Recv) {
	reason, code := "exited", int32(-1)
	for r := range msgs {
		if r.Err != nil {
			if !s.reasonSet() && !errors.Is(r.Err, io.EOF) {
				reason = "error: " + connectMsg(r.Err)
			}
			break
		}
		switch m := r.Msg.Msg.(type) {
		case *containerv1.ExecResponse_Stdout:
			s.write(m.Stdout)
		case *containerv1.ExecResponse_Stderr:
			s.write(m.Stderr)
		case *containerv1.ExecResponse_ExitCode:
			code = m.ExitCode
		}
		if code >= 0 {
			break // the exit code is last; a proxied stream may stay open until our side closes
		}
	}
	s.finish(reason, code)
	for range msgs { // until the shell is gone
	}
	close(s.gone)
}

func (s *Session) reasonSet() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reason != ""
}

func (s *Session) write(p []byte) {
	switch {
	case s.strict != nil: // whatever terminal.filter_osc says: a guest wrote this, and the owner may read it
		p = s.strict.Write(p)
	case setFilterOSC.Get(s.m.cfg, config.Instance):
		p = s.filter.Write(p)
	}
	if len(p) == 0 {
		return
	}
	limit := setReplay.Get(s.m.cfg, config.Instance)
	s.mu.Lock()
	s.buf = append(s.buf, p...)
	if over := len(s.buf) - limit; over > 0 {
		s.buf = append(s.buf[:0], s.buf[over:]...)
	}
	s.end += int64(len(p))
	close(s.notify)
	s.notify = make(chan struct{})
	s.mu.Unlock()
}

// finish records the end once and removes the session.
func (s *Session) finish(reason string, code int32) {
	s.mu.Lock()
	hooks, open := s.hooks, s.reason == ""
	s.mu.Unlock()
	if hooks != nil && open {
		reason = hooks.Explain(reason, code)
	}
	s.mu.Lock()
	select {
	case <-s.done:
		s.mu.Unlock()
		return
	default:
	}
	if s.reason == "" {
		s.reason = reason
	}
	s.exitCode = code
	close(s.done)
	close(s.notify)
	s.notify = make(chan struct{})
	why, by, who := s.reason, s.by, s.byCtx
	if by == "" {
		who = s.AuditCtx
	}
	hooks = s.hooks // a hand-over takes them
	if s.untilTimer != nil {
		s.untilTimer.Stop()
	}
	s.mu.Unlock()
	s.cancel()
	s.m.mu.Lock()
	delete(s.m.sessions, s.ID)
	s.m.mu.Unlock()
	if hooks != nil {
		hooks.Ended(who, why, by, code)
		return
	}
	s.m.audit(s, "closed", why)
}

// End stops the shell (the backend kills it, or hangUp) for reason.
func (s *Session) End(reason string) {
	s.mu.Lock()
	if s.reason == "" {
		s.reason = reason
	}
	s.mu.Unlock()
	s.stop(reason)
}

// EndGuest is End for a guest's session only. False: it is over, or somebody took it over just now.
// by is who of the team did it, whose name the guest is told ("": nobody), and ctx theirs for the audit entry.
func (s *Session) EndGuest(ctx context.Context, reason, by string) bool {
	s.mu.Lock()
	ok := s.hooks != nil && s.reason == ""
	if ok {
		s.reason, s.by, s.byCtx = reason, by, context.WithoutCancel(ctx)
	}
	s.mu.Unlock()
	if ok {
		s.stop(reason)
	}
	return ok
}

func (s *Session) stop(reason string) {
	select {
	case s.sending <- struct{}{}:
		_ = s.stream.CloseRequest()
		<-s.sending
	default: // a message is stuck: no end waits for it, cancel frees it
	}
	s.cancel()
	go func() { // the pump finishes when the stream ends; make sure it does
		select {
		case <-s.done:
		case <-time.After(5 * time.Second):
			s.finish(reason, -1)
		}
	}()
}

// timeUp ends a guest's session at its limit, unless somebody took it over just now.
func (s *Session) timeUp() { s.EndGuest(context.Background(), "time_up", "") }

// input sends a client's keystrokes to the shell.
func (s *Session) input(ctx context.Context, a *attachment, p []byte) error {
	s.mu.Lock()
	if s.attached == a {
		s.lastInput = time.Now()
	}
	s.mu.Unlock()
	return s.send(ctx, a, &containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Stdin{Stdin: append([]byte(nil), p...)}})
}

// resize changes the terminal size for a client.
func (s *Session) resize(ctx context.Context, a *attachment, cols, rows uint32) error {
	if cols == 0 || rows == 0 || cols > 1000 || rows > 1000 {
		return fmt.Errorf("terminal size %dx%d is out of range (1-1000)", cols, rows)
	}
	return s.send(ctx, a, &containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Resize{Resize: &containerv1.Resize{Cols: cols, Rows: rows}}})
}

// send passes on what a client sent when it is its turn, unless the client left (ctx) or
// another one took its place meanwhile: what a guest typed must not reach the shell once it is somebody else's.
func (s *Session) send(ctx context.Context, a *attachment, m *containerv1.ExecRequest) error {
	select {
	case s.sending <- struct{}{}:
		defer func() { <-s.sending }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if !s.holds(a) {
		return errTakenOver
	}
	return s.stream.Send(m)
}

// leave ends the session for a client, if it is still its own.
func (s *Session) leave(a *attachment) {
	s.mu.Lock()
	mine := s.attached == a
	if mine && s.reason == "" {
		s.reason = "closed"
	}
	s.mu.Unlock()
	if mine {
		s.stop("closed")
	}
}

// Done is closed when the session has ended.
func (s *Session) Done() <-chan struct{} { return s.done }

// Exit returns the exit code (-1: killed or unknown) and why it ended.
func (s *Session) Exit() (int32, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exitCode, s.reason
}

// Read returns output from offset on: the bytes, the offset after them,
// whether older bytes were already dropped, and a channel that closes when
// more arrives.
func (s *Session) Read(offset int64, max int) ([]byte, int64, bool, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	start := s.end - int64(len(s.buf))
	truncated := false
	if offset < start {
		offset, truncated = start, true
	}
	if offset > s.end {
		offset = s.end
	}
	data := s.buf[offset-start:]
	if len(data) > max {
		data = data[:max]
	}
	return append([]byte(nil), data...), offset + int64(len(data)), truncated, s.notify
}

// readFor is Read for a client. ok is false once another one took its place:
// asked after the read, so a client that is behind never gets what is the next one's.
func (s *Session) readFor(a *attachment, offset int64, max int) (data []byte, next int64, cut bool, more <-chan struct{}, ok bool) {
	data, next, cut, more = s.Read(offset, max)
	return data, next, cut, more, s.holds(a)
}

// errTakenOver answers a client whose session changed hands between finding it and attaching.
var errTakenOver = problem(404, "session_ended", "That session has ended", "Somebody took it over. Open a new one.")

// attach makes a client of owner the attached one, kicking the previous one.
func (s *Session) attach(owner string) (*attachment, error) {
	a := &attachment{kick: make(chan kicked, 1)}
	s.mu.Lock()
	if s.Owner != owner {
		s.mu.Unlock()
		return nil, errTakenOver
	}
	if s.attached != nil {
		s.attached.kick <- kicked{reason: "opened in another tab or window"}
	}
	s.attached = a
	hooks := s.hooks
	s.mu.Unlock()
	if hooks != nil {
		hooks.Changed()
	}
	return a, nil
}

func (s *Session) detach(a *attachment) {
	s.mu.Lock()
	mine := s.attached == a
	if mine {
		s.attached = nil
		s.detachedAt = time.Now()
	}
	hooks := s.hooks
	s.mu.Unlock()
	if mine && hooks != nil {
		hooks.Changed()
	}
}

// holds reports whether a is still the attached client: a kicked one may not type any more.
func (s *Session) holds(a *attachment) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attached == a
}

// Activity is whether a client is attached and when somebody last typed.
func (s *Session) Activity() (attached bool, lastInput time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attached != nil, s.lastInput
}

// HandOver gives a guest's session to owner for good: the guest is told and
// disconnected, the time limit is lifted, and what is kept of the output is
// cleaned of everything that would make a terminal answer. False: it has ended,
// or was no guest's any more. ctx carries who takes it, for the audit entries from now on.
func (s *Session) HandOver(ctx context.Context, owner, name string) bool {
	s.mu.Lock()
	if s.hooks == nil || s.reason != "" {
		s.mu.Unlock()
		return false
	}
	hooks := s.hooks
	s.Owner, s.OwnerName, s.hooks, s.until = owner, name, nil, time.Time{}
	s.AuditCtx = context.WithoutCancel(ctx)
	if s.untilTimer != nil {
		s.untilTimer.Stop()
	}
	s.buf = replayFilter(s.buf)
	s.end = int64(len(s.buf)) // the new owner starts at 0
	if s.attached != nil {
		title, detail := hooks.Describe("claimed", name)
		s.attached.kick <- kicked{"claimed", name, title, detail}
		s.attached = nil
	}
	s.lastInput = time.Now()
	s.detachedAt = s.lastInput
	s.mu.Unlock()
	hooks.Ended(ctx, "claimed", name, -1)
	return true
}

// MaxDuration is terminal.max_duration of a scope (0: no limit).
func MaxDuration(cfg *config.Resolver, chain config.Chain) time.Duration {
	return setMaxDuration.Get(cfg, chain)
}
