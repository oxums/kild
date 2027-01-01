package bk

// Cache mounts filled from archives (D470). BuildKit keeps the folder of a
// RUN --mount=type=cache on one machine, for one service and branch, so the first
// build of a branch, a pull request or on another machine downloads everything
// again. Here the builder looks which folders of the build are empty, gets their
// archives from the tool cache gateway, and has a small program (cmd/kild-folders)
// unpack them in a step of its own, since nothing else reaches a cache mount: as
// reproducible-containers/buildkit-cache-dance does. After the build the same way
// back. Any problem is a line in the log and an empty folder, never a failed build.

import (
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/layers"
	"github.com/lu2000luk/kild/core/toolcache/folders"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

//go:embed all:foldersbin
var foldersBin embed.FS

// CacheMount is a cache mount of a build. BuildKit finds it by the build's
// MountNamespace, a slash and ID.
type CacheMount struct {
	ID, Target string
	Options    string // ",uid=1000,gid=1000": they are a part of what BuildKit finds it by, or how
}

// ParseCacheMount reads the value of a RUN's --mount. false: it is no cache mount,
// or one whose name is not known before the build.
func ParseCacheMount(v string) (CacheMount, bool) {
	fields, err := csv.NewReader(strings.NewReader(v)).Read()
	if err != nil || strings.Contains(v, "$") {
		return CacheMount{}, false
	}
	kv := map[string]string{}
	for _, f := range fields {
		k, v, _ := strings.Cut(f, "=")
		switch k = strings.ToLower(k); k {
		case "dst", "destination":
			k = "target"
		}
		kv[k] = v
	}
	if kv["type"] != "cache" || kv["target"] == "" || kv["from"] != "" || kv["source"] != "" || kv["src"] != "" {
		return CacheMount{}, false
	}
	m := CacheMount{ID: kv["id"], Target: path.Clean(kv["target"])}
	if m.ID == "" {
		m.ID = m.Target
	}
	for _, k := range []string{"uid", "gid", "mode", "sharing"} {
		if kv[k] != "" {
			m.Options += "," + k + "=" + kv[k]
		}
	}
	// They go into another --mount as they are, so a comma would begin a field of its own.
	return m, !strings.ContainsAny(m.ID+m.Target+kv["uid"]+kv["gid"]+kv["mode"]+kv["sharing"], "\"\n\\ ,")
}

// keptFolder is a cache mount of this build with an archive, or a place for one.
type keptFolder struct {
	CacheMount
	tool       folders.Tool
	folder     folders.Folder
	lock       folders.Lock
	group, key string
	cold       bool // there was nothing in it when the build began
	filled     bool // the archive of its lockfile is in it
	damaged    bool // that one could not be unpacked, so it is replaced
}

// keeper fills the folders of one build and stores them.
type keeper struct {
	b      *Builder
	j      *Job
	client folders.Client
	ns     string
	all    []*keptFolder
	others []*keptFolder // mounts that are not kept, and that another build may want to keep
}

// keeper is nil when no other build finds the folders of this one.
func (b *Builder) keeper(j *Job) *keeper {
	r, ns := j.Req.GetFolders(), MountNamespace(j.Req.GetCache())
	if ns == "" || j.Tools.Isolated && !j.Tools.CacheKeys {
		return nil
	}
	k := &keeper{b: b, j: j, ns: ns, client: folders.Client{Base: r.GetUrl(), Token: r.GetToken()}}
	defer func() {
		for _, m := range j.Mounts {
			if !slices.ContainsFunc(k.all, func(f *keptFolder) bool { return f.ID == m.ID }) {
				k.others = append(k.others, &keptFolder{CacheMount: m, folder: folders.Folder{Compiled: true}})
			}
		}
	}()
	if c := j.Req.GetCache(); r.GetUrl() == "" || c.GetDisabled() && c.GetOwnKey() == "" { // with a key it is for agents that do not know keys
		return k
	}
	arch := strings.TrimPrefix(strings.Join(j.Req.Platforms, "_"), "linux/")
	if arch == "" {
		arch = runtime.GOARCH
	}
	var locks map[string]folders.Lock
	if j.System == "" {
		j.System = j.Recipe
	}
	recipe, system := sha256.Sum256([]byte(j.Recipe)), sha256.Sum256([]byte(j.System))
	for _, m := range j.Mounts {
		if strings.HasPrefix(m.ID, "kild-fn-") || strings.HasPrefix(m.ID, "kild-wasm-") {
			continue // Functions says itself who shares those
		}
		if _, _, ok := folders.Find(m.Target, nil); !ok || slices.ContainsFunc(k.all, func(f *keptFolder) bool { return f.ID == m.ID }) {
			continue
		}
		if locks == nil {
			locks = folders.Locks(j.Checkout.Root)
		}
		tool, folder, ok := folders.Find(m.Target, locks)
		if !ok || !slices.Contains(r.Tools, tool.ID) {
			continue
		}
		f := &keptFolder{CacheMount: m, tool: tool, folder: folder, lock: locks[tool.ID+"/"+folder.ID]}
		f.group, f.key = folders.Key(folder, folders.Whose{Arch: strings.ReplaceAll(arch, "/", "-"), Owner: r.Owner + "\n" + m.Target, Recipe: string(recipe[:]), System: string(system[:])}, f.lock)
		k.all = append(k.all, f)
	}
	all := k.all
	k.all = nil
	for _, f := range all {
		if !f.folder.Pair || len(pair(all, f)) == 2 {
			k.all = append(k.all, f)
		}
	}
	return k
}

func (k *keeper) limits() folders.Limits {
	return folders.Limits{Bytes: k.j.Req.Folders.MaxBytes, Files: k.j.Req.Folders.MaxFiles}
}

// pair are the folders that are filled together with f: those of its tool next to it.
func pair(all []*keptFolder, f *keptFolder) (out []*keptFolder) {
	for _, o := range all {
		if o.folder.Pair && o.tool.ID == f.tool.ID && path.Dir(o.Target) == path.Dir(f.Target) {
			out = append(out, o)
		}
	}
	return out
}

// late names the limit when that is why: the error itself says only that a program was
// killed.
func late(ctx context.Context, err error, ms int64, setting string) error {
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("it took longer than %s. Raise %s, or mount less", time.Duration(ms)*time.Millisecond, setting)
	}
	return err
}

