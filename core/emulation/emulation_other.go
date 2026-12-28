//go:build !linux

package emulation

import "context"

// Here is Look: only Linux has handlers.
func Here(dir string) map[string]Handler { return Look(dir) }

// Blocked says why this machine cannot emulate.
func Blocked(string) *Problem { return &Problem{Code: NotLinux} }

// Register adds Kild's handler for arch.
func Register(string, string, string) error { return &Problem{Code: NotLinux} }

// Unregister removes Kild's handler for arch.
func Unregister(string, string) error { return nil }

// Works runs a program of arch.
func Works(context.Context, string, string) error { return &Problem{Code: NotLinux} }
