package sqs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/compat/internal/compattest"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/queues"
	queuev1 "github.com/lu2000luk/kild/gen/kild/queue/v1"
)

func (r *rig) polling() int { r.s.mu.Lock(); defer r.s.mu.Unlock(); return len(r.s.polls) }

// poll starts a long poll of the longest wait and returns its answer when it comes.
func (c *client) poll(ctx context.Context) <-chan answer {
	b, _ := json.Marshal(map[string]any{"QueueUrl": "/1/jobs", "WaitTimeSeconds": 20})
	q := c.request("/", jsonType, target+"ReceiveMessage", b).WithContext(ctx)
	out := make(chan answer, 1)
	go func() {
		defer close(out)
		res, err := http.DefaultClient.Do(q)
		if err != nil {
			return
		}
		defer func() { _ = res.Body.Close() }()
		body, _ := io.ReadAll(res.Body)
		out <- answer{res.StatusCode, res.Header, body}
	}()
	return out
}

func within(t *testing.T, what string, d time.Duration, ch <-chan answer) answer {
	t.Helper()
	select {
	case a, ok := <-ch:
		if !ok {
			t.Fatalf("%s: the connection broke instead of answering", what)
		}
		return a
	case <-time.After(d):
		t.Fatalf("%s: no answer within %s", what, d)
	}
	return answer{}
}

// TestLongPoll is case 11.
func TestLongPoll(t *testing.T) {
	r := newRig(t, nil)
	c := r.client("res_q")
	waiting := func(n int) { t.Helper(); r.Until("the poll", func() bool { return r.polling() == n }) }

	ch := c.poll(r.Ctx)
	waiting(1)
	c.ok("SendMessage", map[string]any{"MessageBody": "hello"})
	if a := within(t, "a message", time.Second, ch); !strings.Contains(string(a.body), `"Body":"hello"`) {
		t.Errorf("the poll got %s", a.body)
	}
	waiting(0)

	r.Set(SetMaxWait.Key, 300)
	start := time.Now()
	a := within(t, "the cap", 3*time.Second, c.poll(r.Ctx))
	if took := time.Since(start); a.status != 200 || strings.TrimSpace(string(a.body)) != "{}" || took < 300*time.Millisecond {
		t.Errorf("the cap: %d %s after %s", a.status, a.body, took)
	}
	r.Set(SetMaxWait.Key, 20_000)

	// One slot: a client that leaves frees it.
	r.Set(queues.SetMaxWaiters.Key, 1)
	ctx, leave := context.WithCancel(r.Ctx)
	c.poll(ctx)
	waiting(1)
	c.on("ReceiveMessage", map[string]any{"WaitTimeSeconds": 1}).failed(t, "no slot left", 400, "OverLimit", "queue.pull.max_waiters")
	if a := c.on("ReceiveMessage", nil); a.status != 200 {
		t.Errorf("a receive that does not wait needs no slot: %s", a.body)
	}
	leave()
	waiting(0)
	r.Set(queues.SetMaxWaiters.Key, 1000)

	// What the one that left would have got is not lost.
	c.ok("SendMessage", map[string]any{"MessageBody": "kept"})
	if got := bodies(c.receive(nil)); !slices.Equal(got, []string{"kept"}) {
		t.Errorf("after a client left: %v", got)
	}

	// Revoking its key ends a poll, and other keys' polls go on.
	fresh, old, err := r.Compat.Rotate(r.Ctx, r.Resource("res_q"), "")
	if err != nil {
		t.Fatal(err)
	}
	mine, other := c.poll(r.Ctx), (&client{r: r, id: fresh.ID, secret: fresh.Plain(), url: r.url, region: "x"}).poll(r.Ctx)
	waiting(2)
	if _, _, err := r.Compat.Revoke(r.Ctx, r.Resource("res_q"), old, ""); err != nil {
		t.Fatal(err)
	}
	within(t, "revoke", time.Second, mine).failed(t, "revoke", 403, "InvalidClientTokenId", "revoked")
	c.on("ReceiveMessage", nil).failed(t, "the revoked key", 403, "InvalidClientTokenId", "revoked")
	waiting(1)

	// Turning the connection string off ends the rest with the reason.
	r.Apply(r.env, map[string]*domain.Resource{"res_q": compattest.Res(domain.KindQueue, "jobs", nil)})
	within(t, "turned off", time.Second, other).failed(t, "turned off", 403, "AccessDenied", "Connection string")
	waiting(0)
}

