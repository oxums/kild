// Package state keeps an egress component's state as one JSON file in its
// state directory, written atomically, so a project's path (and keys)
// survive restarts.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// File is one state file; an empty dir keeps everything in memory.
type File struct{ path string }

func New(dir, name string) File {
	if dir == "" {
		return File{}
	}
	return File{path: filepath.Join(dir, name)}
}

// Load fills v; a missing file leaves it as it is.
func (f File) Load(v any) error {
	if f.path == "" {
		return nil
	}
	data, err := os.ReadFile(f.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("read %s: %w (move it away to start over; projects then get new paths)", f.path, err)
	}
	return nil
}

// Save writes v atomically, readable by the owner only (it holds keys).
func (f File) Save(v any) error {
	if f.path == "" {
		return nil
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp := f.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, f.path)
}
