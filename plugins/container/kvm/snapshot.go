package kvm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Snapshots of a machine's disk, never of its memory. Incus takes one while
// the machine runs and holds nothing still inside, so the disk would be as
// after a power cut. With the guest agent the file systems are frozen for that
// moment, as QEMU's own agent does it (fsfreeze), and the snapshot is clean.

// exportSnapshot begins the names of the snapshots that backups are read from.
const exportSnapshot = "kild-tmp-"

// splitID is the machine and the name in a checkpoint's id.
func splitID(id string) (handle, name string, err error) {
	handle, name, _ = strings.Cut(id, ".")
	if !handlePattern.MatchString(handle) {
		return "", "", noMachine(handle)
	}
	if !snapPattern.MatchString(name) || strings.HasPrefix(name, exportSnapshot) {
		return "", "", connect.NewError(connect.CodeInvalidArgument, errors.New("a snapshot's name has letters, digits and '-', two to 63 of them, and does not begin with "+exportSnapshot))
	}
	return handle, name, nil
}

// freezeScript holds every file system that is written to until its input
// ends, or for %d seconds: a machine must never stay frozen because the server
// is slow or gone. Whoever thaws first wins, and "held" says it was not the clock.
const freezeScript = `set -f
fs= seen=
while read -r dev mnt type opts rest; do
  case $type in ext2|ext3|ext4|xfs|btrfs|f2fs) ;; *) continue ;; esac
  case ,$opts, in *,rw,*) ;; *) continue ;; esac
  case " $seen " in *" $dev "*) continue ;; esac
  case $mnt in *\\*) echo "a mount point has a space in its name"; exit 1 ;; esac
  seen="$seen $dev" fs="$mnt $fs"
done </proc/mounts
[ -n "$fs" ] || { echo "no file system here can be held"; exit 1; }
command -v fsfreeze >/dev/null || { echo "the program fsfreeze is not there (package util-linux, on Alpine util-linux-misc)"; exit 1; }
sync
thaw() { ok=1; for m in $fs; do fsfreeze -u "$m" 2>/dev/null || ok=0; done; }
run=
command -v setsid >/dev/null && run=setsid
$run sh -c 'sleep "$0"; for m; do fsfreeze -u "$m"; done' %d $fs </dev/null >/dev/null 2>&1 &
clock=$!
trap thaw HUP INT TERM
for m in $fs; do
  fsfreeze -f "$m" 2>/dev/null || { thaw; kill $clock; echo "fsfreeze failed for $m"; exit 1; }
done
echo frozen
read -r _
thaw
kill $clock 2>/dev/null
[ $ok = 1 ] && echo held
exit 0
`

// freeze holds a machine's writes. release lets them go, and says whether they
// were held until then. An error means that nothing is held.
func (c *client) freeze(ctx context.Context, handle string, limit, patience time.Duration) (release func() bool, _ error) {
	ctx, cancel := context.WithCancel(ctx)
	s, err := c.exec(ctx, handle, execBody{Command: []string{"sh", "-c", fmt.Sprintf(freezeScript, int(limit.Seconds()))}})
	if err != nil {
		cancel()
		return nil, err
	}
	lines := make(chan string, 8)
	go func() {
		defer close(lines)
		var rest string
		_ = s.read(ctx, s.out, func(p []byte) error {
			rest += string(p[:min(len(p), 4096)])
			for {
				l, more, ok := strings.Cut(rest, "\n")
				if !ok {
					return nil
				}
				rest = more
				select {
				case lines <- l:
				default:
				}
			}
		})
	}()
	go func() { _ = s.read(ctx, s.errs, func([]byte) error { return nil }) }()
	next := func(wait time.Duration) string {
		select {
		case l := <-lines:
			return l
		case <-time.After(wait):
			return "it took too long"
		}
	}
	end := func() bool {
		// The end of its input lets go; if even that is lost, its own clock does.
		_ = s.closeInput(ctx)
		held := next(patience) == "held"
		s.close()
		cancel()
		return held
	}
	if l := next(limit); l != "frozen" {
		end()
		return nil, errors.New(l)
	}
	return end, nil
}

// snapshot takes one. clean: the disk is as after a proper shutdown. It needs the lock.
func (b *backend) snapshot(ctx context.Context, cl *client, in *instance, m *machine, name string) (clean bool, _ error) {
	if m.Restoring != "" && !in.on() {
		return false, halfRestored(m)
	}
	c := b.cfg.Get()
	release := func() bool { return m.Stop == stopAsked || m.Stop == stopGuest }
	if in.on() {
		why := errors.New("its guest agent does not answer")
		release = func() bool { return false }
		if in.State != nil && in.State.Processes >= 0 {
			var f func() bool
			if f, why = cl.freeze(ctx, m.Handle, secs(c.FreezeTimeout), secs(c.GuestTimeout)); why == nil {
				release = f
			}
		}
		if why != nil {
			b.log(m.Handle, "The snapshot "+name+" is taken without holding the machine's writes: "+text(why))
		}
	}
	err := cl.run(ctx, http.MethodPost, cl.instanceURL(nil, m.Handle, "snapshots"), map[string]any{"name": name, "stateful": false})
	clean = release()
	return clean && err == nil, err
}

