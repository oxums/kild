package update

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lu2000luk/kild/core/keep"
)

// Less says which database copies in a data folder go after the next update
// once n are kept.
func Less(dataDir string, n int) (keep.Loss, error) {
	out := keep.Loss{Name: "this Kild", One: "copy of the database made before an update", Many: "copies of the database made before updates"}
	ents, err := os.ReadDir(filepath.Join(dataDir, backupDir))
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	var have []fs.FileInfo
	for _, e := range ents { // the same files as Prune
		if fi, err := e.Info(); err == nil && fi.Mode().IsRegular() && strings.HasPrefix(e.Name(), "kild-") && strings.HasSuffix(e.Name(), ".db") {
			have = append(have, fi)
		}
	}
	slices.SortFunc(have, func(a, b fs.FileInfo) int { return b.ModTime().Compare(a.ModTime()) })
	for _, fi := range have[min(n, len(have)):] {
		out.Count++
		out.Bytes += fi.Size()
		out.Oldest = fi.ModTime()
	}
	return out, nil
}
