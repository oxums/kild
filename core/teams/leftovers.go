package teams

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/store"
)

// LeftoverOwner is a deleted user and the owned records an admin kept when
// deleting them (D309, D311). Email and Name come from the user.deleted audit
// entry; empty when it was pruned.
type LeftoverOwner struct {
	UserID  string
	Email   string
	Name    string
	Records []*store.Record
}

// Leftovers lists the records of kinds whose owner (scope user) no longer
// exists, grouped per former user, most records first (instance admins). One
// query per kind and page, one for the users, one per audit page for names.
func (s *Service) Leftovers(ctx context.Context, p *auth.Principal, kinds ...string) ([]*LeftoverOwner, error) {
	if err := s.manageInstance(ctx, p); err != nil {
		return nil, err
	}
	by := map[string]*LeftoverOwner{}
	for _, k := range kinds {
		page := store.Page{Limit: 500}
		for {
			l, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: k, Scope: "user"}, page)
			if err != nil {
				return nil, err
			}
			for _, r := range l.Items {
				o := by[r.ScopeID]
				if o == nil {
					o = &LeftoverOwner{UserID: r.ScopeID}
					by[r.ScopeID] = o
				}
				o.Records = append(o.Records, r)
			}
			if l.Next == "" {
				break
			}
			page.After = l.Next
		}
	}
	if len(by) == 0 {
		return []*LeftoverOwner{}, nil
	}
	ids := make([]string, 0, len(by))
	for id := range by {
		ids = append(ids, id)
	}
	live, err := s.st.GetUsers(ctx, ids)
	if err != nil {
		return nil, err
	}
	for id := range live {
		delete(by, id)
	}
	if err := s.leftoverNames(ctx, by); err != nil {
		return nil, err
	}
	out := make([]*LeftoverOwner, 0, len(by))
	for _, o := range by {
		out = append(out, o)
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i].Records) != len(out[j].Records) {
			return len(out[i].Records) > len(out[j].Records)
		}
		return out[i].UserID < out[j].UserID
	})
	return out, nil
}

// leftoverNames fills email and name from user.deleted audit entries, newest
// first, stopping once every owner is named.
func (s *Service) leftoverNames(ctx context.Context, by map[string]*LeftoverOwner) error {
	as, ok := s.st.(audit.Store)
	if !ok || len(by) == 0 {
		return nil
	}
	left := len(by)
	page := store.Page{Limit: 500}
	for left > 0 {
		l, err := as.ListAudit(ctx, audit.Filter{Action: "user.deleted", TargetKind: "user"}, page)
		if err != nil {
			return err
		}
		for _, e := range l.Items {
			o := by[e.TargetID]
			if o == nil || o.Email != "" {
				continue
			}
			var before struct{ Email, Name string }
			_ = json.Unmarshal(e.Before, &before) // a pruned or odd entry just leaves the name out
			o.Email, o.Name = before.Email, before.Name
			if o.Email == "" {
				o.Email = e.TargetName
			}
			left--
		}
		if l.Next == "" {
			return nil
		}
		page.After = l.Next
	}
	return nil
}

// notLeftover is the 404 for a record or user that is not a deleted user's leftover.
func notLeftover() error {
	return problem(404, "not_found", "No such leftover",
		"Nothing a deleted user left matches. It was deleted already, or its owner still has an account (they manage it themselves). Reload the list: GET /v1/team/leftovers.")
}

// gone checks that user no longer exists, inside tx.
func gone(ctx context.Context, tx store.Tx, user string) error {
	_, err := tx.GetUser(ctx, user)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil
	case err != nil:
		return err
	}
	return notLeftover()
}

// DeleteLeftover deletes one record a deleted user left (kind must be one of
// kinds). Audited with the kind only.
func (s *Service) DeleteLeftover(ctx context.Context, p *auth.Principal, user, kind, id string, kinds ...string) error {
	if err := s.manageInstance(ctx, p); err != nil {
		return err
	}
	if user == "" || !slices.Contains(kinds, kind) {
		return notLeftover()
	}
	return s.st.Tx(ctx, func(tx store.Tx) error {
		if err := gone(ctx, tx, user); err != nil {
			return err
		}
		r, err := tx.GetRecord(ctx, kind, id)
		if errors.Is(err, store.ErrNotFound) || err == nil && (r.Scope != "user" || r.ScopeID != user) {
			return notLeftover()
		}
		if err != nil {
			return err
		}
		if err := tx.DeleteRecord(ctx, kind, id); err != nil {
			return err
		}
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "user.leftovers_deleted", TargetKind: "user", TargetID: user,
			After: map[string]any{"deleted": map[string]int{kind: 1}}})
	})
}

// DeleteLeftovers deletes every record of kinds a deleted user left and
// returns how many of each. Audited with the counts only.
func (s *Service) DeleteLeftovers(ctx context.Context, p *auth.Principal, user string, kinds ...string) (map[string]int, error) {
	if err := s.manageInstance(ctx, p); err != nil {
		return nil, err
	}
	deleted := map[string]int{}
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		if err := gone(ctx, tx, user); err != nil {
			return err
		}
		total := 0
		for _, k := range kinds {
			ids, err := ownedRecordIDs(ctx, tx, k, user)
			if err != nil {
				return err
			}
			for _, id := range ids {
				if err := tx.DeleteRecord(ctx, k, id); err != nil && !errors.Is(err, store.ErrNotFound) {
					return err
				}
			}
			if len(ids) > 0 {
				deleted[k] = len(ids)
			}
			total += len(ids)
		}
		if total == 0 {
			return notLeftover()
		}
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "user.leftovers_deleted", TargetKind: "user", TargetID: user,
			After: map[string]any{"deleted": deleted}})
	})
	if err != nil {
		return nil, err
	}
	return deleted, nil
}
