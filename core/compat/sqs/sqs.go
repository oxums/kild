// Package sqs is the SQS front of queues (P3c, D319): the SQS API over a
// queue's queue.v1 contract, so AWS SDKs, the aws CLI and Celery use a Kild
// queue as they use SQS. An access key belongs to one queue, so a request
// reaches that queue whatever account or region it names.
//
// Requests are signed (SigV4, checked by the bucket gateway's own verifier).
// Queues are made and changed on the canvas: actions that would do so here
// say where instead.
package sqs

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/compat"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/queues"
	"github.com/lu2000luk/kild/core/s3gw"
	queuev1 "github.com/lu2000luk/kild/gen/kild/queue/v1"
	"github.com/lu2000luk/kild/plugins/queue/builtin"
)

var (
	group  = config.GroupOf("Connection strings")
	scoped = config.In(config.ScopeInstance, config.ScopeProject)
	ms     = config.UnitOf("ms")
)

// Settings of the SQS front.
var (
	SetMaxWait = config.NewDuration("queue.compat.max_wait", 20*time.Second, ms, config.Range(0, 300_000), group, scoped,
		config.Desc("Longest SQS long poll", "How long one ReceiveMessage may wait for a message (WaitTimeSeconds). Longer waits are cut to this, and to queue.pull.max_wait."))
	SetPurge = config.NewBool("queue.compat.allow_purge", false, group, scoped,
		config.Desc("Allow PurgeQueue", "The SQS action PurgeQueue deletes every waiting and held message of a queue (dead letters stay). Off: it is refused, so a script pointed at the wrong queue cannot empty it."))
	SetSkew = config.NewDuration("queue.compat.max_skew", 15*time.Minute, ms, config.Range(1000, 24*3_600_000), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("SQS clock difference", "Requests signed further from the server's time than this are refused, which limits replaying a captured one. AWS uses 15 minutes."))
	SetMaxBytes = config.NewInt("queue.compat.max_message_bytes", 256<<10, config.UnitOf("bytes"), config.Range(1<<10, 64<<20), group, scoped,
		config.Desc("Largest SQS message", "Most bytes of one message with its attributes, and of all messages of a batch together. A queue's own largest message applies too."))
	SetReadTimeout = config.NewDuration("queue.compat.read_timeout", 30*time.Second, ms, config.Range(100, 600_000), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("SQS request timeout", "A client that takes longer to send its request, or to read the answer, is disconnected."))
	SetIdle = config.NewDuration("queue.compat.idle_timeout", 2*time.Minute, ms, config.Range(1000, 3_600_000), group, config.In(config.ScopeInstance), config.IsAdvanced(), config.NeedsRestart(),
		config.Desc("Idle SQS connection timeout", "A kept-alive connection with no request for this long is closed."))
)

// The SQS API's own limits: clients count on them.
const (
	batchMax      = 10
	attributesMax = 10
	visibilityMax = 12 * 3600 // seconds
	delayMax      = 900       // seconds
	waitMax       = 20        // seconds
	// traceAttr keeps the one system attribute a sender may set. Names that
	// start with AWS. are reserved, so no message attribute can clash.
	traceAttr = "AWS.TraceHeader"
	traceName = "AWSTraceHeader"
)

// Options wire a Server.
type Options struct {
	Compat *compat.Service
	Queues *queues.Service
	Config *config.Resolver
	Log    *slog.Logger
	// Allow spends one request of a key's rate.
	Allow func(key, project string) (wait time.Duration, rate int)
	// Client is the address of a client from outside.
	Client func(r *http.Request) string
	// Endpoint is the public address of the front (https://kild.example.com/sqs).
	Endpoint func() string
	Now      func() time.Time
}

// Server answers the SQS API for every queue.
type Server struct {
	Options
	mu    sync.Mutex
	polls map[*poll]bool
}

// poll is a waiting ReceiveMessage.
type poll struct {
	key    string
	via    compat.Via
	cancel context.CancelCauseFunc
}

// New makes a Server; compat.Service calls ServePrivate for each environment's listener.
func New(o Options) *Server {
	if o.Now == nil {
		o.Now = time.Now
	}
	s := &Server{Options: o, polls: map[*poll]bool{}}
	o.Compat.OnSweep(s.sweep)
	return s
}

// ServePrivate serves an environment's network until ln closes.
func (s *Server) ServePrivate(ln net.Listener, envID string) {
	ctx, cancel := context.WithCancelCause(context.Background())
	h := &http.Server{
		Handler:           http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.serve(w, r, compat.Via{Env: envID}) }),
		ReadHeaderTimeout: SetReadTimeout.Get(s.Config, config.Instance),
		IdleTimeout:       SetIdle.Get(s.Config, config.Instance),
		ErrorLog:          slog.NewLogLogger(s.Log.Handler(), slog.LevelDebug),
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	_ = h.Serve(ln) // until ln closes: the environment has no connection string any more
	cancel(fail("AccessDenied", "this environment has no SQS connection string any more. Turn it on in the queue's Settings, under Connection string, and deploy the change"))
	stop, done := context.WithTimeout(context.Background(), time.Second) // waiting polls answer that
	defer done()
	_ = h.Shutdown(stop)
	_ = h.Close()
}

