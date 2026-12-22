package dir

import (
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"

	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

// The parts of a volume that do not depend on how its data is stored, shared
// with v/image: meta.json and the single-writer lease.

// WriteMeta writes m to volumeDir/meta.json, atomically, and returns once it
// is on the disk.
func WriteMeta(volumeDir string, m *Meta) error { return writeMetaIn(volumeDir, m) }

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
	v := &volumev1.Volume{VolumeId: m.VolumeID, Kind: kind, SizeBytes: m.SizeBytes, CreatedAtMs: m.CreatedMs, Labels: m.Labels, Generation: m.Generation}
	if m.Lease != nil {
		v.Lease = &volumev1.Lease{WorkloadId: m.Lease.WorkloadID, Generation: m.Lease.Generation, AcquiredAtMs: m.Lease.AcquiredMs}
	}
	return v
}
