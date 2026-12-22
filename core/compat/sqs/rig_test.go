package sqs

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/compat/internal/compattest"
	"github.com/lu2000luk/kild/core/domain"
)

type rig struct {
	*compattest.Rig
	s   *Server
	env string
	url string // the environment's private address

	mu    sync.Mutex
	allow func() (time.Duration, int)
}

// newRig is a running front with the queue "jobs" (res_q); more goes into
// its config, and its connection string is on.
func newRig(t testing.TB, cfg map[string]any) *rig {
	t.Helper()
	r := &rig{Rig: compattest.New(t)}
	r.s = New(Options{Compat: r.Compat, Queues: r.Queues, Config: r.Cfg, Log: slog.New(slog.DiscardHandler), Now: r.Now,
		Allow: func(string, string) (time.Duration, int) {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.allow == nil {
				return 0, 500
			}
			return r.allow()
		},
		Client:   func(q *http.Request) string { return q.Header.Get("X-Test-Client") },
		Endpoint: func() string { return "https://kild.example.com/sqs" },
	})
	r.Serve[domain.KindQueue] = r.s.ServePrivate
	r.Set("queue.builtin.poll", 10)
	r.Start()
	if cfg == nil {
		cfg = compattest.On(nil)
	}
	r.env = r.Env("production", map[string]*domain.Resource{"res_q": compattest.Res(domain.KindQueue, "jobs", cfg)})
	r.url = "http://" + r.Addr(r.env, domain.KindQueue)
	return r
}

func fifo() map[string]any { return compattest.On(map[string]any{"fifo": true}) }

// client calls the front with one key pair.
type client struct {
	r           *rig
	id, secret  string
	url, region string
	change      func(q *http.Request) // after signing
}

func (r *rig) client(res string) *client {
	r.T.Helper()
	k := r.StoredKey(res)
	return &client{r: r, id: k.ID, secret: k.Plain(), url: r.url, region: "us-east-1"}
}

func mac(key []byte, s string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(s))
	return h.Sum(nil)
}

func sum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// sign signs a request as AWS documents Signature Version 4, over the headers
// botocore signs.
// https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_sigv-create-signed-request.html
func sign(q *http.Request, body []byte, id, secret, region string, at time.Time) {
	stamp := at.UTC().Format("20060102T150405Z")
	q.Header.Set("X-Amz-Date", stamp)
	names := []string{"host"}
	for n := range q.Header {
		if low := strings.ToLower(n); low == "content-type" || strings.HasPrefix(low, "x-amz-") {
			names = append(names, low)
		}
	}
	slices.Sort(names)
	var head strings.Builder
	for _, n := range names {
		v := q.Header.Get(n)
		if n == "host" {
			v = q.Host
		}
		head.WriteString(n + ":" + v + "\n")
	}
	path := q.URL.EscapedPath()
	if path == "" {
		path = "/"
	}
	signed, scope := strings.Join(names, ";"), stamp[:8]+"/"+region+"/sqs/aws4_request"
	canonical := strings.Join([]string{q.Method, path, q.URL.RawQuery, head.String(), signed, sum(body)}, "\n")
	key := mac(mac(mac(mac([]byte("AWS4"+secret), stamp[:8]), region), "sqs"), "aws4_request")
	sig := hex.EncodeToString(mac(key, strings.Join([]string{"AWS4-HMAC-SHA256", stamp, scope, sum([]byte(canonical))}, "\n")))
	q.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+id+"/"+scope+", SignedHeaders="+signed+", Signature="+sig)
}

type answer struct {
	status int
	head   http.Header
	body   []byte
}

// request is a signed POST of body.
func (c *client) request(path, contentType, target string, body []byte) *http.Request {
	c.r.T.Helper()
	q, err := http.NewRequestWithContext(c.r.Ctx, http.MethodPost, c.url+path, bytes.NewReader(body))
	if err != nil {
		c.r.T.Fatal(err)
	}
	q.Header.Set("Content-Type", contentType)
	if target != "" {
		q.Header.Set("X-Amz-Target", target)
	}
	sign(q, body, c.id, c.secret, c.region, c.r.Now())
	if c.change != nil {
		c.change(q)
	}
	return q
}

func (c *client) send(q *http.Request) answer {
	c.r.T.Helper()
	res, err := http.DefaultClient.Do(q)
	if err != nil {
		c.r.T.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		c.r.T.Fatal(err)
	}
	return answer{res.StatusCode, res.Header, b}
}

// json calls an action over the JSON protocol, as newer SDKs do.
func (c *client) json(action string, in map[string]any) answer {
	c.r.T.Helper()
	b, _ := json.Marshal(in)
	return c.send(c.request("/", jsonType, target+action, b))
}

