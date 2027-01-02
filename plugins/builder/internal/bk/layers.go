package bk

// The layers BuildKit keeps (D395). `buildctl du` lists them; which service
// made one is worked out after each build (core/layers.Join) and remembered in
// layers.json next to the daemon's state, so that the list is there while the
// daemon is not running.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/layers"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

const (
	mainCache = "main"
	// A build is needed again only while another one that ran beside it goes on.
	keepBuilds = 200
	partSize   = 500 // layers in one message
	// BuildKit lets go of a build's layers, and writes down when, a moment after
	// the build has ended. Until then its time is not over: they would be
	// nobody's, or those of a build that ran beside it.
	releaseLimit = 3 * time.Second
	releasePoll  = 200 * time.Millisecond
)

// ledger is what is remembered of one cache.
type ledger struct {
	Read    time.Time       `json:"read"`
	Records []layers.Record `json:"records"`
	Builds  []layers.Build  `json:"builds"`
}

func ledgerFile(dir string) string { return filepath.Join(dir, "layers.json") }

func readLedger(dir string) (l ledger) {
	if b, err := os.ReadFile(ledgerFile(dir)); err == nil && json.Unmarshal(b, &l) != nil {
		return ledger{} // cut off by a full disk: the next build writes a new one
	}
	return l
}

func (l *ledger) write(dir string) error {
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	tmp := ledgerFile(dir) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o640); err != nil {
		return fmt.Errorf("write %s: %w", tmp, diskHint(err))
	}
	return os.Rename(tmp, ledgerFile(dir))
}

// add joins what BuildKit has now to the services, with a build that just ended.
func (l *ledger) add(records []layers.Record, ended *layers.Build, running []layers.Build, now time.Time, keepUses int) {
	known, mixed := make(map[string][]layers.Use, len(l.Records)), map[string]bool{}
	for _, r := range l.Records {
		if len(r.Owners) > 0 {
			known[r.ID] = r.Owners
		}
		if r.Mixed {
			mixed[r.ID] = true
		}
	}
	for i := range records {
		records[i].Mixed = mixed[records[i].ID]
	}
	if ended != nil {
		l.Builds = append(l.Builds, *ended)
	}
	l.Builds = l.Builds[max(0, len(l.Builds)-keepBuilds):]
	layers.Join(records, known, append(slices.Clone(l.Builds), running...), keepUses)
	l.Records, l.Read = records, now
}

// update reads the layers of the daemon at t and saves them in dir.
func (b *Builder) update(ctx context.Context, t Tools, dir string, ended *layers.Build) (ledger, error) {
	unlock, err := lockFile(filepath.Join(dir, "layers.lock"))
	if err != nil {
		return ledger{}, err
	}
	defer unlock()
	l, lost := readLedger(dir), marks(dir, false)
	for _, m := range lost { // of a Kild that ended in the middle of a build, which used layers all the same
		if gone, ok := readMark(m); ok {
			gone.End, gone.Unread = time.Now(), true
			l.Builds = append(l.Builds, gone)
		}
	}
	save := func() error {
		if err := l.write(dir); err != nil {
			return err
		}
		for _, m := range lost {
			_ = os.Remove(m)
		}
		return nil
	}
	others := func() []layers.Build { // the mark of ended is still there, so that no other build's update misses it
		return slices.DeleteFunc(runningBuilds(dir), func(r layers.Build) bool { return ended != nil && r.ID == ended.ID })
	}
	if ended != nil {
		ended.Done = ended.End
		ended.End = ended.End.Add(releaseLimit) // unless the list says that it was sooner
	}
	alone := ended != nil && len(others()) == 0
	var now time.Time
	var records []layers.Record
	for {
		now = time.Now() // before the list: a build that starts now is not in it
		if records, err = diskUsage(ctx, t); err != nil {
			if ended != nil { // so that the layers it used are not taken for another's later
				ended.Unread = true
				l.Builds = append(l.Builds, *ended)
				_ = save()
			}
			return l, err
		}
		if !alone || !time.Now().Before(ended.End) {
			break
		}
		if !slices.ContainsFunc(records, func(r layers.Record) bool { return r.InUse }) {
			ended.End = time.Now()
			break
		}
		time.Sleep(releasePoll)
	}
	l.add(records, ended, others(), now, max(2, b.Conf().LayerServices)) // with one a shared layer would look like one of its own
	return l, save()
}

