//go:build !linux

package tree

import "testing"

func fillMore(t *testing.T, _ string) {
	t.Log("not on Linux: no owners, hard links, fifos, extended attributes, files with holes or names that are not UTF-8")
}

func checkMore(*testing.T, string) {}
