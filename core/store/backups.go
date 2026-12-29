package store

import (
	"encoding/json"
	"time"
)

// Backup catalog types (P2 backup agent, core/backup). The JSON shapes are
// the API views and the live event payloads (backup.*, restore.*,
// backup_destination.*, backup_policy.updated), so a client merges an event
// into its cache without refetching.

// BackupDestination is where backup objects are written.
type BackupDestination struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Kind      string          `json:"kind" enum:"local,s3,bucket"`
	Config    json.RawMessage `json:"config" doc:"Kind-specific settings. Secret fields are sealed at rest and shown as \"set\" or \"unset\"."`
	IsDefault bool            `json:"isDefault"`
	CreatedAt time.Time       `json:"createdAt"`
	UpdatedAt time.Time       `json:"updatedAt"`
}

// BackupUsage is what a destination holds according to the catalog.
type BackupUsage struct {
	Bytes int64 `json:"bytes"`
	Count int   `json:"count"`
}

// BackupRetention is a policy's keep-* rules (core/backup.Retention).
type BackupRetention struct {
	KeepLast int `json:"keepLast" minimum:"0" maximum:"10000"`
	Hourly   int `json:"hourly" minimum:"0" maximum:"10000"`
	Daily    int `json:"daily" minimum:"0" maximum:"10000"`
	Weekly   int `json:"weekly" minimum:"0" maximum:"10000"`
	Monthly  int `json:"monthly" minimum:"0" maximum:"10000"`
}

// BackupRestoreTest schedules restore tests for a resource.
type BackupRestoreTest struct {
	Enabled  bool   `json:"enabled"`
	Schedule string `json:"schedule" doc:"Five-field cron or @weekly…; empty = backup.restore_test.schedule."`
}

// BackupPolicy is an explicit backup policy of one resource in one
// environment. Resources without one inherit the backup.* defaults.
type BackupPolicy struct {
	EnvironmentID string            `json:"environmentId"`
	ResourceID    string            `json:"resourceId"`
	Enabled       bool              `json:"enabled"`
	Schedule      string            `json:"schedule" doc:"Five-field cron (minute hour day month weekday) or @daily, @hourly…"`
	Timezone      string            `json:"timezone" doc:"IANA name, e.g. Europe/Rome; empty = backup.schedule.timezone."`
	Retention     BackupRetention   `json:"retention"`
	DestinationID string            `json:"destinationId" doc:"Empty = the default destination."`
	Method        string            `json:"method" enum:"auto,dump,archive,snapshot"`
	RestoreTest   BackupRestoreTest `json:"restoreTest"`
	UpdatedAt     time.Time         `json:"updatedAt"`
}

// BackupState is a backup's lifecycle: queued → running → succeeded | failed.
type BackupState string

const (
	BackupQueued    BackupState = "queued"
	BackupRunning   BackupState = "running"
	BackupSucceeded BackupState = "succeeded"
	BackupFailed    BackupState = "failed"
)

// BackupError is a failure people can act on.
type BackupError struct {
	Code string `json:"code"`
	What string `json:"what"`
	Why  string `json:"why"`
	Fix  string `json:"fix"`
}

// BackupTestResult is the outcome of the latest restore test of a backup.
type BackupTestResult struct {
	State      string    `json:"state" enum:"queued,running,passed,failed"`
	At         time.Time `json:"at"`
	DurationMs int64     `json:"durationMs"`
	Message    string    `json:"message"`
}

// Backup is one backup run and, once it succeeded, the object it wrote.
type Backup struct {
	ID            string            `json:"id"`
	ProjectID     string            `json:"projectId"`
	EnvironmentID string            `json:"environmentId"`
	ResourceID    string            `json:"resourceId"`
	ResourceName  string            `json:"resourceName"`
	Method        string            `json:"method" enum:"dump,archive,snapshot,base" doc:"base: a Postgres base backup that point-in-time recovery starts from."`
	Engine        string            `json:"engine" doc:"postgres, mysql, mariadb, redis, mongo; empty for volume archives."`
	EngineVersion string            `json:"engineVersion,omitempty"`
	Image         string            `json:"image,omitempty" doc:"The image the source ran; restores use it when the target has none."`
	State         BackupState       `json:"state" enum:"queued,running,succeeded,failed"`
	Trigger       string            `json:"trigger" enum:"schedule,manual,pre_restore,export"`
	Note          string            `json:"note"`
	SizeBytes     int64             `json:"sizeBytes" doc:"Bytes of data before compression and encryption."`
	StoredBytes   int64             `json:"storedBytes" doc:"Bytes the object takes at the destination."`
	DestinationID string            `json:"destinationId"`
	ObjectKey     string            `json:"objectKey,omitempty"`
	KeyID         string            `json:"keyId" doc:"The master key (fingerprint) needed to restore it."`
	SHA256        string            `json:"sha256" doc:"SHA-256 of the compressed plaintext, checked on every restore."`
	Tiers         []string          `json:"tiers" doc:"Retention rules keeping it: last, hourly, daily, weekly, monthly."`
	Pinned        bool              `json:"pinned" doc:"Pinned backups are never removed by retention."`
	StartedAt     *time.Time        `json:"startedAt"`
	FinishedAt    *time.Time        `json:"finishedAt"`
	DurationMs    int64             `json:"durationMs"`
	Error         *BackupError      `json:"error"`
	RestoreTest   *BackupTestResult `json:"restoreTest"`
	Meta          map[string]string `json:"meta,omitempty" doc:"Method facts the restore verifies against (databases, file count)."`
	CreatedBy     string            `json:"createdBy,omitempty"`
	CreatedAt     time.Time         `json:"createdAt"`
	UpdatedAt     time.Time         `json:"updatedAt"`
}