// TestVisibility is case 12.
func TestVisibility(t *testing.T) {
	r := newRig(t, nil)
	c := r.client("res_q")
	handle := func(h any, v any) map[string]any { return map[string]any{"ReceiptHandle": h, "VisibilityTimeout": v} }
	c.ok("SendMessage", map[string]any{"MessageBody": "a"})
	first := c.one(map[string]any{"VisibilityTimeout": 30})["ReceiptHandle"]
	if n := c.counts(); n != [3]string{"0", "1", "0"} {
		t.Errorf("held: %v", n)
	}
	if len(c.receive(nil)) != 0 {
		t.Error("a held message was delivered again")
	}
	r.Advance(29 * time.Second)
	c.ok("ChangeMessageVisibility", handle(first, 30))
	r.Advance(29 * time.Second)
	if len(c.receive(nil)) != 0 {
		t.Error("the longer visibility did not count")
	}
	r.Advance(2 * time.Second)
	if n := c.counts(); n != [3]string{"1", "0", "0"} {
		t.Errorf("the timeout ran out: %v (an autoscaler at zero would never wake)", n)
	}
	c.on("ChangeMessageVisibility", handle(first, 30)).failed(t, "an expired receipt", 400, "ReceiptHandleIsInvalid", "ran out")
	second := c.one(map[string]any{"VisibilityTimeout": 30})["ReceiptHandle"]
	c.on("ChangeMessageVisibility", handle(first, 30)).failed(t, "an old receipt", 400, "ReceiptHandleIsInvalid")
	c.on("ChangeMessageVisibility", handle(first, 0)).failed(t, "an old receipt, 0", 400, "ReceiptHandleIsInvalid")
	c.ok("DeleteMessage", map[string]any{"ReceiptHandle": first}) // as in SQS: succeeds, deletes nothing
	if n := c.counts(); n != [3]string{"0", "1", "0"} {
		t.Errorf("an old receipt deleted the message: %v", n)
	}
	c.ok("ChangeMessageVisibility", handle(second, 0))
	third := c.one(map[string]any{"VisibilityTimeout": 0})["ReceiptHandle"] // back at once, and 0 on receive leaves it visible
	r.Advance(10 * time.Millisecond)
	last := c.one(map[string]any{"VisibilityTimeout": 30, "AttributeNames": []string{"ApproximateReceiveCount"}})
	if n := last["Attributes"].(map[string]any)["ApproximateReceiveCount"]; n != "4" || last["ReceiptHandle"] == third {
		t.Errorf("received %v times", n)
	}
	c.ok("DeleteMessage", map[string]any{"ReceiptHandle": last["ReceiptHandle"]})
	c.ok("DeleteMessage", map[string]any{"ReceiptHandle": last["ReceiptHandle"]}) // twice is fine
	c.on("ChangeMessageVisibility", handle(last["ReceiptHandle"], 0)).failed(t, "a deleted message", 400, "ReceiptHandleIsInvalid")
	c.on("ChangeMessageVisibility", handle(last["ReceiptHandle"], 5)).failed(t, "a deleted message", 400, "ReceiptHandleIsInvalid")

	for what, a := range map[string]answer{
		"no receipt":        c.on("DeleteMessage", nil),
		"no receipt either": c.on("ChangeMessageVisibility", map[string]any{"VisibilityTimeout": 1}),
		"no timeout":        c.on("ChangeMessageVisibility", map[string]any{"ReceiptHandle": "x"}),
	} {
		a.failed(t, what, 400, "MissingParameter")
	}
	c.on("DeleteMessage", map[string]any{"ReceiptHandle": "garbage"}).failed(t, "garbage", 400, "ReceiptHandleIsInvalid")
	c.on("ChangeMessageVisibility", handle("garbage", 1)).failed(t, "garbage", 400, "ReceiptHandleIsInvalid")
	c.on("ChangeMessageVisibility", handle("garbage", 0)).failed(t, "garbage", 400, "ReceiptHandleIsInvalid")
	for what, in := range map[string]map[string]any{
		"visibility": {"VisibilityTimeout": 43_201}, "negative": {"VisibilityTimeout": -1}, "none": {"MaxNumberOfMessages": 0}, "eleven": {"MaxNumberOfMessages": 11}, "wait": {"WaitTimeSeconds": 21},
	} {
		c.on("ReceiveMessage", in).failed(t, what, 400, "InvalidParameterValue", "use ")
	}
	c.on("ChangeMessageVisibility", handle("x", 43_201)).failed(t, "over 12 hours", 400, "InvalidParameterValue", "43200")
}

