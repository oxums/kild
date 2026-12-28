// Package audit is Kild's audit log: an append-only record of security-relevant
// and dangerous actions with who did it (user, token, address), what, on which
// target, and the values before and after.
//
// Design (cited in docs/24-teams.md): entries are written in the same
// transaction as the change they describe, so the log never shows something
// that did not commit (and a change never commits without its entry); rows
// are never updated, only pruned past audit.retention.age; each row carries a
// hash chained to the previous one, so an edited or deleted row is detected
// by Verify (OWASP Logging Cheat Sheet, "tamper detection"); secrets are
// never written (values under secret-looking keys are replaced before the
// entry is stored, because an append-only log cannot be redacted later).
//
// Other packages record their actions with:
//
//	err := audit.Record(ctx, tx, audit.Entry{
//		Action: "volume.deleted", TargetKind: "volume", TargetID: id, TargetName: name,
//		WorkspaceID: ws, ProjectID: prj, Before: vol,
//	})
//
// ctx carries the actor (store.WithActor) and the client address and user
// agent (audit.WithClient, set by the API for every request).
package audit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

var (
	setRetention = config.NewDuration("audit.retention.age", 365*24*time.Hour,
		config.Desc("Audit log retention", "Entries older than this are deleted. 0 keeps them forever."),
		config.UnitOf("ms"), config.Range(0, float64(10*365*24*time.Hour/time.Millisecond)), config.IsDangerous())
	setPruneEvery = config.NewDuration("audit.retention.interval", 6*time.Hour,
		config.Desc("Audit log pruning interval", "How often entries past the retention age are deleted."),
		config.UnitOf("ms"), config.Range(60_000, float64(7*24*time.Hour/time.Millisecond)), config.IsAdvanced())
	setMaxValue = config.NewInt("audit.value.max_bytes", 16<<10,
		config.Desc("Largest before/after value", "Before and after values larger than this are stored as a short summary instead."),
		config.UnitOf("bytes"), config.Range(256, 1<<20), config.IsAdvanced())
	setExportMax = config.NewInt("audit.export.max_rows", 100_000,
		config.Desc("Largest audit export", "The most entries one export may contain; narrow the filters for more."),
		config.Range(1, 10_000_000), config.IsAdvanced())
)

// ExportMax is the export row cap.
func ExportMax(cfg *config.Resolver) int { return setExportMax.Get(cfg, config.Instance) }

// Store is what an engine implements to hold the audit log.
type Store interface {
	// InsertAudit appends e: fills Seq, PrevHash and Hash from the newest row
	// (e.Hash is computed with HashEntry). Must run inside a write transaction.
	InsertAudit(ctx context.Context, e *domain.AuditEntry) error
	// ListAudit pages entries newest first; Page.After is a Seq (as a string).
	ListAudit(ctx context.Context, f Filter, p store.Page) (store.List[*domain.AuditEntry], error)
	// AuditChain returns entries with Seq in [from, to] oldest first, for Verify.
	AuditChain(ctx context.Context, from, to int64, limit int) ([]*domain.AuditEntry, error)
	// PruneAudit deletes entries older than before.
	PruneAudit(ctx context.Context, before time.Time) (int, error)
}

// Filter narrows a listing. Empty fields match everything.
type Filter struct {
	ActorID     string
	ActorKind   string // user, token, main or system
	ID          string // one entry
	Action      string // exact, or a prefix ending in "." or "*" ("member." / "sso.*")
	TargetKind  string
	TargetID    string
	WorkspaceID string
	ProjectID   string
	Since       time.Time
	Until       time.Time
	Query       string // substring of action, target name, actor name or IP
}

// ErrUnsupported: the database engine has no audit log.
var ErrUnsupported = errors.New("this database engine does not implement the audit log (core/audit.Store); actions that must be audited are refused until it does")

// Entry is what callers record. Before, After and Meta are any JSON-able value.
type Entry struct {
	Action      string
	TargetKind  string
	TargetID    string
	TargetName  string
	WorkspaceID string
	ProjectID   string
	Before      any
	After       any
	Meta        any
	// ActorID overrides the context's actor (sign-ins, where none is set yet).
	ActorID string
}

