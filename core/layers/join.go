package layers

import (
	"slices"
	"strings"
	"time"
)

// Which service used a record (F13, proven with a real BuildKit in CI).
//
// The description does not say: two services with the same base image and the
// same command leave records that read the same. The time does. BuildKit sets
// lastUsedAt of every record a build touches, and what it touches stands on the
// rest of the build's layers. So a record touched while exactly one build ran
// is that build's. While several ran, it is one's only when no other of them
// has a step with that command. In every other case nobody is named: the
// screens say "Shared between services", and the next build that runs alone
// settles it. What another one may have used without being named stays marked
// (Record.Mixed), and is never deleted as somebody's own (D481).

// Build is one run of BuildKit.
type Build struct {
	ID    string    `json:"id"`
	Owner Owner     `json:"owner"`
	Start time.Time `json:"start"`
	End   time.Time `json:"end"` // zero: it still runs, and its steps are not known yet
	// Done is when its last step ended. Until End BuildKit still let go of its layers.
	Done  time.Time `json:"done,omitzero"`
	Steps []string  `json:"steps"`
	Key   string    `json:"key,omitempty"` // CacheDescriptors.own_key
	// Open: its frontend may not know the key, so others can find its steps, and it theirs.
	Open bool `json:"open,omitempty"`
	// Unread: nobody read the records when it ended, and another build may have
	// used the same ones since. Without steps nobody knows what it did, either.
	Unread bool `json:"unread,omitempty"`
}

func (b *Build) covers(t time.Time) bool {
	return !t.Before(b.Start) && (b.End.IsZero() || !t.After(b.End))
}

// saw: the record was there before the build was done.
func (b *Build) saw(r *Record) bool { return b.Done.IsZero() || !r.Created.After(b.Done) }

// Join adds to each record the services of builds that used it. known are the
// owners found before, by record. It may run again with the same builds.
func Join(records []Record, known map[string][]Use, builds []Build, maxUses int) {
	steps := make([]map[string]bool, len(builds)) // nil: not known
	for i, b := range builds {
		if b.Unread && len(b.Steps) == 0 {
			continue
		}
		steps[i] = map[string]bool{}
		for _, name := range b.Steps {
			st := Parse(name)
			steps[i][st.Command] = true
			for _, f := range st.Folders {
				steps[i][folderKey(f)] = true
			}
		}
	}
	byID, keys := make(map[string]int, len(records)), make([]string, len(records))
	for i := range records {
		records[i].Owners = slices.Clone(known[records[i].ID])
		byID[records[i].ID] = i
		st := Parse(records[i].Description)
		if keys[i] = st.Command; st.Folder != "" {
			keys[i] = folderKey(st.Folder)
		}
	}
	used, perhaps := make([][]int, len(builds)), make([][]int, len(builds)) // records, by build
	keyed := make([]*Build, len(records))                                   // the build whose own key it has
	for i := range records {
		b, as, also := whose(&records[i], keys[i], builds, steps)
		if b >= 0 {
			used[b], keyed[i] = append(used[b], i), &builds[as]
		}
		for _, o := range also {
			perhaps[o] = append(perhaps[o], i)
		}
	}
	made := func(r *Record, o Owner) bool { // by a build of o: no other one ran then
		own := false
		for i := range builds {
			if builds[i].covers(r.Created) && builds[i].saw(r) {
				if own = builds[i].Owner == o; !own {
					return false
				}
			}
		}
		return own
	}
	below := func(queue []int) map[int]bool { // with all they stand on
		out := map[int]bool{}
		for ; len(queue) > 0; queue = queue[1:] {
			i := queue[0]
			if out[i] {
				continue
			}
			out[i] = true
			for _, p := range records[i].Parents {
				if j, ok := byID[p]; ok {
					queue = append(queue, j)
				}
			}
		}
		return out
	}
	type step struct {
		build int
		had   map[string]bool // the steps that can be told
	}
	var took []step // it has something from before that it did not have yet
	for n := range builds {
		b := &builds[n]
		if b.End.IsZero() {
			continue
		}
		mine, maybe := below(used[n]), below(perhaps[n])
		had, other := map[string]bool{}, b.Unread
		for _, set := range []map[int]bool{mine, maybe} {
			for i := range set {
				r := &records[i]
				had[keys[i]] = true
				if of := known[r.ID]; r.Created.Before(b.Start) && !owns(of, b.Owner) && !made(r, b.Owner) {
					other = true
					r.Mixed = r.Mixed || len(of) == 0 // nobody knows whose it is
				}
			}
		}
		for i := range maybe {
			records[i].Mixed = true
		}
		for i := range mine {
			if b.Owner == "" {
				records[i].Mixed = true
				continue
			}
			k := keyed[i]
			if k == nil || k.Owner != b.Owner {
				k = b
			}
			records[i].Owners = use(records[i].Owners, Use{Owner: b.Owner, Build: b.ID, At: b.End, Key: k.Key, Open: k.Open})
		}
		if other {
			took = append(took, step{n, had})
		}
	}
	// Those took over a result of somebody else's, and with it the steps behind
	// that: those of another stage, which BuildKit finds without loading them and
	// so never writes down as used. They may be needed the next time.
	for _, t := range took {
		b := &builds[t.build]
		for i := range records {
			r := &records[i]
			// A step made under another key is not found.
			found := !r.IsRun() || b.Open || len(r.Owners) == 0 || slices.ContainsFunc(r.Owners, func(u Use) bool { return u.Open || u.Key == b.Key })
			folder := strings.HasPrefix(keys[i], folderKey("")) // each service has its own, and a step that did not run used none
			if found && !folder && has(steps[t.build], keys[i]) && !t.had[keys[i]] && !r.Created.After(b.End) && b.saw(r) && !owns(r.Owners, b.Owner) {
				r.Mixed = true
			}
		}
	}
	for i := range records {
		o := records[i].Owners
		slices.SortFunc(o, func(a, b Use) int { return b.At.Compare(a.At) })
		records[i].Owners = o[:min(len(o), maxUses)]
	}
}