// ServeHTTP answers clients from outside.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.serve(w, r, compat.Via{}) }

// sweep ends the waiting polls of clients that may not use their queue any more.
func (s *Server) sweep() {
	s.mu.Lock()
	all := make([]*poll, 0, len(s.polls))
	for p := range s.polls {
		all = append(all, p)
	}
	s.mu.Unlock()
	for _, p := range all {
		if _, _, no := s.Compat.Check(context.Background(), p.key, domain.KindQueue, p.via); no != nil && no.Code != "unavailable" {
			p.cancel(refusal(no))
		}
	}
}

func refusal(no *compat.Refusal) *apiError {
	switch no.Code {
	case "key":
		return fail("InvalidClientTokenId", "%s", no.Msg)
	case "unavailable":
		return fail("ServiceUnavailable", "%s", no.Msg)
	}
	return fail("AccessDenied", "%s", no.Msg)
}

// call is one request being answered.
type call struct {
	s      *Server
	r      *http.Request
	via    compat.Via
	res    *compat.Resource
	q      *queues.Queue
	key    string
	region string
	in     *input
}

type action struct {
	run   func(c *call) (*output, error)
	group string
	write bool
	doc   string
}

var actions map[string]action

func init() { // not a literal: ListQueues would refer to itself through the table
	actions = map[string]action{
		"SendMessage":                  {(*call).send, "Messages", true, "One message, with a delay, attributes, a group and a deduplication id"},
		"SendMessageBatch":             {(*call).sendBatch, "Messages", true, "Up to 10 messages"},
		"ReceiveMessage":               {(*call).receive, "Messages", true, "Up to 10 messages, waiting up to 20 seconds"},
		"DeleteMessage":                {(*call).remove, "Messages", true, "A finished message"},
		"DeleteMessageBatch":           {(*call).removeBatch, "Messages", true, "Up to 10 finished messages"},
		"ChangeMessageVisibility":      {(*call).visibility, "Messages", true, "Keep a message longer, or give it back with 0"},
		"ChangeMessageVisibilityBatch": {(*call).visibilityBatch, "Messages", true, "The same for up to 10 messages"},
		"GetQueueUrl":                  {(*call).queueURL, "Queue", false, "The queue's URL by its name"},
		"ListQueues":                   {(*call).listQueues, "Queue", false, "The queue this key belongs to"},
		"GetQueueAttributes":           {(*call).attributes, "Queue", false, "Counts and settings"},
		"PurgeQueue":                   {(*call).purge, "Queue", true, "Only with the setting queue.compat.allow_purge"},
		"CreateQueue":                  {(*call).create, "Queue", false, "Answers the URL when the queue exists; it does not make one"},
	}
}

// Actions lists what the front answers, for the dashboard and the docs.
func Actions() []compat.Supported {
	out := make([]compat.Supported, 0, len(actions))
	for n, a := range actions {
		out = append(out, compat.Supported{Name: n, Summary: a.doc, Group: a.group, Write: a.write})
	}
	slices.SortFunc(out, func(a, b compat.Supported) int {
		return cmp.Or(cmp.Compare(a.Group, b.Group), cmp.Compare(a.Name, b.Name))
	})
	return out
}

func requestID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

type counter struct {
	io.Reader
	n int
}

func (c *counter) Read(b []byte) (int, error) {
	n, err := c.Reader.Read(b)
	c.n += n
	return n, err
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request, via compat.Via) {
	start := s.Now()
	id := requestID()
	w.Header().Set("X-Amzn-Requestid", id)
	client := ""
	if via.Public() {
		client = s.Client(r)
	} else if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		client = host
	}
	via.Client, _ = netip.ParseAddr(client)
	c := &call{s: s, r: r, via: via}
	in := &counter{Reader: r.Body}
	name, isJSON, out, err := c.answer(w, in)
	// net/http reads what is left of a refused body before it answers: not on the
	// answer's time. It clears the write deadline after the answer.
	_ = r.Body.Close()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(SetReadTimeout.Get(s.Config, config.Instance)))
	n, result := 0, compat.ResultOK
	if err != nil {
		e := asError(err)
		if result = compat.ResultError; e.Status == http.StatusForbidden || e.Code == "UnsupportedOperation" || e.Code == "RequestThrottled" {
			result = compat.ResultRefused
		}
		if e.Status == http.StatusInternalServerError {
			s.Log.Warn("sqs front", "action", name, "err", err)
		}
		n = e.write(w, id, isJSON)
	} else {
		w.Header().Set("Content-Type", map[bool]string{true: jsonType, false: "text/xml"}[isJSON])
		n, _ = w.Write(out.encode(name, id, isJSON)) // the client may have left
	}
	if c.res != nil {
		_, known := actions[name]
		s.Compat.Record(compat.Request{Resource: c.res, KeyID: c.key, Op: name, Result: result, Unknown: !known, In: in.n, Out: n, Took: s.Now().Sub(start), Client: client})
	}
}

