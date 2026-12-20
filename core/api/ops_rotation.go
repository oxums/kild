package api

// Secret rotation (D205): the API around core/rotation. A variable's
// rotation settings are staged like any edit (PUT .../rotation); a run is a
// record the engine moves step by step in durable jobs (create, set, test,
// switch, verify, finish) and undoes on failure. Rotating needs Edit and
// Deploy on the environment (secret.rotate in the plan; Kild has no
// per-permission roles, D247). Live: rotation.updated on env.<id>.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dbx"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/rotation"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/vars"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
)

func init() {
	for _, t := range []notify.EventType{
		{Name: rotation.EventRotated, Group: "Secrets", Title: "Secret rotated", Description: "A secret got a new value and every service using it was redeployed.", Severity: notify.Info},
		{Name: rotation.EventFailed, Group: "Secrets", Title: "Secret rotation failed", Description: "A rotation stopped and was undone or rolled back; the old value stays in use.", Severity: notify.Warning},
		{Name: rotation.EventWaiting, Group: "Secrets", Title: "Secret rotation waiting", Description: "A rotation has waited longer than rotation.grace.max_wait to retire the old value.", Severity: notify.Warning},
		{Name: rotation.EventDeferred, Group: "Secrets", Title: "Scheduled rotation deferred", Description: "A scheduled rotation is due but a deploy window holds it.", Severity: notify.Info},
		{Name: rotation.EventAge, Group: "Secrets", Title: "Old secret", Description: "A sealed variable without a rotation schedule is older than secrets.age.warn.", Severity: notify.Warning},
	} {
		notify.RegisterEvent(t)
	}
}

func (s *Server) registerRotation() {
	s.rot = rotation.New(rotationHost{s}, s.cfg, s.log)
	s.rot.HTTP = outbound.Client(s.cfg) // hooks: private addresses refused at connect (SSRF, edge case 10)
	if s.jobs != nil {
		s.jobs.Handle(jobRotationAdvance, s.rotationAdvanceJob)
		s.jobs.Handle(jobRotationTick, s.rotationTickJob)
	}
	s.registerRotationOps()
}

// startRotation books the first tick (later ticks book each other).
func (s *Server) startRotation(ctx context.Context) {
	if s.jobs == nil {
		return
	}
	if err := s.bookRotationTick(ctx, time.Now()); err != nil {
		s.log.Warn("rotation: first tick not booked; schedules and age warnings wait for the next restart", "err", err)
	}
}

func (s *Server) bookRotationTick(ctx context.Context, now time.Time) error {
	every := rotation.SetTick.Get(s.cfg, config.Instance)
	next := now.Truncate(every).Add(every)
	_, err := jobs.Enqueue(ctx, s.st, s.cfg, jobRotationTick, nil, jobs.UniqueKey("rotation:tick:"+strconv.FormatInt(next.Unix(), 10)), jobs.At(next), jobs.MaxAttempts(1))
	return err
}

func (s *Server) rotationTickJob(ctx context.Context, _ *domain.Job) error {
	now := time.Now()
	defer func() {
		if err := s.bookRotationTick(context.WithoutCancel(ctx), now); err != nil {
			s.log.Error("rotation: booking the next tick failed", "err", err)
		}
	}()
	s.rot.Tick(store.WithActor(ctx, "system"))
	return nil
}

func (s *Server) rotationAdvanceJob(ctx context.Context, j *domain.Job) error {
	var a struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(j.Args, &a); err != nil || a.ID == "" {
		return fmt.Errorf("rotation job without a run id: %s", j.Args)
	}
	return s.rot.Advance(store.WithActor(ctx, "system"), a.ID)
}

// ---- operations ----

// rotationOwner is the owner of a variable named by ?resource= (none: shared).
func rotationOwner(resource string) string { return cmpOrStr(resource, vars.SharedOwner) }

func cmpOrStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// RotationInput is a variable's rotation settings, as staged.
type RotationInput struct {
	Rotator          string `json:"rotator" enum:"random,database,hook" doc:"random: a new password Kild makes. database: a new password set on the database login too. hook: your endpoint or function makes it."`
	EveryDays        int    `json:"everyDays,omitempty" minimum:"0" maximum:"3650" doc:"Rotate on a schedule, every this many days (0: only when asked)."`
	Length           int    `json:"length,omitempty" minimum:"0" maximum:"256" doc:"random and database: the password length (0: rotation.password.length)."`
	Database         string `json:"database,omitempty" doc:"database: the database resource (default: the variable's own resource)."`
	UserVar          string `json:"userVar,omitempty" doc:"database: the variable holding the login name (default: the name with PASSWORD changed to USER)."`
	Hook             string `json:"hook,omitempty" doc:"hook: an https URL, or fn:<function id> of this environment."`
	RegenerateSecret bool   `json:"regenerateSecret,omitempty" doc:"hook: make a new signing secret (returned once)."`
}

// RotationStaged answers a staged settings change.
type RotationStaged struct {
	ChangesetID string `json:"changesetId"`
	HookSecret  string `json:"hookSecret,omitempty" doc:"Only when a new signing secret was made: shown this once. Verify hook requests with it (Standard Webhooks)."`
}

type rotateBody struct {
	Confirm bool   `json:"confirm,omitempty" doc:"Must be true: rotating replaces a live credential."`
	Rotator string `json:"rotator,omitempty" enum:"random,database,hook," doc:"When the variable has no settings yet (default random)."`
}

// rotationEnv checks act (and Deploy for deploy) on the environment.
func (s *Server) rotationEnv(ctx context.Context, envID string, act authz.Action, deploy bool) (*auth.Principal, *domain.Environment, *domain.Project, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	e, pr, err := s.Authz.Env(ctx, p, act, envID)
	if err != nil {
		return nil, nil, nil, err
	}
	if deploy {
		if _, _, err := s.Authz.Env(ctx, p, authz.Deploy, envID); err != nil {
			return nil, nil, nil, err
		}
	}
	return p, e, pr, nil
}

func (s *Server) rotationFail(err error, active *rotation.Run) error {
	if errors.Is(err, rotation.ErrBusy) && active != nil {
		return problem(http.StatusConflict, "rotation_running", "A rotation is already running",
			fmt.Sprintf("%s is being rotated now (%s, at the %s step). Wait for it to end, or cancel it (kild rotation cancel %s).", active.Name, active.ID, active.Step, active.ID))
	}
	return s.fail(err)
}

