package domain

import (
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// DeploymentState follows the state machine in docs/03-architecture.md.
type DeploymentState string

const (
	DeployQueued    DeploymentState = "queued"
	DeployWaiting   DeploymentState = "waiting"
	DeployBuilding  DeploymentState = "building"
	DeployDeploying DeploymentState = "deploying"
	DeployActive    DeploymentState = "active"
	DeploySleeping  DeploymentState = "sleeping"
	DeployPaused    DeploymentState = "paused" // stopped by hand until resumed; never wakes on a request (D128)
	DeployDraining  DeploymentState = "draining"
	DeployRemoved   DeploymentState = "removed"
	DeployFailed    DeploymentState = "failed"
	DeployCrashed   DeploymentState = "crashed"
	DeploySkipped   DeploymentState = "skipped"
	DeployCancelled DeploymentState = "cancelled"
)

// Terminal reports whether no transition leaves s.
func (s DeploymentState) Terminal() bool {
	switch s {
	case DeployRemoved, DeployFailed, DeployCrashed, DeploySkipped, DeployCancelled:
		return true
	}
	return false
}

// An active deployment whose app takes no connections says so first in its
// message (core/deploy/listen.go).
const (
	SaysStarting = "Starting: "
	SaysSilent   = "Not answering: "
)

// ListenWord is the state of such a deployment in a word: "starting" or
// "not answering"; "" for any other.
func ListenWord(state DeploymentState, msg string) string {
	switch {
	case state != DeployActive:
	case strings.HasPrefix(msg, SaysStarting):
		return "starting"
	case strings.HasPrefix(msg, SaysSilent):
		return "not answering"
	}
	return ""
}

var (
	pipeline = []DeploymentState{DeployQueued, DeployWaiting, DeployBuilding, DeployDeploying, DeployActive}
	abort    = []DeploymentState{DeployFailed, DeployCrashed, DeploySkipped, DeployCancelled}
)

// CanTransition reports whether from → to is allowed. The pipeline
// Queued → Waiting → Building → Deploying → Active may skip steps forward (an
// image deploy has no build, most deploys have no gate); any non-terminal
// state before Draining may end in Failed, Crashed, Skipped or Cancelled.
// Paused (D128) is entered from Active or Sleeping (Pause), or from Deploying
// (a new deploy of a paused service builds but does not start); it leaves to
// Active (Resume), Draining or Removed (replaced or deleted).
func CanTransition(from, to DeploymentState) bool {
	if from.Terminal() || from == to {
		return false
	}
	fi, ti := slices.Index(pipeline, from), slices.Index(pipeline, to)
	switch {
	case fi >= 0 && ti > fi:
		return true
	case slices.Contains(abort, to):
		return from != DeployDraining || to == DeployFailed
	case to == DeployPaused:
		return from == DeployActive || from == DeploySleeping || from == DeployDeploying
	case from == DeployActive:
		return to == DeploySleeping || to == DeployDraining
	case from == DeploySleeping:
		return to == DeployActive || to == DeployDraining || to == DeployRemoved
	case from == DeployPaused:
		return to == DeployActive || to == DeployDraining || to == DeployRemoved
	case from == DeployDraining:
		return to == DeployRemoved
	}
	return false
}

// Deployment is an immutable snapshot of what to run plus mutable progress
// fields (state, step, attempt, lease) that make the pipeline resumable after
// a restart.
type Deployment struct {
	ID            string          `json:"id"`
	EnvironmentID string          `json:"environmentId"`
	ResourceID    string          `json:"resourceId"`
	Revision      int64           `json:"revision"` // the document revision it came from
	State         DeploymentState `json:"state"`
	Step          string          `json:"step,omitempty"` // current idempotent step within the state
	Attempt       int             `json:"attempt"`
	LeaseOwner    string          `json:"leaseOwner,omitempty"`
	LeaseUntil    *time.Time      `json:"leaseUntil,omitempty"`
	Snapshot      json.RawMessage `json:"snapshot,omitempty"` // resolved spec, variables by reference, bindings
	ImageDigest   string          `json:"imageDigest,omitempty"`
	Message       string          `json:"message,omitempty"` // latest human-readable status
	TriggeredBy   string          `json:"triggeredBy,omitempty"`
	RollbackOf    string          `json:"rollbackOf,omitempty"` // the deployment whose snapshot this reuses
	CreatedAt     time.Time       `json:"createdAt"`
	UpdatedAt     time.Time       `json:"updatedAt"`
	FinishedAt    *time.Time      `json:"finishedAt,omitempty"`

	// Derived on read from the stored transitions, nil in change events. The two
	// of the build (entering and leaving Building) are nil for image deployments.
	BuildStartedAt  *time.Time `json:"buildStartedAt,omitempty"`
	BuildFinishedAt *time.Time `json:"buildFinishedAt,omitempty"`
	// DeployStartedAt is when it began to start, after its queue, gates and
	// build. Until then what ran before it went on.
	DeployStartedAt *time.Time `json:"deployStartedAt,omitempty"`

	// Behind is set by Store.DeploymentsAt alone: a newer one had been made by
	// then and did not serve, so the settings may be ahead of what ran.
	Behind bool `json:"-"`
}

// DeploymentChange is what a deployment's change events carry.
type DeploymentChange struct {
	Deployment
	From    DeploymentState `json:"from,omitempty"`    // deployment.state: the state it left
	ActorID string          `json:"actorId,omitempty"` // who moved it; "system" or empty: Kild did
}

// ByHand reports whether a person asked for the change.
func (c *DeploymentChange) ByHand() bool { return c.ActorID != "" && c.ActorID != "system" }

// DeploymentTransition is one stored state change, for the deployment page.
type DeploymentTransition struct {
	DeploymentID string          `json:"deploymentId"`
	From         DeploymentState `json:"from"`
	To           DeploymentState `json:"to"`
	Step         string          `json:"step,omitempty"`
	Message      string          `json:"message,omitempty"`
	ActorID      string          `json:"actorId,omitempty"`
	At           time.Time       `json:"at"`
}
