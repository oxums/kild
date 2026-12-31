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
	group, key string
	cold       bool
	found      *folders.Found // what the gateway has under key; nil: nothing
	asked      bool           // the gateway said so
}

// keeper fills the folders of one build and stores them.
type keeper struct {
	b      *Builder
	j      *Job
	client folders.Client
	ns     string
	all    []*keptFolder
}

// keeper is nil when nothing of the build can be kept.
func (b *Builder) keeper(j *Job) *keeper {
	r, ns := j.Req.GetFolders(), MountNamespace(j.Req.GetCache())
	if r.GetUrl() == "" || ns == "" || j.Req.GetCache().GetDisabled() || j.Tools.Isolated && !j.Tools.CacheKeys {
		return nil
	}
	k := &keeper{b: b, j: j, ns: ns, client: folders.Client{Base: r.Url, Token: r.Token}}
	arch := strings.TrimPrefix(strings.Join(j.Req.Platforms, "_"), "linux/")
	if arch == "" {
		arch = runtime.GOARCH
	}
	var locks map[string]string
	for _, m := range j.Mounts {
		if strings.HasPrefix(m.ID, "kild-fn-") || strings.HasPrefix(m.ID, "kild-wasm-") {
			continue // Functions says itself who shares those
		}
		tool, folder, ok := folders.Find(m.Target)
		if !ok || !slices.Contains(r.Tools, tool.ID) || slices.ContainsFunc(k.all, func(f *keptFolder) bool { return f.ID == m.ID }) {
			continue
		}
		if locks == nil {
			locks = folders.Locks(j.Checkout.Root)
		}
		if folder.Own && locks[tool.ID] == "" { // /app/target is Maven's as well
			continue
		}
		f := &keptFolder{CacheMount: m, tool: tool, folder: folder}
		f.group, f.key = folders.Key(folder, strings.ReplaceAll(arch, "/", "-"), r.Owner+"\n"+m.Target, locks[tool.ID])
		k.all = append(k.all, f)
	}
	if len(k.all) == 0 {
		return nil
	}
	return k
}

func (k *keeper) limits() folders.Limits {
	return folders.Limits{Bytes: k.j.Req.Folders.MaxBytes, Files: k.j.Req.Folders.MaxFiles}
}

// fill unpacks an archive in each empty folder that has one.
func (k *keeper) fill(ctx context.Context, emit func(*builderv1.BuildResponse)) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(k.j.Req.Folders.RestoreMs)*time.Millisecond)
	defer cancel()
	have, err := diskUsage(ctx, k.j.Tools)
	if err != nil {
		k.b.Env.Logger.Debug("could not see which cache folders are empty", "build", k.j.Req.BuildId, "err", err)
	}
	k.see(have)
	in := filepath.Join(k.j.Dir, "fill")
	_ = step(emit, "folders-fill", "fill cache folders", func(log func(string)) error {
		if err := os.MkdirAll(in, 0o750); err != nil {
			log("skipped: " + err.Error())
			return nil
		}
		defer func() { _ = os.RemoveAll(in) }()
		var got []*keptFolder
		for _, f := range k.all {
			if !f.cold {
				f.found, err = k.client.Stat(ctx, f.tool.ID, f.group, f.key)
				f.asked = err == nil
				log(f.name() + ": already on this machine")
				continue
			}
			found, err := k.get(ctx, f, folders.ArchivePath(in, len(got)))
			switch {
			case err != nil:
				log(f.name() + ": not filled: " + err.Error())
			case found == nil:
				f.asked = true
				log(f.name() + ": nothing kept yet")
			default:
				if f.asked = true; found.Exact {
					f.found = found
				}
				got = append(got, f)
			}
		}
		if len(got) == 0 {
			return nil
		}
		res, err := k.run(ctx, in, "", got, false)
		if err != nil {
			log("not filled: " + err.Error())
			return nil
		}
		for i, f := range got {
			switch r := res[i]; {
			case r.Error != "":
				f.found = nil // a damaged one is replaced
				log(f.name() + ": not filled: " + clean(r.Error))
			case r.Skipped:
				log(f.name() + ": already on this machine")
			default:
				log(fmt.Sprintf("%s: filled with %s", f.name(), size(int64(r.Bytes)))) //nolint:gosec // under the limit
			}
		}
		return nil
	})
}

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

// due are the folders to store after the build: those the gateway has no archive
// for, and old ones of a folder whose content no lockfile says.
func (k *keeper) due(now time.Time) (out []*keptFolder) {
	for _, f := range k.all {
		if until, ok := k.b.unkept.Load(k.try(f)); ok && now.Before(until.(time.Time)) {
			continue
		}
		if f.asked && f.folder.Due(f.key, f.found, time.Duration(k.j.Req.Folders.RefreshMs)*time.Millisecond, now) {
			out = append(out, f)
		}
	}
	return out
}

// try is what is not tried again soon when it fails: with other limits it is.
func (k *keeper) try(f *keptFolder) string {
	return fmt.Sprint(k.ns, "/", f.ID, " ", f.key, " ", k.limits(), k.j.Req.Folders.SaveMs)
}

// failed remembers that a folder could not be stored. Packing one that is too large
// would cost every build the same minute.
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

// keep stores the folders that are due.
func (k *keeper) keep(ctx context.Context, emit func(*builderv1.BuildResponse)) {
	due := k.due(time.Now())
	if len(due) == 0 {
		return
	}
	build := ctx
	ctx, cancel := context.WithTimeout(ctx, time.Duration(k.j.Req.Folders.SaveMs)*time.Millisecond)
	defer cancel()
	in, out := filepath.Join(k.j.Dir, "keep"), filepath.Join(k.j.Dir, "kept")
	_ = step(emit, "folders-keep", "keep cache folders for other builds", func(log func(string)) error {
		defer func() { _, _ = os.RemoveAll(in), os.RemoveAll(out) }()
		if err := os.MkdirAll(in, 0o750); err != nil {
			log("skipped: " + err.Error())
			return nil
		}
		fail := func(f *keptFolder, why string) {
			if build.Err() == nil { // else somebody stopped the build
				why += ". Tried again after " + k.failed(f, time.Now()).UTC().Format("2006-01-02 15:04 UTC")
			}
			log(f.name() + ": not kept: " + why)
		}
		res, err := k.run(ctx, in, out, due, true)
		if err != nil {
			for _, f := range due {
				fail(f, err.Error())
			}
			return nil
		}
		for i, f := range due {
			switch r := res[i]; {
			case r.Error != "":
				fail(f, clean(r.Error))
			case r.Skipped:
				log(f.name() + ": the build left nothing in it")
			default:
				if err := k.put(ctx, f, out, i); err != nil {
					fail(f, err.Error())
				} else {
					log(fmt.Sprintf("%s: kept, %s", f.name(), size(int64(r.Archive)))) //nolint:gosec // a file's size
				}
			}
		}
		return nil
	})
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

// run has the helper do its job with fs. The archives are in in, or go to out.
func (k *keeper) run(ctx context.Context, in, out string, fs []*keptFolder, save bool) ([]folders.Result, error) {
	if err := unzipHelper(filepath.Join(in, path.Base(helperPath))); err != nil {
		return nil, err
	}
	job := folders.Job{Save: save, Nonce: rand.Text(), Limits: k.limits()}
	df := "FROM scratch AS run\nRUN --network=none --mount=type=bind,target=" + helperDir
	for i, f := range fs {
		m := folders.Mount{Dir: path.Join("/", f.Target), Tool: f.tool.ID, Folder: f.folder.ID, At: f.Target}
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
