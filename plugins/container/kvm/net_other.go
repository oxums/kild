//go:build !linux

package kvm

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"time"
)

type otherNet struct{}

func newHostNet() hostNet { return otherNet{} }

var errLinux = errors.New("virtual machines need Linux")

func (otherNet) Check() error {
	return fmt.Errorf("virtual machines need Linux with KVM and Incus, and this machine runs %s. Kild on a Linux server can run them", runtime.GOOS)
}
func (otherNet) Guard(context.Context) error                          { return errLinux }
func (otherNet) Look(context.Context, string) (*link, error)          { return nil, errLinux }
func (otherNet) Counters(string, string) (rx, tx uint64, ok bool)     { return 0, 0, false }
func (otherNet) Usage(int64) (cpu time.Duration, mem uint64, ok bool) { return 0, 0, false }
func (otherNet) Space(string) (copied, free uint64, ok bool)          { return 0, 0, false }
func (otherNet) Drop(context.Context, string, string)                 {}

func (otherNet) Join(context.Context, string, string, string, *link, *dhcp) (wire, bool, error) {
	return nil, false, errLinux
}
