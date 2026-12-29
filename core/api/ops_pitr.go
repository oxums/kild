package api

// Point-in-time recovery for Postgres (core/pitr, D351): one database's
// continuous archive, what it can be restored to, and a look inside a restored
// copy before it is swapped in. Restores themselves are POST /v1/restores with
// targetTime (ops_backup.go). Live: pitr.status on env.<id>, sent only when
// something changed and at most every pitr.status_interval.

import (
	"context"
	"errors"
	"maps"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/activity"
	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dbx"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/flags"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/pitr"
	"github.com/lu2000luk/kild/core/store"
)

var (
	_ = flags.Adopt(pitr.SetEnabled, flags.Beta)

	setPitrMarks = config.NewInt("pitr.timeline.events", 200, config.Desc("Events on the recovery timeline", "How many of a project's latest events are searched for deployments and explorer writes to mark on the recovery timeline."), config.Range(0, 5000), config.IsAdvanced())
)

func init() {
	for _, e := range []notify.EventType{
		{Name: "pitr.gap", Group: "Backups", Title: "Gap in a continuous archive", Description: "A stretch of time of a database can't be restored any more.", Severity: notify.Critical},
		{Name: "pitr.lagging", Group: "Backups", Title: "Continuous archive is behind", Description: "A database's archive is further behind than pitr.lag_warn. Nothing is lost yet.", Severity: notify.Warning},
		{Name: "pitr.slot_left", Group: "Backups", Title: "Replication slot left behind", Description: "Point-in-time recovery was turned off and Kild could not remove its replication slot, which keeps log in the database.", Severity: notify.Warning},
		{Name: "pitr.recovered", Group: "Backups", Title: "Continuous archive caught up", Description: "An archive that was behind is complete again, without a gap.", Severity: notify.Info},
	} {
		notify.RegisterEvent(e)
	}
}

// PitrTimeline is what the recovery band shows.
type PitrTimeline struct {
	pitr.Timeline
	Marks []PitrMark `json:"marks" nullable:"false" doc:"Notable moments, newest first: a restore usually goes to just before one."`
}

// PitrMark is a moment worth going back to.
type PitrMark struct {
	At           time.Time `json:"at"`
	Kind         string    `json:"kind" enum:"deployment,write" doc:"deployment: a service of the environment started deploying. write: someone changed data in the explorer."`
	Text         string    `json:"text"`
	Detail       string    `json:"detail,omitempty" doc:"The statement, or the commit message."`
	ResourceID   string    `json:"resourceId,omitempty"`
	DeploymentID string    `json:"deploymentId,omitempty"`
}

func (s *Server) startPITR(ctx context.Context) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.pitr.Run(ctx)
	}()
}