// fill unpacks an archive in each empty folder that has one.
func (k *keeper) fill(ctx context.Context, emit func(*builderv1.BuildResponse)) {
	defer k.began()
	if len(k.all) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(k.j.Req.Folders.RestoreMs)*time.Millisecond)
	defer cancel()
	slow := func(err error) error {
		return late(ctx, err, k.j.Req.Folders.RestoreMs, "toolcache.folders.fill_timeout")
	}
	have, err := diskUsage(ctx, k.j.Tools)
	in := filepath.Join(k.j.Dir, "fill")
	_ = step(emit, "folders-fill", "fill cache folders", func(log func(string)) error {
		if err != nil { // then nothing says which are empty, and a download for a full one is for nothing
			log("skipped: " + slow(err).Error())
			return nil
		}
		k.see(have)
		if err := os.MkdirAll(in, 0o750); err != nil {
			log("skipped: " + err.Error())
			return nil
		}
		defer func() { _ = os.RemoveAll(in) }()
		var got []*keptFolder
		exact := map[*keptFolder]bool{}
		for _, f := range k.all {
			if !f.cold || f.folder.Pair && slices.ContainsFunc(pair(k.all, f), func(o *keptFolder) bool { return !o.cold }) {
				why := ""
				if f.folder.Compiled && !k.pure(f) {
					why = ". It may have what another Dockerfile, build argument or image compiled, so it is not stored for others until it was empty once"
				}
				log(f.name() + ": already on this machine" + why)
				continue
			}
			found, err := k.get(ctx, f, folders.ArchivePath(in, len(got)))
			switch {
			case err != nil:
				log(f.name() + ": not filled: " + slow(err).Error())
			case found == nil:
				log(f.name() + ": nothing kept yet")
			default:
				exact[f] = found.Exact
				got = append(got, f)
			}
		}
		if len(got) == 0 {
			return nil
		}
		res, err := k.run(ctx, in, "", got, folders.Job{})
		if err != nil {
			log("not filled: " + slow(err).Error())
			return nil
		}
		for i, f := range got {
			switch r := res[i]; {
			case r.Error != "":
				f.damaged = true
				log(f.name() + ": not filled: " + clean(r.Error))
			case r.Skipped:
				f.cold = false
				log(f.name() + ": already on this machine")
			default:
				f.filled = exact[f]
				log(fmt.Sprintf("%s: filled with %s", f.name(), size(int64(r.Bytes)))) //nolint:gosec // under the limit
			}
		}
		return nil
	})
}

