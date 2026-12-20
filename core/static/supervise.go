package static

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
)

// ServeStatus is kild static-serve as the core last saw it.
type ServeStatus struct {
	Running bool      `json:"running"`
	Addr    string    `json:"addr"`
	PID     int       `json:"pid,omitempty"`
	Version string    `json:"version,omitempty"`
	Reason  string    `json:"reason,omitempty" doc:"Why it is not running, and how to fix it."`
	Since   time.Time `json:"since"`
}

// Supervisor keeps kild static-serve running, as the component host keeps a
// router running, with one difference: the process is started in a session
// of its own and is not stopped when the core stops, so sites keep answering
// while the core restarts or upgrades (the P1 rule). A core that starts and
// finds a healthy kild static-serve of its own version, data and settings on
// the address adopts it; an older one is stopped (with the token only the
// core can read) and replaced.
type Supervisor struct {
	Store      *Store
	Version    string
	Log        *slog.Logger
	Addr       func() string
	Manifests  func() int
	CheckEvery func() time.Duration
	MaxBackoff func() time.Duration
	// Start starts the process with args (default: this executable, detached).
	Start func(args []string) (pid int, exited <-chan error, err error)

	mu       sync.Mutex
	st       ServeStatus
	failures int
	exited   <-chan error
}

// Status is the last state seen.
func (s *Supervisor) Status() ServeStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st
}

func (s *Supervisor) set(st ServeStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st.Running != s.st.Running || st.Reason != s.st.Reason {
		st.Since = time.Now()
	} else {
		st.Since = s.st.Since
	}
	s.st = st
}

// Run supervises until ctx ends (it leaves the process running then).
func (s *Supervisor) Run(ctx context.Context) {
	if s.Start == nil && testing.Testing() {
		return // os.Executable is the test binary here: never spawn it
	}
	for {
		wait := s.CheckEvery()
		if err := s.Ensure(ctx); err != nil {
			s.failures++
			wait = min(time.Duration(1<<min(s.failures, 10))*time.Second, s.MaxBackoff())
			s.Log.Warn("static sites: kild static-serve is not running; retrying", "in", wait, "err", err)
		} else {
			s.failures = 0
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		case err := <-s.exitedCh():
			s.Log.Warn("static sites: kild static-serve exited; starting it again", "err", err)
		}
	}
}

func (s *Supervisor) exitedCh() <-chan error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exited
}

// Probe asks addr's health path.
func Probe(ctx context.Context, addr string) (*Health, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+HealthPath, nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }() // read below
	var h Health
	if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(&h) != nil || h.Service != "kild-static-serve" {
		return nil, errOther
	}
	return &h, nil
}

var errOther = errors.New("another program answers there")

