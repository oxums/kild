package index

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
)

// Records is what the index stores with. It has no types of core/store, which
// the slim CLI must not link (D175); api.IndexRecords is the server's.
type Records interface {
	PutRecord(ctx context.Context, r Record) error
	// GetRecord answers domain.ErrNotFound when there is none.
	GetRecord(ctx context.Context, kind, id string) (Record, error)
	// ListRecords is one page; next is empty on the last.
	ListRecords(ctx context.Context, kind, after string) (page []Record, next string, err error)
	DeleteRecord(ctx context.Context, kind, id string) error
}

// Record is a stored row, of the whole instance.
type Record struct {
	Kind, ID string
	Data     json.RawMessage
}

// Options are the service's surroundings.
type Options struct {
	Store   Records
	Config  *config.Resolver
	Host    *component.Host
	Logger  *slog.Logger
	Version string // this Kild's version, for minKild
	// Client makes the HTTP client; nil: the guarded one. Tests bring their server's certificate.
	Client func(*config.Resolver) *http.Client
	Now    func() time.Time
	// Changed is called when the list or an installation changed (op nil: the list).
	Changed func(ctx context.Context, op *Operation)
	Notify  func(ctx context.Context, n Notice)
	Audit   func(ctx context.Context, action, id string, before, after any)
	// Seal and Open encrypt the configs an update may have to put back: they hold secrets.
	Seal func(ctx context.Context, plain []byte) (string, error)
	Open func(ctx context.Context, sealed string) ([]byte, error)
}

// Notice is something an admin should hear about even when not looking.
type Notice struct {
	Kind        string // revoked, frozen, update_failed, updated
	Critical    bool
	Title, Body string
}

// Problem is a refusal with what happened, why and how to fix it.
type Problem struct {
	Status              int
	Code, Title, Detail string
}

func (p *Problem) Error() string { return p.Title + ": " + p.Detail }

// Problem lets the API answer with it.
func (p *Problem) Problem() (int, string, string, string) { return p.Status, p.Code, p.Title, p.Detail }

func refuse(status int, code, title, format string, a ...any) *Problem {
	return &Problem{status, code, title, fmt.Sprintf(format, a...)}
}

// State is where an index stands.
type State string

const (
	StateReady    State = "ready"
	StateExpired  State = "expired"  // past its expiry, within the grace
	StateFrozen   State = "frozen"   // past the grace: somebody may be holding back a newer one
	StateEmpty    State = "empty"    // never read
	StateNotReady State = "notReady" // Kild's own index, which does not exist yet
)

// Source is one configured index as last read.
type Source struct {
	ID         string     `json:"id" doc:"A short hash of its key."`
	Name       string     `json:"name" doc:"The name the index gives itself; empty until it was read once."`
	Official   bool       `json:"official" doc:"Kild's own index."`
	Location   string     `json:"location" doc:"The address or folder it is read from."`
	KeyID      string     `json:"keyId,omitempty" doc:"The minisign key it must be signed with."`
	State      State      `json:"state" enum:"ready,expired,frozen,empty,notReady"`
	Version    int64      `json:"version,omitempty" doc:"The index's own number. A lower one than this is never accepted."`
	Created    *time.Time `json:"created,omitempty" doc:"When the list was made."`
	Expires    *time.Time `json:"expires,omitempty"`
	CheckedAt  *time.Time `json:"checkedAt,omitempty" doc:"When it was last read successfully: the age of what is shown."`
	Error      string     `json:"error,omitempty" doc:"Why the last check failed and what to do. The list from checkedAt is still used."`
	Refused    bool       `json:"refused,omitempty" doc:"The last check delivered an index that was refused (signature, an older number, a clock), not just nothing."`
	Components int        `json:"components"`
}

// sourceRecord is what is remembered of an index besides its file.
type sourceRecord struct {
	Name      string    `json:"name"`
	Version   int64     `json:"version"`
	SHA256    string    `json:"sha256"`
	CheckedAt time.Time `json:"checkedAt"`
	Frozen    int64     `json:"frozen,omitempty"` // the version a frozen notice was sent for
}

const (
	kindSource    = "component.index.source"
	kindInstalled = "component.index.installed"
)

type loaded struct {
	src source
	rec sourceRecord
	doc *Doc // nil: never read
	err error
	// refused: err is about what was delivered, not about reaching it.
	refused bool
	clash   bool // doc was dropped because an index before this one has the same name
	tried   time.Time
}

