package dr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/keep"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

// RecordKind is the store record kind of instance exports (ids "iex_…").
const RecordKind = "dr.iex"

// Export states.
const (
	StateQueued    = "queued"
	StateRunning   = "running"
	StateSucceeded = "succeeded"
	StateFailed    = "failed"
)

// Live events on the instance topic (admins only, see authz.Event).
const (
	EvQueued    = "instance_export.queued"
	EvStarted   = "instance_export.started"
	EvProgress  = "instance_export.progress"
	EvSucceeded = "instance_export.succeeded"
	EvFailed    = "instance_export.failed"
	EvDeleted   = "instance_export.deleted"
)

// ExportView is one server-side instance export.
type ExportView struct {
	ID                   string     `json:"id"`
	State                string     `json:"state" enum:"queued,running,succeeded,failed"`
	Trigger              string     `json:"trigger" enum:"manual,schedule" doc:"Who started it."`
	IncludeVolumes       bool       `json:"includeVolumes"`
	IncludeConfigSecrets bool       `json:"includeConfigSecrets"`
	HasPassphrase        bool       `json:"hasPassphrase" doc:"A passphrase also opens it."`
	SizeBytes            int64      `json:"sizeBytes"`
	SHA256               string     `json:"sha256,omitempty"`
	KeyID                string     `json:"keyId" doc:"Master key id that opens it: its recovery key is kild-recovery-key-<keyId>.txt."`
	FileName             string     `json:"fileName"`
	CreatedAt            time.Time  `json:"createdAt"`
	FinishedAt           *time.Time `json:"finishedAt,omitempty"`
	CreatedBy            string     `json:"createdBy,omitempty" doc:"User id; empty for scheduled exports."`
	Error                *Error     `json:"error,omitempty"`
	ImportCommand        string     `json:"importCommand,omitempty" doc:"The command that restores it on a fresh host."`
	Progress             *Progress  `json:"progress,omitempty" doc:"While running: the current phase."`
	SchemaVersion        int64      `json:"schemaVersion,omitempty"`
	Sizes                *Sizes     `json:"sizes,omitempty" doc:"Uncompressed bytes per part, tables and rows."`
	Redacted             []string   `json:"redacted,omitempty" doc:"instance.yaml settings left out (secrets)."`
}

// CreateExport is what a new export includes.
type CreateExport struct {
	IncludeVolumes       bool   `json:"includeVolumes,omitempty"`
	IncludeConfigSecrets bool   `json:"includeConfigSecrets,omitempty"`
	Passphrase           string `json:"passphrase,omitempty" doc:"Also let this passphrase open the export (scrypt). Never stored; the master key is still needed to restore secrets."`
}

// ServiceOptions wires a Service.
type ServiceOptions struct {
	Store   *sqlite.Store
	Config  *config.Resolver
	Keys    *secrets.Keyring
	DataDir string
	Version string
	Logger  *slog.Logger
	Volumes VolumeSource // nil: includeVolumes is refused with an explanation
}

// Service runs server-side instance exports: one at a time, kept in
// backup.instance.dir with retention, optionally on a schedule.
type Service struct {
	o    ServiceOptions
	run  sync.Mutex // one export at a time
	wg   sync.WaitGroup
	ctx  context.Context
	stop context.CancelFunc
}

// NewService builds the service; call Start to recover and schedule.
func NewService(o ServiceOptions) *Service {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	s := &Service{o: o}
	s.ctx, s.stop = context.WithCancel(context.Background())
	return s
}

// Dir is where exports are kept.
func (s *Service) Dir() string {
	if d := SetExportDir.Get(s.o.Config, config.Instance); d != "" {
		return d
	}
	return filepath.Join(s.o.DataDir, "backups", "instance")
}

// Start fails exports a previous server left unfinished, removes their
// partial files and runs the schedule until ctx ends.
func (s *Service) Start(ctx context.Context) {
	s.ctx, s.stop = context.WithCancel(ctx)
	list, err := s.all(ctx)
	if err != nil {
		s.o.Logger.Warn("instance exports: recover", "err", err)
	}
	for _, v := range list {
		if v.State == StateQueued || v.State == StateRunning {
			s.finish(ctx, v, nil, &Error{Code: "interrupted", What: "The export was interrupted", Why: "The server stopped while it ran.", Fix: "Start a new export."})
		}
	}
	parts, _ := filepath.Glob(filepath.Join(s.Dir(), "*"+Ext+".part"))
	for _, p := range parts {
		_ = os.Remove(p) // leftovers of an interrupted export
	}
	s.wg.Add(1)
	go func() { defer s.wg.Done(); s.schedule(s.ctx) }()
}

