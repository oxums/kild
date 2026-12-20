package kv

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"sync/atomic"
	"time"
)

// Event types of Watch.
const (
	EventPut    = "put"
	EventDelete = "delete"
	EventExpire = "expire"
	EventClear  = "clear"
	// EventResync ends the watch: the reader fell too far behind and changes were dropped. List again (after
	// reading Stats().Version) and start a new Watch from that version.
	EventResync = "resync"
)

// Event is one change. Values are not in events: Get the key.
type Event struct {
	Type      string
	Key       string
	NS        string
	Version   uint64
	ExpiresAt time.Time // zero: never expires
}

// WatchOptions tune Watch.
type WatchOptions struct {
	Prefix string
	// Since resumes after this version. 0: from now (Watch reads Stats().Version first, so a reconnect before
	// the first event still misses nothing).
	Since uint64
	// OnError sees every reconnect with its reason. May be nil.
	OnError func(error)
}

// Watch streams the changes of keys under Prefix. It reconnects by itself after a dropped connection, a
// silent one (WithWatchIdle), a 429 or a 5xx, with backoff, resuming after the last event it delivered
// (Last-Event-ID), so no change still kept by the store is missed or repeated. It ends when ctx ends, when
// the loop breaks, after an EventResync, or with an error it yields last: one matching ErrTooOld (the store
// no longer keeps changes that far back: list again and watch from the version read before the list), or any
// other 4xx such as 501 no_watch (the store cannot watch).
//
//	for ev, err := range c.Watch(ctx, kv.WatchOptions{Prefix: "config/"}) { ... }
func (c *Client) Watch(ctx context.Context, o WatchOptions) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		report := o.OnError
		if report == nil {
			report = func(error) {}
		}
		w := &watcher{c: c, prefix: o.Prefix, last: o.Since}
		if w.last == 0 {
			s, err := c.Stats(ctx)
			if err != nil {
				if ctx.Err() == nil {
					yield(Event{}, fmt.Errorf("kv: watch could not read the store version to start from: %w", err))
				}
				return
			}
			w.last = s.Version
		}
		failures := 0
		for {
			done, err := w.connect(ctx, yield, &failures)
			if done || ctx.Err() != nil {
				return
			}
			d := max(backoff(c.backoffBase, c.backoffMax, failures), w.retryHint)
			var e *Error
			if errors.As(err, &e) && e.RetryAfter > 0 {
				d = e.RetryAfter
			}
			failures++
			report(fmt.Errorf("kv: watch reconnecting in %s after version %d: %w", d.Round(time.Millisecond), w.last, err))
			if !sleep(ctx, d) {
				return
			}
			w.resume = true
		}
	}
}

type watcher struct {
	c         *Client
	prefix    string
	last      uint64 // the version of the last delivered event (or the start)
	resume    bool   // a reconnect: send Last-Event-ID
	retryHint time.Duration
}