func folderKey(f string) string { return "\x00" + f }

// has: nil are the steps of a build of which nobody knows them.
func has(steps map[string]bool, key string) bool { return steps == nil || steps[key] }

func owns(of []Use, o Owner) bool {
	return slices.ContainsFunc(of, func(u Use) bool { return u.Owner == o })
}

// whose is the finished build a record was last used by, -1 when it cannot be
// told. as: the one of the same service whose own key it has. also: those that
// ran at the same time and may have used it too. BuildKit keeps only the last
// use, so this is the one chance to notice.
func whose(r *Record, key string, builds []Build, steps []map[string]bool) (by, as int, also []int) {
	at := r.LastUsed
	if at.IsZero() {
		at = r.Created
	}
	var ran, had []int
	for i := range builds {
		if !builds[i].covers(at) || !builds[i].saw(r) {
			continue
		}
		if builds[i].End.IsZero() { // what it did is not known yet: it is looked at again once it has ended
			return -1, -1, nil
		}
		ran = append(ran, i)
		if key != "" && has(steps[i], key) {
			had = append(had, i)
		}
	}
	if len(ran) == 0 {
		return -1, -1, nil
	}
	same := func(of []int) bool {
		return !slices.ContainsFunc(of, func(i int) bool { return builds[i].Owner != builds[of[0]].Owner })
	}
	if len(had) == 0 {
		had = ran
	}
	if !same(had) {
		return -1, -1, had
	}
	by = had[len(had)-1]
	as = by
	was := slices.IndexFunc(r.Owners, func(u Use) bool { return u.Owner == builds[by].Owner })
	maker := func(b *Build) bool { return r.IsRun() && !b.Start.After(r.Created) }
	for i := range builds {
		o := &builds[i]
		if o.Start.After(at) || o.End.Before(builds[by].Start) || !o.saw(r) || key != "" && !has(steps[i], key) {
			continue
		}
		// After a clear the build with the new key may end before the one without
		// it. A step keeps the key it was made with, and for the rest the newest
		// build says which it is.
		switch {
		case o.Owner != builds[by].Owner:
			also = append(also, i)
		case was >= 0 && r.IsRun():
			if o.Key == r.Owners[was].Key {
				as = i
			}
		case maker(o) != maker(&builds[as]):
			if maker(o) {
				as = i
			}
		case o.Start.After(builds[as].Start):
			as = i
		}
	}
	return by, as, also
}

func use(have []Use, u Use) []Use {
	for i := range have {
		if have[i].Owner == u.Owner {
			if u.At.After(have[i].At) {
				have[i] = u
			}
			return have
		}
	}
	return append(have, u)
}