// steady is a machine that is there and not being made.
func (b *backend) steady(ctx context.Context, cl *client, handle string) (*instance, *machine, error) {
	b.mu.Lock()
	mk := b.making[handle]
	busy := mk != nil && !mk.failed()
	b.mu.Unlock()
	if busy {
		return nil, nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("the machine is still being made. Try again when it runs"))
	}
	return b.get(ctx, cl, handle)
}

func (b *backend) Checkpoint(ctx context.Context, req *connect.Request[containerv1.CheckpointRequest]) (*connect.Response[containerv1.CheckpointResponse], error) {
	began := time.Now()
	res, err := func() (*containerv1.CheckpointResponse, error) {
		cl, err := b.conn()
		if err != nil {
			return nil, err
		}
		handle, name, err := splitID(req.Msg.CheckpointId)
		if err != nil {
			return nil, err
		}
		if !req.Msg.LeaveRunning {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("a virtual machine's snapshot has its disk and not its memory, so it cannot be paused with one: set leave_running"))
		}
		unlock, err := b.lock(ctx, handle)
		if err != nil {
			return nil, err
		}
		defer unlock()
		ctx, cancel := b.detached(ctx)
		defer cancel()
		in, m, err := b.steady(ctx, cl, handle)
		if err != nil {
			return nil, err
		}
		if in.has(name) {
			return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("this machine has a snapshot named %s already. Take another name, or delete that one first", name))
		}
		clean, err := b.snapshot(ctx, cl, in, m, name)
		if err != nil {
			return nil, err
		}
		if in, m, err = b.get(ctx, cl, handle); err != nil {
			return nil, err
		}
		m.Clean = slices.DeleteFunc(m.Clean, func(n string) bool { return n == name || !in.has(n) })
		if clean {
			m.Clean = append(m.Clean, name)
		}
		if err := b.mark(ctx, cl, in, m); err != nil {
			return nil, err
		}
		b.log(handle, "Snapshot "+name+" taken")
		if in, m, err = b.get(ctx, cl, handle); err != nil {
			return nil, err
		}
		w := b.describe(in, m)
		b.tell(w, true)
		info := &containerv1.CheckpointInfo{Id: req.Msg.CheckpointId, Handle: handle, Kind: containerv1.Checkpoint_CHECKPOINT_FS, Clean: clean, CreatedAtMs: began.UnixMilli(), DurationMs: time.Since(began).Milliseconds()}
		for _, s := range w.Vm.Snapshots {
			if s.Name == name {
				info.SizeBytes, info.CreatedAtMs = s.SizeBytes, s.CreatedAtMs
			}
		}
		return &containerv1.CheckpointResponse{Checkpoint: info, Workload: w}, nil
	}()
	if err != nil {
		return nil, answer(err)
	}
	return connect.NewResponse(res), nil
}

func (in *instance) has(snapshot string) bool {
	return slices.ContainsFunc(in.Snapshots, func(s instanceSnapshot) bool { return s.Name == snapshot })
}

func (b *backend) Restore(ctx context.Context, req *connect.Request[containerv1.RestoreRequest]) (*connect.Response[containerv1.RestoreResponse], error) {
	w, err := b.restore(ctx, req.Msg.CheckpointId)
	if err != nil {
		return nil, answer(err)
	}
	return connect.NewResponse(&containerv1.RestoreResponse{Workload: w}), nil
}

// halfRestored: a snapshot was being put back, and that did not end well. Incus
// writes the disk first, so nobody knows what is on it: starting it, or keeping
// it as a snapshot or a backup, could pass off a broken disk as a good one.
func halfRestored(m *machine) error {
	return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the snapshot %[1]s was being put back on this machine's disk, and that did not come to its end, so the disk may be part old and part new. Kild leaves the machine off. Restore %[1]s again, or another snapshot. "+
		"What to do when none can be put back: %[2]s#a-restore-broke-off", m.Restoring, guide))
}

