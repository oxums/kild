package kvm

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Stop shuts a machine down. One that does not listen runs on, unless the
// caller cuts its power (Force) or its resource is gone (Retire).
func (b *backend) Stop(ctx context.Context, req *connect.Request[containerv1.StopRequest]) (*connect.Response[containerv1.StopResponse], error) {
	w, err := b.stop(ctx, req.Msg)
	if err != nil {
		return nil, answer(err)
	}
	return connect.NewResponse(&containerv1.StopResponse{Workload: w}), nil
}

func (b *backend) stop(ctx context.Context, q *containerv1.StopRequest) (*containerv1.Workload, error) {
	cl, err := b.conn()
	if err != nil {
		return nil, err
	}
	if !handlePattern.MatchString(q.Handle) {
		return nil, noMachine(q.Handle)
	}
	limit := secs(b.cfg.Get().StartTimeout)
	forced := false
	if q.Force { // before the lock: somebody may hold it who waits for this very machine to shut down
		in, _, err := b.get(ctx, cl, q.Handle)
		if err != nil && !isMissing(err) {
			return nil, err
		}
		if err == nil && !in.off() {
			d, cancel := b.detached(ctx)
			err := b.powerOff(d, cl, q.Handle, limit, true)
			cancel()
			if err != nil {
				return nil, err
			}
			forced = true
		}
	}
	unlock, err := b.lock(ctx, q.Handle)
	if err != nil {
		return nil, err
	}
	defer unlock()
	ctx, cancel := b.detached(ctx) // the reason has to be written, whoever still waits
	defer cancel()
	in, m, err := b.get(ctx, cl, q.Handle)
	if err != nil && !isMissing(err) {
		return nil, err
	}
	b.mu.Lock()
	if mk := b.making[q.Handle]; mk != nil {
		if mk.retired == 0 || !q.Retire {
			mk.retired = retiredAt(q.Retire)
		}
		if !mk.failed() || err != nil { // it is made to its end, so that what was downloaded is not lost, and stays off
			mk.off = true
			w := mk.workload(q.Handle)
			b.mu.Unlock()
			return w, nil
		}
		delete(b.making, q.Handle)
	}
	b.mu.Unlock()
	if err != nil {
		return nil, err
	}
	was := !in.off()
	if was {
		wait := ms(int(q.GracePeriodMs))
		if wait == 0 {
			wait = secs(b.cfg.Get().StopTimeout)
		}
		if q.Force { // whoever had the lock started it again
			wait, forced = limit, true
		}
		err := b.powerOff(ctx, cl, q.Handle, wait, q.Force)
		if connect.CodeOf(err) == connect.CodeAborted && q.Retire {
			b.log(q.Handle, "It did not shut down when it was asked, and it was deleted: cutting its power")
			forced = true
			err = b.powerOff(ctx, cl, q.Handle, limit, true)
		}
		if err != nil {
			return nil, err
		}
		if in, m, err = b.get(ctx, cl, q.Handle); err != nil {
			return nil, err
		}
	}
	switch {
	case forced:
		m.Stop = stopForced
	case was || m.Stop == "":
		m.Stop = stopAsked
	}
	if m.Retired == 0 || !q.Retire { // a stop without it says that somebody has the machine again
		m.Retired = retiredAt(q.Retire)
	}
	if err := b.mark(ctx, cl, in, m); err != nil {
		return nil, err
	}
	netns := ""
	if m.Net != nil {
		netns = m.Net.Netns
	}
	b.unwire(ctx, m.Handle, netns)
	if forced {
		b.log(m.Handle, "Its power was cut")
	} else if was {
		b.log(m.Handle, "Shut down")
	}
	if in, m, err = b.get(ctx, cl, q.Handle); err != nil {
		return nil, err
	}
	w := b.describe(in, m)
	b.tell(w, was || forced)
	return w, nil
}

func retiredAt(retire bool) int64 {
	if !retire {
		return 0
	}
	return time.Now().UnixMilli()
}

// Delete is the only thing that removes a disk somebody used.
func (b *backend) Delete(ctx context.Context, req *connect.Request[containerv1.DeleteRequest]) (*connect.Response[containerv1.DeleteResponse], error) {
	if err := b.remove(ctx, req.Msg.Handle); err != nil {
		return nil, answer(err)
	}
	return connect.NewResponse(&containerv1.DeleteResponse{}), nil
}

func (b *backend) remove(ctx context.Context, handle string) error {
	cl, err := b.conn()
	if err != nil {
		return err
	}
	if !handlePattern.MatchString(handle) {
		return noMachine(handle)
	}
	unlock, err := b.lock(ctx, handle)
	if err != nil {
		return err
	}
	defer unlock()
	ctx, cancel := b.detached(ctx)
	defer cancel()
	b.mu.Lock()
	mk := b.making[handle]
	delete(b.making, handle)
	b.mu.Unlock()
	limit := secs(b.cfg.Get().StartTimeout)
	if mk != nil {
		mk.cancel() // which ends what Incus does for it
		<-mk.done
		wait, cancel := context.WithTimeout(ctx, limit)
		if op, err := cl.find(wait, handle, "creating instance"); err == nil && op != nil && op.StatusCode < opOK {
			_, _ = cl.wait(wait, op.ID, nil)
		}
		cancel()
	}
	in, m, err := b.get(ctx, cl, handle)
	switch {
	case isMissing(err) && in == nil && mk != nil: // nothing of it was made yet
	case err != nil:
		return err
	default:
		if !in.off() {
			if err := b.powerOff(ctx, cl, handle, limit, true); err != nil {
				return err
			}
		}
		if err := cl.run(ctx, http.MethodDelete, cl.instanceURL(nil, handle), nil); err != nil && !isCode(err, http.StatusNotFound) {
			return fmt.Errorf("the machine is off, but could not be deleted: %w", err)
		}
	}
	netns := ""
	if m != nil && m.Net != nil {
		netns = m.Net.Netns
	}
	b.unwire(ctx, handle, netns)
	b.gone(handle)
	if p := b.logPath(handle); p != "" {
		b.logMu.Lock()
		_ = os.RemoveAll(filepath.Dir(p))
		b.logMu.Unlock()
	}
	b.env.Logger.Info("deleted", "machine", handle)
	return nil
}