// form calls an action over the query protocol, as older SDKs and kombu do.
func (c *client) form(path, action string, kv ...string) answer {
	c.r.T.Helper()
	f := url.Values{"Action": {action}, "Version": {"2012-11-05"}}
	for i := 0; i+1 < len(kv); i += 2 {
		f.Set(kv[i], kv[i+1])
	}
	return c.send(c.request(path, "application/x-www-form-urlencoded; charset=utf-8", "", []byte(f.Encode())))
}

// queue is the queue's URL as the client was told.
func (c *client) queue() string {
	c.r.T.Helper()
	return c.ok("GetQueueUrl", map[string]any{"QueueName": "jobs"})["QueueUrl"].(string)
}

// ok calls an action on the queue that must work.
func (c *client) ok(action string, in map[string]any) map[string]any {
	c.r.T.Helper()
	a := c.on(action, in)
	if a.status != 200 {
		c.r.T.Fatalf("%s: %d %s", action, a.status, a.body)
	}
	return a.map_(c.r.T)
}

// on calls an action with this queue's name in QueueUrl.
func (c *client) on(action string, in map[string]any) answer {
	c.r.T.Helper()
	full := map[string]any{"QueueUrl": c.url + "/123456789012/jobs"}
	for k, v := range in {
		full[k] = v
	}
	return c.json(action, full)
}

func (a answer) map_(t testing.TB) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(a.body, &m); err != nil {
		t.Fatalf("not JSON (%d): %s", a.status, a.body)
	}
	return m
}

// failed checks an error in the shape its protocol has.
func (a answer) failed(t testing.TB, what string, status int, code string, parts ...string) {
	t.Helper()
	query := code
	if c := legacy[code]; c != "" {
		query = c
	}
	who := "Sender"
	if status >= 500 {
		who = "Receiver"
	}
	msg := ""
	if strings.HasPrefix(a.head.Get("Content-Type"), "text/xml") {
		var e struct {
			XMLName xml.Name `xml:"http://queue.amazonaws.com/doc/2012-11-05/ ErrorResponse"`
			Error   struct{ Type, Code, Message string }
			ID      string `xml:"RequestId"`
		}
		if err := xml.Unmarshal(a.body, &e); err != nil {
			t.Errorf("%s: %v in %s", what, err, a.body)
		}
		if a.status != status || e.Error.Code != query || e.Error.Type != who || e.ID == "" {
			t.Errorf("%s: %d %s, want %d %s %s", what, a.status, a.body, status, query, who)
		}
		msg = e.Error.Message
	} else {
		var e struct {
			Type    string `json:"__type"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(a.body, &e); err != nil {
			t.Errorf("%s: %v in %s", what, err, a.body)
		}
		if a.status != status || e.Type != "com.amazonaws.sqs#"+code || a.head.Get("X-Amzn-Query-Error") != query+";"+who || a.head.Get("Content-Type") != jsonType {
			t.Errorf("%s: %d %s (%s), want %d %s", what, a.status, a.body, a.head.Get("X-Amzn-Query-Error"), status, code)
		}
		msg = e.Message
	}
	if a.head.Get("X-Amzn-Requestid") == "" || msg == "" {
		t.Errorf("%s: no request id or no message", what)
	}
	compattest.Has(t, what, msg, parts...)
}

// receive takes up to 10 messages.
func (c *client) receive(more map[string]any) []map[string]any {
	c.r.T.Helper()
	in := map[string]any{"MaxNumberOfMessages": 10}
	for k, v := range more {
		in[k] = v
	}
	var out []map[string]any
	list, _ := c.ok("ReceiveMessage", in)["Messages"].([]any)
	for _, m := range list {
		out = append(out, m.(map[string]any))
	}
	return out
}

func (c *client) one(more map[string]any) map[string]any {
	c.r.T.Helper()
	m := c.receive(more)
	if len(m) != 1 {
		c.r.T.Fatalf("%d messages, want 1: %v", len(m), m)
	}
	return m[0]
}

// counts are the visible, held and delayed messages.
func (c *client) counts() [3]string {
	c.r.T.Helper()
	a := c.ok("GetQueueAttributes", map[string]any{"AttributeNames": []string{"All"}})["Attributes"].(map[string]any)
	return [3]string{a["ApproximateNumberOfMessages"].(string), a["ApproximateNumberOfMessagesNotVisible"].(string), a["ApproximateNumberOfMessagesDelayed"].(string)}
}

func bodies(ms []map[string]any) (out []string) {
	for _, m := range ms {
		out = append(out, m["Body"].(string))
	}
	return out
}

// outside serves clients from outside, as the API's /sqs route does.
func (r *rig) outside() string {
	srv := httptest.NewServer(r.s)
	r.T.Cleanup(srv.Close)
	return srv.URL + "/sqs"
}
