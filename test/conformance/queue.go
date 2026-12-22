package conformance

import (
	"bytes"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"

	queuev1 "github.com/lu2000luk/kild/gen/kild/queue/v1"
	"github.com/lu2000luk/kild/gen/kild/queue/v1/queuev1connect"
)

// The queue suite (D207, D251): a store delivers at least once with leases,
// receipts per delivery, retries, dead letters and deduplication. Every
// scenario makes a queue of its own and deletes it afterwards. q/builtin and
// q/fake run it in-process, q/redis against miniredis.

func qClient(t *T) queuev1connect.QueueServiceClient {
	c := t.Conn()
	return queuev1connect.NewQueueServiceClient(c.HTTPClient, c.BaseURL)
}

func qCaps(t *T) *queuev1.Capabilities {
	res, err := qClient(t).GetCapabilities(t.Context(), connect.NewRequest(&queuev1.GetCapabilitiesRequest{}))
	t.Must(err, "GetCapabilities")
	return res.Msg.Capabilities
}

// qNew makes a queue with s (visibility 300 ms, 3 attempts, a 50 ms retry base unless set).
func qNew(t *T, s *queuev1.Settings) string {
	name := fmt.Sprintf("conf/q%d", time.Now().UnixNano()%1_000_000_000_000)
	if s == nil {
		s = &queuev1.Settings{}
	}
	if s.VisibilityMs == 0 {
		s.VisibilityMs = 300
	}
	if s.MaxAttempts == 0 {
		s.MaxAttempts = 3
	}
	if s.RetryBaseMs == 0 {
		s.RetryBaseMs, s.RetryMaxMs = 50, 200
	}
	_, err := qClient(t).Ensure(t.Context(), connect.NewRequest(&queuev1.EnsureRequest{Queue: name, Settings: s}))
	t.Must(err, "Ensure")
	t.Cleanup(func() { _, _ = qClient(t).Delete(t.Context(), connect.NewRequest(&queuev1.DeleteRequest{Queue: name})) })
	return name
}

func qPub(t *T, q string, msgs ...*queuev1.OutMessage) []string {
	res, err := qClient(t).Publish(t.Context(), connect.NewRequest(&queuev1.PublishRequest{Queue: q, Messages: msgs}))
	t.Must(err, "Publish")
	return res.Msg.Ids
}

func qPull(t *T, q string, n uint32) []*queuev1.Message {
	res, err := qClient(t).Pull(t.Context(), connect.NewRequest(&queuev1.PullRequest{Queue: q, Max: n}))
	t.Must(err, "Pull")
	return res.Msg.Messages
}

func qAck(t *T, q string, receipts ...string) []queuev1.AckStatus {
	res, err := qClient(t).Ack(t.Context(), connect.NewRequest(&queuev1.AckRequest{Queue: q, Receipts: receipts}))
	t.Must(err, "Ack")
	return res.Msg.Statuses
}

func qStats(t *T, q string) *queuev1.StatsResponse {
	res, err := qClient(t).Stats(t.Context(), connect.NewRequest(&queuev1.StatsRequest{Queue: q}))
	t.Must(err, "Stats")
	return res.Msg
}

func msg(body string) *queuev1.OutMessage { return &queuev1.OutMessage{Body: []byte(body)} }

