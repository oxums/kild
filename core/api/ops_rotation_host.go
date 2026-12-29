package api

// The secret rotation engine's seams into Kild (core/rotation, D205): runs
// as store records, the system changeset that switches a value, redeploys
// through the deploy engine, the database through core/dbx, function hooks,
// notifications and the audit log.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/activity"
	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/dbx"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/functions"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/rotation"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/vars"
)

const (
	jobRotationAdvance = "rotation.advance" // one step of a run (args: run id)
	jobRotationTick    = "rotation.tick"    // self-rebooking: schedules, ages, lost jobs
	evRotationUpdated  = "rotation.updated"
	recRotationNotice  = "secret.rotation.notice" // a notification already sent (dedup across restarts)
)

type rotationHost struct{ s *Server }

var _ rotation.Host = rotationHost{}

func (h rotationHost) Tx(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) error {
	return h.s.st.Tx(store.WithActor(ctx, actorOr(ctx)), func(tx store.Tx) error { return fn(ctx, tx) })
}

func actorOr(ctx context.Context) string {
	if a := store.Actor(ctx); a != "" {
		return a
	}
	return "system"
}

func (h rotationHost) Load(ctx context.Context, id string) (*rotation.Run, error) {
	rec, err := h.s.st.GetRecord(ctx, rotation.RecordKind, id)
	if err != nil {
		return nil, err
	}
	var r rotation.Run
	if err := json.Unmarshal(rec.Data, &r); err != nil {
		return nil, fmt.Errorf("rotation %s: unreadable record: %w", id, err)
	}
	return &r, nil
}

