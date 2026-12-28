// Package domain holds Kild's core types: the instance, users, workspaces,
// projects, environments and their documents, deployments, components, events
// and jobs. It has no storage or transport code; core/store persists these
// types and core/api serves them.
//
// Ids are prefixed, lowercase ULIDs ("prj_01jf…"): sortable by creation time,
// unique without coordination, and recognisable when pasted into a chat.
package domain

import (
	"crypto/rand"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"
)

// Id prefixes, one per entity.
const (
	PrefixUser        = "usr"
	PrefixSession     = "ses"
	PrefixToken       = "tok"
	PrefixWorkspace   = "ws"
	PrefixProject     = "prj"
	PrefixEnvironment = "env"
	PrefixResource    = "res"
	PrefixChangeset   = "chg"
	PrefixDeployment  = "dep"
	PrefixComponent   = "cmp"
	PrefixJob         = "job"
	PrefixInstance    = "ins"
	PrefixVolumeGroup = "vgr"
)

var (
	idMu      sync.Mutex
	idEntropy = ulid.Monotonic(rand.Reader, 0) // monotonic: ids made in the same ms still sort in order
)

// NewID returns a new id with the given prefix, e.g. NewID(PrefixProject).
func NewID(prefix string) string {
	idMu.Lock()
	id := ulid.MustNew(ulid.Timestamp(time.Now()), idEntropy)
	idMu.Unlock()
	return prefix + "_" + strings.ToLower(id.String())
}

// IDTime returns the creation time encoded in an id made by NewID.
func IDTime(id string) (time.Time, bool) {
	_, raw, ok := strings.Cut(id, "_")
	if !ok {
		return time.Time{}, false
	}
	u, err := ulid.ParseStrict(strings.ToUpper(raw))
	if err != nil {
		return time.Time{}, false
	}
	return ulid.Time(u.Time()), true
}

// ---- roles ----

type InstanceRole string

const (
	InstanceOwner InstanceRole = "owner"
	InstanceAdmin InstanceRole = "admin"
	InstanceUser  InstanceRole = "user"
)

type WorkspaceRole string

const (
	WorkspaceAdmin    WorkspaceRole = "admin"
	WorkspaceMember   WorkspaceRole = "member"
	WorkspaceDeployer WorkspaceRole = "deployer"
	WorkspaceViewer   WorkspaceRole = "viewer"
)

type ProjectRole string

const (
	ProjectOwner    ProjectRole = "owner"
	ProjectEditor   ProjectRole = "editor"
	ProjectDeployer ProjectRole = "deployer"
	ProjectViewer   ProjectRole = "viewer"
)

func (r InstanceRole) Valid() bool {
	return r == InstanceOwner || r == InstanceAdmin || r == InstanceUser
}
func (r WorkspaceRole) Valid() bool {
	return r == WorkspaceAdmin || r == WorkspaceMember || r == WorkspaceDeployer || r == WorkspaceViewer
}
func (r ProjectRole) Valid() bool {
	return r == ProjectOwner || r == ProjectEditor || r == ProjectDeployer || r == ProjectViewer
}

// ---- instance and people ----

// Instance is the single row describing this Kild installation.
type Instance struct {
	ID                 string     `json:"id"`
	Name               string     `json:"name"`
	SetupTokenHash     string     `json:"-"` // one-time setup link; cleared once used
	SetupCompletedAt   *time.Time `json:"setupCompletedAt,omitempty"`
	RecoveryKeySavedAt *time.Time `json:"recoveryKeySavedAt,omitempty"` // the owner confirmed saving the master key's recovery copy
	RegistrationOpen   bool       `json:"registrationOpen"`
	CreatedAt          time.Time  `json:"createdAt"`
	UpdatedAt          time.Time  `json:"updatedAt"`
}

type User struct {
	ID                  string       `json:"id"`
	Email               string       `json:"email"` // stored lowercased; unique
	Name                string       `json:"name"`
	AvatarURL           string       `json:"avatarUrl,omitempty"`
	PasswordHash        string       `json:"-"` // Argon2id PHC string; empty for SSO-only users
	Role                InstanceRole `json:"role"`
	PersonalWorkspaceID string       `json:"personalWorkspaceId,omitempty"`
	DisabledAt          *time.Time   `json:"disabledAt,omitempty"`
	LastSeenAt          *time.Time   `json:"lastSeenAt,omitempty"`
	CreatedAt           time.Time    `json:"createdAt"`
	UpdatedAt           time.Time    `json:"updatedAt"`
}

