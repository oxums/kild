// Package swapfile makes one swap file of Kild's own on a machine, keeps it on,
// and takes it away again (D475). Swap that somebody else set up is never touched.
//
// What was asked for is in a file of its own before anything happens, so a
// machine that goes off halfway ends as it was asked to: a file that was not
// ready is made again, and one that was being taken away goes. /etc/fstab is not
// used, since a wrong line there can stop a machine from starting and some
// systems write that file themselves: the agent turns the file on when it starts.
//
// The kernel refuses to delete or rename a swap file that is on (may_delete in
// fs/namei.c), and swapoff reads everything back into memory first. That is done
// by another program and never by this one: the kernel kills whoever runs
// swapoff first when memory runs out, and when it is ended, the file is simply
// in use again (mm/swapfile.c).
package swapfile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/lu2000luk/kild/core/hostmem"
)

// Why there is no swap file, it is not on, or it could not be taken away.
const (
	NotLinux   = "not_linux"
	NotRoot    = "not_root"
	Container  = "container"  // the kernel, and its swap, belong to the machine around it
	WSL        = "wsl"        // Windows gives it swap
	Filesystem = "filesystem" // a swap file cannot be on this one
	Folder     = "folder"     // somebody else than root can change it, or it is no folder's name
	Program    = "program"    // mkswap, swapon or swapoff is missing
	Exists     = "exists"     // there is a file that Kild did not make
	Room       = "room"       // on the disk
	Memory     = "memory"     // what is in it does not fit into memory
	Refused    = "refused"    // by the kernel or the disk; the error says more
)

// What is being done.
const (
	Adding   = "adding"
	Removing = "removing"
	Keeping  = "keeping" // it stays after all, once swapoff is done with the program it is at
)

// Problem is why something cannot be done.
type Problem struct {
	Code string
	Err  error
}

func (p *Problem) Error() string {
	if p.Err == nil {
		return p.Code
	}
	return p.Err.Error()
}

func (p *Problem) Unwrap() error { return p.Err }

func problem(code, format string, args ...any) *Problem {
	return &Problem{code, fmt.Errorf(format, args...)}
}

// Machine is what is done to the machine. Here is the real one; tests have their own.
type Machine struct {
	Blocked   func(dir string) *Problem // why there can be no swap file in dir, whatever its size
	Areas     func() []hostmem.SwapArea // what is on, as the kernel says it
	Free      func(dir string) uint64   // on dir's disk
	Available func() uint64             // memory that programs can still get
	Make      func(ctx context.Context, path string, size uint64) error
	On        func(ctx context.Context, path string) error
	Off       func(ctx context.Context, path string) error // returns when everything was read back, or once ctx ends
	Emptying  func() bool                                  // somebody's swapoff is at work, also one that was killed and not done yet
	Ahead     func(stop func() bool)                       // reads what is in swap back, in small pieces, until stop says so
	Back      func() uint64                                // of what is in swap, what is in memory again and only keeps its place
}

// Options are where the file and the note about it are, and how often to look.
type Options struct {
	Note  string        // the file that says what was asked for
	Dir   func() string // the folder for the file; the folder around it must exist
	Check func() time.Duration
	Retry func() time.Duration
	Log   *slog.Logger
	Machine
}

// note is what was asked for. Nothing else says that a file is Kild's.
type note struct {
	Path  string `json:"path"`
	Size  uint64 `json:"sizeBytes"`
	Keep  uint64 `json:"keepFreeBytes"`
	Made  bool   `json:"made"` // it was on once, so it is not made a second time
	Off   bool   `json:"off"`
	Spare uint64 `json:"spareBytes,omitempty"`
}

// making is the name of a file that is not ready.
const making = ".new"

// Manager looks after the file of one machine.
type Manager struct {
	o   Options
	ctx context.Context //nolint:containedctx // what is being done ends with the agent, not with who asked for it

	mu    sync.Mutex
	doing string
	again bool                    // somebody asked for something else meanwhile
	stop  context.CancelCauseFunc // ends the step that runs now
	err   error                   // why the last try failed
}

// New is a manager whose work ends with ctx.
func New(ctx context.Context, o Options) *Manager { return &Manager{o: o, ctx: ctx} }