// answer signs the client in and runs its action.
func (c *call) answer(w http.ResponseWriter, rd io.Reader) (name string, isJSON bool, out *output, err error) {
	s, r := c.s, c.r
	// A slow sender must not hold the connection, signed in or not (net/http
	// reads what is left of a refused body); a long poll may, so the limit ends with the body.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(SetReadTimeout.Get(s.Config, config.Instance)))
	isJSON = r.Header.Get("X-Amz-Target") != "" || strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-amz-json")
	if r.Method != http.MethodPost {
		return "", isJSON, nil, fail("InvalidAction", "SQS requests are POST, not %s. Use an AWS SDK or the aws CLI with this address as the endpoint", r.Method)
	}
	var body []byte
	secret := func(accessKey string) string {
		c.key = accessKey
		return s.Compat.Secret(accessKey)
	}
	read := func() ([]byte, error) {
		ch := config.Instance
		if res, _, _ := s.Compat.Check(r.Context(), c.key, domain.KindQueue, c.via); res != nil {
			ch = res.Chain()
		}
		limit := int64(SetMaxBytes.Get(s.Config, ch))*8 + 64<<10 // JSON and form escapes take up to 6 bytes each
		b, err := io.ReadAll(io.LimitReader(rd, limit+1))
		if err != nil {
			w.Header().Set("Connection", "close")
			return nil, fail("RequestTimeout", "the request's body did not arrive: %v", err)
		}
		_ = rc.SetReadDeadline(time.Time{})
		if int64(len(b)) > limit {
			w.Header().Set("Connection", "close")
			return nil, fail("BatchRequestTooLong", "the request is over %d bytes. Send fewer or smaller messages, or raise queue.compat.max_message_bytes", limit)
		}
		body = b
		return b, nil
	}
	c.key, c.region, err = s3gw.VerifySigV4(r, "sqs", read, s.Now(), SetSkew.Get(s.Config, config.Instance), secret)
	if err != nil {
		return "", isJSON, nil, err
	}
	name, isJSON, c.in, err = parse(r, body)
	res, _, no := s.Compat.Check(r.Context(), c.key, domain.KindQueue, c.via)
	c.res = res
	if no != nil {
		return name, isJSON, nil, refusal(no)
	}
	s.Compat.Used(c.key)
	if err != nil {
		return name, isJSON, nil, err
	}
	a, ok := actions[name]
	if !ok {
		return name, isJSON, nil, unsupported(name)
	}
	if wait, rate := s.Allow(c.key, res.Project); wait > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait/time.Second)+1))
		return name, isJSON, nil, fail("RequestThrottled", "this key is over its %d requests a second (setting dataapi.rate). Send batches, receive up to 10 messages at once, or raise the setting", rate)
	}
	if !queues.Flag.On(s.Config, res.Chain()) {
		return name, isJSON, nil, fail("AccessDenied", "an admin turned queues off (flags.queues). Turn it on: kild config set flags.queues true")
	}
	if c.q, err = s.Queues.Get(r.Context(), res.ID); err != nil {
		return name, isJSON, nil, c.storeError(err)
	}
	if name != "GetQueueUrl" && name != "ListQueues" && name != "CreateQueue" {
		if err := c.named(c.in.QueueURL); err != nil {
			return name, isJSON, nil, err
		}
	}
	out, err = a.run(c)
	return name, isJSON, out, err
}

func unsupported(name string) *apiError {
	where := "Queues are made, changed and deleted on the project's canvas in Kild"
	switch name {
	case "StartMessageMoveTask", "ListMessageMoveTasks", "CancelMessageMoveTask", "ListDeadLetterSourceQueues":
		where = "Dead letters are kept with the queue: retry them on its Messages tab in Kild"
	case "SetQueueAttributes":
		where = "Change the visibility timeout, attempts and delay in the queue's Settings in Kild"
	case "AddPermission", "RemovePermission":
		where = "Make and revoke keys in the queue's Settings in Kild, under Connection string"
	}
	return fail("UnsupportedOperation", "Kild's queues do not run the action %s. %s", name, where)
}

// ---- which queue ----

func (c *call) url() string {
	if c.via.Public() {
		return compat.QueueURL(c.s.Endpoint(), c.res)
	}
	return compat.QueueURL("http://"+c.r.Host, c.res) // the name it was reached by; signed, so it is the client's
}

// is reports whether a client's name means this queue. FIFO clients need the
// .fifo ending, so it is part of a FIFO queue's name, but the name alone works too.
func (c *call) is(name string) bool {
	return name == compat.QueueName(c.res.Name, c.res.Config.FIFO) || name == compat.QueueName(c.res.Name, false)
}

func (c *call) named(u string) error {
	u = strings.TrimSuffix(u, "/")
	at := strings.LastIndexByte(u, '/') + 1
	account, name := strings.TrimSuffix(u[:at], "/"), u[at:]
	if name == "" {
		return fail("MissingParameter", "the request has no QueueUrl. This queue's is %s (variable SQS_QUEUE_URL)", c.url())
	}
	// The account number is this queue's alone: a service deployed before a rename keeps its URL.
	renamed := strings.HasSuffix(account, "/"+compat.Account(c.res.ID)) && (c.res.Config.FIFO || !strings.HasSuffix(name, compat.FIFOSuffix))
	if !renamed && !c.is(name) {
		return c.noQueue(name)
	}
	return nil
}

