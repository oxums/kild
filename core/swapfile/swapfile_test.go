package swapfile_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/hostmem"
	"github.com/lu2000luk/kild/core/swapfile"
)

const (
	mib = uint64(1) << 20
	gib = uint64(1) << 30
)

// box is a machine whose kernel and memory are pretended. The note, the file and its folder are real ones.
type box struct {
	t     *testing.T
	home  string        // where the agent's note is
	dir   string        // the folder for the file
	retry time.Duration // never, unless a test says so

	mu        sync.Mutex
	on        map[string]uint64 // what is in each area, by its real name
	free      uint64
	available uint64
	emptying  bool // the kernel is at it
	ahead     func(stop func() bool)
	back      uint64 // of what is in the file, what is in memory too
	made      int
	began     chan struct{} // the agent has looked at what was asked for
	die       func()
	step      map[string]func(context.Context) error // what happens in the middle of a step
}

func newBox(t *testing.T) *box {
	home := t.TempDir()
	disk := filepath.Join(home, "disk")
	if err := os.Mkdir(disk, 0o700); err != nil {
		t.Fatal(err)
	}
	return &box{t: t, home: home, dir: filepath.Join(disk, "kild-swap"), retry: time.Hour, on: map[string]uint64{}, free: 100 * gib, available: 4 * gib, step: map[string]func(context.Context) error{}}
}

func (b *box) file() string { return filepath.Join(b.dir, "swapfile") }

func (b *box) set(f func()) { b.mu.Lock(); defer b.mu.Unlock(); f() }

func (b *box) during(step string, f func(context.Context) error) { b.set(func() { b.step[step] = f }) }

func (b *box) at(ctx context.Context, step string) error {
	b.mu.Lock()
	f := b.step[step]
	b.mu.Unlock()
	if f == nil {
		return nil
	}
	return f(ctx)
}

func realName(path string) string {
	if p, err := filepath.EvalSymlinks(path); err == nil {
		return p
	}
	return path
}

// agent makes one, and the one before is dead then. die ends it as a crash does: it writes nothing down any more.
func (b *box) agent() (m *swapfile.Manager, die func()) {
	if b.die != nil {
		b.die()
	}
	ctx, die := context.WithCancel(context.Background())
	b.t.Cleanup(die)
	b.die = die
	began := make(chan struct{})
	b.began = began
	look := sync.OnceFunc(func() { close(began) })
	m = swapfile.New(ctx, swapfile.Options{
		Note: filepath.Join(b.home, "swap.json"), Dir: func() string { return b.dir }, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Check: func() time.Duration { return time.Millisecond }, Retry: func() time.Duration { look(); return b.retry },
		Machine: swapfile.Machine{
			Blocked: func(string) *swapfile.Problem { return nil },
			Areas: func() (out []hostmem.SwapArea) {
				b.set(func() {
					for name, used := range b.on {
						out = append(out, hostmem.SwapArea{Name: name, Kind: "file", SizeBytes: gib, UsedBytes: used, Speed: "fast"})
					}
				})
				return out
			},
			Free:      func(string) (n uint64) { b.set(func() { n = b.free }); return n },
			Available: func() (n uint64) { b.set(func() { n = b.available }); return n },
			Make: func(ctx context.Context, path string, _ uint64) error {
				if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte("half"), 0o600)); err != nil {
					return err
				}
				if err := b.at(ctx, "make"); err != nil {
					return err
				}
				b.set(func() { b.made++ })
				return errors.Join(os.WriteFile(path, []byte("whole"), 0o600), b.at(ctx, "made"))
			},
			On: func(ctx context.Context, path string) error {
				if err := b.at(ctx, "on"); err != nil {
					return err
				}
				if raw, err := os.ReadFile(path); err != nil || string(raw) != "whole" {
					return errors.New("swapon: read swap header failed")
				}
				b.set(func() { b.on[realName(path)] = 0 })
				return b.at(ctx, "turned on")
			},
			Off: func(ctx context.Context, path string) error {
				if err := b.at(ctx, "off"); err != nil {
					return err
				}
				b.set(func() { delete(b.on, realName(path)) })
				return b.at(ctx, "turned off")
			},
			Back:     func() (n uint64) { b.set(func() { n = b.back }); return n },
			Emptying: func() (is bool) { b.set(func() { is = b.emptying }); return is },
			Ahead: func(stop func() bool) {
				if b.ahead != nil {
					b.ahead(stop)
				}
			},
		},
	})
	return m, die
}