func diskUsage(ctx context.Context, t Tools) ([]layers.Record, error) {
	out, err := buildctl(ctx, t, "du", "--format", "{{json .}}")
	if err != nil {
		return nil, fmt.Errorf("BuildKit did not list its layers: %w", err)
	}
	return parseUsage(out)
}

func buildctl(ctx context.Context, t Tools, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, t.Buildctl, append([]string{"--addr", t.Addr}, args...)...) //nolint:gosec // pinned binary; arguments built here
	group(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, lastLine(stderr.String()))
	}
	return out, nil
}

// parseUsage reads a list of records, or one record in each line as prune writes them.
func parseUsage(out []byte) ([]layers.Record, error) {
	var all []layers.Record
	for d := json.NewDecoder(bytes.NewReader(out)); ; {
		var raw json.RawMessage
		if err := d.Decode(&raw); errors.Is(err, io.EOF) {
			return all, nil
		} else if err != nil {
			return nil, fmt.Errorf("BuildKit's list of layers could not be read: %w", err)
		}
		if bytes.HasPrefix(raw, []byte("{")) {
			raw = slices.Concat([]byte("["), raw, []byte("]"))
		}
		var rs []layers.Record
		if err := json.Unmarshal(raw, &rs); err != nil {
			return nil, fmt.Errorf("BuildKit's list of layers could not be read: %w", err)
		}
		all = append(all, rs...)
	}
}

// runningBuilds are the builds on the shared daemon now (see inflight).
func runningBuilds(work string) (out []layers.Build) {
	for _, m := range marks(work, true) {
		if b, ok := readMark(m); ok {
			out = append(out, b)
		}
	}
	return out
}

func readMark(file string) (b layers.Build, ok bool) {
	raw, err := os.ReadFile(file)
	return b, err == nil && json.Unmarshal(raw, &b) == nil
}

// remember marks a build's layers as its own, and deletes what its service left
// behind (D481). The daemon still runs, and the build's own time is over, so
// this has one of its own.
func (b *Builder) remember(t Tools, ended layers.Build, dropBefore string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(max(1, b.Conf().LayerListSeconds))*time.Second)
	defer cancel()
	l, err := b.update(ctx, t, t.State, &ended)
	if err != nil {
		b.Env.Logger.Warn("could not read the build cache after a build, so its layers show as shared", "build", ended.ID, "err", err)
		return
	}
	if b.Conf().BuildkitAddress != "" {
		return // not Kild's
	}
	if beside(t, ended) {
		return // it may have found one of these a moment ago, and nothing says so before it ends: the next build deletes them
	}
	kinds, _ := layers.NewTable(nil)
	b.drop(ctx, t, ended.ID, layers.NewSet("", l.Records, kinds, l.Read).Stale(&ended, dropBefore))
}

// clearAfter deletes what only the service of a build that ended has here
// (D495). Another build may have found one of these a moment ago, and nothing
// says so before it ends, so this waits for those that run, for as long as a
// build may take.
func (b *Builder) clearAfter(t Tools, ended layers.Build) {
	if b.Conf().BuildkitAddress != "" {
		return // not Kild's
	}
	gone := func() bool {
		if beside(t, ended) {
			return false
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(max(1, b.Conf().LayerListSeconds))*time.Second)
		defer cancel()
		l, err := b.update(ctx, t, t.State, nil)
		if err != nil {
			b.Env.Logger.Warn("could not read the build cache after a build, so it was not cleared. Clear it in the service's Build settings", "build", ended.ID, "err", err)
			return true
		}
		if beside(t, ended) { // one began while BuildKit made the list, which takes a while
			return false
		}
		kinds, _ := layers.NewTable(nil)
		b.drop(ctx, t, ended.ID, layers.NewSet("", l.Records, kinds, l.Read).Alone(&ended))
		return true
	}
	for late := time.Now().Add(b.Conf().buildTimeout(0)); !gone(); time.Sleep(lookForOthers) {
		if time.Now().After(late) {
			b.Env.Logger.Warn("the build cache of a service was not cleared after its build, as other builds went on all the time. Clear it in the service's Build settings", "build", ended.ID)
			return
		}
	}
}

