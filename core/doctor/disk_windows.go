package doctor

import (
	"errors"
	"io/fs"

	"golang.org/x/sys/windows"
)

func diskUsage(path string) (total, free uint64, err error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, err
	}
	err = windows.GetDiskFreeSpaceEx(p, &free, &total, nil)
	return total, free, err
}

// lstatOwner: host.agent_state is Linux only.
func lstatOwner(string) (fs.FileMode, int, error) { return 0, 0, errors.ErrUnsupported }