func (h rotationHost) SaveTx(ctx context.Context, tx store.Tx, r *rotation.Run, next time.Time) error {
	if r.ID == "" {
		r.ID = domain.NewID("rot")
	} else {
		cur, err := tx.GetRecord(ctx, rotation.RecordKind, r.ID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if cur != nil {
			var stored struct {
				Version int    `json:"version"`
				Step    string `json:"step"`
			}
			if err := json.Unmarshal(cur.Data, &stored); err != nil {
				return err
			}
			if stored.Version != r.Version {
				return fmt.Errorf("%w: rotation %s moved on meanwhile", store.ErrConflict, r.ID)
			}
			if stored.Step == rotation.StepCreate && r.Step == rotation.StepSet { // the environment may go back in time since Busy was asked (D379)
				if err := h.s.travelling(ctx, tx, r.EnvironmentID, ""); err != nil {
					return err
				}
			}
		}
	}
	r.Version++
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	if r.UpdatedAt.IsZero() {
		r.UpdatedAt = r.CreatedAt
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := tx.PutRecord(ctx, &store.Record{Kind: rotation.RecordKind, ID: r.ID, Scope: "environment", ScopeID: r.EnvironmentID, Data: data}); err != nil {
		return err
	}
	if err := tx.Emit(store.NewEvent(ctx, domain.TopicEnv(r.EnvironmentID), evRotationUpdated, r.ID, r.View())); err != nil {
		return err
	}
	if next.IsZero() {
		return nil
	}
	return h.book(ctx, tx, r, next)
}

func (h rotationHost) book(ctx context.Context, ops store.Ops, r *rotation.Run, at time.Time) error {
	if h.s.jobs == nil {
		return nil
	}
	_, err := jobs.Enqueue(ctx, ops, h.s.cfg, jobRotationAdvance, map[string]string{"id": r.ID},
		jobs.UniqueKey("rotation:"+r.ID+":"+strconv.Itoa(r.Version)), jobs.At(at), jobs.MaxAttempts(20))
	return err
}

func (h rotationHost) Book(ctx context.Context, r *rotation.Run, at time.Time) error {
	return h.book(ctx, h.s.st, r, at)
}

func (h rotationHost) Runs(ctx context.Context, envID string, active bool) ([]*rotation.Run, error) {
	return h.runs(ctx, h.s.st, envID, active)
}

func (h rotationHost) runs(ctx context.Context, st store.Ops, envID string, active bool) ([]*rotation.Run, error) {
	f := store.RecordFilter{Kind: rotation.RecordKind, Newest: true}
	if envID != "" {
		f.Scope, f.ScopeIDs = "environment", []string{envID}
	}
	var out []*rotation.Run
	p := store.Page{Limit: 500}
	for { // shortcut: reads every run of the scope; add a state index if histories grow past a few thousand
		list, err := st.ListRecords(ctx, f, p)
		if err != nil {
			return nil, err
		}
		for _, rec := range list.Items {
			var r rotation.Run
			if err := json.Unmarshal(rec.Data, &r); err != nil {
				continue
			}
			if !active || !r.Terminal() {
				out = append(out, &r)
			}
		}
		if list.Next == "" {
			return out, nil
		}
		p.After = list.Next
	}
}

func (h rotationHost) Head(ctx context.Context, envID string) (*domain.Environment, *domain.Revision, error) {
	e, err := h.s.st.GetEnvironment(ctx, envID)
	if err != nil {
		return nil, nil, err
	}
	rev, err := h.s.st.GetRevision(ctx, envID, 0)
	return e, rev, err
}

func (h rotationHost) Revision(ctx context.Context, envID string, n int64) (*domain.Revision, error) {
	return h.s.st.GetRevision(ctx, envID, n)
}

func (h rotationHost) Environments(ctx context.Context) ([]*domain.Environment, map[string]*domain.Revision, error) {
	list, err := h.s.st.ListProjects(ctx, store.ProjectFilter{}, store.Page{Limit: 100_000})
	if err != nil {
		return nil, nil, err
	}
	ids := make([]string, len(list.Items))
	for i, p := range list.Items {
		ids[i] = p.ID
	}
	envs, err := h.s.st.ListEnvironments(ctx, ids...)
	if err != nil {
		return nil, nil, err
	}
	envIDs := make([]string, len(envs))
	for i, e := range envs {
		envIDs[i] = e.ID
	}
	heads, err := h.s.st.HeadDocuments(ctx, envIDs)
	return envs, heads, err
}

func (h rotationHost) Seal(ctx context.Context, projectID, envID, owner, name, plaintext string) (string, error) {
	return vars.Seal(ctx, h.s.st.Sealer(), h.s.st, projectID, envID, owner, name, plaintext)
}

func (h rotationHost) Open(ctx context.Context, _, envID, owner, name, sealed string) (string, error) {
	return vars.NewOpener(h.s.st.Sealer(), h.s.st, envID)(ctx, owner, name, sealed)
}

func (h rotationHost) Busy(ctx context.Context, envID string, ids []string) (string, error) {
	if why, err := h.s.travelWhy(ctx, envID); err != nil || why != "" || len(ids) == 0 { // D379
		return why, err
	}
	latest, err := h.s.st.LatestDeployments(ctx, envID)
	if err != nil {
		return "", err
	}
	_, head, err := h.Head(ctx, envID)
	if err != nil {
		return "", err
	}
	name := func(id string) string {
		if r := head.Document.Resources[id]; r != nil {
			return r.Name
		}
		return id
	}
	for _, id := range ids {
		if d := latest[id]; d != nil {
			switch d.State {
			case domain.DeployQueued, domain.DeployWaiting, domain.DeployBuilding, domain.DeployDeploying:
				return name(id) + " is deploying now (" + string(d.State) + ").", nil
			}
		}
	}
	rolls, err := h.s.deploy.ListRollouts(ctx, envID)
	if err != nil {
		return "", err
	}
	for _, r := range rolls {
		if !r.Terminal() && slices.Contains(ids, r.ResourceID) {
			return "A " + r.Strategy + " release of " + name(r.ResourceID) + " is running.", nil
		}
	}
	return "", nil
}

func (h rotationHost) Gate(ctx context.Context, envID string) error {
	return h.s.gates.MayStart(ctx, envID, deploy.TriggerRotation)
}

func rotationAuthor(runID string) string { return "kild-rotation:" + runID }

// variablePatch is the merge patch that sets one variable (and its login
// variable) of owner, with the rotation metadata the run leaves behind.
func variablePatch(owner, name, sealed, userVar, login string, meta *domain.VariableRotation) domain.Patch {
	rot := map[string]any{"rotatedAt": nil}
	if meta.RotatedAt != nil && !meta.RotatedAt.IsZero() {
		rot["rotatedAt"] = meta.RotatedAt
	}
	if meta.BaseLogin != "" {
		rot["baseLogin"], rot["clone"] = meta.BaseLogin, meta.Clone
	}
	edits := map[string]any{name: map[string]any{"value": sealed, "sealed": true, "secretRef": nil, "rotation": rot}}
	if login != "" && userVar != "" {
		edits[userVar] = map[string]any{"value": login}
	}
	if owner == vars.SharedOwner {
		return domain.Patch{Op: domain.PatchUpdate, Value: mustJSON(map[string]any{"sharedVariables": edits})}
	}
	return domain.Patch{ResourceID: owner, Op: domain.PatchUpdate, Value: mustJSON(map[string]any{"variables": edits})}
}

func (h rotationHost) Switch(ctx context.Context, r *rotation.Run, value, login, expect string, meta *domain.VariableRotation,
	commit func(ctx context.Context, tx store.Tx, rev *domain.Revision) error) error {
	s := h.s
	ctx = store.WithActor(ctx, actorOr(ctx))
	env, err := s.st.GetEnvironment(ctx, r.EnvironmentID)
	if err != nil {
		return err
	}
	sealed, err := h.Seal(ctx, r.ProjectID, r.EnvironmentID, r.Owner, r.Name, value)
	if err != nil {
		return err
	}
	var csID string
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		cs, err := tx.OpenChangeset(ctx, env.ID, rotationAuthor(r.ID))
		if err != nil {
			return err
		}
		if _, err := tx.AddPatch(ctx, cs.ID, variablePatch(r.Owner, r.Name, sealed, r.UserVar, login, meta)); err != nil {
			return err
		}
		csID = cs.ID
		return tx.SetChangesetMessage(ctx, cs.ID, "Secret rotation of "+r.Name+" ("+r.ID+")")
	})
	if err != nil {
		return err
	}
	_, _, err = s.applyChangeset(ctx, nil, env, func(tx store.Tx) (*domain.Changeset, error) {
		head, err := tx.GetRevision(ctx, env.ID, 0)
		if err != nil {
			return nil, err
		}
		if v, ok := variableOf(head.Document, r.Owner, r.Name); !ok || v.Value != expect {
			return nil, fmt.Errorf("%w: %s was changed by hand during the rotation", store.ErrConflict, r.Name)
		}
		return tx.GetChangeset(ctx, csID)
	}, "Secret rotation of "+r.Name, false, false, func(tx store.Tx, rev *domain.Revision) error { return commit(ctx, tx, rev) })
	if errors.Is(err, store.ErrConflict) {
		_ = s.st.DiscardChangeset(ctx, csID) // the hand edit wins; don't leave the rotation's draft behind
	}
	return err
}