// beside says whether another build than b is on its daemon now.
func beside(t Tools, b layers.Build) bool {
	return slices.ContainsFunc(runningBuilds(t.State), func(r layers.Build) bool { return r.ID != b.ID })
}

const lookForOthers = 2 * time.Second

// drop deletes layers after a build.
func (b *Builder) drop(ctx context.Context, t Tools, build string, stale []*layers.Layer) {
	var err error
	for part := range slices.Chunk(stale, pruneAtOnce) {
		ids := make([]string, len(part))
		for i, l := range part {
			ids[i] = l.ID
		}
		if _, err = prune(ctx, t, ids); err != nil {
			break
		}
	}
	if len(stale) > 0 {
		b.Env.Logger.Info("deleted layers that only this service had, after its build", "build", build, "layers", len(stale), "err", err)
		if _, err := b.update(ctx, t, t.State, nil); err != nil {
			b.Env.Logger.Warn("could not read the build cache after deleting from it", "build", build, "err", err)
		}
	}
}

// pruneAtOnce keeps the command line of buildctl short.
const pruneAtOnce = 200

// prune deletes records by their ids, what stands on one before it.
func prune(ctx context.Context, t Tools, ids []string) ([]layers.Record, error) {
	args := []string{"prune", "--all", "--format", "{{json .}}"} // all: BuildKit's own records too, when they are named
	for _, id := range ids {
		args = append(args, "--filter", "id=="+id)
	}
	out, failed := buildctl(ctx, t, args...)
	gone, err := parseUsage(out)
	return gone, cmp.Or(failed, err)
}

// ---- the policy ----

// gcTOML is the core's policy as BuildKit's gcpolicy. Without one from the
// core the flags of start count. own is this builder's limit in bytes.
func gcTOML(p *builderv1.CachePolicy, own int64) string {
	var b strings.Builder
	for _, r := range p.GetRules() {
		b.WriteString("\n[[worker.oci.gcpolicy]]\n")
		if r.All {
			b.WriteString("  all = true\n")
		}
		if len(r.Filters) > 0 {
			f, _ := json.Marshal(r.Filters) // a list of strings is the same in TOML
			fmt.Fprintf(&b, "  filters = %s\n", f)
		}
		if r.MaxUsedBytes < 0 {
			r = proto.CloneOf(r)
			r.MaxUsedBytes = own
		}
		for _, n := range []struct {
			key string
			n   int64
		}{{"keepDuration", r.KeepSeconds}, {"maxUsedSpace", r.MaxUsedBytes}, {"minFreeSpace", r.MinFreeBytes}} {
			if n.n > 0 {
				fmt.Fprintf(&b, "  %s = %d\n", n.key, n.n)
			}
		}
	}
	return b.String()
}

func (c *Config) keepBytes() int64 { return int64(max(512, c.DaemonKeepStorageMB)) << 20 }

// ---- what changed in the source ----

const (
	maxChanged  = 50 // names sent to the core, which are more than anybody reads
	keepSources = 500
)

// fingerprint is a hash of each file of the build context. nil when it is
// larger than compareSourceMB or compareSourceFiles: the build waits for it.
func (c *Config) fingerprint(co *Checkout) map[string]string {
	if c.CompareSourceMB <= 0 {
		return nil
	}
	root, err := os.OpenRoot(co.Root)
	if err != nil {
		return nil
	}
	defer func() { _ = root.Close() }()
	out, left := map[string]string{}, int64(c.CompareSourceMB)<<20
	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		h := sha256.New()
		if d.Type()&fs.ModeSymlink != 0 {
			to, err := root.Readlink(p)
			if err != nil {
				return err
			}
			_, _ = io.WriteString(h, to)
		} else if d.Type().IsRegular() {
			f, err := root.Open(p)
			if err != nil {
				return err
			}
			n, err := io.Copy(h, io.LimitReader(f, left+1))
			_ = f.Close()
			if left -= n; err != nil || left < 0 || len(out) >= c.CompareSourceFiles {
				return errors.Join(err, errors.ErrUnsupported)
			}
		}
		out[p] = hex.EncodeToString(h.Sum(nil)[:8])
		return nil
	})
	if err != nil {
		return nil
	}
	return out
}