// TestFIFO is case 13.
func TestFIFO(t *testing.T) {
	r := newRig(t, fifo())
	c := r.client("res_q")
	if u := c.queue(); !strings.HasSuffix(u, "/jobs.fifo") {
		t.Errorf("the URL %s should end in .fifo", u)
	}
	for _, n := range []string{"jobs.fifo", "jobs"} {
		if a := c.json("GetQueueUrl", map[string]any{"QueueName": n}); a.status != 200 {
			t.Errorf("%s: %s", n, a.body)
		}
	}
	at := c.ok("GetQueueAttributes", map[string]any{"AttributeNames": []string{"FifoQueue", "ContentBasedDeduplication"}})
	if !reflect.DeepEqual(at["Attributes"], map[string]any{"FifoQueue": "true", "ContentBasedDeduplication": "true"}) {
		t.Errorf("attributes %v", at)
	}
	c.on("SendMessage", map[string]any{"MessageBody": "x"}).failed(t, "no group", 400, "MissingParameter", "MessageGroupId")
	send := func(group, body, dedup string) string {
		in := map[string]any{"MessageBody": body, "MessageGroupId": group}
		if dedup != "" {
			in["MessageDeduplicationId"] = dedup
		}
		return c.ok("SendMessage", in)["MessageId"].(string)
	}
	if a, b := send("g1", "1", ""), send("g1", "1", ""); a != b {
		t.Error("the same body twice should be one message")
	}
	send("g1", "2", "d2")
	if a, b := send("g2", "x", "d3"), send("g2", "y", "d3"); a != b {
		t.Error("the same deduplication id twice should be one message")
	}
	send("g1", "3", "")
	all := map[string]any{"AttributeNames": []string{"All"}}
	var got []string
	last := ""
	for range 4 {
		ms := c.receive(all)
		for _, m := range ms {
			sys := m["Attributes"].(map[string]any)
			got = append(got, sys["MessageGroupId"].(string)+m["Body"].(string))
			if sys["MessageGroupId"] == "g1" {
				if seq := sys["SequenceNumber"].(string); len(seq) != 20 || seq <= last {
					t.Errorf("sequence number %s after %s", seq, last)
				} else {
					last = seq
				}
			}
			if sys["MessageDeduplicationId"] == nil {
				t.Errorf("no deduplication id: %v", sys)
			}
		}
		if len(c.receive(nil)) != 0 && len(ms) > 0 { // the next of a group waits for the one before
			t.Error("a group's next message came while the one before is held")
		}
		for _, m := range ms {
			c.ok("DeleteMessage", map[string]any{"ReceiptHandle": m["ReceiptHandle"]})
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"g11", "g12", "g13", "g2x"}) {
		t.Errorf("received %v", got)
	}
	r.Advance(6 * time.Minute) // the deduplication window
	send("g1", "1", "")
	if len(c.receive(nil)) != 1 {
		t.Error("after the window the same body is a new message")
	}

	// Back to a standard queue: the .fifo name and FIFO parameters say what to turn on.
	r.Apply(r.env, map[string]*domain.Resource{"res_q": compattest.Res(domain.KindQueue, "jobs", compattest.On(nil))})
	c.json("GetQueueUrl", map[string]any{"QueueName": "jobs.fifo"}).failed(t, "a .fifo name", 400, "QueueDoesNotExist", "Turn on FIFO")
	c.json("SendMessage", map[string]any{"QueueUrl": "/1/jobs.fifo", "MessageBody": "x"}).failed(t, "a .fifo URL", 400, "QueueDoesNotExist", "Turn on FIFO")
	c.json("CreateQueue", map[string]any{"QueueName": "jobs.fifo", "Attributes": map[string]string{"FifoQueue": "true"}}).failed(t, "creating a .fifo queue", 400, "QueueDoesNotExist", "Turn on FIFO")
	c.on("SendMessage", map[string]any{"MessageBody": "x", "MessageDeduplicationId": "d"}).failed(t, "a deduplication id", 400, "InvalidParameterValue", "Turn on FIFO")
	c.ok("SendMessage", map[string]any{"MessageBody": "x", "MessageGroupId": "fair"}) // allowed: fair queues use it
	c.ok("SendMessage", map[string]any{"MessageBody": "y", "MessageGroupId": "fair"})
	if got := append(bodies(c.receive(nil)), bodies(c.receive(nil))...); len(got) != 2 { // and it orders nothing
		t.Errorf("a group held up a standard queue: %q", got)
	}
}

