package queues

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/queue"
	"github.com/lu2000luk/kild/core/store"
	queuev1 "github.com/lu2000luk/kild/gen/kild/queue/v1"
)

// Function triggers move onto queue resources (D254). The functions service
// and the older send API (POST /v1/environments/{id}/queues/{name}/messages)
// use a Router: a queue name that is a queue resource of the environment
// (its id, or exactly its name) goes to the resource; any other name stays
// on the table-backed queue (core/queue), which keeps working unchanged.
// Messages already waiting in a table queue whose name now belongs to a
// queue resource are moved into it by the job queue.move: lease a batch,
// publish it with deduplication ids legacy:<message id>, then delete it from
// the table. A crash between the two leaves the lease to run out and the
// next run publishes the batch again, which deduplication turns into a no-op,
// so the move is idempotent and loses nothing. Dead table messages stay
// where they are (redrive them first to move them).

// Router is a queue.Queue over queue resources and the table queue.
type Router struct {
	Legacy queue.Queue
	// Service returns the queues service, or nil while it is off (flags.queues).
	Service func() *Service
}

var _ queue.Queue = (*Router)(nil)

func (r *Router) resolve(ctx context.Context, scoped string) (*Queue, bool, error) {
	s := r.Service()
	if s == nil {
		return nil, false, nil
	}
	env, name := queue.Name(scoped)
	id := s.resourceNamed(ctx, env, name)
	if id == "" {
		return nil, false, nil
	}
	q, err := s.Get(ctx, id)
	if err != nil {
		return nil, true, err
	}
	return q, true, nil
}

