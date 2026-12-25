package datalock

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/helpers"
)

// The test binary run again is another server: it takes the folder, says so, and waits to be killed.
func TestMain(m *testing.M) {
	if dir := os.Getenv("KILD_TEST_HOLD"); dir != "" {
		if _, err := Take(context.Background(), dir, Options{Listen: ":1"}); err != nil {
			os.Exit(3)
		}
		_, _ = os.Stdout.WriteString("held\n")
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func take(t *testing.T, dir string, o Options) *Lock {
	t.Helper()
	l, err := Take(t.Context(), dir, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Release)
	return l
}

func held(t *testing.T, dir string, o Options) Owner {
	t.Helper()
	l, err := Take(t.Context(), dir, o)
	var h *HeldError
	if !errors.As(err, &h) {
		l.Release()
		t.Fatalf("it is not refused: %v", err)
	}
	return h.Owner
}

// A second process is refused with the name of the first, and nothing is left
// to clean up when that one is killed.
func TestSecondServer(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := exec.Command(os.Args[0]) //nolint:gosec // this test
	c.Env = append(os.Environ(), "KILD_TEST_HOLD="+dir)
	out, err := c.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Process.Kill() }()
	if _, err := out.Read(make([]byte, 8)); err != nil {
		t.Fatal(err)
	}
	if o := held(t, dir, Options{}); o.PID != c.Process.Pid || o.Listen != ":1" || !strings.Contains(o.String(), "listening on :1") {
		t.Fatalf("%+v, want process %d", o, c.Process.Pid)
	}
	_ = c.Process.Kill()
	_ = c.Wait()
	start := time.Now()
	take(t, dir, Options{Wait: 10 * time.Second})
	if time.Since(start) > 8*time.Second {
		t.Fatal("it waited as if the other one still ran")
	}
}

// A restart: the old process is still stopping when the new one starts.
func TestWaitsForTheOldOne(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	old := take(t, dir, Options{})
	time.AfterFunc(300*time.Millisecond, old.Release)
	take(t, dir, Options{Wait: 20 * time.Second}).Release()
	if raw, err := os.ReadFile(filepath.Join(dir, File)); err != nil || len(raw) != 0 {
		t.Fatalf("a clean stop leaves a name behind: %q %v", raw, err)
	}
}

func noLocks(*os.File) (bool, error) { return false, errors.New("operation not supported") }

func elsewhere() Owner { return Owner{PID: 7, Host: "other", Boot: "b2", Machine: "m2"} }

// The lock is free although another machine names itself: its lock does not
// arrive here, or the folder was restored from a backup or moved.
func TestAnotherMachine(t *testing.T) {
	t.Parallel()
	t.Run("alive", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		take(t, dir, Options{Beat: 100 * time.Millisecond, me: elsewhere, lock: func(*os.File) (bool, error) { return true, nil }})
		if o := held(t, dir, Options{}); o.PID != 7 || o.Host != "other" {
			t.Fatalf("%+v", o)
		}
	})
	t.Run("gone", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		o := elsewhere()
		o.Token, o.EveryMs, o.Beat = "x", 100, 41
		raw, _ := json.Marshal(o)
		if err := os.WriteFile(filepath.Join(dir, File), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		take(t, dir, Options{})
	})
	t.Run("a disk without locks", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		first := take(t, dir, Options{Beat: 100 * time.Millisecond, lock: noLocks})
		held(t, dir, Options{lock: noLocks})
		first.Release()
		take(t, dir, Options{lock: noLocks})
	})
}

// What a power cut or a stray edit leaves in the file never keeps Kild from starting.
func TestDamagedFile(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"", "\x00\x00\x00\x00", "{\"pid\": 4", "null", strings.Repeat("x", 100_000)} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, File), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		l := take(t, dir, Options{})
		if o, err := read(filepath.Join(dir, File)); err != nil || o.PID != os.Getpid() {
			t.Fatalf("%.10q: %+v %v", raw, o, err)
		}
		l.Release()
	}
}

// Somebody took over all the same: this one is told, and does not wipe their name.
// The address is the one the server got in the end, not the one it was going to try.
func TestListening(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	l := take(t, dir, Options{Listen: ":7680", Beat: time.Hour})
	l.Listening("[::]:9000")
	if now, err := read(filepath.Join(dir, File)); err != nil || now.Listen != "[::]:9000" {
		t.Fatalf("%+v %v", now, err)
	}
	l.Release()
	l.Listening(":1")
	if now, _ := read(filepath.Join(dir, File)); now.Token != "" {
		t.Fatalf("a released folder has an owner again: %+v", now)
	}
}

func TestLost(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	l := take(t, dir, Options{Beat: 50 * time.Millisecond})
	o := elsewhere()
	o.Token = "theirs"
	raw, _ := json.Marshal(o)
	if err := os.WriteFile(filepath.Join(dir, File), append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case by := <-l.Lost():
		if by.PID != 7 {
			t.Fatalf("%+v", by)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("it never noticed")
	}
	l.Release()
	if now, _ := read(filepath.Join(dir, File)); now.Token != "theirs" {
		t.Fatalf("%+v", now)
	}
}

func TestUnlocked(t *testing.T) {
	t.Parallel()
	f, err := os.Create(filepath.Join(t.TempDir(), "x"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if ok, err := helpers.TryLock(f); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if _, err := f.WriteString("readable"); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(f.Name()); err != nil || string(raw) != "readable" {
		t.Fatalf("a locked file can't be read: %q %v", raw, err)
	}
}