// start is the next agent, once it has done what it does when it starts.
func (b *box) start() (*swapfile.Manager, swapfile.State) {
	b.t.Helper()
	m, _ := b.agent()
	go m.Run()
	<-b.began
	return m, b.idle(m)
}

func (b *box) idle(m *swapfile.Manager) swapfile.State {
	b.t.Helper()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(time.Millisecond) {
		if s := m.State(); s.Doing == "" {
			return s
		} else if time.Now().After(end) {
			b.t.Fatalf("it never ends: %+v", s)
		}
	}
}

// has checks the machine itself, not what the manager says of it.
func (b *box) has(what string, file, on bool) {
	b.t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	_, isOn := b.on[realName(b.file())]
	raw, err := os.ReadFile(b.file())
	if (err == nil) != file || isOn != on || file && string(raw) != "whole" || len(b.on) > 1 {
		b.t.Fatalf("%s: the file is there: %v (%q), areas that are on: %v; want there %v, on %v", what, err == nil, raw, b.on, file, on)
	}
	if left, _ := filepath.Glob(filepath.Join(b.dir, "*")); !file && len(left) > 0 || len(left) > 1 {
		b.t.Fatalf("%s: it leaves %v", what, left)
	}
}

func (b *box) noted() bool {
	_, err := os.Stat(filepath.Join(b.home, "swap.json"))
	return err == nil
}

func (b *box) must(err error) {
	b.t.Helper()
	if err != nil {
		b.t.Fatal(err)
	}
}

// with is a machine that has Kild's swap file on, with used in it.
func (b *box) with(used uint64) (m *swapfile.Manager, die func()) {
	b.t.Helper()
	m, die = b.agent()
	b.must(m.Add(gib, 0))
	if s := b.idle(m); !s.On || s.Err != nil {
		b.t.Fatalf("%+v", s)
	}
	b.set(func() { b.on[realName(b.file())] = used })
	return m, die
}

func code(err error) string {
	var p *swapfile.Problem
	if errors.As(err, &p) {
		return p.Code
	}
	return ""
}

// TestAgentDiesInTheMiddle: whatever the agent was at when it died, alone or
// with the whole machine, the next one ends it as it was asked for.
func TestAgentDiesInTheMiddle(t *testing.T) {
	for _, whole := range []bool{false, true} {
		who := map[bool]string{false: "the agent dies, ", true: "the machine goes off, "}[whole]
		next := func(b *box) swapfile.State {
			b.set(func() {
				clear(b.step)
				if whole {
					clear(b.on)
				}
			})
			_, s := b.start()
			return s
		}
		for _, step := range []string{"make", "made", "on", "turned on"} {
			t.Run(who+"adding: "+step, func(t *testing.T) {
				b := newBox(t)
				m, die := b.agent()
				b.during(step, func(ctx context.Context) error { die(); return ctx.Err() })
				b.must(m.Add(gib, 0))
				b.idle(m)
				if s := next(b); !s.On || s.Size != gib || s.Err != nil {
					t.Errorf("the next agent: %+v", s)
				}
				b.has("afterwards", true, true)
			})
		}
		for _, step := range []string{"off", "turned off", "deleted"} {
			t.Run(who+"taking away: "+step, func(t *testing.T) {
				b := newBox(t)
				m, die := b.with(0)
				at := step
				if at == "deleted" {
					at = "turned off"
				}
				b.during(at, func(ctx context.Context) error { die(); return ctx.Err() })
				b.must(m.Remove(0))
				b.idle(m)
				if step == "deleted" {
					b.must(os.RemoveAll(b.dir))
				}
				if s := next(b); s.On || s.Size != 0 || s.Err != nil {
					t.Errorf("the next agent: %+v", s)
				}
				b.has("afterwards", false, false)
				if b.noted() {
					t.Error("the note stays, so a later start goes on with it")
				}
			})
		}
	}
}