// resourceNamed is the queue resource of an environment that name names (its id, or exactly its name), or "".
func (s *Service) resourceNamed(ctx context.Context, env, name string) string {
	doc, err := s.o.Head(ctx, env)
	if err != nil || doc == nil {
		return ""
	}
	if r := doc.Resources[name]; r != nil && r.Kind == domain.KindQueue {
		return name
	}
	var ids []string
	for id, r := range doc.Resources {
		if r != nil && r.Kind == domain.KindQueue && r.Name == name {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return ""
	}
	sort.Strings(ids) // two queues of one name: the oldest id, deterministically
	return ids[0]
}

func contentType(body []byte) string {
	if json.Valid(body) {
		return "application/json"
	}
	return "text/plain; charset=utf-8"
}

// Send publishes bodies to the queue resource, or the table queue.
func (r *Router) Send(ctx context.Context, name string, bodies []string, maxAttempts int, delay time.Duration) ([]string, error) {
	q, ok, err := r.resolve(ctx, name)
	if !ok {
		return r.Legacy.Send(ctx, name, bodies, maxAttempts, delay)
	}
	if err != nil {
		return nil, err
	}
	msgs := make([]*queuev1.OutMessage, len(bodies))
	for i, b := range bodies {
		msgs[i] = &queuev1.OutMessage{Body: []byte(b), ContentType: contentType([]byte(b)), DelayMs: delay.Milliseconds(), MaxAttempts: u32(int64(maxAttempts))}
	}
	res, err := q.Backend.Publish(ctx, connect.NewRequest(&queuev1.PublishRequest{Queue: q.StoreName(), Messages: msgs}))
	if err != nil {
		return nil, storeErr(err)
	}
	return res.Msg.Ids, nil
}

// Receive leases messages of the queue resource, or the table queue.
func (r *Router) Receive(ctx context.Context, name string, n int, visibility time.Duration) ([]queue.Message, error) {
	q, ok, err := r.resolve(ctx, name)
	if !ok {
		return r.Legacy.Receive(ctx, name, n, visibility)
	}
	if err != nil {
		return nil, err
	}
	res, err := q.Backend.Pull(ctx, connect.NewRequest(&queuev1.PullRequest{Queue: q.StoreName(), Max: u32(int64(max(n, 1))), VisibilityMs: u32(visibility.Milliseconds())}))
	if err != nil {
		return nil, storeErr(err)
	}
	out := make([]queue.Message, len(res.Msg.Messages))
	for i, m := range res.Msg.Messages {
		out[i] = queue.Message{ID: m.Id, Body: string(m.Body), Attempts: int(m.Attempts), MaxAttempts: int(m.MaxAttempts), LastError: m.LastError,
			CreatedAt: time.UnixMilli(m.CreatedAtMs), Receipt: m.Receipt}
	}
	return out, nil
}

// Ack deletes a delivered message; a stale receipt is store.ErrConflict (queue.IsLost).
func (r *Router) Ack(ctx context.Context, name string, m queue.Message) error {
	q, ok, err := r.resolve(ctx, name)
	if !ok || queue.FromTable(m) {
		return r.Legacy.Ack(ctx, name, m)
	}
	if err != nil {
		return err
	}
	res, err := q.Backend.Ack(ctx, connect.NewRequest(&queuev1.AckRequest{Queue: q.StoreName(), Receipts: []string{m.Receipt}}))
	if err != nil {
		return storeErr(err)
	}
	if len(res.Msg.Statuses) == 1 && res.Msg.Statuses[0] == queuev1.AckStatus_ACK_STATUS_STALE {
		return fmt.Errorf("%w: the lease of message %s ran out and it was delivered again", store.ErrConflict, m.ID)
	}
	return nil
}

// Nack returns a message for another delivery with the queue's own backoff
// (a queue resource's retry config wins over the trigger's retryAfter).
func (r *Router) Nack(ctx context.Context, name string, m queue.Message, retryAfter time.Duration, reason string) error {
	q, ok, err := r.resolve(ctx, name)
	if !ok || queue.FromTable(m) {
		return r.Legacy.Nack(ctx, name, m, retryAfter, reason)
	}
	if err != nil {
		return err
	}
	if _, err := q.Backend.Nack(ctx, connect.NewRequest(&queuev1.NackRequest{Queue: q.StoreName(), Receipt: m.Receipt, DelayMs: -1, Error: reason})); err != nil {
		if connect.CodeOf(err) == connect.CodeFailedPrecondition {
			return fmt.Errorf("%w: %s", store.ErrConflict, Message(err))
		}
		return storeErr(err)
	}
	return nil
}

// Extend hides delivered messages for longer.
func (r *Router) Extend(ctx context.Context, name string, ms []queue.Message, visibility time.Duration) (int, error) {
	q, ok, err := r.resolve(ctx, name)
	if !ok || len(ms) > 0 && queue.FromTable(ms[0]) { // a batch comes from one place
		return r.Legacy.Extend(ctx, name, ms, visibility)
	}
	if err != nil {
		return 0, err
	}
	held := 0
	for _, m := range ms { // the contract extends one receipt at a time
		_, err := q.Backend.Extend(ctx, connect.NewRequest(&queuev1.ExtendRequest{Queue: q.StoreName(), Receipt: m.Receipt, VisibilityMs: u32(visibility.Milliseconds())}))
		switch {
		case connect.CodeOf(err) == connect.CodeFailedPrecondition: // stale
		case err != nil:
			return held, storeErr(err)
		default:
			held++
		}
	}
	return held, nil
}

// Wait wakes a consumer when the queue may have a message.
func (r *Router) Wait(name string) <-chan struct{} {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	q, ok, err := r.resolve(ctx, name)
	if !ok {
		return r.Legacy.Wait(name)
	}
	if err != nil || q.Backend == nil {
		return nil // the consumer's poll interval applies
	}
	s := r.Service()
	if s.eng != nil && q.Backend == Backend(s.eng) {
		return s.eng.Wait(q.StoreName())
	}
	return nil
}

func storeErr(err error) error {
	return fmt.Errorf("queue store: %s", Message(err))
}

// ---- moving table queue messages ----

// JobMove moves a table queue's messages into the queue resource of its name.
const JobMove = "queue.move"

type moveArgs struct {
	Env   string `json:"env"`
	Name  string `json:"name"`  // the table queue's own name
	Queue string `json:"queue"` // the queue resource id
}

// moveLegacy books a move for every table queue of env whose name belongs to
// a queue resource and still holds live messages. One query per pass.
func (s *Service) moveLegacy(ctx context.Context, env string, doc *domain.Document) {
	names := map[string]string{}
	for id, r := range doc.Resources {
		if r != nil && r.Kind == domain.KindQueue {
			names[id] = id
			if cur, ok := names[r.Name]; !ok || id < cur {
				names[r.Name] = id
			}
		}
	}
	if len(names) == 0 {
		return
	}
	stats, err := s.st.QueueStats(ctx, env+"/", s.now())
	if err != nil {
		return
	}
	for _, st := range stats {
		_, name := queue.Name(st.Queue)
		id := names[name]
		if id == "" || st.Ready+st.Delayed+st.Inflight == 0 {
			continue
		}
		if _, err := jobs.Enqueue(ctx, s.st, s.cfg, JobMove, moveArgs{Env: env, Name: name, Queue: id},
			jobs.UniqueKey("queue-move:"+env+"/"+name), jobs.MaxAttempts(10)); err != nil {
			s.log.Warn("booking a function queue move", "queue", st.Queue, "err", err)
		}
	}
}

// moveLease is how long a moved batch stays leased in the table: a crash
// mid-batch leaves it to run out, and the next run moves the batch again.
const moveLease = 5 * time.Minute

// moveDedup is how long the moved messages' deduplication ids are kept:
// far longer than a lease, so a batch moved twice is stored once.
const moveDedup = 24 * time.Hour

// MoveJob runs queue.move: moves the visible messages of a table queue into
// the queue resource, batch by batch. Delayed and in-flight ones move on a
// later pass, when they are due (so their delay is kept).
func (s *Service) MoveJob(ctx context.Context, j *domain.Job) error {
	var a moveArgs
	if err := json.Unmarshal(j.Args, &a); err != nil {
		return jobs.Permanent(err)
	}
	if s.resourceNamed(ctx, a.Env, a.Name) != a.Queue {
		return nil // renamed or deleted since it was booked
	}
	q, err := s.Get(ctx, a.Queue)
	if err != nil {
		if errors.Is(err, ErrNotQueue) {
			return nil
		}
		return err
	}
	scoped := queue.Scoped(a.Env, a.Name)
	batch := SetMoveBatch.Get(s.cfg, config.Instance)
	moved := 0
	for ctx.Err() == nil {
		b := make([]byte, 12)
		_, _ = rand.Read(b)
		receipt := "move_" + hex.EncodeToString(b)
		rows, err := s.st.ReceiveQueueMessages(ctx, scoped, receipt, batch, s.now(), moveLease)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			break
		}
		msgs := make([]*queuev1.OutMessage, len(rows))
		for i, m := range rows {
			left := max(m.MaxAttempts-(m.Attempts-1), 1) // this lease counted one attempt that was no delivery
			msgs[i] = &queuev1.OutMessage{Body: []byte(m.Body), ContentType: contentType([]byte(m.Body)), DedupId: "legacy:" + m.ID, DelayMs: -1, MaxAttempts: u32(int64(left))}
		}
		if _, err := q.Backend.Publish(ctx, connect.NewRequest(&queuev1.PublishRequest{Queue: q.StoreName(), Messages: msgs, DedupWindowMs: u32(moveDedup.Milliseconds())})); err != nil {
			return fmt.Errorf("moving %d messages of %s into queue %s: %s", len(rows), a.Name, q.Name, Message(err))
		}
		for _, m := range rows {
			if err := s.st.AckQueueMessage(ctx, m.ID, receipt); err != nil && !errors.Is(err, store.ErrConflict) {
				return err
			}
		}
		moved += len(rows)
	}
	if moved > 0 {
		s.log.Info("moved function queue messages into the queue resource", "queue", q.Name, "from", a.Name, "messages", moved)
	}
	return ctx.Err()
}