// TestSignatures is case 14 and every way a signature can be wrong.
func TestSignatures(t *testing.T) {
	r := newRig(t, nil)
	r.Env("preview", map[string]*domain.Resource{"res_p": compattest.Res(domain.KindQueue, "jobs", compattest.On(nil)), "res_kv": compattest.Res(domain.KindKV, "cache", compattest.On(nil))})
	try := func(change func(c *client)) answer {
		c := r.client("res_q")
		change(c)
		return c.on("SendMessage", map[string]any{"MessageBody": "x"})
	}
	after := func(f func(q *http.Request)) func(c *client) { return func(c *client) { c.change = f } }
	const mismatch = "SignatureDoesNotMatch"
	for _, x := range []struct {
		what   string
		change func(c *client)
		status int
		code   string
		says   string
	}{
		{"wrong secret", func(c *client) { c.secret = "x" }, 403, mismatch, "secret access key"},
		{"unknown key", func(c *client) { c.id = "KILDNOSUCHKEY" }, 403, "InvalidClientTokenId", "KILDNOSUCHKEY"},
		{"a Redis key", func(c *client) { c.id, c.secret = r.StoredKey("res_kv").ID, r.Key("res_kv").Plain() }, 403, "InvalidClientTokenId", "unknown"},
		{"another environment's key", func(c *client) { c.id, c.secret = r.StoredKey("res_p").ID, r.Key("res_p").Plain() }, 403, "InvalidClientTokenId", "another environment"},
		{"no signature", after(func(q *http.Request) { q.Header.Del("Authorization") }), 403, "MissingAuthenticationToken", "AWS_ACCESS_KEY_ID"},
		{"a broken header", after(func(q *http.Request) { q.Header.Set("Authorization", "AWS4-HMAC-SHA256 x") }), 403, "IncompleteSignature", "aws CLI"},
		{"tampered body", after(func(q *http.Request) {
			b := []byte(`{"QueueUrl":"/1/jobs","MessageBody":"evil"}`)
			q.Body, q.ContentLength = io.NopCloser(bytes.NewReader(b)), int64(len(b))
		}), 403, mismatch, ""},
		{"tampered action", after(func(q *http.Request) { q.Header.Set("X-Amz-Target", "AmazonSQS.PurgeQueue") }), 403, mismatch, ""},
		{"tampered host", after(func(q *http.Request) { q.Host = "other.example.com" }), 403, mismatch, "Host"},
		{"tampered path", after(func(q *http.Request) { q.URL.Path = "/x" }), 403, mismatch, "path"},
	} {
		try(x.change).failed(t, x.what, x.status, x.code, x.says)
	}
	if n := r.client("res_q").counts(); n[0] != "0" {
		t.Errorf("a refused request sent %s messages", n[0])
	}

	c := r.client("res_q")
	b := []byte(`{"QueueName":"jobs"}`)
	for _, off := range []time.Duration{-16 * time.Minute, 16 * time.Minute} {
		q := c.request("/", jsonType, target+"GetQueueUrl", b)
		sign(q, b, c.id, c.secret, c.region, r.Now().Add(off))
		c.send(q).failed(t, "clock off by "+off.String(), 403, "RequestTimeTooSkewed", r.Now().UTC().Format("2006-01-02T15:04"), "timedatectl")
	}
	q := c.request("/", "application/x-www-form-urlencoded", "", []byte("Action=ListQueues"))
	q.Header.Del("Authorization")
	c.send(q).failed(t, "no signature, query protocol", 403, "MissingAuthenticationToken")

	get, _ := http.NewRequestWithContext(r.Ctx, http.MethodGet, r.url+"/?Action=ListQueues", nil)
	c.send(get).failed(t, "GET", 400, "InvalidAction", "POST")
}

func entries(n int, f func(i int) map[string]any) map[string]any {
	list := make([]map[string]any, n)
	for i := range list {
		list[i] = f(i)
	}
	return map[string]any{"Entries": list}
}

// result splits a batch answer into the ids that worked and the codes of those that did not.
func result(t *testing.T, m map[string]any) (ok []string, failed map[string]string) {
	t.Helper()
	list, there := m["Successful"].([]any) // SDKs read it without asking
	if !there {
		t.Errorf("no list of successes: %v", m)
	}
	for _, e := range list {
		ok = append(ok, e.(map[string]any)["Id"].(string))
	}
	failed = map[string]string{}
	bad, there := m["Failed"].([]any)
	if there && len(bad) == 0 {
		t.Error("an empty Failed list: SDK users test whether it is there")
	}
	for _, e := range bad {
		e := e.(map[string]any)
		if e["SenderFault"] != true || e["Message"] == "" {
			t.Errorf("a failed entry: %v", e)
		}
		failed[e["Id"].(string)] = e["Code"].(string)
	}
	return ok, failed
}

