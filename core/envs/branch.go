package envs

import (
	"sort"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/domain"
)

// Database branching (docs/17 "Database branching"): a new environment's
// database starts as a copy of another environment's.
//
// Designs followed:
//   - Neon branching (neon.com/docs/introduction/branching): a branch is a
//     copy-on-write clone of its parent at a point in time, instant whatever
//     the size; roles and passwords come along unless reset. Kild clones a
//     storage snapshot (v/btrfs, v/zfs) the same way, and rotates the
//     database password by default (PlanetScale scopes passwords to one
//     branch: planetscale.com/docs/concepts/connection-strings), so a leaked
//     preview credential never opens the source.
//   - Supabase branching (supabase.com/docs/guides/deployment/branching):
//     branches start without production data unless asked; here branching is
//     off until turned on per database, and a hook can scrub the copy
//     (Supabase seeds, Neon's anonymized branches).
//   - Without copy-on-write the copy falls back to P2's dump and staged
//     restore: never a hand-made volume copy.
//   - Fork pull requests never get a branch of real data (D15).

// RecordBranch is the store record kind of branch policies (scope project, ID = BranchPolicyID).
const RecordBranch = "envs.branch"

// BranchPolicy is one database's branching setting in a project. Databases
// pair up across environments by name, like sync.
type BranchPolicy struct {
	ProjectID string `json:"projectId"`
	Database  string `json:"database" doc:"The database's name (the same in every environment of the project)."`
	Enabled   bool   `json:"enabled" doc:"New PR environments start with a copy of this database."`
	// SourceEnvironmentID is the environment to copy from; "" = the PR environment's base.
	SourceEnvironmentID string `json:"sourceEnvironmentId,omitempty"`
	// MaxSnapshotAgeMinutes reuses a snapshot this young; older (or 0) takes a fresh one.
	MaxSnapshotAgeMinutes int `json:"maxSnapshotAgeMinutes" minimum:"0" maximum:"525600" doc:"Reuse a snapshot up to this old; 0 = always take a fresh one."`
	// Hook runs in the copy once it is up (sh -c), e.g. to scrub personal data.
	Hook string `json:"hook,omitempty" maxLength:"8000" doc:"Shell command run inside the copied database once it is up, e.g. psql -c \"UPDATE users SET email = id || '@example.test'\"."`
	// RotateCredentials gives the copy new passwords (default yes).
	RotateCredentials *bool `json:"rotateCredentials,omitempty" doc:"Give the copy new passwords so the source's never work on it. Default true."`
}

// Rotate reports whether the copy gets new passwords.
func (p *BranchPolicy) Rotate() bool { return p.RotateCredentials == nil || *p.RotateCredentials }

// MaxAge is the snapshot age limit (0 = always fresh).
func (p *BranchPolicy) MaxAge() time.Duration {
	return time.Duration(p.MaxSnapshotAgeMinutes) * time.Minute
}

// BranchPolicyID is the record id of a database's policy in a project.
func BranchPolicyID(projectID, database string) string {
	return projectID + ":" + strings.ToLower(strings.TrimSpace(database))
}

// DatabasePair is a database in the source environment and its counterpart in the target.
type DatabasePair struct {
	Name     string `json:"name"`
	SourceID string `json:"sourceId"`
	TargetID string `json:"targetId"`
	// Volumes pairs the source's volume resource ids with the target's, mounted at the same path.
	Volumes map[string]string `json:"volumes"`
}

// Databases lists the databases of src that have a counterpart (same name,
// kind database) in dst, with their volumes paired by mount path; names
// filters them ("" = all). Databases without volumes are left out: there
// is no data to copy.
func Databases(src, dst *domain.Document, names ...string) []DatabasePair {
	byName := map[string]string{}
	for id, r := range dst.Resources {
		if r.Kind == domain.KindDatabase {
			byName[strings.ToLower(r.Name)] = id
		}
	}
	var out []DatabasePair
	for id, r := range src.Resources {
		if r.Kind != domain.KindDatabase || len(r.Volumes) == 0 {
			continue
		}
		if len(names) > 0 && !containsFold(names, r.Name) {
			continue
		}
		tid, ok := byName[strings.ToLower(r.Name)]
		if !ok {
			continue
		}
		p := DatabasePair{Name: r.Name, SourceID: id, TargetID: tid, Volumes: map[string]string{}}
		for _, sv := range r.Volumes {
			for _, tv := range dst.Resources[tid].Volumes {
				if tv.MountPath == sv.MountPath {
					p.Volumes[sv.Volume] = tv.Volume
				}
			}
		}
		if len(p.Volumes) > 0 {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func containsFold(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(strings.TrimSpace(x), s) {
			return true
		}
	}
	return false
}

// RotatedVariables are the variables of a database resource that hold
// passwords to rotate: those of names (the setting's list) it has.
func RotatedVariables(r *domain.Resource, names []string) []string {
	var out []string
	for _, n := range names {
		if v, ok := r.Variables[strings.TrimSpace(n)]; ok && v.SecretRef == "" && !v.Sealed {
			out = append(out, strings.TrimSpace(n))
		}
	}
	return out
}

// SnapshotPick chooses a snapshot to clone: the newest one taken at or after
// now-maxAge (createdAt in unix ms), or "" to take a fresh one.
func SnapshotPick(ids []string, createdAtMs []int64, now time.Time, maxAge time.Duration) string {
	if maxAge <= 0 {
		return ""
	}
	best, bestAt := "", int64(0)
	for i, id := range ids {
		if at := createdAtMs[i]; at >= now.Add(-maxAge).UnixMilli() && at > bestAt {
			best, bestAt = id, at
		}
	}
	return best
}

// Note kinds database branching adds to a copy's notes.
const (
	NoteBranched     = "database_branched" // the database starts as a copy of another environment's
	NoteBranchFailed = "branch_failed"     // branching was on but the copy could not be made; it starts empty
)
