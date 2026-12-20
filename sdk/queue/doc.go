// Package queue is the Go client for a Kild queue (the queue data API, D207). It only needs net/http.
//
// Kild sets <NAME>_QUEUE_URL and <NAME>_QUEUE_TOKEN on a service when the canvas connects it to a queue.
//
//	q, err := queue.FromEnv("orders") // reads ORDERS_QUEUE_URL and ORDERS_QUEUE_TOKEN
//	if err != nil { log.Fatal(err) }
//
//	_, err = q.Publish(ctx, map[string]any{"order": 42}, queue.PublishOptions{Group: "customer-7"})
//
//	// Long-poll, run up to 4 handlers at once, extend leases, ack on nil, nack on error.
//	err = q.Consume(ctx, func(ctx context.Context, m *queue.Message) error {
//		var o struct{ Order int }
//		if err := m.JSON(&o); err != nil { return err }
//		return process(ctx, o.Order)
//	}, queue.ConsumeOptions{Concurrency: 4})
//
// Delivery is at least once: a message not acked within its visibility is delivered again, so handlers
// must be idempotent. Cancel the context to stop; in-flight handlers finish and are acked or nacked.
package queue
