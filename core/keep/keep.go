// Package keep says what a lower "how much to keep" deletes, before it is saved.
package keep

import (
	"fmt"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/helpers"
)

// Loss is what one place loses.
type Loss struct {
	Env, Resource string // where; Name when it is something else
	Name          string
	One, Many     string // what is deleted: "backup", "backups"
	Count         int
	Bytes         int64
	Oldest        time.Time
	Note          string // a sentence to add, or, without a count, all there is to say
}

// most is how many places are named; the rest is counted.
const most = 5

// Say puts losses into sentences, "" when nothing is lost. name says where one is.
func Say(ls []Loss, name func(Loss) string) string {
	var lost, notes []string
	var more Loss
	rest := 0
	for _, l := range ls {
		if l.Note != "" {
			notes = append(notes, l.Note)
		}
		if l.Count == 0 {
			continue
		}
		if len(lost) == most {
			rest++
			more.Count += l.Count
			more.Bytes += l.Bytes
			more.One, more.Many = l.One, l.Many
			if more.Oldest.IsZero() || l.Oldest.Before(more.Oldest) {
				more.Oldest = l.Oldest
			}
			continue
		}
		lost = append(lost, l.count()+" of "+name(l)+l.size())
	}
	if rest > 0 {
		lost = append(lost, fmt.Sprintf("%s in %d more places%s", more.count(), rest, more.size()))
	}
	out := ""
	if len(lost) > 0 {
		out = "This deletes " + strings.Join(lost, "; ") + "."
	}
	return strings.TrimSpace(out + " " + strings.Join(notes, " "))
}

func (l Loss) count() string {
	if l.Count == 1 {
		return "1 " + l.One
	}
	return fmt.Sprintf("%d %s", l.Count, l.Many)
}

func (l Loss) size() string {
	var in []string
	if l.Bytes > 0 {
		in = append(in, helpers.HumanBytes(l.Bytes))
	}
	if !l.Oldest.IsZero() {
		in = append(in, "the oldest from "+l.Oldest.UTC().Format("2006-01-02"))
	}
	if len(in) == 0 {
		return ""
	}
	return " (" + strings.Join(in, ", ") + ")"
}
