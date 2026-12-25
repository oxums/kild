// Package datalock makes sure that one server at a time uses a data directory.
//
// The lock is the operating system's own, on the file server.lock: it ends with
// the process, however that ends, so there is no stale one to clean up after a
// crash or a power cut. The file also says who holds it.
//
// Not every shared disk passes such locks on (NFS mounted with nolock or
// local_lock, some FUSE and CIFS mounts). So the holder also counts up a number
// in the file, and whoever gets the lock although the file names a holder on
// another machine watches that number first. A folder that was restored from a
// backup, or moved, names one too, but its number stands still.
package datalock

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/helpers"
)

// File is the lock's name in the data directory.
const File = "server.lock"

// Owner is who holds a data directory.
type Owner struct {
	PID     int       `json:"pid"`
	Host    string    `json:"host"`
	OS      string    `json:"os"`
	Machine string    `json:"machine,omitempty"` // a hash: which installation of an operating system
	Boot    string    `json:"boot,omitempty"`    // which start of it. Containers share it with their machine
	Listen  string    `json:"listen,omitempty"`
	Since   time.Time `json:"since"`
	Token   string    `json:"token"` // of this one lock
	Beat    uint64    `json:"beat"`
	EveryMs int64     `json:"everyMs"`
}

func (o Owner) String() string {
	if o.PID == 0 {
		return "a process that did not write down its name"
	}
	s := fmt.Sprintf("process %d on %s", o.PID, o.Host)
	if o.Listen != "" {
		s += ", listening on " + o.Listen
	}
	return s + ", running since " + o.Since.Local().Format("2 January 2006 15:04")
}

// here says whether an owner is on this machine, where its lock would have been seen.
func (o Owner) here(me Owner) bool {
	if o.Boot != "" && o.Boot == me.Boot {
		return true
	}
	return o.Host == me.Host && o.Machine == me.Machine // the machine was restarted. shortcut: two clones of one disk image with one host name count as one machine; matters only where the shared disk has no locks
}

// HeldError says that somebody else has the data directory.
type HeldError struct {
	Dir   string
	Owner Owner
}

func (e *HeldError) Error() string { return e.Dir + " is held by " + e.Owner.String() }

// Options of Take.
type Options struct {
	Listen string        // for the message
	Wait   time.Duration // for a holder that is just stopping
	Beat   time.Duration
	Logger *slog.Logger

	me   func() Owner                 // tests
	lock func(*os.File) (bool, error) // tests: a disk without locks
}

// Lock is a held data directory.
type Lock struct {
	mu   sync.Mutex
	f    *os.File
	me   Owner
	stop context.CancelFunc
	done chan struct{}
	lost chan Owner
	log  *slog.Logger
}

// Take locks dir for this process, or returns a *HeldError.
func Take(ctx context.Context, dir string, o Options) (*Lock, error) {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.me == nil {
		o.me = self
	}
	if o.lock == nil {
		o.lock = helpers.TryLock
	}
	if o.Beat <= 0 {
		o.Beat = 10 * time.Second
	}
	path := filepath.Join(dir, File)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // the data directory is ours
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*Lock, error) {
		_ = f.Close() // also lets go of the lock
		return nil, err
	}
	locks, told := true, false
	for end := time.Now().Add(o.Wait); ; {
		ok, err := o.lock(f)
		if err != nil {
			o.Logger.Warn("this disk has no file locks, so Kild can't lock its data folder: it only looks whether another server gives signs of life there", "folder", dir, "err", err)
			locks = false
		}
		if ok || err != nil {
			break
		}
		owner, _ := read(path)
		if !time.Now().Before(end) {
			return fail(&HeldError{Dir: dir, Owner: owner})
		}
		if !told {
			told = true
			o.Logger.Info("another server uses the data folder; waiting for it to stop", "folder", dir, "holder", owner.String(), "for", o.Wait)
		}
		if !sleep(ctx, 250*time.Millisecond) {
			return fail(ctx.Err())
		}
	}

	me := o.me()
	me.Listen, me.EveryMs, me.Token, me.Since = o.Listen, o.Beat.Milliseconds(), rand.Text(), time.Now().UTC()
	if last, _ := read(path); last.Token != "" && (!locks || !last.here(me)) {
		watch := min(time.Duration(last.EveryMs)*time.Millisecond, 5*time.Minute) * 5 / 2
		o.Logger.Info("the data folder names a server on another machine; looking whether it still runs", "holder", last.String(), "for", watch)
		for end := time.Now().Add(watch); time.Now().Before(end); {
			if !sleep(ctx, min(time.Second, watch/10+time.Millisecond)) {
				return fail(ctx.Err())
			}
			now, err := read(path)
			if err != nil { // read in the middle of a write
				continue
			}
			if now.Token == "" { // it has stopped
				break
			}
			if now.Token != last.Token || now.Beat != last.Beat {
				return fail(&HeldError{Dir: dir, Owner: now})
			}
		}
	}

	bctx, stop := context.WithCancel(context.Background())
	l := &Lock{f: f, me: me, stop: stop, done: make(chan struct{}), lost: make(chan Owner, 1), log: o.Logger}
	if err := l.write(); err != nil {
		stop()
		return fail(err)
	}
	go l.beat(bctx, o.Beat)
	return l, nil
}

