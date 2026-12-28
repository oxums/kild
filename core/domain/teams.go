package domain

import (
	"encoding/json"
	"time"
)

// Types for teams (invites), single sign-on and the audit log
// (docs/11-platform-core.md "Authentication", "Permissions"; core/teams,
// core/sso, core/audit). Stored by engines that implement those packages'
// Store interfaces.

const (
	PrefixInvite      = "inv"
	PrefixSSOProvider = "sso"
	PrefixAudit       = "aud"
)

// TokenInvite is the <type> of an invite link's secret.
const TokenInvite TokenType = "inv"

// TopicAudit carries audit.recorded events; instance admins only.
const TopicAudit = "audit"

// TopicNodes carries node.changed events (core/nodes); instance admins only.
const TopicNodes = "nodes"

// Invite is a single-use, expiring link that makes its redeemer a member
// with a role. Only the secret's hash is stored.
type Invite struct {
	ID            string        `json:"id"`
	Email         string        `json:"email,omitempty" doc:"When set, only this address may redeem it."`
	InstanceRole  InstanceRole  `json:"instanceRole" doc:"Role on the instance for a new account: user or admin."`
	WorkspaceID   string        `json:"workspaceId,omitempty"`
	WorkspaceRole WorkspaceRole `json:"workspaceRole,omitempty"`
	ProjectID     string        `json:"projectId,omitempty"`
	ProjectRole   ProjectRole   `json:"projectRole,omitempty"`
	Note          string        `json:"note,omitempty"`
	TokenHash     string        `json:"-"`
	Hint          string        `json:"hint"`
	CreatedBy     string        `json:"createdBy"`
	CreatedAt     time.Time     `json:"createdAt"`
	ExpiresAt     time.Time     `json:"expiresAt"`
	AcceptedAt    *time.Time    `json:"acceptedAt,omitempty"`
	AcceptedBy    string        `json:"acceptedBy,omitempty"`
	RevokedAt     *time.Time    `json:"revokedAt,omitempty"`
}

// InviteState is derived: pending, accepted, revoked or expired.
func (i *Invite) State(now time.Time) string {
	switch {
	case i.AcceptedAt != nil:
		return "accepted"
	case i.RevokedAt != nil:
		return "revoked"
	case !now.Before(i.ExpiresAt):
		return "expired"
	}
	return "pending"
}

// InviteFilter narrows core/teams' ListInvites.
type InviteFilter struct {
	WorkspaceID string
	Instance    bool // only invites without a workspace (with WorkspaceID "")
	All         bool // every invite (instance admins)
	Limit       int
}

// SSOKind is the protocol of a provider.
type SSOKind string

const (
	SSOOIDC   SSOKind = "oidc"   // any OpenID Connect provider with discovery
	SSOGitHub SSOKind = "github" // GitHub OAuth (GitHub is not an OIDC provider for user sign-in)
)

// GroupMapping gives the members of an identity-provider group a role.
// Scope instance: Role is admin or user. Scope workspace: a WorkspaceRole on WorkspaceID.
type GroupMapping struct {
	Group       string `json:"group" minLength:"1" doc:"Group name as the provider sends it (OIDC groups claim; GitHub \"org\" or \"org/team-slug\")."`
	Scope       string `json:"scope" enum:"instance,workspace"`
	WorkspaceID string `json:"workspaceId,omitempty"`
	Role        string `json:"role" doc:"instance: admin or user. workspace: admin, member, deployer or viewer."`
}