// Session is a server-side browser session. The cookie holds the secret; only
// its hash is stored, so a database leak does not leak sessions.
type Session struct {
	ID         string    `json:"id"`
	UserID     string    `json:"userId"`
	TokenHash  string    `json:"-"`
	IP         string    `json:"ip,omitempty"`
	UserAgent  string    `json:"userAgent,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
	LastSeenAt time.Time `json:"lastSeenAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
	// Provider is the sign-in provider it came through, "" for a password.
	Provider string `json:"provider,omitempty" doc:"The sign-in provider this browser came through; main is the main instance."`
}

// SSOMain is the id of the one sign-in provider that is another Kild: the main instance, which the
// admins here chose (core/sso/main.go, D388). It is a primary key, so there is one at most. Every rule
// that treats it differently asks for this id.
const SSOMain = "main"

// Token is an API token. See token.go for the format.
type Token struct {
	ID            string     `json:"id"`
	Type          TokenType  `json:"type"`
	Name          string     `json:"name"`
	UserID        string     `json:"userId"`                  // owner
	EnvironmentID string     `json:"environmentId,omitempty"` // project tokens are bound to one environment
	Scopes        []string   `json:"scopes,omitempty"`        // empty = everything the owner may do
	Hash          string     `json:"-"`                       // HashSecret of the full token
	Hint          string     `json:"hint"`                    // last characters, for lists
	CreatedAt     time.Time  `json:"createdAt"`
	ExpiresAt     time.Time  `json:"expiresAt"` // mandatory
	LastUsedAt    *time.Time `json:"lastUsedAt,omitempty"`
	LastUsedIP    string     `json:"lastUsedIp,omitempty"`
	RevokedAt     *time.Time `json:"revokedAt,omitempty"`
	// P2 (api agent):
	ProjectID string `json:"projectId,omitempty"` // project tokens without an environment reach every environment of this project
	TrustID   string `json:"trustId,omitempty"`   // federated tokens: the trust rule that issued it
	Subject   string `json:"subject,omitempty"`   // federated tokens: the OIDC subject it was exchanged for
	// CLI browser sign-in (D178): Source "cli" marks tokens minted for `kild link`; Device says where.
	// Source "peer" marks tokens another Kild's Instances page got (D377); core/auth confines them to a few routes.
	Source string       `json:"source,omitempty" enum:"cli,peer"`
	Device *TokenDevice `json:"device,omitempty"`
}

// SourcePeer is Token.Source of a token made for another Kild (core/tokens, core/peers).
const SourcePeer = "peer"

// TokenDevice is where a CLI token was linked from (core/tokens device grant).
type TokenDevice struct {
	Client   string `json:"client" doc:"The client's name, e.g. kild CLI."`
	Hostname string `json:"hostname"`
	OS       string `json:"os" doc:"GOOS: linux, windows, darwin."`
	Arch     string `json:"arch" doc:"GOARCH: amd64, arm64, riscv64."`
	Version  string `json:"version" doc:"The client's version."`
	IP       string `json:"ip" doc:"The address that started the sign-in."`
	Origin   string `json:"origin,omitempty" doc:"Of a peer: the address of the Kild whose Instances page uses the token."`
	// Since is kept through renewals: it is how they are found when one is revoked, and those of a peer end peers.token.max_age after it.
	Since time.Time `json:"since,omitzero" doc:"When the person signed in. Renewals keep it."`
	// Via is SSOMain when the session that made it, or the token that did, came through the main instance.
	// It stays through renewals, so that cutting the main instance off finds the token.
	Via string `json:"via,omitempty" doc:"main: made in a session that came through the main instance."`
}

// ThroughMain reports whether t was made in a session that came through the main instance.
func (t *Token) ThroughMain() bool { return t.Device != nil && t.Device.Via == SSOMain }

// ---- tenancy ----

type Workspace struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Slug      string    `json:"slug"` // unique
	Personal  bool      `json:"personal"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// MemberScope says what a Membership grants a role on.
type MemberScope string

const (
	MemberOfWorkspace MemberScope = "workspace"
	MemberOfProject   MemberScope = "project"
)

// Membership gives a user a role on a workspace or a project. A project role
// overrides the workspace role. Role holds a WorkspaceRole or a ProjectRole.
type Membership struct {
	Scope     MemberScope `json:"scope"`
	ScopeID   string      `json:"scopeId"`
	UserID    string      `json:"userId"`
	Role      string      `json:"role"`
	CreatedAt time.Time   `json:"createdAt"`
}

// ValidRole reports whether Role is valid for Scope.
func (m Membership) ValidRole() bool {
	switch m.Scope {
	case MemberOfWorkspace:
		return WorkspaceRole(m.Role).Valid()
	case MemberOfProject:
		return ProjectRole(m.Role).Valid()
	}
	return false
}

// Roles is everything can() needs about one user, read in one query.
type Roles struct {
	Instance  InstanceRole  `json:"instance"`
	Workspace WorkspaceRole `json:"workspace,omitempty"` // empty: not a member
	Project   ProjectRole   `json:"project,omitempty"`   // empty: no project override
}

type Project struct {
	ID          string    `json:"id"`
	WorkspaceID string    `json:"workspaceId"`
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	Icon        Icon      `json:"icon"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// Protection lists who may act on a protected environment.
type Protection struct {
	Roles           []string `json:"roles,omitempty"` // workspace or project roles
	Users           []string `json:"users,omitempty"`
	RequireApproval bool     `json:"requireApproval,omitempty"`
}