// Listening notes the address the server really got, for whoever is refused.
func (l *Lock) Listening(addr string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return
	}
	if now, err := l.current(); err == nil && now.Token == l.me.Token {
		l.me.Listen = addr
		_ = l.write() // only for a message, and the next sign of life writes it again
	}
}

// Lost gets who took the directory over, should that ever happen: this process
// must not write there any more.
func (l *Lock) Lost() <-chan Owner { return l.lost }

// Release lets go of the directory. It is safe to call twice, and on nil.
func (l *Lock) Release() {
	if l == nil {
		return
	}
	l.stop()
	<-l.done
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return
	}
	if now, err := l.current(); err == nil && now.Token == l.me.Token {
		_ = l.f.Truncate(0) // the file itself stays: another process may wait for it already
	}
	_ = helpers.Unlock(l.f)
	_ = l.f.Close()
	l.f = nil
}

func (l *Lock) beat(ctx context.Context, every time.Duration) {
	defer close(l.done)
	bad := false
	for sleep(ctx, every) {
		l.mu.Lock()
		if now, err := l.current(); err == nil && now.Token != "" && now.Token != l.me.Token {
			l.mu.Unlock()
			l.lost <- now
			return
		}
		l.me.Beat++
		err := l.write()
		l.mu.Unlock()
		if err != nil && !bad {
			l.log.Warn("the sign of life in the data folder could not be written", "file", l.f.Name(), "err", err)
		}
		bad = err != nil
	}
}

func (l *Lock) current() (Owner, error) {
	raw, err := io.ReadAll(io.NewSectionReader(l.f, 0, 64<<10))
	if err != nil {
		return Owner{}, err
	}
	return parse(raw)
}

// write says who holds the directory, synced: a shared disk shows others only what was.
func (l *Lock) write() error {
	raw, err := json.Marshal(l.me)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if _, err := l.f.WriteAt(raw, 0); err != nil {
		return err
	}
	if err := l.f.Truncate(int64(len(raw))); err != nil {
		return err
	}
	return l.f.Sync()
}

func read(path string) (Owner, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // in the data directory
	if err != nil {
		return Owner{}, err
	}
	return parse(raw)
}

// parse reads the first line: a longer one that was there before may still follow.
func parse(raw []byte) (o Owner, err error) {
	raw, _, _ = bytes.Cut(raw, []byte("\n"))
	if len(bytes.Trim(raw, "\x00 \t\r")) == 0 { // empty, or only zeros after a power cut
		return o, nil
	}
	return o, json.Unmarshal(raw, &o)
}

func self() Owner {
	o := Owner{PID: os.Getpid(), OS: runtime.GOOS}
	o.Host, _ = os.Hostname()
	if o.Host == "" {
		o.Host = "a machine without a name"
	}
	o.Boot = hash("/proc/sys/kernel/random/boot_id")
	o.Machine = hash("/etc/machine-id")
	return o
}

// hash keeps the machine's id, which is nobody's business, out of the file.
func hash(path string) string {
	raw, err := os.ReadFile(path) //nolint:gosec // two fixed paths
	if err != nil || len(strings.TrimSpace(string(raw))) == 0 {
		return ""
	}
	sum := sha256.Sum256(append([]byte("kild data lock\n"), raw...))
	return hex.EncodeToString(sum[:8])
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