func variableOf(doc *domain.Document, owner, name string) (domain.Variable, bool) {
	if owner == vars.SharedOwner {
		v, ok := doc.SharedVariables[name]
		return v, ok
	}
	if r := doc.Resources[owner]; r != nil {
		v, ok := r.Variables[name]
		return v, ok
	}
	return domain.Variable{}, false
}

func (h rotationHost) Deploy(ctx context.Context, tx store.Tx, r *rotation.Run, ids []string) (map[string]string, error) {
	s := h.s
	env, err := tx.GetEnvironment(ctx, r.EnvironmentID)
	if err != nil {
		return nil, err
	}
	proj, err := tx.GetProject(ctx, env.ProjectID)
	if err != nil {
		return nil, err
	}
	head, err := tx.GetRevision(ctx, env.ID, 0)
	if err != nil {
		return nil, err
	}
	serving, err := tx.ServingDeployments(ctx, env.ID)
	if err != nil {
		return nil, err
	}
	if s.pgha != nil { // the parts of a high-availability group start anew one after the other; the run waits for them before it retires the old value (D360)
		if ids, err = s.pgha.Roll(ctx, tx, head.Document, ids); err != nil {
			return nil, err
		}
		if r.Rotator == domain.RotatorDatabase && r.Wave == 0 {
			if err := s.pgha.Rotate(ctx, tx, r.Database); err != nil {
				return nil, err
			}
		}
	}
	out := map[string]string{}
	for _, id := range ids {
		res := head.Document.Resources[id]
		sv := serving[id]
		if res == nil || !deployable(res.Kind) || sv == nil { // never deployed, or paused by hand: it gets the value when it next starts
			continue
		}
		req := deploy.Request{Project: proj, Env: env, Doc: head.Document, Revision: head.Number, Resource: id,
			Title: "Secret rotation: " + r.Name, Trigger: deploy.TriggerRotation}
		if !builds(res) {
			req.Reuse = sv // new processes with the image it runs: no build (D74)
		}
		d, err := s.deployRequest(ctx, tx, req)
		if err != nil {
			return nil, fmt.Errorf("redeploying %s: %w", res.Name, err)
		}
		out[id] = d.ID
	}
	return out, nil
}

