package rotation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/vars"
)

// Age is when a sealed value got the value it has now: the revision that
// last changed it. A value set before any rotation metadata existed is aged
// the same way (edge case 16), so no metadata is needed.
type Age struct {
	Since   time.Time `json:"since"`
	AtLeast bool      `json:"atLeast,omitempty" doc:"The history read (rotation.age.revision_scan) ends before the value changed: it is at least this old."`
	tag     string
}

// AgeBook holds the ages of one environment's sealed values as of a revision.
// Keys are "<owner>/<KEY>" (owner: a resource id or "shared").
type AgeBook struct {
	Revision int64
	Ages     map[string]Age
}

func tag(v string) string { s := sha256.Sum256([]byte(v)); return hex.EncodeToString(s[:8]) }

// sealedOf lists the sealed values of doc by key, as tags.
func sealedOf(doc *domain.Document) map[string]string {
	out := map[string]string{}
	if doc == nil {
		return out
	}
	for id, r := range doc.Resources {
		if r == nil {
			continue
		}
		for k, v := range r.Variables {
			if vars.IsSealed(v) {
				out[id+"/"+k] = tag(v.Value + "\x00" + v.SecretRef)
			}
		}
	}
	for k, v := range doc.SharedVariables {
		if vars.IsSealed(v) {
			out[SharedOwner+"/"+k] = tag(v.Value + "\x00" + v.SecretRef)
		}
	}
	return out
}

// LoadRevision reads one revision with its document.
type LoadRevision func(ctx context.Context, number int64) (*domain.Revision, error)

// Update brings the book to head. From nothing (or too far behind) it walks
// back from head until every value's change is found or limit revisions
// were read; after that it walks forward over the new revisions only, so a
// tick costs one read per new revision.
func (b *AgeBook) Update(ctx context.Context, head *domain.Revision, load LoadRevision, limit int) error {
	if b.Revision == head.Number && b.Ages != nil {
		return nil
	}
	if b.Ages == nil || b.Revision > head.Number || head.Number-b.Revision > int64(limit) {
		return b.rebuild(ctx, head, load, limit)
	}
	for n := b.Revision + 1; n <= head.Number; n++ {
		rev := head
		if n != head.Number {
			var err error
			if rev, err = load(ctx, n); err != nil {
				return err
			}
		}
		now := sealedOf(rev.Document)
		next := map[string]Age{}
		for k, t := range now {
			if a, ok := b.Ages[k]; ok && a.tag == t {
				next[k] = a
			} else {
				next[k] = Age{Since: rev.CreatedAt, tag: t}
			}
		}
		b.Ages, b.Revision = next, n
	}
	return nil
}

func (b *AgeBook) rebuild(ctx context.Context, head *domain.Revision, load LoadRevision, limit int) error {
	cur := sealedOf(head.Document)
	ages := map[string]Age{}
	open := map[string]bool{}
	for k, t := range cur {
		ages[k] = Age{Since: head.CreatedAt, tag: t}
		open[k] = true
	}
	n, read := head.Number-1, 1
	for ; n >= 1 && len(open) > 0 && read < limit; n, read = n-1, read+1 {
		rev, err := load(ctx, n)
		if err != nil {
			return err
		}
		then := sealedOf(rev.Document)
		for k := range open {
			if then[k] == cur[k] {
				a := ages[k]
				a.Since = rev.CreatedAt
				ages[k] = a
			} else {
				delete(open, k)
			}
		}
	}
	if n >= 1 { // stopped by the limit, not by the start of history
		for k := range open {
			a := ages[k]
			a.AtLeast = true
			ages[k] = a
		}
	}
	b.Ages, b.Revision = ages, head.Number
	return nil
}
