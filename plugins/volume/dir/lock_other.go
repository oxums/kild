//go:build !linux

package dir

import (
	"context"
	"errors"
	"time"
)

func lockFile(context.Context, string, time.Duration) (func(), error) {
	return nil, errors.New("locks between machines are only used on Linux")
}
