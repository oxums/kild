//go:build !unix && !windows

package local

// freeBytes is unknown off Unix and Windows; the free-space floor is not checked there.
func freeBytes(string) (uint64, bool) { return 0, false }
