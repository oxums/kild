package assistant

// Approvals (D158): an action the assistant may take only once a person
// clicks Approve on a card in the panel. The server holds the exact
// operation and arguments; the card's click runs them once, with the
// clicking user's own permissions, before the approval expires
// (assistant.approvals.ttl). Pattern from Railway's agent approvals ("covers
// the exact arguments, works once, and expires") and Cloudflare Agent Lee
// ("no action is taken until you select Confirm").

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/store"
)

var (
	SetApprovalTTL = config.NewDuration("assistant.approvals.ttl", 10*time.Minute, scoped, config.UnitOf("ms"), config.Range(10_000, 86_400_000), config.StepOf(10_000),
		config.GroupOf("AI"), config.Desc("Approval lifetime", "How long an approval card the assistant asks for stays valid. After that it cannot run: ask the assistant again."))
	SetApproveEverywhere = config.NewBool("assistant.approvals.everywhere", false, config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment), config.GroupOf("AI"),
		config.Desc("Ask for approval everywhere", "Restarts, redeploys, rollbacks, pause, wake, sleep, volume snapshots, function tests, changes of errors and commands the assistant runs need your approval in every environment, not only in protected (production) ones."))
)

// RecordApproval is the kind of approval records (scope user).
const RecordApproval = "assistant.approval"

// Approval states. Expired is computed: a pending approval past ExpiresAt.
const (
	ApprovalPending = "pending"
	ApprovalRunning = "running"
	ApprovalDone    = "done"
	ApprovalFailed  = "failed"
	ApprovalDenied  = "denied"
	ApprovalExpired = "expired"
)

// Approval is one action waiting for (or done after) a person's click.
type Approval struct {
	ID              string          `json:"id"`
	UserID          string          `json:"-"`
	ConversationID  string          `json:"conversationId"`
	ToolID          string          `json:"toolId" doc:"The assistant's tool call that asked for it."`
	Operation       string          `json:"operation" doc:"The API operation that runs on approval."`
	Input           json.RawMessage `json:"input" doc:"Its exact arguments."`
	Title           string          `json:"title" doc:"What runs, in a few words (Restart api)."`
	Detail          string          `json:"detail,omitempty" doc:"More about it: the command line, the deployment rolled back to, the task's prompt."`
	Reason          string          `json:"reason" doc:"Why it needs a click: production, a coding task, something without a draft, or assistant.approvals.everywhere."`
	ProjectID       string          `json:"projectId,omitempty"`
	EnvironmentID   string          `json:"environmentId,omitempty"`
	EnvironmentName string          `json:"environmentName,omitempty"`
	Production      bool            `json:"production" doc:"The environment is protected."`
	State           string          `json:"state" enum:"pending,running,done,failed,denied,expired"`
	Result          string          `json:"result,omitempty" doc:"What the operation answered."`
	IsError         bool            `json:"isError,omitempty"`
	CreatedAt       time.Time       `json:"createdAt"`
	ExpiresAt       time.Time       `json:"expiresAt"`
	ResolvedAt      *time.Time      `json:"resolvedAt,omitempty"`
	ResolvedBy      string          `json:"-"`
	Reported        bool            `json:"-"` // the model was told the outcome
}