// pureFolder is a folder with something compiled in it (folders.Folder.Compiled): group is
// the one it was empty for, until a build with another recipe, or other lockfiles when
// those count, used it. busy: how many builds use it now.
type pureFolder struct {
	group string
	busy  int
}

func (k *keeper) began() {
	k.b.pureMu.Lock()
	defer k.b.pureMu.Unlock()
	for _, f := range slices.Concat(k.all, k.others) {
		if !f.folder.Compiled {
			continue
		}
		p := k.b.pure[k.place(f)]
		if f.cold && p.busy == 0 {
			p.group = f.group
		} else if p.group != f.group { // it has something of others in it, or will
			p.group = ""
		}
		p.busy++
		if k.b.pure == nil {
			k.b.pure = map[string]pureFolder{}
		}
		k.b.pure[k.place(f)] = p
	}
}

func (k *keeper) ended() {
	k.b.pureMu.Lock()
	defer k.b.pureMu.Unlock()
	for _, f := range slices.Concat(k.all, k.others) {
		if p := k.b.pure[k.place(f)]; f.folder.Compiled {
			p.busy--
			if k.b.pure[k.place(f)] = p; p.busy == 0 && (p.group == "" || k.j.Tools.Isolated) { // nothing to remember
				delete(k.b.pure, k.place(f))
			}
		}
	}
}

func (k *keeper) pure(f *keptFolder) bool {
	k.b.pureMu.Lock()
	defer k.b.pureMu.Unlock()
	return k.b.pure[k.place(f)].group == f.group
}

// place is where a folder is: in which BuildKit, under which name.
func (k *keeper) place(f *keptFolder) string { return k.j.Tools.Addr + " " + k.ns + "/" + f.ID }

// aFolder is more than BuildKit counts for an empty one, which a build leaves that
// mounts it and does not use it.
const aFolder = 16 << 10

// see marks the folders that BuildKit does not have. One that is taken for empty and is
// not stays as it is: the helper looks again.
func (k *keeper) see(have []layers.Record) {
	for _, f := range k.all {
		name := fmt.Sprintf(" with id %q", k.ns+"/"+f.ID)
		f.cold = !slices.ContainsFunc(have, func(r layers.Record) bool { return r.Size >= aFolder && strings.HasSuffix(r.Description, name) })
	}
}

func (f *keptFolder) name() string { return f.tool.ID + " (" + f.Target + ")" }

func (k *keeper) get(ctx context.Context, f *keptFolder, to string) (*folders.Found, error) {
	w, err := os.Create(to) //nolint:gosec // in the build's scratch directory
	if err != nil {
		return nil, err
	}
	most, short := k.j.Req.Folders.MaxBytes, false
	if free, err := freeBytes(filepath.Dir(to)); err == nil && free/3 < most {
		most, short = free/3, true // the archive, BuildKit's copy of it, and what is in it
	}
	found, err := k.client.Get(ctx, f.tool.ID, f.group, f.key, w, most)
	if short && errors.Is(err, folders.ErrTooBig) {
		err = errors.New("this machine's disk has too little room for it")
	}
	return found, errors.Join(err, w.Close())
}