type clientKey struct{}

type client struct {
	ip, ua, tokenID, actorName string
	token                      bool
	main                       bool // came through the main instance (ThroughMain)
}

// KindMain is the actor kind of somebody who came through the main instance (D388), and of the tokens
// made in such a session. It is what "Audit log of these sessions" filters by when that instance
// turns out to have been taken over.
const KindMain = "main"

// ThroughMain marks everything recorded with ctx as done on the word of the main instance.
func ThroughMain(ctx context.Context) context.Context {
	c, _ := ctx.Value(clientKey{}).(client)
	c.main = true
	return context.WithValue(ctx, clientKey{}, c)
}

// WithClient tags ctx with the caller's address, user agent and credential,
// recorded on every entry made with it.
func WithClient(ctx context.Context, ip, userAgent, actorName, tokenID string) context.Context {
	if len(userAgent) > 256 {
		userAgent = userAgent[:256]
	}
	return context.WithValue(ctx, clientKey{}, client{ip: ip, ua: userAgent, actorName: actorName, tokenID: tokenID, token: tokenID != ""})
}

// Record appends an entry using ops: a store.Tx to share the caller's
// transaction (the usual case), or a store.Store to run in its own.
func Record(ctx context.Context, ops store.Ops, e Entry) error { return record(ctx, nil, ops, e) }

// RecordWith is Record with the config resolver, so values over
// audit.value.max_bytes are summarised by the configured limit.
func RecordWith(ctx context.Context, cfg *config.Resolver, ops store.Ops, e Entry) error {
	return record(ctx, cfg, ops, e)
}

func record(ctx context.Context, cfg *config.Resolver, ops store.Ops, e Entry) error {
	if st, ok := ops.(store.Store); ok {
		return st.Tx(ctx, func(tx store.Tx) error { return record(ctx, cfg, tx, e) })
	}
	tx, ok := ops.(store.Tx)
	if !ok {
		return fmt.Errorf("audit: Record needs a store.Tx or a store.Store, got %T", ops)
	}
	as, ok := ops.(Store)
	if !ok {
		return ErrUnsupported
	}
	ent, err := build(ctx, e, cfg)
	if err != nil {
		return err
	}
	if ent.WorkspaceID == "" && ent.ProjectID != "" { // the workspace's admins see only what names it
		if pr, err := tx.GetProject(ctx, ent.ProjectID); err == nil {
			ent.WorkspaceID = pr.WorkspaceID
		}
	}
	if err := as.InsertAudit(ctx, ent); err != nil {
		return err
	}
	return tx.Emit(store.NewEvent(ctx, domain.TopicAudit, "audit.recorded", ent.ID, ent))
}

func build(ctx context.Context, e Entry, cfg *config.Resolver) (*domain.AuditEntry, error) {
	if e.Action == "" || strings.ContainsAny(e.Action, " \t\n") {
		return nil, fmt.Errorf("%w: an audit entry needs a dotted action without spaces", store.ErrInvalid)
	}
	maxBytes := 16 << 10
	if cfg != nil {
		maxBytes = setMaxValue.Get(cfg, config.Instance)
	}
	ent := &domain.AuditEntry{ID: domain.NewID(domain.PrefixAudit), Time: time.Now().UTC().Truncate(time.Millisecond),
		Action: e.Action, TargetKind: e.TargetKind, TargetID: e.TargetID, TargetName: e.TargetName,
		WorkspaceID: e.WorkspaceID, ProjectID: e.ProjectID, ActorKind: "system"}
	ent.ActorID = e.ActorID
	if ent.ActorID == "" {
		ent.ActorID = store.Actor(ctx)
	}
	c, _ := ctx.Value(clientKey{}).(client)
	ent.IP, ent.UserAgent, ent.ActorName, ent.TokenID = c.ip, c.ua, c.actorName, c.tokenID
	switch {
	case c.main:
		ent.ActorKind = KindMain
	case ent.TokenID != "":
		ent.ActorKind = "token"
	case ent.ActorID != "" && ent.ActorID != "system":
		ent.ActorKind = "user"
	}
	var err error
	if ent.Before, err = value(e.Before, maxBytes); err != nil {
		return nil, err
	}
	if ent.After, err = value(e.After, maxBytes); err != nil {
		return nil, err
	}
	if ent.Meta, err = value(e.Meta, maxBytes); err != nil {
		return nil, err
	}
	return ent, nil
}

