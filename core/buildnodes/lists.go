package buildnodes

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/store"
)

// Build Lists (D493): which machines build, how the next one is picked, and which
// come after them. A list belongs to the instance or to one workspace. Which one a
// build has is the setting build.list, or the service's own choice.
//
// The list Default is there without anybody making it, and is a record once
// somebody changed it: every machine that may build, and the server last.

const (
	listKind = "build.list"      // the records
	turnKind = "build.list_turn" // who had the last turn, by the list's id
)

// DefaultList is the id of the list that is always there.
const DefaultList = "default"

// What happens to the build cache of a list's builds.
const (
	CacheKeep  = "keep"  // each machine has its own
	CacheShare = "share" // and the layers also go to the server's registry, for the others
	CacheClear = "clear" // deleted after each build
)

var caches = []string{CacheKeep, CacheShare, CacheClear}

// EventLists says on config.<scope>[.<id>] that a list there was made, changed or deleted.
const EventLists = "build.list.updated"

var (
	// SetList is which list is used.
	SetList = config.NewString("build.list", DefaultList, group, config.ClientVisible(), config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment),
		config.Desc("Build list", "Which machines build the images: the id or the name of a build list (Settings, Build lists). A service can have its own choice in its Build settings. A list that is gone counts as not set."))
	setListMax = config.NewInt("build.list.max", 50, group, config.IsAdvanced(), config.Range(1, 1000),
		config.Desc("Build lists in one place", "How many build lists the instance or one workspace may have."))
	setByRoom = config.NewFloat("build.nodes.weight.resources", 1, group, config.IsAdvanced(), config.Range(0, 100),
		config.Desc("Auto: what free resources count", "How much free memory and processor count when a build list picks a machine with Auto, next to the build cache and the processor. 0: not at all."))
	setByCache = config.NewFloat("build.nodes.weight.cache", 1, group, config.IsAdvanced(), config.Range(0, 100),
		config.Desc("Auto: what the build cache counts", "How much it counts that a machine built this service before, so that its build cache is there. 0: not at all."))
	setByArch = config.NewFloat("build.nodes.weight.architecture", 1, group, config.IsAdvanced(), config.Range(0, 100),
		config.Desc("Auto: what the processor counts", "How much it counts that a machine has the image's processor and need not emulate it. 0: not at all."))
	setSharedWorth = config.NewFloat("build.nodes.weight.shared_cache", 0.5, group, config.IsAdvanced(), config.Range(0, 1),
		config.Desc("Auto: what a shared build cache counts", "With a build list whose machines share the build cache: what the cache of another machine is worth, next to 1 for the machine's own. It has to be downloaded first."))
	// SetCacheFresh is how long a build cache is worth something in the choice.
	SetCacheFresh = config.NewDuration("build.nodes.cache_fresh", 7*24*time.Hour, group, config.UnitOf("ms"), config.IsAdvanced(), config.Range(60_000, 365*24*3_600_000),
		config.Desc("Auto: how long a build cache counts", "Right after a build of a service on a machine, its cache there counts in full. That falls to nothing over this time."))
)

// BuildList is a Build List.
type BuildList struct {
	ID       string `json:"id"`
	Scope    string `json:"scope" enum:"instance,workspace"`
	ScopeID  string `json:"scopeId,omitempty" doc:"The workspace's id."`
	Name     string `json:"name"`
	Everyone bool   `json:"everyMachine" doc:"Every machine that may build shares the builds, also those that join later. pool is empty then."`
	// The machines are ids, and placement.Server.
	Pool      []string  `json:"pool" nullable:"false" doc:"The machines that share the builds: node ids, and server for the server's own. With round_robin in the order of their turns."`
	Strategy  string    `json:"strategy" enum:"auto,resources,round_robin,spare_server" doc:"How the next machine of the pool is picked. auto: free memory and processor, the build cache of the service, and the image's processor together. resources: the most free memory and processor. round_robin: one after the other. spare_server: machines of the image's processor first and the server last, so that it keeps its power for what it runs."`
	Fallbacks []string  `json:"fallbacks" nullable:"false" doc:"Machines that build when none of the pool can, in this order. One that is only busy is waited for."`
	Cache     string    `json:"cache" enum:"keep,share,clear" doc:"What happens to the build cache of services. keep: each machine keeps its own. share: after a build its layers also go to the server's registry, and the next machine starts from them. clear: the machine deletes what only this service used, after each build."`
	Revision  int       `json:"revision" doc:"Goes up with every change. 0: nobody changed the list Default yet."`
	UpdatedAt time.Time `json:"updatedAt,omitzero"`
}

