//go:build !linux

package cgroup

import "time"

// Make is Linux only.
func Make(string, []Limit) error { return ErrUnsupported }

// Move is Linux only.
func Move(string, int) error { return ErrUnsupported }

// End is Linux only.
func End(string, time.Duration) error { return ErrUnsupported }