func (c *call) noQueue(name string) *apiError {
	if name == compat.QueueName(c.res.Name, true) { // a .fifo name, and is said no
		return fail("QueueDoesNotExist", "the queue %s is not a FIFO queue. Turn on FIFO in its Settings in Kild, under Connection string, and deploy the change, or use the name %s", c.res.Name, compat.QueueName(c.res.Name, false))
	}
	return fail("QueueDoesNotExist", "this access key belongs to the queue %s, not to %s. Use the keys of that queue (each queue has its own), or QueueUrl %s", compat.QueueName(c.res.Name, c.res.Config.FIFO), name, c.url())
}

func (c *call) queueURL() (*output, error) {
	if !c.is(c.in.QueueName) {
		return nil, c.noQueue(c.in.QueueName)
	}
	return &output{QueueURL: c.url()}, nil
}

func (c *call) listQueues() (*output, error) {
	if !strings.HasPrefix(compat.QueueName(c.res.Name, c.res.Config.FIFO), c.in.QueueNamePrefix) {
		return &output{}, nil
	}
	return &output{QueueURLs: []string{c.url()}}, nil
}

func (c *call) create() (*output, error) {
	if !c.is(c.in.QueueName) {
		if c.in.QueueName == compat.QueueName(c.res.Name, true) {
			return nil, c.noQueue(c.in.QueueName)
		}
		return nil, fail("UnsupportedOperation", "queues are not made over the SQS API. Add a queue named %s on the project's canvas in Kild and use its keys. This key belongs to %s", c.in.QueueName, c.res.Name)
	}
	return &output{QueueURL: c.url()}, nil
}

// ---- store calls ----

// storeError is a store's error in the SQS API's terms; SDKs retry a 503.
func (c *call) storeError(err error) error {
	if cause := context.Cause(c.r.Context()); cause != nil {
		var e *apiError
		if errors.As(cause, &e) {
			return e
		}
	}
	msg := queues.Message(err)
	switch {
	case errors.Is(err, queues.ErrNotQueue):
		return fail("QueueDoesNotExist", "the queue of this key no longer exists")
	case errors.Is(err, queues.ErrNoStore):
		return fail("ServiceUnavailable", "the queue's store is not running: %s. An admin sees it on the Components page", msg)
	}
	switch connect.CodeOf(err) {
	case connect.CodeInvalidArgument:
		return fail("InvalidParameterValue", "%s", msg)
	case connect.CodeNotFound:
		return fail("ServiceUnavailable", "Kild is still making this queue's storage (%s). Retry in a moment", msg)
	case connect.CodeFailedPrecondition:
		return fail("ReceiptHandleIsInvalid", "%s", msg)
	case connect.CodeResourceExhausted:
		return fail("OverLimit", "%s", msg)
	case connect.CodeUnavailable, connect.CodeDeadlineExceeded, connect.CodeCanceled:
		return fail("ServiceUnavailable", "the queue's store does not answer: %s. An admin sees it on the Components page", msg)
	}
	return fail("InternalFailure", "%s", msg)
}

func asError(err error) *apiError {
	var e *apiError
	if errors.As(err, &e) {
		return e
	}
	var sig *s3gw.SigError
	if errors.As(err, &sig) {
		return fail(sig.Code, "%s", sig.Msg)
	}
	return fail("InternalFailure", "%v", err)
}

func do[Q, T any](c *call, f func(context.Context, *connect.Request[Q]) (*connect.Response[T], error), q *Q) (*T, error) {
	res, err := queues.Call(c.r.Context(), c.s.Queues, c.q, func() (*connect.Response[T], error) { return f(c.r.Context(), connect.NewRequest(q)) })
	if err != nil {
		return nil, c.storeError(err)
	}
	return res.Msg, nil
}

// ---- sending ----

// validText is the characters SQS (and XML) allow.
func validText(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r < 0x20 && r != '\t' && r != '\n' && r != '\r' || r == 0xFFFE || r == 0xFFFF {
			return false
		}
	}
	return true
}

func attributeName(n string) bool {
	low := strings.ToLower(n)
	if n == "" || len(n) > 256 || strings.HasPrefix(low, "aws.") || strings.HasPrefix(low, "amazon.") || n[0] == '.' || n[len(n)-1] == '.' || strings.Contains(n, "..") {
		return false
	}
	return strings.IndexFunc(n, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && !strings.ContainsRune("-_.", r)
	}) < 0
}

func (a attribute) check(name string) error {
	base, _, _ := strings.Cut(a.DataType, ".")
	switch {
	case !attributeName(name):
		return fail("InvalidParameterValue", "message attribute name %q: use letters, digits, - _ and . (256 at most), not starting with AWS. or Amazon.", name)
	case base != "String" && base != "Number" && base != "Binary" || len(a.DataType) > 256:
		return fail("InvalidParameterValue", "message attribute %s has the type %q: use String, Number or Binary (a label may follow, like Number.int)", name, a.DataType)
	case base == "Binary" && len(a.BinaryValue) == 0, base != "Binary" && (a.StringValue == nil || *a.StringValue == ""):
		return fail("InvalidParameterValue", "message attribute %s has no value for its type %s", name, a.DataType)
	case base == "Binary":
		return nil
	case !validText(*a.StringValue):
		return fail("InvalidParameterValue", "message attribute %s holds characters SQS does not allow; send it as Binary", name)
	}
	if base == "Number" {
		if _, err := strconv.ParseFloat(*a.StringValue, 64); err != nil && !errors.Is(err, strconv.ErrRange) {
			return fail("InvalidParameterValue", "message attribute %s is a Number, but %q is not one", name, *a.StringValue)
		}
	}
	return nil
}

