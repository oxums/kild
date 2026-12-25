package backup

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Policy is a resource's effective backup policy: its own, or the backup.*
// defaults (Inherited). It is the API view.
type Policy struct {
	Enabled       bool                    `json:"enabled"`
	Inherited     bool                    `json:"inherited" doc:"True: no policy of its own; these are the backup.* defaults."`
	Schedule      string                  `json:"schedule"`
	Timezone      string                  `json:"timezone"`
	Retention     store.BackupRetention   `json:"retention"`
	DestinationID string                  `json:"destinationId"`
	Method        string                  `json:"method" enum:"auto,dump,archive,snapshot"`
	RestoreTest   store.BackupRestoreTest `json:"restoreTest"`
	NextRunAt     *time.Time              `json:"nextRunAt"`
	Detected      Detected                `json:"detected"`
}

// cronParser reads five-field crontab(5) schedules and @hourly…@yearly, like core/deploy.
var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

// ParseSchedule checks a cron schedule and returns a what/why/fix error.
func ParseSchedule(expr string) (cron.Schedule, error) {
	sc, err := cronParser.Parse(strings.TrimSpace(expr))
	if err != nil {
		return nil, fmt.Errorf("%w: the schedule %q is not valid (%v). Use five fields (minute hour day month weekday), e.g. \"0 3 * * *\" for 03:00 daily, or @daily / @hourly / @weekly", store.ErrInvalid, expr, err)
	}
	return sc, nil
}

// Location resolves a policy timezone ("" or "Local" = the server's).
func Location(tz string) (*time.Location, error) {
	if tz == "" || tz == "Local" {
		return time.Local, nil
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("%w: unknown timezone %q: use an IANA name such as Europe/Rome, America/New_York or UTC", store.ErrInvalid, tz)
	}
	return loc, nil
}

// NextRun is the schedule's next firing after t in the timezone.
func NextRun(expr, tz string, t time.Time) (time.Time, error) {
	sc, err := ParseSchedule(expr)
	if err != nil {
		return time.Time{}, err
	}
	loc, err := Location(tz)
	if err != nil {
		return time.Time{}, err
	}
	return sc.Next(t.In(loc)).UTC(), nil
}

// retentionOf is what a resource keeps, by its own policy (may be nil) or the
// settings, and the timezone its days are counted in.
func retentionOf(cfg *config.Resolver, c config.Chain, stored *store.BackupPolicy) (store.BackupRetention, string) {
	if stored != nil {
		return stored.Retention, firstOf(stored.Timezone, setTimezone.Get(cfg, c))
	}
	return store.BackupRetention{KeepLast: setKeepLast.Get(cfg, c), Hourly: setKeepHourly.Get(cfg, c), Daily: setKeepDaily.Get(cfg, c),
		Weekly: setKeepWeekly.Get(cfg, c), Monthly: setKeepMonthly.Get(cfg, c)}, setTimezone.Get(cfg, c)
}

// Effective computes a resource's policy from its stored one (may be nil)
// or the defaults for its kind. c is its environment's settings chain (Chain).
// snapshots: whether its volume driver takes them.
func (s *Service) Effective(c config.Chain, r *domain.Resource, image string, stored *store.BackupPolicy, snapshots bool) Policy {
	eng, _ := Detect(r, image)
	var p Policy
	ret, tz := retentionOf(s.cfg, c, stored)
	if stored != nil {
		p = Policy{Enabled: stored.Enabled, Schedule: stored.Schedule, Timezone: tz, Retention: ret,
			DestinationID: stored.DestinationID, Method: stored.Method, RestoreTest: stored.RestoreTest}
	} else {
		p = Policy{Inherited: true, Method: "auto", Schedule: setSchedule.Get(s.cfg, c), Timezone: tz, Retention: ret}
		sp := specOf(r)
		switch {
		case eng != nil:
			p.Enabled = setDefaultDatabases.Get(s.cfg, c)
			switch sp.Config.Backups { // the database's Backups setting (docs/20)
			case "off":
				p.Enabled = false
			case "hourly":
				p.Schedule = setHourlySchedule.Get(s.cfg, c)
			}
			p.RestoreTest.Enabled = setTestEnabled.Get(s.cfg, c)
		case r != nil && r.Kind == domain.KindVolume:
			p.Enabled = setDefaultVolumes.Get(s.cfg, c) && sp.Config.Backup != nil && *sp.Config.Backup
			p.RestoreTest.Enabled = setTestEnabled.Get(s.cfg, c) && setTestVolumes.Get(s.cfg, c)
		}
	}
	if p.Method == "" {
		p.Method = "auto"
	}
	if p.RestoreTest.Schedule == "" {
		p.RestoreTest.Schedule = setTestSchedule.Get(s.cfg, c)
	}
	plan, perr := PlanFor(p.Method, r, image, snapshots)
	switch {
	case perr != nil:
		p.Detected = Detected{Method: "none", Reason: perr.What + ". " + perr.Fix}
	default:
		p.Detected = Detected{Method: plan.Method, Reason: plan.Reason}
		if plan.Engine != nil {
			p.Detected.Engine = plan.Engine.Name
		}
	}
	if p.Enabled && perr == nil && setEnabled.Get(s.cfg, c) {
		if next, err := NextRun(p.Schedule, p.Timezone, time.Now()); err == nil {
			p.NextRunAt = &next
		}
	}
	return p
}

