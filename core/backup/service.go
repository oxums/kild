// Package backup backs up databases and volumes and restores them, staged
// (docs/08 "Backups"): methods (a logical dump inside the database workload,
// a tar archive of a volume, a volume snapshot), destinations (a local
// directory, any S3-compatible bucket, a Kild storage component), encryption
// on by default (format.go), schedules and restic-style retention, staged
// restores that never overwrite in place, and scheduled restore tests.
//
// Designs used (cited in the commit): restic and borg (content kept per
// snapshot, forget/prune with keep-last/hourly/daily/weekly/monthly, and
// "a backup you have not restored is not a backup"); pgBackRest and WAL-G
// (logical vs physical backups, verify after backup); Litestream (continuous
// streaming without buffering whole files); Railway and Render backup UX
// (per-service schedules, restore into a new volume and review before it
// goes live); the 3-2-1 rule (a local default plus off-site S3 destinations);
// age's STREAM construction for chunked authenticated encryption.
//
// Everything runs as durable jobs (core/jobs): a backup run per resource
// (never two at once), the schedule tick, retention passes, staged restores
// and restore tests, so a crash resumes instead of losing work.
package backup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // IANA timezones on hosts without zoneinfo (Windows, distroless)

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/gen/kild/storage/v1/storagev1connect"
)

// Job kinds.
const (
	JobRun       = "backup.run"
	JobTick      = "backup.tick"
	JobScheduled = "backup.scheduled"
	JobPrune     = "backup.prune"
	JobRestore   = "backup.restore"
	JobTestSched = "backup.restore_test"
)

// Notice is a notification the service wants delivered (restore test
// failed, scheduled backup failed). Seam to core/notify.
type Notice struct {
	ProjectID, EnvironmentID, ResourceID string
	Kind                                 string // backup.failed | restore_test.failed | restore_test.passed
	Title, Body, Link                    string
	Severity                             string // info | warning | error
}

// Options wire a Service.
type Options struct {
	Store  store.Store
	Config *config.Resolver
	Jobs   *jobs.Runner // nil: nothing runs (backups stay queued)
	// Components reaches the container backend, volume driver and storage components.
	Components deploy.Components
	// Bindings resolves a resource's component instances the way a deployment
	// would (deploy.Engine.ResourceBindings); nil: only deployed resources are reachable.
	Bindings func(ctx context.Context, env *domain.Environment, doc *domain.Document, resID string) (map[string]string, error)
	Keys     MasterKeys
	DataDir  string
	Logger   *slog.Logger
	// Notify delivers notices (core/notify once it has a Send); nil: events only.
	Notify func(ctx context.Context, n Notice)
	// Lost says why a resource's current data cannot be read any more (its machine is gone, D356); nil or "": it can.
	Lost func(ctx context.Context, envID, resID string) string
	// Thaw wakes a deployment whose containers are paused while it sleeps (deploy.Engine.Thaw), for all of a run (InRun, ThawWhile); nil: there are none.
	Thaw func(ctx context.Context, d *domain.Deployment) (*domain.Deployment, error)
	// Primary is the member of a high-availability group that takes the writes
	// now (core/pgha, D360), the database's own resource when nobody knows; nil: there are no groups.
	Primary func(ctx context.Context, doc *domain.Document, resID string) string
	// Failover says that a group's primary changed since a moment, or had to
	// start again; it waits until one takes writes. nil: there are no groups.
	Failover func(ctx context.Context, envID, resID string, since time.Time) bool
	// SwapGroup puts a restored volume in place of a group's data (core/pgha); nil: there are no groups.
	SwapGroup func(ctx context.Context, tx store.Tx, s GroupSwap) error
	// Changing refuses, with store.ErrConflict, while an upgrade (core/pgupgrade)
	// or a change of its group (core/pgha) works on a database; nil: nothing does.
	Changing func(ctx context.Context, ops store.Ops, envID, resID string) error
	// RecoveryHint says where the recovery key is, for wrong-key errors.
	RecoveryHint string
}

// Service runs backups, restores and their schedules.
type Service struct {
	st    store.Store
	cfg   *config.Resolver
	jobs  *jobs.Runner
	comps deploy.Components
	o     Options
	log   *slog.Logger
	sem   chan struct{}
	logs  *runLogs
	pitr  PITR // point-in-time recovery (pitr_seam.go); nil: none

	upgrader Upgrader // Postgres major upgrades (upgrade_seam.go); nil: none

	workspaces sync.Map // project id -> workspace id
	running    sync.Map // backups and restores that run in this process: id -> chan struct{}, closed at the end
	orphanMu   sync.Mutex
	orphans    map[string]time.Time // open backups and restores without a job, since when (settleInterrupted)
}