// SSOProvider is one configured identity provider. The client secret is
// sealed at rest and never returned.
type SSOProvider struct {
	ID           string  `json:"id"`
	Kind         SSOKind `json:"kind"`
	Name         string  `json:"name"`
	Issuer       string  `json:"issuer,omitempty" doc:"OIDC: the issuer URL; discovery is read from <issuer>/.well-known/openid-configuration."`
	ClientID     string  `json:"clientId,omitempty" doc:"OIDC only; GitHub uses the App's."`
	ClientSecret string  `json:"-"` // sealed; OIDC only
	// SourceInstanceID: GitHub sign-in uses this g/github instance's App
	// (client id and secret), so one GitHub App serves repositories and sign-in.
	SourceInstanceID string         `json:"sourceInstanceId,omitempty"`
	Scopes           []string       `json:"scopes,omitempty"`
	GroupsClaim      string         `json:"groupsClaim,omitempty" doc:"OIDC claim holding group names (default groups)."`
	Mappings         []GroupMapping `json:"mappings"`
	SyncRemove       bool           `json:"syncRemove" doc:"Remove mapped roles a user no longer has a group for, at each sign-in."`
	AllowedDomains   []string       `json:"allowedDomains,omitempty" doc:"Only these email domains may sign in (empty: any)."`
	AutoCreate       bool           `json:"autoCreate" doc:"Create an account on first sign-in (just-in-time). Off: only existing or invited people."`
	Enabled          bool           `json:"enabled"`
	CreatedAt        time.Time      `json:"createdAt"`
	UpdatedAt        time.Time      `json:"updatedAt"`
}

// SSOIdentity links a provider's subject to a user.
type SSOIdentity struct {
	ProviderID  string    `json:"providerId"`
	Subject     string    `json:"subject"`
	UserID      string    `json:"userId"`
	Email       string    `json:"email"`
	Login       string    `json:"login,omitempty" doc:"The provider's user name (GitHub login)."`
	CreatedAt   time.Time `json:"createdAt"`
	LastLoginAt time.Time `json:"lastLoginAt"`
	// GitHub user-to-server tokens, sealed; empty for OIDC. Read them through
	// sso.Service.GitHubUserToken, which refreshes an expired one.
	AccessToken    string     `json:"-"`
	RefreshToken   string     `json:"-"`
	TokenExpiresAt *time.Time `json:"-"`
	HasToken       bool       `json:"hasToken" doc:"Kild can act on GitHub as this person (repository picker)."`
}

// SSOPolicy is the instance's sign-in policy.
type SSOPolicy struct {
	SSOOnly   bool      `json:"ssoOnly" doc:"Password sign-in is refused, except the owner's break-glass sign-in."`
	UpdatedBy string    `json:"updatedBy,omitempty"`
	UpdatedAt time.Time `json:"updatedAt,omitzero"`
}

// AuditEntry is one append-only record of a security-relevant or dangerous
// action. Hash chains entries (sha256 of the previous hash and this entry), so
// an edited or deleted row breaks verification.
type AuditEntry struct {
	ID          string          `json:"id"`
	Seq         int64           `json:"seq"`
	Time        time.Time       `json:"time"`
	ActorID     string          `json:"actorId,omitempty" doc:"User id, or empty for the system."`
	ActorKind   string          `json:"actorKind" doc:"user, token, main (somebody who came through the main instance, or a token made in such a session) or system."`
	ActorName   string          `json:"actorName,omitempty" doc:"Email at the time, so the record survives the user's deletion."`
	TokenID     string          `json:"tokenId,omitempty"`
	IP          string          `json:"ip,omitempty"`
	UserAgent   string          `json:"userAgent,omitempty"`
	Action      string          `json:"action" doc:"Dotted, past tense: member.removed, sso.only_enabled, volume.deleted."`
	TargetKind  string          `json:"targetKind,omitempty"`
	TargetID    string          `json:"targetId,omitempty"`
	TargetName  string          `json:"targetName,omitempty"`
	WorkspaceID string          `json:"workspaceId,omitempty"`
	ProjectID   string          `json:"projectId,omitempty"`
	Before      json.RawMessage `json:"before,omitempty"`
	After       json.RawMessage `json:"after,omitempty"`
	Meta        json.RawMessage `json:"meta,omitempty"`
	PrevHash    string          `json:"prevHash"`
	Hash        string          `json:"hash"`
}
