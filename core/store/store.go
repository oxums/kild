// Package store is the only place Kild talks to its system database. The core
// calls operations ("append a revision if the head is still N"), never SQL.
// Engines (store/sqlite today; Postgres and MariaDB later) implement Store and
// must pass the shared suite in store/storetest.
//
// Every state-changing method writes its outbox event in the same transaction
// (see Tx.Emit and package core/events). Read README.md for a tour.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/secrets"
)

var (
	// ErrNotFound: the row does not exist (or was deleted).
	ErrNotFound = domain.ErrNotFound
	// ErrConflict: a uniqueness rule or a compare-and-swap failed. Wrapped with detail.
	ErrConflict = errors.New("conflict")
	// ErrInvalid: the input breaks a domain rule. Wrapped with detail.
	ErrInvalid = domain.ErrInvalid
)

// Page asks for one page of a list. Lists are ordered by id (creation time);
// After is the Next value of the previous page.
type Page struct {
	After string
	Limit int // 0 = store.page.default_limit; capped at store.page.max_limit
}

// List is one page of results. Next is empty on the last page.
type List[T any] struct {
	Items []T    `json:"items"`
	Next  string `json:"next,omitempty"`
}

// Commit describes a committed write transaction; AfterCommit hooks get it.
type Commit struct {
	Events      []domain.Event // logged events, with their seq
	JobsChanged bool           // a job was enqueued or became runnable
}

// Store is the database. Its Ops methods each run in their own transaction
// (reads on the reader pool, writes on the writer); Tx groups several.
type Store interface {
	Ops
	// Tx runs fn in one write transaction. Returning an error rolls back.
	// Events emitted inside reach AfterCommit hooks only after commit.
	Tx(ctx context.Context, fn func(Tx) error) error
	// Read runs fn on one consistent read snapshot (no writes allowed).
	Read(ctx context.Context, fn func(Ops) error) error
	// AfterCommit registers f to run after every committed write. f must not block.
	AfterCommit(f func(Commit))
	// ConfigStore adapts the store to config.Store (settings overrides).
	ConfigStore() config.Store
	// Sealer encrypts secrets at rest; pass the store (or the Tx) as its KeyStore.
	// Secret settings are sealed by the store itself.
	Sealer() secrets.Sealer
	Close() error
}

// Tx is a write transaction.
type Tx interface {
	Ops
	// Emit appends events to the outbox. Seq is assigned at insert.
	Emit(events ...domain.Event) error
}

// WithActor tags writes made with ctx, so their events carry who did it.
func WithActor(ctx context.Context, actorID string) context.Context {
	return context.WithValue(ctx, actorKey{}, actorID)
}

// Actor returns the id set with WithActor.
func Actor(ctx context.Context) string { s, _ := ctx.Value(actorKey{}).(string); return s }

type actorKey struct{}

