// Package queue is Kild's table-backed queue (docs/10 "Triggers, cron and
// queues"): messages in the system database, delivered at least once with a
// visibility timeout, retried with exponential backoff and moved to a
// dead-letter state when out of attempts. It sits behind the Queue
// interface so P3b's q/* queue resources can replace it for apps while it
// keeps serving Kild's own work.
//
// Design after SQS (receive leases a message for the visibility timeout; an
// unacknowledged one is delivered again) and the Postgres queues River and
// PGMQ (claim with one UPDATE … RETURNING, a lease column, attempts and a
// discarded/dead state). Kild's store serialises writers, so the claim needs
// no SKIP LOCKED.
package queue

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/store"
)

var scoped = config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)

// Settings. Every limit and default is a config entry.
var (
	SetMaxBytes = config.NewInt("queue.message.max_bytes", 256*1024, config.UnitOf("B"), config.Range(1, 16<<20), config.GroupOf("Queues"),
		config.Desc("Largest message", "Messages longer than this are refused when sent. Put big payloads in a bucket and send their key."))
	SetMaxBatch = config.NewInt("queue.send.max_batch", 100, config.Range(1, 10_000), config.GroupOf("Queues"),
		config.Desc("Messages per send", "The most messages one send call may carry."))
	SetMaxAttempts = config.NewInt("queue.default.max_attempts", 5, config.Range(1, 1000), config.GroupOf("Queues"), scoped,
		config.Desc("Delivery attempts", "How often a message is delivered before it moves to the dead-letter queue, unless the consumer sets its own."))
	SetVisibility = config.NewDuration("queue.default.visibility_timeout", 30*time.Second, config.UnitOf("ms"), config.Range(1000, 12*3_600_000), config.GroupOf("Queues"), scoped,
		config.Desc("Visibility timeout", "How long a received message stays hidden. A consumer that neither acknowledges nor fails it in time gets it delivered again."))
	SetRetryBase = config.NewDuration("queue.retry.base", time.Second, config.UnitOf("ms"), config.Range(0, 3_600_000), config.GroupOf("Queues"), scoped,
		config.Desc("Retry delay", "Delay before the second delivery of a failed message; it doubles on every further attempt."))
	SetRetryMax = config.NewDuration("queue.retry.max", 5*time.Minute, config.UnitOf("ms"), config.Range(0, 24*3_600_000), config.GroupOf("Queues"), scoped,
		config.Desc("Longest retry delay", "Upper bound of the doubling retry delay."))
	SetPoll = config.NewDuration("queue.poll.interval", time.Second, config.UnitOf("ms"), config.Range(10, 600_000), config.GroupOf("Queues"),
		config.Desc("Poll interval", "How often consumers look for messages when nothing woke them. Sends on this server wake them at once."))
)

