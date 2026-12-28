package layers

import (
	"slices"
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
// settles it.

// Build is one run of BuildKit.
type Build struct {
	ID    string    `json:"id"`
	Owner Owner     `json:"owner"`
	Start time.Time `json:"start"`
	End   time.Time `json:"end"` // zero: it still runs, and its steps are not known yet
	Steps []string  `json:"steps"`
}

func (b *Build) covers(t time.Time) bool {
	return !t.Before(b.Start) && (b.End.IsZero() || !t.After(b.End))
}

// Join adds to each record the services of builds that used it. known are the
// owners found before, by record. It may run again with the same builds.
func Join(records []Record, known map[string][]Use, builds []Build, maxUses int) {
	steps := make([]map[string]bool, len(builds))
	for i, b := range builds {
		steps[i] = map[string]bool{}
		for _, name := range b.Steps {
			st := Parse(name)
			steps[i][st.Command] = true
			for _, f := range st.Folders {
				steps[i][folderKey(f)] = true
			}
		}
	}
	byID := make(map[string]int, len(records))
	for i := range records {
		records[i].Owners = slices.Clone(known[records[i].ID])
		byID[records[i].ID] = i
	}
	touched := map[int][]int{} // build → records
	for i := range records {
		if b := whose(&records[i], builds, steps); b >= 0 {
			touched[b] = append(touched[b], i)
		}
	}
	for b, queue := range touched {
		if builds[b].Owner == "" {
			continue
		}
		seen := map[int]bool{}
		for ; len(queue) > 0; queue = queue[1:] {
			i := queue[0]
			if seen[i] {
				continue
			}
			seen[i] = true
			records[i].Owners = use(records[i].Owners, Use{Owner: builds[b].Owner, Build: builds[b].ID, At: builds[b].End})
			for _, p := range records[i].Parents {
				if j, ok := byID[p]; ok {
					queue = append(queue, j)
				}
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

// whose is the finished build a record was last used by, -1 when it cannot be told.
func whose(r *Record, builds []Build, steps []map[string]bool) int {
	at := r.LastUsed
	if at.IsZero() {
		at = r.Created
	}
	var ran []int
	running := false
	for i := range builds {
		if builds[i].covers(at) {
			ran = append(ran, i)
			running = running || builds[i].End.IsZero()
		}
	}
	if len(ran) == 0 || running {
		return -1
	}
	same := func(of []int) bool {
		return !slices.ContainsFunc(of, func(i int) bool { return builds[i].Owner != builds[of[0]].Owner })
	}
	if same(ran) {
		return ran[len(ran)-1]
	}
	st := Parse(r.Description)
	key := st.Command
	if st.Folder != "" {
		key = folderKey(st.Folder)
	}
	var had []int
	for _, i := range ran {
		if key != "" && steps[i][key] {
			had = append(had, i)
		}
	}
	if len(had) == 0 || !same(had) {
		return -1
	}
	return had[len(had)-1]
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