func changed(before, now map[string]string) []string {
	var out []string
	for p, h := range now {
		if before[p] != h {
			out = append(out, p)
		}
	}
	for p := range before {
		if _, ok := now[p]; !ok {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

// compareSource tells what is not as in the owner's last successful build, and remembers this one.
func compareSource(work, owner string, now map[string]string, res *builderv1.BuildResult) error {
	if owner == "" || now == nil {
		return nil
	}
	dir := filepath.Join(work, "sources")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(owner))
	file := filepath.Join(dir, hex.EncodeToString(sum[:12])+".json")
	var before map[string]string
	if b, err := os.ReadFile(file); err == nil && json.Unmarshal(b, &before) == nil {
		names := changed(before, now)
		res.ChangedFiles, res.ChangedFilesTotal, res.ChangedFilesKnown = names[:min(len(names), maxChanged)], uint32(len(names)), true //nolint:gosec // at most compareSourceFiles twice
	}
	b, err := json.Marshal(now)
	if err != nil {
		return err
	}
	if err := os.WriteFile(file+".tmp", b, 0o640); err != nil {
		return err
	}
	if err := os.Rename(file+".tmp", file); err != nil {
		return err
	}
	es, _ := os.ReadDir(dir) // of services that are gone
	if len(es) <= keepSources {
		return nil
	}
	age := func(e os.DirEntry) time.Time {
		if i, err := e.Info(); err == nil {
			return i.ModTime()
		}
		return time.Time{}
	}
	slices.SortFunc(es, func(a, b os.DirEntry) int { return age(a).Compare(age(b)) })
	for _, e := range es[:len(es)-keepSources] {
		_ = os.Remove(filepath.Join(dir, e.Name()))
	}
	return nil
}

// ---- the API ----

// caches are the ids and directories of what this machine keeps.
func (b *Builder) caches(work string) (out [][2]string) {
	if _, err := os.Stat(filepath.Join(work, "root")); err == nil {
		out = append(out, [2]string{mainCache, work})
	}
	for n := 0; ; n++ {
		id := "l" + strconv.Itoa(n)
		dir := filepath.Join(work, id)
		if _, err := os.Stat(dir); err != nil {
			return out
		}
		if _, err := os.Stat(filepath.Join(dir, "root")); err == nil {
			out = append(out, [2]string{id, dir})
		}
	}
}

func (b *Builder) mainTools(c *Config, work string) Tools {
	t := Tools{Buildctl: filepath.Join(work, "helpers", helperBuildKit.Name+"@"+helperBuildKit.Version, "buildctl"), Addr: "unix://" + filepath.Join(work, "run", "buildkitd.sock")}
	if c.BuildkitAddress != "" {
		t.Addr = c.BuildkitAddress
	}
	return t
}

func (b *Builder) ReadCaches(ctx context.Context, req *connect.Request[builderv1.ReadCachesRequest], stream *connect.ServerStream[builderv1.ReadCachesResponse]) error {
	c := b.Conf()
	work := c.workDir(b.Env.StateDir)
	limit := c.keepBytes()
	t := b.mainTools(c, work)
	if c.BuildkitAddress != "" {
		info := &builderv1.CacheInfo{Id: mainCache, Outside: true, ReadMs: time.Now().UnixMilli()}
		var records []layers.Record
		_, err := os.Stat(t.Buildctl)
		if err == nil {
			records, err = diskUsage(ctx, t)
		} else {
			err = errors.New("there is no buildctl yet, Kild downloads it with the first build")
		}
		if err != nil {
			info.ReadMs, info.Problem = 0, "The BuildKit at "+c.BuildkitAddress+" did not answer: "+err.Error()+". Start it, or clear buildkitAddress in Settings, Components, so that Kild starts one itself."
		} else {
			info.Running = true
		}
		return sendCache(stream, info, records)
	}
	for _, id := range b.caches(work) {
		info := &builderv1.CacheInfo{Id: id[0], LimitBytes: limit}
		first := func() bool { // of a Kild that did not write down its layers: once the daemon is started for it
			_, tried := b.firstRead.LoadOrStore(id[1], true)
			return !tried
		}
		var l ledger
		if id[0] == mainCache {
			info.Busy = len(runningBuilds(work)) > 0
			if _, err := os.Stat(t.Buildctl); err == nil {
				info.Running = probe(ctx, t) == nil
				if !info.Running && readLedger(work).Read.IsZero() && first() {
					_, release, err := b.Daemon.Ensure(ctx, c, b.Env.StateDir, req.Msg.Policy, nil)
					defer release()
					if info.Running = err == nil; err != nil {
						info.Problem = "BuildKit did not start, so the layers it has are not known: " + err.Error()
					}
				}
			}
			l = readLedger(work)
			if info.Running && (req.Msg.Fresh || l.Read.IsZero()) {
				fresh, err := b.update(ctx, t, work, nil)
				if err != nil {
					info.Problem = err.Error() + ". What you see is from the last time it did. Its log: " + filepath.Join(work, "buildkitd.log")
				} else {
					l = fresh
				}
			}
		} else {
			// By the daemon and not by the lock: a build that looks for a free cache at
			// this moment would take it for used.
			info.Running = slotDaemon(filepath.Join(id[1], "buildkitd.pid"), id[1]) > 0
			info.Busy = info.Running && !cleaning(id[1])
			if l = readLedger(id[1]); !info.Running && l.Read.IsZero() && first() {
				if t, stop, err := b.openSlot(ctx, c, id[1], req.Msg.Policy); err == nil {
					l, err = b.update(ctx, t, id[1], nil)
					stop()
					if err != nil {
						info.Problem = err.Error()
					}
				}
			}
		}
		if !info.Running { // what a build used when its daemon ended
			for i := range l.Records {
				l.Records[i].InUse = false
			}
		}
		if !l.Read.IsZero() {
			info.ReadMs = l.Read.UnixMilli()
		}
		if err := sendCache(stream, info, l.Records); err != nil {
			return err
		}
	}
	return nil
}

func sendCache(stream *connect.ServerStream[builderv1.ReadCachesResponse], info *builderv1.CacheInfo, records []layers.Record) error {
	if err := stream.Send(&builderv1.ReadCachesResponse{Part: &builderv1.ReadCachesResponse_Info{Info: info}}); err != nil {
		return err
	}
	for part := range slices.Chunk(records, partSize) {
		out := make([]*builderv1.CacheLayer, len(part))
		for i, r := range part {
			out[i] = &builderv1.CacheLayer{Id: r.ID, Parents: r.Parents, SizeBytes: r.Size, CreatedMs: ms(r.Created), LastUsedMs: ms(r.LastUsed),
				Uses: uint32(max(0, r.Uses)), InUse: r.InUse, Type: r.Type, Description: r.Description, MaybeShared: r.Mixed} //nolint:gosec // a count
			for _, u := range r.Owners {
				out[i].UsedBy = append(out[i].UsedBy, &builderv1.CacheUse{Owner: string(u.Owner), BuildId: u.Build, AtMs: ms(u.At), OwnKey: u.Key})
			}
		}
		if err := stream.Send(&builderv1.ReadCachesResponse{Part: &builderv1.ReadCachesResponse_Layers{Layers: &builderv1.CacheLayers{Layers: out}}}); err != nil {
			return err
		}
	}
	return nil
}

func ms(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// layerID is what goes into a filter of buildctl, where a comma or an operator would change its meaning.
var layerID = regexp.MustCompile(`^[A-Za-z0-9:_-]{1,128}$`)

func (b *Builder) PruneCache(ctx context.Context, req *connect.Request[builderv1.PruneCacheRequest]) (*connect.Response[builderv1.PruneCacheResponse], error) {
	c, r := b.Conf(), req.Msg
	fail := func(code connect.Code, format string, a ...any) (*connect.Response[builderv1.PruneCacheResponse], error) {
		return nil, connect.NewError(code, fmt.Errorf(format, a...))
	}
	if c.BuildkitAddress != "" {
		return fail(connect.CodeFailedPrecondition, "the BuildKit at %s (buildkitAddress) is not Kild's, so Kild deletes nothing there. Run buildctl --addr %s prune where it runs", c.BuildkitAddress, c.BuildkitAddress)
	}
	for _, id := range r.Ids {
		if !layerID.MatchString(id) {
			return fail(connect.CodeInvalidArgument, "%.80q is not the id of a layer", id)
		}
	}
	work := c.workDir(b.Env.StateDir)
	have := b.caches(work)
	i := slices.IndexFunc(have, func(k [2]string) bool { return k[0] == r.Cache })
	if i < 0 {
		return fail(connect.CodeNotFound, "this machine has no cache %.40q any more. Reload the page", r.Cache)
	}
	dir := have[i][1]
	var t Tools
	if r.Cache == mainCache {
		var release func()
		var err error
		if t, release, err = b.Daemon.Ensure(ctx, c, b.Env.StateDir, r.Policy, nil); err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, err)
		}
		defer release()
	} else {
		var stop func()
		var err error
		if t, stop, err = b.openSlot(ctx, c, dir, r.Policy); err != nil {
			return nil, err
		}
		defer stop()
	}
	gone, failed := prune(ctx, t, r.Ids)
	// Without the caller's time, which may be what ran out: the list says what is left.
	after, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Duration(max(1, c.LayerListSeconds))*time.Second)
	defer cancel()
	if _, err := b.update(after, t, dir, nil); err != nil {
		b.Env.Logger.Warn("could not read the build cache after deleting from it", "cache", r.Cache, "err", err)
	}
	if failed != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("BuildKit did not delete all of the layers: %w. Its log: %s", failed, filepath.Join(dir, "buildkitd.log")))
	}
	res := &builderv1.PruneCacheResponse{}
	for _, g := range gone {
		res.Deleted, res.FreedBytes = append(res.Deleted, g.ID), res.FreedBytes+g.Size
	}
	return connect.NewResponse(res), nil
}

