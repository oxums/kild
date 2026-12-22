// Package activity is the project activity feed (docs/03-architecture.md
// "Events"): who did what, as "activity" events on the project.<id> topic of
// the outbox. Writers emit an entry in the same transaction as the change it
// describes, so the feed never shows something that did not commit; readers
// page back through the outbox newest first, and live clients subscribe to
// project.<id>. Entries live as long as the event log keeps them
// (events.retention).
package activity

import (
	"context"
	"encoding/json"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// EventKind is the outbox kind of activity entries.
const EventKind = "activity"

// Kinds of entries.
const (
	ChangesApplied  = "changes.applied"  // a changeset became a revision
	DeployStarted   = "deploy.started"   // a deployment was created (deploy, redeploy, rollback, push)
	DeploySucceeded = "deploy.succeeded" // it went live
	DeployFailed    = "deploy.failed"    // it failed (build, health check, start)
	DeployCrashed   = "deploy.crashed"   // a running deployment crashed and its restart policy gave up
	DeployCancelled = "deploy.cancelled" // someone aborted it
	DeployRestarted = "deploy.restarted" // restarted by request, restart policy or liveness check
	DeployRemoved   = "deploy.removed"   // the resource was deleted and its deployment stopped
	DeployPaused    = "deploy.paused"    // someone paused it (D128), or a new deploy of a paused service stayed paused
	DeployResumed   = "deploy.resumed"   // a paused deployment serves again
	DeployMoved     = "deploy.moved"     // replicas or a volume went to another machine, or wait for one (D356)
	CronRan         = "cron.ran"         // a scheduled run finished
)

// Entry is one line of the feed.
type Entry struct {
	Kind          string `json:"kind" doc:"What happened: changes.applied, deploy.started, deploy.succeeded, deploy.failed, deploy.crashed, deploy.cancelled, deploy.restarted, deploy.removed, deploy.paused, deploy.resumed, deploy.moved, cron.ran."`
	Text          string `json:"text" doc:"One readable sentence, e.g. \"Deployed web-app (revision 4)\"."`
	ActorID       string `json:"actorId,omitempty" doc:"Who caused it: a user id, or \"system\"."`
	EnvironmentID string `json:"environmentId,omitempty"`
	ResourceID    string `json:"resourceId,omitempty"`
	DeploymentID  string `json:"deploymentId,omitempty"`
	Revision      int64  `json:"revision,omitempty"`
	Message       string `json:"message,omitempty" doc:"The commit or changeset message, or the failure reason."`
}

// Event builds the outbox event for an entry. ActorID defaults to the context's actor.
func Event(ctx context.Context, projectID string, e Entry) domain.Event {
	if e.ActorID == "" {
		e.ActorID = store.Actor(ctx)
	}
	subject := e.DeploymentID
	if subject == "" {
		subject = e.ResourceID
	}
	if subject == "" {
		subject = e.EnvironmentID
	}
	ev := store.NewEvent(ctx, domain.TopicProject(projectID), EventKind, subject, e)
	ev.ActorID = e.ActorID
	return ev
}

// Item is an entry as read back, with its place in the log.
type Item struct {
	Entry
	Seq  uint64 `json:"seq" doc:"Pass as before to get older entries."`
	Time string `json:"time"`
}

// List returns a project's entries older than before (0 = newest), newest
// first, optionally only those of one environment, in one query.
func List(ctx context.Context, ops store.Ops, projectID, envID string, before uint64, limit int) ([]Item, error) {
	out := []Item{}
	for {
		evs, err := ops.EventsBefore(ctx, before, []string{domain.TopicProject(projectID)}, EventKind, limit)
		if err != nil {
			return nil, err
		}
		for _, ev := range evs {
			var it Item
			if err := json.Unmarshal(ev.Payload, &it.Entry); err != nil {
				continue // an entry this version cannot read: skip it rather than fail the feed
			}
			if envID != "" && it.EnvironmentID != envID {
				continue
			}
			it.Seq, it.Time = ev.Seq, ev.Time.UTC().Format("2006-01-02T15:04:05.000Z07:00")
			out = append(out, it)
		}
		// Filtering by environment can leave a page short: read on until full or the log ends.
		if envID == "" || len(out) >= limit || len(evs) < limit || limit <= 0 {
			if limit > 0 && len(out) > limit {
				out = out[:limit]
			}
			return out, nil
		}
		before = evs[len(evs)-1].Seq
	}
}