// Message is one received message.
type Message struct {
	ID          string    `json:"id"`
	Body        string    `json:"body"`
	Attempts    int       `json:"attempts" doc:"Deliveries so far, this one included."`
	MaxAttempts int       `json:"maxAttempts"`
	LastError   string    `json:"lastError,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
	// Receipt is the lease ack and nack present (a queue resource's receipt for messages routed to one, core/queues).
	Receipt string `json:"-"`
}

// Queue is what consumers and senders use. Names are scoped: "<scope>/<name>".
type Queue interface {
	// Send stores bodies; delay postpones their first delivery. Returns their ids.
	Send(ctx context.Context, queue string, bodies []string, maxAttempts int, delay time.Duration) ([]string, error)
	// Receive leases up to n messages for visibility.
	Receive(ctx context.Context, queue string, n int, visibility time.Duration) ([]Message, error)
	// Ack removes a delivered message.
	Ack(ctx context.Context, queue string, m Message) error
	// Nack returns it for another delivery after retryAfter, or dead-letters it when out of attempts.
	Nack(ctx context.Context, queue string, m Message, retryAfter time.Duration, reason string) error
	// Extend hides received messages for visibility from now on, while they are still being worked on.
	// It returns how many of them are still ours; the others were delivered again.
	Extend(ctx context.Context, queue string, ms []Message, visibility time.Duration) (held int, err error)
	// Wait returns a channel closed when queue gets a message on this server (or after the poll interval).
	Wait(queue string) <-chan struct{}
}

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// ValidName checks a queue's own name (without its scope).
func ValidName(name string) error {
	if !nameRe.MatchString(name) {
		return fmt.Errorf("%w: queue name %q: use 1 to 63 lowercase letters, digits, dots, dashes or underscores, starting with a letter or digit, e.g. orders or email.send", store.ErrInvalid, name)
	}
	return nil
}

// Scoped is the stored name of an environment's queue.
func Scoped(envID, name string) string { return envID + "/" + name }

// Name splits a stored name into its scope and own name.
func Name(scoped string) (scope, name string) {
	scope, name, _ = strings.Cut(scoped, "/")
	return scope, name
}

// Backoff is the delay before the next delivery after attempt attempts (1-based):
// base · 2^(attempts-1), capped at max.
func Backoff(base, maxDelay time.Duration, attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	d := float64(base) * math.Pow(2, float64(min(attempts-1, 40)))
	if d > float64(maxDelay) {
		return maxDelay
	}
	return time.Duration(d)
}

// Table is the Queue on the system database.
type Table struct {
	Store  store.Store
	Config *config.Resolver
	Now    func() time.Time // tests; nil = time.Now

	mu      sync.Mutex
	waiters map[string]chan struct{}
}

var _ Queue = (*Table)(nil)

func (t *Table) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

func (t *Table) cfg() *config.Resolver {
	if t.Config == nil {
		t.Config = config.NewResolver(nil, nil)
	}
	return t.Config
}

func (t *Table) Send(ctx context.Context, queue string, bodies []string, maxAttempts int, delay time.Duration) ([]string, error) {
	_, name := Name(queue)
	if err := ValidName(name); err != nil {
		return nil, err
	}
	if len(bodies) == 0 {
		return nil, nil
	}
	if limit := SetMaxBatch.Get(t.cfg(), config.Instance); len(bodies) > limit {
		return nil, fmt.Errorf("%w: %d messages in one send, over the limit of %d (queue.send.max_batch): split them into several sends, or raise that setting", store.ErrInvalid, len(bodies), limit)
	}
	limit := SetMaxBytes.Get(t.cfg(), config.Instance)
	if maxAttempts <= 0 {
		maxAttempts = SetMaxAttempts.Get(t.cfg(), config.Instance)
	}
	at := t.now().Add(max(delay, 0))
	msgs := make([]*store.QueueMessage, len(bodies))
	for i, b := range bodies {
		if len(b) > limit {
			return nil, fmt.Errorf("%w: message %d is %d bytes, over the %d-byte limit (queue.message.max_bytes): store the payload in a bucket and send its key, or raise that setting", store.ErrInvalid, i+1, len(b), limit)
		}
		msgs[i] = &store.QueueMessage{Queue: queue, Body: b, MaxAttempts: maxAttempts, VisibleAt: at}
	}
	if err := t.Store.SendQueueMessages(ctx, msgs); err != nil {
		return nil, err
	}
	if delay <= 0 {
		t.wake(queue)
	}
	ids := make([]string, len(msgs))
	for i, m := range msgs {
		ids[i] = m.ID
	}
	return ids, nil
}

func (t *Table) Receive(ctx context.Context, queue string, n int, visibility time.Duration) ([]Message, error) {
	if visibility <= 0 {
		visibility = SetVisibility.Get(t.cfg(), config.Instance)
	}
	receipt := newReceipt()
	rows, err := t.Store.ReceiveQueueMessages(ctx, queue, receipt, n, t.now(), visibility)
	if err != nil {
		return nil, err
	}
	out := make([]Message, len(rows))
	for i, r := range rows {
		out[i] = Message{ID: r.ID, Body: r.Body, Attempts: r.Attempts, MaxAttempts: r.MaxAttempts, LastError: r.LastError, CreatedAt: r.CreatedAt, Receipt: receipt}
	}
	return out, nil
}

func (t *Table) Ack(ctx context.Context, _ string, m Message) error {
	return t.Store.AckQueueMessage(ctx, m.ID, m.Receipt)
}

func (t *Table) Nack(ctx context.Context, _ string, m Message, retryAfter time.Duration, reason string) error {
	if r := []rune(reason); len(r) > 2000 {
		reason = string(r[:1999]) + "…"
	}
	return t.Store.NackQueueMessage(ctx, m.ID, m.Receipt, t.now().Add(max(retryAfter, 0)), reason)
}

func (t *Table) Extend(ctx context.Context, _ string, ms []Message, visibility time.Duration) (int, error) {
	ids := map[string][]string{} // by receipt: a batch has one
	for _, m := range ms {
		ids[m.Receipt] = append(ids[m.Receipt], m.ID)
	}
	held := 0
	for receipt, of := range ids {
		n, err := t.Store.ExtendQueueMessages(ctx, of, receipt, t.now().Add(visibility))
		if err != nil {
			return held, err
		}
		held += n
	}
	return held, nil
}

// Wait implements Queue.
func (t *Table) Wait(queue string) <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.waiters == nil {
		t.waiters = map[string]chan struct{}{}
	}
	ch := t.waiters[queue]
	if ch == nil {
		ch = make(chan struct{})
		t.waiters[queue] = ch
	}
	return ch
}

func (t *Table) wake(queue string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if ch := t.waiters[queue]; ch != nil {
		close(ch)
		delete(t.waiters, queue)
	}
}

const tableReceipt = "rcpt_"

// FromTable reports whether a Table delivered m, whatever its queue's name stands for by now.
func FromTable(m Message) bool { return strings.HasPrefix(m.Receipt, tableReceipt) }

// IsLost reports an ack or nack whose lease had already ended.
func IsLost(err error) bool { return errors.Is(err, store.ErrConflict) }

func newReceipt() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return tableReceipt + hex.EncodeToString(b[:])
}