func (l *BuildList) has(node string) bool {
	return slices.Contains(l.Pool, node) || slices.Contains(l.Fallbacks, node)
}

func builtin() BuildList {
	return BuildList{ID: DefaultList, Scope: string(config.ScopeInstance), Name: "Default", Everyone: true, Pool: []string{}, Strategy: placement.BuildSpare, Fallbacks: []string{}, Cache: CacheKeep}
}

// Problem is an error a person can act on.
type Problem struct {
	Status              int
	Code, Title, Detail string
}

func (p *Problem) Error() string                          { return p.Title + ": " + p.Detail }
func (p *Problem) Problem() (int, string, string, string) { return p.Status, p.Code, p.Title, p.Detail }

// Lists keeps the Build Lists. A build that waits looks at them all the time, so they are in memory.
type Lists struct {
	st    store.Store
	cfg   *config.Resolver
	log   *slog.Logger
	nodes Machines

	writing sync.Mutex // before mu, and held while the database is asked: what is in memory is from the last time

	mu    sync.Mutex
	known bool
	err   error             // why they are not known
	all   []BuildList       // oldest first; without Default while nobody changed it
	turn  map[string]string // by list: the machine that had the last turn
}

// NewLists reads the lists with their first use.
func NewLists(st store.Store, cfg *config.Resolver, log *slog.Logger, m Machines) *Lists {
	return &Lists{st: st, cfg: cfg, log: log, nodes: m, turn: map[string]string{}}
}

func records(ctx context.Context, ops store.Ops, kind string, each func(*store.Record) error) error {
	for page := (store.Page{Limit: 500}); ; {
		list, err := ops.ListRecords(ctx, store.RecordFilter{Kind: kind}, page)
		if err != nil {
			return err
		}
		for _, r := range list.Items {
			if err := each(r); err != nil {
				return fmt.Errorf("%s %s: %w", kind, r.ID, err)
			}
		}
		if list.Next == "" {
			return nil
		}
		page.After = list.Next
	}
}

func readLists(ctx context.Context, ops store.Ops) (all []BuildList, err error) {
	err = records(ctx, ops, listKind, func(r *store.Record) error {
		var l BuildList
		if err := json.Unmarshal(r.Data, &l); err != nil {
			return err
		}
		l.Cache = cmp.Or(l.Cache, CacheKeep)
		all = append(all, l)
		return nil
	})
	return all, err
}

// ready has the lists in memory. Until that worked no build is given to a machine:
// one that a list keeps free must not build because a database did not answer.
func (s *Lists) ready(ctx context.Context) error {
	known := func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.known }
	if known() {
		return nil
	}
	s.writing.Lock()
	defer s.writing.Unlock()
	if known() {
		return nil
	}
	turn := map[string]string{}
	all, err := readLists(ctx, s.st)
	if err == nil {
		err = records(ctx, s.st, turnKind, func(r *store.Record) error {
			var node string
			err := json.Unmarshal(r.Data, &node)
			turn[r.ID] = node
			return err
		})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err = err; err != nil {
		return unread(err)
	}
	s.all, s.turn, s.known = all, turn, true
	return nil
}

func unread(err error) error {
	return &Problem{http.StatusServiceUnavailable, "build_lists_unread", "The build lists could not be read", "The database did not answer, so no build starts: it could be on a machine that a list keeps free. It goes on by itself once it does (kild doctor). It says: " + err.Error()}
}

