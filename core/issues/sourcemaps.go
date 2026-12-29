package issues

// Source maps: which built file came from which code (D384). They are the owner's source code, so they are kept
// beside the errors and never where a visitor could ask for them, and they go when their deployment does.
//
// They are read once, after a deployment went live, out of its image or its site, for services that take errors
// from SDKs. The map of a file is found by its Debug ID, which the build tools of SDKs write into both, or else by
// the end of its path: the build put a hash into most names, so a page opened before the last deploy finds its own.
// Nothing named inside of a map is ever opened or fetched.

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/issues/sourcemap"
	"github.com/lu2000luk/kild/core/projdb"
)

// Where a map's file is (maps.store).
const (
	mapOwn  = "maps"
	mapSite = "static"
)

const (
	mapsPerEvent = 8    // files of one event that are looked up
	mapCacheMax  = 4096 // places remembered
)

// MapFile is the source map of one built file.
type MapFile struct {
	Path string // of the built file
	Hash string
	Site bool // it is a file of a static site, not one put stored
	Size int64
}

// SourceMap is a source map of a deployment, as the API lists it.
type SourceMap struct {
	Path    string `json:"path" doc:"The built file it is for."`
	Bytes   int64  `json:"bytes"`
	DebugID string `json:"debugId,omitempty"`
}

var (
	// ErrMap: this is no source map, or its name is none.
	ErrMap = errors.New("not a source map")
	// ErrMapsFull: the deployment has as many as it may.
	ErrMapsFull = errors.New("the source maps of this deployment are over the limit")
)

type mapJob struct{ service, dep string }

// mapWait is a deployment whose source maps are to be read.
type mapWait struct {
	mapJob
	on      bool   // it is being read
	project string // once known
}

// mapState is what waits to be read, and what was found lately.
type mapState struct {
	mu    sync.Mutex
	jobs  []*mapWait
	wake  chan struct{}
	files sync.Mutex // held while files without a row are removed, and while rows are written

	// Only runSDK's goroutine uses these.
	cache map[placeKey]placeAt
	reads *Buckets
}

// spot is a place in a built file, and what the function there is called in it.
type spot struct {
	sourcemap.Position
	name string
}

type placeKey struct {
	hash string
	at   spot
}

type placeAt struct {
	sourcemap.Place
	keeps bool   // the built name is one of the original file: the build left it alone
	none  string // why there is no place
}

func (m *mapState) init() {
	m.wake, m.cache, m.reads = make(chan struct{}, 1), map[placeKey]placeAt{}, NewBuckets(1000)
}

func (m *mapState) busy(service string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.ContainsFunc(m.jobs, func(j *mapWait) bool { return j.service == service })
}

// Takes reports whether a service takes errors from SDKs.
func (s *Service) Takes(service string) bool { return s.o.HasKey != nil && s.o.HasKey(service) }

// Deployed says that a deployment went live, or that its service takes errors from SDKs from now on. It never blocks.
func (s *Service) Deployed(service, dep string) {
	m := &s.maps
	m.mu.Lock()
	if j := (mapJob{service, dep}); !slices.ContainsFunc(m.jobs, func(x *mapWait) bool { return x.mapJob == j }) {
		m.jobs = append(m.jobs, &mapWait{mapJob: j})
	}
	m.mu.Unlock()
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// runMaps reads source maps until ctx ends.
func (s *Service) runMaps(ctx context.Context) {
	clean := time.NewTicker(time.Hour)
	defer clean.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.maps.wake:
			s.readMaps(ctx)
		case <-clean.C:
			for _, p := range s.o.DB.Projects(File) {
				if err := s.sweepMaps(ctx, p); err != nil && ctx.Err() == nil {
					s.o.Log.Warn("old source maps of a project were not removed; the next hour tries again", "project", p, "err", err)
				}
			}
		}
	}
}