func (a attribute) value() *queuev1.Attribute {
	if a.StringValue != nil && !strings.HasPrefix(a.DataType, "Binary") {
		return &queuev1.Attribute{Type: a.DataType, Value: []byte(*a.StringValue)}
	}
	return &queuev1.Attribute{Type: a.DataType, Value: a.BinaryValue}
}

// maxBytes is the largest message this queue takes and the setting that says so.
func (c *call) maxBytes() (int, string) {
	limit, set := SetMaxBytes.Get(c.s.Config, c.res.Chain()), SetMaxBytes.Key
	if own := c.s.Queues.Settings(c.res.Project, c.res.Env, c.q.Config).MaxBodyBytes; own < uint64(limit) { //nolint:gosec // positive
		return int(own), "the queue's largest message, in its Settings" //nolint:gosec // smaller than an int
	}
	return limit, set
}

// message checks one message to send.
func (c *call) message(e *entry) (*queuev1.OutMessage, error) {
	if e.MessageBody == nil || *e.MessageBody == "" {
		return nil, fail("MissingParameter", "the message has no MessageBody")
	}
	body := *e.MessageBody
	if !validText(body) {
		return nil, fail("InvalidMessageContents", "the message holds characters SQS does not allow (control characters or broken UTF-8). Send binary data as base64, or as a Binary attribute")
	}
	m := &queuev1.OutMessage{Body: []byte(body), ContentType: "text/plain; charset=utf-8", DedupId: e.MessageDeduplicationID, Group: e.MessageGroupID}
	if json.Valid(m.Body) {
		m.ContentType = "application/json"
	}
	if e.DelaySeconds != nil {
		if *e.DelaySeconds < 0 || *e.DelaySeconds > delayMax {
			return nil, fail("InvalidParameterValue", "DelaySeconds is %d: use 0 to %d", *e.DelaySeconds, delayMax)
		}
		if m.DelayMs = int64(*e.DelaySeconds) * 1000; m.DelayMs == 0 {
			m.DelayMs = -1 // an explicit 0: not the queue's default
		}
	}
	if len(e.MessageAttributes) > attributesMax {
		return nil, fail("InvalidParameterValue", "the message has %d attributes; SQS allows %d", len(e.MessageAttributes), attributesMax)
	}
	size := len(m.Body)
	for name, a := range e.MessageAttributes {
		if err := a.check(name); err != nil {
			return nil, err
		}
		if m.Attributes == nil {
			m.Attributes = map[string]*queuev1.Attribute{}
		}
		v := a.value()
		m.Attributes[name] = v
		size += len(name) + len(v.Type) + len(v.Value)
	}
	if limit, set := c.maxBytes(); size > limit {
		return nil, fail("InvalidParameterValue", "the message is %d bytes with its attributes, over the limit of %d bytes (%s). Put large payloads in a bucket and send their key", size, limit, set)
	}
	if limit := builtin.SetFieldMax.Get(c.s.Config, config.Instance); len(m.Group) > limit || len(m.DedupId) > limit {
		return nil, fail("InvalidParameterValue", "MessageGroupId and MessageDeduplicationId may be %d bytes long (queue.message.key_max_bytes)", limit)
	}
	for name, a := range e.MessageSystemAttributes {
		if name != traceName || a.StringValue == nil || a.DataType != "String" {
			return nil, fail("InvalidParameterValue", "message system attribute %s: the only one SQS takes is %s, a String", name, traceName)
		}
		if m.Attributes == nil {
			m.Attributes = map[string]*queuev1.Attribute{}
		}
		m.Attributes[traceAttr] = a.value()
	}
	if !c.res.Config.FIFO {
		if m.DedupId != "" {
			return nil, fail("InvalidParameterValue", "MessageDeduplicationId only works on a FIFO queue. Turn on FIFO in the queue's Settings under Connection string, or leave it out")
		}
		m.Group = "" // a standard SQS queue takes a group and does not order by it
		return m, nil
	}
	if m.Group == "" {
		return nil, fail("MissingParameter", "a FIFO queue needs a MessageGroupId: messages of one group are delivered in order. Use one fixed id when all of them belong in order")
	}
	if m.DedupId == "" {
		h := sha256.Sum256(m.Body)
		m.DedupId = hex.EncodeToString(h[:])
	}
	return m, nil
}