type Environment struct {
	ID           string      `json:"id"`
	ProjectID    string      `json:"projectId"`
	Name         string      `json:"name"` // unique within the project
	Protected    bool        `json:"protected"`
	Protection   *Protection `json:"protection,omitempty"`
	HeadRevision int64       `json:"headRevision"`
	CreatedAt    time.Time   `json:"createdAt"`
	UpdatedAt    time.Time   `json:"updatedAt"`
}

// Position is a resource's place on the canvas. Positions are per project, not
// per revision (see core/store/README.md), so dragging never creates a revision.
type Position struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// WireTraffic is observed traffic between two resources of an environment
// (D42: a wire also exists while two services talk). A < B; bytes are totals
// since the row was created.
type WireTraffic struct {
	EnvironmentID string    `json:"environmentId"`
	A             string    `json:"a"`
	B             string    `json:"b"`
	LastSeen      time.Time `json:"lastSeen"`
	BytesAToB     uint64    `json:"bytesAToB"`
	BytesBToA     uint64    `json:"bytesBToA"`
}

// EgressUsage is the traffic one service sent to and received from outside
// its environment network during one hour (D89, core/egress).
type EgressUsage struct {
	ProjectID     string    `json:"projectId"`
	EnvironmentID string    `json:"environmentId"`
	ResourceID    string    `json:"resourceId"`
	Hour          time.Time `json:"hour" doc:"Start of the hour, UTC."`
	TxBytes       uint64    `json:"txBytes" doc:"Bytes sent out."`
	RxBytes       uint64    `json:"rxBytes" doc:"Bytes received back."`
}

// ---- revisions and changesets ----

// Revision is one entry of an environment's append-only document chain.
type Revision struct {
	EnvironmentID string    `json:"environmentId"`
	Number        int64     `json:"number"`             // 1, 2, 3…; 1 is the empty document made with the environment
	Document      *Document `json:"document,omitempty"` // omitted in history lists
	Message       string    `json:"message,omitempty"`
	AuthorID      string    `json:"authorId,omitempty"`
	ChangesetID   string    `json:"changesetId,omitempty"`
	CreatedAt     time.Time `json:"createdAt"`
}

type ChangesetState string

const (
	ChangesetDraft     ChangesetState = "draft"
	ChangesetApplied   ChangesetState = "applied"
	ChangesetDiscarded ChangesetState = "discarded"
)

// Changeset is a draft: a base revision plus per-resource patches. The draft
// document is Apply(base, Patches); applying it to the environment is a
// compare-and-swap on the head revision with replay onto a newer head.
type Changeset struct {
	ID              string         `json:"id"`
	EnvironmentID   string         `json:"environmentId"`
	BaseRevision    int64          `json:"baseRevision"`
	State           ChangesetState `json:"state"`
	Message         string         `json:"message,omitempty"`
	AuthorID        string         `json:"authorId,omitempty"`
	Patches         []Patch        `json:"patches"`
	AppliedRevision int64          `json:"appliedRevision,omitempty"`
	CreatedAt       time.Time      `json:"createdAt"`
	UpdatedAt       time.Time      `json:"updatedAt"`
}

// IaCDraft goes before the author of the draft that holds changes a tool made
// (Terraform, D376) while they wait for approval: people have one draft per
// environment, and that one is theirs.
const IaCDraft = "iac:"

// Person is the user behind a draft.
func (c *Changeset) Person() string { return strings.TrimPrefix(c.AuthorID, IaCDraft) }

// ---- components ----