func (s *Server) registerRotationOps() {
	tags := []string{"Secret rotation"}
	type secretsOut struct{ Body []rotation.SecretView }
	huma.Register(s.api, huma.Operation{OperationID: "list-environment-secrets", Method: http.MethodGet, Path: "/v1/environments/{id}/secrets", Tags: tags,
		Summary:     "Every sealed variable with its age and rotation",
		Description: "Age comes from the revision history: when the value last changed. Values are never returned."},
		func(ctx context.Context, in *struct {
			ID string `path:"id"`
		}) (*secretsOut, error) {
			if _, _, _, err := s.rotationEnv(ctx, in.ID, authz.Read, false); err != nil {
				return nil, s.fail(err)
			}
			list, err := s.rot.Secrets(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &secretsOut{list}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "plan-variable-rotation", Method: http.MethodGet, Path: "/v1/environments/{id}/variables/{name}/rotation/plan", Tags: tags,
		Summary: "What rotating a variable would redeploy, in which order, and what to know first"},
		func(ctx context.Context, in *struct {
			ID       string `path:"id" doc:"The environment."`
			Name     string `path:"name" doc:"The variable."`
			Resource string `query:"resource" doc:"The resource it belongs to; leave out for a shared variable."`
			Rotator  string `query:"rotator" enum:"random,database,hook," doc:"Plan for this rotator instead of the variable's own."`
		}) (*struct{ Body *rotation.Plan }, error) {
			if _, _, _, err := s.rotationEnv(ctx, in.ID, authz.Read, false); err != nil {
				return nil, s.fail(err)
			}
			pl, err := s.rot.PlanFor(ctx, in.ID, rotationOwner(in.Resource), in.Name, cmpOrStr(in.Rotator, domain.RotatorRandom))
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *rotation.Plan }{pl}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "set-variable-rotation", Method: http.MethodPut, Path: "/v1/environments/{id}/variables/{name}/rotation", Tags: tags,
		Summary:     "Stage a sealed variable's rotation settings",
		Description: "Goes into your draft like any edit: it applies with the next deploy. A hook rotator gets a signing secret the first time (or with regenerateSecret), returned once."},
		func(ctx context.Context, in *struct {
			ID       string `path:"id" doc:"The environment."`
			Name     string `path:"name" doc:"The variable."`
			Resource string `query:"resource" doc:"The resource it belongs to; leave out for a shared variable."`
			Body     RotationInput
		}) (*struct{ Body RotationStaged }, error) {
			p, e, _, err := s.rotationEnv(ctx, in.ID, authz.Stage, false)
			if err != nil {
				return nil, s.fail(err)
			}
			out, err := s.stageRotation(ctx, p, e, rotationOwner(in.Resource), in.Name, &in.Body)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body RotationStaged }{*out}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "remove-variable-rotation", Method: http.MethodDelete, Path: "/v1/environments/{id}/variables/{name}/rotation", Tags: tags,
		Summary: "Stage removing a variable's rotation settings and schedule"},
		func(ctx context.Context, in *struct {
			ID       string `path:"id" doc:"The environment."`
			Name     string `path:"name" doc:"The variable."`
			Resource string `query:"resource" doc:"The resource it belongs to; leave out for a shared variable."`
			Confirm  bool   `query:"confirm"`
		}) (*struct{ Body RotationStaged }, error) {
			p, e, _, err := s.rotationEnv(ctx, in.ID, authz.Stage, false)
			if err != nil {
				return nil, s.fail(err)
			}
			if !in.Confirm {
				return nil, confirmRequired("Removing "+in.Name+"'s rotation schedule (its signing secret is dropped)", "?confirm=true")
			}
			out, err := s.stageRotation(ctx, p, e, rotationOwner(in.Resource), in.Name, nil)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body RotationStaged }{*out}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "rotate-variable", Method: http.MethodPost, Path: "/v1/environments/{id}/variables/{name}/rotate", Tags: tags,
		DefaultStatus: http.StatusAccepted,
		Summary:       "Rotate a sealed variable now",
		Description: "Makes a new value, switches it in a system changeset, redeploys every resource using it in dependency order, " +
			"and retires the old value after rotation.grace. A failure before the switch changes nothing; after it, the old value is put back. Needs Edit and Deploy."},
		func(ctx context.Context, in *struct {
			ID       string `path:"id" doc:"The environment."`
			Name     string `path:"name" doc:"The variable."`
			Resource string `query:"resource" doc:"The resource it belongs to; leave out for a shared variable."`
			Body     rotateBody
		}) (*struct{ Body rotation.RunView }, error) {
			p, e, pr, err := s.rotationEnv(ctx, in.ID, authz.Edit, true)
			if err != nil {
				return nil, s.fail(err)
			}
			if !in.Body.Confirm {
				return nil, confirmRequired("Rotating "+in.Name+" (the old value stops working after the grace period)", `"confirm": true in the body`)
			}
			if !rotation.Flag.OnFor(s.cfg, pr.ID) {
				return nil, problem(http.StatusForbidden, "feature_off", "Secret rotation is off",
					"Secret rotation is switched off for this project (flags.rotation). Turn it on in Settings › Flags, or run kild config set flags.rotation true.")
			}
			r, err := s.rot.Start(ctx, rotation.StartRequest{EnvironmentID: e.ID, Owner: rotationOwner(in.Resource), Name: in.Name,
				Rotator: cmpOrStr(in.Body.Rotator, domain.RotatorRandom), Trigger: rotation.TriggerManual, By: p.User.ID})
			if err != nil {
				return nil, s.rotationFail(err, r)
			}
			return &struct{ Body rotation.RunView }{r.View()}, nil
		})

	type runsOut struct{ Body []rotation.RunView }
	huma.Register(s.api, huma.Operation{OperationID: "list-variable-rotations", Method: http.MethodGet, Path: "/v1/environments/{id}/variables/{name}/rotations", Tags: tags,
		Summary: "A variable's rotations, newest first"},
		func(ctx context.Context, in *struct {
			ID       string `path:"id" doc:"The environment."`
			Name     string `path:"name" doc:"The variable."`
			Resource string `query:"resource" doc:"The resource it belongs to; leave out for a shared variable."`
			Limit    int    `query:"limit" minimum:"0" maximum:"500" default:"50"`
		}) (*runsOut, error) {
			if _, _, _, err := s.rotationEnv(ctx, in.ID, authz.Read, false); err != nil {
				return nil, s.fail(err)
			}
			runs, err := rotationHost{s}.Runs(ctx, in.ID, false)
			if err != nil {
				return nil, s.fail(err)
			}
			out := []rotation.RunView{}
			for _, r := range runs {
				if r.Owner == rotationOwner(in.Resource) && r.Name == in.Name && (in.Limit == 0 || len(out) < in.Limit) {
					out = append(out, r.View())
				}
			}
			return &runsOut{out}, nil
		})

	type runIn struct {
		ID string `path:"id" doc:"The rotation."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-rotation", Method: http.MethodGet, Path: "/v1/rotations/{id}", Tags: tags, Summary: "One rotation and its steps"},
		func(ctx context.Context, in *runIn) (*struct{ Body rotation.RunView }, error) {
			r, err := rotationHost{s}.Load(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, _, err := s.rotationEnv(ctx, r.EnvironmentID, authz.Read, false); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body rotation.RunView }{r.View()}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "cancel-rotation", Method: http.MethodPost, Path: "/v1/rotations/{id}/cancel", Tags: tags,
		Summary: "Cancel a running rotation",
		Description: "Before the switch it is undone and nothing changes. During the redeploys the old value is put back. " +
			"After them only retiring the old value is skipped (it stays valid; rotate again to retire it)."},
		func(ctx context.Context, in *struct {
			ID   string `path:"id" doc:"The rotation."`
			Body struct {
				Confirm bool `json:"confirm,omitempty"`
			}
		}) (*struct{ Body rotation.RunView }, error) {
			r, err := rotationHost{s}.Load(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, _, err := s.rotationEnv(ctx, r.EnvironmentID, authz.Edit, true); err != nil {
				return nil, s.fail(err)
			}
			if !in.Body.Confirm {
				return nil, confirmRequired("Cancelling the rotation of "+r.Name, `"confirm": true in the body`)
			}
			if r, err = s.rot.Cancel(ctx, in.ID); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body rotation.RunView }{r.View()}, nil
		})
}

// stageRotation stages owner/name's rotation settings (nil removes them) in p's draft.
func (s *Server) stageRotation(ctx context.Context, p *auth.Principal, e *domain.Environment, owner, name string, in *RotationInput) (*RotationStaged, error) {
	out := &RotationStaged{}
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		cs, err := tx.OpenChangeset(ctx, e.ID, p.User.ID)
		if err != nil {
			return err
		}
		draft, _, err := tx.DraftDocument(ctx, cs.ID)
		if err != nil {
			return err
		}
		v, ok := variableOf(draft, owner, name)
		if !ok {
			return fmt.Errorf("%w: there is no variable %s there (stage it first)", store.ErrNotFound, name)
		}
		var rot any // nil: remove
		if in != nil {
			if !vars.IsSealed(v) {
				return fmt.Errorf("%w: %s is not sealed; only sealed variables rotate. Seal it first (variable menu › Seal)", store.ErrInvalid, name)
			}
			m, secret, err := s.rotationPatch(ctx, tx, e, draft, owner, name, v.Rotation, in)
			if err != nil {
				return err
			}
			rot, out.HookSecret = m, secret
		}
		edit := map[string]any{name: map[string]any{"rotation": rot}}
		patch := domain.Patch{Op: domain.PatchUpdate, Value: mustJSON(map[string]any{"sharedVariables": edit})}
		if owner != vars.SharedOwner {
			patch = domain.Patch{ResourceID: owner, Op: domain.PatchUpdate, Value: mustJSON(map[string]any{"variables": edit})}
		}
		if cs, err = tx.AddPatch(ctx, cs.ID, patch); err != nil {
			return err
		}
		out.ChangesetID = cs.ID
		_, err = s.publishDraft(ctx, tx, e, cs)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// rotationPatch checks in and builds the merge patch of the rotation settings.
func (s *Server) rotationPatch(ctx context.Context, tx store.Tx, e *domain.Environment, draft *domain.Document, owner, name string,
	cur *domain.VariableRotation, in *RotationInput) (map[string]any, string, error) {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{store.ErrInvalid}, a...)...)
	}
	if in.Length != 0 && in.Length < 16 {
		return nil, "", bad("length %d is too short; use 16 or more (or 0 for rotation.password.length)", in.Length)
	}
	if in.UserVar != "" {
		if err := vars.ValidateName(in.UserVar); err != nil {
			return nil, "", err
		}
	}
	m := map[string]any{"rotator": in.Rotator, "everyDays": nilIfZero(in.EveryDays), "length": nilIfZero(in.Length),
		"database": nil, "userVar": nil, "hook": nil, "hookSecret": nil}
	secret := ""
	switch in.Rotator {
	case domain.RotatorRandom:
	case domain.RotatorDatabase:
		db := cmpOrStr(in.Database, owner)
		r := draft.Resources[db]
		if r == nil || r.Kind != domain.KindDatabase {
			return nil, "", bad("the database rotator needs a database resource: pick one in database (%q is not a database of this environment)", db)
		}
		if eng := s.engineOf(r); eng != string(dbx.Postgres) && eng != string(dbx.MySQL) {
			return nil, "", bad("%s is not Postgres, MySQL or MariaDB; Kild rotates logins of those only. Use the hook rotator for other engines", r.Name)
		}
		if in.Database != "" {
			m["database"] = in.Database
		}
		if in.UserVar != "" {
			m["userVar"] = in.UserVar
		}
	case domain.RotatorHook:
		if fnID, ok := strings.CutPrefix(in.Hook, rotation.HookPrefixFunction); ok {
			if r := draft.Resources[fnID]; r == nil || r.Kind != domain.KindFunction {
				return nil, "", bad("hook %q names no function of this environment; write fn:<function id>", in.Hook)
			}
		} else if _, err := outbound.CheckURL(in.Hook, false); err != nil {
			return nil, "", bad("hook: %v. Give an https URL, or fn:<function id> to call one of this environment's functions", err)
		}
		m["hook"] = in.Hook
		if cur != nil && cur.HookSecret != "" && !in.RegenerateSecret {
			m["hookSecret"] = cur.HookSecret
		} else {
			secret = outbound.NewSecret()
			sealed, err := vars.Seal(ctx, s.st.Sealer(), tx, e.ProjectID, e.ID, rotation.HookSecretOwner(owner), name, secret)
			if err != nil {
				return nil, "", err
			}
			m["hookSecret"] = sealed
		}
	default:
		return nil, "", bad("rotator must be random, database or hook")
	}
	if in.Rotator != domain.RotatorDatabase && cur != nil && cur.BaseLogin != "" {
		m["baseLogin"], m["clone"] = nil, nil // alternation state belongs to the database rotator
	}
	return m, secret, nil
}

func nilIfZero(n int) any {
	if n == 0 {
		return nil
	}
	return n
}