func init() {
	Register("queue",
		Scenario{Name: "capabilities", Description: "capabilities name the store", Run: func(t *T) {
			if qCaps(t).GetStore() == "" {
				t.Errorf("Capabilities.store is empty")
			}
		}},
		Scenario{Name: "missing-queue", Description: "a call on a queue that was never ensured is CodeNotFound", Run: func(t *T) {
			_, err := qClient(t).Pull(t.Context(), connect.NewRequest(&queuev1.PullRequest{Queue: "conf/never-made", Max: 1}))
			if connect.CodeOf(err) != connect.CodeNotFound {
				t.Errorf("Pull on a missing queue: %v, want NotFound", err)
			}
		}},
		Scenario{Name: "publish-pull-ack", Description: "a published message is pulled once with a receipt, and an ack deletes it", Run: func(t *T) {
			q := qNew(t, nil)
			ids := qPub(t, q, msg("a"), msg("b"))
			if len(ids) != 2 || ids[0] == ids[1] {
				t.Fatalf("Publish ids %v, want two distinct", ids)
			}
			got := qPull(t, q, 10)
			if len(got) != 2 || string(got[0].Body) != "a" || got[0].Receipt == "" || got[0].Attempts != 1 {
				t.Fatalf("Pull: %v", got)
			}
			if again := qPull(t, q, 10); len(again) != 0 {
				t.Errorf("leased messages were delivered again at once: %v", again)
			}
			st := qAck(t, q, got[0].Receipt, got[1].Receipt)
			if st[0] != queuev1.AckStatus_ACK_STATUS_ACKED || st[1] != queuev1.AckStatus_ACK_STATUS_ACKED {
				t.Errorf("Ack statuses %v", st)
			}
			if s := qStats(t, q); s.Ready+s.Inflight != 0 || s.Acked != 2 || s.Published != 2 {
				t.Errorf("Stats after acking all: %v", s)
			}
		}},
		Scenario{Name: "redelivery", Description: "a message not acked within its visibility timeout comes again with a new receipt; the old one is stale", Run: func(t *T) {
			q := qNew(t, nil)
			qPub(t, q, msg("x"))
			first := qPull(t, q, 1)
			if len(first) != 1 {
				t.Fatalf("Pull: %v", first)
			}
			var second []*queuev1.Message
			t.Eventually(3*time.Second, "the message comes again after its lease", func() bool { second = qPull(t, q, 1); return len(second) == 1 })
			if second[0].Receipt == first[0].Receipt || second[0].Attempts != 2 {
				t.Errorf("redelivery: receipt %q attempts %d", second[0].Receipt, second[0].Attempts)
			}
			if st := qAck(t, q, first[0].Receipt); st[0] != queuev1.AckStatus_ACK_STATUS_STALE {
				t.Errorf("ack with the first receipt: %v, want stale", st)
			}
			if st := qAck(t, q, second[0].Receipt); st[0] != queuev1.AckStatus_ACK_STATUS_ACKED {
				t.Errorf("ack with the current receipt: %v", st)
			}
			if st := qAck(t, q, second[0].Receipt); st[0] != queuev1.AckStatus_ACK_STATUS_GONE {
				t.Errorf("ack twice: %v, want gone (acks are idempotent)", st)
			}
		}},
		Scenario{Name: "nack-dead-letter", Description: "nacks retry until the last attempt, which moves the message to the dead letters with its error; requeue brings it back", Run: func(t *T) {
			q := qNew(t, &queuev1.Settings{MaxAttempts: 2})
			qPub(t, q, msg("bad"))
			m := qPull(t, q, 1)[0]
			_, err := qClient(t).Nack(t.Context(), connect.NewRequest(&queuev1.NackRequest{Queue: q, Receipt: m.Receipt, DelayMs: 0, Error: "boom 1"}))
			t.Must(err, "Nack")
			var again []*queuev1.Message
			t.Eventually(2*time.Second, "the nacked message comes again", func() bool { again = qPull(t, q, 1); return len(again) == 1 })
			res, err := qClient(t).Nack(t.Context(), connect.NewRequest(&queuev1.NackRequest{Queue: q, Receipt: again[0].Receipt, DelayMs: -1, Error: "boom 2"}))
			t.Must(err, "Nack")
			if !res.Msg.Dead {
				t.Errorf("the last attempt's nack did not dead-letter the message")
			}
			if s := qStats(t, q); s.Dead != 1 || s.Ready+s.Inflight != 0 {
				t.Errorf("Stats: %v", s)
			}
			peek, err := qClient(t).Peek(t.Context(), connect.NewRequest(&queuev1.PeekRequest{Queue: q, State: queuev1.State_STATE_DEAD}))
			t.Must(err, "Peek")
			if len(peek.Msg.Messages) != 1 || peek.Msg.Messages[0].LastError != "boom 2" {
				t.Errorf("dead letters: %v", peek.Msg.Messages)
			}
			rq, err := qClient(t).Requeue(t.Context(), connect.NewRequest(&queuev1.RequeueRequest{Queue: q}))
			t.Must(err, "Requeue")
			if rq.Msg.Requeued != 1 {
				t.Errorf("Requeue: %d", rq.Msg.Requeued)
			}
			if back := qPull(t, q, 1); len(back) != 1 || back[0].Attempts != 1 {
				t.Errorf("requeued message: %v (attempts reset to 0, so this delivery is 1)", back)
			}
		}},
		Scenario{Name: "batch-atomic", Description: "one message over the size limit refuses the whole batch and names its index", Run: func(t *T) {
			q := qNew(t, &queuev1.Settings{MaxBodyBytes: 16})
			_, err := qClient(t).Publish(t.Context(), connect.NewRequest(&queuev1.PublishRequest{Queue: q, Messages: []*queuev1.OutMessage{msg("ok"), msg("this body is far too long")}}))
			if connect.CodeOf(err) != connect.CodeInvalidArgument || !bytes.Contains([]byte(err.Error()), []byte("message 1")) {
				t.Errorf("Publish: %v, want InvalidArgument naming message 1", err)
			}
			if s := qStats(t, q); s.Published != 0 {
				t.Errorf("part of a refused batch was published: %v", s)
			}
		}},
		Scenario{Name: "dedup", Description: "a deduplication id inside the window answers the first message's id and stores nothing", Run: func(t *T) {
			if !qCaps(t).GetDedup() {
				t.Skipf("the store keeps no deduplication ids")
			}
			q := qNew(t, &queuev1.Settings{DedupWindowMs: 60_000})
			a := qPub(t, q, &queuev1.OutMessage{Body: []byte("1"), DedupId: "order-7"})
			b := qPub(t, q, &queuev1.OutMessage{Body: []byte("2"), DedupId: "order-7"})
			if a[0] != b[0] {
				t.Errorf("dedup ids: %v then %v, want the same", a, b)
			}
			if s := qStats(t, q); s.Published != 1 {
				t.Errorf("Stats: %v, want one published", s)
			}
		}},
		Scenario{Name: "extend", Description: "extend pushes a lease out; on a lease that ran out it is CodeFailedPrecondition", Run: func(t *T) {
			q := qNew(t, nil)
			qPub(t, q, msg("slow"))
			m := qPull(t, q, 1)[0]
			_, err := qClient(t).Extend(t.Context(), connect.NewRequest(&queuev1.ExtendRequest{Queue: q, Receipt: m.Receipt, VisibilityMs: 2000}))
			t.Must(err, "Extend")
			time.Sleep(400 * time.Millisecond)
			if again := qPull(t, q, 1); len(again) != 0 {
				t.Errorf("an extended lease was delivered again: %v", again)
			}
			_, err = qClient(t).Extend(t.Context(), connect.NewRequest(&queuev1.ExtendRequest{Queue: q, Receipt: m.Receipt, VisibilityMs: 1}))
			t.Must(err, "Extend")
			time.Sleep(50 * time.Millisecond)
			_, err = qClient(t).Extend(t.Context(), connect.NewRequest(&queuev1.ExtendRequest{Queue: q, Receipt: m.Receipt, VisibilityMs: 1000}))
			if connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Errorf("Extend on a lease that ran out: %v, want FailedPrecondition", err)
			}
		}},
		Scenario{Name: "peek-purge", Description: "peek reads without leasing; purge deletes, and acks of purged messages say gone", Run: func(t *T) {
			q := qNew(t, nil)
			qPub(t, q, msg("1"), msg("2"), msg("3"))
			p, err := qClient(t).Peek(t.Context(), connect.NewRequest(&queuev1.PeekRequest{Queue: q, Limit: 2}))
			t.Must(err, "Peek")
			if len(p.Msg.Messages) != 2 || p.Msg.NextSeq == 0 || p.Msg.Messages[0].Receipt != "" {
				t.Fatalf("Peek page: %v next %d", p.Msg.Messages, p.Msg.NextSeq)
			}
			rest, err := qClient(t).Peek(t.Context(), connect.NewRequest(&queuev1.PeekRequest{Queue: q, AfterSeq: p.Msg.NextSeq, Limit: 2}))
			t.Must(err, "Peek")
			if len(rest.Msg.Messages) != 1 || string(rest.Msg.Messages[0].Body) != "3" {
				t.Errorf("second page: %v", rest.Msg.Messages)
			}
			held := qPull(t, q, 3)
			if len(held) != 3 {
				t.Fatalf("peek leased messages: pulled %d of 3", len(held))
			}
			res, err := qClient(t).Purge(t.Context(), connect.NewRequest(&queuev1.PurgeRequest{Queue: q}))
			t.Must(err, "Purge")
			if res.Msg.Deleted != 3 {
				t.Errorf("Purge deleted %d", res.Msg.Deleted)
			}
			if st := qAck(t, q, held[0].Receipt); st[0] != queuev1.AckStatus_ACK_STATUS_GONE {
				t.Errorf("ack after purge: %v, want gone", st)
			}
			if s := qStats(t, q); s.Ready+s.Inflight+s.Dead != 0 {
				t.Errorf("Stats after purge: %v", s)
			}
		}},
		Scenario{Name: "kill", Description: "kill moves live messages to the dead letters with the reason", Run: func(t *T) {
			q := qNew(t, nil)
			ids := qPub(t, q, msg("poison"))
			res, err := qClient(t).Kill(t.Context(), connect.NewRequest(&queuev1.KillRequest{Queue: q, Ids: ids, Reason: "by hand"}))
			t.Must(err, "Kill")
			if res.Msg.Killed != 1 {
				t.Errorf("Kill: %d", res.Msg.Killed)
			}
			if s := qStats(t, q); s.Dead != 1 || s.Ready != 0 {
				t.Errorf("Stats: %v", s)
			}
		}},
		Scenario{Name: "binary-body", Description: "a binary body with zero bytes and invalid UTF-8 round-trips exactly", Run: func(t *T) {
			q := qNew(t, nil)
			body := []byte{0, 0xff, 0xfe, 'k', 0, 0x80}
			qPub(t, q, &queuev1.OutMessage{Body: body, ContentType: "application/octet-stream"})
			got := qPull(t, q, 1)
			if len(got) != 1 || !bytes.Equal(got[0].Body, body) || got[0].ContentType != "application/octet-stream" {
				t.Errorf("binary body: %v", got)
			}
		}},
		Scenario{Name: "attributes", Description: "attributes round-trip with their types, count towards the size limit, and the first delivery's time stays (D315)", Run: func(t *T) {
			if !qCaps(t).Attributes {
				t.Skipf("the store keeps no attributes")
			}
			q := qNew(t, &queuev1.Settings{VisibilityMs: 30_000, MaxAttempts: 3, MaxBodyBytes: 100})
			attrs := map[string]*queuev1.Attribute{"trace": {Type: "String", Value: []byte("a\u00e9")}, "n": {Type: "Number.int", Value: []byte("7")}, "raw": {Type: "Binary", Value: []byte{0, 0xff}}}
			qPub(t, q, &queuev1.OutMessage{Body: []byte("x"), Attributes: attrs}, &queuev1.OutMessage{Body: []byte("plain")})
			got := qPull(t, q, 2)
			if len(got) != 2 {
				t.Fatalf("pulled %d messages, want 2", len(got))
			}
			for name, a := range attrs {
				if g := got[0].Attributes[name]; g.GetType() != a.Type || !bytes.Equal(g.GetValue(), a.Value) {
					t.Errorf("attribute %s: %v, want %v", name, g, a)
				}
			}
			if len(got[0].Attributes) != 3 || len(got[1].Attributes) != 0 {
				t.Errorf("attributes: %v and %v", got[0].Attributes, got[1].Attributes)
			}
			first := got[0].FirstReceivedAtMs
			if first < got[0].CreatedAtMs || first == 0 {
				t.Errorf("first received at %d, created at %d", first, got[0].CreatedAtMs)
			}
			_, err := qClient(t).Nack(t.Context(), connect.NewRequest(&queuev1.NackRequest{Queue: q, Receipt: got[0].Receipt}))
			t.Must(err, "Nack")
			time.Sleep(20 * time.Millisecond)
			if again := qPull(t, q, 1); len(again) != 1 || again[0].FirstReceivedAtMs != first || again[0].Attempts != 2 {
				t.Errorf("redelivered: %v, want the first delivery's time %d", again, first)
			}
			_, err = qClient(t).Publish(t.Context(), connect.NewRequest(&queuev1.PublishRequest{Queue: q, Messages: []*queuev1.OutMessage{
				{Body: []byte("x"), Attributes: map[string]*queuev1.Attribute{"big": {Type: "String", Value: make([]byte, 101)}}}}}))
			if connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Errorf("attributes over the size limit: %v, want InvalidArgument", err)
			}
		}},
		Scenario{Name: "delay", Description: "a delayed message is not delivered before its delay", Run: func(t *T) {
			q := qNew(t, nil)
			qPub(t, q, &queuev1.OutMessage{Body: []byte("later"), DelayMs: 400})
			if got := qPull(t, q, 1); len(got) != 0 {
				t.Errorf("delivered before its delay: %v", got)
			}
			t.Eventually(3*time.Second, "the delayed message arrives", func() bool { return len(qPull(t, q, 1)) == 1 })
		}},
		Scenario{Name: "ordering", Description: "with an ordering key one message of a group is in flight, in publish order, and a dead head lets the group go on", Run: func(t *T) {
			if !qCaps(t).GetOrderingKey() {
				t.Skipf("the store keeps no ordering keys")
			}
			q := qNew(t, &queuev1.Settings{MaxAttempts: 1})
			qPub(t, q, &queuev1.OutMessage{Body: []byte("g1"), Group: "g"}, &queuev1.OutMessage{Body: []byte("g2"), Group: "g"}, msg("free"))
			got := qPull(t, q, 10)
			bodies := map[string]bool{}
			for _, m := range got {
				bodies[string(m.Body)] = true
			}
			if len(got) != 2 || !bodies["g1"] || !bodies["free"] {
				t.Fatalf("first pull: %v, want g1 and free", got)
			}
			var head *queuev1.Message
			for _, m := range got {
				if string(m.Body) == "g1" {
					head = m
				}
			}
			res, err := qClient(t).Nack(t.Context(), connect.NewRequest(&queuev1.NackRequest{Queue: q, Receipt: head.Receipt, DelayMs: -1, Error: "poison"}))
			t.Must(err, "Nack")
			if !res.Msg.Dead {
				t.Fatalf("one attempt: the nack should dead-letter g1")
			}
			next := qPull(t, q, 10)
			if len(next) != 1 || string(next[0].Body) != "g2" {
				t.Errorf("after a dead head: %v, want g2", next)
			}
		}},
		Scenario{Name: "errors-say-why", Description: "a bad receipt is CodeInvalidArgument with a message", Run: func(t *T) {
			q := qNew(t, nil)
			_, err := qClient(t).Nack(t.Context(), connect.NewRequest(&queuev1.NackRequest{Queue: q, Receipt: "nonsense"}))
			var ce *connect.Error
			if !errors.As(err, &ce) || ce.Code() != connect.CodeInvalidArgument || ce.Message() == "" {
				t.Errorf("Nack with a bad receipt: %v", err)
			}
		}},
	)
}