// due says whether a folder is stored after the build: the gateway has no archive for
// it, or an old one of a folder whose content no lockfile says. It is asked now, as most
// builds have warm folders and need not wait for the answer before they begin.
func (k *keeper) due(ctx context.Context, f *keptFolder, now time.Time) (bool, error) {
	if until, ok := k.b.unkept.Load(k.try(f)); ok && now.Before(until.(time.Time)) {
		return false, nil
	}
	if f.folder.Compiled && !k.pure(f) {
		return false, nil
	}
	if f.damaged {
		return true, nil
	}
	if f.filled && !f.folder.Own {
		return false, nil
	}
	found, err := k.client.Stat(ctx, f.tool.ID, f.group, f.key)
	return err == nil && f.folder.Due(f.key, found, time.Duration(k.j.Req.Folders.RefreshMs)*time.Millisecond, now), err
}

// try is what is not tried again soon when it fails: with other limits it is.
func (k *keeper) try(f *keptFolder) string {
	return fmt.Sprint(k.ns, "/", f.ID, " ", f.key, " ", k.limits(), k.j.Req.Folders.SaveMs)
}

// failed remembers that a folder is too large to be stored, or takes too long: trying
// would cost every build the same minute. Anything else the next build tries again.
func (k *keeper) failed(f *keptFolder, now time.Time) (until time.Time) {
	k.b.unkept.Range(func(key, at any) bool {
		if now.After(at.(time.Time)) {
			k.b.unkept.Delete(key)
		}
		return true
	})
	until = now.Add(time.Duration(k.j.Req.Folders.RefreshMs) * time.Millisecond)
	k.b.unkept.Store(k.try(f), until)
	return until
}

// keep stores the folders that are due, one after the other: what stops one stops no other.
func (k *keeper) keep(ctx context.Context, emit func(*builderv1.BuildResponse)) {
	if len(k.all) == 0 {
		return
	}
	build, most, setting := ctx, int64(k.j.Req.Folders.SaveMs), "toolcache.folders.keep_timeout"
	if at, ok := ctx.Deadline(); ok { // the image is there: what is left of the build's time is for handing it over
		if left := time.Until(at).Milliseconds() / 2; left < most {
			most, setting = left, "deploy.build.timeout"
		}
	}
	if most < 1000 {
		k.b.Env.Logger.Warn("the build's time is over: its cache folders are not kept", "build", k.j.Req.BuildId)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(most)*time.Millisecond)
	defer cancel()
	var due []*keptFolder
	said := map[string]bool{}
	for _, f := range k.all {
		yes, err := k.due(ctx, f, time.Now())
		if yes {
			due = append(due, f)
		} else if err != nil && !said[err.Error()] {
			said[err.Error()] = true
			k.b.Env.Logger.Warn("the tool cache did not say what it has: the folders of this build are not kept", "build", k.j.Req.BuildId, "err", err)
		}
	}
	if len(due) == 0 {
		return
	}
	_ = step(emit, "folders-keep", "keep cache folders for other builds", func(log func(string)) error {
		for _, f := range due {
			if ctx.Err() != nil {
				log(f.name() + ": not kept: there was no time left. The next build tries it")
				continue
			}
			r, err := k.store(ctx, f)
			switch {
			case err != nil:
				why, big := late(ctx, err, most, setting).Error(), errors.Is(err, folders.ErrTooBig) || errors.Is(err, folders.ErrRefused)
				if build.Err() == nil && (big || errors.Is(ctx.Err(), context.DeadlineExceeded) && most == int64(k.j.Req.Folders.SaveMs)) { // else somebody stopped the build, or it is not the folder's fault
					why += ". Tried again after " + k.failed(f, time.Now()).UTC().Format("2006-01-02 15:04 UTC")
				}
				log(f.name() + ": not kept: " + why)
			case r.Skipped:
				log(f.name() + ": the build left nothing in it to keep")
			case r.Less:
				log(fmt.Sprintf("%s: kept, %s. Only the newest in it: all of it is over the limit (toolcache.folders.max_bytes, toolcache.folders.max_files) or this disk's room", f.name(), size(int64(r.Archive)))) //nolint:gosec // a file's size
			default:
				log(fmt.Sprintf("%s: kept, %s", f.name(), size(int64(r.Archive)))) //nolint:gosec // a file's size
			}
		}
		return nil
	})
}