// restore puts the disk back and leaves the machine off. Everything that can
// refuse it is asked before its power is cut.
func (b *backend) restore(ctx context.Context, id string) (*containerv1.Workload, error) {
	cl, err := b.conn()
	if err != nil {
		return nil, err
	}
	handle, name, err := splitID(id)
	if err != nil {
		return nil, err
	}
	unlock, err := b.lock(ctx, handle)
	if err != nil {
		return nil, err
	}
	defer unlock()
	ctx, cancel := b.detached(ctx)
	defer cancel()
	in, m, err := b.steady(ctx, cl, handle)
	if err != nil {
		return nil, err
	}
	at := slices.IndexFunc(in.Snapshots, func(s instanceSnapshot) bool { return s.Name == name })
	if at < 0 {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("this machine has no snapshot named %s any more", name))
	}
	var p pool
	if _, err := cl.call(ctx, http.MethodGet, cl.url(nil, "storage-pools", m.Pool), nil, &p); err != nil {
		return nil, err
	}
	if p.Driver == "zfs" || p.Driver == "lvmcluster" {
		var newer []string
		for _, s := range in.Snapshots {
			if s.CreatedAt.After(in.Snapshots[at].CreatedAt) {
				if strings.HasPrefix(s.Name, exportSnapshot) {
					return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("a backup of this machine is being made, from a snapshot that is newer than this one. Try again when it has ended. Nothing was changed"))
				}
				newer = append(newer, s.Name)
			}
		}
		if len(newer) > 0 {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the machine's disk is on %s, which can only go back to its newest snapshot, and newer than %s are: %s. Nothing was changed. Delete those first, or go back to %s. %s#snapshots",
				map[string]string{"zfs": "ZFS", "lvmcluster": "clustered LVM"}[p.Driver], name, strings.Join(newer, ", "), newer[len(newer)-1], guide))
		}
	}
	ran := !in.off()
	if ran {
		b.log(handle, "Cutting its power to put the snapshot "+name+" back")
		if err := b.powerOff(ctx, cl, handle, secs(b.cfg.Get().StartTimeout), true); err != nil {
			return nil, err
		}
	}
	// Written before, so that also a server that goes off in the middle leaves
	// it. It goes with the configuration that comes back when this has worked.
	was := m.clone()
	if m.Restoring = name; ran {
		m.Stop = stopForced
	}
	if err := b.mark(ctx, cl, in, m); err != nil {
		return nil, err
	}
	op, err := cl.call(ctx, http.MethodPut, cl.instanceURL(nil, handle), map[string]string{"restore": name}, nil)
	var refused *apiError
	untouched := errors.As(err, &refused) // Incus began nothing
	if err == nil && op != nil {
		_, err = cl.wait(ctx, op.ID, nil)
	}
	if err != nil {
		b.log(handle, "The snapshot "+name+" could not be put back: "+text(err))
		if untouched && was.Restoring == "" {
			m.Restoring, m.Stop = "", was.Stop
			if in, _, gerr := b.get(ctx, cl, handle); gerr != nil {
				b.log(handle, "It stays off: "+text(gerr))
			} else if serr := b.mark(ctx, cl, in, m); serr != nil {
				b.log(handle, "It stays off: "+text(serr))
			} else if ran {
				if serr := b.start(ctx, cl, m); serr != nil {
					b.log(handle, "It could not be started again: "+text(serr))
				}
			}
			return nil, err
		}
		if w, werr := b.one(ctx, cl, handle); werr == nil {
			b.tell(w, true)
		}
		return nil, connect.NewError(connect.CodeOf(answer(err)), errors.New(join(text(err), text(halfRestored(m)))))
	}
	// The configuration of that time came back with the disk: labels, size and
	// network are what they are now, and so is the list of clean snapshots.
	if in, _, err = b.get(ctx, cl, handle); err != nil {
		return nil, err
	}
	if !in.off() { // Incus starts a machine again that ran before
		if err := b.powerOff(ctx, cl, handle, secs(b.cfg.Get().StartTimeout), true); err != nil {
			return nil, err
		}
	}
	if m.Stop, m.Restoring = stopForced, ""; slices.Contains(m.Clean, name) {
		m.Stop = stopAsked // a snapshot of it is clean again
	}
	if err := b.save(ctx, cl, in, m); err != nil {
		return nil, fmt.Errorf("the disk was put back, but not the machine's settings of now. Deploy it again, which sets them: %w", err)
	}
	netns := ""
	if m.Net != nil {
		netns = m.Net.Netns
	}
	b.unwire(ctx, handle, netns)
	b.log(handle, "Its disk is as it was in the snapshot "+name)
	if in, m, err = b.get(ctx, cl, handle); err != nil {
		return nil, err
	}
	w := b.describe(in, m)
	b.tell(w, true)
	return w, nil
}

func (b *backend) DeleteCheckpoint(ctx context.Context, req *connect.Request[containerv1.DeleteCheckpointRequest]) (*connect.Response[containerv1.DeleteCheckpointResponse], error) {
	err := func() error {
		cl, err := b.conn()
		if err != nil {
			return err
		}
		handle, name, err := splitID(req.Msg.CheckpointId)
		if err != nil {
			return err
		}
		unlock, err := b.lock(ctx, handle)
		if err != nil {
			return err
		}
		defer unlock()
		ctx, cancel := b.detached(ctx)
		defer cancel()
		in, m, err := b.steady(ctx, cl, handle)
		if err != nil {
			return err
		}
		if in.has(name) {
			if err := cl.run(ctx, http.MethodDelete, cl.instanceURL(nil, handle, "snapshots", name), nil); err != nil && !isCode(err, http.StatusNotFound) {
				return err
			}
			b.log(handle, "Snapshot "+name+" deleted")
		}
		if slices.Contains(m.Clean, name) {
			m.Clean = slices.DeleteFunc(m.Clean, func(n string) bool { return n == name })
			if err := b.mark(ctx, cl, in, m); err != nil {
				return err
			}
		}
		if w, err := b.one(ctx, cl, handle); err == nil {
			b.tell(w, false)
		}
		return nil
	}()
	if err != nil {
		return nil, answer(err)
	}
	return connect.NewResponse(&containerv1.DeleteCheckpointResponse{}), nil
}