// Ensure checks once and starts or replaces the process when needed.
func (s *Supervisor) Ensure(ctx context.Context) error {
	addr, n := s.Addr(), s.Manifests()
	root, _ := filepath.Abs(s.Store.Root)
	h, err := Probe(ctx, addr)
	switch {
	case err == nil && h.Root == root && h.Version == s.Version && h.Manifests == n && h.Addr == addr:
		s.set(ServeStatus{Running: true, Addr: addr, PID: h.PID, Version: h.Version})
		return nil
	case err == nil: // ours, but another version or settings: replace it
		s.Log.Info("static sites: replacing kild static-serve", "running", h.Version, "want", s.Version)
		if err := s.stop(ctx, addr); err != nil {
			s.set(ServeStatus{Addr: addr, Reason: "An older kild static-serve (pid " + strconv.Itoa(h.PID) + ") would not stop: " + err.Error() + ". Stop it (kill " + strconv.Itoa(h.PID) + "); Kild starts the new one."})
			return err
		}
	case errors.Is(err, errOther):
		why := fmt.Sprintf("Another program answers on %s, where kild static-serve should listen, so static sites cannot be served. Stop that program, or move static sites elsewhere: kild config set static.serve.addr 127.0.0.1:<free port>", addr)
		s.set(ServeStatus{Addr: addr, Reason: why})
		return errors.New(why)
	}
	if ln, lerr := net.Listen("tcp", addr); lerr != nil { // something holds the port without answering HTTP
		why := fmt.Sprintf("The address %s is in use (%v), so kild static-serve cannot listen. Free it, or set another: kild config set static.serve.addr 127.0.0.1:<free port>", addr, lerr)
		s.set(ServeStatus{Addr: addr, Reason: why})
		return errors.New(why)
	} else {
		_ = ln.Close() // only a check; the process listens itself
	}
	if _, err := s.Store.ReadToken(); err != nil {
		why := "Kild cannot write under " + s.Store.Root + " (" + err.Error() + "). Check the data directory's permissions and free disk space."
		s.set(ServeStatus{Addr: addr, Reason: why})
		return errors.New(why)
	}
	start := s.Start
	if start == nil {
		start = startDetached
	}
	pid, exited, err := start([]string{"static-serve", "--root", root, "--addr", addr, "--manifests", strconv.Itoa(n)})
	if err != nil {
		why := "Kild could not start kild static-serve: " + err.Error() + ". Check that the kild binary is still in place (an upgrade may have moved it), then restart Kild."
		s.set(ServeStatus{Addr: addr, Reason: why})
		return errors.New(why)
	}
	s.mu.Lock()
	s.exited = exited
	s.mu.Unlock()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if h, err := Probe(ctx, addr); err == nil {
			s.set(ServeStatus{Running: true, Addr: addr, PID: h.PID, Version: h.Version})
			s.Log.Info("static sites: kild static-serve started", "addr", addr, "pid", pid)
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-exited:
			why := fmt.Sprintf("kild static-serve exited right after starting (%v). Its log is %s.", err, filepath.Join(s.Store.Root, "serve.log"))
			s.set(ServeStatus{Addr: addr, Reason: why})
			return errors.New(why)
		case <-time.After(100 * time.Millisecond):
		}
	}
	why := fmt.Sprintf("kild static-serve (pid %d) did not answer on %s within 5 seconds. Its log is %s.", pid, addr, filepath.Join(s.Store.Root, "serve.log"))
	s.set(ServeStatus{Addr: addr, Reason: why})
	return errors.New(why)
}

// stop asks the running process to stop and waits for the address to free.
func (s *Supervisor) stop(ctx context.Context, addr string) error {
	tok, err := s.Store.ReadToken()
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+StopPath, nil)
	if err != nil {
		return err
	}
	req.Header.Set(TokenHdr, tok)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	_ = res.Body.Close() // no body
	if res.StatusCode != http.StatusAccepted {
		return fmt.Errorf("it answered %s (another data directory's process?)", res.Status)
	}
	for range 50 {
		if _, err := Probe(ctx, addr); err != nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("it still answers after 5 seconds")
}

// startDetached starts this executable with args in a session of its own,
// output to <root>/serve.log; the exit is reported on the channel.
func startDetached(args []string) (int, <-chan error, error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, nil, err
	}
	root := ""
	for i, a := range args {
		if a == "--root" && i+1 < len(args) {
			root = args[i+1]
		}
	}
	logf, err := os.OpenFile(filepath.Join(root, "serve.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return 0, nil, err
	}
	if st, err := logf.Stat(); err == nil && st.Size() > 10<<20 {
		_ = logf.Truncate(0) // shortcut: the log is cut at 10 MiB, not rotated; enough for a process that logs only trouble
	}
	cmd := exec.Command(exe, args...) //nolint:gosec // our own binary
	cmd.Stdout, cmd.Stderr = logf, logf
	detach(cmd)
	if err := cmd.Start(); err != nil {
		_ = logf.Close()
		return 0, nil, err
	}
	_ = logf.Close() // the child has its own copy
	ch := make(chan error, 1)
	go func() { ch <- cmd.Wait() }() // reaps it while the core runs; after that, init does
	return cmd.Process.Pid, ch, nil
}