func TestBatches(t *testing.T) {
	r := newRig(t, nil)
	c := r.client("res_q")
	msg := func(i int) map[string]any {
		return map[string]any{"Id": fmt.Sprint("m", i), "MessageBody": fmt.Sprint(i)}
	}
	for _, action := range []string{"SendMessageBatch", "DeleteMessageBatch", "ChangeMessageVisibilityBatch"} {
		c.on(action, entries(0, msg)).failed(t, action+" empty", 400, "EmptyBatchRequest")
		c.on(action, entries(11, msg)).failed(t, action+" of 11", 400, "TooManyEntriesInBatchRequest", "11")
		c.on(action, entries(2, func(int) map[string]any { return msg(1) })).failed(t, action+" with an id twice", 400, "BatchEntryIdsNotDistinct", "m1")
		for _, id := range []string{"", "a b", "a.b", "é", strings.Repeat("x", 81)} {
			c.on(action, entries(1, func(int) map[string]any { return map[string]any{"Id": id, "MessageBody": "x"} })).failed(t, action+" id "+id, 400, "InvalidBatchEntryId")
		}
	}
	ok, bad := result(t, c.ok("SendMessageBatch", entries(10, msg)))
	if len(ok) != 10 || ok[0] != "m0" || ok[9] != "m9" || len(bad) != 0 {
		t.Errorf("sent %v, failed %v", ok, bad)
	}
	got := c.receive(nil)
	if b := bodies(got); !slices.Equal(b, []string{"0", "1", "2", "3", "4", "5", "6", "7", "8", "9"}) {
		t.Errorf("received %v", b)
	}

	// One bad receipt fails alone.
	ok, bad = result(t, c.ok("DeleteMessageBatch", entries(4, func(i int) map[string]any {
		return map[string]any{"Id": fmt.Sprint(i), "ReceiptHandle": []any{got[0]["ReceiptHandle"], "garbage", "", got[1]["ReceiptHandle"]}[i]}
	})))
	if !slices.Equal(ok, []string{"0", "3"}) || !reflect.DeepEqual(bad, map[string]string{"1": "ReceiptHandleIsInvalid", "2": "MissingParameter"}) {
		t.Errorf("deleted %v, failed %v", ok, bad)
	}
	ok, bad = result(t, c.ok("ChangeMessageVisibilityBatch", entries(4, func(i int) map[string]any {
		return []map[string]any{{"Id": "back", "ReceiptHandle": got[2]["ReceiptHandle"], "VisibilityTimeout": 0}, {"Id": "gone", "ReceiptHandle": got[0]["ReceiptHandle"], "VisibilityTimeout": 5},
			{"Id": "none", "ReceiptHandle": got[3]["ReceiptHandle"]}, {"Id": "more", "ReceiptHandle": got[3]["ReceiptHandle"], "VisibilityTimeout": 600}}[i]
	})))
	if !slices.Equal(ok, []string{"back", "more"}) || !reflect.DeepEqual(bad, map[string]string{"gone": "ReceiptHandleIsInvalid", "none": "MissingParameter"}) {
		t.Errorf("changed %v, failed %v", ok, bad)
	}
	if b := bodies(c.receive(nil)); !slices.Equal(b, []string{"2"}) {
		t.Errorf("given back: %v", b)
	}

	// Entries that cannot be sent fail alone too.
	r.Set(SetMaxBytes.Key, 2000)
	ok, bad = result(t, c.ok("SendMessageBatch", entries(5, func(i int) map[string]any {
		return []map[string]any{{"Id": "ok", "MessageBody": "fine"}, {"Id": "big", "MessageBody": strings.Repeat("x", 2001)}, {"Id": "group", "MessageBody": "x", "MessageGroupId": strings.Repeat("g", 200)},
			{"Id": "text", "MessageBody": "\x01"}, {"Id": "empty"}}[i]
	})))
	if !slices.Equal(ok, []string{"ok"}) || !reflect.DeepEqual(bad, map[string]string{"big": "InvalidParameterValue", "group": "InvalidParameterValue", "text": "InvalidMessageContents", "empty": "MissingParameter"}) {
		t.Errorf("sent %v, failed %v", ok, bad)
	}
	if b := bodies(c.receive(nil)); !slices.Equal(b, []string{"fine"}) {
		t.Errorf("received %v", b)
	}
	ok, bad = result(t, c.ok("SendMessageBatch", entries(1, func(int) map[string]any { return map[string]any{"Id": "a"} })))
	if len(ok) != 0 || len(bad) != 1 {
		t.Errorf("all bad: %v %v", ok, bad)
	}
	c.on("SendMessageBatch", entries(3, func(i int) map[string]any {
		return map[string]any{"Id": fmt.Sprint(i), "MessageBody": strings.Repeat("x", 900)}
	})).failed(t, "too big together", 400, "BatchRequestTooLong", "2700", "queue.compat.max_message_bytes")
	if n := c.counts(); n[0] != "0" {
		t.Errorf("a refused batch sent %s messages", n[0])
	}
}

