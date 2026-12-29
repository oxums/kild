//go:build !unix

package dir

// freeBytes is unknown off Unix; the free-space floor is not checked there.
func freeBytes(string) (uint64, bool) { return 0, false }

// totalBytes is unknown off Unix.
func totalBytes(string) uint64 { return 0 }