// spare says whether a list keeps the server free of builds, or might: then a build
// must not run there because no other machine is left.
func (s *Lists) spare() bool {
	if s == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), setLook.Get(s.cfg, config.Instance))
	defer cancel()
	if s.ready(ctx) != nil {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.ContainsFunc(s.all, func(l BuildList) bool { return !l.Everyone && !l.has(placement.Server) })
}

// All are the lists that count in a workspace, its own first and Default after
// the instance's others. "*": those of everybody.
func (s *Lists) All(ctx context.Context, workspace string) ([]BuildList, error) {
	if err := s.ready(ctx); err != nil {
		return nil, err
	}
	return s.in(workspace), nil
}

func (s *Lists) in(workspace string) []BuildList {
	s.mu.Lock()
	defer s.mu.Unlock()
	out, def := []BuildList{}, builtin()
	for _, l := range s.all {
		if l.ID == DefaultList {
			def = l
		} else if l.Scope == string(config.ScopeInstance) || workspace == "*" || l.ScopeID == workspace {
			out = append(out, l)
		}
	}
	slices.SortStableFunc(out, func(a, b BuildList) int { return strings.Compare(b.Scope, a.Scope) })
	return append(out, def)
}

// Find is the list that somebody means by an id or a name, in a workspace.
func Find(lists []BuildList, ref string) (BuildList, bool) {
	ref = strings.TrimSpace(ref)
	for _, same := range []func(BuildList) bool{func(l BuildList) bool { return l.ID == ref }, func(l BuildList) bool { return strings.EqualFold(l.Name, ref) }} {
		if i := slices.IndexFunc(lists, same); i >= 0 && ref != "" {
			return lists[i], true
		}
	}
	return BuildList{}, false
}

// Pick is the list of a build, and where that was chosen: "service", or what set
// build.list. choice is the service's own. What names a list that is gone, or one of
// another workspace, counts as not set.
func Pick(cfg *config.Resolver, lists []BuildList, chain config.Chain, choice string) (BuildList, config.Resolved, bool) {
	if l, ok := Find(lists, choice); ok {
		return l, config.Resolved{}, true
	}
	r := cfg.Resolve(SetList.Key, chain)
	l, ok := Find(lists, text(r.Value))
	for ; !ok && r.Ref != nil && r.Ref.Scope != config.ScopeInstance; l, ok = Find(lists, text(r.Value)) {
		r = cfg.Resolve(SetList.Key, above(chain, r.Ref.Scope))
	}
	if !ok {
		l, _ = Find(lists, DefaultList)
	}
	return l, r, false
}

func text(v any) string { s, _ := v.(string); return s }

// above is the part of a chain that a scope inherits from.
func above(chain config.Chain, s config.Scope) (out config.Chain) {
	order := []config.Scope{config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment}
	for _, ref := range chain {
		if slices.Index(order, ref.Scope) < slices.Index(order, s) {
			out = append(out, ref)
		}
	}
	return out
}

func workspaceOf(chain config.Chain) string {
	for _, ref := range chain {
		if ref.Scope == config.ScopeWorkspace {
			return ref.ID
		}
	}
	return ""
}

// CacheOf is what happens to the build cache of a build. It is asked once, when the build starts.
func (s *Lists) CacheOf(ctx context.Context, chain config.Chain, choice string) (string, error) {
	if s == nil {
		return CacheKeep, nil
	}
	if err := s.ready(ctx); err != nil {
		return "", err
	}
	l, err := s.of(chain, choice)
	return l.Cache, err
}

// of is the list of a build as it is now. It asks no database for the lists: ready did.
// chain names the workspace.
func (s *Lists) of(chain config.Chain, choice string) (BuildList, error) {
	s.mu.Lock()
	known, err := s.known, s.err
	s.mu.Unlock()
	if !known {
		return BuildList{}, unread(cmp.Or(err, errors.New("they are still being read")))
	}
	l, _, _ := Pick(s.cfg, s.in(workspaceOf(chain)), chain, choice)
	return l, nil
}

