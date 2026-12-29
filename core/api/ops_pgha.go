package api

// Postgres high availability (core/pgha, D360): one resource, one verb, like
// upgrades. GET /v1/databases/{id}/ha says what a database is and could be;
// POST plans, converts, switches over, promotes or goes back. The parts of a
// group are ordinary resources, so their logs, metrics and deployments are
// where they always are. Live: database.ha.updated on env.<id>, with the same view.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/flags"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/pgha"
	"github.com/lu2000luk/kild/core/pgupgrade"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/store"
)

var _ = flags.Adopt(pgha.SetEnabled, flags.Beta)

func init() {
	notify.RegisterEvent(notify.EventType{Name: "database.failover", Group: "Databases", Title: "Database failed over", Description: "The primary of a high-availability group was lost and another member took over, by itself.", Severity: notify.Warning})
	notify.RegisterEvent(notify.EventType{Name: "database.ha.degraded", Group: "Databases", Title: "Database less protected", Description: "A high-availability group lost members or voters for longer than pgha.degraded_after, or is complete again.", Severity: notify.Critical})
}

func (s *Server) startPGHA(ctx context.Context) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.pgha.Run(ctx)
	}()
}

func (s *Server) newPGHA() *pgha.Manager {
	svc := s.backupService()
	return pgha.New(pgha.Options{Store: s.st, Config: s.cfg, Backups: svc, Host: haHost{s}, Logger: s.log,
		World: &pgha.Containers{Backups: svc, Store: s.st, Node: s.dataNode},
		Notify: func(ctx context.Context, n pgha.Notice) {
			if s.p2.notify == nil {
				return
			}
			sev := notify.Info
			if n.Bad {
				sev = notify.Warning
				if n.Event == "database.ha.degraded" {
					sev = notify.Critical
				}
			}
			if err := s.p2.notify.Send(ctx, notify.Notification{Event: n.Event, Severity: sev, Title: n.Title, Body: n.Body, ProjectID: n.ProjectID, EnvironmentID: n.EnvironmentID, ResourceID: n.ResourceID}); err != nil {
				s.log.Warn("notification not sent", "event", n.Event, "err", err)
			}
		},
		Publish: func(envID, resID string, st *pgha.State) {
			s.bus.PublishEphemeral(store.NewEvent(context.Background(), domain.TopicEnv(envID), "database.ha.updated", resID, st))
		}})
}

// dataNode is the machine with a resource's data, the server's own without another one.
func (s *Server) dataNode(ctx context.Context, envID, resID string) string {
	if vol, err := s.dataVolumeOf(ctx, envID, resID); err == nil && s.fleet != nil {
		if l, ok := s.fleet.Book.Lease(deploy.VolumeKey(envID, vol)); ok && l.Node != "" {
			return l.Node
		}
	}
	return placement.Server
}