// readMaps reads all that wait, a few at a time and one of each project: somebody's large images hold up only their own.
func (s *Service) readMaps(ctx context.Context) {
	m := &s.maps
	ended := make(chan *mapWait)
	running := map[string]bool{} // projects
	next := func() *mapWait {
		m.mu.Lock()
		waiting := slices.DeleteFunc(slices.Clone(m.jobs), func(j *mapWait) bool { return j.on })
		m.mu.Unlock()
		for _, j := range waiting {
			if j.project == "" {
				j.project, _, _ = s.o.Place(ctx, j.service) // readMapsOf says what is wrong
			}
			if !running[j.project] {
				m.mu.Lock()
				j.on = true
				m.mu.Unlock()
				return j
			}
		}
		return nil
	}
	for {
		for ctx.Err() == nil && len(running) < SetMapParallel.Get(s.o.Config, instance) {
			j := next()
			if j == nil {
				break
			}
			running[j.project] = true
			go func() {
				if err := s.readMapsOf(ctx, j.mapJob); err != nil && ctx.Err() == nil {
					s.o.Log.Warn("the source maps of a deployment could not be read; errors in browsers show the built files", "service", j.service, "deployment", j.dep, "err", err)
				}
				s.mapsChanged(j.project, j.service, j.dep)
				ended <- j
			}()
		}
		if len(running) == 0 {
			return
		}
		select {
		case <-m.wake: // one more waits
		case was := <-ended:
			delete(running, was.project)
			m.mu.Lock()
			m.jobs = slices.DeleteFunc(m.jobs, func(j *mapWait) bool { return j == was })
			m.mu.Unlock()
		}
	}
}

func (s *Service) mapsChanged(project, service, dep string) {
	if s.o.MapsChanged != nil && project != "" {
		s.o.MapsChanged(project, service, dep)
	}
}

// mapTries is how often the server may go down while it reads the same image before that is left alone.
const mapTries = 2

// beginMaps writes down that a deployment's source maps are about to be read, and reports whether they are to be: not
// when they were, or when the server went down with them again and again.
func (s *Service) beginMaps(ctx context.Context, project, env string, j mapJob) (bool, error) {
	begin := false
	err := s.o.DB.Write(ctx, project, File, func(tx *sql.Tx) error {
		w := &writer{tx: tx, ctx: ctx, now: s.now().UnixMilli()}
		var done bool
		var tries int
		if err := tx.QueryRowContext(ctx, `SELECT done, tries FROM mapruns WHERE service = ? AND dep = ?`, j.service, j.dep).Scan(&done, &tries); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if done {
			return nil
		}
		if tries >= mapTries {
			return w.exec(`UPDATE mapruns SET done = 1, note = ? WHERE service = ? AND dep = ?`,
				fmt.Sprintf("They were not read: Kild stopped %d times while it read this image. Upload them (kild issues sourcemaps upload), or deploy again.", tries), j.service, j.dep)
		}
		begin = true
		return w.exec(`INSERT INTO mapruns (service, dep, env, at, tries) VALUES (?, ?, ?, ?, 1) ON CONFLICT (service, dep) DO UPDATE SET tries = tries + 1`, j.service, j.dep, env, w.now)
	})
	if err != nil {
		return false, err // a write that was given up may still run, and set begin
	}
	return begin, nil
}