var errOthers = errors.New("a build with another image began to use it")

var errNoRoom = errors.New("this machine's disk has too little room to pack it. Free some, or clear the build cache")

// store packs one folder and hands it in.
func (k *keeper) store(ctx context.Context, f *keptFolder) (folders.Result, error) {
	in, out := filepath.Join(k.j.Dir, "keep"), filepath.Join(k.j.Dir, "kept")
	defer func() { _, _ = os.RemoveAll(in), os.RemoveAll(out) }()
	if err := os.MkdirAll(in, 0o750); err != nil {
		return folders.Result{}, err
	}
	job, short := folders.Job{Save: true, Limits: k.limits()}, false
	if free, err := freeBytes(k.j.Dir); err == nil && free/3 < job.Limits.Bytes { // as in get
		job.Limits.Bytes, short = free/3, true
	}
	res, err := k.run(ctx, in, out, []*keptFolder{f}, job)
	if err != nil {
		return folders.Result{}, err
	}
	switch r := res[0]; {
	case r.TooBig && short:
		return r, errNoRoom
	case r.TooBig:
		return r, folders.ErrTooBig
	case r.Error != "":
		return r, errors.New(clean(r.Error))
	case r.Skipped:
		return r, nil
	case f.folder.Compiled && !k.pure(f): // since it was asked
		return r, errOthers
	default:
		return r, k.put(ctx, f, out, 0)
	}
}

// heal is for a build that failed: in a folder that is another user's or open to all
// (uid=, mode=), something that it may not write would fail every build after it as well.
func (k *keeper) heal(ctx context.Context, emit func(*builderv1.BuildResponse)) {
	var fs []*keptFolder
	for _, f := range k.all {
		if strings.Contains(f.Options, "id=") || strings.Contains(f.Options, "mode=") {
			fs = append(fs, f)
		}
	}
	if len(fs) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(k.j.Req.Folders.RestoreMs)*time.Millisecond)
	defer cancel()
	in := filepath.Join(k.j.Dir, "heal")
	if ctx.Err() != nil || os.MkdirAll(in, 0o750) != nil {
		return
	}
	defer func() { _ = os.RemoveAll(in) }()
	res, err := k.run(ctx, in, "", fs, folders.Job{Heal: true})
	if err != nil {
		k.b.Env.Logger.Warn("the owners in the cache folders of a failed build were not looked at", "build", k.j.Req.BuildId, "err", err)
		return
	}
	var said []string
	for i, f := range fs {
		if n := res[i].Healed; n > 0 {
			said = append(said, fmt.Sprintf("%s: %d entries belonged to another user or were closed to this one, and can be used now. If the build failed because it may not write there, build again", f.name(), n))
		}
	}
	if len(said) > 0 {
		_ = step(emit, "folders-heal", "repair cache folders", func(log func(string)) error {
			for _, s := range said {
				log(s)
			}
			return nil
		})
	}
}

func (k *keeper) put(ctx context.Context, f *keptFolder, out string, i int) error {
	a, n, err := folders.OpenArchive(out, i)
	if err != nil {
		return err
	}
	defer func() { _ = a.Close() }()
	return k.client.Put(ctx, f.tool.ID, f.group, f.key, a, n)
}