func (s *Server) registerPGHA() {
	s.pgha = s.newPGHA()
	tags := []string{"Databases"}

	type haPath struct {
		ID string `path:"id" doc:"The database, or any member of its group."`
	}
	type haOut struct{ Body *pgha.State }
	huma.Register(s.api, huma.Operation{OperationID: "get-database-ha", Method: http.MethodGet, Path: "/v1/databases/{id}/ha", Tags: tags,
		Summary: "High availability of a Postgres database", Description: "For a group: who the primary is, how far each replica is, the voters, what it survives, and what runs now. " +
			"For a single Postgres: what a conversion would give with the machines there are. Changes arrive as database.ha.updated on env.<id>, with the same body."},
		func(ctx context.Context, in *haPath) (*haOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, _, _, err := s.resource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.pgha.Get(ctx, e.ID, in.ID)
			return &haOut{v}, s.fail(upgradeProblem(err))
		})

	type haActIn struct {
		ID   string `path:"id" doc:"The database."`
		Body struct {
			Action       string `json:"action" enum:"plan,convert,switchover,promote,revert" doc:"plan: look, change nothing. convert: make a single Postgres a group, or arrange a group again for the machines there are now. switchover: another member becomes the primary, nothing is lost. promote: the same without the old primary, for when that is gone. revert: a single Postgres again, with the primary's data."`
			Replicas     int    `json:"replicas,omitempty" minimum:"0" maximum:"8" doc:"plan, convert: copies besides the primary. 0: pgha.replicas, or as many as there are."`
			Synchronous  *bool  `json:"synchronous,omitempty" doc:"plan, convert: a commit waits for a replica, so that a failover loses nothing. Left out: pgha.synchronous, or as it is."`
			To           string `json:"to,omitempty" maxLength:"128" doc:"switchover, promote: a member's name or id. Left out: the one that is furthest."`
			MachineIsOff bool   `json:"machineIsOff,omitempty" doc:"promote: somebody made sure that every machine named by still_on is switched off. Asked for when Kild can't reach the old primary's, or so many that another member may lead there."`
			Confirm      string `json:"confirm,omitempty" doc:"Everything but plan: the database's name."`
		}
	}
	type haActOut struct {
		Body struct {
			Plan  *pgha.Plan  `json:"plan" doc:"Only for plan."`
			State *pgha.State `json:"state"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "change-database-ha", Method: http.MethodPost, Path: "/v1/databases/{id}/ha", Tags: tags,
		Summary: "Make a Postgres database highly available, and look after its group",
		Description: "Answers at once; the state's op says how far it is. Everything but plan answers 428 with what will happen until confirm is the database's name. " +
			"promote answers 409 primary_answers as long as the primary answers, and 409 still_on while machines that may have a primary can't be reached and nobody said that they are off: two primaries would each take writes. " +
			"A conversion that does not work starts the single Postgres again, on the volume it always had."},
		func(ctx context.Context, in *haActIn) (*haActOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			b := in.Body
			e, pr, _, r, err := s.resource(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &haActOut{}
			q := pgha.Request{EnvironmentID: e.ID, ResourceID: in.ID, By: p.User.ID, Confirm: b.Confirm, Replicas: b.Replicas, Synchronous: b.Synchronous, To: b.To, Off: b.MachineIsOff,
				OnTx: func(tx store.Tx) error {
					if err := s.travelling(ctx, tx, e.ID, in.ID); err != nil { // D379
						return err
					}
					return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "database.ha." + b.Action, TargetKind: "resource", TargetID: in.ID, TargetName: r.Name, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID,
						Meta: map[string]string{"environment": e.ID, "to": b.To, "machineIsOff": fmt.Sprint(b.MachineIsOff)}})
				}}
			if b.Action == "convert" || b.Action == "revert" { // the other two are for an emergency: nothing holds them up
				if err := s.approvalGate(ctx, p, e); err != nil {
					return nil, s.fail(err)
				}
				if err := s.gates.Ahead(ctx, p, e, pr, false); err != nil {
					return nil, s.fail(err)
				}
			}
			switch b.Action {
			case "plan":
				out.Body.Plan, err = s.pgha.Plan(ctx, q)
			case "convert":
				err = s.pgha.Convert(ctx, q)
			case "switchover":
				err = s.pgha.Switchover(ctx, q)
			case "promote":
				err = s.pgha.Promote(ctx, q)
			case "revert":
				err = s.pgha.Revert(ctx, q)
			}
			if err != nil {
				return nil, s.fail(upgradeProblem(err))
			}
			out.Body.State, err = s.pgha.Get(ctx, e.ID, in.ID)
			return out, s.fail(err)
		})
}

// haBusy refuses to start, stop or restart a part of a group by hand while the
// group is being changed; with stop, at any time.
func (s *Server) haBusy(ctx context.Context, st store.Ops, r *domain.Resource, resID string, stop bool) error {
	if s.pgha == nil {
		return nil
	}
	return upgradeProblem(s.pgha.Busy(ctx, st, r, resID, stop))
}

// haEdited looks at a revision a person made: what a group keeps together may
// not be changed part by part, and a deleted database takes its group with it.
func (s *Server) haEdited(ctx context.Context, tx store.Tx, envID string, before *domain.Document, rev *domain.Revision) (*domain.Revision, error) {
	if s.pgha == nil {
		return rev, nil
	}
	doc, err := s.pgha.Edited(ctx, tx, envID, before, rev.Document)
	if err != nil || doc == nil {
		return rev, upgradeProblem(err)
	}
	return tx.AppendRevision(ctx, envID, rev.Number, doc, "The database's high-availability group goes with it")
}

// haHost is what core/pgha needs of deployments, the project and the machines.
type haHost struct{ s *Server }

func (h haHost) Nodes() []placement.Node {
	if h.s.fleet == nil {
		return []placement.Node{{ID: placement.Server, Name: placement.Server, MemoryFree: -1}}
	}
	return h.s.fleet.List()
}

func (h haHost) StartsEmpty(ctx context.Context, envID, resID string) (string, error) {
	e, err := h.s.st.GetEnvironment(ctx, envID)
	if err != nil {
		return "", err
	}
	head, err := h.s.st.GetRevision(ctx, envID, 0)
	if err != nil {
		return "", err
	}
	return h.s.deploy.StartsEmpty(ctx, e, head.Document, resID)
}

func (h haHost) Stop(ctx context.Context, envID, resID string) error {
	ctx = store.WithActor(ctx, "system")
	for ctx.Err() == nil {
		d, err := upgradeHost(h).find(ctx, envID, resID)
		if err != nil || d == nil {
			return err
		}
		switch d.State {
		case domain.DeployPaused:
			return nil
		case domain.DeployActive, domain.DeploySleeping:
			// Paused with a container that did not stop is fine too: core/pgha looks after that itself, unless its machine is away.
			if _, err := h.s.deploy.PauseResource(ctx, envID, resID, "its high-availability group", nil); err != nil && !errors.Is(err, store.ErrConflict) {
				if d, ferr := upgradeHost(h).find(ctx, envID, resID); ferr != nil || d != nil && d.State != domain.DeployPaused {
					return err
				}
			}
		default:
			if _, err := h.s.deploy.Abort(ctx, d, "its high-availability group"); err != nil && !errors.Is(err, store.ErrConflict) {
				return err
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(250 * time.Millisecond):
		}
	}
	return ctx.Err()
}

func (h haHost) Start(ctx context.Context, envID, resID, depID string) error {
	ctx = store.WithActor(ctx, "system")
	for {
		var d *domain.Deployment
		var err error
		if depID == "" {
			d, err = upgradeHost(h).find(ctx, envID, resID)
		} else {
			d, err = h.s.st.GetDeployment(ctx, depID)
		}
		if err != nil {
			return err
		}
		if d == nil {
			return fmt.Errorf("%w: it has no deployment to start", store.ErrNotFound)
		}
		switch d.State {
		case domain.DeployActive, domain.DeploySleeping, domain.DeployWaiting: // it waits for its machine, and starts by itself
			return nil
		case domain.DeployPaused:
			_, err := h.s.deploy.ResumeResource(ctx, envID, resID, nil)
			if err != nil && !errors.Is(err, deploy.ErrStillStarting) && !errors.Is(err, store.ErrConflict) {
				return err
			}
		case domain.DeployFailed, domain.DeployCrashed, domain.DeployCancelled, domain.DeploySkipped, domain.DeployRemoved, domain.DeployDraining:
			return fmt.Errorf("deployment %s is %s: %s", d.ID, d.State, d.Message)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (h haHost) Commit(ctx context.Context, c pgha.Change) error {
	s := h.s
	ctx = store.WithActor(ctx, firstNonEmpty(c.By, "system"))
	e, err := s.st.GetEnvironment(ctx, c.EnvironmentID)
	if err != nil {
		return err
	}
	var before *domain.Document
	after := func(tx store.Tx, rev *domain.Revision) error {
		for id := range before.Resources {
			if rev.Document.Resources[id] == nil {
				if err := s.deploy.Teardown(ctx, tx, e.ID, id); err != nil {
					return err
				}
			}
		}
		req := deploy.Request{Env: e, Doc: rev.Document, Revision: rev.Number, Title: c.Message}
		done := map[string]string{}
		for _, id := range c.Reload {
			if req.Resource = id; rev.Document.Resources[id] == nil {
				continue
			}
			d, ok, err := s.deploy.LiveReload(ctx, tx, req)
			if err != nil {
				return err
			}
			if ok {
				done[id] = d.ID
			}
		}
		for _, id := range c.Deploy {
			if req.Resource = id; rev.Document.Resources[id] == nil {
				continue
			}
			var d *domain.Deployment
			if old := c.Rollback[id]; old != "" { // the image by digest, and the variables, that it ran with
				was, err := tx.GetDeployment(ctx, old)
				if err == nil {
					d, err = s.deploy.Rollback(ctx, tx, was, c.Message)
				}
				if err != nil && !errors.Is(err, store.ErrNotFound) && !errors.Is(err, store.ErrInvalid) {
					return err
				}
			}
			if d == nil {
				var err error
				if d, err = s.deploy.Create(ctx, tx, req); err != nil {
					return err
				}
			}
			if err := s.gates.Let(ctx, tx, e.ID, d.ID, c.By, c.Message); err != nil { // the group waits for it: nothing may hold this
				return err
			}
			done[id] = d.ID
		}
		if c.After != nil {
			return c.After(tx, done)
		}
		return nil
	}
	if c.Edit == nil {
		return s.st.Tx(ctx, func(tx store.Tx) error {
			head, err := tx.GetRevision(ctx, e.ID, 0)
			if err != nil {
				return err
			}
			before = head.Document
			return after(tx, head)
		})
	}
	return s.pgCommit(ctx, e, c.Message, func(tx store.Tx, doc *domain.Document) error {
		before = doc.Clone()
		return c.Edit(tx, doc)
	}, after)
}

// haPrimary, haFailover and haSwap are core/backup's hooks. The backup service is made before the manager.
func (s *Server) haPrimary(ctx context.Context, doc *domain.Document, resID string) string {
	if s.pgha == nil {
		return resID
	}
	return s.pgha.Primary(ctx, doc, resID)
}

func (s *Server) haFailover(ctx context.Context, envID, resID string, since time.Time) bool {
	return s.pgha != nil && s.pgha.Failover(ctx, envID, resID, since)
}

func (s *Server) haSwap(ctx context.Context, tx store.Tx, w backup.GroupSwap) error {
	if s.pgha == nil {
		return fmt.Errorf("%w: high availability is not running on this server", store.ErrConflict)
	}
	return s.pgha.SwapGroup(ctx, tx, w)
}

// haGroup is core/pgupgrade's hook: a group is not upgraded in place.
func (s *Server) haGroup(ctx context.Context, _, resID string) (*pgupgrade.Group, error) {
	if s.pgha == nil {
		return nil, nil
	}
	members, err := s.pgha.Members(ctx, resID)
	if err != nil {
		return nil, err
	}
	if in, err := s.pgha.InGroup(ctx, resID); err != nil || !in {
		return nil, err
	}
	return &pgupgrade.Group{Members: members, Order: "Make it a single Postgres first (Data, Availability, or kild db ha <name> --revert), upgrade that, then make it highly available again."}, nil
}