func (h rotationHost) Health(ctx context.Context, r *rotation.Run, ids []string) (map[string]rotation.Health, error) {
	serving, err := h.s.st.ServingDeployments(ctx, r.EnvironmentID)
	if err != nil {
		return nil, err
	}
	out := map[string]rotation.Health{}
	for _, id := range ids {
		if sv := serving[id]; sv != nil && sv.Revision >= r.SwitchRevision && (sv.State == domain.DeployActive || sv.State == domain.DeploySleeping) {
			out[id] = rotation.Health{State: "ok"}
			continue
		}
		d, err := h.s.st.GetDeployment(ctx, r.Deployments[id])
		if errors.Is(err, store.ErrNotFound) {
			out[id] = rotation.Health{State: "failed", Message: "its deployment is gone"}
			continue
		}
		if err != nil {
			return nil, err
		}
		switch d.State {
		case domain.DeployFailed, domain.DeployCrashed, domain.DeployCancelled, domain.DeploySkipped, domain.DeployRemoved:
			out[id] = rotation.Health{State: "failed", Message: strings.TrimSpace(string(d.State) + ": " + d.Message)}
		case domain.DeployWaiting:
			out[id] = rotation.Health{State: "waiting", Message: d.Message}
		default:
			out[id] = rotation.Health{State: "running", Message: d.Message}
		}
	}
	return out, nil
}

func (h rotationHost) OldUsers(ctx context.Context, envID string, ids []string, rev int64) ([]string, error) {
	list, err := h.s.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID,
		States: []domain.DeploymentState{domain.DeployActive, domain.DeploySleeping, domain.DeployPaused, domain.DeployDraining}}, store.Page{Limit: 1000})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, d := range list.Items {
		if d.Revision < rev && slices.Contains(ids, d.ResourceID) && !slices.Contains(out, d.ResourceID) {
			out = append(out, d.ResourceID)
		}
	}
	slices.Sort(out)
	return out, nil
}

// rotationDB is an administrator's connection to a database being rotated.
type rotationDB struct {
	*dbx.LoginRotator
	c             dbx.Client
	engine, admin string
}

func (d *rotationDB) Engine() string { return d.engine }
func (d *rotationDB) Admin() string  { return d.admin }
func (d *rotationDB) Close() error   { return d.c.Close() }

// adminURL is the database's administrator connection URL from its serving deployment.
func (h rotationHost) adminURL(ctx context.Context, r *rotation.Run) (engine, raw string, err error) {
	s := h.s
	env, head, err := h.Head(ctx, r.EnvironmentID)
	if err != nil {
		return "", "", err
	}
	res := head.Document.Resources[r.Database]
	if res == nil {
		return "", "", fmt.Errorf("the database %s is not in this environment", r.Database)
	}
	engine = s.engineOf(res)
	if engine != string(dbx.Postgres) && engine != string(dbx.MySQL) {
		return "", "", fmt.Errorf("%s runs %q: Kild rotates Postgres, MySQL and MariaDB logins only", res.Name, specOf(res).imageRef())
	}
	serving, err := s.st.ServingDeployments(ctx, env.ID)
	if err != nil {
		return "", "", err
	}
	at := whereDB(head.Document, serving, r.Database)
	if at.front == nil || at.front.State != domain.DeployActive {
		return "", "", fmt.Errorf("%s isn't running: deploy or wake it, then rotate again", res.Name)
	}
	ep, err := s.endpoint(ctx, at)
	if err != nil {
		return "", "", fmt.Errorf("can't find %s on the private network (%v); check the network component and that it is running", res.Name, err)
	}
	port := 0
	if m := templateMeta(res); m != nil {
		port = m.Port
	}
	if raw, err = explorerURL(engine, ep.Env, ep.IP, port); err == nil {
		raw, err = ep.Reach(raw)
	}
	return engine, raw, err
}

func withLogin(raw, user, password string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.User = url.UserPassword(user, password)
	return u.String()
}

func (h rotationHost) OpenDB(ctx context.Context, r *rotation.Run, alt string) (rotation.DB, error) {
	engine, raw, err := h.adminURL(ctx, r)
	if err != nil {
		return nil, err
	}
	u, _ := url.Parse(raw)
	admin := u.User.Username()
	opts := h.s.dbOptions(ctx, &domain.Environment{ID: r.EnvironmentID, ProjectID: r.ProjectID})
	c, err := dbx.Open(ctx, dbx.Engine(engine), raw, opts)
	var de *dbx.Error
	if err != nil && alt != "" && errors.As(err, &de) && de.Code == dbx.CodeAuthFailed {
		c, err = dbx.Open(ctx, dbx.Engine(engine), withLogin(raw, admin, alt), opts) // this run already changed the administrator's password
	}
	if err != nil {
		return nil, err
	}
	return &rotationDB{LoginRotator: dbx.NewLoginRotator(c, dbx.Engine(engine)), c: c, engine: engine, admin: admin}, nil
}