// Service reads indexes and installs from them.
type Service struct {
	o   Options
	log *slog.Logger
	dir string          // <component state>/index
	ctx context.Context // ends when Kild stops
	end context.CancelFunc

	refreshing sync.Mutex
	records    sync.Mutex // read-modify-write of installed records
	kept       sync.Mutex // the folder of kept packages, together with the records that need them
	kick       chan struct{}
	wg         sync.WaitGroup

	mu      sync.Mutex
	sources []*loaded
	bad     error // component.index.urls does not parse
	ops     map[string]*running
	held    map[string]bool // components whose file is being removed or replaced
	stopped bool

	namesOnce sync.Once
	names     map[string]string // built-in id → the name on its card (builtinNames)
}

// New builds the service and reads what is on disk. It opens no connection.
func New(o Options) *Service {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Client == nil {
		o.Client = client
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Changed == nil {
		o.Changed = func(context.Context, *Operation) {}
	}
	if o.Notify == nil {
		o.Notify = func(context.Context, Notice) {}
	}
	if o.Audit == nil {
		o.Audit = func(context.Context, string, string, any, any) {}
	}
	s := &Service{o: o, log: o.Logger.With("area", "component-index"), dir: filepath.Join(o.Host.StateBase(), "index"),
		kick: make(chan struct{}, 1), ops: map[string]*running{}, held: map[string]bool{}}
	s.ctx, s.end = context.WithCancel(context.Background())
	_ = os.RemoveAll(filepath.Join(s.dir, "quarantine")) // downloads a stop left behind
	s.reload(s.ctx)
	return s
}

// Start finishes what a stop interrupted, then checks the indexes on schedule until ctx ends.
func (s *Service) Start(ctx context.Context) {
	context.AfterFunc(ctx, s.end)
	left := s.claim(ctx)
	s.o.Config.OnChange(func(_ config.Ref, key string) {
		if key == setURLs.Key || key == setRefresh.Key || key == setRevoked.Key || key == Flag.Def().Key {
			select {
			case s.kick <- struct{}{}:
			default:
			}
		}
	})
	s.wg.Go(func() {
		s.resume(ctx, left)
		for {
			s.reload(ctx)
			wait := time.Duration(-1)
			if Flag.On(s.o.Config, config.Instance) {
				if wait = s.due(); wait == 0 {
					s.Refresh(ctx)
					wait = max(s.due(), time.Second)
				} else {
					s.checkInstalled(ctx) // component.index.revoked_action may have changed
				}
			}
			var timer <-chan time.Time
			if wait >= 0 {
				timer = time.After(wait)
			}
			select {
			case <-ctx.Done():
				return
			case <-s.kick:
			case <-timer:
			}
		}
	})
}

// Stop ends everything the service does and waits for it. An installation in progress goes on at the next start.
func (s *Service) Stop() {
	s.end()
	s.mu.Lock()
	s.stopped = true
	s.mu.Unlock()
	s.wg.Wait()
}

// due is how long until an index should be read again; negative: never.
func (s *Service) due() time.Duration {
	every := setRefresh.Get(s.o.Config, config.Instance)
	if every == 0 {
		return -1
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := time.Duration(-1)
	for _, l := range s.sources {
		if l.src.Location == "" {
			continue
		}
		now := s.o.Now()
		at := l.rec.CheckedAt.Add(every)
		switch {
		case l.err != nil && !l.tried.IsZero():
			at = l.tried.Add(setRetry.Get(s.o.Config, config.Instance))
		case l.doc == nil, l.rec.CheckedAt.After(now): // no list, or the clock was ahead when it came
			at = now
		}
		if d := min(max(at.Sub(now), 0), every); next < 0 || d < next {
			next = d
		}
	}
	return next
}

// reload applies component.index.urls: new sources are read from their copy on disk, removed ones go.
func (s *Service) reload(ctx context.Context) {
	srcs, err := parseSources(setURLs.Get(s.o.Config, config.Instance))
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bad = err; err != nil {
		return
	}
	var out []*loaded
	for _, src := range srcs {
		l := &loaded{src: src}
		if i := slices.IndexFunc(s.sources, func(l *loaded) bool { return l.src.id() == src.id() && l.src.Location == src.Location }); i >= 0 {
			l = s.sources[i]
		} else if src.Location != "" {
			s.fromDisk(ctx, l)
		}
		if taken := slices.ContainsFunc(out, func(o *loaded) bool { return o.doc != nil && o.rec.Name == l.rec.Name }); taken && l.doc != nil {
			l.doc, l.clash, l.refused, l.err = nil, true, true, errTaken(l.rec.Name)
		} else if !taken && l.clash { // the other one is gone
			l = &loaded{src: src}
			s.fromDisk(ctx, l)
		}
		out = append(out, l)
	}
	s.sources = out
}

// fromDisk reads the kept copy of an index. The number remembered in the
// database and the one in the file are both floors, so losing either one (a
// restored backup, a deleted folder) does not open the way for an older index.
func (s *Service) fromDisk(ctx context.Context, l *loaded) {
	if r, err := s.o.Store.GetRecord(ctx, kindSource, l.src.id()); err == nil {
		_ = json.Unmarshal(r.Data, &l.rec)
	} else if !errors.Is(err, domain.ErrNotFound) {
		l.err = fmt.Errorf("what Kild remembers of this index could not be read: %w", err)
	}
	dir := filepath.Join(s.dir, l.src.id())
	data, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		return
	}
	sig, _ := os.ReadFile(filepath.Join(dir, SigName))
	doc, err := Verify(l.src.Key, data, sig)
	switch {
	case err != nil:
		l.err, l.refused = fmt.Errorf("the copy on disk was changed and is not used: %w. Check again to get a fresh one", err), true
	case doc.Version < l.rec.Version:
		l.err, l.refused = fmt.Errorf("the copy on disk is number %d and Kild has already seen %d, so it is not used. Check again to get a fresh one", doc.Version, l.rec.Version), true
	default:
		if doc.Version > l.rec.Version {
			l.rec = sourceRecord{Name: doc.Name, Version: doc.Version, SHA256: fullHash(data), CheckedAt: l.rec.CheckedAt, Frozen: l.rec.Frozen}
			if fi, err := os.Stat(filepath.Join(dir, FileName)); err == nil {
				l.rec.CheckedAt = fi.ModTime()
			}
			if err := s.put(ctx, kindSource, l.src.id(), l.rec); err != nil { // both memories again
				s.log.Error("the number of a component index could not be saved", "index", l.src.Location, "err", err)
			}
		}
		l.doc = doc
	}
}

// Refresh reads every index now. Each one's outcome is in its Source.
func (s *Service) Refresh(ctx context.Context) {
	s.refreshing.Lock()
	defer s.refreshing.Unlock()
	s.reload(ctx)
	s.mu.Lock()
	srcs := slices.Clone(s.sources)
	s.mu.Unlock()
	got := make([]fetched, len(srcs))
	var wg sync.WaitGroup
	for i, l := range srcs {
		if l.src.Location != "" {
			wg.Go(func() { got[i] = s.fetch(ctx, l.src) })
		}
	}
	wg.Wait()
	for i, l := range srcs { // one after the other: two of them may claim one name
		if l.src.Location != "" {
			s.apply(ctx, l, got[i])
		}
	}
	s.checkInstalled(ctx)
	s.o.Changed(ctx, nil)
	s.autoUpdate(ctx)
}

// refusedError is an index that was delivered but is not acceptable.
type refusedError struct{ error }

type fetched struct {
	doc       *Doc
	data, sig []byte
	err       error
}

// apply takes over what was fetched, or remembers why not. The list from before stays in that case.
func (s *Service) apply(ctx context.Context, l *loaded, f fetched) {
	doc, data, sig, err := f.doc, f.data, f.sig, f.err
	s.mu.Lock()
	rec, first := l.rec, l.doc == nil
	s.mu.Unlock()
	if err == nil {
		err = s.accept(l, rec, doc, data)
	}
	if err == nil && (first || doc.Version > rec.Version) {
		dir := filepath.Join(s.dir, l.src.id())
		// The signature first: whichever half a crash leaves, the pair does not verify and is fetched again.
		if err = errors.Join(os.MkdirAll(dir, 0o750), writeFile(filepath.Join(dir, SigName), sig), writeFile(filepath.Join(dir, FileName), data)); err != nil {
			err = fmt.Errorf("the new list could not be saved: %w. Check the free space and the permissions of %s", err, dir)
		}
	}
	now := s.o.Now()
	if err == nil {
		rec.Name, rec.Version, rec.SHA256, rec.CheckedAt = doc.Name, doc.Version, fullHash(data), now
		if e := s.put(ctx, kindSource, l.src.id(), rec); e != nil {
			err = fmt.Errorf("the new list could not be remembered: %w", e)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	l.tried, l.err = now, err
	var r refusedError
	if l.refused = errors.As(err, &r); err != nil {
		s.log.Warn("component index not updated", "index", l.src.Location, "refused", l.refused, "err", err)
		return
	}
	l.rec, l.doc = rec, doc
}

// fetch reads both files of an index. They are two requests, so a release in
// between mixes them: one mismatch is tried again before it counts.
func (s *Service) fetch(ctx context.Context, src source) (f fetched) {
	ctx, cancel := context.WithTimeout(ctx, setFetchTimeout.Get(s.o.Config, config.Instance))
	defer cancel()
	at, sigAt := src.Location, src.Location+".minisig"
	if src.folder() {
		at, sigAt = filepath.Join(src.Location, FileName), filepath.Join(src.Location, SigName)
	}
	for range 2 {
		if f.sig, f.err = s.read(ctx, sigAt, 8<<10, ""); f.err == nil {
			f.data, f.err = s.read(ctx, at, int64(setMaxIndex.Get(s.o.Config, config.Instance)), " (component.index.max_bytes)")
		}
		if f.err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				f.err = fmt.Errorf("%w (component.index.timeout is %s)", f.err, setFetchTimeout.Get(s.o.Config, config.Instance))
			}
			f.err = fmt.Errorf("it could not be read: %w", f.err)
			return f
		}
		if f.doc, f.err = Verify(src.Key, f.data, f.sig); f.err == nil {
			return f
		}
	}
	f.err = refusedError{f.err}
	return f
}

// accept holds a verified index against what was seen before and the clock.
func (s *Service) accept(l *loaded, have sourceRecord, doc *Doc, data []byte) error {
	no := func(format string, a ...any) error { return refusedError{fmt.Errorf(format, a...)} }
	now := s.o.Now()
	new := have.Version == 0 // names are judged before the first list is accepted: one that is in use goes on, its cards say what to look out for
	switch {
	case doc.Version < have.Version:
		return no("it is number %d and Kild has already seen %d. An older list hides newer versions and warnings, so it is never accepted. The index or a mirror in between is out of date", doc.Version, have.Version)
	case doc.Version == have.Version && have.SHA256 != fullHash(data):
		return no("it has the same number (%d) as the list Kild has, with other contents. The index's owner must give every new list a higher number", doc.Version)
	case have.Name != "" && have.Name != doc.Name:
		return no("it calls itself %s and was %s before. An index cannot change its name", doc.Name, have.Name)
	case doc.Created.After(now.Add(setSkew.Get(s.o.Config, config.Instance))):
		return no("it was made at %s, which is in the future for this server (%s). Check this server's clock (timedatectl)", doc.Created.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339))
	case (doc.Name == OfficialName) != l.src.Official:
		return no("the name %s is reserved for Kild's own index", OfficialName)
	case new && !l.src.Official && PassesForKild(doc.Name):
		return no("it calls itself %s, which passes for Kild's own index, and it is not. Its owner has to give it another name", doc.Name)
	}
	if !l.src.Official && PassesForKild(doc.Name) {
		s.log.Warn("this component index passes for Kild's own and is not; its components are marked", "index", doc.Name, "address", l.src.Location)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range s.sources {
		if o != l && o.doc != nil && alike(o.rec.Name, doc.Name) {
			if o.rec.Name != doc.Name {
				if !new {
					s.log.Warn("two component indexes have names that read alike", "index", doc.Name, "other", o.rec.Name)
					continue
				}
				return no("it is called %s, which reads like %s, another index you have. Remove one of the two from component.index.urls", doc.Name, o.rec.Name)
			}
			return refusedError{errTaken(doc.Name)}
		}
	}
	return nil
}

func errTaken(name string) error {
	return fmt.Errorf("another index is already called %s. Remove one of the two from component.index.urls", name)
}

func (s *Service) state(l *loaded) State {
	switch now := s.o.Now(); {
	case l.src.Location == "":
		return StateNotReady
	case l.doc == nil:
		return StateEmpty
	case now.After(l.doc.Expires.Add(setGrace.Get(s.o.Config, config.Instance))):
		return StateFrozen
	case now.After(l.doc.Expires):
		return StateExpired
	}
	return StateReady
}

func (s *Service) source(l *loaded) Source {
	out := Source{ID: l.src.id(), Name: l.rec.Name, Official: l.src.Official, Location: l.src.Location, State: s.state(l), Version: l.rec.Version, Refused: l.refused}
	if l.src.Location != "" {
		out.KeyID = l.src.Key.KeyID()
	}
	if at := l.rec.CheckedAt; !at.IsZero() {
		out.CheckedAt = &at
	}
	if l.doc != nil {
		out.Created, out.Expires, out.Components = &l.doc.Created, &l.doc.Expires, len(l.doc.Components)
	}
	if l.err != nil {
		out.Error = l.err.Error()
	}
	return out
}

func (s *Service) put(ctx context.Context, kind, id string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.o.Store.PutRecord(ctx, Record{Kind: kind, ID: id, Data: b})
}