// TestNextAgentMeetsASwapoff: swapoff goes on when the agent that ran it is
// killed, since the kernel looks for signals between two programs only. Until it
// is done the file is listed, and a second swapoff of it is told EINVAL. A file
// that was to go goes, and does not come back. One that is to stay after all is
// on in the end, and not only until the old swapoff is done with it.
func TestNextAgentMeetsASwapoff(t *testing.T) {
	for _, keep := range []bool{false, true} {
		b := newBox(t)
		b.retry = 5 * time.Millisecond
		first, die := b.with(200 * mib)
		b.during("off", func(ctx context.Context) error {
			b.set(func() { b.emptying = true })
			if keep {
				b.must(first.Add(0, 0))
			}
			die()
			return ctx.Err()
		})
		b.must(first.Remove(0))
		b.idle(first)

		b.during("off", func(context.Context) (err error) {
			b.set(func() {
				if b.emptying {
					err = &swapfile.Problem{Code: swapfile.Refused, Err: errors.New("swapoff: exit status 255: swapoff failed: Invalid argument")}
				}
			})
			return err
		})
		time.AfterFunc(30*time.Millisecond, func() {
			b.set(func() { delete(b.on, realName(b.file())); b.emptying = false })
		})
		m, _ := b.start()
		for end := time.Now().Add(3 * time.Second); b.noted() != keep && time.Now().Before(end); {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond) // and a few tries later
		if s := b.idle(m); s.On != keep || (s.Size != 0) != keep {
			t.Errorf("keep %v: the next agent has %+v", keep, s)
		}
		b.has("afterwards", keep, keep)
	}
}

// TestKeepItAfterAll: somebody takes the file away, and it is to stay while
// swapoff reads it back. It stays, whether swapoff could still be stopped or not.
func TestKeepItAfterAll(t *testing.T) {
	for _, late := range []bool{false, true} {
		b := newBox(t)
		m, _ := b.with(200 * mib)
		reading, slow := make(chan struct{}), make(chan struct{})
		step := map[bool]string{false: "off", true: "turned off"}[late]
		b.during(step, func(ctx context.Context) error {
			close(reading)
			<-ctx.Done()
			<-slow // it only looks between two programs
			if late {
				return nil
			}
			return errors.New("swapoff: interrupted")
		})
		b.must(m.Remove(0))
		<-reading
		if s := m.State(); s.Doing != swapfile.Removing {
			t.Errorf("while it is read back: %+v", s)
		}
		b.must(m.Add(0, 0))
		if s := m.State(); s.Doing != swapfile.Keeping {
			t.Errorf("after Keep it: %+v", s)
		}
		b.during(step, nil)
		close(slow)
		if s := b.idle(m); !s.On || s.Err != nil {
			t.Errorf("late %v: %+v", late, s)
		}
		b.has("kept", true, true)
		if b.made != 1 {
			t.Errorf("late %v: the file was made %d times", late, b.made)
		}
		// Nothing is left of the wish to take it away.
		b.start()
		b.has("after the next start", true, true)
	}
}

// TestTakenAwayWhileMade: nothing is left of a file that somebody did not want after all.
func TestTakenAwayWhileMade(t *testing.T) {
	b := newBox(t)
	m, _ := b.agent()
	making := make(chan struct{})
	b.during("make", func(ctx context.Context) error { close(making); <-ctx.Done(); return ctx.Err() })
	b.must(m.Add(gib, 0))
	<-making
	b.must(m.Add(2*gib, 0)) // the second admin's click is no second file
	b.must(m.Remove(0))
	if s := b.idle(m); s.Size != 0 || s.Err != nil {
		t.Errorf("%+v", s)
	}
	b.has("afterwards", false, false)
	if b.noted() {
		t.Error("the next start would make it")
	}
}

// TestMemoryRunsShort: a file whose contents have no place is not touched, one
// that memory runs short for stays as it was, and both can go later.
func TestMemoryRunsShort(t *testing.T) {
	b := newBox(t)
	m, _ := b.with(600 * mib)
	b.set(func() { b.available = gib })
	tried := false
	b.during("off", func(ctx context.Context) error {
		b.set(func() { tried, b.available = true, 400*mib })
		<-ctx.Done()
		return errors.New("swapoff: interrupted")
	})
	if err := m.Remove(512 * mib); code(err) != swapfile.Memory || tried {
		t.Errorf("600 MiB into 1 GiB with 512 MiB to spare: %v, and swapoff ran: %v", err, tried)
	}
	b.has("refused", true, true)

	b.set(func() { b.available = 2 * gib })
	b.must(m.Remove(512 * mib))
	if s := b.idle(m); !s.On || s.Used != 600*mib || code(s.Err) != swapfile.Memory || !tried {
		t.Errorf("memory ran short: %+v, and swapoff ran: %v", s, tried)
	}
	b.has("memory ran short", true, true)
	m, s := b.start()
	if !s.On {
		t.Errorf("the next start goes on with it: %+v", s)
	}
	b.has("after the next start", true, true)

	b.during("off", nil)
	b.set(func() { b.available = 2 * gib })
	b.must(m.Remove(512 * mib))
	b.idle(m)
	b.has("memory is free again", false, false)
}