// Ops is every operation. Writes emit their events; reads never write.
type Ops interface {
	// ---- data keys (secrets at rest; wrapped by the master key, see core/secrets) ----
	secrets.KeyStore

	// ---- instance ----
	GetInstance(ctx context.Context) (*domain.Instance, error) // created by migrations; never ErrNotFound
	UpdateInstance(ctx context.Context, i *domain.Instance) error

	// ---- users ----
	CreateUser(ctx context.Context, u *domain.User) error // fills ID, times; ErrConflict on a used email
	GetUser(ctx context.Context, id string) (*domain.User, error)
	GetUserByEmail(ctx context.Context, email string) (*domain.User, error) // case-insensitive
	GetUsers(ctx context.Context, ids []string) (map[string]*domain.User, error)
	ListUsers(ctx context.Context, p Page) (List[*domain.User], error)
	UpdateUser(ctx context.Context, u *domain.User) error // everything but the password
	// SetPasswordHash replaces the password if it still is was; otherwise ErrConflict: somebody changed it since.
	SetPasswordHash(ctx context.Context, userID, was, hash string) error
	DeleteUser(ctx context.Context, id string) error // cascades sessions, tokens, memberships
	CountUsers(ctx context.Context) (int, error)

	// ---- sessions ----
	CreateSession(ctx context.Context, s *domain.Session) error
	GetSessionByHash(ctx context.Context, tokenHash string) (*domain.Session, error) // ErrNotFound if expired
	TouchSession(ctx context.Context, id string, seen, expires time.Time) error      // sliding expiry; no event
	ListSessions(ctx context.Context, userID string) ([]*domain.Session, error)
	DeleteSession(ctx context.Context, id string) error
	DeleteUserSessions(ctx context.Context, userID, exceptID string) (int, error)
	PruneSessions(ctx context.Context, now time.Time) (int, error)

	// ---- tokens ----
	CreateToken(ctx context.Context, t *domain.Token) error
	GetTokenByHash(ctx context.Context, hash string) (*domain.Token, error) // ErrNotFound if revoked or expired
	ListTokens(ctx context.Context, userID string) ([]*domain.Token, error)
	TouchToken(ctx context.Context, id string, at time.Time, ip string) error // token.used on the first use only; no event after it
	RevokeToken(ctx context.Context, id string) error
	RenameToken(ctx context.Context, id, name string) error

	// ---- workspaces and memberships ----
	CreateWorkspace(ctx context.Context, w *domain.Workspace, owner string) error // owner (if set) becomes admin
	GetWorkspace(ctx context.Context, id string) (*domain.Workspace, error)
	ListWorkspaces(ctx context.Context, f WorkspaceFilter, p Page) (List[*domain.Workspace], error)
	UpdateWorkspace(ctx context.Context, w *domain.Workspace) error
	DeleteWorkspace(ctx context.Context, id string) error          // cascades projects and environments
	PutMembership(ctx context.Context, m *domain.Membership) error // insert or change role
	DeleteMembership(ctx context.Context, scope domain.MemberScope, scopeID, userID string) error
	ListMemberships(ctx context.Context, f MembershipFilter) ([]*domain.Membership, error)
	// Roles returns a user's instance, workspace and project roles in one query.
	// projectID may be empty.
	Roles(ctx context.Context, userID, workspaceID, projectID string) (domain.Roles, error)

	// ---- projects ----
	CreateProject(ctx context.Context, p *domain.Project) error
	GetProject(ctx context.Context, id string) (*domain.Project, error)
	ListProjects(ctx context.Context, f ProjectFilter, p Page) (List[*domain.Project], error)
	UpdateProject(ctx context.Context, p *domain.Project) error
	DeleteProject(ctx context.Context, id string) error
	// Layout returns canvas positions for a project (shared by its environments).
	Layout(ctx context.Context, projectID string) (map[string]domain.Position, error)
	// SetPositions upserts positions; no revision is created. Emits one
	// "layout.updated" event on the project topic.
	SetPositions(ctx context.Context, projectID string, pos map[string]domain.Position) error

	// ---- observed wire traffic (no events: callers publish wire changes) ----
	// RecordWireTraffic upserts a batch in one statement per row: last_seen
	// moves forward, bytes add up. Rows must have A < B.
	RecordWireTraffic(ctx context.Context, rows []domain.WireTraffic) error
	// WireTraffic returns the environment's pairs seen at or after since, one query.
	WireTraffic(ctx context.Context, envID string, since time.Time) ([]domain.WireTraffic, error)
	// PruneWireTraffic deletes pairs last seen before before.
	PruneWireTraffic(ctx context.Context, before time.Time) (int, error)

	// ---- egress accounting (D89, core/egress; no events) ----
	// RecordEgressUsage adds a batch of per-hour byte counts, one upsert per
	// row; rows of projects deleted since are skipped.
	RecordEgressUsage(ctx context.Context, rows []domain.EgressUsage) error
	// EgressUsage returns a project's hours at or after since, one query.
	EgressUsage(ctx context.Context, projectID string, since time.Time) ([]domain.EgressUsage, error)
	// PruneEgressUsage deletes hours before before.
	PruneEgressUsage(ctx context.Context, before time.Time) (int, error)

	// ---- environments and revisions ----
	// CreateEnvironment creates the environment and revision 1 from doc
	// (nil = empty document).
	CreateEnvironment(ctx context.Context, e *domain.Environment, doc *domain.Document) error
	GetEnvironment(ctx context.Context, id string) (*domain.Environment, error)
	ListEnvironments(ctx context.Context, projectIDs ...string) ([]*domain.Environment, error) // batch: many projects, one query
	UpdateEnvironment(ctx context.Context, e *domain.Environment) error                        // name and protection; not the head
	DeleteEnvironment(ctx context.Context, id string) error
	// GetRevision returns one revision with its document; number 0 = head.
	GetRevision(ctx context.Context, envID string, number int64) (*domain.Revision, error)
	// HeadDocuments returns the head document of several environments in one query.
	HeadDocuments(ctx context.Context, envIDs []string) (map[string]*domain.Revision, error)
	// RevisionAt returns the settings an environment had at a moment. When the
	// clock was set back, the last of those that say they are not newer.
	RevisionAt(ctx context.Context, envID string, at time.Time) (*domain.Revision, error)
	// RevisionsSince returns, newest first and with their documents, the settings
	// an environment had from a moment on until revision number: what it had at
	// that moment, and what was made after it. limit is how many at most.
	RevisionsSince(ctx context.Context, envID string, number int64, since time.Time, limit int) ([]*domain.Revision, error)
	// LastRevisionWith returns the newest settings of an environment that have a
	// resource: what it was like when it was deleted, or the head.
	LastRevisionWith(ctx context.Context, envID, resourceID string) (*domain.Revision, error)
	// ListRevisions returns history, newest first, without documents. Page.After is a revision number.
	ListRevisions(ctx context.Context, envID string, p Page) (List[*domain.Revision], error)
	// AppendRevision appends doc as revision expectHead+1 if the head is still
	// expectHead; otherwise ErrConflict. For imports, IaC apply and undo. A token
	// generation never goes back: one that would is raised, in doc too.
	AppendRevision(ctx context.Context, envID string, expectHead int64, doc *domain.Document, message string) (*domain.Revision, error)

	// ---- changesets ----
	// OpenChangeset returns the author's draft for the environment, creating
	// one on the current head if there is none. One draft per author and environment.
	OpenChangeset(ctx context.Context, envID, authorID string) (*domain.Changeset, error)
	GetChangeset(ctx context.Context, id string) (*domain.Changeset, error)
	ListChangesets(ctx context.Context, envID string, state domain.ChangesetState) ([]*domain.Changeset, error)
	// ListDrafts returns the author's open drafts in every environment.
	ListDrafts(ctx context.Context, authorID string) ([]*domain.Changeset, error)
	// DraftsIn returns everybody's open drafts in several environments, one query.
	DraftsIn(ctx context.Context, envIDs []string) ([]*domain.Changeset, error)
	// AddPatch composes p into the draft (domain.ComposePatch) and saves it.
	AddPatch(ctx context.Context, changesetID string, p domain.Patch) (*domain.Changeset, error)
	// RebaseChangeset moves the draft onto the current head when its patches
	// replay cleanly (domain.RebasePatches); on a clash it returns
	// *domain.ConflictError and leaves the draft as it was.
	RebaseChangeset(ctx context.Context, changesetID string) (*domain.Changeset, error)
	// DiscardPatch drops the draft's patch for one resource ("" = document fields).
	DiscardPatch(ctx context.Context, changesetID, resourceID string) (*domain.Changeset, error)
	SetChangesetMessage(ctx context.Context, changesetID, message string) error
	DiscardChangeset(ctx context.Context, changesetID string) error
	// DraftDocument returns the draft document (base revision + patches) and its diff from the base: what Review shows.
	DraftDocument(ctx context.Context, changesetID string) (*domain.Document, domain.DocumentDiff, error)
	// ApplyChangeset appends the draft as a new revision. If the head moved,
	// patches are replayed on it; a clash returns *domain.ConflictError.
	ApplyChangeset(ctx context.Context, changesetID string) (*domain.Revision, error)

	// ---- deployments ----
	CreateDeployment(ctx context.Context, d *domain.Deployment) error // state defaults to queued
	GetDeployment(ctx context.Context, id string) (*domain.Deployment, error)
	ListDeployments(ctx context.Context, f DeploymentFilter, p Page) (List[*domain.Deployment], error) // newest first
	// TransitionDeployment moves a deployment from → to (domain.CanTransition)
	// if it is still in from; otherwise ErrConflict. Records the transition.
	TransitionDeployment(ctx context.Context, id string, from, to domain.DeploymentState, step, message string) (*domain.Deployment, error)
	// UpdateDeploymentProgress sets step, attempt, lease and message without a state change.
	UpdateDeploymentProgress(ctx context.Context, d *domain.Deployment) error
	// SetDeploymentSnapshot replaces an unfinished deployment's snapshot: a
	// function's code, fetched while it builds (D121). Nothing else changes it.
	SetDeploymentSnapshot(ctx context.Context, id string, snapshot json.RawMessage) error
	ListDeploymentTransitions(ctx context.Context, deploymentID string) ([]*domain.DeploymentTransition, error)
	// LatestDeployments returns the newest deployment per resource of an environment, one query.
	LatestDeployments(ctx context.Context, envID string) (map[string]*domain.Deployment, error)
	// LatestDeploymentsIn is LatestDeployments for many environments (env → resource → newest), one query.
	LatestDeploymentsIn(ctx context.Context, envIDs []string) (map[string]map[string]*domain.Deployment, error)
	// ServingDeployments returns the newest active or sleeping deployment per resource of an environment, one query.
	ServingDeployments(ctx context.Context, envID string) (map[string]*domain.Deployment, error)
	// DeploymentsAt returns the deployment that each resource of an environment had
	// at a moment, one query. State is what it was then: active, sleeping, paused,
	// crashed when it had stopped running by itself, or removed when somebody had
	// stopped it for good and nothing took its place. One that was replaced since, or
	// right before, still counts as the last that ran. Behind says that a newer one
	// had been made by then and did not serve. A resource that had none is not in it.
	DeploymentsAt(ctx context.Context, envID string, at time.Time) (map[string]*domain.Deployment, error)

	// ---- component instances ----
	CreateComponentInstance(ctx context.Context, c *domain.ComponentInstance) error
	GetComponentInstance(ctx context.Context, id string) (*domain.ComponentInstance, error)
	ListComponentInstances(ctx context.Context, kind string) ([]*domain.ComponentInstance, error) // kind "" = all
	UpdateComponentInstance(ctx context.Context, c *domain.ComponentInstance) error               // not IsDefault or Kind; Component only to a replacement of the same kind
	DeleteComponentInstance(ctx context.Context, id string) error
	SetDefaultComponentInstance(ctx context.Context, kind, id string) error          // unsets the previous default
	SetComponentInstanceIcon(ctx context.Context, id string, icon domain.Icon) error // the only write of Icon: config saves never clobber it
	PutComponentGrant(ctx context.Context, g *domain.ComponentGrant) error
	DeleteComponentGrant(ctx context.Context, g *domain.ComponentGrant) error
	ListComponentGrants(ctx context.Context, instanceIDs ...string) ([]*domain.ComponentGrant, error) // batch

	// ---- events (outbox) ----
	// EventsAfter returns logged events with seq > after, oldest first,
	// optionally limited to topics. limit 0 = store.page.max_limit.
	EventsAfter(ctx context.Context, after uint64, topics []string, limit int) ([]domain.Event, error)
	// EventsBefore returns logged events of one kind on topics with seq < before
	// (0 = from the newest), newest first: the activity feed reads it.
	EventsBefore(ctx context.Context, before uint64, topics []string, kind string, limit int) ([]domain.Event, error)
	HeadSeq(ctx context.Context) (uint64, error)   // newest seq, 0 if none
	OldestSeq(ctx context.Context) (uint64, error) // oldest kept seq, 0 if none
	// PruneEvents deletes events older than before, but always keeps the newest keep events.
	PruneEvents(ctx context.Context, before time.Time, keep int) (int, error)

	// ---- jobs ----
	// EnqueueJob inserts a job. With a UniqueKey that an unfinished job
	// already holds, it returns that job and inserted=false.
	EnqueueJob(ctx context.Context, j *domain.Job) (job *domain.Job, inserted bool, err error)
	GetJob(ctx context.Context, id string) (*domain.Job, error)
	ListJobs(ctx context.Context, f JobFilter, p Page) (List[*domain.Job], error)
	// ClaimJobs leases up to n runnable jobs of the given kinds to owner until
	// now+lease. Runnable: pending with run_at ≤ now, or running with an
	// expired lease (crash recovery). Expired jobs out of attempts fail instead.
	ClaimJobs(ctx context.Context, owner string, kinds []string, n int, now time.Time, lease time.Duration) ([]*domain.Job, error)
	// ExtendJobLease renews a lease the owner still holds; ErrConflict if lost.
	// Returns whether cancellation was requested.
	ExtendJobLease(ctx context.Context, id, owner string, until time.Time) (cancelRequested bool, err error)
	// FinishJob records the outcome of an attempt the owner still holds:
	// succeeded, failed, cancelled, or pending again at retryAt.
	FinishJob(ctx context.Context, id, owner string, state domain.JobState, retryAt time.Time, errMsg string) error
	// CancelJob cancels a pending job, or asks a running one to stop.
	CancelJob(ctx context.Context, id string) (*domain.Job, error)
	// RetryJob makes a finished or pending job run now with fresh attempts.
	RetryJob(ctx context.Context, id string) (*domain.Job, error)
	// NextJobRunAt is the earliest run_at among pending jobs (nil = none); runners sleep until it.
	NextJobRunAt(ctx context.Context, kinds []string) (*time.Time, error)
	PruneJobs(ctx context.Context, finishedBefore time.Time) (int, error)

	// ---- config overrides (see ConfigStore for the config.Store adapter) ----
	ListOverrides(ctx context.Context, refs []config.Ref) ([]config.Override, error) // whole chain, one query
	SetOverride(ctx context.Context, o config.Override) error
	DeleteOverride(ctx context.Context, ref config.Ref, key string) error

	// ---- Idempotency-Key answers (no events) ----
	// ClaimIdempotencyKey atomically inserts claim (Owner, Key, Fingerprint,
	// CreatedAt, ExpiresAt = the running lease) as running. A row whose
	// ExpiresAt ≤ claim.CreatedAt (an old answer or an abandoned run) is taken
	// over. Otherwise it returns the live row and claimed=false.
	ClaimIdempotencyKey(ctx context.Context, claim *IdempotencyKey) (existing *IdempotencyKey, claimed bool, err error)
	// FinishIdempotencyKey stores the answer (Status, Header, Body, ExpiresAt) on
	// the running row made by claim (same CreatedAt); ErrConflict if it was taken over.
	FinishIdempotencyKey(ctx context.Context, claim *IdempotencyKey) error
	// ReleaseIdempotencyKey deletes the running row made by claim, so the request may run again.
	ReleaseIdempotencyKey(ctx context.Context, claim *IdempotencyKey) error
	PruneIdempotencyKeys(ctx context.Context, now time.Time) (int, error) // deletes rows with ExpiresAt ≤ now

	// ---- tokens, P2 (api agent): rotation grace and federated-token cleanup ----
	ExpireToken(ctx context.Context, id string, at time.Time) error // moves the expiry (only ever earlier); no-op past revocation
	// PruneTokens deletes tokens of the given types that expired or were revoked before the time.
	PruneTokens(ctx context.Context, types []domain.TokenType, before time.Time) (int, error)

	// ---- records (P2, api agent): JSON objects owned by one feature package ----
	// Webhook endpoints and deliveries, notification channels and inbox
	// entries, token trust rules. Callers seal secret fields before Put.
	PutRecord(ctx context.Context, r *Record) error // insert or replace by (Kind, ID); fills ID (when empty, with prefix Kind's last segment) and times
	GetRecord(ctx context.Context, kind, id string) (*Record, error)
	ListRecords(ctx context.Context, f RecordFilter, p Page) (List[*Record], error)
	DeleteRecord(ctx context.Context, kind, id string) error
	// PruneRecords deletes records of kind created before the time.
	PruneRecords(ctx context.Context, kind string, before time.Time) (int, error)

	// ---- backups (P2, backup agent; types in backups.go) ----
	// Destinations emit backup_destination.created/updated/deleted on the
	// instance topic (sealed config values shown as "set").
	CreateBackupDestination(ctx context.Context, d *BackupDestination) error // fills ID and times; ErrConflict on a used name; IsDefault unsets the previous default
	GetBackupDestination(ctx context.Context, id string) (*BackupDestination, error)
	ListBackupDestinations(ctx context.Context) ([]*BackupDestination, error) // by name
	UpdateBackupDestination(ctx context.Context, d *BackupDestination) error  // name, config, default
	DeleteBackupDestination(ctx context.Context, id string) error             // ErrConflict while backups use it
	// BackupUsage sums stored bytes and counts succeeded backups per destination, one query.
	BackupUsage(ctx context.Context) (map[string]BackupUsage, error)
	// Policies emit backup_policy.updated on env.<id> (the row; deleted = inherited again).
	PutBackupPolicy(ctx context.Context, p *BackupPolicy) error // insert or replace
	GetBackupPolicy(ctx context.Context, envID, resourceID string) (*BackupPolicy, error)
	ListBackupPolicies(ctx context.Context, envIDs ...string) ([]*BackupPolicy, error) // none = every environment; one query
	DeleteBackupPolicy(ctx context.Context, envID, resourceID string) error
	// Backups emit backup.created/updated/deleted on env.<id>.
	CreateBackup(ctx context.Context, b *Backup) error // fills ID (when empty) and times
	GetBackup(ctx context.Context, id string) (*Backup, error)
	GetBackups(ctx context.Context, ids []string) (map[string]*Backup, error)
	ListBackups(ctx context.Context, f BackupFilter, p Page) (List[*Backup], error) // newest first
	UpdateBackup(ctx context.Context, b *Backup) error                              // every field; fills UpdatedAt and DurationMs
	DeleteBackup(ctx context.Context, id string) error
	// Restores emit restore.created/updated on env.<target id>.
	CreateRestore(ctx context.Context, r *Restore) error
	GetRestore(ctx context.Context, id string) (*Restore, error)
	ListRestores(ctx context.Context, f RestoreFilter, p Page) (List[*Restore], error) // newest first
	UpdateRestore(ctx context.Context, r *Restore) error

	// ---- table-backed queue (P3, functions agent; types in queue.go, used through core/queue) ----
	// No events: callers publish what people watch (message volume is high).
	SendQueueMessages(ctx context.Context, msgs []*QueueMessage) error // fills ID, state ready, times; VisibleAt zero = now
	// ReceiveQueueMessages leases up to n visible messages of queue (ready, or
	// inflight with an expired lease) under receipt until at+visibility, oldest
	// first, counting an attempt. An expired lease out of attempts goes dead instead.
	ReceiveQueueMessages(ctx context.Context, queue, receipt string, n int, at time.Time, visibility time.Duration) ([]*QueueMessage, error)
	AckQueueMessage(ctx context.Context, id, receipt string) error // deletes it; ErrConflict when the lease was lost
	// NackQueueMessage makes a leased message ready again at retryAt, or dead
	// when it is out of attempts. ErrConflict when the lease was lost.
	NackQueueMessage(ctx context.Context, id, receipt string, retryAt time.Time, errMsg string) error
	// ExtendQueueMessages moves the end of a lease; returns how many of ids receipt still holds.
	ExtendQueueMessages(ctx context.Context, ids []string, receipt string, until time.Time) (int, error)
	ListQueueMessages(ctx context.Context, queue, state string, p Page) (List[*QueueMessage], error) // state "" = all; oldest first
	// QueueStats counts by state the queues whose name starts with prefix, one query.
	QueueStats(ctx context.Context, prefix string, at time.Time) ([]QueueStats, error)
	// RedriveQueueMessages moves dead messages (ids; none = all of queue) back to ready with fresh attempts.
	RedriveQueueMessages(ctx context.Context, queue string, ids []string) (int, error)
	PurgeQueueMessages(ctx context.Context, queue, state string) (int, error) // state "" = every message

	// ---- placement (P4, D356; types in placement.go) ----
	// No events: core/placement publishes what people watch. Every change is a
	// compare-and-swap: was is the generation it was decided on, 0 for a row
	// that is not there yet; ErrConflict when it is another one by now.
	Placements(ctx context.Context) ([]Placement, error) // all of them, one query
	PutPlacement(ctx context.Context, p *Placement, was uint64) error
	DeletePlacements(ctx context.Context, workloads ...string) error
	VolumeLeases(ctx context.Context) ([]VolumeLease, error) // all of them, one query
	PutVolumeLease(ctx context.Context, l *VolumeLease, was uint64) error
	DeleteVolumeLease(ctx context.Context, volume string, was uint64) error // the volume was deleted
}

