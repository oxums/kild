package container

import (
	"errors"
	"fmt"
	"testing"

	"github.com/containerd/errdefs"
)

func TestStaleRemap(t *testing.T) {
	err := fmt.Errorf(`snapshot "sha256:083e-remap": %w`, errdefs.ErrAlreadyExists)
	if got := staleRemap(err); got != "sha256:083e-remap" {
		t.Errorf("staleRemap = %q", got)
	}
	if got := staleRemap(fmt.Errorf(`snapshot "k-dep_1": %w`, errdefs.ErrAlreadyExists)); got != "" {
		t.Errorf("a workload's own snapshot is not a stale remap: %q", got)
	}
	if got := staleRemap(errors.New(`snapshot "x-remap": already exists`)); got != "" {
		t.Errorf("only typed AlreadyExists errors count: %q", got)
	}
}