// TestStoppedWhileItIsReadAhead: what is in the file is read back before swapoff
// starts, since swapoff cannot be stopped within one large program. So when it is
// to stay after all by then, or memory runs short, swapoff never starts.
func TestStoppedWhileItIsReadAhead(t *testing.T) {
	for _, short := range []bool{false, true} {
		b := newBox(t)
		m, _ := b.with(600 * mib)
		b.set(func() { b.available = 2 * gib })
		reading := make(chan struct{})
		b.ahead = func(stop func() bool) {
			if close(reading); short {
				b.set(func() { b.available = 100 * mib })
			}
			for end := time.Now().Add(10 * time.Second); !stop() && time.Now().Before(end); {
				time.Sleep(time.Millisecond)
			}
		}
		off := false
		b.during("off", func(context.Context) error { b.set(func() { off = true }); return nil })
		b.must(m.Remove(512 * mib))
		<-reading
		if !short {
			b.must(m.Add(0, 0))
		}
		want := map[bool]string{true: swapfile.Memory}[short]
		if s := b.idle(m); !s.On || code(s.Err) != want || off {
			t.Errorf("memory ran short %v: %+v, and swapoff ran: %v", short, s, off)
		}
		b.start()
		b.has("after the next start", true, true)
	}
}

// TestAgentDiesWhileItIsReadAhead: what was read back is in memory, and keeps its
// place in the file. The next agent goes on, and does not ask for room for it a
// second time: then the file would stay, for want of memory that it needs no more.
func TestAgentDiesWhileItIsReadAhead(t *testing.T) {
	b := newBox(t)
	m, die := b.with(600 * mib)
	b.set(func() { b.available = gib })
	b.ahead = func(func() bool) {
		b.set(func() { b.back, b.available = 600*mib, 424*mib })
		die()
	}
	b.must(m.Remove(200 * mib))
	b.idle(m)
	b.has("the agent is dead", true, true)
	b.ahead = nil
	if _, s := b.start(); s.Size != 0 || s.Err != nil {
		t.Errorf("the next agent: %+v", s)
	}
	b.has("afterwards", false, false)
}

// TestSomebodyElsesFile: a file with that name that Kild did not make is never written, turned on or deleted.
func TestSomebodyElsesFile(t *testing.T) {
	b := newBox(t)
	b.must(os.MkdirAll(b.dir, 0o700))
	b.must(os.WriteFile(b.file(), []byte("theirs"), 0o600))
	m, _ := b.agent()
	if err := m.Add(gib, 0); code(err) != swapfile.Exists {
		t.Errorf("%v", err)
	}
	b.must(m.Remove(0))
	b.start()
	if raw, err := os.ReadFile(b.file()); err != nil || string(raw) != "theirs" || len(b.on) > 0 {
		t.Errorf("their file is %q (%v), and on: %v", raw, err, b.on)
	}
}

// TestByHand: what somebody does to the file by hand holds: off until the next
// start, and forgotten once it is deleted. A disk that is not mounted is neither.
func TestByHand(t *testing.T) {
	b := newBox(t)
	b.retry = time.Millisecond
	b.with(0)
	m, _ := b.start()
	b.set(func() { clear(b.on) }) // swapoff
	time.Sleep(20 * time.Millisecond)
	if s := b.idle(m); s.On || s.Size != gib {
		t.Errorf("turned off by hand: %+v", s)
	}
	b.start()
	b.has("turned off, and the next start", true, true)

	b.set(func() { clear(b.on) }) // the machine restarts, and its disk comes late
	away := filepath.Dir(b.dir) + "-away"
	b.must(os.Rename(filepath.Dir(b.dir), away))
	m, s := b.start()
	if s.Size != gib || s.Err == nil {
		t.Errorf("without its disk: %+v", s)
	}
	b.must(os.Rename(away, filepath.Dir(b.dir)))
	for end := time.Now().Add(10 * time.Second); !m.State().On && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	b.idle(m)
	b.has("its disk is back", true, true)
	if b.made != 1 {
		t.Errorf("made %d times", b.made)
	}

	b.set(func() { clear(b.on) }) // swapoff and rm
	b.must(os.Remove(b.file()))
	if s := b.idle(m); s.Size != 0 || b.noted() {
		t.Errorf("deleted by hand: %+v, and the note is there: %v", s, b.noted())
	}
	b.must(m.Add(gib, 0))
	b.idle(m)
	b.has("added again", true, true)
}

