// Package quota enforces resource quotas per workspace and per project
// (docs/11-platform-core.md "Permissions": "the tightest limit wins; checked
// when a deployment is admitted").
//
// Limits are ordinary settings, so they are set, inherited and audited like
// every other one:
//
//	quota.workspace.<dim>  scopes instance (the default for every workspace) and workspace
//	quota.project.<dim>    scopes instance, workspace (the default for its projects) and project
//
// 0 means unlimited. A workspace limit caps the sum over all its projects and
// environments; a project limit caps the sum over its environments. Both apply.
//
// Like Kubernetes' ResourceQuota, a change that is already over a limit is not
// undone, but nothing that adds to an exceeded dimension is admitted. Services
// without a CPU or memory limit count as quota.unset.cpu / quota.unset.memory
// so a quota cannot be dodged by leaving limits empty (Kubernetes LimitRange
// defaults solve the same problem).
//
// Other packages check their own dimensions with Checker.Allow:
//
//	err := q.Allow(ctx, quota.Scope{WorkspaceID: ws, ProjectID: prj}, quota.BucketBytes,
//		quota.Use{Workspace: wsBytes, Project: prjBytes}, addBytes)
//
// The error is a *quota.Error that explains what, why and how to fix it.
package quota

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/dustin/go-humanize"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Dim is one quota dimension.
type Dim string

const (
	CPU           Dim = "cpu"            // vCPU, sum of limit × replicas
	Memory        Dim = "memory"         // bytes, sum of limit × replicas
	GPUs          Dim = "gpus"           // whole cards, sum of config.gpu.count × replicas (D381)
	Replicas      Dim = "replicas"       // running replicas
	Services      Dim = "services"       // services, functions, cron jobs, databases, sandboxes
	Volumes       Dim = "volumes"        // volume count
	VolumeBytes   Dim = "volume_bytes"   // provisioned volume size
	BucketBytes   Dim = "bucket_bytes"   // stored bucket bytes (checked by the storage area)
	DatabaseBytes Dim = "database_bytes" // database size (checked by the data area)
)

// Dims lists every dimension in display order.
var Dims = []Dim{CPU, Memory, GPUs, Replicas, Services, Volumes, VolumeBytes, BucketBytes, DatabaseBytes}

type dimInfo struct {
	title, unit string
	ws, prj     config.FloatSetting
}

var dims = map[Dim]*dimInfo{}

func init() {
	meta := map[Dim][2]string{
		CPU: {"CPU", "vCPU"}, Memory: {"Memory", "bytes"}, GPUs: {"GPUs", ""}, Replicas: {"Replicas", ""}, Services: {"Services", ""},
		Volumes: {"Volumes", ""}, VolumeBytes: {"Volume storage", "bytes"}, BucketBytes: {"Bucket storage", "bytes"},
		DatabaseBytes: {"Database storage", "bytes"},
	}
	for _, d := range Dims {
		m := meta[d]
		info := &dimInfo{title: m[0], unit: m[1]}
		info.ws = config.NewFloat("quota.workspace."+string(d), 0,
			config.Desc(m[0]+" per workspace", "The most "+inText(m[0])+" all projects of a workspace may use together. 0: unlimited. Set it per workspace, or here as the default for every workspace."),
			config.UnitOf(m[1]), config.Range(0, math.MaxFloat64), config.In(config.ScopeInstance, config.ScopeWorkspace), config.GroupOf("quota.workspace"))
		info.prj = config.NewFloat("quota.project."+string(d), 0,
			config.Desc(m[0]+" per project", "The most "+inText(m[0])+" all environments of a project may use together. 0: unlimited. Set it per project, per workspace (for its projects), or here for every project."),
			config.UnitOf(m[1]), config.Range(0, math.MaxFloat64), config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject), config.GroupOf("quota.project"))
		dims[d] = info
	}
}

// inText is a dimension's title inside of a sentence.
func inText(title string) string {
	if title[:2] == strings.ToUpper(title[:2]) { // CPU, GPUs
		return title
	}
	return strings.ToLower(title)
}

var (
	setUnsetCPU = config.NewFloat("quota.unset.cpu", 1,
		config.Desc("CPU counted for a service without a limit", "When a CPU quota applies, a service with no CPU limit counts as this many vCPU per replica."),
		config.UnitOf("vCPU"), config.Range(0, 1024), config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject))
	setUnsetMemory = config.NewFloat("quota.unset.memory", 1<<30,
		config.Desc("Memory counted for a service without a limit", "When a memory quota applies, a service with no memory limit counts as this many bytes per replica."),
		config.UnitOf("bytes"), config.Range(0, 1<<50), config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject))
)

