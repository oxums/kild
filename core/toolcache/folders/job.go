package folders

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
)

// The helper (cmd/kild-folders) runs in a step of its own, with the cache mounts of
// a build and no network. What it is to do is in job.json.

// Job is one run of the helper.
type Job struct {
	Save    bool    `json:"save"`  // else restore
	Heal    bool    `json:"heal"`  // else: make what is in the folders usable by whom they are for
	Nonce   string  `json:"nonce"` // so that BuildKit never takes the step for one it has done
	Limits  Limits  `json:"limits"`
	Folders []Mount `json:"folders"`
}

// Mount is one cache mount.
type Mount struct {
	Dir    string `json:"dir"` // where the helper has it
	Tool   string `json:"tool"`
	Folder string `json:"folder"`
	At     string `json:"at"` // where the build has it
	// Want is what the lockfiles name (Lock.Want). Pair: the mounts with the same are
	// filled when all of them are empty, or none is.
	Want []string `json:"want,omitempty"`
	Pair string   `json:"pair,omitempty"`
	// Owned: it is made for a user (uid=, gid=), so healing gives what is in it to that one.
	Owned bool `json:"owned,omitempty"`
}

// Result is what became of one mount.
type Result struct {
	Stats
	Archive uint64 `json:"archive"`          // bytes of the archive
	TooBig  bool   `json:"tooBig,omitempty"` // over the limits
	Healed  uint64 `json:"healed,omitempty"`
	Skipped bool   `json:"skipped"`         // nothing to pack, or nothing to do as the folder has something in it
	Error   string `json:"error,omitempty"` // it was left as it was, or empty
}

const jobFile, resultFile = "job.json", "result.json"

func archiveFile(i int) string { return strconv.Itoa(i) + ".tar.zst" }

// ReadJob reads the job in dir.
func ReadJob(dir string) (j Job, err error) {
	b, err := os.ReadFile(filepath.Join(dir, jobFile)) //nolint:gosec // written by the builder
	if err == nil {
		err = json.Unmarshal(b, &j)
	}
	return j, err
}

// WriteJob writes the job to dir, for the helper.
func WriteJob(dir string, j Job) error {
	b, err := json.Marshal(j)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, jobFile), b, 0o644) //nolint:gosec // no secret: names of folders
}

// ArchivePath is where the archive of mount i is, in the helper's input or output.
func ArchivePath(dir string, i int) string { return filepath.Join(dir, archiveFile(i)) }

// Run does the job: archives come from in and go to out, next to the results.
func (j Job) Run(in, out string, chown bool) error {
	if err := os.MkdirAll(out, 0o755); err != nil { //nolint:gosec // the helper's own container
		return err
	}
	res := make([]Result, len(j.Folders))
	half := []string{} // pairs that have something in them already
	for _, m := range j.Folders {
		if m.Pair != "" && !empty(m.Dir) {
			half = append(half, m.Pair)
		}
	}
	for i, m := range j.Folders {
		t, _ := Lookup(m.Tool)
		f, ok := t.Folder(m.Folder)
		switch {
		case !ok:
			res[i].Error = "this version of Kild does not know the folder"
		case j.Heal:
			if n, err := Heal(m.Dir, m.Owned); err != nil {
				res[i].Error = err.Error()
			} else {
				res[i].Healed = n
			}
		case j.Save:
			res[i] = pack(ArchivePath(out, i), m, f, j.Limits)
		case slices.Contains(half, m.Pair):
			res[i].Skipped = true
		default:
			res[i] = restore(ArchivePath(in, i), m.Dir, f, j.Limits, chown)
		}
	}
	b, err := json.Marshal(res)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(out, resultFile), b, 0o644) //nolint:gosec // as in WriteJob
}

func empty(dir string) bool {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	yes, err := Empty(root)
	return yes && err == nil
}

func pack(file string, m Mount, f Folder, lim Limits) (r Result) {
	w, err := os.Create(file) //nolint:gosec // a number in the helper's output
	if err != nil {
		return Result{Error: err.Error()}
	}
	r.Stats, err = Pack(w, m.Dir, m.At, f, m.Want, lim)
	if err = errors.Join(err, w.Close()); err == nil && r.Bytes > 0 {
		if st, err := os.Stat(file); err == nil {
			r.Archive = uint64(st.Size()) //nolint:gosec // a file's size
		}
		return r
	}
	_ = os.Remove(file)
	if r.Skipped = true; err != nil {
		r.Error, r.TooBig = err.Error(), errors.Is(err, ErrTooBig)
	}
	return r
}

func restore(file, dir string, f Folder, lim Limits, chown bool) (r Result) {
	a, err := os.Open(file) //nolint:gosec // a number in the helper's input
	if err != nil {
		return Result{Error: err.Error()}
	}
	defer func() { _ = a.Close() }()
	r.Stats, err = Unpack(a, dir, f, lim, chown)
	switch {
	case errors.Is(err, ErrNotEmpty):
		return Result{Skipped: true}
	case err != nil:
		return Result{Error: err.Error()}
	}
	return r
}

const mostResults = 1 << 20

// ReadResults reads what the helper wrote to out for n mounts. A BuildKit in a
// microVM is not trusted, so neither is this.
func ReadResults(out string, n int) ([]Result, error) {
	root, err := os.OpenRoot(out)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(resultFile)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, mostResults))
	if err != nil {
		return nil, err
	}
	var res []Result
	if err := json.Unmarshal(b, &res); err != nil || len(res) != n {
		return nil, fmt.Errorf("the helper's results cannot be read: %w", errors.Join(err, errBad))
	}
	return res, nil
}

// OpenArchive opens the archive of mount i in out, a plain file and no link.
func OpenArchive(out string, i int) (*os.File, int64, error) {
	root, err := os.OpenRoot(out)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = root.Close() }()
	st, err := root.Lstat(archiveFile(i))
	if err != nil {
		return nil, 0, err
	}
	if !st.Mode().IsRegular() {
		return nil, 0, bad("%s is no file", archiveFile(i))
	}
	f, err := root.Open(archiveFile(i))
	return f, st.Size(), err
}
