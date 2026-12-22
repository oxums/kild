package store

import (
	"encoding/json"
	"time"
)

// Placement and volume leases (D356): which machine a replica runs on and
// which machine may write a volume. Neither has rows while Kild runs on one
// machine: what has no row is on the server's own.

// Placement says where one workload of a deployment runs.
type Placement struct {
	Workload      string // the backend's workload id, dep_…-0
	DeploymentID  string
	EnvironmentID string
	ResourceID    string
	Replica       int    // from 0; -1: a cron run, a pre-deploy or a one-off command
	Node          string // "server", or a node's id; "" while it waits for one
	Backend       string // the container backend's instance name on that machine, "container"
	Bound         bool   // it mounts a volume, so it cannot run anywhere else
	// Generation grows with every new decision about this workload, so a copy
	// that an older one started is known for what it is.
	Generation uint64
	State      string
	Detail     json.RawMessage // why it is there (core/placement.Why)
	UpdatedAt  time.Time
}

// LeaseGone is the State of a deleted volume's lease: no machine has it, and
// the row stays until the copies that are left on some are deleted too.
const LeaseGone = "gone"

// VolumeLease says which machine holds a volume's data and may write it. The
// generation is the fence volume drivers check (kild.volume.v1 Attach).
type VolumeLease struct {
	Volume        string // the driver's id of the volume
	EnvironmentID string
	ResourceID    string
	Node          string
	Generation    uint64
	State         string
	Detail        json.RawMessage // copies kept elsewhere, what a move is doing (core/placement)
	UpdatedAt     time.Time
}
