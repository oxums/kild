package queues

import (
	"context"

	"connectrpc.com/connect"

	queuev1 "github.com/lu2000luk/kild/gen/kild/queue/v1"
)

// What the SQS front (core/compat/sqs) shares with the data API.

// Call runs a store call, making the queue's storage first when it is not there yet.
func Call[T any](ctx context.Context, s *Service, q *Queue, f func() (*connect.Response[T], error)) (*connect.Response[T], error) {
	return call(ctx, s, q, f)
}

// Waiter takes one of the queue.pull.max_waiters slots a waiting pull holds.
func (s *Service) Waiter() (release func(), ok bool) { return s.waiter() }

// Ordered reports whether the queue's store keeps ordering keys (FIFO).
func Ordered(ctx context.Context, q *Queue) (bool, error) {
	res, err := q.Backend.GetCapabilities(ctx, connect.NewRequest(&queuev1.GetCapabilitiesRequest{}))
	if err != nil {
		return false, err
	}
	return res.Msg.GetCapabilities().GetOrderingKey(), nil
}