// Stop cancels a running export and waits for it.
func (s *Service) Stop() {
	s.stop()
	s.wg.Wait()
}

// schedule starts an export whenever backup.instance.schedule fires; the
// setting is re-read every tick, so changes apply without a restart.
func (s *Service) schedule(ctx context.Context) {
	last := time.Now()
	t := time.NewTicker(30 * time.Second) // cron has minute resolution
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			expr := strings.TrimSpace(SetExportSchedule.Get(s.o.Config, config.Instance))
			if expr == "" {
				last = now
				continue
			}
			sched, err := cron.ParseStandard(expr)
			if err != nil {
				s.o.Logger.Error("instance exports: backup.instance.schedule is not a cron expression; scheduled exports are off until it is fixed", "value", expr, "err", err)
				last = now
				continue
			}
			if !sched.Next(last).After(now) {
				if _, err := s.Create(ctx, "", "schedule", CreateExport{}); err != nil {
					s.o.Logger.Error("instance exports: scheduled export", "err", err)
				}
			}
			last = now
		}
	}
}

func toView(r *store.Record) (*ExportView, error) {
	v := &ExportView{}
	if err := json.Unmarshal(r.Data, v); err != nil {
		return nil, err
	}
	v.ID, v.CreatedAt = r.ID, r.CreatedAt
	return v, nil
}

func (s *Service) put(ctx context.Context, v *ExportView, event string, entry *audit.Entry) error {
	raw, _ := json.Marshal(v)
	return s.o.Store.Tx(ctx, func(tx store.Tx) error {
		r := &store.Record{Kind: RecordKind, ID: v.ID, Scope: "instance", Data: raw, CreatedAt: v.CreatedAt}
		if err := tx.PutRecord(ctx, r); err != nil {
			return err
		}
		v.ID, v.CreatedAt = r.ID, r.CreatedAt
		if entry != nil {
			entry.TargetKind, entry.TargetID, entry.TargetName = "instance_export", v.ID, v.FileName
			if err := audit.RecordWith(ctx, s.o.Config, tx, *entry); err != nil && !errors.Is(err, audit.ErrUnsupported) {
				return err
			}
		}
		return tx.Emit(store.NewEvent(ctx, domain.TopicInstance, event, v.ID, v))
	})
}

// Create queues an export and runs it in the background.
func (s *Service) Create(ctx context.Context, userID, trigger string, in CreateExport) (*ExportView, error) {
	if in.IncludeVolumes && s.o.Volumes == nil {
		return nil, &Error{Code: "volumes_unavailable", What: "Volumes cannot be included in instance exports yet",
			Why: "Volume backups come from the backup service, which this server does not run.",
			Fix: "Export without includeVolumes and back volumes up from Settings › Backups."}
	}
	if s.o.Keys == nil {
		return nil, &Error{Code: "no_master_key", What: "This server runs without a master keyring", Why: "Exports are encrypted for the master key.", Fix: "Start the server normally (kild server)."}
	}
	now := time.Now().UTC()
	in2, err := s.o.Store.GetInstance(ctx)
	if err != nil {
		return nil, err
	}
	v := &ExportView{State: StateQueued, Trigger: trigger, IncludeVolumes: in.IncludeVolumes, IncludeConfigSecrets: in.IncludeConfigSecrets,
		HasPassphrase: in.Passphrase != "", KeyID: s.o.Keys.PrimaryID(), FileName: FileName(in2.Name, now), CreatedAt: now, CreatedBy: userID}
	if err := s.put(store.WithActor(ctx, userID), v, EvQueued, &audit.Entry{Action: "instance.export_created", After: v}); err != nil {
		return nil, err
	}
	run := *v // the run updates its own copy: the caller encodes v while the export runs
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.exec(&run, []byte(in.Passphrase))
	}()
	return v, nil
}