func TestMessageChecks(t *testing.T) {
	r := newRig(t, nil)
	r.Set(SetMaxBytes.Key, 1024)
	c := r.client("res_q")
	at := func(name, typ, v string) map[string]any {
		return map[string]any{"MessageBody": "x", "MessageAttributes": map[string]any{name: map[string]any{"DataType": typ, "StringValue": v}}}
	}
	many := map[string]any{}
	for i := range 11 {
		many[fmt.Sprint("a", i)] = map[string]any{"DataType": "String", "StringValue": "x"}
	}
	for _, x := range []struct {
		what, code, says string
		in               map[string]any
	}{
		{"no body", "MissingParameter", "MessageBody", nil},
		{"empty body", "MissingParameter", "MessageBody", map[string]any{"MessageBody": ""}},
		{"NUL", "InvalidMessageContents", "base64", map[string]any{"MessageBody": "a\x00"}},
		{"U+FFFF", "InvalidMessageContents", "", map[string]any{"MessageBody": "a\uffff"}},
		{"too big", "InvalidParameterValue", "queue.compat.max_message_bytes", map[string]any{"MessageBody": strings.Repeat("x", 1025)}},
		{"too big with attributes", "InvalidParameterValue", "1024", at("name", "String", strings.Repeat("x", 1014))},
		{"delay", "InvalidParameterValue", "900", map[string]any{"MessageBody": "x", "DelaySeconds": 901}},
		{"negative delay", "InvalidParameterValue", "DelaySeconds", map[string]any{"MessageBody": "x", "DelaySeconds": -1}},
		{"11 attributes", "InvalidParameterValue", "10", map[string]any{"MessageBody": "x", "MessageAttributes": many}},
		{"reserved name", "InvalidParameterValue", "AWS.", at("aws.x", "String", "x")},
		{"reserved name", "InvalidParameterValue", "Amazon.", at("Amazon.x", "String", "x")},
		{"dots", "InvalidParameterValue", "a..b", at("a..b", "String", "x")},
		{"a dot first", "InvalidParameterValue", ".a", at(".a", "String", "x")},
		{"a space", "InvalidParameterValue", "a b", at("a b", "String", "x")},
		{"no name", "InvalidParameterValue", "name", at("", "String", "x")},
		{"type", "InvalidParameterValue", "Number.int", at("a", "Bool", "true")},
		{"no type", "InvalidParameterValue", "String, Number or Binary", at("a", "", "x")},
		{"empty value", "InvalidParameterValue", "no value", at("a", "String", "")},
		{"not a number", "InvalidParameterValue", "is not one", at("a", "Number", "ten")},
		{"text as Binary", "InvalidParameterValue", "no value", at("a", "Binary", "x")},
		{"control characters", "InvalidParameterValue", "Binary", at("a", "String", "\x02")},
		{"system attribute", "InvalidParameterValue", "AWSTraceHeader", map[string]any{"MessageBody": "x", "MessageSystemAttributes": map[string]any{"Foo": map[string]any{"DataType": "String", "StringValue": "x"}}}},
		{"long group", "InvalidParameterValue", "queue.message.key_max_bytes", map[string]any{"MessageBody": "x", "MessageGroupId": strings.Repeat("g", 129)}},
	} {
		c.on("SendMessage", x.in).failed(t, x.what, 400, x.code, x.says)
	}
	for _, in := range []map[string]any{{"MessageBody": strings.Repeat("x", 1024)}, at("n", "Number.float", "-1.5e10"), at("n", "Number", "1e999"), {"MessageBody": "tab\tline\r\n\u0085 \U0001f600"}} {
		if a := c.on("SendMessage", in); a.status != 200 {
			t.Errorf("%.60v: %s", in, a.body)
		}
	}
	c.send(c.request("/", jsonType, target+"SendMessage", []byte("{"))).failed(t, "broken JSON", 400, "InvalidParameterValue", "JSON")
	c.on("SendMessage", map[string]any{"MessageBody": 5}).failed(t, "a number as body", 400, "InvalidParameterValue", "JSON")
	c.send(c.request("/", jsonType, "DynamoDB_20120810.GetItem", []byte("{}"))).failed(t, "another service", 400, "UnsupportedOperation", "SQS API only")
	c.send(c.request("/", jsonType, target+"SendMessage", nil)).failed(t, "no body", 400, "MissingParameter", "QueueUrl")
	c.json("SendMessage", map[string]any{"QueueUrl": "/1/other", "MessageBody": "x"}).failed(t, "another queue", 400, "QueueDoesNotExist", "jobs", "other")
	c.json("GetQueueUrl", map[string]any{"QueueName": "other"}).failed(t, "another name", 400, "QueueDoesNotExist", "jobs")
}