// effective fills in Expired for a pending approval past its time.
func (a *Approval) effective(now time.Time) *Approval {
	if a.State == ApprovalPending && !now.Before(a.ExpiresAt) {
		c := *a
		c.State = ApprovalExpired
		return &c
	}
	return a
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// Propose stores a pending approval and returns it (ID, times and state set).
func (s *Service) Propose(ctx context.Context, chain config.Chain, a *Approval) (*Approval, error) {
	b := make([]byte, 10)
	_, _ = rand.Read(b)
	now := s.now()
	a.ID, a.State, a.CreatedAt, a.ExpiresAt = fmt.Sprintf("appr_%x", b), ApprovalPending, now, now.Add(SetApprovalTTL.Get(s.Config, chain))
	return a, s.putApproval(ctx, a)
}

func (s *Service) putApproval(ctx context.Context, a *Approval) error {
	data, err := json.Marshal(struct {
		*Approval
		UserID     string `json:"userId"`
		ResolvedBy string `json:"resolvedBy,omitempty"`
		Reported   bool   `json:"reported,omitempty"`
	}{a, a.UserID, a.ResolvedBy, a.Reported})
	if err != nil {
		return err
	}
	return s.Store.PutRecord(ctx, &store.Record{Kind: RecordApproval, ID: a.ID, Scope: "user", ScopeID: a.UserID, Data: data})
}

func decodeApproval(raw []byte) (*Approval, error) {
	var w struct {
		Approval
		UserID     string `json:"userId"`
		ResolvedBy string `json:"resolvedBy"`
		Reported   bool   `json:"reported"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, err
	}
	a := w.Approval
	a.UserID, a.ResolvedBy, a.Reported = w.UserID, w.ResolvedBy, w.Reported
	return &a, nil
}

// ErrNoApproval is an approval that does not exist or is someone else's.
var ErrNoApproval = fmt.Errorf("%w: no such approval (it may belong to a deleted conversation)", store.ErrNotFound)

// Approval loads one of userID's approvals, with Expired filled in.
func (s *Service) Approval(ctx context.Context, userID, id string) (*Approval, error) {
	a, err := s.approval(ctx, userID, id)
	if err != nil {
		return nil, err
	}
	return a.effective(s.now()), nil
}

func (s *Service) approval(ctx context.Context, userID, id string) (*Approval, error) {
	rec, err := s.Store.GetRecord(ctx, RecordApproval, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrNoApproval
	}
	if err != nil {
		return nil, err
	}
	a, err := decodeApproval(rec.Data)
	if err != nil {
		return nil, err
	}
	if a.UserID != userID { // approvals are as private as their conversation
		return nil, ErrNoApproval
	}
	return a, nil
}

// Approvals lists userID's approvals of one conversation (all of them when
// convID is empty), oldest first, with Expired filled in. One query a page.
func (s *Service) Approvals(ctx context.Context, userID, convID string) ([]*Approval, error) {
	var out []*Approval
	page := store.Page{Limit: 500}
	for {
		list, err := s.Store.ListRecords(ctx, store.RecordFilter{Kind: RecordApproval, Scope: "user", ScopeIDs: []string{userID}}, page)
		if err != nil {
			return nil, err
		}
		for _, r := range list.Items {
			if a, err := decodeApproval(r.Data); err == nil && (convID == "" || a.ConversationID == convID) {
				out = append(out, a.effective(s.now()))
			}
		}
		if list.Next == "" {
			break
		}
		page.After = list.Next
	}
	return out, nil
}

// ErrApprovalUsed and ErrApprovalExpired explain a click that cannot run.
var (
	ErrApprovalUsed    = errors.New("this approval was already used: each one runs once. Ask the assistant again to do it again")
	ErrApprovalExpired = errors.New("this approval expired (assistant.approvals.ttl): nothing ran. Ask the assistant again, or raise assistant.approvals.ttl in Settings → AI")
)

// Decide approves or denies one pending approval, once. Approving runs it
// through run (the caller executes the operation with the user's own
// permissions) and stores what it answered.
func (s *Service) Decide(ctx context.Context, userID, id string, approve bool, run func(context.Context, *Approval) (string, bool)) (*Approval, error) {
	s.mu.Lock()
	a, err := s.approval(ctx, userID, id)
	switch {
	case err != nil:
		s.mu.Unlock()
		return nil, err
	case a.State != ApprovalPending:
		s.mu.Unlock()
		return a, fmt.Errorf("%w: %w", store.ErrConflict, ErrApprovalUsed)
	case a.effective(s.now()).State == ApprovalExpired:
		s.mu.Unlock()
		return a.effective(s.now()), fmt.Errorf("%w: %w", store.ErrConflict, ErrApprovalExpired)
	}
	// shortcut: single use is enforced by this process's lock and the state written before running; two servers sharing a database could both run one click. Upgrade to a conditional update if Kild runs several API servers.
	a.State, a.ResolvedBy = ApprovalRunning, userID
	if !approve {
		a.State = ApprovalDenied
		now := s.now()
		a.ResolvedAt = &now
	}
	err = s.putApproval(ctx, a)
	s.mu.Unlock()
	if err != nil || !approve {
		return a, err
	}
	res, isErr := run(ctx, a)
	now := s.now()
	a.State, a.Result, a.IsError, a.ResolvedAt = ApprovalDone, res, isErr, &now
	if isErr {
		a.State = ApprovalFailed
	}
	return a, s.putApproval(context.WithoutCancel(ctx), a)
}

// Outcomes are the approvals of a conversation decided since the model last
// heard about them, one line each, for the next message's context block;
// they are marked told. Empty: nothing new.
func (s *Service) Outcomes(ctx context.Context, userID, convID string) string {
	if convID == "" {
		return ""
	}
	list, err := s.Approvals(ctx, userID, convID)
	if err != nil {
		return ""
	}
	var parts []string
	for _, a := range list {
		if a.Reported || a.State == ApprovalPending || a.State == ApprovalRunning {
			continue
		}
		res := strings.Join(strings.Fields(a.Result), " ")
		if r := []rune(res); len(r) > 300 {
			res = string(r[:300]) + "…"
		}
		line := fmt.Sprintf("%q (%s, tool call %s): %s", a.Title, a.Operation, a.ToolID, a.State)
		if res != "" {
			line += ": " + res
		}
		parts = append(parts, line)
		a.Reported = true
		if err := s.putApproval(context.WithoutCancel(ctx), a); err != nil {
			s.Log.Warn("assistant approvals", "err", err)
		}
	}
	return strings.Join(parts, " | ")
}

// dropConversationApprovals deletes a deleted conversation's approvals.
func (s *Service) dropConversationApprovals(ctx context.Context, userID, convID string) {
	list, err := s.Approvals(ctx, userID, convID)
	if err != nil {
		return
	}
	for _, a := range list {
		if err := s.Store.DeleteRecord(ctx, RecordApproval, a.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			s.Log.Warn("assistant approvals", "err", err)
		}
	}
}