// Restore states and step states.
const (
	RestorePreparing = "preparing"
	RestoreRestoring = "restoring"
	RestoreVerifying = "verifying"
	RestoreReady     = "ready"
	RestoreSwapped   = "swapped"
	RestoreFailed    = "failed"
	RestoreAborted   = "aborted"
	RestoreDone      = "done" // restore tests end here (passed or failed is on the backup)

	StepPending = "pending"
	StepRunning = "running"
	StepDone    = "done"
	StepFailed  = "failed"
	StepSkipped = "skipped"
)

// RestoreStep is one recorded step of a staged restore.
type RestoreStep struct {
	Name       string     `json:"name"`
	State      string     `json:"state" enum:"pending,running,done,failed,skipped"`
	StartedAt  *time.Time `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt"`
	Message    string     `json:"message"`
}

// Restore is a staged restore (Purpose "restore") or a restore test ("test").
type Restore struct {
	ID                  string        `json:"id"`
	Purpose             string        `json:"purpose" enum:"restore,test,upgrade,travel" doc:"upgrade: a rehearsal or a run of POST /v1/databases/{id}/upgrade. travel: a part of a run of POST /v1/environments/{id}/time-travel/runs, which alone swaps or ends it."`
	BackupID            string        `json:"backupId"`
	SourceEnvironmentID string        `json:"sourceEnvironmentId"`
	SourceResourceID    string        `json:"sourceResourceId"`
	TargetEnvironmentID string        `json:"targetEnvironmentId"`
	TargetResourceID    string        `json:"targetResourceId"`
	TargetResourceName  string        `json:"targetResourceName"`
	State               string        `json:"state" enum:"preparing,restoring,verifying,ready,swapped,failed,aborted,done"`
	Steps               []RestoreStep `json:"steps"`
	StagedVolumeID      string        `json:"stagedVolumeId" doc:"The new volume resource the data was restored into."`
	PreRestoreBackupID  string        `json:"preRestoreBackupId"`
	ChangesetID         string        `json:"changesetId"`
	Error               *BackupError  `json:"error"`
	Resumable           bool          `json:"resumable"`
	TargetTime          *time.Time    `json:"targetTime,omitempty" doc:"Point-in-time restore: every change committed before this moment is in the copy."`
	ChainID             string        `json:"chainId,omitempty" doc:"The continuous archive a point-in-time restore reads."`
	PreviewUntil        *time.Time    `json:"previewUntil,omitempty" doc:"The restored copy runs until then, to look at before swapping. Empty: it is stopped."`
	// Work is the pipeline's private state (component instances, driver
	// volume id, workload handle) so a resumed run continues where it stopped.
	Work      json.RawMessage `json:"-"`
	CreatedBy string          `json:"createdBy,omitempty"`
	CreatedAt time.Time       `json:"createdAt"`
	UpdatedAt time.Time       `json:"updatedAt"`
}

// Terminal reports a restore that will not move again on its own.
func (r *Restore) Terminal() bool {
	switch r.State {
	case RestoreSwapped, RestoreAborted, RestoreDone:
		return true
	}
	return false
}

// BackupFilter selects backups. Empty fields match everything.
type BackupFilter struct {
	EnvironmentID string
	ResourceID    string
	DestinationID string
	States        []BackupState
}

// RestoreFilter selects restores. Empty fields match everything.
type RestoreFilter struct {
	EnvironmentID string // target environment
	BackupIDs     []string
	Purpose       string
	States        []string
}
