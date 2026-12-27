package egress

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// Egress accounting: the network component counts, per attachment, the
// bytes that leave the environment network (nftables counters keyed by the
// workload's address, like kube-proxy's and Cilium's per-endpoint counters);
// the core diffs them every egress.accounting.interval and adds the bytes to
// hourly rows. No write per packet, one upsert per service and hour.

type counter struct{ tx, rx uint64 }

type accounting struct {
	last      map[string]counter // attachment id → last counters read
	lastPrune time.Time
}

// owner is where a workload belongs.
type owner struct{ project, env, resource string }

// Run reads the counters until ctx ends.
func (s *Service) Run(ctx context.Context) {
	for {
		wait := setAccountInterval.Get(s.cfg, config.Instance)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if err := s.Account(ctx, time.Now()); err != nil && ctx.Err() == nil {
			s.log.Warn("egress accounting", "err", err)
		}
	}
}

// owners maps each deployment that may run workloads to its service, in one
// paged query (no query per workload). A machine's workload is named after its
// resource, so that is there too.
func (s *Service) owners(ctx context.Context) (map[string]owner, error) {
	out := map[string]owner{}
	for page := (store.Page{Limit: 500}); ; {
		list, err := s.st.ListDeployments(ctx, store.DeploymentFilter{States: []domain.DeploymentState{domain.DeployActive, domain.DeployDraining,
			domain.DeploySleeping, domain.DeployDeploying}}, page)
		if err != nil {
			return nil, err
		}
		for _, d := range list.Items {
			snap := deploy.ReadSnapshot(d)
			o := owner{project: snap.ProjectID, env: d.EnvironmentID, resource: d.ResourceID}
			out[d.ID] = o
			if snap.Resource != nil && snap.Resource.Kind == domain.KindVM {
				out[deploy.VMWorkload(d.ResourceID)] = o
			}
		}
		if list.Next == "" {
			return out, nil
		}
		page.After = list.Next
	}
}

// deploymentOf strips the replica suffix of a workload id ("dep_x-0" → "dep_x").
func deploymentOf(wid string) string {
	if i := strings.LastIndexByte(wid, '-'); i > 0 {
		if _, err := strconv.Atoi(wid[i+1:]); err == nil {
			return wid[:i]
		}
	}
	return wid
}

// Account reads every network's attachments once and records what changed.
func (s *Service) Account(ctx context.Context, now time.Time) error {
	nets, err := s.networks(ctx)
	if err != nil || len(nets) == 0 {
		return err
	}
	owners, err := s.owners(ctx)
	if err != nil {
		return err
	}
	hour := now.UTC().Truncate(time.Hour)
	rows := map[owner]*domain.EgressUsage{}
	seen := map[string]bool{}
	for _, id := range nets {
		n, err := s.Network(id)
		if err != nil {
			continue
		}
		res, err := n.ListAttachments(ctx, connect.NewRequest(&networkv1.ListAttachmentsRequest{}))
		if err != nil {
			s.log.Debug("egress accounting: list attachments", "network", id, "err", err)
			continue
		}
		for _, a := range res.Msg.Attachments {
			key := id + "/" + a.Id
			seen[key] = true
			cur := counter{a.EgressTxBytes, a.EgressRxBytes}
			s.mu.Lock()
			prev, known := s.acct.last[key]
			s.acct.last[key] = cur
			s.mu.Unlock()
			if !known {
				// shortcut: the first read after a server start is a baseline, so bytes sent while the server was down are not counted; persist the last counters if that gap matters.
				continue
			}
			d := counter{cur.tx - prev.tx, cur.rx - prev.rx}
			if cur.tx < prev.tx || cur.rx < prev.rx { // the counter was reset (component restart)
				d = cur
			}
			if d.tx == 0 && d.rx == 0 {
				continue
			}
			o, ok := owners[deploymentOf(a.WorkloadId)]
			if !ok || o.project == "" {
				continue // a system workload or one whose deployment ended
			}
			r := rows[o]
			if r == nil {
				r = &domain.EgressUsage{ProjectID: o.project, EnvironmentID: o.env, ResourceID: o.resource, Hour: hour}
				rows[o] = r
			}
			r.TxBytes += d.tx
			r.RxBytes += d.rx
		}
	}
	s.mu.Lock()
	for k := range s.acct.last {
		if !seen[k] {
			delete(s.acct.last, k) // detached
		}
	}
	prune := now.Sub(s.acct.lastPrune) > time.Hour
	if prune {
		s.acct.lastPrune = now
	}
	s.mu.Unlock()
	batch := make([]domain.EgressUsage, 0, len(rows))
	for _, r := range rows {
		batch = append(batch, *r)
	}
	if len(batch) > 0 {
		if err := s.st.RecordEgressUsage(ctx, batch); err != nil {
			return err
		}
	}
	if prune {
		if _, err := s.st.PruneEgressUsage(ctx, now.Add(-setRetention.Get(s.cfg, config.Instance))); err != nil {
			return err
		}
	}
	return nil
}