// Scope names where a use happens.
type Scope struct {
	WorkspaceID string
	ProjectID   string // empty: only the workspace limit applies
}

// Use is the current usage of one dimension at both levels.
type Use struct {
	Workspace float64 `json:"workspace"`
	Project   float64 `json:"project"`
}

// Usage is every dimension's amount.
type Usage map[Dim]float64

// Error explains a blocked change.
type Error struct {
	Dim      Dim     `json:"dim"`
	Level    string  `json:"level" doc:"workspace or project"`
	ScopeID  string  `json:"scopeId"`
	Limit    float64 `json:"limit"`
	Used     float64 `json:"used"`
	Adding   float64 `json:"adding"`
	Setting  string  `json:"setting"`
	Resource string  `json:"resource,omitempty"`
}

func (e *Error) Error() string {
	what := dims[e.Dim].title
	s := fmt.Sprintf("%s quota exceeded: this %s may use %s of %s and uses %s", what, e.Level, format(e.Dim, e.Limit), inText(what), format(e.Dim, e.Used))
	if e.Adding > 0 {
		s += fmt.Sprintf("; this change adds %s", format(e.Dim, e.Adding))
	}
	if e.Resource != "" {
		s += " (" + e.Resource + ")"
	}
	return s + fmt.Sprintf(". Lower the usage (fewer replicas, smaller limits, remove unused resources), or ask an admin to raise %s for this %s in Settings → Team → Quotas.", e.Setting, e.Level)
}

// Problem lets the API answer 403 with code quota_exceeded.
func (e *Error) Problem() (status int, code, title, detail string) {
	return 403, "quota_exceeded", "Quota exceeded", e.Error()
}

// IsExceeded reports a quota error.
func IsExceeded(err error) bool { var e *Error; return errors.As(err, &e) }

func format(d Dim, v float64) string {
	switch dims[d].unit {
	case "bytes":
		return humanize.IBytes(uint64(v))
	case "vCPU":
		return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.2f", v), "0"), ".") + " vCPU"
	}
	return fmt.Sprintf("%.0f", v)
}

// Checker reads limits from the config resolver.
type Checker struct {
	cfg *config.Resolver
	// GPUs counts the GPUs in projects that are no service's (those of dev boxes), by project.
	GPUs func(ctx context.Context, ops store.Ops, projects []string) (map[string]float64, error)
}

func New(cfg *config.Resolver) *Checker { return &Checker{cfg: cfg} }

// Limits are the effective limits of a scope.
type Limits struct {
	Workspace map[Dim]float64 `json:"workspace"`
	Project   map[Dim]float64 `json:"project,omitempty"`
}

func wsChain(ws string) config.Chain {
	return config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeWorkspace, ID: ws}}
}

func prjChain(s Scope) config.Chain {
	return append(wsChain(s.WorkspaceID), config.Ref{Scope: config.ScopeProject, ID: s.ProjectID})
}

// Limit returns the workspace and project limit of d (0 = unlimited).
func (c *Checker) Limit(s Scope, d Dim) (ws, prj float64) {
	info := dims[d]
	ws = info.ws.Get(c.cfg, wsChain(s.WorkspaceID))
	if s.ProjectID != "" {
		prj = info.prj.Get(c.cfg, prjChain(s))
	}
	return ws, prj
}

// Allow checks that adding delta to the current use of d stays within both
// limits. A delta ≤ 0 is always allowed (lowering usage is never blocked).
func (c *Checker) Allow(_ context.Context, s Scope, d Dim, cur Use, delta float64) error {
	if _, ok := dims[d]; !ok {
		return fmt.Errorf("quota: unknown dimension %q", d)
	}
	if delta <= 0 {
		return nil
	}
	ws, prj := c.Limit(s, d)
	if prj > 0 && cur.Project+delta > prj {
		return &Error{Dim: d, Level: "project", ScopeID: s.ProjectID, Limit: prj, Used: cur.Project, Adding: delta, Setting: "quota.project." + string(d)}
	}
	if ws > 0 && cur.Workspace+delta > ws {
		return &Error{Dim: d, Level: "workspace", ScopeID: s.WorkspaceID, Limit: ws, Used: cur.Workspace, Adding: delta, Setting: "quota.workspace." + string(d)}
	}
	return nil
}

