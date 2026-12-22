package scan

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/previews"
	"github.com/lu2000luk/kild/core/store"
)

func init() {
	notify.RegisterEvent(notify.EventType{Name: "scan.findings.new", Group: "Security", Title: "New vulnerabilities in running images",
		Description: "The daily re-check found advisories that were not there before in images a project runs. Sent once per project and day.", Severity: notify.Warning})
	notify.RegisterEvent(notify.EventType{Name: "scan.db.stale", Group: "Security", Title: "Vulnerability database is out of date",
		Description: "The database could not be refreshed and is older than scan.db.max_age_warn.", Severity: notify.Warning})
}

// Start schedules the daily job (one at a time, by its unique key).
func (s *Service) Start(ctx context.Context) error {
	if s.o.Jobs == nil {
		return nil
	}
	_, err := jobs.Enqueue(ctx, s.o.Store, s.o.Config, JobDaily, nil, jobs.UniqueKey(JobDaily), jobs.After(time.Minute))
	return err
}

func (s *Service) dailyJob(ctx context.Context, _ *domain.Job) error {
	if err := s.Daily(ctx); err != nil && ctx.Err() != nil {
		return err
	}
	next := SetDBInterval.Get(s.o.Config, config.Instance)
	// The next run is enqueued by a job that is still running under the same
	// unique key, so it gets its own key per run time.
	_, err := jobs.Enqueue(context.WithoutCancel(ctx), s.o.Store, s.o.Config, JobDaily, nil,
		jobs.UniqueKey(fmt.Sprintf("%s:%d", JobDaily, s.o.Now().Add(next).Unix()/60)), jobs.After(next))
	return err
}

// Daily refreshes the database, matches every image in use again (from its
// stored bill of materials: the image is not read again), tells each project
// once about new findings, and prunes reports of images nothing runs.
func (s *Service) Daily(ctx context.Context) error {
	if !SetEnabled.Get(s.o.Config, config.Instance) || s.o.Scanner == nil {
		return nil
	}
	if err := s.o.Scanner.UpdateDB(ctx, nil); err != nil {
		s.log.Warn("the vulnerability database was not refreshed; matching with the old one", "err", err)
		if built, ok := s.o.Scanner.DB(); ok && s.o.Now().Sub(built) > SetDBMaxAge.Get(s.o.Config, config.Instance) && s.o.Notify != nil {
			_ = s.o.Notify.Send(ctx, notify.Notification{Event: "scan.db.stale", Severity: notify.Warning,
				Title: "The vulnerability database is " + ageText(s.o.Now().Sub(built)) + " old",
				Body:  "It could not be refreshed: " + toolProblem(ToolDB, err).Error(), Link: "/settings/scanning",
				DedupKey: "scan.db.stale:" + s.o.Now().Format(time.DateOnly)})
		}
	}
	uses, inUse, running, err := s.inUse(ctx)
	if err != nil {
		return err
	}
	reps, err := s.Reports(ctx, inUse)
	if err != nil {
		return err
	}
	forks := map[string]bool{} // preview environments of forks: what strangers put in their images is no news about yours
	pvs, err := previews.List(ctx, s.o.Store)
	if err != nil {
		return err
	}
	for _, pv := range pvs {
		forks[pv.EnvironmentID] = pv.Fork
	}
	newBy := map[string]map[string]bool{} // project → new vulnerability ids
	limit := SetTimeout.Get(s.o.Config, config.Instance)
	for _, id := range inUse {
		rep := reps[id]
		if rep == nil || rep.State != StateDone {
			continue
		}
		if err := s.acquire(ctx); err != nil {
			return err
		}
		mctx, cancel := context.WithTimeout(ctx, limit)
		err := s.match(mctx, ctx, rep, limit)
		cancel()
		s.release()
		if err != nil {
			return err
		}
		if len(rep.New) == 0 {
			continue
		}
		for _, u := range uses {
			if u.ReportID == id && !forks[u.EnvironmentID] {
				if newBy[u.ProjectID] == nil {
					newBy[u.ProjectID] = map[string]bool{}
				}
				for _, v := range rep.New {
					newBy[u.ProjectID][v] = true
				}
			}
		}
	}
	for proj, ids := range newBy {
		list := make([]string, 0, len(ids))
		for v := range ids {
			list = append(list, v)
		}
		slices.Sort(list)
		if s.o.Notify != nil {
			_ = s.o.Notify.Send(ctx, notify.Notification{Event: "scan.findings.new", Severity: notify.Warning, ProjectID: proj,
				Title: plural(len(list), "new vulnerability", "new vulnerabilities") + " in running images",
				Body:  strings.Join(first(list, 20), ", "), Link: "/p/" + proj,
				DedupKey: "scan.findings.new:" + proj + ":" + s.o.Now().Format(time.DateOnly)})
		}
	}
	return s.prune(ctx, inUse, running)
}

// inUse lists the deployments that run (active, sleeping, paused) with their
// uses, and the distinct report ids among them: two queries per 500.
func (s *Service) inUse(ctx context.Context) ([]*Use, []string, map[string]bool, error) {
	var ids []string
	after := ""
	for {
		l, err := s.o.Store.ListDeployments(ctx, store.DeploymentFilter{States: []domain.DeploymentState{domain.DeployActive, domain.DeploySleeping, domain.DeployPaused}},
			store.Page{After: after, Limit: 1000})
		if err != nil {
			return nil, nil, nil, err
		}
		for _, d := range l.Items {
			ids = append(ids, d.ID)
		}
		if l.Next == "" {
			break
		}
		after = l.Next
	}
	byDep, err := s.UsesOf(ctx, ids)
	if err != nil {
		return nil, nil, nil, err
	}
	running := make(map[string]bool, len(ids))
	for _, id := range ids {
		running[id] = true
	}
	var uses []*Use
	var reps []string
	for _, id := range ids {
		if u := byDep[id]; u != nil {
			uses = append(uses, u)
			if !slices.Contains(reps, u.ReportID) {
				reps = append(reps, u.ReportID)
			}
		}
	}
	return uses, reps, running, nil
}

// prune deletes reports (and their bills of materials) that nothing runs and
// that were not touched within scan.retention, and the uses of deployments
// that stopped running that long ago.
func (s *Service) prune(ctx context.Context, inUse []string, running map[string]bool) error {
	cutoff := s.o.Now().Add(-SetRetention.Get(s.o.Config, config.Instance))
	for _, kind := range []string{KindReport, KindUse} {
		after := ""
		for {
			l, err := s.o.Store.ListRecords(ctx, store.RecordFilter{Kind: kind}, store.Page{After: after, Limit: 500})
			if err != nil {
				return err
			}
			for _, r := range l.Items {
				if r.UpdatedAt.After(cutoff) || kind == KindReport && slices.Contains(inUse, r.ID) || kind == KindUse && running[r.ID] {
					continue
				}
				if err := s.o.Store.DeleteRecord(ctx, kind, r.ID); err != nil {
					return err
				}
				if kind == KindReport {
					_ = os.Remove(s.sbomPath(r.ID))
				}
			}
			if l.Next == "" {
				break
			}
			after = l.Next
		}
	}
	return nil
}

func first(v []string, n int) []string {
	if len(v) <= n {
		return v
	}
	return append(v[:n:n], fmt.Sprintf("and %d more", len(v)-n))
}

func ageText(d time.Duration) string {
	if d >= 48*time.Hour {
		return fmt.Sprintf("%d days", int(d.Hours()/24))
	}
	return d.Round(time.Hour).String()
}