func (s *Service) readMapsOf(ctx context.Context, j mapJob) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("this is a mistake in Kild, please report it: %v", r)
		}
	}()
	c := s.o.Config
	project, env, err := s.o.Place(ctx, j.service)
	if errors.Is(err, ErrGone) || s.o.ReadMaps == nil {
		return nil
	}
	if err != nil || !SetMaps.Get(c, s.o.Chain(project, env)) {
		return err
	}
	if begin, err := s.beginMaps(ctx, project, env, j); err != nil || !begin {
		return err
	}
	whole := context.WithoutCancel(ctx)
	end := func(note string, done bool) error { // also when the time is over
		short, cancel := context.WithTimeout(whole, 10*time.Second)
		defer cancel()
		return s.o.DB.Write(short, project, File, func(tx *sql.Tx) error {
			w := &writer{tx: tx, ctx: short}
			return w.exec(`UPDATE mapruns SET done = ?, tries = 0, note = ? WHERE service = ? AND dep = ?`, done, note, j.service, j.dep)
		})
	}
	ctx, cancel := context.WithTimeout(ctx, SetMapTimeout.Get(c, instance))
	defer cancel()
	var total int64
	var left int
	most, one := int64(SetMapBytes.Get(c, instance)), int64(SetMapFileBytes.Get(c, instance))
	debug := map[string]string{}
	files, err := s.o.ReadMaps(ctx, j.service, j.dep, wanted(SetMapPaths.Get(c, s.o.Chain(project, env))), func(r io.Reader) (string, int64, error) {
		limit := min(one, most-total)
		b, err := io.ReadAll(io.LimitReader(r, limit+1))
		if err != nil {
			return "", 0, err
		}
		if int64(len(b)) > limit {
			left++
			return "", 0, nil
		}
		total += int64(len(b))
		h, err := s.putMap(project, b)
		debug[h] = sourcemap.DebugID(b)
		return h, int64(len(b)), err
	})
	note := ""
	switch {
	case errors.Is(ctx.Err(), context.Canceled): // Kild stops: the next start tries again
		return errors.Join(err, end("", false))
	case ctx.Err() != nil:
		return errors.Join(err, end("They could not be read: it took longer than issues.sourcemaps.read_timeout. Kild tries again for a day.", false))
	case err != nil:
		return errors.Join(err, end("They could not be read: "+cut(err.Error(), 300)+". Kild tries again for a day.", false))
	}
	var keep []MapFile
	var sum int64
	for _, f := range files {
		switch {
		case f.Hash == "":
		case f.Size > one || sum+f.Size > most || len(keep) >= SetMapFiles.Get(c, instance):
			left++
		default:
			sum += f.Size
			keep = append(keep, f)
			if f.Site {
				if debug[f.Hash], err = s.siteDebugID(f.Hash, one); err != nil {
					return errors.Join(err, end("They could not be read: "+cut(err.Error(), 300)+". Kild tries again for a day.", false))
				}
			}
		}
	}
	if left > 0 && note == "" {
		note = fmt.Sprintf("%d left out, over issues.sourcemaps.max_bytes, issues.sourcemaps.max_file_bytes or issues.sourcemaps.max_files.", left)
	}
	ctx, stop := context.WithTimeout(whole, time.Minute)
	defer stop()
	s.maps.files.Lock()
	defer s.maps.files.Unlock()
	return s.o.DB.Write(ctx, project, File, func(tx *sql.Tx) error {
		w := &writer{tx: tx, ctx: ctx, now: s.now().UnixMilli()}
		for _, f := range keep {
			store := mapOwn
			if f.Site {
				store = mapSite
			} else if _, err := os.Stat(s.mapPath(project, f.Hash)); err != nil {
				continue
			}
			if err := w.exec(`INSERT INTO maps (service, dep, path, env, base, debug, hash, store, size, at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`, // an uploaded one stays
				j.service, j.dep, f.Path, env, path.Base(f.Path), debug[f.Hash], f.Hash, store, f.Size, w.now); err != nil {
				return err
			}
		}
		return w.exec(`UPDATE mapruns SET done = 1, tries = 0, note = ? WHERE service = ? AND dep = ?`, note, j.service, j.dep)
	})
}

var reMapName = regexp.MustCompile(`(?i)\.[cm]?js\.map$`)

// wanted takes the source maps in the folders of the setting, wherever in the image those are.
func wanted(folders string) func(string) bool {
	var in []string
	for _, f := range strings.Split(folders, ",") {
		if f = strings.Trim(strings.TrimSpace(f), "/"); f != "" {
			in = append(in, "/"+f+"/")
		}
	}
	return func(p string) bool {
		return reMapName.MatchString(p) && !strings.Contains(p, "/node_modules/") && slices.ContainsFunc(in, func(f string) bool { return strings.Contains(p, f) })
	}
}

// ---- files ----

func (s *Service) mapPath(project, hash string) string {
	return filepath.Join(s.o.MapDir, project, hash[:2], hash)
}