// connect runs one connection. done means the watch is over (the caller stopped, a resync, a fatal error
// already yielded); otherwise err is why it should reconnect.
func (w *watcher) connect(ctx context.Context, yield func(Event, error) bool, failures *int) (bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var idle atomic.Bool
	t := time.AfterFunc(w.c.watchIdle, func() { idle.Store(true); cancel() })
	defer t.Stop()

	q := url.Values{}
	if w.prefix != "" {
		q.Set("prefix", w.prefix)
	}
	if w.c.ns != "" {
		q.Set("ns", w.c.ns)
	}
	if !w.resume {
		q.Set("since", strconv.FormatUint(w.last, 10))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, w.c.url+"/watch?"+q.Encode(), nil)
	if err != nil {
		yield(Event{}, fmt.Errorf("kv: bad store url %q: %w; it should look like https://kild.example.com/v1/data/kv/<id>", w.c.url, err))
		return true, nil
	}
	req.Header.Set("Authorization", "Bearer "+w.c.token)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")
	if w.resume {
		req.Header.Set("Last-Event-ID", strconv.FormatUint(w.last, 10))
	}
	resp, err := w.c.hc.Do(req)
	if err != nil {
		return false, w.why(idle.Load(), err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		e := parseError(resp, raw)
		if e.Status == http.StatusTooManyRequests || e.Status >= 500 && e.Status != http.StatusNotImplemented {
			return false, e
		}
		yield(Event{}, e)
		return true, nil
	}
	if mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mt != "text/event-stream" {
		yield(Event{}, fmt.Errorf("kv: the watch answer is %q, not text/event-stream; check that the url points at a Kild key-value store and that no proxy rewrites it", resp.Header.Get("Content-Type")))
		return true, nil
	}

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	sc.Split(splitLines)
	var typ, id string
	var data bytes.Buffer
	for sc.Scan() {
		t.Reset(w.c.watchIdle)
		*failures = 0
		line := sc.Bytes()
		if len(line) == 0 {
			if data.Len() == 0 && typ == "" {
				continue
			}
			ev, err := parseEvent(typ, id, bytes.TrimSuffix(data.Bytes(), []byte("\n")))
			typ, data = "", bytes.Buffer{}
			if err != nil {
				yield(Event{}, err)
				return true, nil
			}
			if ev.Version > 0 {
				w.last = ev.Version
			}
			t.Stop() // a slow consumer is not a silent server
			if !yield(ev, nil) || ev.Type == EventResync {
				return true, nil
			}
			t.Reset(w.c.watchIdle)
			continue
		}
		if line[0] == ':' {
			continue // comment: the server's heartbeat
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		switch string(field) {
		case "event":
			typ = string(value)
		case "data":
			data.Write(value)
			data.WriteByte('\n')
		case "id":
			if bytes.IndexByte(value, 0) < 0 {
				id = string(value)
			}
		case "retry":
			if ms, err := strconv.ParseUint(string(value), 10, 32); err == nil {
				w.retryHint = time.Duration(ms) * time.Millisecond
			}
		}
	}
	if err := sc.Err(); err != nil {
		return false, w.why(idle.Load(), err)
	}
	return false, errors.New("the server ended the stream")
}

func (w *watcher) why(idle bool, err error) error {
	if idle {
		return fmt.Errorf("no data for %s (the server pings every 15 s), so the connection is presumed dead", w.c.watchIdle)
	}
	return err
}

func parseEvent(typ, id string, data []byte) (Event, error) {
	if typ == "" {
		typ = "message"
	}
	ev := Event{Type: typ}
	if len(data) > 0 {
		var d struct {
			Key       string `json:"key"`
			NS        string `json:"ns"`
			Version   uint64 `json:"version"`
			ExpiresAt int64  `json:"expiresAt"`
		}
		if err := json.Unmarshal(data, &d); err != nil {
			return ev, fmt.Errorf("kv: a watch event (%s, id %q) is not valid JSON: %w; this is a server bug, report it", typ, id, err)
		}
		ev.Key, ev.NS, ev.Version = d.Key, d.NS, d.Version
		if d.ExpiresAt > 0 {
			ev.ExpiresAt = time.UnixMilli(d.ExpiresAt)
		}
	}
	if ev.Version == 0 {
		ev.Version, _ = strconv.ParseUint(id, 10, 64)
	}
	return ev, nil
}

// splitLines splits on CRLF, LF or CR, as the event-stream format allows.
func splitLines(data []byte, atEOF bool) (int, []byte, error) {
	if i := bytes.IndexAny(data, "\r\n"); i >= 0 {
		if data[i] == '\n' {
			return i + 1, data[:i], nil
		}
		if i+1 < len(data) {
			if data[i+1] == '\n' {
				return i + 2, data[:i], nil
			}
			return i + 1, data[:i], nil
		}
		if !atEOF {
			return 0, nil, nil // a CR at the end: wait to see whether LF follows
		}
		return i + 1, data[:i], nil
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}
