package dir

import (
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"

	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

// The parts of a volume that do not depend on how its data is stored, shared
// with v/image: meta.json, the single-writer lease and the fence.
//
// The lease says which workload on this machine writes the volume. The fence
// says which machine does (D356): the core gives every decision about that a
// higher number, and the driver, next to the data, refuses what is older than
// the newest it has seen. That is a fencing token as Kleppmann describes it
// ("How to do distributed locking"): a lock alone does not stop a machine that
// was away and comes back, only the storage can.

// WriteMeta writes m to volumeDir/meta.json, atomically, and returns once it
// is on the disk.
func WriteMeta(volumeDir string, m *Meta) error { return writeMetaIn(volumeDir, m) }

// Attach is what AttachRequest does to m: it checks the fence, opens a closed
// volume when it may, and leases it with Acquire. changed: m has to be written,
// also when there is an error: the number counts even if somebody else holds
// the lease.
func (m *Meta) Attach(req *volumev1.AttachRequest) (changed bool, err error) {
	switch f := req.GetFence(); {
	case req.GetWorkloadId() == "":
		return m.Acquire("", false)
	case f < m.Fence:
		return false, m.oldFence(f)
	case m.Arriving || m.Closed && !req.GetReopen():
		return false, m.ClosedErr()
	case m.Closed && f == m.Fence:
		return false, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"this machine's copy of volume %s is closed since the volume was moved away, and this request is older than what would open it again (move %d). To use the volume on this machine, move it back: kild volumes move <volume> --to <node>", m.VolumeID, m.Fence))
	default:
		changed = f > m.Fence // and so for every closed volume that gets here
		m.Fence, m.Closed = f, false
	}
	leased, err := m.Acquire(req.GetWorkloadId(), req.GetTakeOver())
	return changed || leased, err
}

// Detach is what DetachRequest does to m: with a fence it closes the volume to
// everything below it, whoever holds it; without one it is Release. changed: m
// has to be written.
func (m *Meta) Detach(req *volumev1.DetachRequest) (changed bool, err error) {
	f := req.GetFence()
	switch {
	case f == 0:
		return m.Release(req.GetWorkloadId(), req.GetGeneration()), nil
	case f < m.Fence:
		return false, m.oldFence(f)
	case f == m.Fence && m.Closed && m.Lease == nil:
		return false, nil // the same call again
	}
	m.Fence, m.Closed, m.Lease = f, true, nil
	return true, nil
}

func (m *Meta) oldFence(f uint64) error {
	return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
		"this request for volume %s is older than the last time Kild chose the machine that writes it (request %d, last %d), so it is refused to keep two machines from writing the same data. "+
			"Nothing needs to be done if its service runs elsewhere; otherwise deploy the service again", m.VolumeID, f, m.Fence))
}

// ClosedErr says why nothing may use the volume here, nil when it is open.
func (m *Meta) ClosedErr() error {
	switch {
	case m.Arriving:
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"volume %s is still arriving on this machine: its copy is not complete, so nothing may start with it. Wait for the move to end; "+
				"if none is on its way, start it again (kild volumes move <volume> --to <node>). The whole data is on the machine it comes from", m.VolumeID))
	case m.Closed:
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"volume %s was moved to another machine; what is here is the old copy, closed so that the two never drift apart. "+
				"To use the volume on this machine again, move it back: kild volumes move <volume> --to <node>", m.VolumeID))
	}
	return nil
}

// Acquire leases the volume to workload. changed: m has to be written. The
// holder gets its own lease again; another one is refused unless takeOver.
func (m *Meta) Acquire(workload string, takeOver bool) (changed bool, err error) {
	switch {
	case workload == "":
		return false, connect.NewError(connect.CodeInvalidArgument, errors.New("workload id is required"))
	case m.Lease != nil && m.Lease.WorkloadID == workload:
		return false, nil
	case m.Lease != nil && !takeOver:
		return false, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"volume %s is attached to workload %s (single writer). Stop that workload first, then attach with take_over",
			m.VolumeID, m.Lease.WorkloadID))
	}
	m.Generation++
	m.Lease = &LeaseMeta{WorkloadID: workload, Generation: m.Generation, AcquiredMs: time.Now().UnixMilli()}
	return true, nil
}

// Release ends workload's lease (generation 0: whichever it has). false: a
// stale call, someone else holds the volume now or nobody does.
func (m *Meta) Release(workload string, generation uint64) bool {
	l := m.Lease
	if l == nil || l.WorkloadID != workload || generation != 0 && generation != l.Generation {
		return false
	}
	m.Lease = nil
	return true
}

// Proto is m as a Volume of the given kind ("dir", "block").
func (m *Meta) Proto(kind string) *volumev1.Volume {
	v := &volumev1.Volume{VolumeId: m.VolumeID, Kind: kind, SizeBytes: m.SizeBytes, CreatedAtMs: m.CreatedMs, Labels: m.Labels, Generation: m.Generation,
		Fence: m.Fence, Closed: m.Closed, Arriving: m.Arriving}
	if m.Lease != nil {
		v.Lease = &volumev1.Lease{WorkloadId: m.Lease.WorkloadID, Generation: m.Lease.Generation, AcquiredAtMs: m.Lease.AcquiredMs}
	}
	return v
}
