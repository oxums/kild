//go:build linux

package microvm

import (
	"errors"
	"fmt"
	"strings"

	"golang.org/x/sys/unix"
)

// readXattrs reads all extended attributes of p, which may be a link.
func readXattrs(p string) (map[string][]byte, error) {
	buf := make([]byte, 64<<10) // the kernel's most, for the list and for a value
	n, err := unix.Llistxattr(p, buf)
	if n == 0 || errors.Is(err, unix.ENOTSUP) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list its extended attributes: %w", err)
	}
	out := map[string][]byte{}
	for k := range strings.SplitSeq(strings.TrimSuffix(string(buf[:n]), "\x00"), "\x00") {
		n, err := unix.Lgetxattr(p, k, buf)
		if err != nil {
			return nil, fmt.Errorf("read its extended attribute %s: %w", k, err)
		}
		out[k] = append([]byte{}, buf[:n]...)
	}
	return out, nil
}
