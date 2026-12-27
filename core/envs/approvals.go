package envs

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// RecordKind is the store record kind of change requests (store.Record, scope "environment").
const RecordKind = "envs.change_request"

// Change request states.
const (
	RequestOpen      = "open"
	RequestApproved  = "approved"
	RequestRejected  = "rejected"
	RequestWithdrawn = "withdrawn"
	RequestExpired   = "expired" // nobody decided before ExpiresAt (core/gates)
)

// Change request kinds: a draft to apply, or deployments waiting for approval (core/gates).
const (
	KindChanges = ""       // applies the author's draft
	KindDeploy  = "deploy" // lets waiting deployments start
)

// Approval is one person's yes on a request that needs several (core/gates).
type Approval struct {
	UserID string    `json:"userId"`
	At     time.Time `json:"at"`
	Via    string    `json:"via,omitempty" enum:"dashboard,cli,github,chat," doc:"Where it was given."`
	Login  string    `json:"login,omitempty" doc:"The forge login, when given there."`
}

// ChangeRequest asks for a draft to be applied to a protected environment
// that requires approval (domain.Protection.RequireApproval). The draft stays
// its author's changeset; approving applies it.
type ChangeRequest struct {
	ID            string     `json:"id"`
	EnvironmentID string     `json:"environmentId"`
	ProjectID     string     `json:"projectId"`
	ChangesetID   string     `json:"changesetId"`
	AuthorID      string     `json:"authorId"`
	State         string     `json:"state" enum:"open,approved,rejected,withdrawn,expired"`
	Message       string     `json:"message,omitempty" doc:"What the change does, from its author."`
	Changes       int        `json:"changes" doc:"Staged changes when it was requested or decided; those of now where it is read with its diff."`
	Deploy        bool       `json:"deploy" doc:"The author asked for changed resources to be deployed once approved."`
	DecidedBy     string     `json:"decidedBy,omitempty"`
	DecidedAt     *time.Time `json:"decidedAt,omitempty"`
	Reason        string     `json:"reason,omitempty" doc:"Why it was rejected."`
	Revision      int64      `json:"revision,omitempty" doc:"The revision approving it created."`
	// Set by core/gates (approvals and freeze windows, docs/17).
	Kind          string     `json:"kind,omitempty" enum:"deploy," doc:"Empty: a draft to apply. deploy: deployments waiting for approval."`
	DeploymentIDs []string   `json:"deploymentIds,omitempty" doc:"Deploy approvals: the deployments it lets start."`
	ResourceIDs   []string   `json:"resourceIds,omitempty" doc:"Deploy approvals: the services, in the same order."`
	Trigger       string     `json:"trigger,omitempty" doc:"Deploy approvals: what started the deployments (manual, push, update, iac, assistant, schedule, rollback)."`
	CommitSha     string     `json:"commitSha,omitempty" doc:"Deploy approvals: the commit being deployed, when it came from git."`
	Repository    string     `json:"repository,omitempty" doc:"Deploy approvals: owner/name of the repository, when it came from git."`
	Source        string     `json:"source,omitempty" doc:"The source provider instance that reports it (GitHub check run)."`
	Required      int        `json:"required,omitempty" doc:"Approvals needed; 0 or 1: one."`
	Approvals     []Approval `json:"approvals,omitempty" doc:"Who approved so far."`
	ExpiresAt     *time.Time `json:"expiresAt,omitempty" doc:"An open request lapses then."`
	CreatedAt     time.Time  `json:"createdAt"`
	UpdatedAt     time.Time  `json:"updatedAt"`
}

// NeedsApproval reports whether changes to e need a change request.
func NeedsApproval(e *domain.Environment) bool {
	return e != nil && e.Protected && e.Protection != nil && e.Protection.RequireApproval
}

// SaveRequest stores r inside tx and publishes it on the environment topic
// ("change_request.updated"), so open review screens update live. It answers
// store.ErrConflict when somebody else saved the request after r was read: two
// people decide at once, or Terraform adds to what one of them approves.
func SaveRequest(ctx context.Context, tx store.Tx, r *ChangeRequest) error {
	if r.ID == "" {
		r.ID = domain.NewID("crq")
	}
	if !r.UpdatedAt.IsZero() {
		was, err := GetRequest(ctx, tx, r.ID)
		if err != nil {
			return err
		}
		if !was.UpdatedAt.Equal(r.UpdatedAt) {
			return fmt.Errorf("%w: this change request changed at the same moment, so nothing was done; look at it again", store.ErrConflict)
		}
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	if r.CreatedAt.IsZero() {
		r.CreatedAt = now
	}
	r.UpdatedAt = now
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := tx.PutRecord(ctx, &store.Record{Kind: RecordKind, ID: r.ID, Scope: "environment", ScopeID: r.EnvironmentID, Data: raw, CreatedAt: r.CreatedAt}); err != nil {
		return err
	}
	return tx.Emit(store.NewEvent(ctx, domain.TopicEnv(r.EnvironmentID), "change_request.updated", r.ID, r))
}

// GetRequest reads one change request.
func GetRequest(ctx context.Context, ops store.Ops, id string) (*ChangeRequest, error) {
	rec, err := ops.GetRecord(ctx, RecordKind, id)
	if err != nil {
		return nil, err
	}
	return decodeRequest(rec)
}

// ListRequests returns an environment's change requests, newest first,
// optionally only those in one state. One query per 500 requests.
func ListRequests(ctx context.Context, ops store.Ops, envID, state string) ([]*ChangeRequest, error) {
	out := []*ChangeRequest{}
	p := store.Page{Limit: 500}
	for {
		l, err := ops.ListRecords(ctx, store.RecordFilter{Kind: RecordKind, Scope: "environment", ScopeIDs: []string{envID}, Newest: true}, p)
		if err != nil {
			return nil, err
		}
		for _, rec := range l.Items {
			r, err := decodeRequest(rec)
			if err != nil {
				return nil, err
			}
			if state == "" || r.State == state {
				out = append(out, r)
			}
		}
		if l.Next == "" {
			return out, nil
		}
		p.After = l.Next
	}
}

// OpenRequests returns the open change requests of several environments,
// newest first, in one query.
// shortcut: looks at their newest 500 requests, decided ones too; give records a state column when an older open one goes missing.
func OpenRequests(ctx context.Context, ops store.Ops, envIDs []string) ([]*ChangeRequest, error) {
	if len(envIDs) == 0 {
		return nil, nil // no scope ids would mean every environment
	}
	l, err := ops.ListRecords(ctx, store.RecordFilter{Kind: RecordKind, Scope: "environment", ScopeIDs: envIDs, Newest: true}, store.Page{Limit: 500})
	if err != nil {
		return nil, err
	}
	var out []*ChangeRequest
	for _, rec := range l.Items {
		r, err := decodeRequest(rec)
		if err != nil {
			return nil, err
		}
		if r.State == RequestOpen {
			out = append(out, r)
		}
	}
	return out, nil
}

// OpenRequestFor returns the open request of a changeset, or nil.
func OpenRequestFor(ctx context.Context, ops store.Ops, envID, changesetID string) (*ChangeRequest, error) {
	list, err := ListRequests(ctx, ops, envID, RequestOpen)
	if err != nil {
		return nil, err
	}
	for _, r := range list {
		if r.ChangesetID == changesetID {
			return r, nil
		}
	}
	return nil, nil
}

func decodeRequest(rec *store.Record) (*ChangeRequest, error) {
	var r ChangeRequest
	if err := json.Unmarshal(rec.Data, &r); err != nil {
		return nil, err
	}
	return &r, nil
}