// Run turns the file on again when the machine was started, goes on with what was not finished, and
// tries again what failed. A file that somebody turned off by hand stays off until the next start.
func (m *Manager) Run() {
	m.mu.Lock()
	if n, err := m.known(); err != nil { // State says so too, for as long as that is so
		m.o.Log.Warn("Kild's swap file is left as it is", "err", err)
	} else if n != nil {
		m.begin(n)
	}
	m.mu.Unlock()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-time.After(m.o.Retry()):
		}
		m.mu.Lock()
		if n, err := m.known(); err == nil && n != nil && m.err != nil {
			m.begin(n)
		}
		m.mu.Unlock()
	}
}

// known is what was asked for, nil when there is nothing. A file that somebody deleted is forgotten. mu is held.
func (m *Manager) known() (*note, error) {
	raw, err := os.ReadFile(m.o.Note)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	n := &note{}
	if err == nil {
		err = json.Unmarshal(raw, n)
	}
	if err != nil || n.Path == "" {
		return nil, problem(Refused, "%s cannot be read (%v), so this Kild does not know its swap file any more. To start again, turn the file off and delete it and the note: sudo swapoff '%[3]s'; sudo rm -f '%[3]s' '%[1]s'", m.o.Note, err, filepath.Join(m.o.Dir(), "swapfile"))
	}
	if n.Made && m.doing == "" && m.area(n.Path) == nil && missing(n.Path) && !missing(filepath.Dir(n.Path)) {
		return nil, m.forget()
	}
	return n, nil
}

func missing(path string) bool { _, err := os.Lstat(path); return errors.Is(err, fs.ErrNotExist) }

func (m *Manager) save(n *note) error {
	raw, err := json.Marshal(n)
	if err == nil {
		err = write(m.o.Note, raw)
	}
	if err != nil {
		code := Refused
		if errors.Is(err, syscall.ENOSPC) {
			code = Room
		}
		return problem(code, "the agent could not note what was asked for, so nothing was changed: %w. Check the free space and the permissions of %s", err, filepath.Dir(m.o.Note))
	}
	return nil
}

// write is whole or not at all, also when the power goes.
func write(path string, raw []byte) error {
	f, err := os.OpenFile(path+making, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return rename(path)
}

// rename gives a file that is ready its name.
func rename(path string) error {
	if err := os.Rename(path+making, path); err != nil {
		return err
	}
	if d, err := os.Open(filepath.Dir(path)); err == nil {
		_ = d.Sync() // not on every system, and the name is right either way
		_ = d.Close()
	}
	return nil
}

func (m *Manager) forget() error {
	if err := os.Remove(m.o.Note); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return problem(Refused, "%w. Delete it by hand: sudo rm %s", err, m.o.Note)
	}
	return nil
}

// area is the file as the kernel has it, nil when it is not on.
func (m *Manager) area(path string) *hostmem.SwapArea {
	if p, err := filepath.EvalSymlinks(path); err == nil { // the kernel says where it really is
		path = p
	}
	for _, a := range m.o.Areas() {
		if a.Name == path {
			return &a
		}
	}
	return nil
}

// Add makes a file of size and turns it on, or turns on the one that is there. keep is what must be
// left on its disk. It returns at once: State says how far it is. While the file is being taken away, it stays.
func (m *Manager) Add(size, keep uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, err := m.known()
	if err != nil {
		return err
	}
	switch {
	case n != nil && n.Off:
		n.Off, n.Made = false, false // it may be gone already, and is made again then
	case n != nil && m.doing != "":
		return nil
	case n != nil:
	case size == 0:
		return problem(Refused, "there is no swap file of Kild's to turn on, and no size for a new one")
	default:
		n = &note{Path: filepath.Join(m.o.Dir(), "swapfile"), Size: size, Keep: keep}
		dir := filepath.Dir(n.Path)
		if p := m.o.Blocked(dir); p != nil {
			return p
		}
		if !missing(n.Path) {
			return problem(Exists, "%s is there already, and Kild did not make it", n.Path)
		}
		if err := m.fits(dir, size, keep); err != nil {
			return err
		}
	}
	if err := m.save(n); err != nil {
		return err
	}
	m.begin(n)
	return nil
}

func (m *Manager) fits(dir string, size, keep uint64) error {
	if free := m.o.Free(dir); free < keep || free-keep < size {
		return problem(Room, "%s are free on the disk of %s, and a file of %s has to leave %s", hostmem.Size(free), dir, hostmem.Size(size), hostmem.Size(keep))
	}
	return nil
}