// putMap stores a map under its hash, packed.
func (s *Service) putMap(project string, b []byte) (string, error) {
	if s.o.MapDir == "" || !filepath.IsLocal(project) {
		return "", errors.New("there is no folder for source maps")
	}
	sum := sha256.Sum256(b)
	h := hex.EncodeToString(sum[:])
	p := s.mapPath(project, h)
	if now := time.Now(); os.Chtimes(p, now, now) == nil { // it is there; now it is young again
		return h, nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(filepath.Dir(p), "new-*")
	if err != nil {
		return "", err
	}
	z := gzip.NewWriter(f)
	_, err = z.Write(b)
	if err = errors.Join(err, z.Close(), f.Close()); err == nil {
		err = os.Rename(f.Name(), p)
	}
	if err != nil {
		_ = os.Remove(f.Name()) // the first error is the one to report
		return "", err
	}
	return h, nil
}

// openMap reads a map, at most n bytes of it.
func (s *Service) openMap(project, store, hash string, n int64) ([]byte, error) {
	var r io.ReadCloser
	var err error
	if store == mapSite {
		if s.o.OpenSite == nil {
			return nil, os.ErrNotExist
		}
		r, err = s.o.OpenSite(hash)
	} else {
		var f *os.File
		if f, err = os.Open(s.mapPath(project, hash)); err == nil {
			defer func() { _ = f.Close() }() // read-only
			r, err = gzip.NewReader(f)
		}
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }() // read-only
	b, err := io.ReadAll(io.LimitReader(r, n+1))
	if err == nil && int64(len(b)) > n {
		return nil, ErrMapsFull
	}
	return b, err
}

func (s *Service) siteDebugID(hash string, n int64) (string, error) {
	b, err := s.openMap("", mapSite, hash, n)
	return sourcemap.DebugID(b), err
}

// dropMaps removes the files that no row names.
func (s *Service) dropMaps(ctx context.Context, project string) {
	if s.o.MapDir == "" || !filepath.IsLocal(project) || !s.o.DB.Exists(project, File) {
		return
	}
	s.maps.files.Lock()
	defer s.maps.files.Unlock()
	used := map[string]bool{}
	err := s.o.DB.Read(ctx, project, File, func(q projdb.Querier) error {
		rows, err := q.QueryContext(ctx, `SELECT DISTINCT hash FROM maps WHERE store = ?`, mapOwn)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }() // read errors surface through rows.Err
		for rows.Next() {
			var h string
			if err := rows.Scan(&h); err != nil {
				return err
			}
			used[h] = true
		}
		return rows.Err()
	})
	if err != nil {
		s.o.Log.Warn("source maps that are not needed any more were not removed; the next hour tries again", "project", project, "err", err)
		return
	}
	s.maps.mu.Lock()
	young := time.Now().Add(-time.Minute) // an upload that is about to be written down
	if len(s.maps.jobs) > 0 {
		young = time.Now().Add(-time.Hour) // and an image that takes long to read
	}
	s.maps.mu.Unlock()
	_ = filepath.WalkDir(filepath.Join(s.o.MapDir, project), func(p string, d os.DirEntry, err error) error { // no folder: nothing to remove
		if err != nil || d.IsDir() || used[d.Name()] {
			return nil
		}
		if i, err := d.Info(); err == nil && i.ModTime().Before(young) {
			_ = os.Remove(p) // the next hour tries again
		}
		return nil
	})
}

func (s *Service) deleteMaps(project string) error {
	if s.o.MapDir == "" || project == "" || !filepath.IsLocal(project) {
		return nil
	}
	s.maps.files.Lock()
	defer s.maps.files.Unlock()
	return os.RemoveAll(filepath.Join(s.o.MapDir, project))
}

