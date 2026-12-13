//go:build !linux

package dir

import "errors"

type projectQuota struct{}

func openProjectQuota(string) (*projectQuota, string) {
	return nil, "filesystem project quotas need Linux (XFS or ext4 with prjquota): size groups are measured, not enforced"
}

func (*projectQuota) setLimit(uint32, uint64) error { return errors.ErrUnsupported }

func (*projectQuota) used(uint32) (uint64, error) { return 0, errors.ErrUnsupported }

func setProjectTree(string, uint32) error { return errors.ErrUnsupported }
