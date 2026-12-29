package assistant

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"connectrpc.com/connect"
)

// The provider's clock may be the first to say that the time is up.
func TestTimedOut(t *testing.T) {
	theirs := fmt.Errorf("model provider ai/test: %w", connect.NewError(connect.CodeDeadlineExceeded, context.DeadlineExceeded))
	in := func(d time.Duration) context.Context {
		ctx, cancel := context.WithTimeout(t.Context(), d)
		t.Cleanup(cancel)
		return ctx
	}
	for name, c := range map[string]struct {
		ctx  context.Context
		err  error
		want bool
	}{
		"ours":                       {in(-1), errors.New("x"), true},
		"theirs, a moment before":    {in(900 * time.Millisecond), theirs, true},
		"a limit of their own":       {in(time.Minute), theirs, false},
		"theirs, and we have none":   {t.Context(), theirs, false},
		"another error near the end": {in(900 * time.Millisecond), errors.New("x"), false},
	} {
		if got := timedOut(c.ctx, c.err); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}
