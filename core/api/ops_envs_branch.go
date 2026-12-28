package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/activity"
	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/envs"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/previews"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/vars"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
)

// Database branching (docs/17 "Database branching"; design notes and
// citations in core/envs/branch.go). Two ways a copy is made, never by
// copying volume files by hand:
//   - snapshot: the source volume's snapshot (fresh, or one young enough) is
//     cloned copy-on-write by the volume driver (v/btrfs, v/zfs). Into a new
//     PR environment it is cloned straight to the volume's key before the
//     first deploy; into an existing environment it is staged as a new
//     volume in your draft (like a snapshot restore), applied on deploy.
//   - dump: P2's backup of the source, restored as a staged restore into
//     the target; you swap it in from the restore panel.
// After the copy is live, its passwords are rotated (default) and the
// policy's hook runs inside it (jobBranchFinish).

var (
	setBranchRotatePostgres = config.NewString("envs.branch.rotate.postgres",
		"psql -v ON_ERROR_STOP=1 -v pw=\"$KILD_NEW_PASSWORD\" -U \"${POSTGRES_USER:-postgres}\" -d \"${POSTGRES_DB:-postgres}\" <<'SQL'\nALTER ROLE CURRENT_USER WITH PASSWORD :'pw';\nSQL",
		branchGroup, config.IsAdvanced(),
		config.Desc("Rotate command: PostgreSQL", "Run in a branched PostgreSQL copy (sh -c) to give it the new POSTGRES_PASSWORD. KILD_OLD_PASSWORD and KILD_NEW_PASSWORD are set."))
	setBranchRotateMySQL = config.NewString("envs.branch.rotate.mysql",
		"c=$(command -v mariadb || command -v mysql); MYSQL_PWD=\"$KILD_OLD_PASSWORD\" \"$c\" -uroot -e \"ALTER USER 'root'@'%' IDENTIFIED BY '$KILD_NEW_PASSWORD'; ALTER USER 'root'@'localhost' IDENTIFIED BY '$KILD_NEW_PASSWORD'; FLUSH PRIVILEGES;\"",
		branchGroup, config.IsAdvanced(),
		config.Desc("Rotate command: MySQL and MariaDB", "Run in a branched MySQL or MariaDB copy to give root the new password (MYSQL_ROOT_PASSWORD or MARIADB_ROOT_PASSWORD)."))
	setBranchRotateMongo = config.NewString("envs.branch.rotate.mongo",
		"mongosh --quiet -u \"$MONGO_INITDB_ROOT_USERNAME\" -p \"$KILD_OLD_PASSWORD\" --authenticationDatabase admin --eval 'db.getSiblingDB(\"admin\").changeUserPassword(process.env.MONGO_INITDB_ROOT_USERNAME, process.env.KILD_NEW_PASSWORD)'",
		branchGroup, config.IsAdvanced(),
		config.Desc("Rotate command: MongoDB", "Run in a branched MongoDB copy to give the root user the new MONGO_INITDB_ROOT_PASSWORD."))
	setBranchRotateRedis = config.NewString("envs.branch.rotate.redis", "", branchGroup, config.IsAdvanced(),
		config.Desc("Rotate command: Redis", "Empty: Redis takes its password at start (REDIS_PASSWORD), so a new value is enough."))
	setBranchFinishWait = config.NewDuration("envs.branch.finish_wait", 24*time.Hour, branchGroup, config.UnitOf("ms"), config.Range(60_000, 30*24*3_600_000),
		config.Desc("Wait for the copy to go live", "How long rotation and the hook wait for the branched database to be deployed (and, for dump copies, swapped in). Past it they are skipped and you are told."))
	setBranchSecretLen = config.NewInt("envs.branch.password_length", 32, branchGroup, config.Range(16, 256), config.IsAdvanced(),
		config.Desc("Rotated password length", "Characters in a password a branched copy gets (letters and digits)."))
)

// rotations: password variable → the command that applies its new value inside the copy.
var rotations = map[string]config.StringSetting{
	"POSTGRES_PASSWORD":          setBranchRotatePostgres,
	"MYSQL_ROOT_PASSWORD":        setBranchRotateMySQL,
	"MARIADB_ROOT_PASSWORD":      setBranchRotateMySQL,
	"MONGO_INITDB_ROOT_PASSWORD": setBranchRotateMongo,
	"REDIS_PASSWORD":             setBranchRotateRedis,
}

