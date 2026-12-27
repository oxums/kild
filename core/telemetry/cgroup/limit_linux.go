//go:build linux

package cgroup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Make creates the cgroup at dir (below Root) with its limits, or sets them on
// one that is there. Errors name the limit that did not work.
func Make(dir string, set []Limit) error {
	var st unix.Statfs_t
	if err := unix.Statfs(Root, &st); err != nil || st.Type != unix.CGROUP2_SUPER_MAGIC {
		return ErrNotUnified
	}
	dir = abs(dir)
	p := Root
	for _, part := range strings.Split(strings.Trim(strings.TrimPrefix(dir, Root), "/"), "/") {
		for _, ctl := range []string{"cpu", "memory", "pids", "io"} { // one at a time: one this kernel lacks fails alone
			_ = os.WriteFile(filepath.Join(p, "cgroup.subtree_control"), []byte("+"+ctl), 0)
		}
		p = filepath.Join(p, part)
		if err := os.Mkdir(p, 0o755); err != nil && !errors.Is(err, os.ErrExist) { //nolint:gosec // as every cgroup
			return fmt.Errorf("make the cgroup: %w", err)
		}
	}
	for _, s := range set {
		if err := os.WriteFile(filepath.Join(dir, s.File), []byte(s.Value), 0); err != nil && s.Must {
			return fmt.Errorf("%s = %s: %w. Is the %s controller on? cat /sys/fs/cgroup/cgroup.controllers must list it",
				s.File, s.Value, err, s.File[:strings.IndexByte(s.File, '.')])
		}
	}
	return nil
}

// Move puts a process, and what it starts from now on, into the cgroup at dir.
func Move(dir string, pid int) error {
	return os.WriteFile(filepath.Join(abs(dir), "cgroup.procs"), []byte(strconv.Itoa(pid)), 0)
}

// End kills everything in the cgroup and below it and removes them. Nothing
// there is not an error.
func End(dir string, limit time.Duration) error {
	dir = abs(dir)
	deadline := time.Now().Add(limit)
	for {
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		all := tree(dir)
		if err := os.WriteFile(filepath.Join(dir, "cgroup.kill"), []byte("1"), 0); err != nil { // before Linux 5.14
			for _, d := range all {
				KillEach(d)
			}
		}
		var err error
		for _, d := range slices.Backward(all) { // the deepest first
			err = os.Remove(d)
		}
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the processes in it did not end within %s (%s: %w). One that waits for a disk cannot be killed: look at `dmesg` and at the disk", limit, dir, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// tree is dir and every cgroup below it, parents first.
func tree(dir string) (out []string) {
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			out = append(out, p)
		}
		return nil // one that is gone already is fine
	})
	return out
}

// KillEach kills the members one by one. A pidfd names one process for good;
// whether it still is a member is asked again after it was opened, so a number
// that went to another process in between is left alone.
func KillEach(dir string) {
	members := func() []string {
		b, _ := os.ReadFile(filepath.Join(abs(dir), "cgroup.procs"))
		return strings.Fields(string(b))
	}
	for _, l := range members() {
		pid, err := strconv.Atoi(l)
		if err != nil || pid <= 0 {
			continue
		}
		fd, err := unix.PidfdOpen(pid, 0)
		if err != nil {
			continue
		}
		if slices.Contains(members(), l) {
			_ = unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0)
		}
		_ = unix.Close(fd)
	}
}
