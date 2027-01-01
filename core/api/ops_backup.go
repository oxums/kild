package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/pitr"
	"github.com/lu2000luk/kild/core/store"
)

// Backups (core/backup, docs/08): destinations (instance admins), per-resource
// policies, backups, staged restores and restore tests. Live updates:
// backup.created|updated|deleted, restore.created|updated and
// backup_policy.updated on env.<id>; backup_destination.* on the instance
// topic. Every payload is the same view these endpoints return.

func init() {
	for _, e := range []notify.EventType{
		{Name: "backup.failed", Group: "Backups", Title: "Scheduled backup failed", Description: "A scheduled backup of a database or volume failed.", Severity: notify.Critical},
		{Name: "restore_test.failed", Group: "Backups", Title: "Restore test failed", Description: "A scheduled restore test could not restore and verify a backup.", Severity: notify.Critical},
		{Name: "restore_test.passed", Group: "Backups", Title: "Restore test passed", Description: "A scheduled restore test restored and verified a backup.", Severity: notify.Info},
	} {
		notify.RegisterEvent(e)
	}
}

// backupService builds the backup service and books its schedule.
func (s *Server) backupService() *backup.Service {
	if s.backups != nil {
		return s.backups
	}
	o := backup.Options{Store: s.st, Config: s.cfg, Jobs: s.jobs, DataDir: s.dataDir, Logger: s.log,
		Components: &deploy.HostComponents{Host: s.host, Store: s.st, Agent: s.agent, Nodes: s.nodes, Fleet: s.fleet, Logins: s.regLogins()}}
	if s.deploy != nil {
		o.Lost = s.lostData
		o.Bindings, o.Thaw = s.deploy.ResourceBindings, s.thawForBackup
	}
	if s.keys != nil {
		o.Keys = backup.KeyringKeys{Keyring: s.keys, DataDir: s.dataDir}
	}
	o.Primary, o.Failover, o.SwapGroup = s.haPrimary, s.haFailover, s.haSwap // D360
	o.Changing = s.dbChanging
	o.Notify = func(ctx context.Context, n backup.Notice) {
		if s.p2.notify == nil {
			return
		}
		sev := notify.Info
		switch n.Severity {
		case "error":
			sev = notify.Critical
		case "warning":
			sev = notify.Warning
		}
		if err := s.p2.notify.Send(ctx, notify.Notification{Event: n.Kind, Severity: sev, Title: n.Title, Body: n.Body, Link: n.Link,
			ProjectID: n.ProjectID, EnvironmentID: n.EnvironmentID, ResourceID: n.ResourceID}); err != nil {
			s.log.Warn("backup notification not sent", "kind", n.Kind, "err", err)
		}
	}
	s.backups = backup.New(o)
	if err := s.backups.Start(context.Background()); err != nil {
		s.log.Error("backup schedule not booked", "err", err)
	}
	return s.backups
}

// BackupService is the backup engine for other areas (instance export, DR).
func (s *Server) BackupService() *backup.Service { return s.backupService() }

// DestinationView is a destination with its secrets redacted and its usage.
type DestinationView struct {
	store.BackupDestination
	Usage store.BackupUsage `json:"usage"`
}

// BackupPolicyRow is a resource's effective policy with its newest succeeded backup (null if none).
type BackupPolicyRow struct {
	backup.ResourcePolicy
	LastBackup *store.Backup `json:"lastBackup"`
}

// SwapResult is the answer to a swap.
type SwapResult struct {
	Restore     *store.Restore `json:"restore"`
	ChangesetID string         `json:"changesetId" doc:"The staged changeset; review and deploy it to put the restored data live. Empty for a high-availability group: it restarts from the restored data at once."`
}

