//go:build !linux

package cgroup

import (
	"context"
	"time"
)

// Make is Linux only.
func Make(string, []Limit) error { return ErrUnsupported }

// Move is Linux only.
func Move(string, int) error { return ErrUnsupported }

// CanLimitSwap is Linux only.
func CanLimitSwap() bool { return false }

// LimitSwap is Linux only.
func LimitSwap(string, int64) error { return ErrUnsupported }

// ErrNoReclaim: Reclaim needs a kernel that has the file.
var ErrNoReclaim = ErrUnsupported

// CanReclaim is Linux only.
func CanReclaim() bool { return false }

// Reclaim is Linux only.
func Reclaim(context.Context, string, uint64, uint64) (uint64, error) { return 0, ErrUnsupported }

// BringBack is Linux only.
func BringBack(context.Context, string, uint64) error { return ErrUnsupported }

// End is Linux only.
func End(string, time.Duration) error { return ErrUnsupported }
