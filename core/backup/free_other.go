//go:build !unix

package backup

// freeBytes is unknown off Unix.
func freeBytes(string) (int64, bool) { return 0, false }