// TestProjectLimit: a project's own message limit counts, above the instance's too.
func TestProjectLimit(t *testing.T) {
	cfg := compattest.On(nil)
	cfg["maxBytes"] = 4 << 20
	r := newRig(t, cfg)
	r.Set(SetMaxBytes.Key, 1024)
	c := r.client("res_q")
	big := map[string]any{"MessageBody": strings.Repeat("x", 1<<20)}
	c.on("SendMessage", big).failed(t, "over the instance's limit", 400, "BatchRequestTooLong", "queue.compat.max_message_bytes")
	r.SetProject(SetMaxBytes.Key, 2<<20)
	c.ok("SendMessage", big)
}

// TestBytesFromTheDataAPI: a message that is not text arrives as base64, valid in JSON and XML.
func TestBytesFromTheDataAPI(t *testing.T) {
	r := newRig(t, nil)
	c := r.client("res_q")
	q, err := r.Queues.Get(r.Ctx, "res_q")
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte{0, 1, 0xff, '<'}
	for range 2 {
		if _, err := q.Backend.Publish(r.Ctx, connect.NewRequest(&queuev1.PublishRequest{Queue: q.StoreName(), Messages: []*queuev1.OutMessage{{Body: raw}}})); err != nil {
			t.Fatal(err)
		}
	}
	want := base64.StdEncoding.EncodeToString(raw)
	if m := c.receive(map[string]any{"MaxNumberOfMessages": 1}); len(m) != 1 || m[0]["Body"] != want || m[0]["MD5OfBody"] != md5hex([]byte(want)) {
		t.Errorf("JSON: %v", m)
	}
	if m := c.xml("/1/jobs", "ReceiveMessage").Result.Messages; len(m) != 1 || m[0].Body != want || m[0].MD5OfBody != md5hex([]byte(want)) {
		t.Errorf("XML: %v", m)
	}
}

func TestPurgeAndUnsupported(t *testing.T) {
	r := newRig(t, nil)
	c := r.client("res_q")
	for i := range 3 {
		c.ok("SendMessage", map[string]any{"MessageBody": fmt.Sprint(i)})
	}
	c.receive(map[string]any{"MaxNumberOfMessages": 1})
	c.on("PurgeQueue", nil).failed(t, "purge off", 403, "AccessDenied", "kild config set queue.compat.allow_purge true")
	if n := c.counts(); n != [3]string{"2", "1", "0"} {
		t.Errorf("a refused purge changed %v", n)
	}
	r.SetProject(SetPurge.Key, true)
	c.ok("PurgeQueue", nil)
	if n := c.counts(); n != [3]string{"0", "0", "0"} {
		t.Errorf("after the purge %v", n)
	}
	for name, says := range map[string]string{"DeleteQueue": "canvas", "SetQueueAttributes": "Settings", "StartMessageMoveTask": "Messages tab", "AddPermission": "keys", "TagQueue": "canvas", "Nope": "Nope"} {
		c.on(name, nil).failed(t, name, 400, "UnsupportedOperation", says)
	}
	c.form("/1/jobs", "DeleteQueue").failed(t, "DeleteQueue in XML", 400, "UnsupportedOperation", "canvas")
	_, _, refused := r.Compat.Traffic("res_q")
	seen := map[string]int64{}
	for _, x := range refused {
		seen[x.Name] = x.Count
	}
	if seen["DeleteQueue"] != 2 || seen["Nope"] != 1 || seen["PurgeQueue"] != 0 {
		t.Errorf("counted %v", seen)
	}
	r.Set(queues.Flag.Key, false)
	c.on("SendMessage", map[string]any{"MessageBody": "x"}).failed(t, "queues turned off", 403, "AccessDenied", "flags.queues")
}