// Remove turns the file off and deletes it. spare is how much memory must stay available while what is
// in it is read back: when it would get less, the file stays, and State says so.
func (m *Manager) Remove(spare uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, err := m.known()
	if err != nil || n == nil || n.Off && m.doing != "" {
		return err
	}
	if err := m.comesBack(n.Path, spare); err != nil {
		return err
	}
	n.Off, n.Spare = true, spare
	if err := m.save(n); err != nil { // on a full disk, which this would make room on
		return fmt.Errorf("%w. Or do it by hand: sudo swapoff '%[2]s' && sudo rm '%[2]s'", err, n.Path)
	}
	m.begin(n)
	return nil
}

// comesBack says whether what is in the file has a place elsewhere. Swap that is memory itself is none.
func (m *Manager) comesBack(path string, spare uint64) error {
	a := m.area(path)
	if a == nil {
		return nil
	}
	room, only := m.room(a.Name)
	in := a.UsedBytes
	if only { // what an earlier try read back is in memory, and needs no room again
		in -= min(in, m.o.Back())
	}
	if room < spare || room-spare < in {
		return problem(Memory, "%s is in the swap file, and there is room for %s elsewhere, of which %s has to stay free", hostmem.Size(in), hostmem.Size(room), hostmem.Size(spare))
	}
	return nil
}

// room is how much fits elsewhere than in the area with this name. only: no other has anything in it.
func (m *Manager) room(but string) (n uint64, only bool) {
	n, only = m.o.Available(), true
	for _, b := range m.o.Areas() {
		if b.Name == but {
			continue
		}
		if only = only && b.UsedBytes == 0; b.Speed != "memory" {
			n += b.SizeBytes - min(b.UsedBytes, b.SizeBytes)
		}
	}
	return n, only
}

// begin has the note carried out, also when something else is being done now. mu is held.
func (m *Manager) begin(n *note) {
	m.err = nil
	if m.doing != "" {
		if m.again = true; m.stop != nil {
			m.stop(nil)
		}
		return
	}
	m.doing = doing(n)
	go m.work()
}

func doing(n *note) string {
	if n.Off {
		return Removing
	}
	return Adding
}

// work makes the machine what the note says, until it says nothing new.
func (m *Manager) work() {
	for {
		m.mu.Lock()
		n, err := m.known()
		m.again = false
		if err != nil || n == nil {
			m.doing = ""
			m.mu.Unlock()
			return
		}
		ctx, stop := context.WithCancelCause(m.ctx)
		m.stop, m.doing = stop, doing(n)
		m.mu.Unlock()
		if err = m.quiet(ctx, n.Path); err == nil && n.Off {
			err = m.remove(ctx, n)
		} else if err == nil {
			err = m.add(ctx, n)
		}
		stop(nil)

		m.mu.Lock()
		if m.ctx.Err() != nil { // the next start goes on
			m.doing = ""
			m.mu.Unlock()
			return
		}
		if m.again {
			m.mu.Unlock()
			continue
		}
		m.err = errors.Join(err, m.settle(n, err))
		if m.err != nil {
			m.o.Log.Warn("Kild's swap file", "doing", m.doing, "path", n.Path, "err", m.err)
		} else {
			m.o.Log.Info("Kild's swap file is done", "doing", m.doing, "path", n.Path, "bytes", n.Size)
		}
		m.doing = ""
		m.mu.Unlock()
		return
	}
}

// settle notes how it went. mu is held.
func (m *Manager) settle(n *note, err error) error {
	switch {
	case err == nil && n.Off:
		return m.forget()
	case err == nil:
		n.Made = true
		return m.save(n)
	case !n.Off && !n.Made: // the first try: leave nothing behind, and do not surprise anybody tomorrow
		return errors.Join(wipe(n.Path), m.forget())
	case n.Off && m.area(n.Path) != nil: // it is in use, so it stays until somebody asks again
		n.Off, n.Made = false, true
		return m.save(n)
	}
	return nil
}

// wipe deletes the file, and the folder when nothing else is in it.
func wipe(path string) (err error) {
	for _, p := range []string{path + making, path} {
		if e := os.Remove(p); e != nil && !errors.Is(e, fs.ErrNotExist) {
			err = errors.Join(err, e)
		}
	}
	_ = os.Remove(filepath.Dir(path))
	return err
}