// secretKey matches object keys whose values must never be written.
var secretKey = regexp.MustCompile(`(?i)(password|passwd|secret|token|private.?key|api.?key|credential|cookie|authorization)`)

// value marshals v with secret-looking keys redacted.
func value(v any, maxBytes int) (json.RawMessage, error) {
	if v == nil {
		return nil, nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("audit: value: %w", err)
	}
	if string(raw) == "null" {
		return nil, nil
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		return nil, err
	}
	raw, _ = json.Marshal(redact(generic))
	if len(raw) > maxBytes {
		raw, _ = json.Marshal(map[string]any{"truncated": true, "bytes": len(raw)})
	}
	return raw, nil
}

func redact(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			if secretKey.MatchString(k) {
				if x != nil && x != "" {
					t[k] = "[redacted]"
				}
				continue
			}
			t[k] = redact(x)
		}
	case []any:
		for i := range t {
			t[i] = redact(t[i])
		}
	}
	return v
}

// HashEntry is sha256(prevHash | canonical fields), hex. Engines call it on insert.
func HashEntry(e *domain.AuditEntry) string {
	h := sha256.New()
	for _, f := range []string{e.PrevHash, e.ID, fmt.Sprint(e.Seq), fmt.Sprint(e.Time.UnixMilli()), e.ActorID, e.ActorKind, e.ActorName,
		e.TokenID, e.IP, e.UserAgent, e.Action, e.TargetKind, e.TargetID, e.TargetName, e.WorkspaceID, e.ProjectID,
		string(e.Before), string(e.After), string(e.Meta)} {
		h.Write([]byte(f))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// VerifyResult reports a chain check.
type VerifyResult struct {
	Checked  int    `json:"checked"`
	OK       bool   `json:"ok"`
	BrokenAt int64  `json:"brokenAt,omitempty" doc:"Seq of the first entry whose hash or link does not match."`
	Reason   string `json:"reason,omitempty"`
}

// Verify walks the chain from the oldest kept entry. The oldest entry's
// PrevHash is trusted (older entries were pruned).
func Verify(ctx context.Context, st Store, batch int) (VerifyResult, error) {
	var res VerifyResult
	prev, from := "", int64(0)
	first := true
	for {
		list, err := st.AuditChain(ctx, from, 1<<62, batch)
		if err != nil {
			return res, err
		}
		for _, e := range list {
			res.Checked++
			if !first && e.PrevHash != prev {
				res.BrokenAt, res.Reason = e.Seq, "the link to the previous entry does not match: an entry before it was deleted or changed"
				return res, nil
			}
			if HashEntry(e) != e.Hash {
				res.BrokenAt, res.Reason = e.Seq, "the entry's content does not match its hash: it was changed after it was written"
				return res, nil
			}
			first, prev, from = false, e.Hash, e.Seq+1
		}
		if len(list) < batch {
			res.OK = true
			return res, nil
		}
	}
}

// Prune deletes entries past audit.retention.age (0 = keep forever).
func Prune(ctx context.Context, st store.Store, cfg *config.Resolver, now time.Time) (int, error) {
	age := setRetention.Get(cfg, config.Instance)
	as, ok := st.(Store)
	if age <= 0 || !ok {
		return 0, nil
	}
	return as.PruneAudit(ctx, now.Add(-age))
}

// Run prunes on audit.retention.interval until ctx ends.
func Run(ctx context.Context, st store.Store, cfg *config.Resolver, log func(msg string, args ...any)) {
	for {
		if n, err := Prune(ctx, st, cfg, time.Now()); err != nil {
			log("audit prune", "err", err)
		} else if n > 0 {
			log("audit pruned", "entries", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(setPruneEvery.Get(cfg, config.Instance)):
		}
	}
}