// Rule is a list as placement.DecideBuild takes it.
func (s *Lists) Rule(l BuildList) placement.BuildList {
	s.mu.Lock()
	defer s.mu.Unlock()
	return placement.BuildList{Name: l.Name, Some: !l.Everyone, Pool: l.Pool, Strategy: l.Strategy, Fallbacks: l.Fallbacks, Last: s.turn[l.ID],
		Resources: setByRoom.Get(s.cfg, config.Instance), Cache: setByCache.Get(s.cfg, config.Instance), Processor: setByArch.Get(s.cfg, config.Instance)}
}

// had says that a machine has its turn now. keep writes that down, for after a restart.
func (s *Lists) had(list, node string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.turn[list] = node
}

func (s *Lists) keep(list string) {
	s.writing.Lock() // the newest turn is the last one that is written
	defer s.writing.Unlock()
	s.mu.Lock()
	node, there := s.turn[list]
	s.mu.Unlock()
	if !there { // it was deleted meanwhile
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), setLook.Get(s.cfg, config.Instance))
	defer cancel()
	raw, _ := json.Marshal(node)
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		return tx.PutRecord(ctx, &store.Record{Kind: turnKind, ID: list, Data: raw})
	})
	if err != nil {
		s.log.Warn("whose turn it was to build could not be saved. After a restart the turns start from an older one", "list", list, "err", err)
	}
}

// ---- changing them ----

const maxListName = 64

// check is what is wrong with a list. was is the one before it, zero for a new one.
func (s *Lists) check(l, was *BuildList, others []BuildList) error {
	invalid := func(title, detail string) error {
		return &Problem{http.StatusUnprocessableEntity, "invalid", title, detail}
	}
	l.Name = strings.Join(strings.Fields(l.Name), " ")
	if l.Name == "" || utf8.RuneCountInString(l.Name) > maxListName || strings.ContainsFunc(l.Name, func(r rune) bool { return r < ' ' }) {
		return invalid("This name does not work", fmt.Sprintf("A build list needs a name of 1 to %d characters, such as Fast machines.", maxListName))
	}
	n := 0
	for _, o := range others {
		here := o.Scope == l.Scope && o.ScopeID == l.ScopeID
		if o.ID == l.ID || !here && o.ID != DefaultList { // two that are called Default are one too many also in a workspace
			continue
		}
		if here {
			n++
		}
		if strings.EqualFold(o.Name, l.Name) || o.ID == strings.ToLower(l.Name) {
			return &Problem{http.StatusConflict, "name_taken", "There is a build list with this name", o.Name + " is there already. Change that one, or use another name."}
		}
	}
	if limit := setListMax.Get(s.cfg, config.Instance); was.ID == "" && n >= limit {
		return &Problem{http.StatusConflict, "too_many_lists", "There are too many build lists here", fmt.Sprintf("One place may have %d (build.list.max). Delete one that nothing uses, or raise that setting.", limit)}
	}
	if l.Strategy = cmp.Or(l.Strategy, placement.BuildAuto); !slices.Contains(placement.BuildStrategies, l.Strategy) {
		return invalid("Not a way to pick a machine", fmt.Sprintf("%q is none. Use %s.", nodes.Clean(l.Strategy, 40), strings.Join(placement.BuildStrategies, ", ")))
	}
	if l.Cache = cmp.Or(l.Cache, was.Cache); l.Cache == "" { // one machine has nobody to share with
		l.Cache = CacheKeep
		if l.Everyone || len(l.Pool)+len(l.Fallbacks) > 1 {
			l.Cache = CacheShare
		}
	}
	if !slices.Contains(caches, l.Cache) {
		return invalid("Not a thing to do with the build cache", fmt.Sprintf("%q is none. Use %s.", nodes.Clean(l.Cache, 40), strings.Join(caches, ", ")))
	}
	if l.Everyone {
		l.Pool = nil
	}
	places, err := s.nodes.BuildPlaces()
	if err != nil {
		return &Problem{http.StatusServiceUnavailable, "nodes_unknown", "The machines are not known yet", err.Error() + ". Try again in a moment."}
	}
	seen := map[string]bool{}
	for _, part := range []*[]string{&l.Pool, &l.Fallbacks} {
		ids := make([]string, 0, len(*part))
		for _, ref := range *part {
			p, known := nodes.BuildPlace{ID: placement.Server, Name: placement.Server, Role: nodes.RoleServices}, ref == placement.Server
			if known && SetUseServer.Get(s.cfg, config.Instance) {
				p.Role = nodes.RoleBuilds
			}
			if i := slices.IndexFunc(places, func(p nodes.BuildPlace) bool { return p.ID == ref || p.Name == ref }); !known && i >= 0 {
				p, known = places[i], true
			}
			switch {
			case !known && was.has(ref): // it was removed, and could not be taken out then
				continue
			case !known:
				return invalid("There is no such machine", fmt.Sprintf("%q is not a machine of this Kild. kild nodes lists them, and the server itself is called server.", nodes.Clean(ref, 64)))
			case seen[p.ID]:
				return invalid("A machine is in the list twice", named(p.Name)+" can be in the pool or a fallback, and only once. Take it out of one of them.")
			case !nodes.Builds(p.Role) && !was.has(p.ID): // one that was there stays, and is left out of every choice
				return &Problem{http.StatusConflict, "builds_nothing", capital(named(p.Name)) + " does not build", fmt.Sprintf("It is for services only. Let it build first: kild nodes role %s both.", p.Name)}
			}
			seen[p.ID] = true
			ids = append(ids, p.ID)
		}
		*part = ids
	}
	if !l.Everyone && len(l.Pool) == 0 {
		return invalid("The pool is empty", "A build list needs at least one machine in its pool. Add one, or have every machine that may build share the builds.")
	}
	return nil
}