// quiet waits for a swapoff that is at the file already, so that what the kernel lists is what will be. It
// looks only between two programs whether it was ended: that of an agent that was killed goes on for a
// while after the next one has started, and a second one is refused meanwhile (mm/swapfile.c).
func (m *Manager) quiet(ctx context.Context, path string) error {
	for m.area(path) != nil && m.o.Emptying() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(m.o.Check()):
		}
	}
	return nil
}

func (m *Manager) add(ctx context.Context, n *note) error {
	if m.area(n.Path) != nil {
		return nil
	}
	if missing(n.Path) {
		dir := filepath.Dir(n.Path)
		if n.Made {
			return problem(Refused, "%s is not there. Is its disk mounted?", dir)
		}
		if p := m.o.Blocked(dir); p != nil {
			return p
		}
		if err := m.fits(dir, n.Size, n.Keep); err != nil {
			return err
		}
		err := m.o.Make(ctx, n.Path+making, n.Size)
		if err == nil {
			err = rename(n.Path)
		}
		if err != nil {
			return err
		}
	}
	if err := m.o.On(ctx, n.Path); err != nil && m.area(n.Path) == nil {
		return err
	}
	return nil
}

func (m *Manager) remove(ctx context.Context, n *note) error {
	if a := m.area(n.Path); a != nil {
		if err := m.comesBack(n.Path, n.Spare); err != nil {
			return err
		}
		ctx, stop := context.WithCancelCause(ctx)
		// over ends it before memory runs out. What was not read back is then still in the file.
		over := func() bool {
			if room, _ := m.room(a.Name); ctx.Err() == nil && room < n.Spare {
				stop(problem(Memory, "only %s of memory was left while the swap file was being emptied, so it stays. At least %s has to stay free", hostmem.Size(room), hostmem.Size(n.Spare)))
			}
			return ctx.Err() != nil
		}
		go func() {
			for !over() {
				select {
				case <-ctx.Done():
				case <-time.After(m.o.Check()):
				}
			}
		}()
		// swapoff cannot be ended while it reads a program back, and a machine whose memory runs out during
		// a large one stands still (F72). So it finds as much as possible in memory already.
		if _, only := m.room(a.Name); only {
			m.o.Ahead(over)
		}
		var err error
		if !over() {
			err = m.o.Off(ctx, n.Path)
		}
		why := context.Cause(ctx)
		stop(nil)
		if m.area(n.Path) != nil {
			var p *Problem
			if errors.As(why, &p) {
				return p
			}
			if err == nil {
				err = problem(Refused, "swapoff ended, and %s is still in use", n.Path)
			}
			return err
		}
	}
	if ctx.Err() != nil { // it is to stay, or the agent stops
		return ctx.Err()
	}
	return wipe(n.Path)
}

// State is how it is now.
type State struct {
	Path       string
	Size, Used uint64 // Size 0: there is none
	On         bool
	Doing      string // "", Adding, Removing, Keeping
	Err        error  // why there is none, it is not on, or it could not be taken away
	Filesystem string
	Device     string // as hostmem.SwapArea has it
	Free       uint64 // on its disk
}

// State looks at the machine.
func (m *Manager) State() State {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, err := m.known()
	s := State{Doing: m.doing, Err: errors.Join(m.err, err)}
	if m.doing != "" {
		s.Err = nil
	}
	if n == nil {
		s.Path = filepath.Join(m.o.Dir(), "swapfile")
		var tried *Problem
		if p := m.o.Blocked(filepath.Dir(s.Path)); p != nil {
			s.Err = p
		} else if errors.As(s.Err, &tried) && tried.Code != Room { // why a try failed is no reason against the next one
			s.Err = &Problem{Refused, tried}
		}
	} else {
		s.Path, s.Size = n.Path, n.Size
		if s.Doing == Removing && !n.Off {
			s.Doing = Keeping
		}
		if a := m.area(n.Path); a != nil {
			s.On, s.Used, s.Path = true, a.UsedBytes, a.Name // as others find it in the kernel's list
			if _, only := m.room(a.Name); only && s.Doing != "" {
				s.Used -= min(s.Used, m.o.Back())
			}
		}
	}
	s.Free = m.o.Free(filepath.Dir(s.Path))
	s.Filesystem, s.Device = hostmem.On(os.DirFS("/"), s.Path)
	return s
}