// steps are what the layers of the folders are found by (core/layers.Join).
func (k *keeper) steps() (out []string) {
	for _, f := range k.all {
		out = append(out, "RUN --mount=type=cache,target="+f.Target+" "+helperPath)
	}
	return out
}

// Where the helper's step has things. BuildKit describes a cache mount by the step
// that made it, so the path says what it was.
const helperDir, helperPath, helperOut = "/kild", "/kild/fill-cache-folders", "/kild-out"

// run has the helper do job with fs. The archives are in in, or go to out.
func (k *keeper) run(ctx context.Context, in, out string, fs []*keptFolder, job folders.Job) ([]folders.Result, error) {
	if err := unzipHelper(filepath.Join(in, path.Base(helperPath))); err != nil {
		return nil, err
	}
	if job.Nonce = rand.Text(); job.Limits.Bytes == 0 {
		job.Limits = k.limits()
	}
	df := "FROM scratch AS run\nRUN --network=none --mount=type=bind,target=" + helperDir
	for i, f := range fs {
		m := folders.Mount{Dir: path.Join("/", f.Target), Tool: f.tool.ID, Folder: f.folder.ID, At: f.Target, Want: f.lock.Want, Owned: strings.Contains(f.Options, "id=")}
		if f.folder.Pair {
			m.Pair = f.tool.ID + path.Dir(f.Target)
		}
		if slices.ContainsFunc(job.Folders, func(o folders.Mount) bool {
			return strings.HasPrefix(o.Dir+"/", m.Dir+"/") || strings.HasPrefix(m.Dir+"/", o.Dir+"/")
		}) || strings.HasPrefix(m.Dir, helperDir) {
			m.Dir = fmt.Sprintf("/mounts/%d", i) // a mount in a mount would leave a folder in it
		}
		job.Folders = append(job.Folders, m)
		df += " --mount=type=cache,id=" + f.ID + ",target=" + m.Dir + f.Options
	}
	df += fmt.Sprintf(" [%q, %q, %q]\nFROM scratch\nCOPY --from=run %s /\n", helperPath, helperDir, helperOut, helperOut)
	if err := folders.WriteJob(in, job); err != nil {
		return nil, err
	}
	conf := in + ".dockerfile"
	if err := os.MkdirAll(conf, 0o750); err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(conf) }()
	if err := os.WriteFile(filepath.Join(conf, "Dockerfile"), []byte(df), 0o600); err != nil {
		return nil, err
	}
	if out == "" {
		out = in + ".out"
		defer func() { _ = os.RemoveAll(out) }()
	}
	if _, err := buildctl(ctx, k.j.Tools, "build", "--progress", "plain", "--frontend", "dockerfile.v0", "--local", "context="+in, "--local", "dockerfile="+conf,
		"--opt", "build-arg:BUILDKIT_CACHE_MOUNT_NS="+k.ns, "--output", "type=local,dest="+out); err != nil {
		return nil, err
	}
	return folders.ReadResults(out, len(fs))
}

// unzipHelper writes the helper for BuildKit's processor, which is this machine's.
func unzipHelper(to string) error {
	z, err := foldersBin.Open("foldersbin/kild-folders-" + runtime.GOARCH + ".gz")
	if err != nil {
		return errors.New("this build of Kild lacks the helper for it (just kild-folders builds it)")
	}
	defer func() { _ = z.Close() }()
	r, err := gzip.NewReader(z)
	if err != nil {
		return err
	}
	w, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755) //nolint:gosec // a program, in the build's scratch directory
	if err != nil {
		return err
	}
	_, err = io.Copy(w, r) //nolint:gosec // our own
	return errors.Join(err, w.Close())
}

// clean makes one printable line of what a BuildKit nobody trusts may have said.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	return s[:min(len(s), 300)]
}