// IdempotencyKey is one Idempotency-Key: a request still running, or its stored answer.
type IdempotencyKey struct {
	Owner       string // user id
	Key         string
	Fingerprint string // hash of method, URI and body
	Done        bool
	Status      int
	Header      map[string][]string
	Body        []byte
	CreatedAt   time.Time
	ExpiresAt   time.Time // running: end of the lease; done: end of the TTL
}

// ---- filters ----

// Record is one JSON object kept for a feature package (see Ops.PutRecord).
type Record struct {
	Kind      string          `json:"kind"`              // e.g. "webhook", "webhook.delivery", "notify.channel"
	ID        string          `json:"id"`                // unique per kind
	Scope     string          `json:"scope,omitempty"`   // what it belongs to: "project", "user", "webhook", "instance"
	ScopeID   string          `json:"scopeId,omitempty"` // the owner's id
	Data      json.RawMessage `json:"data"`
	CreatedAt time.Time       `json:"createdAt"`
	UpdatedAt time.Time       `json:"updatedAt"`
}

// RecordFilter selects records of one kind. Empty fields match everything.
type RecordFilter struct {
	Kind     string // required
	Scope    string
	ScopeIDs []string
	Newest   bool // newest first (Page.After is then the last id seen, going back)
}

type WorkspaceFilter struct {
	UserID string // only workspaces this user is a member of
}