// New builds the service and registers its job handlers.
func New(o Options) *Service {
	if o.Config == nil {
		o.Config = config.NewResolver(nil, nil)
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.RecoveryHint == "" {
		o.RecoveryHint = "the recovery file you downloaded during setup (kild-recovery-key-<key id>.txt), or <data dir>/keys/master.key on the old host"
	}
	s := &Service{st: o.Store, cfg: o.Config, jobs: o.Jobs, comps: o.Components, o: o, log: o.Logger.With("area", "backup"),
		sem: make(chan struct{}, setConcurrency.Get(o.Config, config.Instance))}
	s.logs = newRunLogs(o.DataDir, func() int { return setLogLines.Get(s.cfg, config.Instance) })
	defaultS3PartSize.Store(int64(setS3PartSize.Get(o.Config, config.Instance)))
	defaultS3MaxParallel.Store(int64(setS3Parallel.Get(o.Config, config.Instance)))
	if o.Jobs != nil {
		o.Jobs.Handle(JobRun, s.runJob)
		o.Jobs.Handle(JobTick, s.tickJob)
		o.Jobs.Handle(JobScheduled, s.scheduledJob)
		o.Jobs.Handle(JobPrune, s.pruneJob)
		o.Jobs.Handle(JobRestore, s.restoreJob)
		o.Jobs.Handle(JobTestSched, s.testScheduledJob)
	}
	return s
}

// Start books the first schedule tick (later ticks book each other). Safe to
// call on every server start: an unfinished tick is reused. Until ctx ends it
// also books them from a timer: a tick booked while the host's clock was ahead
// would otherwise be the next one, however far away, and one that could not be
// booked would be the last.
func (s *Service) Start(ctx context.Context) error {
	if s.jobs == nil {
		return nil
	}
	go func() {
		for sleepCtx(ctx, s.tickEvery()) {
			if err := s.bookTick(ctx, time.Now()); err != nil && ctx.Err() == nil {
				s.log.Warn("booking the next backup tick failed", "err", err)
			}
		}
	}()
	return s.bookTick(ctx, time.Now())
}

// acquire limits backups and restores running at once (backup.concurrency).
func (s *Service) acquire(ctx context.Context) (func(), error) {
	select {
	case s.sem <- struct{}{}:
		return func() { <-s.sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// storageConn reaches storage component instances (kind "bucket" destinations).
func (s *Service) storageConn() StorageConn {
	if s.comps == nil {
		return nil
	}
	return func(id string) (storagev1connect.StorageServiceClient, error) {
		c, err := s.comps.Conn(id)
		if err != nil {
			return nil, err
		}
		return storagev1connect.NewStorageServiceClient(c.HTTPClient, c.BaseURL), nil
	}
}

// openEnv is what destination openers get.
func (s *Service) openEnv() OpenEnv {
	return OpenEnv{DataDir: s.o.DataDir, LocalDir: setLocalDir.Get(s.cfg, config.Instance), Storage: s.storageConn()}
}

// errOf turns a failure into the stored what/why/fix.
func errOf(err error, code, what string) *store.BackupError {
	p := AsProblem(err, code, what)
	if p == nil {
		return nil
	}
	return &store.BackupError{Code: p.Code, What: p.What, Why: p.Why, Fix: p.Fix}
}

// wrongKey explains a backup encrypted with a master key this server lacks.
func (s *Service) wrongKey(keyID string, err error) *Problem {
	return problemf("wrong_key", "This backup needs another master key",
		fmt.Sprintf("It was encrypted with master key %s, which this server does not have (its key is %s). Backups never contain the master key.", keyID, s.primaryID()),
		fmt.Sprintf("Load key %s: put its recovery code in <data dir>/keys/previous/<any name>.key on this server and retry (it stays usable next to the current key). It is in %s.", keyID, s.o.RecoveryHint), err)
}

func (s *Service) primaryID() string {
	if s.o.Keys == nil {
		return "none"
	}
	id, _ := s.o.Keys.Primary()
	return id
}

// record writes an audit entry for a dangerous action in tx (core/audit),
// or does nothing when the store has no audit log (the action's own event
// is the record then).
func record(ctx context.Context, cfg *config.Resolver, tx store.Tx, e audit.Entry) error {
	if _, ok := tx.(audit.Store); !ok {
		return nil
	}
	err := audit.RecordWith(ctx, cfg, tx, e)
	if errors.Is(err, audit.ErrUnsupported) {
		return nil
	}
	return err
}

// ShortID is the confirmation for deleting a backup: its last 6 characters.
func ShortID(id string) string {
	if len(id) <= 6 {
		return id
	}
	return id[len(id)-6:]
}

func safeKey(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.' {
			return r
		}
		if r >= 'A' && r <= 'Z' {
			return r + 32
		}
		return '-'
	}, s)
}