func rotationNames() []string {
	out := make([]string, 0, len(rotations))
	for k := range rotations {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// BranchingView is a project's branching policies and the databases they can name.
type BranchingView struct {
	Policies  []*envs.BranchPolicy `json:"policies"`
	Databases []BranchDatabase     `json:"databases" doc:"Databases with data (a volume) in the project, by name."`
}

// BranchDatabase is a database name and where it exists.
type BranchDatabase struct {
	Name         string   `json:"name"`
	Environments []string `json:"environments" doc:"Ids of the environments that have it."`
}

// BranchPlan is what branching from another environment would do.
type BranchPlan struct {
	From      *domain.Environment `json:"from"`
	To        *domain.Environment `json:"to"`
	Databases []BranchItem        `json:"databases"`
}

// BranchItem is one database of a branch plan.
type BranchItem struct {
	Name     string `json:"name"`
	SourceID string `json:"sourceId"`
	TargetID string `json:"targetId"`
	Method   string `json:"method" enum:"snapshot,dump,unavailable" doc:"snapshot: an instant copy-on-write clone. dump: a backup restored as a staged restore. unavailable: see reason."`
	Reason   string `json:"reason,omitempty" doc:"Why the method was chosen, or why there is none and how to get one."`
	Snapshot string `json:"snapshot,omitempty" doc:"snapshot: the snapshot reused (empty = a fresh one is taken)."`
	Rotate   bool   `json:"rotate" doc:"The copy gets new passwords."`
	Hook     bool   `json:"hook" doc:"A post-copy hook runs."`
	// Result (POST only).
	Volume    string `json:"volume,omitempty" doc:"snapshot: the new volume staged in your draft."`
	RestoreID string `json:"restoreId,omitempty" doc:"dump: the staged restore to swap in once ready."`
	BackupID  string `json:"backupId,omitempty" doc:"dump: the source backup it restores."`
}

func (s *Server) registerEnvsBranch() {
	tags := []string{"Environments"}

	huma.Register(s.api, huma.Operation{OperationID: "get-branching", Method: http.MethodGet, Path: "/v1/projects/{id}/branching", Tags: tags,
		Summary: "Database branching policies", Description: "Which databases new PR environments copy, from where, and how."},
		func(ctx context.Context, in *idPath) (*struct{ Body *BranchingView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			prj, err := s.st.GetProject(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.Authz.Check(ctx, p, authz.Read, authz.ProjectResource(prj)); err != nil {
				return nil, s.fail(err)
			}
			v, err := s.branchingView(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *BranchingView }{v}, nil
		})

	type policyIn struct {
		ID       string `path:"id"`
		Database string `path:"database" doc:"The database's name."`
		Body     struct {
			Enabled               bool   `json:"enabled"`
			SourceEnvironmentID   string `json:"sourceEnvironmentId,omitempty" doc:"Copy from this environment; empty = the PR environment's base."`
			MaxSnapshotAgeMinutes int    `json:"maxSnapshotAgeMinutes,omitempty" minimum:"0" maximum:"525600"`
			Hook                  string `json:"hook,omitempty" maxLength:"8000"`
			RotateCredentials     *bool  `json:"rotateCredentials,omitempty"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "put-branch-policy", Method: http.MethodPut, Path: "/v1/projects/{id}/branching/{database}", Tags: tags,
		Summary: "Set a database's branching policy",
		Description: "Turned on, every new PR environment (not from forks) starts with a copy of this database from the source environment. " +
			"Needs a volume driver with snapshots (v/btrfs, v/zfs) for instant copies; otherwise a backup is restored. Needs manage rights on the project."},
		func(ctx context.Context, in *policyIn) (*struct{ Body *BranchingView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			prj, err := s.st.GetProject(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.Authz.Check(ctx, p, authz.Manage, authz.ProjectResource(prj)); err != nil {
				return nil, s.fail(err)
			}
			b := in.Body
			if b.SourceEnvironmentID != "" {
				src, err := s.st.GetEnvironment(ctx, b.SourceEnvironmentID)
				if err != nil || src.ProjectID != prj.ID {
					return nil, problem(http.StatusUnprocessableEntity, "bad_source", "Unknown source environment", "sourceEnvironmentId must be an environment of this project, or empty for each PR environment's base.")
				}
			}
			pol := &envs.BranchPolicy{ProjectID: prj.ID, Database: strings.TrimSpace(in.Database), Enabled: b.Enabled, SourceEnvironmentID: b.SourceEnvironmentID,
				MaxSnapshotAgeMinutes: b.MaxSnapshotAgeMinutes, Hook: strings.TrimSpace(b.Hook), RotateCredentials: b.RotateCredentials}
			id := envs.BranchPolicyID(prj.ID, pol.Database)
			before, _ := getRecord[envs.BranchPolicy](ctx, s.st, envs.RecordBranch, id)
			raw, _ := json.Marshal(pol)
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				if err := tx.PutRecord(ctx, &store.Record{Kind: envs.RecordBranch, ID: id, Scope: "project", ScopeID: prj.ID, Data: raw}); err != nil {
					return err
				}
				return tx.Emit(store.NewEvent(ctx, domain.TopicProject(prj.ID), envs.RecordBranch+".updated", id, pol))
			})
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditQuiet(ctx, audit.Entry{Action: "database.branch_policy_set", TargetKind: "project", TargetID: prj.ID, TargetName: prj.Name + " / " + pol.Database,
				WorkspaceID: prj.WorkspaceID, ProjectID: prj.ID, Before: before, After: pol})
			v, err := s.branchingView(ctx, prj.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *BranchingView }{v}, nil
		})

	type planIn struct {
		ID        string   `path:"id"`
		From      string   `query:"from" required:"true" doc:"The environment to copy from (same project)."`
		Databases []string `query:"databases" doc:"Names to copy; empty = every database both have."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "preview-branch", Method: http.MethodGet, Path: "/v1/environments/{id}/branch", Tags: tags,
		Summary: "What branching databases into this environment would do", Description: "Per database: snapshot clone, dump and restore, or why neither works and how to fix it."},
		func(ctx context.Context, in *planIn) (*struct{ Body *BranchPlan }, error) {
			from, to, err := s.syncPair(ctx, in.ID, in.From, authz.Read)
			if err != nil {
				return nil, s.fail(err)
			}
			plan, err := s.branchPlan(ctx, from, to, in.Databases)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *BranchPlan }{plan}, nil
		})

	type branchIn struct {
		ID   string `path:"id"`
		Body struct {
			From      string   `json:"from" minLength:"1" doc:"The environment to copy from (same project)."`
			Databases []string `json:"databases,omitempty" doc:"Names; empty = every database both have."`
			Confirm   string   `json:"confirm,omitempty" doc:"This environment's name: its databases' data is replaced once the copy is deployed (or swapped in)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "branch-databases", Method: http.MethodPost, Path: "/v1/environments/{id}/branch", Tags: tags,
		Summary: "Branch databases into this environment",
		Description: "Copies databases from another environment: snapshot clones are staged in your draft (deploy to use them; the old volume stays until you delete it), " +
			"dump copies start a staged restore you swap in. Then passwords are rotated and the hook runs, per the project's branching policy. " +
			"Never into a PR environment from a fork. Needs edit rights here and read rights on the source."},
		func(ctx context.Context, in *branchIn) (*struct{ Body *BranchPlan }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			from, to, err := s.syncPair(ctx, in.ID, in.Body.From, authz.Edit)
			if err != nil {
				return nil, s.fail(err)
			}
			if pv, err := previews.Get(ctx, s.st, to.ID); err == nil && pv.Fork {
				return nil, problem(http.StatusForbidden, "fork_preview", "No real data in fork previews",
					"This PR environment comes from a fork, and fork pull requests never get a copy of real data (D15). Seed it with test data instead, e.g. from a template or a post-deploy command.")
			}
			if in.Body.Confirm != to.Name {
				return nil, confirmRequired(fmt.Sprintf("Branching replaces the data of the databases in “%s” once deployed, which", to.Name), fmt.Sprintf(`"confirm": %q (the environment name)`, to.Name))
			}
			plan, err := s.branchPlan(ctx, from, to, in.Body.Databases)
			if err != nil {
				return nil, s.fail(err)
			}
			for i := range plan.Databases {
				it := &plan.Databases[i]
				if it.Method == "unavailable" {
					continue
				}
				if err := s.branchInto(ctx, from, to, it); err != nil {
					it.Method, it.Reason = "unavailable", "Failed: "+problemText(err)
				}
			}
			prj, _ := s.st.GetProject(ctx, to.ProjectID)
			ws := ""
			if prj != nil {
				ws = prj.WorkspaceID
			}
			s.auditQuiet(ctx, audit.Entry{Action: "database.branched", TargetKind: "environment", TargetID: to.ID, TargetName: to.Name, WorkspaceID: ws, ProjectID: to.ProjectID,
				Meta: map[string]any{"from": from.ID, "databases": plan.Databases, "by": p.User.ID}})
			return &struct{ Body *BranchPlan }{plan}, nil
		})
}

func problemText(err error) string {
	var pr *Problem
	if errors.As(err, &pr) {
		return pr.Title + ": " + pr.Detail
	}
	return err.Error()
}

func (s *Server) branchingView(ctx context.Context, projectID string) (*BranchingView, error) {
	v := &BranchingView{Policies: []*envs.BranchPolicy{}, Databases: []BranchDatabase{}}
	recs, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: envs.RecordBranch, Scope: "project", ScopeIDs: []string{projectID}}, store.Page{Limit: 500})
	if err != nil {
		return nil, err
	}
	for _, r := range recs.Items {
		var pol envs.BranchPolicy
		if json.Unmarshal(r.Data, &pol) == nil {
			v.Policies = append(v.Policies, &pol)
		}
	}
	list, err := s.st.ListEnvironments(ctx, projectID)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(list))
	for i, e := range list {
		ids[i] = e.ID
	}
	heads, err := s.st.HeadDocuments(ctx, ids)
	if err != nil {
		return nil, err
	}
	byName := map[string]*BranchDatabase{}
	var order []string
	for _, e := range list {
		h := heads[e.ID]
		if h == nil {
			continue
		}
		for _, r := range h.Document.Resources {
			if r.Kind != domain.KindDatabase || len(r.Volumes) == 0 {
				continue
			}
			k := strings.ToLower(r.Name)
			if byName[k] == nil {
				byName[k] = &BranchDatabase{Name: r.Name}
				order = append(order, k)
			}
			byName[k].Environments = append(byName[k].Environments, e.ID)
		}
	}
	slices.Sort(order)
	for _, k := range order {
		v.Databases = append(v.Databases, *byName[k])
	}
	return v, nil
}

func (s *Server) branchPolicy(ctx context.Context, projectID, database string) *envs.BranchPolicy {
	pol, err := getRecord[envs.BranchPolicy](ctx, s.st, envs.RecordBranch, envs.BranchPolicyID(projectID, database))
	if err != nil {
		return &envs.BranchPolicy{ProjectID: projectID, Database: database} // defaults: rotate, fresh snapshot, no hook
	}
	return pol
}

// volumeDriver resolves the volume driver of a volume resource the way a deployment would (no permission check).
func (s *Server) volumeDriver(ctx context.Context, env *domain.Environment, doc *domain.Document, volID string) (string, volumev1connect.VolumeServiceClient, error) {
	owner := volID
	for id, o := range doc.Resources {
		for _, va := range o.Volumes {
			if va.Volume == volID {
				owner = id
			}
		}
	}
	b, err := s.deploy.ResourceBindings(ctx, env, doc, owner)
	if err != nil {
		return "", nil, err
	}
	inst := b[deploy.KindVolume]
	if inst == "" {
		return "", nil, problem(http.StatusServiceUnavailable, "no_volume_driver", "No volume driver", "No volume driver is set up: add one in Settings → Components (v/dir, v/btrfs or v/zfs).")
	}
	v, err := s.deploy.Components().Volume(inst)
	return inst, v, err
}

// branchPlan pairs the databases and picks a method for each.
func (s *Server) branchPlan(ctx context.Context, from, to *domain.Environment, names []string) (*BranchPlan, error) {
	src, err := s.st.GetRevision(ctx, from.ID, 0)
	if err != nil {
		return nil, err
	}
	dst, err := s.st.GetRevision(ctx, to.ID, 0)
	if err != nil {
		return nil, err
	}
	plan := &BranchPlan{From: from, To: to, Databases: []BranchItem{}}
	for _, pair := range envs.Databases(src.Document, dst.Document, names...) {
		pol := s.branchPolicy(ctx, from.ProjectID, pair.Name)
		it := BranchItem{Name: pair.Name, SourceID: pair.SourceID, TargetID: pair.TargetID, Hook: pol.Hook != "",
			Rotate: pol.Rotate() && len(envs.RotatedVariables(dst.Document.Resources[pair.TargetID], rotationNames())) > 0}
		it.Method, it.Reason, it.Snapshot = s.pickMethod(ctx, from, src.Document, to, dst.Document, pair, pol)
		plan.Databases = append(plan.Databases, it)
	}
	return plan, nil
}

// pickMethod: snapshot when both volumes sit on one driver that takes
// snapshots, else dump when backups can dump the source, else why not.
func (s *Server) pickMethod(ctx context.Context, from *domain.Environment, srcDoc *domain.Document, to *domain.Environment, dstDoc *domain.Document,
	pair envs.DatabasePair, pol *envs.BranchPolicy) (method, reason, snap string) {
	for sv, tv := range pair.Volumes {
		if srcDoc.Resources[pair.SourceID].InHA() { // the volume of one member, which may be a replica's
			reason = "The database is a high-availability group, whose volumes can't start a single database."
			break
		}
		si, sd, err := s.volumeDriver(ctx, from, srcDoc, sv)
		if err != nil {
			reason = problemText(err)
			break
		}
		ti, _, err := s.volumeDriver(ctx, to, dstDoc, tv)
		if err != nil {
			reason = problemText(err)
			break
		}
		if si != ti {
			reason = "The two environments use different volume drivers, and a snapshot can only be cloned on the driver that took it."
			break
		}
		caps, err := sd.GetCapabilities(ctx, connect.NewRequest(&volumev1.GetCapabilitiesRequest{}))
		if err != nil || !caps.Msg.GetCapabilities().GetSnapshots() {
			reason = snapshotFix(s.driverComponent(ctx, si))
			break
		}
		if caps.Msg.GetCapabilities().GetKind() == "claim" { // a claim is filled from a snapshot in its own namespace only
			reason = "Its volume is in a Kubernetes cluster, which clones volumes only inside one environment."
			break
		}
		if len(pair.Volumes) > 1 {
			reason = "The database has several volumes; only single-volume databases are cloned (a multi-volume clone would not be consistent)."
			break
		}
		snap = s.youngSnapshot(ctx, sd, deploy.VolumeKey(from.ID, sv), pol.MaxAge())
		if snap != "" {
			return "snapshot", "Instant copy-on-write clone of a recent snapshot.", snap
		}
		return "snapshot", "Instant copy-on-write clone of a snapshot taken now.", ""
	}
	if s.backups == nil {
		return "unavailable", reason, ""
	}
	serving, err := s.st.ServingDeployments(ctx, from.ID)
	if src := whereDB(srcDoc, serving, pair.SourceID).front; err != nil || src == nil || src.State != domain.DeployActive {
		return "unavailable", strings.TrimSpace(reason + " A dump copy needs the source database running in " + from.Name + ": deploy or wake it, then try again."), ""
	}
	return "dump", strings.TrimSpace(reason + " Copied with a backup restored as a staged restore instead (slower; you swap it in)."), ""
}

// youngSnapshot is the newest snapshot of a volume within maxAge ("" = take a fresh one).
func (s *Server) youngSnapshot(ctx context.Context, d volumev1connect.VolumeServiceClient, key string, maxAge time.Duration) string {
	if maxAge <= 0 {
		return ""
	}
	res, err := d.ListSnapshots(ctx, connect.NewRequest(&volumev1.ListSnapshotsRequest{VolumeId: key}))
	if err != nil {
		return ""
	}
	var ids []string
	var at []int64
	for _, sn := range res.Msg.Snapshots {
		ids, at = append(ids, sn.SnapshotId), append(at, sn.CreatedAtMs)
	}
	return envs.SnapshotPick(ids, at, time.Now(), maxAge)
}

// snapshotFor returns the snapshot to clone: the picked one, or a fresh one.
func (s *Server) snapshotFor(ctx context.Context, d volumev1connect.VolumeServiceClient, key, picked, envID, volID, toName string) (*volumev1.VolumeSnapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, setSnapshotTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	if picked != "" {
		res, err := d.ListSnapshots(ctx, connect.NewRequest(&volumev1.ListSnapshotsRequest{VolumeId: key}))
		if err == nil {
			for _, sn := range res.Msg.Snapshots {
				if sn.SnapshotId == picked {
					return sn, nil
				}
			}
		}
	}
	labels := map[string]string{snapLabelName: "Branch for " + toName, snapLabelReason: "manual", snapLabelActor: "system", snapLabelActorName: "Database branching",
		deploy.LabelEnvironment: envID, deploy.LabelResource: volID}
	res, err := d.Snapshot(ctx, connect.NewRequest(&volumev1.SnapshotRequest{VolumeId: key, SnapshotId: strings.ReplaceAll(domain.NewID("snap"), "_", "-"), Labels: labels}))
	if err != nil {
		if connect.CodeOf(err) == connect.CodeNotFound {
			return nil, problem(http.StatusConflict, "volume_not_created", "The source has no data yet", "Its volume is made when the database first deploys. Deploy it in the source environment first.")
		}
		return nil, problem(http.StatusBadGateway, "volume_driver", "The volume driver could not take the snapshot", connectMsg(err))
	}
	if sn := res.Msg.Snapshot; sn != nil {
		return sn, nil
	}
	return &volumev1.VolumeSnapshot{SnapshotId: res.Msg.SnapshotId, VolumeId: key, CreatedAtMs: res.Msg.CreatedAtMs, Labels: labels}, nil
}

// newPassword makes a password like ${{ secret(n) }} does.
func (s *Server) newPassword() string {
	v, _ := vars.ExpandFunctions("${{ secret(" + strconv.Itoa(setBranchSecretLen.Get(s.cfg, config.Instance)) + ") }}")
	return v
}

// branchInto copies one database into an existing environment (manual branching).
func (s *Server) branchInto(ctx context.Context, from, to *domain.Environment, it *BranchItem) error {
	pol := s.branchPolicy(ctx, from.ProjectID, it.Name)
	src, err := s.st.GetRevision(ctx, from.ID, 0)
	if err != nil {
		return err
	}
	dst, err := s.st.GetRevision(ctx, to.ID, 0)
	if err != nil {
		return err
	}
	pairs := envs.Databases(src.Document, dst.Document, it.Name)
	if len(pairs) == 0 {
		return problem(http.StatusConflict, "no_pair", "No database to copy into", "The target no longer has a database named "+it.Name+".")
	}
	pair := pairs[0]
	args := branchArgs{EnvironmentID: to.ID, ResourceID: pair.TargetID, SourceEnvironmentID: from.ID, SourceResourceID: pair.SourceID, Hook: pol.Hook,
		Deadline: time.Now().Add(setBranchFinishWait.Get(s.cfg, config.Instance))}
	switch it.Method {
	case "snapshot":
		var sv, tv string
		for sv, tv = range pair.Volumes {
		}
		_, sd, err := s.volumeDriver(ctx, from, src.Document, sv)
		if err != nil {
			return err
		}
		sn, err := s.snapshotFor(ctx, sd, deploy.VolumeKey(from.ID, sv), it.Snapshot, from.ID, sv, to.Name)
		if err != nil {
			return err
		}
		t := &volumeTarget{env: to, doc: dst.Document, resID: tv, res: dst.Document.Resources[tv], key: deploy.VolumeKey(to.ID, tv), driver: sd}
		newVol, err := s.stageVolumeFrom(ctx, t, sn, fmt.Sprintf("%s (branch of %s)", t.res.Name, from.Name), false, true)
		if err != nil {
			return err
		}
		it.Volume, args.VolumeID = newVol, newVol
		// The clone carries the source's passwords: the copy gets the source's values, or new ones applied once it is up.
		patch := map[string]any{}
		for _, k := range envs.RotatedVariables(dst.Document.Resources[pair.TargetID], rotationNames()) {
			old := src.Document.Resources[pair.SourceID].Variables[k].Value
			val := old
			if pol.Rotate() {
				val = s.newPassword()
				args.Rotate = append(args.Rotate, k)
			}
			patch[k] = map[string]any{"value": val}
		}
		if len(patch) > 0 {
			if err := s.st.Tx(ctx, func(tx store.Tx) error {
				return s.stagePatch(ctx, tx, to, domain.Patch{ResourceID: pair.TargetID, Op: domain.PatchUpdate, Value: mustJSON(map[string]any{"variables": patch})})
			}); err != nil {
				return err
			}
		}
	case "dump":
		b, _, err := s.backups.BackupNow(ctx, backup.Request{EnvironmentID: from.ID, ResourceID: pair.SourceID, Trigger: "branch", Note: "Branch into " + to.Name})
		if err != nil {
			return err
		}
		it.BackupID, args.BackupID = b.ID, b.ID
	}
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		if err := tx.Emit(activity.Event(ctx, to.ProjectID, activity.Entry{Kind: "database.branched", EnvironmentID: to.ID,
			Text: fmt.Sprintf("Branching %s from %s (%s)", it.Name, from.Name, it.Method), Message: it.Reason})); err != nil {
			return err
		}
		return s.bookBranchFinish(ctx, tx, args, 0)
	})
	return err
}

// branchPreview is core/previews' Branch seam: clone every database with
// branching on straight to the new environment's volume keys, before its
// first deploy. A database that cannot be cloned starts empty (dump copies
// follow as staged restores); the notes say so.
func (s *Server) branchPreview(ctx context.Context, baseEnvID, envID string, doc *domain.Document, _ map[string]string) []envs.Note {
	base, err := s.st.GetEnvironment(ctx, baseEnvID)
	if err != nil {
		return nil
	}
	recs, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: envs.RecordBranch, Scope: "project", ScopeIDs: []string{base.ProjectID}}, store.Page{Limit: 500})
	if err != nil || len(recs.Items) == 0 {
		return nil
	}
	newEnv := &domain.Environment{ID: envID, ProjectID: base.ProjectID, Name: "the new PR environment"}
	var notes []envs.Note
	for _, r := range recs.Items {
		var pol envs.BranchPolicy
		if json.Unmarshal(r.Data, &pol) != nil || !pol.Enabled {
			continue
		}
		from := base
		if pol.SourceEnvironmentID != "" {
			if from, err = s.st.GetEnvironment(ctx, pol.SourceEnvironmentID); err != nil {
				notes = append(notes, envs.Note{Resource: pol.Database, Kind: envs.NoteBranchFailed, Detail: pol.Database + " starts empty: its branching source environment no longer exists. Pick another in Project › Database branching."})
				continue
			}
		}
		src, err := s.st.GetRevision(ctx, from.ID, 0)
		if err != nil {
			continue
		}
		pairs := envs.Databases(src.Document, doc, pol.Database)
		if len(pairs) == 0 {
			continue
		}
		pair := pairs[0]
		note, err := s.branchNew(ctx, from, src.Document, newEnv, doc, pair, &pol)
		if err != nil {
			s.log.Warn("database branching for a PR environment failed", "database", pol.Database, "err", err)
			note = envs.Note{ResourceID: pair.TargetID, Resource: pair.Name, Kind: envs.NoteBranchFailed, Detail: pair.Name + " starts empty: " + problemText(err)}
			s.lifeNotify(ctx, notify.Notification{Event: "database.branch_failed", Severity: notify.Warning, Title: "PR environment database not branched: " + pair.Name,
				Body: note.Detail, ProjectID: base.ProjectID, EnvironmentID: envID})
		}
		notes = append(notes, note)
	}
	return notes
}

// branchNew makes the copy for a not-yet-stored environment.
func (s *Server) branchNew(ctx context.Context, from *domain.Environment, srcDoc *domain.Document, to *domain.Environment, doc *domain.Document,
	pair envs.DatabasePair, pol *envs.BranchPolicy) (envs.Note, error) {
	args := branchArgs{EnvironmentID: to.ID, ResourceID: pair.TargetID, SourceEnvironmentID: from.ID, SourceResourceID: pair.SourceID, Hook: pol.Hook,
		Deadline: time.Now().Add(setBranchFinishWait.Get(s.cfg, config.Instance))}
	method, reason, picked := s.pickMethod(ctx, from, srcDoc, to, doc, pair, pol)
	switch method {
	case "snapshot":
		var sv, tv string
		for sv, tv = range pair.Volumes {
		}
		_, sd, err := s.volumeDriver(ctx, from, srcDoc, sv)
		if err != nil {
			return envs.Note{}, err
		}
		sn, err := s.snapshotFor(ctx, sd, deploy.VolumeKey(from.ID, sv), picked, from.ID, sv, "a PR environment")
		if err != nil {
			return envs.Note{}, err
		}
		cctx, cancel := context.WithTimeout(ctx, setSnapshotTimeout.Get(s.cfg, config.Instance))
		defer cancel()
		// shortcut: if storing the new environment then fails, this clone stays behind, labelled kild/from-snapshot for cleanup.
		spec := &volumev1.VolumeSpec{VolumeId: deploy.VolumeKey(to.ID, tv),
			Labels: map[string]string{deploy.LabelProject: to.ProjectID, deploy.LabelEnvironment: to.ID, deploy.LabelResource: tv, "kild/from-snapshot": sn.SnapshotId}}
		if _, err := sd.Clone(cctx, connect.NewRequest(&volumev1.CloneRequest{SnapshotId: sn.SnapshotId, Spec: spec})); err != nil {
			return envs.Note{}, problem(http.StatusBadGateway, "volume_driver", "The volume driver could not clone the snapshot", connectMsg(err))
		}
		args.VolumeID = tv
		if pol.Rotate() {
			for _, k := range envs.RotatedVariables(doc.Resources[pair.TargetID], rotationNames()) {
				v := doc.Resources[pair.TargetID].Variables[k]
				v.Value = s.newPassword()
				doc.Resources[pair.TargetID].Variables[k] = v
				args.Rotate = append(args.Rotate, k)
			}
		}
	case "dump":
		b, _, err := s.backups.BackupNow(ctx, backup.Request{EnvironmentID: from.ID, ResourceID: pair.SourceID, Trigger: "branch", Note: "Branch into a PR environment"})
		if err != nil {
			return envs.Note{}, err
		}
		args.BackupID = b.ID
	default:
		return envs.Note{}, errors.New(reason)
	}
	if err := s.bookBranchFinish(ctx, s.st, args, 0); err != nil {
		return envs.Note{}, err
	}
	detail := fmt.Sprintf("%s starts as an instant copy of %s's.", pair.Name, from.Name)
	if method == "dump" {
		detail = fmt.Sprintf("%s starts empty; a copy of %s's is restored as a staged restore you swap in (its volume driver has no snapshots).", pair.Name, from.Name)
	}
	if len(args.Rotate) > 0 {
		detail += " It gets new passwords."
	}
	return envs.Note{ResourceID: pair.TargetID, Resource: pair.Name, Kind: envs.NoteBranched, Detail: detail}, nil
}

// ---- after the copy: rotate passwords, run the hook ----

type branchArgs struct {
	EnvironmentID       string    `json:"environmentId"` // the copy
	ResourceID          string    `json:"resourceId"`
	SourceEnvironmentID string    `json:"sourceEnvironmentId"`
	SourceResourceID    string    `json:"sourceResourceId"`
	VolumeID            string    `json:"volumeId,omitempty"`  // the copy's volume resource: live once a deployment mounts it
	BackupID            string    `json:"backupId,omitempty"`  // dump: the source backup
	RestoreID           string    `json:"restoreId,omitempty"` // dump: the staged restore
	Rotate              []string  `json:"rotate,omitempty"`    // password variables given new values
	Hook                string    `json:"hook,omitempty"`
	Deadline            time.Time `json:"deadline"`
}

func (s *Server) bookBranchFinish(ctx context.Context, ops store.Ops, a branchArgs, after time.Duration) error {
	at := time.Now().Add(after)
	_, err := jobs.Enqueue(ctx, ops, s.cfg, jobBranchFinish, a, jobs.UniqueKey("envs:branch:"+a.EnvironmentID+":"+a.ResourceID+":"+strconv.FormatInt(at.UnixNano(), 10)), jobs.At(at))
	return err
}

func (s *Server) branchFinishJob(ctx context.Context, job *domain.Job) error {
	var a branchArgs
	if err := json.Unmarshal(job.Args, &a); err != nil {
		return jobs.Permanent(err)
	}
	ctx = store.WithActor(ctx, "system")
	e, err := s.st.GetEnvironment(ctx, a.EnvironmentID)
	if errors.Is(err, store.ErrNotFound) {
		return nil // the environment went away (or its creation failed)
	} else if err != nil {
		return err
	}
	head, err := s.st.GetRevision(ctx, e.ID, 0)
	if err != nil {
		return err
	}
	r := head.Document.Resources[a.ResourceID]
	name := a.ResourceID
	if r != nil {
		name = r.Name
	}
	fail := func(what string) error {
		s.lifeNotify(ctx, notify.Notification{Event: "database.branch_failed", Severity: notify.Warning, Title: "Branch of " + name + " in " + e.Name + " incomplete",
			Body: what, ProjectID: e.ProjectID, EnvironmentID: e.ID, ResourceID: a.ResourceID, Link: envPath(e)})
		return s.st.Tx(ctx, func(tx store.Tx) error {
			return tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: "database.branch_failed", EnvironmentID: e.ID, Text: "Branch of " + name + " incomplete", Message: what}))
		})
	}
	wait := func() error {
		if time.Now().After(a.Deadline) {
			return fail("The copy was not deployed within envs.branch.finish_wait, so passwords were not rotated and the hook did not run. Deploy it and run the hook by hand.")
		}
		return s.bookBranchFinish(ctx, s.st, a, setLifePoll.Get(s.cfg, config.Instance))
	}
	if r == nil {
		return nil // removed meanwhile
	}
	// Dump copies: backup → staged restore → swapped in.
	if a.BackupID != "" && a.RestoreID == "" {
		b, err := s.st.GetBackup(ctx, a.BackupID)
		if err != nil {
			return err
		}
		switch b.State {
		case store.BackupFailed:
			return fail("The source backup failed (kild backup logs " + b.ID + "); the database starts empty.")
		case store.BackupSucceeded:
			rs, err := s.backups.StartRestore(ctx, backup.RestoreRequest{BackupID: b.ID, TargetEnvironmentID: e.ID, TargetResourceID: a.ResourceID})
			if errors.Is(err, store.ErrConflict) && time.Now().Before(a.Deadline) { // its first deployment, for one: the backup can be faster
				return wait()
			}
			if err != nil {
				return fail("The copy could not be restored: " + problemText(err))
			}
			a.RestoreID = rs.ID
		}
		return wait()
	}
	if a.RestoreID != "" && a.VolumeID == "" {
		rs, err := s.st.GetRestore(ctx, a.RestoreID)
		if err != nil {
			return err
		}
		switch rs.State {
		case store.RestoreFailed, store.RestoreAborted:
			return fail("The staged restore of the copy did not finish (" + rs.State + "). Open Backups › Restores to see why.")
		case store.RestoreReady:
			s.lifeNotify(ctx, notify.Notification{Event: "database.branched", Severity: notify.Info, Title: "Copy of " + name + " ready to swap in",
				Body: "The copy was restored into a new volume. Swap it in from the database's Backups › Restores, then deploy.", ProjectID: e.ProjectID,
				EnvironmentID: e.ID, ResourceID: a.ResourceID, Link: envPath(e), DedupKey: "envs.branch.ready:" + rs.ID})
		case store.RestoreSwapped, store.RestoreDone:
			a.VolumeID = rs.StagedVolumeID
		}
		return wait()
	}
	// Live: a deployment of the database that mounts the copy is serving.
	serving, err := s.st.ServingDeployments(ctx, e.ID)
	if err != nil {
		return err
	}
	d := serving[a.ResourceID]
	if d == nil || d.State != domain.DeployActive || !slices.ContainsFunc(deploy.ReadSnapshot(d).Volumes, func(m deploy.Mount) bool { return m.VolumeID == a.VolumeID }) {
		return wait()
	}
	var problems []string
	if len(a.Rotate) > 0 {
		srcHead, err := s.st.GetRevision(ctx, a.SourceEnvironmentID, 0)
		if err != nil {
			return err
		}
		for _, k := range a.Rotate {
			cmd := rotations[k].Get(s.cfg, s.envChain(ctx, e))
			if cmd == "" {
				continue
			}
			old := ""
			if sr := srcHead.Document.Resources[a.SourceResourceID]; sr != nil {
				old = sr.Variables[k].Value
			}
			out, code, err := s.backups.RunIn(ctx, e.ID, a.ResourceID, cmd, map[string]string{"KILD_OLD_PASSWORD": old, "KILD_NEW_PASSWORD": r.Variables[k].Value})
			if err != nil || code != 0 {
				problems = append(problems, fmt.Sprintf("rotating %s failed (exit %d): %s; the copy still takes the source's password, so services using the new one cannot connect. Fix the command in envs.branch.rotate.* or turn rotation off for this database", k, code, firstNonEmpty(lastLines(out, 3), errString(err))))
			}
		}
	}
	if a.Hook != "" {
		out, code, err := s.backups.RunIn(ctx, e.ID, a.ResourceID, a.Hook, nil)
		if err != nil || code != 0 {
			problems = append(problems, fmt.Sprintf("the post-copy hook failed (exit %d): %s. Fix it in Project › Database branching and run it by hand in the database's terminal", code, firstNonEmpty(lastLines(out, 3), errString(err))))
		}
	}
	if len(problems) > 0 {
		return fail(strings.Join(problems, "; ") + ".")
	}
	return s.st.Tx(ctx, func(tx store.Tx) error {
		return tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: "database.branched", EnvironmentID: e.ID, Text: name + " branched and live",
			Message: map[bool]string{true: "Passwords rotated. ", false: ""}[len(a.Rotate) > 0] + map[bool]string{true: "Hook ran.", false: ""}[a.Hook != ""]}))
	})
}

func errString(err error) string {
	if err == nil {
		return "no output"
	}
	return err.Error()
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}