func (s *Service) exec(v *ExportView, passphrase []byte) {
	s.run.Lock()
	defer s.run.Unlock()
	ctx := s.ctx
	if ctx.Err() != nil {
		s.finish(context.Background(), v, nil, &Error{Code: "interrupted", What: "The export was cancelled", Why: "The server is stopping.", Fix: "Start a new export."})
		return
	}
	v.State = StateRunning
	_ = s.put(ctx, v, EvStarted, nil) // progress only; the final state is what matters
	dir := s.Dir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		s.finish(ctx, v, nil, &Error{Code: "dir_unwritable", What: "Cannot create the export folder", Why: err.Error(),
			Fix: "Make " + dir + " writable by the kild user, or set backup.instance.dir to a writable folder."})
		return
	}
	final := filepath.Join(dir, v.FileName)
	part := final + ".part"
	f, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		s.finish(ctx, v, nil, &Error{Code: "dir_unwritable", What: "Cannot write the export", Why: err.Error(),
			Fix: "Make " + dir + " writable by the kild user, or set backup.instance.dir to a writable folder."})
		return
	}
	lastPhase := ""
	sum, err := Export(ctx, f, ExportOptions{
		Store: s.o.Store, Keys: Keys{Master: s.o.Keys.PrimaryKey(), Passphrase: passphrase}, DataDir: s.o.DataDir,
		IncludeConfigSecrets: v.IncludeConfigSecrets, IncludeVolumes: v.IncludeVolumes, Volumes: s.o.Volumes,
		IncludeComponentState: SetExportComponentState.Get(s.o.Config, config.Instance),
		KildVersion:           s.o.Version, ScryptLogN: SetScryptLogN.Get(s.o.Config, config.Instance),
		Progress: func(p Progress) {
			if p.Phase != lastPhase { // one live event per phase keeps the event log small
				lastPhase = p.Phase
				v.Progress = &p
				_ = s.put(ctx, v, EvProgress, nil) // progress only
			}
		},
	})
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(part, final)
	}
	if err != nil {
		_ = os.Remove(part) // never leave a partial export that looks usable
		s.finish(context.Background(), v, nil, explain(err, dir))
		return
	}
	s.finish(context.Background(), v, sum, nil)
	s.prune(context.Background())
}

func explain(err error, dir string) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	if errors.Is(err, context.Canceled) {
		return &Error{Code: "interrupted", What: "The export was cancelled", Why: "The server is stopping.", Fix: "Start a new export."}
	}
	if strings.Contains(err.Error(), "no space left") {
		return &Error{Code: "low_disk", What: "The disk filled up during the export", Why: err.Error(),
			Fix: "Free space on the disk holding " + dir + " (df -h), lower backup.instance.keep, or point backup.instance.dir at a bigger disk."}
	}
	return &Error{Code: "export_failed", What: "The export failed", Why: err.Error(), Fix: "Check the server log for details and try again."}
}

func (s *Service) finish(ctx context.Context, v *ExportView, sum *Summary, e *Error) {
	now := time.Now().UTC()
	v.FinishedAt, v.Progress = &now, nil
	ev := EvSucceeded
	if e != nil {
		v.State, v.Error, ev = StateFailed, e, EvFailed
	} else {
		v.State, v.SizeBytes, v.SHA256 = StateSucceeded, sum.Bytes, sum.SHA256
		v.KeyID, v.SchemaVersion, v.Sizes, v.Redacted = first(sum.Header.KeyIDs()), sum.Header.SchemaVersion, &sum.Header.Sizes, sum.Header.Redacted
		v.ImportCommand = ImportCommand(v.FileName, v.KeyID)
	}
	if err := s.put(ctx, v, ev, nil); err != nil {
		s.o.Logger.Error("instance exports: save state", "id", v.ID, "err", err)
	}
}

// ImportCommand is the restore command shown next to an export.
func ImportCommand(file, keyID string) string {
	return fmt.Sprintf("sudo kild import %s --data-dir /var/lib/kild --recovery-key-file kild-recovery-key-%s.txt", file, keyID)
}

// prune keeps the newest backup.instance.keep successful exports.
func (s *Service) prune(ctx context.Context) {
	keep := SetExportKeep.Get(s.o.Config, config.Instance)
	if keep <= 0 {
		return
	}
	list, err := s.all(ctx)
	if err != nil {
		return
	}
	n := 0
	for _, v := range list { // newest first
		if v.State != StateSucceeded {
			continue
		}
		if n++; n > keep {
			if err := s.remove(ctx, v, nil); err != nil {
				s.o.Logger.Warn("instance exports: retention", "id", v.ID, "err", err)
			}
		}
	}
}