func (c *call) publish(entries []*entry, msgs []*queuev1.OutMessage) ([]*sent, error) {
	res, err := do(c, c.q.Backend.Publish, &queuev1.PublishRequest{Queue: c.q.StoreName(), Messages: msgs})
	if err != nil {
		return nil, err
	}
	if len(res.Ids) != len(msgs) {
		return nil, fail("InternalFailure", "the store answered %d ids for %d messages", len(res.Ids), len(msgs))
	}
	out := make([]*sent, len(msgs))
	for i, e := range entries {
		out[i] = &sent{ID: e.ID, MessageID: res.Ids[i], MD5OfMessageBody: md5hex(msgs[i].Body), MD5OfMessageAttributes: md5Attributes(e.MessageAttributes), MD5OfMessageSystemAttributes: md5Attributes(e.MessageSystemAttributes)}
	}
	return out, nil
}

func (c *call) send() (*output, error) {
	m, err := c.message(&c.in.entry)
	if err != nil {
		return nil, err
	}
	res, err := c.publish([]*entry{&c.in.entry}, []*queuev1.OutMessage{m})
	if err != nil {
		return nil, err
	}
	return &output{sent: res[0]}, nil
}

// entries checks a batch's shape.
func (c *call) entries() error {
	n := len(c.in.Entries)
	if n == 0 {
		return fail("EmptyBatchRequest", "the batch has no entries: send 1 to %d", batchMax)
	}
	if n > batchMax {
		return fail("TooManyEntriesInBatchRequest", "the batch has %d entries; SQS allows %d. Split it", n, batchMax)
	}
	seen := map[string]bool{}
	for _, e := range c.in.Entries {
		if e.ID == "" || len(e.ID) > 80 || !attributeName(e.ID) || strings.Contains(e.ID, ".") {
			return fail("InvalidBatchEntryId", "entry id %q: use letters, digits, - and _ (80 at most)", e.ID)
		}
		if seen[e.ID] {
			return fail("BatchEntryIdsNotDistinct", "two entries have the id %s: give each its own", e.ID)
		}
		seen[e.ID] = true
	}
	return nil
}

func (c *call) sendBatch() (*output, error) {
	if err := c.entries(); err != nil {
		return nil, err
	}
	b := &batch{of: "SendMessageBatch"}
	var good []*entry
	var msgs []*queuev1.OutMessage
	size := 0
	for i := range c.in.Entries {
		e := &c.in.Entries[i]
		m, err := c.message(e)
		if err != nil {
			b.bad(e.ID, err)
			continue
		}
		size += len(m.Body)
		for name, a := range m.Attributes {
			size += len(name) + len(a.Type) + len(a.Value)
		}
		good, msgs = append(good, e), append(msgs, m)
	}
	if limit := SetMaxBytes.Get(c.s.Config, c.res.Chain()); size > limit {
		return nil, fail("BatchRequestTooLong", "the messages of this batch are %d bytes together, over the limit of %d (queue.compat.max_message_bytes). Send fewer at once", size, limit)
	}
	if len(msgs) > 0 {
		res, err := c.publish(good, msgs) // stored all together, in order
		if err != nil {
			return nil, err
		}
		for _, r := range res {
			b.Successful = append(b.Successful, r)
		}
	}
	return &output{batch: b}, nil
}

// ---- receiving ----

func seconds(name string, v *int, def, limit int) (int, error) {
	if v == nil {
		return def, nil
	}
	if *v < 0 || *v > limit {
		return 0, fail("InvalidParameterValue", "%s is %d: use 0 to %d seconds", name, *v, limit)
	}
	return *v, nil
}

func (c *call) receive() (*output, error) {
	in := c.in
	n := 1
	if in.MaxNumberOfMessages != nil {
		if n = *in.MaxNumberOfMessages; n < 1 || n > batchMax {
			return nil, fail("InvalidParameterValue", "MaxNumberOfMessages is %d: use 1 to %d", n, batchMax)
		}
	}
	vis, err := seconds("VisibilityTimeout", in.VisibilityTimeout, -1, visibilityMax)
	if err != nil {
		return nil, err
	}
	ws, err := seconds("WaitTimeSeconds", in.WaitTimeSeconds, 0, waitMax)
	if err != nil {
		return nil, err
	}
	ch := c.res.Chain()
	wait := min(time.Duration(ws)*time.Second, SetMaxWait.Get(c.s.Config, ch), queues.SetMaxWait.Get(c.s.Config, ch))
	if wait > 0 {
		release, ok := c.s.Queues.Waiter()
		if !ok {
			return nil, fail("OverLimit", "this server already holds %d waiting receives (queue.pull.max_waiters). Retry in a second, or raise the setting", queues.SetMaxWaiters.Get(c.s.Config, config.Instance))
		}
		defer release()
		ctx, cancel := context.WithCancelCause(c.r.Context())
		defer cancel(nil)
		c.r = c.r.WithContext(ctx)
		p := &poll{key: c.key, via: c.via, cancel: cancel}
		c.s.mu.Lock()
		c.s.polls[p] = true
		c.s.mu.Unlock()
		defer func() {
			c.s.mu.Lock()
			delete(c.s.polls, p)
			c.s.mu.Unlock()
		}()
	}
	req := &queuev1.PullRequest{Queue: c.q.StoreName(), Max: uint32(n), WaitMs: uint32(wait.Milliseconds())} //nolint:gosec // bounded above
	switch {
	case vis == 0:
		req.VisibilityMs = 1 // 0 means the queue's own in the contract; SQS means visible again at once
	case vis > 0:
		req.VisibilityMs = uint32(vis) * 1000 //nolint:gosec // bounded above
	}
	client := c.via.Client.String()
	if ua := c.r.UserAgent(); ua != "" {
		client += " · " + ua[:min(len(ua), 80)]
	}
	defer c.s.Queues.Seen(c.q.ID, client, wait > 0)()
	res, err := do(c, c.q.Backend.Pull, req)
	if err != nil {
		return nil, err
	}
	out := &output{}
	for _, m := range res.Messages {
		out.Messages = append(out.Messages, c.received(m))
	}
	return out, nil
}

