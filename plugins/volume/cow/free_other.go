//go:build !unix

package cow

// StatfsFree is unknown off Unix; the free-space floor is not checked there.
func StatfsFree(string) (uint64, bool) { return 0, false }

// StatfsTotal is unknown off Unix.
func StatfsTotal(string) uint64 { return 0 }