// sweepMaps keeps the newest deployments of each service, of those that are still there.
func (s *Service) sweepMaps(ctx context.Context, project string) error {
	keep := SetMapKeep.Get(s.o.Config, instance)
	by := map[string][]string{} // newest first: ids of deployments sort by when they were made
	var all []string
	failed := map[string]bool{} // not long ago
	err := s.o.DB.Read(ctx, project, File, func(q projdb.Querier) error {
		rows, err := q.QueryContext(ctx, `SELECT service, dep, MAX(failed) FROM (SELECT service, dep, done = 0 AND note <> '' AND at > ? AS failed FROM mapruns UNION ALL SELECT DISTINCT service, dep, 0 FROM maps) GROUP BY service, dep ORDER BY dep DESC`,
			s.now().Add(-24*time.Hour).UnixMilli())
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }() // read errors surface through rows.Err
		for rows.Next() {
			var service, dep string
			var again bool
			if err := rows.Scan(&service, &dep, &again); err != nil {
				return err
			}
			if again {
				failed[dep] = true
			}
			by[service] = append(by[service], dep)
			all = append(all, dep)
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	there := map[string]Deployment{}
	if s.o.Deployments != nil && len(all) > 0 {
		if there, err = s.o.Deployments(ctx, all); err != nil {
			return err
		}
	}
	err = s.write(ctx, project, func(w *writer) error {
		for service, deps := range by {
			for i, dep := range deps {
				if i < keep && there[dep].Service == service {
					if failed[dep] {
						s.Deployed(service, dep)
					}
					continue
				}
				if err := w.exec(`DELETE FROM maps WHERE service = ? AND dep = ?`, service, dep); err != nil {
					return err
				}
				if there[dep].Service == service { // the mark stays, so that it is not read again
					continue
				}
				if err := w.exec(`DELETE FROM mapruns WHERE service = ? AND dep = ?`, service, dep); err != nil {
					return err
				}
			}
		}
		return nil
	})
	s.dropMaps(ctx, project)
	return err
}

// ---- the API ----

// AddMap keeps an uploaded source map of a deployment. name is of the map or of the built file.
func (s *Service) AddMap(ctx context.Context, service, dep, name string, b []byte) (*SourceMap, error) {
	c := s.o.Config
	name = strings.TrimSuffix(strings.ReplaceAll(name, `\`, "/"), ".map")
	name = path.Clean("/" + name)
	if !reMapName.MatchString(name+".map") || len(name) > 1000 || clean(name) != name {
		return nil, fmt.Errorf("%w: %.100q is not the name of a script. Send the path of the built file, such as /assets/index-a1b2.js", ErrMap, name)
	}
	if n := SetMapFileBytes.Get(c, instance); len(b) > n {
		return nil, fmt.Errorf("%w: it has %d bytes, and issues.sourcemaps.max_file_bytes is %d", ErrMapsFull, len(b), n)
	}
	if err := sourcemap.Check(b, SetMapSegments.Get(c, instance)); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMap, err)
	}
	project, env, err := s.o.Place(ctx, service)
	if err != nil {
		return nil, err
	}
	out := &SourceMap{Path: name, Bytes: int64(len(b)), DebugID: sourcemap.DebugID(b)}
	fits := func(q projdb.Querier) error {
		var n, sum int64
		if err := q.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(size), 0) FROM maps WHERE service = ? AND dep = ? AND path <> ?`, service, dep, name).Scan(&n, &sum); err != nil {
			return err
		}
		if n >= int64(SetMapFiles.Get(c, instance)) || sum+out.Bytes > int64(SetMapBytes.Get(c, instance)) {
			return fmt.Errorf("%w: with this one it would have %d of them with %d bytes. issues.sourcemaps.max_files is %d and issues.sourcemaps.max_bytes is %d",
				ErrMapsFull, n+1, sum+out.Bytes, SetMapFiles.Get(c, instance), SetMapBytes.Get(c, instance))
		}
		return nil
	}
	if s.o.DB.Exists(project, File) { // before it takes room on the disk, and again when it is written down
		if err := s.o.DB.Read(ctx, project, File, fits); err != nil {
			return nil, err
		}
	}
	h, err := s.putMap(project, b)
	if err != nil {
		return nil, err
	}
	s.maps.files.Lock()
	defer s.maps.files.Unlock()
	if _, err := os.Stat(s.mapPath(project, h)); err != nil {
		return nil, fmt.Errorf("the source map was removed while it was stored, try again: %w", err)
	}
	if err := s.o.DB.Write(ctx, project, File, func(tx *sql.Tx) error {
		w := &writer{tx: tx, ctx: ctx, now: s.now().UnixMilli()}
		if err := fits(tx); err != nil {
			return err
		}
		return w.exec(`INSERT OR REPLACE INTO maps (service, dep, path, env, base, debug, hash, store, size, at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			service, dep, name, env, path.Base(name), out.DebugID, h, mapOwn, out.Bytes, w.now)
	}); err != nil {
		return out, err
	}
	s.mapsChanged(project, service, dep)
	return out, nil
}

// MapsOf lists the source maps of a deployment. read says whether its files were looked at, note what came of it.
func (s *Service) MapsOf(ctx context.Context, project, service, dep string) (list []SourceMap, read bool, note string, err error) {
	list = []SourceMap{}
	if !s.o.DB.Exists(project, File) {
		return list, false, "", nil
	}
	err = s.o.DB.Snapshot(ctx, project, File, func(q projdb.Querier) error {
		switch err := q.QueryRowContext(ctx, `SELECT note, done = 1 OR note <> '' FROM mapruns WHERE service = ? AND dep = ?`, service, dep).Scan(&note, &read); {
		case err == nil:
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		rows, err := q.QueryContext(ctx, `SELECT path, size, debug FROM maps WHERE service = ? AND dep = ? ORDER BY path`, service, dep)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }() // read errors surface through rows.Err
		for rows.Next() {
			var m SourceMap
			if err := rows.Scan(&m.Path, &m.Bytes, &m.DebugID); err != nil {
				return err
			}
			list = append(list, m)
		}
		return rows.Err()
	})
	return list, read, note, err
}

// MapsOff says why no source maps are read, or "".
func (s *Service) MapsOff(project, env string) string {
	if SetMaps.Get(s.o.Config, s.o.Chain(project, env)) {
		return ""
	}
	return "Kild reads no source maps here: issues.sourcemaps is off."
}

// ---- looking up ----

type mapRow struct {
	path, debug, dep, hash, store string
	size, at                      int64
}

// original gives the frames of an event the places they had before the build, and says why where it cannot.
func (s *Service) original(ctx context.Context, project, env string, it *sdkItem) {
	type use struct {
		row    *mapRow
		at     []spot
		reason string
	}
	files := map[string]*use{}
	var order []string
	for i := range it.tr.Exceptions {
		for k := range it.tr.Exceptions[i].Frames {
			f := &it.tr.Exceptions[i].Frames[k]
			if f.Line <= 0 || f.Column <= 0 || !reMapName.MatchString(path.Base(f.File)+".map") || strings.Contains(f.File, "/node_modules/") || strings.HasPrefix(f.File, "node:") {
				continue
			}
			u := files[f.File]
			if u == nil {
				if len(order) == mapsPerEvent {
					continue
				}
				u = &use{}
				files[f.File] = u
				order = append(order, f.File)
			}
			u.at = append(u.at, spotOf(f))
		}
	}
	if len(order) == 0 {
		return
	}
	if !SetMaps.Get(s.o.Config, s.o.Chain(project, env)) {
		for _, u := range files {
			u.reason = "off"
		}
	} else {
		rows, any, err := s.mapRows(ctx, project, it, order)
		if err != nil {
			s.o.Log.Warn("the source maps of an error could not be looked up", "service", it.Resource, "err", err)
		}
		home := hostOf(it.rep.Page)
		found, dep := pick(rows, order, it, home)
		for f, u := range files {
			switch u.row = found[f]; {
			case u.row != nil:
			case home != "" && hostOf(f) != home && strings.Contains(f, "://"):
				u.reason = "elsewhere"
			case err != nil:
				u.reason = "busy"
			case !any:
				u.reason = "none"
			default:
				u.reason = "missing"
			}
		}
		if it.Deployment == "" {
			it.Deployment = dep
		}
	}
	places := map[string]map[spot]placeAt{}
	for _, f := range order {
		if u := files[f]; u.row != nil && ctx.Err() == nil {
			places[f] = s.placesIn(project, it.Resource, u.row, u.at)
		}
	}
	for i := range it.tr.Exceptions {
		fr := it.tr.Exceptions[i].Frames
		token := "" // what the caller called this function, from the frame before (which is the next one)
		for k := len(fr) - 1; k >= 0; k-- {
			f := &fr[k]
			u := files[f.File]
			if u == nil {
				token = ""
				continue
			}
			p, ok := places[f.File][spotOf(f)]
			if !ok || p.none != "" {
				f.NoMap, token = orStr(p.none, u.reason), ""
				it.unsure = it.unsure || f.NoMap == "busy"
				continue
			}
			f.Built = position(builtPath(f.File), f.Line, f.Column)
			switch {
			case token != "":
				f.Function = token
			case p.keeps: // without what the engine put before it: document.title.total
				f.Function = spotOf(f).name
			default:
				f.Function = ""
			}
			f.File, f.Line, f.Column = p.File, p.Line, p.Column
			f.Code, f.CodeLine = p.Code, p.First
			f.Library = f.Library || p.Library
			token = ""
			if reIdent.MatchString(p.Name) {
				token = p.Name
			}
		}
	}
}

var reIdent = regexp.MustCompile(`^[\p{L}_$][\p{L}\p{N}_$]*$`)

func spotOf(f *IssueFrame) spot {
	return spot{sourcemap.Position{Line: f.Line, Column: f.Column}, f.Function[strings.LastIndexAny(f.Function, ". ")+1:]}
}

// builtPath is a built file without the server it is on.
func builtPath(f string) string {
	if _, rest, ok := strings.Cut(f, "://"); ok {
		if _, p, ok := strings.Cut(rest, "/"); ok {
			return "/" + p
		}
	}
	return f
}

// mapRows reads every map that may be of one of the files. some: the service has some at all.
func (s *Service) mapRows(ctx context.Context, project string, it *sdkItem, files []string) (out []mapRow, some bool, err error) {
	if !s.o.DB.Exists(project, File) {
		return nil, false, nil
	}
	bases, ids := map[string]bool{}, map[string]bool{}
	for _, f := range files {
		bases[path.Base(f)] = true
		if id := it.images[f]; id != "" {
			ids[sourcemap.NormalID(id)] = true
		}
	}
	args := []any{it.Resource}
	in, a := list(keys(bases))
	args = append(args, a...)
	q := `SELECT path, debug, dep, hash, store, size, at FROM maps WHERE service = ? AND base IN ` + in
	if len(ids) > 0 {
		in, a = list(keys(ids))
		q += ` UNION SELECT path, debug, dep, hash, store, size, at FROM maps WHERE service = ? AND debug IN ` + in
		args = append(append(args, it.Resource), a...)
	}
	err = s.o.DB.Snapshot(ctx, project, File, func(db projdb.Querier) error {
		if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM maps WHERE service = ?)`, it.Resource).Scan(&some); err != nil {
			return err
		}
		rows, err := db.QueryContext(ctx, q+` ORDER BY dep DESC LIMIT 1000`, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }() // read errors surface through rows.Err
		for rows.Next() {
			var r mapRow
			if err := rows.Scan(&r.path, &r.debug, &r.dep, &r.hash, &r.store, &r.size, &r.at); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, some, err
}

// pick chooses the map of each file: the one with its Debug ID, else of the deployment the event names, else of the one that has most of its
// files, the newest that was live by then. That deployment is the one the page was from.
func pick(rows []mapRow, files []string, it *sdkItem, home string) (map[string]*mapRow, string) {
	// How well a map fits a file: 0 not at all, 1 000 000 by its Debug ID, else how many parts of the paths are the same from the end.
	fits := func(r *mapRow, f string) int {
		if id := it.images[f]; id != "" && r.debug == sourcemap.NormalID(id) {
			return 1_000_000
		}
		a, b := strings.Split(builtPath(f), "/"), strings.Split(r.path, "/")
		n := 0
		for n < len(a) && n < len(b) && a[len(a)-1-n] == b[len(b)-1-n] && a[len(a)-1-n] != "" {
			n++
		}
		// main.js of another server is not this service's main.js.
		if n == 1 && hostOf(f) != home && steadyFile(path.Base(f)) == path.Base(f) {
			return 0
		}
		return n
	}
	byID := func(r *mapRow, f string) bool { return fits(r, f) == 1_000_000 }
	best := func(f, dep string) (row *mapRow) {
		most := 0
		for i := range rows { // the newest deployment first
			if rows[i].dep != dep {
				continue
			}
			if n := fits(&rows[i], f); n > most {
				row, most = &rows[i], n
			}
		}
		return row
	}
	type score struct {
		named bool
		files int
		live  bool
	}
	scores := map[string]score{}
	var deps []string
	for _, r := range rows {
		if _, ok := scores[r.dep]; ok {
			continue
		}
		sc := score{named: r.dep == it.Deployment, live: r.at <= it.TimeMs}
		for _, f := range files {
			if x := best(f, r.dep); x != nil {
				if sc.files++; byID(x, f) {
					sc.files += 100
				}
			}
		}
		scores[r.dep] = sc
		deps = append(deps, r.dep)
	}
	slices.SortStableFunc(deps, func(a, b string) int {
		x, y := scores[a], scores[b]
		num := func(s score) int {
			n := s.files * 2
			if s.live {
				n++
			}
			if s.named {
				n += 1000
			}
			return n
		}
		return num(y) - num(x)
	})
	out := map[string]*mapRow{}
	dep := ""
	for _, f := range files {
		for _, d := range deps {
			if r := best(f, d); r != nil && (out[f] == nil || byID(r, f) && !byID(out[f], f)) {
				out[f] = r
			}
		}
		if r := out[f]; r != nil && r.dep == deps[0] {
			dep = r.dep
		}
	}
	return out, dep
}

// placesIn looks positions up in one map. The answer is remembered: the same error comes again and again.
func (s *Service) placesIn(project, service string, r *mapRow, at []spot) map[spot]placeAt {
	m := &s.maps
	out := map[spot]placeAt{}
	var ask []spot
	var where []sourcemap.Position
	for _, p := range at {
		if pl, ok := m.cache[placeKey{r.hash, p}]; ok {
			out[p] = pl
		} else {
			ask, where = append(ask, p), append(where, p.Position)
		}
	}
	if len(ask) == 0 {
		return out
	}
	all := func(why string, keep bool) map[spot]placeAt {
		for _, p := range ask {
			out[p] = placeAt{none: why}
			if keep {
				m.cache[placeKey{r.hash, p}] = out[p]
			}
		}
		return out
	}
	c := s.o.Config
	if n := SetMapReads.Get(c, instance); m.reads.Take(service, float64(n)/60, n, 1, s.now()) > 0 {
		return all("busy", false)
	}
	if len(m.cache) > mapCacheMax {
		clear(m.cache)
	}
	from := time.Now()
	b, err := s.openMap(project, r.store, r.hash, int64(SetMapFileBytes.Get(c, instance)))
	if errors.Is(err, ErrMapsFull) {
		return all("large", false)
	}
	if err != nil { // the sweep was faster
		return all("missing", false)
	}
	names := make([]string, len(ask))
	for i, p := range ask {
		names[i] = p.name
	}
	found, err := sourcemap.Look(bytes.TrimSpace(b), where, sourcemap.Limits{Segments: SetMapSegments.Get(c, instance), Context: SetMapContext.Get(c, instance)}, names...)
	// One goroutine does this for every service. Whose maps take long to read has fewer of them read: no more than about a tenth of the time.
	m.reads.Charge(service, 10*time.Since(from).Seconds())
	if err != nil {
		return all("broken", true)
	}
	var code []*string
	lines := map[sourcemap.Position][]string{}
	for at, pl := range found {
		lines[at] = slices.Clone(pl.Code)
		for i := range lines[at] {
			code = append(code, &lines[at][i])
		}
	}
	s.redactAll(service, code)
	for _, p := range ask {
		out[p] = placeAt{none: "outside"}
		if pl, ok := found[p.Position]; ok {
			// Copies: the originals are slices of the whole file, which would stay in memory with them.
			to := sourcemap.Place{File: strings.Clone(cut(oneLine(clean(pl.File)), 300)), Name: strings.Clone(cut(oneLine(clean(pl.Name)), 200)), Line: pl.Line, Column: pl.Column, Library: pl.Library, First: pl.First}
			for _, l := range lines[p.Position] {
				to.Code = append(to.Code, strings.Clone(l))
			}
			out[p] = placeAt{Place: to, keeps: pl.Defines(p.name)}
		}
		m.cache[placeKey{r.hash, p}] = out[p]
	}
	return out
}
