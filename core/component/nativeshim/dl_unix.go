//go:build linux || darwin || freebsd

package nativeshim

import "github.com/ebitengine/purego"

// RTLD_LOCAL keeps the library's symbols to itself (no clashes with another library's).
func dlopen(path string) (uintptr, error) {
	return purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_LOCAL)
}

func dlsym(h uintptr, name string) (uintptr, error) { return purego.Dlsym(h, name) }
