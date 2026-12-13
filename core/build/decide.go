package build

import (
	"slices"
	"strings"

	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
)

// Target is one service's source settings in one environment (docs/20, Source and Build).
type Target struct {
	EnvironmentID string
	ProjectID     string
	ResourceID    string
	Repo          string   // "github.com/owner/name", or an upload name
	Branch        string   // empty: the repository's default branch
	AutoDeploy    bool     // default true
	WaitForCI     bool     // default false
	WatchPaths    []string // empty: every push deploys
	RootDirectory string
	// Wait for CI narrowing (D17): "" or CIAll waits for every check and
	// status, CIActions for GitHub Actions only, CINamed for CICheckNames.
	CIChecks     string
	CICheckNames []string
	// RootFilter: deploy only when a changed file is under RootDirectory
	// (set by the trigger from build.trigger.root_directory_filter when there are no watch paths).
	RootFilter bool
}

// Wait for CI narrowing values (the ciChecks config field).
const (
	CIAll     = "all"
	CIActions = "actions"
	CINamed   = "named"
)

// Decision is what a push does to one target.
type Decision struct {
	Deploy bool
	Wait   bool   // hold for CI first
	Reason string // shown in the activity feed, both ways
}

// Changes is the changed-file list of a push, fetched once per event.
type Changes struct {
	Paths []string
	All   bool // unknown, truncated, forced or a new branch: every path counts as changed
}

// SameRepo compares repository names across spellings: "owner/name",
// "github.com/owner/name", "https://github.com/owner/name.git".
func SameRepo(a, b string) bool { return normRepo(a) == normRepo(b) }

func normRepo(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	for _, p := range []string{"https://", "http://", "ssh://", "git@"} {
		s = strings.TrimPrefix(s, p)
	}
	s = strings.TrimSuffix(strings.TrimSuffix(s, "/"), ".git")
	s = strings.Replace(s, ":", "/", 1) // git@github.com:owner/name
	if i := strings.Index(s, "/"); i >= 0 && strings.Contains(s[:i], ".") && strings.Count(s, "/") >= 2 {
		s = s[i+1:] // drop the host
	}
	return s
}

// BranchOf returns the branch a ref names, or "" for tags and other refs.
func BranchOf(ref string) string {
	if strings.HasPrefix(ref, "refs/heads/") {
		return strings.TrimPrefix(ref, "refs/heads/")
	}
	if strings.HasPrefix(ref, "refs/") {
		return ""
	}
	return ref // providers that send bare branch names
}

// Decide applies a target's settings to a push. markers are commit-message
// skip markers (build.trigger.skip_markers); defaultBranch fills an empty
// target branch.
func Decide(ev *sourcev1.SourceEvent, t Target, defaultBranch string, ch Changes, markers []string) Decision {
	if ev.GetType() != sourcev1.EventType_EVENT_TYPE_PUSH {
		return Decision{Reason: "not a push"}
	}
	if !SameRepo(ev.Repository, t.Repo) {
		return Decision{Reason: "another repository"}
	}
	want := t.Branch
	if want == "" {
		want = defaultBranch
	}
	if got := BranchOf(ev.Ref); got == "" || got != want {
		return Decision{Reason: "push to " + ev.Ref + ", this service follows " + want}
	}
	if !t.AutoDeploy {
		return Decision{Reason: "deploy on push is off for this service"}
	}
	msg := strings.ToLower(ev.Message)
	for _, m := range markers {
		if m != "" && strings.Contains(msg, strings.ToLower(m)) {
			return Decision{Reason: "the commit message contains " + m}
		}
	}
	if pats := Compile(t.WatchPaths); !pats.Empty() && !ch.All && !ev.Forced && !ev.Created {
		if !pats.Any(ch.Paths) {
			return Decision{Reason: "no changed file matches the watch paths"}
		}
	}
	if root := strings.Trim(strings.ReplaceAll(t.RootDirectory, `\`, "/"), "/"); t.RootFilter && root != "" && root != "." && !ch.All && !ev.Forced && !ev.Created {
		if !slices.ContainsFunc(ch.Paths, func(f string) bool { return strings.HasPrefix(strings.TrimPrefix(f, "/"), root+"/") }) {
			return Decision{Reason: "no changed file is under the root directory /" + root + " (add watch paths, or turn off build.trigger.root_directory_filter)"}
		}
	}
	return Decision{Deploy: true, Wait: t.WaitForCI, Reason: "push " + short(ev.Commit) + " to " + want}
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
