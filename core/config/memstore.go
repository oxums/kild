package config

import (
	"slices"
	"sync"
)

// MemStore keeps overrides in memory: for tests, fakes and dev mode.
type MemStore struct {
	mu   sync.Mutex
	rows map[Ref]map[string]Override
}

func NewMemStore() *MemStore { return &MemStore{rows: map[Ref]map[string]Override{}} }

func (m *MemStore) ListOverrides(refs []Ref) ([]Override, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Override
	for ref, keys := range m.rows {
		if slices.Contains(refs, ref) {
			for _, o := range keys {
				out = append(out, o)
			}
		}
	}
	return out, nil
}

func (m *MemStore) SetOverride(o Override) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rows[o.Ref] == nil {
		m.rows[o.Ref] = map[string]Override{}
	}
	m.rows[o.Ref][o.Key] = o
	return nil
}

func (m *MemStore) DeleteOverride(ref Ref, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.rows[ref], key)
	return nil
}
