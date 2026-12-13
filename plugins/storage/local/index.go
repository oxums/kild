package local

import (
	"encoding/base64"
	"slices"
	"sort"
	"strings"
)

// Headers are an object's system headers and user metadata.
type Headers struct {
	ContentType        string            `json:"contentType,omitempty"`
	CacheControl       string            `json:"cacheControl,omitempty"`
	ContentDisposition string            `json:"contentDisposition,omitempty"`
	ContentEncoding    string            `json:"contentEncoding,omitempty"`
	ContentLanguage    string            `json:"contentLanguage,omitempty"`
	Metadata           map[string]string `json:"metadata,omitempty"`
}

// entry is an object's sidecar file (objects/<hh>/<hash>.json) and its index entry.
type entry struct {
	Key        string  `json:"key"`
	Data       string  `json:"data"` // data file name, next to the sidecar
	Size       uint64  `json:"size"`
	ETag       string  `json:"etag"`
	ModifiedMs int64   `json:"modifiedMs"`
	Parts      uint32  `json:"parts,omitempty"`
	Headers    Headers `json:"headers"`
}

// index is a bucket's objects sorted by key. Inserts are a binary search and a
// memmove of the key slice (~40 µs at 100k keys), so listing never sorts.
type index struct {
	keys  []string
	m     map[string]*entry
	bytes uint64
}

func newIndex() *index { return &index{m: map[string]*entry{}} }

func (ix *index) put(e *entry) {
	if old, ok := ix.m[e.Key]; ok {
		ix.bytes -= old.Size
	} else {
		i, _ := slices.BinarySearch(ix.keys, e.Key)
		ix.keys = slices.Insert(ix.keys, i, e.Key)
	}
	ix.m[e.Key] = e
	ix.bytes += e.Size
}

func (ix *index) del(key string) *entry {
	old, ok := ix.m[key]
	if !ok {
		return nil
	}
	delete(ix.m, key)
	ix.bytes -= old.Size
	if i, found := slices.BinarySearch(ix.keys, key); found {
		ix.keys = slices.Delete(ix.keys, i, i+1)
	}
	return old
}

// past is the smallest string greater than every key that starts with p.
// Keys are valid UTF-8, which never contains the byte 0xff.
func past(p string) string { return p + "\xff" }

// listing is one ListObjects page.
type listing struct {
	objects  []*entry
	prefixes []string
	more     bool
	next     string // continuation token
}

// list pages through keys with S3's ListObjectsV2 rules. after is exclusive.
// A common prefix is skipped in one binary search, so a delimiter listing
// over 100k keys under few folders stays O(folders · log n).
func (ix *index) list(prefix, delim, after string, limit int) listing {
	var out listing
	from := prefix
	if after >= from {
		from = after
	}
	i := sort.SearchStrings(ix.keys, from)
	if i < len(ix.keys) && ix.keys[i] == after {
		i++
	}
	last := ""
	for i < len(ix.keys) {
		k := ix.keys[i]
		if !strings.HasPrefix(k, prefix) {
			break
		}
		if len(out.objects)+len(out.prefixes) == limit {
			out.more = true
			break
		}
		if delim != "" {
			if j := strings.Index(k[len(prefix):], delim); j >= 0 {
				cp := k[:len(prefix)+j+len(delim)]
				out.prefixes = append(out.prefixes, cp)
				last = past(cp)
				i = sort.SearchStrings(ix.keys, last)
				continue
			}
		}
		out.objects = append(out.objects, ix.m[k])
		last = k
		i++
	}
	if out.more {
		out.next = base64.RawURLEncoding.EncodeToString([]byte(last))
	}
	return out
}

func decodeToken(tok string) (string, bool) {
	b, err := base64.RawURLEncoding.DecodeString(tok)
	return string(b), err == nil
}