func (c *call) received(m *queuev1.Message) message {
	body := string(m.Body)
	if !validText(body) { // sent as bytes through the data API
		body = base64.StdEncoding.EncodeToString(m.Body)
	}
	out := message{MessageID: m.Id, ReceiptHandle: m.Receipt, Body: body, MD5OfBody: md5hex([]byte(body))}
	have := names{
		"SenderId":                         compat.Account(c.res.ID),
		"SentTimestamp":                    strconv.FormatInt(m.CreatedAtMs, 10),
		"ApproximateReceiveCount":          strconv.FormatUint(uint64(m.Attempts), 10),
		"ApproximateFirstReceiveTimestamp": strconv.FormatInt(m.FirstReceivedAtMs, 10),
	}
	if m.Group != "" {
		have["MessageGroupId"] = m.Group
	}
	if c.res.Config.FIFO {
		have["SequenceNumber"] = fmt.Sprintf("%020d", m.Seq)
		if m.DedupId != "" {
			have["MessageDeduplicationId"] = m.DedupId
		}
	}
	if t := m.Attributes[traceAttr]; t != nil {
		have[traceName] = string(t.Value)
	}
	want := append(slices.Clone(c.in.AttributeNames), c.in.MessageSystemAttributeNames...)
	for k, v := range have {
		if slices.Contains(want, "All") || slices.Contains(want, k) {
			if out.Attributes == nil {
				out.Attributes = names{}
			}
			out.Attributes[k] = v
		}
	}
	for k, v := range m.Attributes {
		if k == traceAttr || !slices.ContainsFunc(c.in.MessageAttributeNames, func(w string) bool {
			p, prefix := strings.CutSuffix(w, ".*")
			return w == "All" || w == k || prefix && strings.HasPrefix(k, p)
		}) {
			continue
		}
		a := attribute{DataType: v.Type}
		if strings.HasPrefix(v.Type, "Binary") {
			a.BinaryValue = v.Value
		} else {
			s := string(v.Value)
			a.StringValue = &s
		}
		if out.MessageAttributes == nil {
			out.MessageAttributes = attrs{}
		}
		out.MessageAttributes[k] = a
	}
	out.MD5OfMessageAttributes = md5Attributes(out.MessageAttributes)
	return out
}

func noHandle() *apiError {
	return fail("MissingParameter", "the request has no ReceiptHandle: send the one ReceiveMessage returned with the message")
}

func (c *call) remove() (*output, error) {
	if c.in.ReceiptHandle == "" {
		return nil, noHandle()
	}
	return &output{}, c.ack(c.in.ReceiptHandle)
}

// ack deletes messages. A receipt of an earlier delivery succeeds without
// deleting, as in SQS: another consumer has the message.
func (c *call) ack(receipts ...string) error {
	_, err := do(c, c.q.Backend.Ack, &queuev1.AckRequest{Queue: c.q.StoreName(), Receipts: receipts})
	return handleError(err)
}

// handleError names a receipt the store cannot read as SQS does.
func handleError(err error) error {
	var e *apiError
	if errors.As(err, &e) && e.Code == "InvalidParameterValue" {
		return fail("ReceiptHandleIsInvalid", "%s", e.Msg)
	}
	return err
}

func (c *call) removeBatch() (*output, error) {
	if err := c.entries(); err != nil {
		return nil, err
	}
	b := &batch{of: "DeleteMessageBatch"}
	var good []entry
	var receipts []string
	for _, e := range c.in.Entries {
		if e.ReceiptHandle == "" {
			b.bad(e.ID, noHandle())
			continue
		}
		good, receipts = append(good, e), append(receipts, e.ReceiptHandle)
	}
	if len(good) == 0 {
		return &output{batch: b}, nil
	}
	err := c.ack(receipts...)
	if err != nil && asError(err).Code != "ReceiptHandleIsInvalid" {
		return nil, err
	}
	for _, e := range good {
		if err != nil { // one receipt is no receipt, and the store refused all of them: one by one
			if err := c.ack(e.ReceiptHandle); err != nil {
				b.bad(e.ID, err)
				continue
			}
		}
		b.Successful = append(b.Successful, done{e.ID})
	}
	return &output{batch: b}, nil
}