// Less says which exports go with the next one once n are kept; 0 keeps all.
func (s *Service) Less(ctx context.Context, n int) (keep.Loss, error) {
	out := keep.Loss{Name: "this Kild", One: "instance export", Many: "instance exports"}
	was := SetExportKeep.Get(s.o.Config, config.Instance)
	if n <= 0 || was > 0 && n >= was {
		return out, nil
	}
	list, err := s.all(ctx)
	if err != nil {
		return out, err
	}
	i := 0
	for _, v := range list { // newest first
		if v.State != StateSucceeded {
			continue
		}
		if i++; i > n && (was <= 0 || i <= was) {
			out.Count++
			out.Bytes += v.SizeBytes
			out.Oldest = v.CreatedAt
		}
	}
	return out, nil
}

func (s *Service) all(ctx context.Context) ([]*ExportView, error) {
	var out []*ExportView
	p := store.Page{Limit: 1000}
	for {
		l, err := s.o.Store.ListRecords(ctx, store.RecordFilter{Kind: RecordKind, Newest: true}, p)
		if err != nil {
			return out, err
		}
		for _, r := range l.Items {
			if v, err := toView(r); err == nil {
				out = append(out, v)
			}
		}
		if l.Next == "" {
			return out, nil
		}
		p.After = l.Next
	}
}

// List returns exports newest first.
func (s *Service) List(ctx context.Context, p store.Page) ([]*ExportView, string, error) {
	l, err := s.o.Store.ListRecords(ctx, store.RecordFilter{Kind: RecordKind, Newest: true}, p)
	if err != nil {
		return nil, "", err
	}
	out := make([]*ExportView, 0, len(l.Items))
	for _, r := range l.Items {
		if v, err := toView(r); err == nil {
			out = append(out, v)
		}
	}
	return out, l.Next, nil
}

// Get returns one export.
func (s *Service) Get(ctx context.Context, id string) (*ExportView, error) {
	r, err := s.o.Store.GetRecord(ctx, RecordKind, id)
	if err != nil {
		return nil, err
	}
	return toView(r)
}

// File returns the path of a finished export, for download.
func (s *Service) File(ctx context.Context, id string) (*ExportView, string, error) {
	v, err := s.Get(ctx, id)
	if err != nil {
		return nil, "", err
	}
	if v.State != StateSucceeded {
		return v, "", &Error{Code: "not_ready", What: "This export has no file", Why: "It is " + v.State + ".", Fix: "Wait for it to succeed, or start a new one."}
	}
	p := filepath.Join(s.Dir(), filepath.Base(v.FileName))
	if _, err := os.Stat(p); errors.Is(err, fs.ErrNotExist) {
		return v, "", &Error{Code: "file_missing", What: "The export file is gone", Why: p + " no longer exists (deleted by hand, or backup.instance.dir changed).",
			Fix: "Start a new export, or set backup.instance.dir back to the folder that holds it."}
	}
	return v, p, nil
}

// Downloaded records a download in the audit log.
func (s *Service) Downloaded(ctx context.Context, v *ExportView) error {
	return s.o.Store.Tx(ctx, func(tx store.Tx) error {
		err := audit.RecordWith(ctx, s.o.Config, tx, audit.Entry{Action: "instance.export_downloaded", TargetKind: "instance_export", TargetID: v.ID, TargetName: v.FileName})
		if errors.Is(err, audit.ErrUnsupported) {
			return nil
		}
		return err
	})
}

// Delete removes an export's file and record. A running export cannot be deleted.
func (s *Service) Delete(ctx context.Context, id string) error {
	v, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if v.State == StateQueued || v.State == StateRunning {
		return &Error{Code: "export_running", What: "This export is still running", Why: "Its file is being written.", Fix: "Wait for it to finish, then delete it."}
	}
	return s.remove(ctx, v, &audit.Entry{Action: "instance.export_deleted", Before: v})
}

func (s *Service) remove(ctx context.Context, v *ExportView, entry *audit.Entry) error {
	if err := os.Remove(filepath.Join(s.Dir(), filepath.Base(v.FileName))); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return s.o.Store.Tx(ctx, func(tx store.Tx) error {
		if err := tx.DeleteRecord(ctx, RecordKind, v.ID); err != nil {
			return err
		}
		if entry != nil {
			entry.TargetKind, entry.TargetID, entry.TargetName = "instance_export", v.ID, v.FileName
			if err := audit.RecordWith(ctx, s.o.Config, tx, *entry); err != nil && !errors.Is(err, audit.ErrUnsupported) {
				return err
			}
		}
		return tx.Emit(store.NewEvent(ctx, domain.TopicInstance, EvDeleted, v.ID, map[string]string{"id": v.ID}))
	})
}
