package folders

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
)

// Outside fills and keeps the folders of tools on a machine that is not Kild's: a CI
// runner, a laptop. In Kild's own builds the builder does it (plugins/builder).
type Outside struct {
	Client  Client
	Tools   []string
	Dir     string // where the command runs
	At      string // the folder of the one tool, when it is somewhere else
	Limits  Limits
	Refresh time.Duration // of folders whose content no lockfile says
	Log     func(text string, bad bool)

	todo []*outsideFolder
}

type outsideFolder struct {
	tool, group, key string
	Folder
	dir   string
	found *Found
	asked bool
}

func (f *outsideFolder) name() string { return f.tool + " (" + f.dir + ")" }

// place is where a tool has the folder on this machine: where its variable says, else
// where one is, else where the tool would make it.
func (f Folder) place(home, dir string) string {
	if name, below, _ := strings.Cut(f.Env, "/"); name != "" {
		if v := os.Getenv(name); filepath.IsAbs(v) {
			return filepath.Join(v, filepath.FromSlash(below))
		}
	}
	first, isRoot := "", os.Geteuid() == 0
	for i, at := range f.At {
		if i > 0 && strings.HasPrefix(at, "usr/") && !isRoot {
			continue
		}
		in := []string{filepath.Join(home, filepath.FromSlash(at))}
		if f.Project {
			in[0] = filepath.Join(dir, filepath.FromSlash(at))
		} else if rest, ok := strings.CutPrefix(at, ".cache/"); ok {
			if c, err := os.UserCacheDir(); err == nil { // ~/Library/Caches of a Mac
				in = append(in, filepath.Join(c, filepath.FromSlash(rest)))
			}
		} else if strings.HasPrefix(at, "usr/") {
			in[0] = filepath.FromSlash("/" + at)
		}
		for _, p := range in {
			if st, err := os.Stat(p); err == nil && st.IsDir() {
				return p
			}
		}
		if first == "" || strings.HasPrefix(at, "usr/") { // where Yarn has it when root runs it
			first = in[0]
		}
	}
	return first
}

// Fill unpacks what is kept into the folders that are empty.
func (o *Outside) Fill(ctx context.Context) {
	home, err := os.UserHomeDir()
	if err != nil {
		o.Log("no cache folder is filled: "+err.Error(), true)
		return
	}
	arch := runtime.GOARCH
	if runtime.GOOS != "linux" { // Kild's builds are Linux, and share theirs
		arch = runtime.GOOS + "-" + arch
	}
	locks := Locks(o.Dir)
	for _, id := range o.Tools {
		t, _ := Lookup(id)
		for _, f := range t.Folders {
			w := &outsideFolder{tool: id, Folder: f, dir: f.place(home, o.Dir)}
			if o.At != "" {
				if w.dir, err = filepath.Abs(o.At); err != nil {
					w.dir = o.At
				}
			}
			if slices.ContainsFunc(o.todo, func(x *outsideFolder) bool { return within(x.dir, w.dir) || within(w.dir, x.dir) }) {
				continue // the same folder under its other name
			}
			w.group, w.key = Key(f, arch, "outside\n"+filepath.Base(o.Dir)+"\n"+f.At[0], locks[id])
			o.todo = append(o.todo, w)
			if err := o.fill(ctx, w); err != nil {
				o.Log(w.name()+": not filled: "+err.Error(), true)
			}
		}
	}
}

// Vars tell the command where the folders are. Not every tool has its own where the
// home directory says: Java asks the user database, Composer looks for XDG variables.
func (o *Outside) Vars() (out []string) {
	for _, f := range o.todo {
		// Yarn 2 and newer would put a project's own cache there; cargo's target is where its config says.
		if f.Env != "" && !strings.Contains(f.Env, "/") && f.tool != "yarn" && !f.Project {
			out = append(out, f.Env+"="+f.dir)
		}
	}
	return out
}

func within(dir, p string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && filepath.IsLocal(rel)
}

func (o *Outside) fill(ctx context.Context, f *outsideFolder) (err error) {
	made := false
	if _, err := os.Stat(f.dir); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(f.dir, 0o755); err != nil { //nolint:gosec // as the tool would
			return err
		}
		made = true
	}
	defer func() {
		if made {
			_ = os.Remove(f.dir) // only when it is still empty
		}
	}()
	root, err := os.OpenRoot(f.dir)
	if err != nil {
		return err
	}
	empty, err := Empty(root)
	if err = errors.Join(err, root.Close()); err != nil {
		return err
	}
	if !empty {
		f.found, err = o.Client.Stat(ctx, f.tool, f.group, f.key)
		if f.asked = err == nil; f.asked {
			o.Log(f.name()+": already on this machine", false)
		}
		return err
	}
	a, err := os.CreateTemp("", "kild-cache-*")
	if err != nil {
		return err
	}
	defer func() { _, _ = a.Close(), os.Remove(a.Name()) }()
	found, err := o.Client.Get(ctx, f.tool, f.group, f.key, a, o.Limits.Bytes)
	if err != nil {
		return err
	}
	f.asked = true
	if found == nil {
		o.Log(f.name()+": nothing kept yet", false)
		return nil
	}
	if _, err := a.Seek(0, 0); err != nil {
		return err
	}
	st, err := Unpack(a, f.dir, f.Folder, o.Limits, false)
	if err != nil {
		return err // a damaged one is replaced, as found says nothing
	}
	if found.Exact {
		f.found = found
	}
	o.Log(f.name()+": filled with "+humanize.IBytes(st.Bytes), false)
	return nil
}

// Due says whether a folder is stored after a build: the gateway has no archive for
// its lockfile, or an old one of a folder whose content no lockfile says.
func (f Folder) Due(key string, found *Found, refresh time.Duration, now time.Time) bool {
	return found == nil || (f.Own || key == NoLock) && now.Sub(found.Made) > refresh
}

// Keep stores the folders the gateway lacks.
func (o *Outside) Keep(ctx context.Context) {
	for _, f := range o.todo {
		if !f.asked || !f.Due(f.key, f.found, o.Refresh, time.Now()) {
			continue
		}
		if _, err := os.Stat(f.dir); err != nil {
			continue // the command did not make it
		}
		if size, err := o.keep(ctx, f); err != nil {
			o.Log(f.name()+": not kept: "+err.Error(), true)
		} else if size > 0 {
			o.Log(f.name()+": kept, "+humanize.IBytes(size), false)
		}
	}
}

func (o *Outside) keep(ctx context.Context, f *outsideFolder) (size uint64, err error) {
	a, err := os.CreateTemp("", "kild-cache-*")
	if err != nil {
		return 0, err
	}
	defer func() { _, _ = a.Close(), os.Remove(a.Name()) }()
	st, err := Pack(a, f.dir, path.Clean(filepath.ToSlash(f.dir)), f.Folder, o.Limits)
	if err != nil || st.Bytes == 0 {
		return 0, err
	}
	n, err := a.Seek(0, 2)
	if err == nil {
		_, err = a.Seek(0, 0)
	}
	if err != nil {
		return 0, err
	}
	return st.Bytes, o.Client.Put(ctx, f.tool, f.group, f.key, a, n)
}
