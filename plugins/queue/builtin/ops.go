package builtin

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/projdb"
	queuev1 "github.com/lu2000luk/kild/gen/kild/queue/v1"
)

// held is a message as a receipt finds it.
type held struct {
	state    int32
	receipt  string
	grp      string
	attempts uint32
	max      uint32
	visible  int64
}

// lookup finds the message a receipt names: ok false when it is gone.
func lookup(ctx context.Context, tx *sql.Tx, receipt string) (int64, held, bool, error) {
	seq, valid := receiptSeq(receipt)
	if !valid {
		return 0, held{}, false, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%q is not a receipt: pass the receipt a pull returned with the message", receipt))
	}
	var h held
	err := tx.QueryRowContext(ctx, `SELECT state, receipt, grp, attempts, max_attempts, visible_at FROM messages WHERE seq = ?`, seq).
		Scan(&h.state, &h.receipt, &h.grp, &h.attempts, &h.max, &h.visible)
	if errors.Is(err, sql.ErrNoRows) {
		return seq, h, false, nil
	}
	return seq, h, err == nil, err
}

func stale() error {
	return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%w: the message was delivered again after this receipt (its visibility timeout ran out), so another consumer holds it now. Extend the visibility while you work, or make the work idempotent", errStale))
}

func (e *Engine) Ack(ctx context.Context, req *connect.Request[queuev1.AckRequest]) (*connect.Response[queuev1.AckResponse], error) {
	q, err := e.q(req.Msg.Queue, false)
	if err != nil {
		return nil, err
	}
	out := make([]queuev1.AckStatus, len(req.Msg.Receipts))
	err = e.write(ctx, q, func(tx *sql.Tx) error {
		var acked int64
		for i, r := range req.Msg.Receipts {
			seq, h, ok, err := lookup(ctx, tx, r)
			switch {
			case err != nil:
				return err
			case !ok:
				out[i] = queuev1.AckStatus_ACK_STATUS_GONE
				continue
			case h.state != inflight || h.receipt != r:
				out[i] = queuev1.AckStatus_ACK_STATUS_STALE
				continue
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE seq = ?`, seq); err != nil {
				return err
			}
			if err := fixHead(ctx, tx, h.grp); err != nil {
				return err
			}
			out[i] = queuev1.AckStatus_ACK_STATUS_ACKED
			acked++
		}
		return counter(ctx, tx, map[string]int64{"inflight": -acked, "acked": acked})
	})
	if err != nil {
		return nil, err
	}
	e.notify(q) // the next message of a group may be due now
	return connect.NewResponse(&queuev1.AckResponse{Statuses: out}), nil
}

func (e *Engine) Nack(ctx context.Context, req *connect.Request[queuev1.NackRequest]) (*connect.Response[queuev1.NackResponse], error) {
	q, err := e.q(req.Msg.Queue, false)
	if err != nil {
		return nil, err
	}
	s, err := e.settings(ctx, q)
	if err != nil {
		return nil, err
	}
	reason := req.Msg.Error
	if r := []rune(reason); len(r) > 2000 {
		reason = string(r[:1999]) + "…"
	}
	out := &queuev1.NackResponse{}
	err = e.write(ctx, q, func(tx *sql.Tx) error {
		seq, h, ok, err := lookup(ctx, tx, req.Msg.Receipt)
		switch {
		case err != nil:
			return err
		case !ok:
			out.Gone = true
			return nil
		case h.state != inflight || h.receipt != req.Msg.Receipt:
			return stale()
		}
		if h.attempts >= h.max {
			if reason == "" {
				reason = "the consumer gave up on the last attempt"
			}
			if _, err := tx.ExecContext(ctx, `UPDATE messages SET state = 3, receipt = '', last_error = ? WHERE seq = ?`, reason, seq); err != nil {
				return err
			}
			out.Dead = true
			if err := fixHead(ctx, tx, h.grp); err != nil {
				return err
			}
			return counter(ctx, tx, map[string]int64{"inflight": -1, "dead": 1, "dead_lettered": 1, "nacked": 1})
		}
		delay := req.Msg.DelayMs
		if delay < 0 {
			delay = Backoff(time.Duration(s.RetryBaseMs)*time.Millisecond, time.Duration(s.RetryMaxMs)*time.Millisecond, int(h.attempts)).Milliseconds()
		}
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET state = 1, receipt = '', visible_at = ?, last_error = ? WHERE seq = ?`, e.ms()+delay, reason, seq); err != nil {
			return err
		}
		return counter(ctx, tx, map[string]int64{"inflight": -1, "ready": 1, "nacked": 1})
	})
	if err != nil {
		return nil, err
	}
	e.notify(q)
	return connect.NewResponse(out), nil
}

func (e *Engine) Extend(ctx context.Context, req *connect.Request[queuev1.ExtendRequest]) (*connect.Response[queuev1.ExtendResponse], error) {
	q, err := e.q(req.Msg.Queue, false)
	if err != nil {
		return nil, err
	}
	out := &queuev1.ExtendResponse{}
	err = e.write(ctx, q, func(tx *sql.Tx) error {
		seq, h, ok, err := lookup(ctx, tx, req.Msg.Receipt)
		now := e.ms()
		switch {
		case err != nil:
			return err
		case !ok:
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("the message is gone (acked or purged): there is nothing to extend"))
		case h.state != inflight || h.receipt != req.Msg.Receipt:
			return stale()
		case h.visible <= now:
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%w: the visibility timeout already ran out, so the message may be delivered again at any moment. Extend before it runs out (the lease ended %s ago)", errStale, time.Duration(now-h.visible)*time.Millisecond))
		}
		out.VisibleAtMs = now + int64(max(req.Msg.VisibilityMs, 1))
		_, err = tx.ExecContext(ctx, `UPDATE messages SET visible_at = ? WHERE seq = ?`, out.VisibleAtMs, seq)
		return err
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(out), nil
}

func (e *Engine) Peek(ctx context.Context, req *connect.Request[queuev1.PeekRequest]) (*connect.Response[queuev1.PeekResponse], error) {
	q, err := e.q(req.Msg.Queue, false)
	if err != nil {
		return nil, err
	}
	limit := int(req.Msg.Limit)
	if limit <= 0 || limit > 1000 {
		limit = min(max(limit, 50), 1000)
	}
	out := &queuev1.PeekResponse{}
	err = e.read(ctx, q, func(r projdb.Querier) error {
		var rows *sql.Rows
		var err error
		switch {
		case req.Msg.Id != "":
			rows, err = r.QueryContext(ctx, `SELECT `+msgCols+` FROM messages WHERE id = ?`, req.Msg.Id)
		case req.Msg.State != queuev1.State_STATE_UNSPECIFIED:
			rows, err = r.QueryContext(ctx, `SELECT `+msgCols+` FROM messages WHERE state = ? AND seq > ? ORDER BY seq LIMIT ?`, int32(req.Msg.State), req.Msg.AfterSeq, limit+1)
		default:
			rows, err = r.QueryContext(ctx, `SELECT `+msgCols+` FROM messages WHERE seq > ? ORDER BY seq LIMIT ?`, req.Msg.AfterSeq, limit+1)
		}
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			m, err := scanMsg(rows)
			if err != nil {
				return err
			}
			m.Receipt = "" // a peek never hands out a lease
			out.Messages = append(out.Messages, m)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	if len(out.Messages) > limit {
		out.Messages = out.Messages[:limit]
		out.NextSeq = out.Messages[limit-1].Seq
	}
	return connect.NewResponse(out), nil
}

// batched runs fn over the messages matching where, purge_batch at a time,
// each batch its own transaction, until a batch changes nothing.
func (e *Engine) batched(ctx context.Context, q *queue, fn func(tx *sql.Tx, limit int) (int64, error)) (uint64, error) {
	limit := SetPurgeBatch.Get(e.cfg, config.Instance)
	var total uint64
	for {
		var n int64
		if err := e.write(ctx, q, func(tx *sql.Tx) error {
			var err error
			n, err = fn(tx, limit)
			return err
		}); err != nil {
			return total, err
		}
		total += uint64(max(n, 0))
		if n < int64(limit) {
			return total, nil
		}
	}
}

func stateKey(st int32) string {
	switch st {
	case ready:
		return "ready"
	case inflight:
		return "inflight"
	}
	return "dead"
}

func (e *Engine) Purge(ctx context.Context, req *connect.Request[queuev1.PurgeRequest]) (*connect.Response[queuev1.PurgeResponse], error) {
	q, err := e.q(req.Msg.Queue, false)
	if err != nil {
		return nil, err
	}
	st := int32(req.Msg.State)
	n, err := e.batched(ctx, q, func(tx *sql.Tx, limit int) (int64, error) {
		where, args := "", []any{}
		if st != 0 {
			where, args = "WHERE state = ?", append(args, st)
		}
		rows, err := tx.QueryContext(ctx, `DELETE FROM messages WHERE seq IN (SELECT seq FROM messages `+where+` ORDER BY seq LIMIT ?) RETURNING state, grp`, append(args, limit)...)
		if err != nil {
			return 0, err
		}
		deltas := map[string]int64{}
		groups := map[string]bool{}
		var n int64
		for rows.Next() {
			var s int32
			var g string
			if err := rows.Scan(&s, &g); err != nil {
				_ = rows.Close()
				return 0, err
			}
			deltas[stateKey(s)]--
			if g != "" && s != dead {
				groups[g] = true
			}
			n++
		}
		if err := rows.Close(); err != nil {
			return 0, err
		}
		for g := range groups {
			if err := fixHead(ctx, tx, g); err != nil {
				return 0, err
			}
		}
		return n, counter(ctx, tx, deltas)
	})
	if err != nil {
		return nil, err
	}
	e.notify(q)
	return connect.NewResponse(&queuev1.PurgeResponse{Deleted: n}), nil
}

func idList(ids []string) (string, []any) {
	ph := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return ph, args
}

func (e *Engine) Requeue(ctx context.Context, req *connect.Request[queuev1.RequeueRequest]) (*connect.Response[queuev1.RequeueResponse], error) {
	q, err := e.q(req.Msg.Queue, false)
	if err != nil {
		return nil, err
	}
	if len(req.Msg.Ids) > 1000 {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%d ids in one requeue, over 1000: requeue in pages, or pass none to requeue every dead message", len(req.Msg.Ids)))
	}
	n, err := e.batched(ctx, q, func(tx *sql.Tx, limit int) (int64, error) {
		where, args := `state = 3`, []any{}
		if len(req.Msg.Ids) > 0 {
			ph, ids := idList(req.Msg.Ids)
			where += ` AND id IN (` + ph + `)`
			args = append(args, ids...)
		}
		rows, err := tx.QueryContext(ctx, `UPDATE messages SET state = 1, attempts = 0, receipt = '', visible_at = ?, head = CASE WHEN grp = '' THEN 1 ELSE 0 END
			WHERE seq IN (SELECT seq FROM messages WHERE `+where+` ORDER BY seq LIMIT ?) RETURNING grp`, append(append([]any{e.ms()}, args...), limit)...)
		if err != nil {
			return 0, err
		}
		groups := map[string]bool{}
		var n int64
		for rows.Next() {
			var g string
			if err := rows.Scan(&g); err != nil {
				_ = rows.Close()
				return 0, err
			}
			groups[g] = true
			n++
		}
		if err := rows.Close(); err != nil {
			return 0, err
		}
		for g := range groups {
			if err := fixHead(ctx, tx, g); err != nil {
				return 0, err
			}
		}
		return n, counter(ctx, tx, map[string]int64{"dead": -n, "ready": n})
	})
	if err != nil {
		return nil, err
	}
	e.notify(q)
	return connect.NewResponse(&queuev1.RequeueResponse{Requeued: n}), nil
}

func (e *Engine) Kill(ctx context.Context, req *connect.Request[queuev1.KillRequest]) (*connect.Response[queuev1.KillResponse], error) {
	q, err := e.q(req.Msg.Queue, false)
	if err != nil {
		return nil, err
	}
	if len(req.Msg.Ids) == 0 || len(req.Msg.Ids) > 1000 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("name 1 to 1000 message ids to move to the dead letters"))
	}
	reason := req.Msg.Reason
	if reason == "" {
		reason = "moved to the dead letters by hand"
	}
	var n int64
	err = e.write(ctx, q, func(tx *sql.Tx) error {
		ph, ids := idList(req.Msg.Ids)
		rows, err := tx.QueryContext(ctx, `SELECT seq, state, grp FROM messages WHERE state IN (1, 2) AND id IN (`+ph+`)`, ids...)
		if err != nil {
			return err
		}
		deltas := map[string]int64{}
		groups := map[string]bool{}
		var seqs []any
		for rows.Next() {
			var seq int64
			var s int32
			var g string
			if err := rows.Scan(&seq, &s, &g); err != nil {
				_ = rows.Close()
				return err
			}
			seqs = append(seqs, seq)
			deltas[stateKey(s)]--
			groups[g] = true
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if len(seqs) == 0 {
			return nil
		}
		n = int64(len(seqs))
		ph = strings.TrimSuffix(strings.Repeat("?,", len(seqs)), ",")
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET state = 3, receipt = '', head = 0, last_error = ? WHERE seq IN (`+ph+`)`, append([]any{reason}, seqs...)...); err != nil {
			return err
		}
		for g := range groups {
			if err := fixHead(ctx, tx, g); err != nil {
				return err
			}
		}
		deltas["dead"] += n
		deltas["dead_lettered"] += n
		return counter(ctx, tx, deltas)
	})
	if err != nil {
		return nil, err
	}
	e.notify(q)
	return connect.NewResponse(&queuev1.KillResponse{Killed: uint64(n)}), nil //nolint:gosec // non-negative
}