var errNoList = &Problem{http.StatusNotFound, "not_found", "This build list is gone", "Somebody deleted it. Load the page again."}

// Get is one list, by its id.
func (s *Lists) Get(ctx context.Context, id string) (BuildList, error) {
	all, err := s.All(ctx, "*")
	if err != nil {
		return BuildList{}, err
	}
	if i := slices.IndexFunc(all, func(l BuildList) bool { return l.ID == id }); i >= 0 {
		return all[i], nil
	}
	return BuildList{}, errNoList
}

// Check says what is wrong with a list that somebody is still writing, as far as one
// sees it from a workspace: nothing here tells what another one has.
func (s *Lists) Check(ctx context.Context, workspace string, l *BuildList) error {
	all, err := s.All(ctx, workspace)
	if err != nil {
		return err
	}
	if l.Scope == string(config.ScopeWorkspace) {
		l.ScopeID = workspace
	}
	was := BuildList{}
	if l.ID != "" {
		i := slices.IndexFunc(all, func(o BuildList) bool { return o.ID == l.ID })
		if i < 0 {
			return errNoList
		}
		was = all[i]
		l.Scope, l.ScopeID = was.Scope, was.ScopeID
	}
	return s.check(l, &was, all)
}

// Save makes a list, or changes one: l has the revision that was read. Builds
// that wait go by the new one, and one that runs is not moved.
func (s *Lists) Save(ctx context.Context, l BuildList) (BuildList, error) {
	return s.change(ctx, func(all []BuildList) (*BuildList, error) {
		was := BuildList{}
		if l.ID != "" {
			i := slices.IndexFunc(all, func(o BuildList) bool { return o.ID == l.ID })
			switch {
			case i >= 0:
				was = all[i]
			case l.ID == DefaultList:
				was = builtin()
			default:
				return nil, errNoList
			}
			if was.Revision != l.Revision {
				return nil, &Problem{http.StatusConflict, "list_changed", "Somebody else changed this build list", "It is no longer as you read it. Load it again, and make your change once more."}
			}
			l.Scope, l.ScopeID = was.Scope, was.ScopeID
		}
		if err := s.check(&l, &was, append(all, builtinUnless(all)...)); err != nil {
			return nil, err
		}
		l.ID = cmp.Or(l.ID, domain.NewID("list"))
		l.Revision, l.UpdatedAt = l.Revision+1, time.Now().UTC()
		if l.ID == DefaultList && was.Revision == 0 { // not 1 again: somebody may have it open from before it was reset
			l.Revision = int(l.UpdatedAt.UnixMilli())
		}
		return &l, nil
	})
}