// TestStoreDown: SDKs retry a 503, and it works again when the store does.
func TestStoreDown(t *testing.T) {
	r := newRig(t, nil)
	r.SetProject(queues.SetInstance.Key, compattest.Remote)
	r.Apply(r.env, map[string]*domain.Resource{"res_q": nil, "res_r": compattest.Res(domain.KindQueue, "jobs", compattest.On(nil))})
	c := r.client("res_r")
	c.ok("SendMessage", map[string]any{"MessageBody": "a"})
	r.Down.Store(true)
	for action, in := range map[string]map[string]any{"SendMessage": {"MessageBody": "b"}, "ReceiveMessage": {"WaitTimeSeconds": 5}, "DeleteMessage": {"ReceiptHandle": "1.x"}, "GetQueueAttributes": {"AttributeNames": []string{"All"}},
		"SendMessageBatch": {"Entries": []any{map[string]any{"Id": "a", "MessageBody": "x"}}}} {
		c.on(action, in).failed(t, action+" with the store down", 503, "ServiceUnavailable", "Components page")
	}
	c.form("/1/jobs", "SendMessage", "MessageBody", "x").failed(t, "the same in XML", 503, "ServiceUnavailable")
	r.Down.Store(false)
	if b := bodies(c.receive(nil)); !slices.Equal(b, []string{"a"}) {
		t.Errorf("after it came back: %v", b)
	}
	r.Fail(errors.New("disk I/O error"))
	c.on("ReceiveMessage", nil).failed(t, "the settings cannot be read", 503, "ServiceUnavailable", "Retry")
	r.Fail(nil)
}

func TestRate(t *testing.T) {
	r := newRig(t, nil)
	c := r.client("res_q")
	r.mu.Lock()
	r.allow = func() (time.Duration, int) { return 1500 * time.Millisecond, 500 }
	r.mu.Unlock()
	a := c.on("SendMessage", map[string]any{"MessageBody": "x"})
	a.failed(t, "over the rate", 403, "RequestThrottled", "500", "dataapi.rate")
	if a.head.Get("Retry-After") != "2" {
		t.Errorf("Retry-After %q", a.head.Get("Retry-After"))
	}
}

// TestBodies: a huge body is cut off, and one that does not arrive ends the
// connection, whoever sends it.
func TestBodies(t *testing.T) {
	r := newRig(t, nil)
	r.Set(SetMaxBytes.Key, 1024)
	r.Set(SetReadTimeout.Key, 200)
	c := r.client("res_q")
	huge := bytes.Repeat([]byte("x"), 1<<20)
	c.send(c.request("/", jsonType, target+"SendMessage", huge)).failed(t, "a huge body", 400, "BatchRequestTooLong", "queue.compat.max_message_bytes")

	slow := func(authorized bool) (string, time.Duration) {
		body := []byte(`{"QueueUrl":"/1/jobs","MessageBody":"x"}`)
		q := c.request("/", jsonType, target+"SendMessage", body)
		if !authorized {
			q.Header.Set("Authorization", strings.Replace(q.Header.Get("Authorization"), c.id, "KILDNOBODY", 1))
		}
		conn, err := net.Dial("tcp", strings.TrimPrefix(r.url, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		w := bufio.NewWriter(conn)
		q.Body = nil
		_, _ = fmt.Fprintf(w, "POST / HTTP/1.1\r\nHost: %s\r\nContent-Length: %d\r\n", q.Host, len(body))
		_ = q.Header.Write(w)
		_, _ = w.WriteString("\r\n" + string(body[:5]))
		_ = w.Flush()
		start := time.Now()
		all, err := io.ReadAll(conn)
		if err != nil {
			t.Errorf("the connection should be closed: %v", err)
		}
		return string(all), time.Since(start)
	}
	if got, took := slow(true); !strings.Contains(got, "RequestTimeout") || took > 3*time.Second {
		t.Errorf("a slow body: %s after %s", got, took)
	}
	if got, took := slow(false); !strings.Contains(got, "InvalidClientTokenId") || took > 3*time.Second {
		t.Errorf("a stranger's slow body: %s after %s", got, took)
	}

	// A long poll may take longer than the read timeout.
	r.Set(SetMaxWait.Key, 600)
	start := time.Now()
	if a := c.on("ReceiveMessage", map[string]any{"WaitTimeSeconds": 20}); a.status != 200 || time.Since(start) < 600*time.Millisecond {
		t.Errorf("a long poll: %d after %s", a.status, time.Since(start))
	}
}

// TestActionsAreListed: what the settings page shows is what runs.
func TestActionsAreListed(t *testing.T) {
	list := Actions()
	if len(list) != len(actions) {
		t.Errorf("%d of %d actions listed", len(list), len(actions))
	}
	for _, a := range list {
		if a.Summary == "" || a.Group == "" {
			t.Errorf("%s has no summary or group", a.Name)
		}
	}
}
