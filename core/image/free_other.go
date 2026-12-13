//go:build !unix

package image

func freeBytes(string) (uint64, bool) { return 0, false }