type MembershipFilter struct {
	Scope   domain.MemberScope // with ScopeID: members of one workspace or project
	ScopeID string
	UserID  string // or: everything one user belongs to
}

type ProjectFilter struct {
	WorkspaceID string
	// UserID limits to projects the user can see: member of the workspace or
	// of the project itself.
	UserID string
}

type DeploymentFilter struct {
	IDs           []string // these, in one query
	EnvironmentID string
	ResourceID    string
	States        []domain.DeploymentState
	Unfinished    bool // not terminal: what the pipeline resumes after a restart
	Latest        bool // only each resource's newest deployment (then filtered by the rest)
	Rollbacks     bool // only those that deploy an older version again
}

type JobFilter struct {
	Kinds  []string
	States []domain.JobState
}

// ---- event helpers shared by engines ----

// NewEvent builds an event whose payload is v as JSON.
func NewEvent(ctx context.Context, topic, kind, subjectID string, v any) domain.Event {
	var raw json.RawMessage
	if v != nil {
		raw, _ = json.Marshal(v)
	}
	return domain.Event{Topic: topic, Kind: kind, SubjectID: subjectID, ActorID: Actor(ctx), Time: time.Now().UTC(), Payload: raw}
}

// ---- page size settings, shared by every engine ----

var (
	setPageDefault = config.NewInt("store.page.default_limit", 50,
		config.Desc("Default page size", "Items per page when a list request names no limit."),
		config.Range(1, 10_000), config.IsAdvanced())
	setPageMax = config.NewInt("store.page.max_limit", 500,
		config.Desc("Maximum page size", "The largest page a list request may ask for."),
		config.Range(1, 100_000), config.IsAdvanced())
)

// Limit resolves a Page's limit against the page settings.
func Limit(cfg *config.Resolver, p Page) int {
	if p.Limit <= 0 {
		return setPageDefault.Get(cfg, config.Instance)
	}
	return min(p.Limit, setPageMax.Get(cfg, config.Instance))
}
