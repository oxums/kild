//go:build !linux

package cgroup

// Root is where cgroup v2 is mounted on Linux.
const Root = "/sys/fs/cgroup"

// Read is Linux only.
func Read(string) (Sample, error) { return Sample{}, ErrUnsupported }

// NetDev is Linux only.
func NetDev(int, ...string) (NetCounters, error) { return NetCounters{}, ErrUnsupported }

// HostNetDev is Linux only.
func HostNetDev() (NetCounters, error) { return NetCounters{}, ErrUnsupported }

// FirstPID is Linux only.
func FirstPID(string) (int, error) { return 0, ErrUnsupported }