// PolicyFor returns one resource's effective policy (env, head, serving,
// stored policy: four reads).
func (s *Service) PolicyFor(ctx context.Context, envID, resID string) (Policy, error) {
	return s.policyFor(ctx, envID, resID, s.Chain)
}

// SurePolicyFor is PolicyFor for saving what it says: it fails when the
// retention defaults can't be read, which could be shorter than those in use.
func (s *Service) SurePolicyFor(ctx context.Context, envID, resID string) (Policy, error) {
	return s.policyFor(ctx, envID, resID, func(ctx context.Context, projectID, envID string) (config.Chain, error) {
		return s.SureChain(ctx, projectID, envID, retentionKeys...)
	})
}

func (s *Service) policyFor(ctx context.Context, envID, resID string, chain func(ctx context.Context, projectID, envID string) (config.Chain, error)) (Policy, error) {
	t, err := s.resolve(ctx, envID, resID)
	if err != nil {
		return Policy{}, err
	}
	stored, err := s.st.GetBackupPolicy(ctx, envID, resID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return Policy{}, err
	}
	if errors.Is(err, store.ErrNotFound) {
		stored = nil
	}
	c, err := chain(ctx, t.env.ProjectID, envID)
	if err != nil {
		return Policy{}, err
	}
	return s.Effective(c, t.res, t.image, stored, s.snapshotsFor(ctx, t)), nil
}

// ResourcePolicy is one resource of an environment with its policy.
type ResourcePolicy struct {
	ResourceID   string `json:"resourceId"`
	ResourceName string `json:"resourceName"`
	Kind         string `json:"kind"`
	Policy       Policy `json:"policy"`
}

// PoliciesFor returns every backup-able resource of an environment with its
// effective policy: env, head, serving deployments and stored policies in
// four queries whatever the number of resources. Resources with nothing to
// back up (not a database, not a volume) are left out unless they have a policy.
func (s *Service) PoliciesFor(ctx context.Context, envID string) ([]ResourcePolicy, error) {
	env, err := s.st.GetEnvironment(ctx, envID)
	if err != nil {
		return nil, err
	}
	head, err := s.st.GetRevision(ctx, envID, 0)
	if err != nil {
		return nil, err
	}
	serving, err := s.st.ServingDeployments(ctx, envID)
	if err != nil {
		return nil, err
	}
	stored, err := s.st.ListBackupPolicies(ctx, envID)
	if err != nil {
		return nil, err
	}
	byRes := map[string]*store.BackupPolicy{}
	for _, p := range stored {
		byRes[p.ResourceID] = p
	}
	out := []ResourcePolicy{}
	if head.Document == nil {
		return out, nil
	}
	c, err := s.Chain(ctx, env.ProjectID, envID)
	if err != nil {
		return nil, err
	}
	for _, id := range sortedIDs(head.Document) {
		r := head.Document.Resources[id]
		image := specOf(r).Source.Image
		if d := serving[id]; d != nil {
			if img := imageOfDeployment(d); img != "" {
				image = img
			}
		}
		eng, _ := Detect(r, image)
		if r.HA != nil && !r.InHA(domain.HADatabase) { // the database's policy is the whole group's
			continue
		}
		if eng == nil && r.Kind != domain.KindVolume && !isMachine(r) && byRes[id] == nil {
			continue
		}
		// shortcut: snapshot support is not probed per resource here (one RPC
		// each); auto on a volume shows archive until a backup runs on a
		// snapshot driver. Upgrade when drivers report capabilities cheaply.
		out = append(out, ResourcePolicy{ResourceID: id, ResourceName: r.Name, Kind: string(r.Kind),
			Policy: s.Effective(c, r, image, byRes[id], false)})
	}
	return out, nil
}