func (s *Server) registerPITR() {
	svc := s.backupService()
	s.pitr = pitr.New(pitr.Options{Store: s.st, Config: s.cfg, Backups: svc, DataDir: s.dataDir, Logger: s.log, Publish: s.bus.PublishEphemeral, Notify: svc.Notify,
		KeepSlot: func(ctx context.Context, envID, resID, slot string, keep bool) error { // s.pgha is made later
			return s.pgha.KeepSlot(ctx, envID, resID, slot, keep)
		},
		Held: s.mayReturn, // D379
	})
	tags := []string{"Backups"}

	env := func(ctx context.Context, act authz.Action, id string) (*domain.Environment, error) {
		p, err := me(ctx)
		if err != nil {
			return nil, err
		}
		e, _, err := s.Authz.Env(ctx, p, act, id)
		return e, err
	}
	audited := func(ctx context.Context, e *domain.Environment, resID, action string, details map[string]any) error {
		return s.st.Tx(ctx, func(tx store.Tx) error {
			if _, ok := tx.(audit.Store); !ok {
				return nil
			}
			return audit.Record(ctx, tx, audit.Entry{Action: action, ProjectID: e.ProjectID, TargetKind: "resource", TargetID: resID, After: details})
		})
	}

	type pitrPath struct {
		EnvID      string `path:"envId"`
		ResourceID string `path:"resourceId"`
	}
	type pitrOut struct{ Body *pitr.Status }
	huma.Register(s.api, huma.Operation{OperationID: "get-pitr", Method: http.MethodGet, Path: "/v1/environments/{envId}/resources/{resourceId}/pitr", Tags: tags,
		Summary: "Point-in-time recovery of a database", Description: "Whether its continuous archive is on, how far it reaches, and what it costs. While it is off, the running database is asked how much it writes, for the estimate."},
		func(ctx context.Context, in *pitrPath) (*pitrOut, error) {
			if _, err := env(ctx, authz.Read, in.EnvID); err != nil {
				return nil, s.fail(err)
			}
			v, err := s.pitr.Status(ctx, in.EnvID, in.ResourceID, true)
			return &pitrOut{v}, s.fail(err)
		})

	type putPitrIn struct {
		EnvID      string `path:"envId"`
		ResourceID string `path:"resourceId"`
		Body       struct {
			Enabled       bool   `json:"enabled"`
			WindowMs      *int64 `json:"windowMs,omitempty" minimum:"0" maximum:"31622400000" doc:"How far back it can be restored. Left out: as it is now. 0: pitr.window. Moments older than a shorter window are deleted."`
			DestinationID string `json:"destinationId,omitempty" doc:"Empty: the one in use, else the default destination. Another one starts a new archive there."`
			Confirm       string `json:"confirm,omitempty" doc:"Only asked for (428) when the database has replication slots of its own: Kild's limit on the kept log applies to them too. Any text."`
			ConfirmDelete bool   `json:"confirmDelete,omitempty" doc:"Required when a shorter window deletes moments that can be restored now: the answer says how much (428)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "put-pitr", Method: http.MethodPut, Path: "/v1/environments/{envId}/resources/{resourceId}/pitr", Tags: tags,
		Summary: "Turn point-in-time recovery on or off",
		Description: "On: checks the running database first and changes nothing when something is missing. Nothing restarts. Moments can be restored once the first base backup is done. " +
			"Off: archives the last changes, removes the replication slot, and keeps what is archived until it is older than the window."},
		func(ctx context.Context, in *putPitrIn) (*pitrOut, error) {
			e, err := env(ctx, authz.Edit, in.EnvID)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Body.Enabled && in.Body.WindowMs != nil && !in.Body.ConfirmDelete { // turning it off leaves the window as it is
				l, err := s.pitr.LessWindow(ctx, in.EnvID, in.ResourceID, *in.Body.WindowMs)
				if err := s.askDeletes(ctx, deletesFor(l), err, `"confirmDelete": true`); err != nil {
					return nil, err
				}
			}
			err = s.pitr.Set(ctx, in.EnvID, in.ResourceID, pitr.Change{Enabled: in.Body.Enabled, WindowMs: in.Body.WindowMs, DestinationID: in.Body.DestinationID, Accept: strings.TrimSpace(in.Body.Confirm) != ""})
			var ask *pitr.AcceptError
			if errors.As(err, &ask) {
				return nil, problem(http.StatusPreconditionRequired, "confirmation_required", "This database has replication slots of its own",
					"To keep an outage from filling the disk, Kild sets max_slot_wal_keep_size, and Postgres applies that to every slot: "+strings.Join(ask.Slots, ", ")+
						". A replica that is away for longer than that has to be set up again. If you set max_slot_wal_keep_size yourself first, Kild leaves it alone. Confirm to accept the limit.")
			}
			if err != nil {
				return nil, s.fail(err)
			}
			if err := audited(ctx, e, in.ResourceID, "pitr.update", map[string]any{"enabled": in.Body.Enabled, "windowMs": in.Body.WindowMs}); err != nil {
				return nil, s.fail(err)
			}
			v, err := s.pitr.Status(ctx, in.EnvID, in.ResourceID, false)
			return &pitrOut{v}, s.fail(err)
		})

	type pitrTimelineIn struct {
		EnvID      string    `path:"envId"`
		ResourceID string    `path:"resourceId"`
		From       time.Time `query:"from" doc:"Only what reaches past this moment. Empty: everything."`
		To         time.Time `query:"to" doc:"Only what begins before this moment."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-pitr-timeline", Method: http.MethodGet, Path: "/v1/environments/{envId}/resources/{resourceId}/pitr/timeline", Tags: tags,
		Summary: "What a database can be restored to", Description: "Windows in which every moment can be restored, the gaps between them and why they are there, base backups, and notable moments (deployments, explorer writes)."},
		func(ctx context.Context, in *pitrTimelineIn) (*struct{ Body *PitrTimeline }, error) {
			e, err := env(ctx, authz.Read, in.EnvID)
			if err != nil {
				return nil, s.fail(err)
			}
			t, err := s.pitr.Timeline(ctx, in.EnvID, in.ResourceID, in.From, in.To)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &PitrTimeline{Timeline: *t}
			if out.Marks, err = s.pitrMarks(ctx, e, in.ResourceID, in.From, in.To); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *PitrTimeline }{out}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "create-pitr-base", Method: http.MethodPost, Path: "/v1/environments/{envId}/resources/{resourceId}/pitr/base", Tags: tags,
		Summary: "Take a base backup now", DefaultStatus: http.StatusAccepted,
		Description: "Restores to moments after it replay less log and are faster. If one is queued or running, that one is returned."},
		func(ctx context.Context, in *pitrPath) (*struct{ Body *store.Backup }, error) {
			if _, err := env(ctx, authz.Edit, in.EnvID); err != nil {
				return nil, s.fail(err)
			}
			b, err := s.pitr.TakeBase(ctx, in.EnvID, in.ResourceID, "")
			return &struct{ Body *store.Backup }{b}, s.fail(err)
		})

	// ---- the restored copy ----

	// The copy listens on its own container's loopback only and trusts it.
	openCopy := func(ctx context.Context, id string) (dbx.Client, error) {
		r, err := s.st.GetRestore(ctx, id)
		if err != nil {
			return nil, err
		}
		e, err := env(ctx, authz.Edit, r.TargetEnvironmentID) // rows can reveal anything: Edit, as in the explorer
		if err != nil {
			return nil, err
		}
		w, vars, err := svc.Preview(ctx, r)
		if err != nil {
			return nil, err
		}
		vars = maps.Clone(vars)
		vars["POSTGRES_PASSWORD"] = "any"
		port := 5432
		if n, err := strconv.Atoi(vars["PGPORT"]); err == nil {
			port = n // the copy listens where the database does
		}
		u, err := explorerURL("postgres", vars, "127.0.0.1", port)
		if err != nil {
			return nil, err
		}
		o := s.dbOptions(ctx, e)
		o.Dial = func(ctx context.Context, _, _ string) (net.Conn, error) { return pitr.Dial(ctx, w, uint32(port)) }
		c, err := dbx.Open(ctx, dbx.Postgres, u, o)
		if err != nil {
			return nil, dbProblem(err)
		}
		return c, nil
	}

	type restoreCopyOut struct{ Body *store.Restore }
	huma.Register(s.api, huma.Operation{OperationID: "start-restore-preview", Method: http.MethodPost, Path: "/v1/restores/{id}/preview", Tags: tags,
		Summary: "Run a restored copy again", Description: "A point-in-time restore that is ready keeps its copy running for pitr.preview.ttl. This starts it again, for the full time."},
		func(ctx context.Context, in *idPath) (*restoreCopyOut, error) {
			r, err := s.st.GetRestore(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := env(ctx, authz.Edit, r.TargetEnvironmentID); err != nil {
				return nil, s.fail(err)
			}
			r, err = svc.StartPreview(ctx, in.ID)
			return &restoreCopyOut{r}, s.fail(err)
		})

	huma.Register(s.api, huma.Operation{OperationID: "list-restore-objects", Method: http.MethodGet, Path: "/v1/restores/{id}/database/objects", Tags: tags,
		Summary: "Tables of a restored copy", Description: "Like the explorer, on the copy a point-in-time restore made, before anything live changes."},
		func(ctx context.Context, in *idPath) (*struct{ Body []dbx.Object }, error) {
			c, err := openCopy(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			defer func() { _ = c.Close() }()
			objs, err := c.Objects(ctx)
			if err != nil {
				return nil, s.fail(dbProblem(err))
			}
			if objs == nil {
				objs = []dbx.Object{}
			}
			return &struct{ Body []dbx.Object }{objs}, nil
		})

	type copyBrowseIn struct {
		ID     string `path:"id"`
		Schema string `query:"schema"`
		Name   string `query:"name" doc:"Table or view."`
		Cursor string `query:"cursor" doc:"The previous page's next."`
		Limit  int    `query:"limit" minimum:"0" maximum:"10000" doc:"0: db.explorer.max_rows."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "browse-restore", Method: http.MethodGet, Path: "/v1/restores/{id}/database/browse", Tags: tags,
		Summary: "One page of a restored copy's table"},
		func(ctx context.Context, in *copyBrowseIn) (*struct{ Body *dbx.Result }, error) {
			c, err := openCopy(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			defer func() { _ = c.Close() }()
			res, err := c.Browse(ctx, dbx.BrowseRequest{Schema: in.Schema, Name: in.Name, Cursor: in.Cursor, Limit: in.Limit})
			if err != nil {
				return nil, s.fail(dbProblem(err))
			}
			return &struct{ Body *dbx.Result }{res}, nil
		})

	type copyQueryIn struct {
		ID   string `path:"id"`
		Body struct {
			Query string `json:"query" minLength:"1" maxLength:"1048576" doc:"One SQL statement. The copy is read-only: what you look at is what a swap puts in place."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "query-restore", Method: http.MethodPost, Path: "/v1/restores/{id}/database/query", Tags: tags,
		Summary: "Run a read-only statement on a restored copy"},
		func(ctx context.Context, in *copyQueryIn) (*struct{ Body *dbx.Result }, error) {
			c, err := openCopy(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			defer func() { _ = c.Close() }()
			res, err := c.Query(ctx, in.Body.Query, false)
			if err != nil {
				return nil, s.fail(dbProblem(err))
			}
			return &struct{ Body *dbx.Result }{res}, nil
		})
}

// pitrMarks finds deployments of the environment and explorer writes to this
// database among the project's latest events, in one query.
func (s *Server) pitrMarks(ctx context.Context, e *domain.Environment, resID string, from, to time.Time) ([]PitrMark, error) {
	out := []PitrMark{}
	n := setPitrMarks.Get(s.cfg, config.Instance)
	if n == 0 {
		return out, nil
	}
	items, err := activity.List(ctx, s.st, e.ProjectID, "", 0, n)
	if err != nil {
		return nil, err
	}
	for _, it := range items {
		m := PitrMark{Text: it.Text, Detail: it.Message, ResourceID: it.ResourceID, DeploymentID: it.DeploymentID}
		switch {
		case it.EnvironmentID != e.ID:
			continue
		case it.Kind == activity.DeployStarted:
			m.Kind = "deployment"
		case it.Kind == activityDBWrite && it.ResourceID == resID:
			m.Kind = "write"
		default:
			continue
		}
		if m.At, err = time.Parse(time.RFC3339Nano, it.Time); err != nil || !from.IsZero() && m.At.Before(from) || !to.IsZero() && m.At.After(to) {
			continue
		}
		out = append(out, m)
	}
	return out, nil
}

// dropCloneSlots removes the replication slots a cloned volume brought along
// from a database with point-in-time recovery: nobody reads them, and Postgres
// would keep log for them until the clone's disk is full.
func (s *Server) dropCloneSlots(ctx context.Context, envID, resID string, c dbx.Client) {
	if s.pitr == nil {
		return
	}
	if on, err := s.pitr.Managed(ctx, envID, resID); on || err != nil {
		return // its own worker looks after them
	}
	res, err := c.Query(ctx, pitr.OrphanSlotsSQL, true)
	if err != nil {
		s.log.Debug("clone replication slots", "resource", resID, "err", err)
	} else if len(res.Rows) > 0 {
		s.log.Info("removed replication slots a cloned volume brought along", "resource", resID, "slots", len(res.Rows))
	}
}
