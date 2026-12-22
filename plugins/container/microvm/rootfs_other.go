//go:build !linux

package microvm

func readXattrs(string) (map[string][]byte, error) { return nil, nil }