func (s *Server) registerBackups() {
	svc := s.backupService()
	tags := []string{"Backups"}

	admin := func(ctx context.Context) error {
		p, err := me(ctx)
		if err != nil {
			return err
		}
		return s.Authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindInstance})
	}
	env := func(ctx context.Context, act authz.Action, id string) error {
		p, err := me(ctx)
		if err != nil {
			return err
		}
		_, _, err = s.Authz.Env(ctx, p, act, id)
		return err
	}
	getBackup := func(ctx context.Context, act authz.Action, id string) (*store.Backup, error) {
		b, err := s.st.GetBackup(ctx, id)
		if err != nil {
			return nil, err
		}
		return b, env(ctx, act, b.EnvironmentID)
	}
	getRestore := func(ctx context.Context, act authz.Action, id string) (*store.Restore, error) {
		r, err := s.st.GetRestore(ctx, id)
		if err != nil {
			return nil, err
		}
		if r.Purpose == backup.PurposeTravel { // the environment of a copy may not exist yet, or never
			return r, env(ctx, act, r.SourceEnvironmentID)
		}
		return r, env(ctx, act, r.TargetEnvironmentID)
	}
	destView := func(ctx context.Context, d *store.BackupDestination) (*DestinationView, error) {
		usage, err := s.st.BackupUsage(ctx)
		if err != nil {
			return nil, err
		}
		v := &DestinationView{BackupDestination: *d, Usage: usage[d.ID]}
		v.Config = backup.RedactConfig(d)
		return v, nil
	}
	audited := func(ctx context.Context, e audit.Entry) error {
		return s.st.Tx(ctx, func(tx store.Tx) error {
			if _, ok := tx.(audit.Store); !ok {
				return nil
			}
			err := audit.RecordWith(ctx, s.cfg, tx, e)
			if errors.Is(err, audit.ErrUnsupported) {
				return nil
			}
			return err
		})
	}

	// ---- destinations ----

	type destList struct {
		Body struct {
			Items []*DestinationView `json:"items"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-backup-destinations", Method: http.MethodGet, Path: "/v1/backup-destinations", Tags: tags,
		Summary: "Backup destinations (admin)", Description: "Where backups are written, with what each holds. A local destination is created on first use. Two queries."},
		func(ctx context.Context, _ *struct{}) (*destList, error) {
			if err := admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			if _, err := svc.DefaultDestination(ctx); err != nil {
				return nil, s.fail(err)
			}
			ds, err := s.st.ListBackupDestinations(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			usage, err := s.st.BackupUsage(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &destList{}
			out.Body.Items = make([]*DestinationView, 0, len(ds))
			for _, d := range ds {
				v := &DestinationView{BackupDestination: *d, Usage: usage[d.ID]}
				v.Config = backup.RedactConfig(d)
				out.Body.Items = append(out.Body.Items, v)
			}
			return out, nil
		})

	type destIn struct {
		Body struct {
			Name      string          `json:"name" minLength:"1" maxLength:"100"`
			Kind      string          `json:"kind" enum:"local,s3,bucket"`
			Config    json.RawMessage `json:"config,omitempty" doc:"local: {path} (empty = backup.local.dir). s3: {endpoint, region, bucket, prefix, accessKeyId, secretAccessKey, sessionToken, pathStyle, tlsSkipVerify, partSizeBytes, maxParallel}. bucket: {instanceId, bucket, prefix}."`
			IsDefault bool            `json:"isDefault,omitempty"`
		}
	}
	type destOut struct{ Body *DestinationView }
	huma.Register(s.api, huma.Operation{OperationID: "create-backup-destination", Method: http.MethodPost, Path: "/v1/backup-destinations", Tags: tags,
		Summary: "Add a backup destination (admin)", DefaultStatus: http.StatusCreated,
		Description: "Secret fields (secretAccessKey, sessionToken) are sealed at rest and never shown again. Test it with POST …/{id}/test."},
		func(ctx context.Context, in *destIn) (*destOut, error) {
			if err := admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			d, err := svc.SaveDestination(ctx, "", backup.DestinationInput{Name: &in.Body.Name, Kind: in.Body.Kind, Config: in.Body.Config, IsDefault: &in.Body.IsDefault})
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := destView(ctx, d)
			return &destOut{v}, s.fail(err)
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-backup-destination", Method: http.MethodGet, Path: "/v1/backup-destinations/{id}", Tags: tags,
		Summary: "One backup destination (admin)"},
		func(ctx context.Context, in *idPath) (*destOut, error) {
			if err := admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			d, err := s.st.GetBackupDestination(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := destView(ctx, d)
			return &destOut{v}, s.fail(err)
		})

	type destPatch struct {
		ID   string `path:"id"`
		Body struct {
			Name      *string         `json:"name,omitempty" maxLength:"100"`
			Config    json.RawMessage `json:"config,omitempty" doc:"The whole config. Secret fields sent as \"set\" (or left out) keep their stored value; \"\" removes them."`
			IsDefault *bool           `json:"isDefault,omitempty"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "update-backup-destination", Method: http.MethodPatch, Path: "/v1/backup-destinations/{id}", Tags: tags,
		Summary: "Change a backup destination (admin)", Description: "Only the fields you send change."},
		func(ctx context.Context, in *destPatch) (*destOut, error) {
			if err := admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			d, err := svc.SaveDestination(ctx, in.ID, backup.DestinationInput{Name: in.Body.Name, Config: in.Body.Config, IsDefault: in.Body.IsDefault})
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := destView(ctx, d)
			return &destOut{v}, s.fail(err)
		})

	type confirmIn struct {
		ID   string `path:"id"`
		Body struct {
			Confirm string `json:"confirm,omitempty"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-backup-destination", Method: http.MethodDelete, Path: "/v1/backup-destinations/{id}", Tags: tags,
		Summary: "Remove a backup destination (admin)", DefaultStatus: http.StatusNoContent,
		Description: "confirm must be the destination's name. Refused (409) while backups are stored there: delete them first, so nothing becomes unrestorable by accident."},
		func(ctx context.Context, in *confirmIn) (*struct{}, error) {
			if err := admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			d, err := s.st.GetBackupDestination(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Body.Confirm != d.Name {
				return nil, confirmRequired("Removing destination "+d.Name, fmt.Sprintf(`{"confirm": %q}`, d.Name))
			}
			if err := s.st.DeleteBackupDestination(ctx, d.ID); err != nil {
				return nil, s.fail(err)
			}
			return nil, s.fail(audited(ctx, audit.Entry{Action: "backup_destination.delete", TargetKind: "backup_destination", TargetID: d.ID, TargetName: d.Name}))
		})

	type testOut struct{ Body backup.TestResult }
	huma.Register(s.api, huma.Operation{OperationID: "test-backup-destination", Method: http.MethodPost, Path: "/v1/backup-destinations/{id}/test", Tags: tags,
		Summary: "Test a backup destination (admin)",
		Description: "Writes a small probe object, reads part of it back, lists and deletes it, and checks free space. Each step reports what failed, why, and how to fix it. " +
			"Each step times out after backup.destination.test_timeout."},
		func(ctx context.Context, in *idPath) (*testOut, error) {
			if err := admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			d, err := s.st.GetBackupDestination(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &testOut{svc.TestDestination(ctx, d)}, nil
		})

	// ---- policies ----

	type policyPath struct {
		EnvID      string `path:"envId"`
		ResourceID string `path:"resourceId"`
	}
	type policyOut struct{ Body backup.Policy }
	huma.Register(s.api, huma.Operation{OperationID: "get-backup-policy", Method: http.MethodGet, Path: "/v1/environments/{envId}/resources/{resourceId}/backup-policy", Tags: tags,
		Summary: "A resource's backup policy", Description: "Its own policy, or the backup.* defaults (inherited: true), with the detected method and the next run."},
		func(ctx context.Context, in *policyPath) (*policyOut, error) {
			if err := env(ctx, authz.Read, in.EnvID); err != nil {
				return nil, s.fail(err)
			}
			p, err := svc.PolicyFor(ctx, in.EnvID, in.ResourceID)
			return &policyOut{p}, s.fail(err)
		})

	type policyIn struct {
		EnvID      string `path:"envId"`
		ResourceID string `path:"resourceId"`
		Body       struct {
			Enabled       bool                    `json:"enabled"`
			Schedule      string                  `json:"schedule,omitempty" doc:"Five-field cron or @daily…; empty = backup.schedule.default."`
			Timezone      string                  `json:"timezone,omitempty" doc:"IANA name; empty = backup.schedule.timezone."`
			Retention     *store.BackupRetention  `json:"retention,omitempty" doc:"Empty = the backup.retention.* defaults."`
			DestinationID string                  `json:"destinationId,omitempty"`
			Method        string                  `json:"method,omitempty" enum:"auto,dump,archive,snapshot"`
			RestoreTest   store.BackupRestoreTest `json:"restoreTest,omitempty"`
			ConfirmDelete bool                    `json:"confirmDelete,omitempty" doc:"Required when the retention keeps less than now, and so deletes backups: the answer says which (428)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "put-backup-policy", Method: http.MethodPut, Path: "/v1/environments/{envId}/resources/{resourceId}/backup-policy", Tags: tags,
		Summary: "Set a resource's backup policy", Description: "Replaces its policy. Fields left empty take the backup.* defaults at the time of saving."},
		func(ctx context.Context, in *policyIn) (*policyOut, error) {
			if err := env(ctx, authz.Edit, in.EnvID); err != nil {
				return nil, s.fail(err)
			}
			b, current := in.Body, svc.PolicyFor
			if b.Retention == nil { // the one it has is saved
				current = svc.SurePolicyFor
			}
			cur, err := current(ctx, in.EnvID, in.ResourceID) // the resource exists, and the defaults
			if err != nil {
				return nil, s.fail(err)
			}
			p := &store.BackupPolicy{EnvironmentID: in.EnvID, ResourceID: in.ResourceID, Enabled: b.Enabled, Schedule: strings.TrimSpace(b.Schedule), Timezone: b.Timezone,
				DestinationID: b.DestinationID, Method: firstNonEmpty(b.Method, "auto"), RestoreTest: b.RestoreTest, Retention: cur.Retention}
			if p.Schedule == "" {
				p.Schedule = cur.Schedule // its own, or the default
			}
			if b.Retention != nil {
				p.Retention = *b.Retention
			}
			if _, err := backup.ParseSchedule(p.Schedule); err != nil {
				return nil, s.fail(err)
			}
			if p.RestoreTest.Schedule != "" {
				if _, err := backup.ParseSchedule(p.RestoreTest.Schedule); err != nil {
					return nil, s.fail(err)
				}
			}
			if _, err := backup.Location(p.Timezone); err != nil {
				return nil, s.fail(err)
			}
			if p.DestinationID != "" {
				if _, err := s.st.GetBackupDestination(ctx, p.DestinationID); err != nil {
					return nil, s.fail(fmt.Errorf("%w: destination %s does not exist (list them: kild backup destinations list)", store.ErrInvalid, p.DestinationID))
				}
			}
			if !b.ConfirmDelete {
				l, err := svc.LessPolicy(ctx, in.EnvID, in.ResourceID, p)
				if err := s.askDeletes(ctx, deletesFor(l), err, `"confirmDelete": true`); err != nil {
					return nil, err
				}
			}
			if err := s.st.PutBackupPolicy(ctx, p); err != nil {
				return nil, s.fail(err)
			}
			out, err := svc.PolicyFor(ctx, in.EnvID, in.ResourceID)
			return &policyOut{out}, s.fail(err)
		})

	type policyResetIn struct {
		EnvID      string `path:"envId"`
		ResourceID string `path:"resourceId"`
		Confirm    bool   `query:"confirm" doc:"Required when the defaults keep less than its own policy, and so delete backups: the answer says which (428)."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "reset-backup-policy", Method: http.MethodDelete, Path: "/v1/environments/{envId}/resources/{resourceId}/backup-policy", Tags: tags,
		Summary: "Reset a resource's backup policy", Description: "Removes its own policy so it follows the backup.* defaults again; returns the inherited policy."},
		func(ctx context.Context, in *policyResetIn) (*policyOut, error) {
			if err := env(ctx, authz.Edit, in.EnvID); err != nil {
				return nil, s.fail(err)
			}
			if !in.Confirm {
				l, err := svc.LessPolicy(ctx, in.EnvID, in.ResourceID, nil)
				if err := s.askDeletes(ctx, deletesFor(l), err, "?confirm=true"); err != nil {
					return nil, err
				}
			}
			if err := s.st.DeleteBackupPolicy(ctx, in.EnvID, in.ResourceID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, s.fail(err)
			}
			out, err := svc.PolicyFor(ctx, in.EnvID, in.ResourceID)
			return &policyOut{out}, s.fail(err)
		})

	type policiesIn struct {
		EnvID string `path:"envId"`
	}
	type policiesOut struct {
		Body struct {
			Items []BackupPolicyRow `json:"items"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-backup-policies", Method: http.MethodGet, Path: "/v1/environments/{envId}/backup-policies", Tags: tags,
		Summary: "Backup policies of an environment", Description: "Every database and volume with its effective policy and newest succeeded backup. Five queries whatever the number of resources."},
		func(ctx context.Context, in *policiesIn) (*policiesOut, error) {
			if err := env(ctx, authz.Read, in.EnvID); err != nil {
				return nil, s.fail(err)
			}
			items, err := svc.PoliciesFor(ctx, in.EnvID)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &policiesOut{}
			out.Body.Items = make([]BackupPolicyRow, len(items))
			idx := make(map[string]int, len(items))
			for i, p := range items {
				out.Body.Items[i].ResourcePolicy = p
				idx[p.ResourceID] = i
			}
			// Newest first, so the first succeeded backup seen per resource is its last; usually one page.
			for page, missing := (store.Page{Limit: 1000}), len(items); missing > 0; {
				list, err := s.st.ListBackups(ctx, store.BackupFilter{EnvironmentID: in.EnvID, States: []store.BackupState{store.BackupSucceeded}}, page)
				if err != nil {
					return nil, s.fail(err)
				}
				for _, b := range list.Items {
					if i, ok := idx[b.ResourceID]; ok && out.Body.Items[i].LastBackup == nil && b.Method != backup.MethodBase {
						out.Body.Items[i].LastBackup = b
						missing--
					}
				}
				if list.Next == "" {
					break
				}
				page.After = list.Next
			}
			return out, nil
		})

	// ---- backups ----

	type listIn struct {
		EnvironmentID string `query:"environmentId" doc:"Required unless you are an instance admin."`
		ResourceID    string `query:"resourceId"`
		DestinationID string `query:"destinationId"`
		State         string `query:"state" doc:"Comma-separated: queued, running, succeeded, failed."`
		After         string `query:"after"`
		Limit         int    `query:"limit" minimum:"0" maximum:"1000"`
	}
	type listOut struct{ Body store.List[*store.Backup] }
	huma.Register(s.api, huma.Operation{OperationID: "list-backups", Method: http.MethodGet, Path: "/v1/backups", Tags: tags,
		Summary: "Backups", Description: "Newest first, paged (pass next as after). One query."},
		func(ctx context.Context, in *listIn) (*listOut, error) {
			var err error
			if in.EnvironmentID != "" {
				err = env(ctx, authz.Read, in.EnvironmentID)
			} else {
				err = admin(ctx)
			}
			if err != nil {
				return nil, s.fail(err)
			}
			f := store.BackupFilter{EnvironmentID: in.EnvironmentID, ResourceID: in.ResourceID, DestinationID: in.DestinationID}
			for _, st := range splitList([]string{in.State}) {
				f.States = append(f.States, store.BackupState(st))
			}
			list, err := s.st.ListBackups(ctx, f, store.Page{After: in.After, Limit: in.Limit})
			if err != nil {
				return nil, s.fail(err)
			}
			if list.Items == nil {
				list.Items = []*store.Backup{}
			}
			return &listOut{list}, nil
		})

	type nowIn struct {
		Body struct {
			EnvironmentID string `json:"environmentId"`
			ResourceID    string `json:"resourceId"`
			Note          string `json:"note,omitempty" maxLength:"500"`
		}
	}
	type backupOut struct{ Body *store.Backup }
	huma.Register(s.api, huma.Operation{OperationID: "create-backup", Method: http.MethodPost, Path: "/v1/backups", Tags: tags,
		Summary: "Back up now", DefaultStatus: http.StatusAccepted,
		Description: "Queues a backup of one resource. If one is already queued or running for it, that one is returned (never two at once). Follow it through backup.updated events or GET /v1/backups/{id}/logs?follow=true."},
		func(ctx context.Context, in *nowIn) (*backupOut, error) {
			if err := env(ctx, authz.Edit, in.Body.EnvironmentID); err != nil {
				return nil, s.fail(err)
			}
			b, _, err := svc.BackupNow(ctx, backup.Request{EnvironmentID: in.Body.EnvironmentID, ResourceID: in.Body.ResourceID, Note: in.Body.Note})
			return &backupOut{b}, s.fail(err)
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-backup", Method: http.MethodGet, Path: "/v1/backups/{id}", Tags: tags, Summary: "One backup"},
		func(ctx context.Context, in *idPath) (*backupOut, error) {
			b, err := getBackup(ctx, authz.Read, in.ID)
			return &backupOut{b}, s.fail(err)
		})

	huma.Register(s.api, huma.Operation{OperationID: "delete-backup", Method: http.MethodDelete, Path: "/v1/backups/{id}", Tags: tags,
		Summary: "Delete a backup", DefaultStatus: http.StatusNoContent,
		Description: "Removes the object from its destination and the backup from the catalog. confirm must be the backup id's last 6 characters (not needed for failed backups). Pinned backups must be unpinned first, and a restore that still reads the backup must be ready or aborted (409)."},
		func(ctx context.Context, in *confirmIn) (*struct{}, error) {
			b, err := getBackup(ctx, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if b.Pinned {
				return nil, problem(http.StatusConflict, "backup_pinned", "This backup is pinned", "Pinned backups are protected. Unpin it first: kild backup pin "+b.ID+" --off.")
			}
			if b.State == store.BackupQueued || b.State == store.BackupRunning {
				return nil, problem(http.StatusConflict, "backup_running", "This backup is still running", "Wait for it to finish (kild backup logs "+b.ID+" -f), then delete it. If Kild was interrupted and nothing runs it any more, it counts as failed after backup.interrupted_after and can be deleted then.")
			}
			if b.State != store.BackupFailed && in.Body.Confirm != backup.ShortID(b.ID) {
				return nil, confirmRequired("Deleting backup "+b.ID, fmt.Sprintf(`{"confirm": %q}`, backup.ShortID(b.ID)))
			}
			if err := svc.DeleteByHand(ctx, b.ID); err != nil {
				return nil, s.fail(err)
			}
			if b.Method == backup.MethodBase { // the log only it needed goes too; what fails goes with the next pass
				_ = svc.Prune(ctx, b.EnvironmentID, b.ResourceID)
			}
			return nil, s.fail(audited(ctx, audit.Entry{Action: "backup.delete", ProjectID: b.ProjectID, TargetKind: "backup", TargetID: b.ID, TargetName: b.ResourceName}))
		})

	type pinIn struct {
		ID   string `path:"id"`
		Body struct {
			Pinned bool `json:"pinned"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "pin-backup", Method: http.MethodPost, Path: "/v1/backups/{id}/pin", Tags: tags,
		Summary: "Pin or unpin a backup", Description: "Pinned backups are never removed by retention."},
		func(ctx context.Context, in *pinIn) (*backupOut, error) {
			b, err := getBackup(ctx, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if b, err = svc.Pin(ctx, b.ID, in.Body.Pinned); err != nil {
				return nil, s.fail(err)
			}
			if !b.Pinned {
				_ = svc.Prune(ctx, b.EnvironmentID, b.ResourceID) // it may be past retention now; failures retry on the next pass
				if cur, err := s.st.GetBackup(ctx, b.ID); err == nil {
					b = cur
				} else if errors.Is(err, store.ErrNotFound) {
					return &backupOut{b}, nil
				}
			}
			return &backupOut{b}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "verify-backup", Method: http.MethodPost, Path: "/v1/backups/{id}/verify", Tags: tags,
		Summary: "Run a restore test", DefaultStatus: http.StatusAccepted,
		Description: "Queues a restore test: the backup is restored into a scratch volume through a throwaway workload, verified, and the scratch copy removed. " +
			"Live data is never touched. The result lands on the backup's restoreTest (backup.updated events)."},
		func(ctx context.Context, in *idPath) (*backupOut, error) {
			b, err := getBackup(ctx, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := svc.StartRestore(ctx, backup.RestoreRequest{BackupID: b.ID, Purpose: backup.PurposeTest}); err != nil {
				return nil, s.fail(err)
			}
			b, err = s.st.GetBackup(ctx, b.ID)
			return &backupOut{b}, s.fail(err)
		})

	s.mux.HandleFunc("GET /v1/backups/{id}/download", func(w http.ResponseWriter, r *http.Request) { s.serveBackupDownload(w, r, svc, getBackup, audited) })
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "download-backup", Method: http.MethodGet, Path: "/v1/backups/{id}/download", Tags: tags,
		Summary: "Download a backup",
		Description: "Streams the encrypted backup object (application/octet-stream, .kbk): restorable on any Kild server holding the master key it names (X-Kild-Key-Id). " +
			"With decrypt=true, streams the plain data instead (an SQL dump, a tar archive…), checked against its checksum as it goes. Needs environment edit rights; each download is audited.",
		Parameters: []*huma.Param{{Name: "id", In: "path", Required: true, Schema: &huma.Schema{Type: "string"}},
			{Name: "decrypt", In: "query", Schema: &huma.Schema{Type: "boolean"}}},
		Responses: map[string]*huma.Response{"200": {Description: "The backup"}, "404": {Description: "No such backup"}, "409": {Description: "Not finished"}}})

	s.mux.HandleFunc("GET /v1/backups/{id}/logs", func(w http.ResponseWriter, r *http.Request) {
		b, err := getBackup(r.Context(), authz.Read, r.PathValue("id"))
		if err != nil {
			writeErr(w, s.fail(err))
			return
		}
		s.serveBackupLog(w, r, svc, b.ID, func() bool {
			cur, err := s.st.GetBackup(context.WithoutCancel(r.Context()), b.ID)
			return err == nil && (cur.State == store.BackupQueued || cur.State == store.BackupRunning)
		})
	})
	s.mux.HandleFunc("GET /v1/restores/{id}/logs", func(w http.ResponseWriter, r *http.Request) {
		x, err := getRestore(r.Context(), authz.Read, r.PathValue("id"))
		if err != nil {
			writeErr(w, s.fail(err))
			return
		}
		s.serveBackupLog(w, r, svc, x.ID, func() bool {
			cur, err := s.st.GetRestore(context.WithoutCancel(r.Context()), x.ID)
			return err == nil && !cur.Terminal() && cur.State != store.RestoreReady && cur.State != store.RestoreFailed
		})
	})
	for _, p := range []string{"/v1/backups/{id}/logs", "/v1/restores/{id}/logs"} {
		s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "logs-" + strings.Split(p, "/")[2], Method: http.MethodGet, Path: p, Tags: tags,
			Summary:     "Run log (" + strings.TrimSuffix(strings.Split(p, "/")[2], "s") + ")",
			Description: "The run's log as text/plain. follow=true keeps the response open and streams new lines until the run ends. Kept up to backup.logs.max_bytes.",
			Parameters: []*huma.Param{{Name: "id", In: "path", Required: true, Schema: &huma.Schema{Type: "string"}},
				{Name: "follow", In: "query", Schema: &huma.Schema{Type: "boolean"}}},
			Responses: map[string]*huma.Response{"200": {Description: "The log"}}})
	}

	// ---- restores ----

	type restoreIn struct {
		Body struct {
			BackupID            string `json:"backupId,omitempty" doc:"Required without targetTime."`
			TargetEnvironmentID string `json:"targetEnvironmentId,omitempty" doc:"Empty = the backup's environment. Another environment of any project you can edit works too."`
			TargetResourceID    string `json:"targetResourceId,omitempty" doc:"Empty = the backup's resource (by id, else by name) in the target environment."`
			TargetTime          string `json:"targetTime,omitempty" doc:"Point-in-time recovery: restore every change committed before this moment. RFC 3339 with its offset, such as 2026-12-21T14:02:00+01:00. Needs sourceEnvironmentId and sourceResourceId instead of backupId."`
			ChainID             string `json:"chainId,omitempty" doc:"With targetTime: which archive, when the moment exists in two (the database's clock was set back). Empty = the newest."`
			SourceEnvironmentID string `json:"sourceEnvironmentId,omitempty" doc:"With targetTime: the database's environment."`
			SourceResourceID    string `json:"sourceResourceId,omitempty" doc:"With targetTime: the database."`
		}
	}
	type restoreOut struct{ Body *store.Restore }
	huma.Register(s.api, huma.Operation{OperationID: "create-restore", Method: http.MethodPost, Path: "/v1/restores", Tags: tags,
		Summary: "Start a staged restore", DefaultStatus: http.StatusAccepted,
		Description: "Backs up the target's current data, restores the backup into a NEW volume through a throwaway workload, verifies it and stops at ready. " +
			"Nothing live changes until you swap. Refused when the target runs another database engine, is not deployed, or already has an open restore."},
		func(ctx context.Context, in *restoreIn) (*restoreOut, error) {
			req := backup.RestoreRequest{BackupID: in.Body.BackupID, TargetEnvironmentID: in.Body.TargetEnvironmentID, TargetResourceID: in.Body.TargetResourceID}
			from := in.Body.SourceEnvironmentID
			if in.Body.TargetTime == "" {
				b, err := getBackup(ctx, authz.Read, in.Body.BackupID)
				if err != nil {
					return nil, s.fail(err)
				}
				from = b.EnvironmentID
			} else {
				if in.Body.BackupID != "" || from == "" || in.Body.SourceResourceID == "" {
					return nil, problem(http.StatusUnprocessableEntity, "bad_restore", "Say either which backup or which moment",
						"With targetTime send sourceEnvironmentId and sourceResourceId and no backupId: Kild picks the base backup itself. Without targetTime send backupId.")
				}
				at, err := pitr.ParseTarget(in.Body.TargetTime)
				if err != nil {
					return nil, s.fail(err)
				}
				req.TargetTime, req.ChainID, req.SourceEnvironmentID, req.SourceResourceID = &at, in.Body.ChainID, from, in.Body.SourceResourceID
				if err := env(ctx, authz.Read, from); err != nil {
					return nil, s.fail(err)
				}
			}
			if err := env(ctx, authz.Edit, firstNonEmpty(in.Body.TargetEnvironmentID, from)); err != nil {
				return nil, s.fail(err)
			}
			r, err := svc.StartRestore(ctx, req)
			return &restoreOut{r}, s.fail(err)
		})

	type restoresIn struct {
		EnvironmentID string `query:"environmentId" required:"true" doc:"Target environment."`
		Purpose       string `query:"purpose" enum:"restore,test,upgrade,travel,"`
		After         string `query:"after"`
		Limit         int    `query:"limit" minimum:"0" maximum:"1000"`
	}
	type restoresOut struct{ Body store.List[*store.Restore] }
	huma.Register(s.api, huma.Operation{OperationID: "list-restores", Method: http.MethodGet, Path: "/v1/restores", Tags: tags,
		Summary: "Restores into an environment", Description: "Newest first, paged. One query."},
		func(ctx context.Context, in *restoresIn) (*restoresOut, error) {
			if err := env(ctx, authz.Read, in.EnvironmentID); err != nil {
				return nil, s.fail(err)
			}
			list, err := s.st.ListRestores(ctx, store.RestoreFilter{EnvironmentID: in.EnvironmentID, Purpose: in.Purpose}, store.Page{After: in.After, Limit: in.Limit})
			if err != nil {
				return nil, s.fail(err)
			}
			if list.Items == nil {
				list.Items = []*store.Restore{}
			}
			return &restoresOut{list}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-restore", Method: http.MethodGet, Path: "/v1/restores/{id}", Tags: tags, Summary: "One restore"},
		func(ctx context.Context, in *idPath) (*restoreOut, error) {
			r, err := getRestore(ctx, authz.Read, in.ID)
			return &restoreOut{r}, s.fail(err)
		})

	type swapOut struct{ Body SwapResult }
	huma.Register(s.api, huma.Operation{OperationID: "swap-restore", Method: http.MethodPost, Path: "/v1/restores/{id}/swap", Tags: tags,
		Summary: "Swap the restored data in",
		Description: "Stages a changeset that adds the restored volume and points the resource at it. confirm must be the target resource's name. " +
			"Review and deploy the changeset to go live; the old volume stays (detached) until you delete it. " +
			"A virtual machine is never written over: the changeset adds the restored one as a second machine beside it. " +
			"A high-availability group has no changeset: it restarts from the restored data at once, so this asks for what a deploy asks for (deploy rights, approval, open windows)."},
		func(ctx context.Context, in *confirmIn) (*swapOut, error) {
			r, err := getRestore(ctx, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			p, _ := me(ctx)
			head, err := s.st.GetRevision(ctx, r.TargetEnvironmentID, 0)
			if err != nil {
				return nil, s.fail(err)
			}
			if head.Document != nil && head.Document.Resources[r.TargetResourceID].InHA(domain.HADatabase) {
				e, pr, err := s.Authz.Env(ctx, p, authz.Deploy, r.TargetEnvironmentID)
				if err == nil {
					err = s.approvalGate(ctx, p, e)
				}
				if err == nil {
					err = s.gates.Ahead(ctx, p, e, pr, false)
				}
				if err != nil {
					return nil, s.fail(err)
				}
			}
			if in.Body.Confirm != r.TargetResourceName {
				return nil, confirmRequired("Swapping the data of "+r.TargetResourceName, fmt.Sprintf(`{"confirm": %q}`, r.TargetResourceName))
			}
			r, err = svc.Swap(ctx, r.ID, in.Body.Confirm, p.User.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &swapOut{SwapResult{Restore: r, ChangesetID: r.ChangesetID}}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "resume-restore", Method: http.MethodPost, Path: "/v1/restores/{id}/resume", Tags: tags,
		Summary: "Resume a failed restore", Description: "Continues from the failed step once you fixed the cause (a half-written volume is wiped and rewritten)."},
		func(ctx context.Context, in *idPath) (*restoreOut, error) {
			if _, err := getRestore(ctx, authz.Edit, in.ID); err != nil {
				return nil, s.fail(err)
			}
			r, err := svc.Resume(ctx, in.ID)
			return &restoreOut{r}, s.fail(err)
		})

	huma.Register(s.api, huma.Operation{OperationID: "abort-restore", Method: http.MethodPost, Path: "/v1/restores/{id}/abort", Tags: tags,
		Summary: "Abort a restore", Description: "Stops it and removes its throwaway workload and staged volume. Not possible after a swap (discard the changeset instead)."},
		func(ctx context.Context, in *idPath) (*restoreOut, error) {
			if _, err := getRestore(ctx, authz.Edit, in.ID); err != nil {
				return nil, s.fail(err)
			}
			r, err := svc.Abort(ctx, in.ID)
			return &restoreOut{r}, s.fail(err)
		})
}

func (s *Server) serveBackupDownload(w http.ResponseWriter, r *http.Request, svc *backup.Service,
	getBackup func(context.Context, authz.Action, string) (*store.Backup, error), audited func(context.Context, audit.Entry) error) {
	ctx := r.Context()
	b, err := getBackup(ctx, authz.Edit, r.PathValue("id"))
	if err != nil {
		writeErr(w, s.fail(err))
		return
	}
	if b.State != store.BackupSucceeded || b.ObjectKey == "" {
		writeErr(w, problem(http.StatusConflict, "backup_not_ready", "This backup has no data", "Its state is "+string(b.State)+"; only succeeded backups can be downloaded."))
		return
	}
	dst, _, err := svc.OpenDestination(ctx, b.DestinationID)
	if err != nil {
		writeErr(w, s.fail(err))
		return
	}
	decrypt := r.URL.Query().Get("decrypt") == "true"
	if err := audited(ctx, audit.Entry{Action: "backup.download", ProjectID: b.ProjectID, TargetKind: "backup", TargetID: b.ID, TargetName: b.ResourceName,
		Meta: map[string]bool{"decrypted": decrypt}}); err != nil {
		writeErr(w, s.fail(err))
		return
	}
	stamp := b.CreatedAt.UTC().Format("20060102-150405")
	name := fmt.Sprintf("%s-%s", slugName(b.ResourceName), stamp)
	var body io.ReadCloser
	if decrypt {
		src, err := svc.Open(ctx, dst, b.ObjectKey)
		if err != nil {
			writeErr(w, s.fail(err))
			return
		}
		body = src
		name += plainExt(b)
	} else {
		obj, err := dst.Get(ctx, b.ObjectKey, 0, -1)
		if err != nil {
			writeErr(w, s.fail(err))
			return
		}
		body = obj
		name += ".kbk"
		w.Header().Set("Content-Length", fmt.Sprint(b.StoredBytes))
	}
	defer func() { _ = body.Close() }()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("X-Kild-Key-Id", b.KeyID)
	w.Header().Set("Cache-Control", "no-store")
	if _, err := io.Copy(w, body); err != nil {
		s.log.Warn("backup download interrupted", "backup", b.ID, "err", err) // headers are sent; the client sees a short body
	}
}

func (s *Server) serveBackupLog(w http.ResponseWriter, r *http.Request, svc *backup.Service, id string, running func() bool) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if err := svc.StreamLog(r.Context(), id, r.URL.Query().Get("follow") == "true", running, w); err != nil && !errors.Is(err, context.Canceled) {
		s.log.Warn("backup log stream ended", "id", id, "err", err)
	}
}

func plainExt(b *store.Backup) string {
	switch {
	case b.Method == backup.MethodMachine:
		return ".tar.zst"
	case b.Method != "dump":
		return ".tar"
	case b.Engine == "redis":
		return ".rdb"
	case b.Engine == "mongo":
		return ".archive.gz"
	}
	return ".sql"
}

func slugName(n string) string {
	out := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' {
			return r
		}
		if r >= 'A' && r <= 'Z' {
			return r + 32
		}
		return '-'
	}, n)
	return firstNonEmpty(strings.Trim(out, "-"), "backup")
}