func (h rotationHost) Login(ctx context.Context, r *rotation.Run, user, password string) (string, error) {
	engine, raw, err := h.adminURL(ctx, r)
	if err != nil {
		return "", err
	}
	c, err := dbx.Open(ctx, dbx.Engine(engine), withLogin(raw, user, password), h.s.dbOptions(ctx, &domain.Environment{ID: r.EnvironmentID, ProjectID: r.ProjectID}))
	if err != nil {
		return "", err
	}
	defer func() { _ = c.Close() }()
	return dbx.CurrentUser(ctx, c)
}

func (h rotationHost) Invoke(ctx context.Context, r *rotation.Run, fnID string, header http.Header, body []byte) (int, []byte, error) {
	if h.s.fn == nil {
		return 0, nil, errors.New("functions are not available on this server")
	}
	res, err := h.s.fn.Invoke(ctx, r.EnvironmentID, fnID, functions.Request{Trigger: functions.TriggerHTTP, Method: http.MethodPost, Path: "/",
		Header: header, Body: body, Timeout: rotation.SetHookTimeout.Get(h.s.cfg, rotation.Chain(r.ProjectID, r.EnvironmentID)), Detail: "secret rotation"})
	if err != nil {
		return 0, nil, err
	}
	if res.Status == 0 && res.Error != "" {
		return 0, nil, errors.New(res.Error)
	}
	return res.Status, res.Body, nil
}

func (h rotationHost) Notify(ctx context.Context, r *rotation.Run, event, severity, title, body, dedup string) {
	s := h.s
	if dedup != "" { // notify.dedup_window is minutes; these repeat for days, so the key is kept
		sum := sha256.Sum256([]byte(dedup))
		id := "rn_" + hex.EncodeToString(sum[:12])
		if _, err := s.st.GetRecord(ctx, recRotationNotice, id); err == nil {
			return
		}
		if err := s.st.PutRecord(ctx, &store.Record{Kind: recRotationNotice, ID: id, Scope: "environment", ScopeID: r.EnvironmentID, Data: mustJSON(map[string]string{"key": dedup})}); err != nil {
			s.log.Warn("rotation notice not recorded", "err", err)
		}
	}
	link := "/p/" + r.ProjectID + "/e/" + r.EnvironmentID
	n := notify.Notification{Event: event, Severity: notify.Severity(severity), Title: title, Body: body, Link: link,
		ProjectID: r.ProjectID, EnvironmentID: r.EnvironmentID, Fields: map[string]string{"Variable": r.Name, "Of": r.OwnerName}}
	if r.Owner != vars.SharedOwner {
		n.ResourceID = r.Owner
	}
	if r.By != "" && r.By != "system" {
		n.UserIDs = []string{r.By}
	}
	s.lifeNotify(ctx, n)
	if r.ID != "" {
		ev := activity.Event(store.WithActor(ctx, "system"), r.ProjectID, activity.Entry{Kind: event, Text: title, Message: body, ActorID: "system", EnvironmentID: r.EnvironmentID, ResourceID: n.ResourceID})
		if err := s.bus.Publish(ctx, ev); err != nil {
			s.log.Warn("rotation activity not recorded", "err", err)
		}
	}
}

func (h rotationHost) Audit(ctx context.Context, r *rotation.Run, action string, meta map[string]string) {
	s := h.s
	ctx = store.WithActor(ctx, actorOr(ctx))
	m := map[string]string{"runId": r.ID, "environmentId": r.EnvironmentID, "owner": r.Owner, "rotator": r.Rotator}
	for k, v := range meta {
		if v != "" {
			m[k] = v
		}
	}
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		err := audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: action, TargetKind: "variable", TargetID: r.Key(), TargetName: r.OwnerName + " " + r.Name, ProjectID: r.ProjectID, Meta: m})
		if errors.Is(err, audit.ErrUnsupported) {
			return nil
		}
		return err
	})
	if err != nil {
		s.log.Warn("audit", "action", action, "err", err)
	}
}