func builtinUnless(all []BuildList) []BuildList {
	if slices.ContainsFunc(all, func(l BuildList) bool { return l.ID == DefaultList }) {
		return nil
	}
	return []BuildList{builtin()}
}

// Remove deletes a list. Default becomes what it was at first.
func (s *Lists) Remove(ctx context.Context, id string) error {
	return s.write(ctx, func(tx store.Tx, all []BuildList) error {
		i := slices.IndexFunc(all, func(l BuildList) bool { return l.ID == id })
		if i < 0 && id == DefaultList { // it is as it was at first
			return nil
		}
		if i < 0 {
			return errNoList
		}
		if err := tx.DeleteRecord(ctx, listKind, id); err != nil {
			return err
		}
		if err := tx.DeleteRecord(ctx, turnKind, id); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return emitList(ctx, tx, &all[i])
	})
}

// Forget takes a machine that was removed out of every list.
func (s *Lists) Forget(ctx context.Context, node string) error {
	return s.write(ctx, func(tx store.Tx, all []BuildList) error {
		for _, l := range all {
			if !l.has(node) {
				continue
			}
			not := func(id string) bool { return id == node }
			l.Pool, l.Fallbacks = slices.DeleteFunc(slices.Clone(l.Pool), not), slices.DeleteFunc(slices.Clone(l.Fallbacks), not)
			l.Revision, l.UpdatedAt = l.Revision+1, time.Now().UTC()
			if err := putList(ctx, tx, &l); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Lists) change(ctx context.Context, f func(all []BuildList) (*BuildList, error)) (out BuildList, err error) {
	err = s.write(ctx, func(tx store.Tx, all []BuildList) error {
		l, err := f(all)
		if err != nil {
			return err
		}
		out = *l
		return putList(ctx, tx, l)
	})
	return out, err
}

// write changes the records as they are in the database, and then what is in memory.
func (s *Lists) write(ctx context.Context, f func(tx store.Tx, all []BuildList) error) error {
	s.writing.Lock()
	defer s.writing.Unlock()
	var was, now []BuildList
	read := false
	err := s.st.Tx(ctx, func(tx store.Tx) (err error) {
		if was, err = readLists(ctx, tx); err != nil {
			return err
		}
		read = true
		if err = f(tx, was); err != nil {
			return err
		}
		now, err = readLists(ctx, tx)
		return err
	})
	if err != nil { // what it had before: an answer of the database may have been lost the last time
		now = was
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if read {
		s.all = now
		maps.DeleteFunc(s.turn, func(id, _ string) bool {
			return !slices.ContainsFunc(now, func(l BuildList) bool { return l.ID == id })
		})
	}
	return err
}

func putList(ctx context.Context, tx store.Tx, l *BuildList) error {
	raw, err := json.Marshal(l)
	if err != nil {
		return err
	}
	if err := tx.PutRecord(ctx, &store.Record{Kind: listKind, ID: l.ID, Scope: l.Scope, ScopeID: l.ScopeID, Data: raw}); err != nil {
		return err
	}
	return emitList(ctx, tx, l)
}

func emitList(ctx context.Context, tx store.Tx, l *BuildList) error {
	return tx.Emit(store.NewEvent(ctx, domain.TopicConfig(l.Scope, l.ScopeID), EventLists, l.ID, map[string]string{"id": l.ID, "scope": l.Scope, "scopeId": l.ScopeID}))
}