// ---- documents ----

type resConfig struct {
	Config struct {
		Replicas    float64 `json:"replicas"`
		CPULimit    float64 `json:"cpuLimit"`
		MemoryLimit float64 `json:"memoryLimit"`
		SizeBytes   float64 `json:"sizeBytes"`
		GPU         struct {
			Count float64 `json:"count"`
		} `json:"gpu"`
		Placement struct {
			Regions map[string]float64 `json:"regions"` // counts instead of replicas (D356)
		} `json:"placement"`
	} `json:"config"`
}

func runs(k domain.ResourceKind) bool {
	switch k {
	case domain.KindService, domain.KindFunction, domain.KindDatabase, domain.KindCron, domain.KindSandbox, domain.KindVM:
		return true
	}
	return false
}

// ResourceUsage is what one resource of a document uses.
func (c *Checker) ResourceUsage(s Scope, doc *domain.Document, r *domain.Resource) Usage {
	var rc resConfig
	if len(r.Spec) > 0 {
		_ = json.Unmarshal(r.Spec, &rc) // as in the deploy engine: a malformed spec reads as defaults
	}
	u := Usage{}
	switch {
	case runs(r.Kind):
		n := 0.0
		for _, k := range rc.Config.Placement.Regions {
			n += max(0, k)
		}
		if n == 0 {
			n = max(1, rc.Config.Replicas)
		}
		cpu, mem := rc.Config.CPULimit, rc.Config.MemoryLimit
		chain := prjChain(s)
		if cpu <= 0 {
			cpu = setUnsetCPU.Get(c.cfg, chain)
		}
		if mem <= 0 {
			mem = setUnsetMemory.Get(c.cfg, chain)
		}
		u[Services], u[Replicas], u[CPU], u[Memory] = 1, n, cpu*n, mem*n
		if r.Kind == domain.KindService {
			u[GPUs] = max(0, rc.Config.GPU.Count) * n
		}
		if r.Kind == domain.KindVM { // its disk, like a volume's size
			u[VolumeBytes] = cmp.Or(rc.Config.SizeBytes, 20<<30) // vmSchema's default
		}
	case r.Kind == domain.KindVolume:
		u[Volumes] = 1
		if r.VolumeGroup == "" || doc == nil || doc.VolumeGroups[r.VolumeGroup].MaxBytes == 0 {
			u[VolumeBytes] = rc.Config.SizeBytes
		} // grouped volumes share the group's size, counted once per document
	}
	return u
}

// DocumentUsage sums a document.
func (c *Checker) DocumentUsage(s Scope, doc *domain.Document) Usage {
	u := Usage{}
	if doc == nil {
		return u
	}
	for _, r := range doc.Resources {
		for d, v := range c.ResourceUsage(s, doc, r) {
			u[d] += v
		}
	}
	for _, g := range doc.VolumeGroups {
		u[VolumeBytes] += float64(g.MaxBytes)
	}
	return u
}

// Report is a workspace's usage with its limits, per project too.
type Report struct {
	WorkspaceID string                `json:"workspaceId"`
	Usage       Usage                 `json:"usage"`
	Limits      map[Dim]float64       `json:"limits"`
	Projects    map[string]ProjectUse `json:"projects"`
	Dims        []DimInfo             `json:"dims"`
	Unmeasured  []Dim                 `json:"unmeasured,omitempty" doc:"Dimensions whose usage is not known yet (database_bytes until the first db.size.interval pass)."`
	byEnv       map[string]envUse     // env id → project and usage
}

// ProjectUse is one project's usage and limits.
type ProjectUse struct {
	Usage  Usage           `json:"usage"`
	Limits map[Dim]float64 `json:"limits"`
}

// DimInfo describes a dimension for clients.
type DimInfo struct {
	Dim   Dim    `json:"dim"`
	Title string `json:"title"`
	Unit  string `json:"unit,omitempty"`
}

type envUse struct {
	project string
	usage   Usage
}