// openSlot starts the daemon of builds with limits to read or delete its
// layers. A build that comes meanwhile waits for it (freeSlot).
func (b *Builder) openSlot(ctx context.Context, c *Config, dir string, p *builderv1.CachePolicy) (t Tools, stop func(), err error) {
	release, err := tryLock(filepath.Join(dir, "lock"))
	if err != nil {
		return t, nil, connect.NewError(connect.CodeUnavailable, err)
	}
	if release == nil {
		return t, nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("a build uses this cache right now. Try again when it has ended"))
	}
	_ = os.WriteFile(cleaningMark(dir), nil, 0o640) // without it that build starts with an empty cache, which is only slower
	t, stop, err = b.Daemon.slot(ctx, c, b.Env.StateDir, dir, func() {
		_ = os.Remove(cleaningMark(dir))
		release()
	}, gcTOML(p, c.keepBytes()), func(int) error { return nil })
	if err != nil {
		return t, nil, connect.NewError(connect.CodeUnavailable, err)
	}
	return t, stop, nil
}

func cleaningMark(dir string) string { return filepath.Join(dir, "cleaning") }

func cleaning(dir string) bool {
	_, err := os.Stat(cleaningMark(dir))
	return err == nil
}

// store is Capabilities.cache_store.
func (b *Builder) store() string {
	if runtime.GOOS != "linux" {
		return ""
	}
	c := b.Conf()
	if c.BuildkitAddress != "" {
		return c.BuildkitAddress
	}
	return c.workDir(b.Env.StateDir)
}