// Usage is a project's egress since a time, summed per service and per hour.
type Usage struct {
	Since    time.Time            `json:"since"`
	TxBytes  uint64               `json:"txBytes"`
	RxBytes  uint64               `json:"rxBytes"`
	Services []ServiceUsage       `json:"services" doc:"Per service, most bytes sent first."`
	Hours    []HourUsage          `json:"hours" doc:"Per hour, oldest first; hours without traffic are left out."`
	Rows     []domain.EgressUsage `json:"rows,omitempty" doc:"The raw rows, when asked for."`
}

type ServiceUsage struct {
	EnvironmentID string `json:"environmentId"`
	ResourceID    string `json:"resourceId"`
	TxBytes       uint64 `json:"txBytes"`
	RxBytes       uint64 `json:"rxBytes"`
}

type HourUsage struct {
	Hour    time.Time `json:"hour"`
	TxBytes uint64    `json:"txBytes"`
	RxBytes uint64    `json:"rxBytes"`
}

// Summarise folds rows (sorted by hour) into a Usage, optionally for one environment.
func Summarise(rows []domain.EgressUsage, since time.Time, envID string, raw bool) Usage {
	u := Usage{Since: since, Services: []ServiceUsage{}, Hours: []HourUsage{}}
	svc := map[[2]string]*ServiceUsage{}
	for _, r := range rows {
		if envID != "" && r.EnvironmentID != envID {
			continue
		}
		u.TxBytes += r.TxBytes
		u.RxBytes += r.RxBytes
		k := [2]string{r.EnvironmentID, r.ResourceID}
		if svc[k] == nil {
			svc[k] = &ServiceUsage{EnvironmentID: r.EnvironmentID, ResourceID: r.ResourceID}
		}
		svc[k].TxBytes += r.TxBytes
		svc[k].RxBytes += r.RxBytes
		if n := len(u.Hours); n > 0 && u.Hours[n-1].Hour.Equal(r.Hour) {
			u.Hours[n-1].TxBytes += r.TxBytes
			u.Hours[n-1].RxBytes += r.RxBytes
		} else {
			u.Hours = append(u.Hours, HourUsage{Hour: r.Hour, TxBytes: r.TxBytes, RxBytes: r.RxBytes})
		}
		if raw {
			u.Rows = append(u.Rows, r)
		}
	}
	for _, v := range svc {
		u.Services = append(u.Services, *v)
	}
	sortServices(u.Services)
	return u
}

func sortServices(l []ServiceUsage) {
	slices.SortFunc(l, func(a, b ServiceUsage) int {
		if c := cmp.Compare(b.TxBytes, a.TxBytes); c != 0 {
			return c
		}
		return strings.Compare(a.ResourceID, b.ResourceID)
	})
}