// Measure computes a workspace's usage from its environments' head
// documents in three queries (projects, environments, head documents).
func (c *Checker) Measure(ctx context.Context, ops store.Ops, workspaceID string) (*Report, error) {
	var ids []string
	byID := map[string]*domain.Project{}
	after := ""
	for { // a workspace rarely has more than one page of projects
		page, err := ops.ListProjects(ctx, store.ProjectFilter{WorkspaceID: workspaceID}, store.Page{After: after, Limit: 1 << 20})
		if err != nil {
			return nil, err
		}
		for _, p := range page.Items {
			ids, byID[p.ID] = append(ids, p.ID), p
		}
		if page.Next == "" {
			break
		}
		after = page.Next
	}
	rep := &Report{WorkspaceID: workspaceID, Usage: Usage{}, Projects: map[string]ProjectUse{}, byEnv: map[string]envUse{}}
	for _, d := range Dims {
		rep.Dims = append(rep.Dims, DimInfo{Dim: d, Title: dims[d].title, Unit: dims[d].unit})
	}
	rep.Limits = c.limits(Scope{WorkspaceID: workspaceID}, true)
	for _, id := range ids {
		rep.Projects[id] = ProjectUse{Usage: Usage{}, Limits: c.limits(Scope{WorkspaceID: workspaceID, ProjectID: id}, false)}
	}
	if len(ids) == 0 {
		return rep, nil
	}
	envs, err := ops.ListEnvironments(ctx, ids...)
	if err != nil {
		return nil, err
	}
	envIDs := make([]string, len(envs))
	for i, e := range envs {
		envIDs[i] = e.ID
	}
	heads, err := ops.HeadDocuments(ctx, envIDs)
	if err != nil {
		return nil, err
	}
	for _, e := range envs {
		var doc *domain.Document
		if h := heads[e.ID]; h != nil {
			doc = h.Document
		}
		u := c.DocumentUsage(Scope{WorkspaceID: workspaceID, ProjectID: e.ProjectID}, doc)
		rep.byEnv[e.ID] = envUse{project: e.ProjectID, usage: u}
		pu := rep.Projects[e.ProjectID]
		for d, v := range u {
			pu.Usage[d] += v
			rep.Usage[d] += v
		}
	}
	if c.GPUs != nil {
		more, err := c.GPUs(ctx, ops, ids)
		if err != nil {
			return nil, err
		}
		for id, n := range more {
			rep.Projects[id].Usage[GPUs] += n
			rep.Usage[GPUs] += n
		}
	}
	return rep, nil
}

func (c *Checker) limits(s Scope, workspace bool) map[Dim]float64 {
	out := map[Dim]float64{}
	for _, d := range Dims {
		ws, prj := c.Limit(s, d)
		if workspace {
			out[d] = ws
		} else {
			out[d] = prj
		}
	}
	return out
}

// AdmitDocument checks a deployment of one resource of doc in envID: the
// workspace and project totals, with envID's document replaced by doc, must
// stay within limits in every dimension the resource uses. Used by the deploy
// engine at admission.
func (c *Checker) AdmitDocument(ctx context.Context, ops store.Ops, project *domain.Project, envID string, doc *domain.Document, resourceID string) error {
	r := doc.Resources[resourceID]
	if r == nil || !c.any(project) {
		return nil
	}
	rep, err := c.Measure(ctx, ops, project.WorkspaceID)
	if err != nil {
		return err
	}
	s := Scope{WorkspaceID: project.WorkspaceID, ProjectID: project.ID}
	next := c.DocumentUsage(s, doc)
	old := rep.byEnv[envID].usage
	mine := c.ResourceUsage(s, doc, r)
	keys := make([]Dim, 0, len(mine))
	for d := range mine {
		keys = append(keys, d)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	for _, d := range keys {
		if mine[d] <= 0 {
			continue
		}
		delta := next[d] - old[d]
		cur := Use{Workspace: rep.Usage[d], Project: rep.Projects[project.ID].Usage[d]}
		// Over the limit already and not growing: still refuse to add this resource's share on top.
		if err := c.Allow(ctx, s, d, Use{Workspace: cur.Workspace + delta - mine[d], Project: cur.Project + delta - mine[d]}, mine[d]); err != nil {
			e := err.(*Error)
			e.Resource = r.Name + " uses " + format(d, mine[d])
			return e
		}
	}
	return nil
}

// any reports whether any limit applies to the project (saves the queries otherwise).
func (c *Checker) any(p *domain.Project) bool {
	for _, d := range Dims {
		if ws, prj := c.Limit(Scope{WorkspaceID: p.WorkspaceID, ProjectID: p.ID}, d); ws > 0 || prj > 0 {
			return true
		}
	}
	return false
}