// ComponentInstance is one configured copy of a component.
type ComponentInstance struct {
	ID            string          `json:"id"`
	Kind          string          `json:"kind"`      // contract kind: "c", "b", "net", "s"…
	Component     string          `json:"component"` // "c/container"
	Version       string          `json:"version,omitempty"`
	Name          string          `json:"name"`
	Icon          Icon            `json:"icon,omitzero"`    // empty: the catalog's icon
	Config        json.RawMessage `json:"config,omitempty"` // validated by the component's schema; secrets by reference
	ConfigVersion int             `json:"configVersion"`
	NodeID        string          `json:"nodeId,omitempty"` // pinned node, if any
	IsDefault     bool            `json:"isDefault"`        // at most one per kind
	Enabled       bool            `json:"enabled"`          // false: kept stopped across restarts
	CreatedAt     time.Time       `json:"createdAt"`
	UpdatedAt     time.Time       `json:"updatedAt"`
}

type GrantSubject string

const (
	GrantWorkspace GrantSubject = "workspace"
	GrantProject   GrantSubject = "project"
	GrantUser      GrantSubject = "user"
)

// ComponentGrant allows a subject to use a component instance. An instance
// with no grants is usable by everyone.
type ComponentGrant struct {
	InstanceID  string       `json:"instanceId"`
	SubjectKind GrantSubject `json:"subjectKind"`
	SubjectID   string       `json:"subjectId"`
	CreatedAt   time.Time    `json:"createdAt"`
}

// ---- events ----

// Event is one entry of the outbox. Logged events get Seq > 0 when their
// transaction commits; ephemeral events (metrics, wires) keep Seq 0 and are
// never stored.
type Event struct {
	Seq       uint64          `json:"seq"`
	Topic     string          `json:"topic"`             // see Topic* helpers and proto/kild/live/v1/live.proto
	Kind      string          `json:"kind"`              // dotted: "project.created", "deployment.state"
	SubjectID string          `json:"subjectId"`         // id of the changed thing
	ActorID   string          `json:"actorId,omitempty"` // user or token that caused it
	Time      time.Time       `json:"time"`
	Payload   json.RawMessage `json:"payload,omitempty"` // the changed object, as JSON
	Data      any             `json:"-"`                 // ephemeral typed payload (e.g. *livev1.MetricsSample); never stored
}

// Topic names, matching live.proto.
const TopicInstance = "instance"

func TopicWorkspace(id string) string    { return "workspace." + id }
func TopicProject(id string) string      { return "project." + id }
func TopicEnv(id string) string          { return "env." + id }
func TopicEnvMetrics(id string) string   { return "env." + id + ".metrics" }
func TopicEnvWires(id string) string     { return "env." + id + ".wires" }
func TopicComponent(id string) string    { return "component." + id }
func TopicUser(userID string) string     { return "user." + userID } // the hub maps a client's "user" to its own id
func TopicResourceLogs(id string) string { return "resource." + id + ".logs" }

// TopicConfig is "config.<scope>" or "config.<scope>.<id>".
func TopicConfig(scope, id string) string {
	if id == "" {
		return "config." + scope
	}
	return "config." + scope + "." + id
}

// ---- jobs ----

type JobState string

const (
	JobPending   JobState = "pending" // waiting for RunAt
	JobRunning   JobState = "running" // leased by a runner
	JobSucceeded JobState = "succeeded"
	JobFailed    JobState = "failed" // out of attempts, or failed permanently
	JobCancelled JobState = "cancelled"
)

// Finished reports whether the job will never run again.
func (s JobState) Finished() bool { return s == JobSucceeded || s == JobFailed || s == JobCancelled }

// Job is a durable unit of background work. It is enqueued in the same
// transaction as the change that created it.
type Job struct {
	ID              string          `json:"id"`
	Kind            string          `json:"kind"` // handler name: "build", "webhook.deliver"
	Args            json.RawMessage `json:"args,omitempty"`
	State           JobState        `json:"state"`
	Priority        int             `json:"priority"` // lower runs first
	RunAt           time.Time       `json:"runAt"`
	Attempt         int             `json:"attempt"` // attempts started so far
	MaxAttempts     int             `json:"maxAttempts"`
	UniqueKey       string          `json:"uniqueKey,omitempty"` // at most one unfinished job per key
	LeaseOwner      string          `json:"leaseOwner,omitempty"`
	LeaseUntil      *time.Time      `json:"leaseUntil,omitempty"`
	CancelRequested bool            `json:"cancelRequested,omitempty"`
	LastError       string          `json:"lastError,omitempty"`
	CreatedAt       time.Time       `json:"createdAt"`
	UpdatedAt       time.Time       `json:"updatedAt"`
	FinishedAt      *time.Time      `json:"finishedAt,omitempty"`
}

// Slugify turns a name into a URL-safe slug: "My Team!" → "my-team".
func Slugify(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case !dash && b.Len() > 0:
			b.WriteByte('-')
			dash = true
		}
	}
	return strings.TrimSuffix(b.String(), "-")
}
