package kvs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	kvv1 "github.com/lu2000luk/kild/gen/kild/kv/v1"
	"github.com/lu2000luk/kild/plugins/kv/builtin"
)

// What going back in time (core/timetravel) needs: a store's keys as a second
// store, and that one in the place of the first. Which store a resource uses is
// in its record, so it changes in the same transaction as the settings.

// BuiltInFor says which store a resource's settings name, and whether that is
// Kild's own, whose keys can be copied while they are used.
func (s *Service) BuiltInFor(projectID, envID string, doc *domain.Document, r *domain.Resource) (instance string, ok bool) {
	id := s.instanceFor(projectID, envID, doc, r)
	return id, id == "" || id == "builtin"
}

// BuiltIn says that the store keeps its keys in Kild's own files, the only ones that can be copied.
func (r *Record) BuiltIn() bool { return r.Instance == "" || r.Instance == "builtin" }

// StoreID is the id the keys are kept under.
func (r *Record) StoreID() string {
	if r.Data != "" {
		return r.Data
	}
	return r.ResourceID
}

// Lock keeps Reconcile from writing an environment's records until unlock.
// Take it before the transaction that calls Exchange begins.
func (s *Service) Lock(envID string) (unlock func()) { return s.lockEnv(envID) }

func (s *Service) engine() (*builtin.Engine, error) {
	if s.eng == nil {
		_, err := s.Backend("")
		return nil, err
	}
	return s.eng, nil
}

// CopyStore makes the store with the id to out of one moment of the store from, whose writers go on.
func (s *Service) CopyStore(ctx context.Context, projectID, from, to string) (bytes int64, err error) {
	e, err := s.engine()
	if err != nil {
		return 0, err
	}
	if err := e.CopyStore(ctx, Name(projectID, from), Name(projectID, to)); err != nil {
		return 0, err
	}
	st, err := e.Stats(ctx, connect.NewRequest(&kvv1.StatsRequest{Store: Name(projectID, to)}))
	if err != nil {
		return 0, err
	}
	return int64(st.Msg.SizeBytes), nil //nolint:gosec // a file's size
}

// CheckStore reads a whole store and reports damage, without changing it.
func (s *Service) CheckStore(ctx context.Context, projectID, id string) error {
	e, err := s.engine()
	if err != nil {
		return err
	}
	return e.CheckStore(ctx, Name(projectID, id))
}

// DropStore deletes a store that no resource uses. One that is not there is success.
func (s *Service) DropStore(ctx context.Context, projectID, id string) error {
	e, err := s.engine()
	if err != nil {
		return err
	}
	recs, err := s.list(ctx, store.RecordFilter{})
	if err != nil {
		return err
	}
	for _, r := range recs {
		if r.StoreID() == id {
			return fmt.Errorf("%w: the key-value store “%s” keeps its keys in %s", store.ErrConflict, r.Name, id)
		}
	}
	_, err = e.Drop(ctx, connect.NewRequest(&kvv1.DropRequest{Store: Name(projectID, id)}))
	return err
}

// Exchange writes a resource's record in the caller's transaction, so that its
// keys are the ones of another store from then on, and returns the record from
// before (nil: it had none). Taking it back is an Exchange with that one. After
// the commit call Exchanged: until then nothing sees the change.
func (s *Service) Exchange(ctx context.Context, tx store.Ops, next Record) (before *Record, err error) {
	e, err := s.engine()
	if err != nil {
		return nil, err
	}
	raw, err := tx.GetRecord(ctx, KindRecord, next.ResourceID)
	switch {
	case errors.Is(err, store.ErrNotFound):
	case err != nil:
		return nil, err
	default:
		before = &Record{}
		if err := json.Unmarshal(raw.Data, before); err != nil {
			return nil, err
		}
	}
	if next.DeletedAt != nil { // nobody reads it: what is left of a deleted resource
		return before, putRecord(ctx, tx, &next)
	}
	above := uint64(0)
	if before != nil && before.BuiltIn() && before.store() != next.store() {
		if st, err := e.Stats(ctx, connect.NewRequest(&kvv1.StatsRequest{Store: before.store()})); err == nil {
			above = st.Msg.Version
		} else if connect.CodeOf(err) != connect.CodeNotFound {
			return nil, err
		}
	}
	if err := e.Rewind(ctx, next.store(), above); err != nil {
		return nil, err
	}
	return before, putRecord(ctx, tx, &next)
}

// Exchanged makes a committed Exchange known: calls from now on reach the new
// store, and whoever watched the old one lists the keys again.
func (s *Service) Exchanged(before *Record, now Record) {
	s.remember(&now)
	if before != nil && s.eng != nil && before.store() != now.store() {
		s.eng.Retire(before.store())
	}
}