// TestFirstTryFails: nothing is left behind, no later start tries again by
// itself, and somebody who mended the cause can add it. A reason of that try is
// not handed on as one why this machine can have no swap file at all.
func TestFirstTryFails(t *testing.T) {
	b := newBox(t)
	b.retry = time.Millisecond
	m, _ := b.start()
	b.during("on", func(context.Context) error {
		return &swapfile.Problem{Code: swapfile.Memory, Err: errors.New("swapon: Cannot allocate memory")}
	})
	b.must(m.Add(gib, 0))
	s := b.idle(m)
	if s.Err == nil || s.Size != 0 {
		t.Errorf("%+v", s)
	}
	b.has("the first try failed", false, false)
	b.during("on", nil)
	if c := code(s.Err); c != swapfile.Refused && c != swapfile.Room { // core/api asks no agent for any other
		t.Errorf("the API takes %q for a reason that stays, so nobody can add it until the agent restarts", c)
	}
	if m, s = b.start(); s.Size != 0 || s.Err != nil {
		t.Errorf("the next start: %+v", s)
	}
	b.has("the next start", false, false)
	b.must(m.Add(gib, 0))
	b.idle(m)
	b.has("added again", true, true)
}

// TestDiskDoesNotLetGo: swap is off, and the file could not be deleted. Once the
// disk is mended, Take away takes it away, and not only some later try.
func TestDiskDoesNotLetGo(t *testing.T) {
	b := newBox(t)
	m, _ := b.with(0)
	b.during("turned off", func(context.Context) error { // a folder with something in it cannot be deleted
		return errors.Join(os.Remove(b.file()), os.MkdirAll(filepath.Join(b.file(), "x"), 0o700))
	})
	b.must(m.Remove(0))
	if s := b.idle(m); s.Err == nil || s.On || s.Size == 0 {
		t.Errorf("it could not be deleted: %+v", s)
	}
	b.must(os.Remove(filepath.Join(b.file(), "x")))
	b.must(m.Remove(0))
	if s := b.idle(m); s.Size != 0 || s.Err != nil {
		t.Errorf("taken away again: %+v", s)
	}
}

// TestFolderBehindALink: the kernel lists a swap file by where it really is.
// What looks for Kild's file in that list (is there other swap for what is in
// it?) has to find it, or it takes the file that goes for a place to go to.
func TestFolderBehindALink(t *testing.T) {
	b := newBox(t)
	b.must(os.Mkdir(filepath.Join(b.home, "elsewhere"), 0o700))
	b.must(os.Remove(filepath.Dir(b.dir)))
	if err := os.Symlink(filepath.Join(b.home, "elsewhere"), filepath.Dir(b.dir)); err != nil {
		t.Skip("no links here:", err)
	}
	m, _ := b.with(100 * mib)
	s := m.State()
	if !s.On || s.Used != 100*mib {
		t.Errorf("%+v", s)
	}
	if _, ok := b.on[s.Path]; !ok {
		t.Errorf("it is called %s, and the kernel has %v", s.Path, b.on)
	}
	b.must(m.Remove(0))
	b.idle(m)
	b.has("taken away", false, false)
}

// TestNoteThatCannotBeRead: without its note Kild does not know which file is
// its own, so it turns nothing on or off, deletes nothing, and says so.
func TestNoteThatCannotBeRead(t *testing.T) {
	b := newBox(t)
	b.with(100 * mib)
	b.must(os.WriteFile(filepath.Join(b.home, "swap.json"), []byte(`{"path":"/var/lib/ki`), 0o600))
	m, s := b.start()
	if s.Err == nil || m.Add(gib, 0) == nil || m.Remove(0) == nil {
		t.Errorf("it goes on with %+v", s)
	}
	b.idle(m)
	b.has("afterwards", true, true)
	if b.made != 1 || !b.noted() {
		t.Errorf("made %d times, and the note is there: %v", b.made, b.noted())
	}
}