func (c *call) change(e *entry) error {
	if e.ReceiptHandle == "" {
		return noHandle()
	}
	if e.VisibilityTimeout == nil {
		return fail("MissingParameter", "the request has no VisibilityTimeout (seconds)")
	}
	vis, err := seconds("VisibilityTimeout", e.VisibilityTimeout, 0, visibilityMax)
	if err != nil {
		return err
	}
	if vis > 0 {
		_, err = do(c, c.q.Backend.Extend, &queuev1.ExtendRequest{Queue: c.q.StoreName(), Receipt: e.ReceiptHandle, VisibilityMs: uint32(vis) * 1000}) //nolint:gosec // bounded above
		return handleError(err)
	}
	res, err := do(c, c.q.Backend.Nack, &queuev1.NackRequest{Queue: c.q.StoreName(), Receipt: e.ReceiptHandle, DelayMs: 0, Error: "given back by the consumer (visibility timeout 0)"})
	if err == nil && res.Gone {
		return fail("ReceiptHandleIsInvalid", "the message is not held any more: it was deleted, or its visibility timeout ran out")
	}
	return handleError(err)
}

func (c *call) visibility() (*output, error) { return &output{}, c.change(&c.in.entry) }

func (c *call) visibilityBatch() (*output, error) {
	if err := c.entries(); err != nil {
		return nil, err
	}
	b := &batch{of: "ChangeMessageVisibilityBatch"}
	// shortcut: one store call per entry (10 at most), a batch Extend in queue.v1 when this shows up in traces
	for i := range c.in.Entries {
		if err := c.change(&c.in.Entries[i]); err != nil {
			b.bad(c.in.Entries[i].ID, err)
		} else {
			b.Successful = append(b.Successful, done{c.in.Entries[i].ID})
		}
	}
	return &output{batch: b}, nil
}

// ---- the queue itself ----

// queueAttributes are the names GetQueueAttributes takes; Kild leaves out
// those it has nothing to say about.
var queueAttributes = []string{"All", "Policy", "VisibilityTimeout", "MaximumMessageSize", "MessageRetentionPeriod", "ApproximateNumberOfMessages", "ApproximateNumberOfMessagesNotVisible",
	"CreatedTimestamp", "LastModifiedTimestamp", "QueueArn", "ApproximateNumberOfMessagesDelayed", "DelaySeconds", "ReceiveMessageWaitTimeSeconds", "RedrivePolicy", "FifoQueue",
	"ContentBasedDeduplication", "KmsMasterKeyId", "KmsDataKeyReusePeriodSeconds", "DeduplicationScope", "FifoThroughputLimit", "RedriveAllowPolicy", "SqsManagedSseEnabled"}

func (c *call) attributes() (*output, error) {
	want := c.in.AttributeNames
	for _, n := range want {
		if !slices.Contains(queueAttributes, n) {
			return nil, fail("InvalidAttributeName", "%q is not a queue attribute. Ask for All, or for names like ApproximateNumberOfMessages", n)
		}
	}
	if len(want) == 0 {
		return &output{}, nil
	}
	st, err := do(c, c.q.Backend.Stats, &queuev1.StatsRequest{Queue: c.q.StoreName()})
	if err != nil {
		return nil, err
	}
	num := func(n uint64) string { return strconv.FormatUint(n, 10) }
	set := c.s.Queues.Settings(c.res.Project, c.res.Env, c.q.Config)
	arn := compat.QueueARN(c.region, c.res)
	redrive, _ := json.Marshal(map[string]any{"deadLetterTargetArn": arn, "maxReceiveCount": set.MaxAttempts}) // dead letters stay with the queue
	// A message whose visibility timeout ran out is visible again, though the
	// store counts it as held until somebody receives it (Due has it): an
	// autoscaler at zero consumers must see it.
	visible := st.Ready - min(st.Delayed, st.Ready)
	expired := min(st.Due-min(visible, st.Due), st.Inflight)
	maxBytes, _ := c.maxBytes()
	have := names{
		"QueueArn":                              arn,
		"ApproximateNumberOfMessages":           num(visible + expired),
		"ApproximateNumberOfMessagesNotVisible": num(st.Inflight - expired),
		"ApproximateNumberOfMessagesDelayed":    num(st.Delayed),
		"VisibilityTimeout":                     num(uint64((set.VisibilityMs + 999) / 1000)),
		"DelaySeconds":                          num(uint64(set.DelayMs / 1000)),
		"MaximumMessageSize":                    strconv.Itoa(maxBytes),
		"ReceiveMessageWaitTimeSeconds":         "0",
		"RedrivePolicy":                         string(redrive),
	}
	if c.res.Config.FIFO {
		have["FifoQueue"], have["ContentBasedDeduplication"] = "true", "true"
	}
	out := &output{Attributes: names{}}
	for k, v := range have {
		if slices.Contains(want, "All") || slices.Contains(want, k) {
			out.Attributes[k] = v
		}
	}
	return out, nil
}

func (c *call) purge() (*output, error) {
	if !SetPurge.Get(c.s.Config, c.res.Chain()) {
		return nil, fail("AccessDenied", "PurgeQueue is turned off (setting queue.compat.allow_purge). Purge the queue in Kild, on its Messages tab, or turn the setting on: kild config set queue.compat.allow_purge true")
	}
	for _, st := range []queuev1.State{queuev1.State_STATE_READY, queuev1.State_STATE_INFLIGHT} {
		if _, err := do(c, c.q.Backend.Purge, &queuev1.PurgeRequest{Queue: c.q.StoreName(), State: st}); err != nil {
			return nil, err
		}
	}
	return &output{}, nil
}
