package queue

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// Handler processes one message. Returning nil acks it; returning an error (or panicking) nacks it with the
// error text. The context ends early when the lease is lost (the message was redelivered elsewhere).
type Handler func(ctx context.Context, m *Message) error

// ConsumeOptions configure Consume. Zero values mean the documented default.
type ConsumeOptions struct {
	Concurrency    int           // handlers running at once (default 1)
	Max            int           // messages per pull, capped by free slots (default 10, at most 100)
	Wait           time.Duration // long-poll wait per pull (default 20s; negative disables long polling)
	Visibility     time.Duration // lease per message, always sent explicitly (default 30s)
	ExtendInterval time.Duration // how often a running handler's lease is extended (default Visibility/2)
	BackoffBase    time.Duration // first retry delay after a 503 or network error (default 500ms)
	BackoffMax     time.Duration // cap of the retry delay (default 30s)
	PollInterval   time.Duration // pause after an empty pull when long polling is off (default 1s)
	MaxErrorLength int           // nack error text is cut to this many bytes (default 1000)
	// OnError sees every non-fatal problem (failed ack, lost lease, retried pull). May be nil.
	OnError func(error)
}

func (o ConsumeOptions) withDefaults() ConsumeOptions {
	if o.Concurrency <= 0 {
		o.Concurrency = 1
	}
	if o.Max <= 0 {
		o.Max = 10
	}
	o.Max = min(o.Max, 100)
	if o.Wait == 0 {
		o.Wait = 20 * time.Second
	}
	if o.Visibility <= 0 {
		o.Visibility = 30 * time.Second
	}
	if o.ExtendInterval <= 0 {
		o.ExtendInterval = o.Visibility / 2
	}
	if o.BackoffBase <= 0 {
		o.BackoffBase = 500 * time.Millisecond
	}
	if o.BackoffMax <= 0 {
		o.BackoffMax = 30 * time.Second
	}
	if o.PollInterval <= 0 {
		o.PollInterval = time.Second
	}
	if o.MaxErrorLength <= 0 {
		o.MaxErrorLength = 1000
	}
	if o.OnError == nil {
		o.OnError = func(error) {}
	}
	return o
}

// Consume long-polls the queue and runs h for every message, at most Concurrency at a time, until ctx ends.
// It extends the lease of running handlers, acks on success and nacks on error. On stop it finishes the
// in-flight handlers (and acks or nacks them) and returns nil. It returns an error only when retrying cannot
// help: a rejected token (401/403), a wrong URL (404) or another 4xx.
func (c *Client) Consume(ctx context.Context, h Handler, o ConsumeOptions) error {
	o = o.withDefaults()
	sem := make(chan struct{}, o.Concurrency)
	var wg sync.WaitGroup
	defer wg.Wait()
	failures := 0
	for {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return nil
		}
		n := 1
	grab:
		for n < o.Max {
			select {
			case sem <- struct{}{}:
				n++
			default:
				break grab
			}
		}
		msgs, err := c.Pull(ctx, PullOptions{Max: n, Visibility: o.Visibility, Wait: max(o.Wait, 0)})
		for i := len(msgs); i < n; i++ {
			<-sem
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var e *Error
			if errors.As(err, &e) && e.Status != http.StatusTooManyRequests && e.Status < 500 {
				return fmt.Errorf("%w; the queue refused the consumer, so retrying will not help: check QUEUE_URL and QUEUE_TOKEN", err)
			}
			d := backoff(o, failures)
			if e != nil && e.RetryAfter > 0 {
				d = e.RetryAfter
			}
			failures++
			o.OnError(fmt.Errorf("pull failed, retrying in %s: %w", d.Round(time.Millisecond), err))
			if !sleep(ctx, d) {
				return nil
			}
			continue
		}
		failures = 0
		for _, m := range msgs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				c.runOne(ctx, h, m, o)
			}()
		}
		if len(msgs) == 0 && o.Wait < 0 {
			if !sleep(ctx, o.PollInterval) {
				return nil
			}
		}
	}
}

func (c *Client) runOne(ctx context.Context, h Handler, m *Message, o ConsumeOptions) {
	// In-flight handlers finish after a stop: their context is not tied to ctx.
	bg := context.WithoutCancel(ctx)
	hctx, cancel := context.WithCancel(bg)
	defer cancel()
	var lost atomic.Bool
	stop := make(chan struct{})
	var ext sync.WaitGroup
	ext.Add(1)
	go func() {
		defer ext.Done()
		t := time.NewTicker(o.ExtendInterval)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if _, err := c.Extend(bg, m.Receipt, o.Visibility); err != nil {
					if IsStale(err) {
						lost.Store(true)
						cancel()
						return
					}
					o.OnError(fmt.Errorf("extending message %s failed: %w", m.ID, err))
				}
			}
		}
	}()
	err := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("handler panic: %v", r)
			}
		}()
		return h(hctx, m)
	}()
	close(stop)
	ext.Wait()
	if lost.Load() {
		o.OnError(fmt.Errorf("message %s: the lease ran out while the handler was running, so it was redelivered; not acking", m.ID))
		return
	}
	if err == nil {
		res, aerr := c.Ack(bg, m.Receipt)
		switch {
		case aerr != nil:
			o.OnError(fmt.Errorf("acking message %s failed (it will be redelivered): %w", m.ID, aerr))
		case len(res) == 1 && res[0] == AckStale:
			o.OnError(fmt.Errorf("message %s: the lease ran out before the ack, so it was redelivered", m.ID))
		}
		return
	}
	text := err.Error()
	if len(text) > o.MaxErrorLength {
		text = text[:o.MaxErrorLength]
	}
	if _, nerr := c.Nack(bg, m.Receipt, NackOptions{Error: text}); nerr != nil {
		o.OnError(fmt.Errorf("nacking message %s failed (it will be redelivered when its lease ends): %w", m.ID, nerr))
	}
}

// backoff is exponential with jitter: half to full of min(max, base*2^failures).
func backoff(o ConsumeOptions, failures int) time.Duration {
	d := o.BackoffBase
	for i := 0; i < failures && d < o.BackoffMax; i++ {
		d *= 2
	}
	d = min(d, o.BackoffMax)
	return d/2 + time.Duration(rand.Int63n(int64(d/2)+1))
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
