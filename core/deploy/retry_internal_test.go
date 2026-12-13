package deploy

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
)

// A builder that stays unavailable must fail the step after the budget, not loop (it re-cloned forever).
func TestRetryUnavailableBudget(t *testing.T) {
	calls := 0
	err := retryUnavailable(context.Background(), retry{every: 10 * time.Millisecond, budget: 50 * time.Millisecond}, func() error {
		calls++
		return connect.NewError(connect.CodeUnavailable, errors.New("buildkitd did not start"))
	})
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "buildkitd did not start") || !strings.Contains(err.Error(), "deploy.component.retry_budget") {
		t.Fatalf("err = %v", err)
	}
	if calls < 2 || calls > 6 {
		t.Fatalf("calls = %d, want a handful", calls)
	}
	calls = 0
	err = retryUnavailable(context.Background(), retry{every: time.Millisecond, budget: time.Second}, func() error {
		if calls++; calls < 3 {
			return connect.NewError(connect.CodeUnavailable, errors.New("restarting"))
		}
		return nil
	})
	if err != nil || calls != 3 {
		t.Fatalf("recovering component: err %v after %d calls", err, calls)
	}
}
