package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"slices"
	"sync"

	"github.com/lu2000luk/kild/core/component"
)

// fileStore persists host-side component instances in one JSON file (0600:
// configs may hold registry passwords). The agent has no database.
type fileStore struct {
	mu   sync.Mutex
	path string
	rows map[string]component.Record
}

func newFileStore(path string) (*fileStore, error) {
	s := &fileStore{path: path, rows: map[string]component.Record{}}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	var rows []component.Record
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, errors.New(path + " is damaged: " + err.Error() + ". Move it away and restart the agent to recreate the default components (workloads keep running)")
	}
	for _, r := range rows {
		s.rows[r.ID] = r
	}
	return s, nil
}

func (s *fileStore) ListInstances(context.Context) ([]component.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sorted(), nil
}

func (s *fileStore) sorted() []component.Record {
	out := make([]component.Record, 0, len(s.rows))
	for _, r := range s.rows {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b component.Record) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out
}

func (s *fileStore) save() error {
	data, _ := json.MarshalIndent(s.sorted(), "", "  ")
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (s *fileStore) PutInstance(_ context.Context, r component.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows[r.ID] = r
	return s.save()
}

func (s *fileStore) DeleteInstance(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.rows, id)
	return s.save()
}
