package sqs

import (
	"encoding/base64"
	"encoding/xml"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/compat"
	"github.com/lu2000luk/kild/core/compat/internal/compattest"
	"github.com/lu2000luk/kild/core/domain"
)

// The wire fixtures here follow, for the JSON protocol,
// https://docs.aws.amazon.com/AWSSimpleQueueService/latest/SQSDeveloperGuide/sqs-making-api-requests-json.html
// for the query protocol
// https://docs.aws.amazon.com/AWSSimpleQueueService/latest/SQSDeveloperGuide/sqs-making-api-requests-xml.html
// for the names, types and flattened lists of both, botocore's model
// https://github.com/boto/botocore/blob/develop/botocore/data/sqs/2012-11-05/service-2.json
// and for what Celery sends
// https://github.com/celery/kombu/blob/main/kombu/transport/SQS/__init__.py

func text(typ, v string) attribute { return attribute{DataType: typ, StringValue: &v} }
func blob(typ, v string) attribute { return attribute{DataType: typ, BinaryValue: []byte(v)} }

// TestMD5Attributes: SDKs check these sums and raise when they differ. The
// values are from AWS's API reference (SendMessageBatch) and moto's tests
// (https://github.com/getmoto/moto/blob/master/tests/test_sqs/test_sqs.py),
// computed again by hand from AWS's description of the algorithm.
func TestMD5Attributes(t *testing.T) {
	for want, m := range map[string]map[string]attribute{
		"":                                 nil,
		"235c5c510d26fb653d073faed50ae77c": {"timestamp": text("Number", "1493147359900")},
		"994258b45346a2cc3f9cbb611aa7af30": {"timestamp": text("Number", "1493147359901")},
		"2e2e4876d8e0bd6b8c2c8f556831c349": {"timestamp": text("Number.java.lang.Long", "1493147359900")},
		"cfa7c73063c6e2dbf9be34232a1978cf": {"timestamp": text("Number.java.lang.Long", "1493147359901")},
		"8ef4d60dbc8efda9f260e1dfd09d29f3": {"my_attribute_name_1": text("String", "my_attribute_value_1")},
		"ba056227cfd9533dba1f72ad9816d233": {"test_attribute_name_1": text("String", "test_attribute_value_1")},
		"9e05cca738e70ff6c6041e82d5e77ef1": {"somevalue": text("String.custom", "somevalue")},
		"049075255ebc53fb95f7f9f3cedf3c50": {"id": text("String", "453ae55e-f03b-21a6-a4b1-70c2e2e8fe71"), "mybin": blob("Binary", "kekchebukek"),
			"timestamp": text("Number.java.lang.Long", "1603134247654"), "contentType": text("String", "application/json")},
	} {
		if got := md5Attributes(m); got != want {
			t.Errorf("%v: %s, want %s", m, got, want)
		}
	}
}

// TestJSONRoundTrip sends and receives as AWS's JSON examples do.
func TestJSONRoundTrip(t *testing.T) {
	r := newRig(t, nil)
	c := r.client("res_q")
	a := c.on("SendMessage", map[string]any{"MessageBody": "This is a test message", "MessageAttributes": map[string]any{
		"my_attribute_name_1": map[string]any{"StringValue": "my_attribute_value_1", "DataType": "String"},
		"bin":                 map[string]any{"BinaryValue": base64.StdEncoding.EncodeToString([]byte{0, 1, 255}), "DataType": "Binary.png"},
	}, "MessageSystemAttributes": map[string]any{"AWSTraceHeader": map[string]any{"StringValue": "Root=1-5", "DataType": "String"}}})
	if a.status != 200 || a.head.Get("Content-Type") != "application/x-amz-json-1.0" || len(a.head.Get("X-Amzn-Requestid")) != 36 {
		t.Fatalf("%d %v %s", a.status, a.head, a.body)
	}
	attributes := map[string]attribute{"my_attribute_name_1": text("String", "my_attribute_value_1"), "bin": blob("Binary.png", "\x00\x01\xff")}
	sent := a.map_(t)
	id, _ := sent["MessageId"].(string)
	want := map[string]any{"MessageId": id, "MD5OfMessageBody": "fafb00f5732ab283681e124bf8747ed1", "MD5OfMessageAttributes": md5Attributes(attributes),
		"MD5OfMessageSystemAttributes": md5Attributes(map[string]attribute{"AWSTraceHeader": text("String", "Root=1-5")})}
	if id == "" || !reflect.DeepEqual(sent, want) {
		t.Errorf("sent %v, want %v", sent, want)
	}

	m := c.one(map[string]any{"AttributeNames": []string{"All"}, "MessageAttributeNames": []string{"All"}})
	if m["MessageId"] != id || m["Body"] != "This is a test message" || m["MD5OfBody"] != "fafb00f5732ab283681e124bf8747ed1" || m["MD5OfMessageAttributes"] != md5Attributes(attributes) || m["ReceiptHandle"] == "" {
		t.Errorf("received %v", m)
	}
	if got, want := m["MessageAttributes"], map[string]any{"my_attribute_name_1": map[string]any{"StringValue": "my_attribute_value_1", "DataType": "String"}, "bin": map[string]any{"BinaryValue": "AAH/", "DataType": "Binary.png"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("attributes %v, want %v", got, want)
	}
	sys := m["Attributes"].(map[string]any)
	if sys["ApproximateReceiveCount"] != "1" || sys["SenderId"] != compat.Account("res_q") || sys["AWSTraceHeader"] != "Root=1-5" || len(sys["SentTimestamp"].(string)) != 13 || len(sys["ApproximateFirstReceiveTimestamp"].(string)) != 13 {
		t.Errorf("system attributes %v", sys)
	}
	if a := c.on("DeleteMessage", map[string]any{"ReceiptHandle": m["ReceiptHandle"]}); a.status != 200 {
		t.Errorf("delete: %d %s", a.status, a.body)
	}
	if got := c.ok("ReceiveMessage", nil); len(got) != 0 { // SDKs read a missing list as empty
		t.Errorf("an empty queue: %v", got)
	}
}

// TestAttributeFilters: names, prefixes and nothing asked for; the checksum
// covers what is sent back (SDKs compute it over that).
func TestAttributeFilters(t *testing.T) {
	cfg := compattest.On(nil)
	cfg["maxAttempts"] = 100
	r := newRig(t, cfg)
	c := r.client("res_q")
	all := map[string]any{}
	for _, n := range []string{"foo.one", "foo.two", "bar"} {
		all[n] = map[string]any{"StringValue": n, "DataType": "String"}
	}
	c.ok("SendMessage", map[string]any{"MessageBody": "x", "MessageAttributes": all})
	for _, x := range []struct{ ask, want []string }{{nil, nil}, {[]string{"bar"}, []string{"bar"}}, {[]string{"foo.*"}, []string{"foo.one", "foo.two"}}, {[]string{".*"}, []string{"bar", "foo.one", "foo.two"}}, {[]string{"nope"}, nil}} {
		m := c.one(map[string]any{"MessageAttributeNames": x.ask, "VisibilityTimeout": 0})
		r.Advance(10 * time.Millisecond) // visible again
		var got []string
		sum := map[string]attribute{}
		list, _ := m["MessageAttributes"].(map[string]any)
		for n := range list {
			got, sum[n] = append(got, n), text("String", n)
		}
		slices.Sort(got)
		md5, _ := m["MD5OfMessageAttributes"].(string)
		if !slices.Equal(got, x.want) || md5 != md5Attributes(sum) || m["Attributes"] != nil {
			t.Errorf("asked %v: %v with sum %q", x.ask, got, md5)
		}
	}
	m := c.one(map[string]any{"MessageSystemAttributeNames": []string{"ApproximateReceiveCount"}})
	if !reflect.DeepEqual(m["Attributes"], map[string]any{"ApproximateReceiveCount": "6"}) {
		t.Errorf("one system attribute: %v", m["Attributes"])
	}
}

type xmlAttribute struct {
	Name  string
	Value struct{ StringValue, BinaryValue, DataType string }
}

type xmlEntry struct {
	ID          string `xml:"Id"`
	MessageID   string `xml:"MessageId"`
	Code        string
	SenderFault string
	MD5         string `xml:"MD5OfMessageBody"`
	MD5A        string `xml:"MD5OfMessageAttributes"`
}

// xmlResult reads any action's answer the way botocore's query parser does:
// <ActionResponse><ActionResult>…</ActionResult><ResponseMetadata>.
type xmlResult struct {
	XMLName xml.Name
	Result  struct {
		XMLName    xml.Name
		QueueURLs  []string `xml:"QueueUrl"`
		MessageID  string   `xml:"MessageId"`
		MD5        string   `xml:"MD5OfMessageBody"`
		MD5A       string   `xml:"MD5OfMessageAttributes"`
		Attributes []struct {
			Name, Value string
		} `xml:"Attribute"`
		Messages []struct {
			MessageID     string `xml:"MessageId"`
			ReceiptHandle string
			Body          string
			MD5OfBody     string
			Attributes    []struct{ Name, Value string } `xml:"Attribute"`
			Message       []xmlAttribute                 `xml:"MessageAttribute"`
		} `xml:"Message"`
		Sent    []xmlEntry `xml:"SendMessageBatchResultEntry"`
		Deleted []xmlEntry `xml:"DeleteMessageBatchResultEntry"`
		Changed []xmlEntry `xml:"ChangeMessageVisibilityBatchResultEntry"`
		Failed  []xmlEntry `xml:"BatchResultErrorEntry"`
	} `xml:",any"`
	RequestID string `xml:"ResponseMetadata>RequestId"`
}

func (c *client) xml(path, action string, kv ...string) xmlResult {
	c.r.T.Helper()
	a := c.form(path, action, kv...)
	var out xmlResult
	if err := xml.Unmarshal(a.body, &out); err != nil || a.status != 200 || a.head.Get("Content-Type") != "text/xml" {
		c.r.T.Fatalf("%s: %d %v %s", action, a.status, err, a.body)
	}
	if out.XMLName.Local != action+"Response" || out.XMLName.Space != xmlSpace || out.Result.XMLName.Local != action+"Result" || out.RequestID == "" {
		c.r.T.Errorf("%s: %s", action, a.body)
	}
	return out
}

// TestQueryRoundTrip is the first half of case 18: the form protocol, posted
// to the queue's own URL, as AWS's examples and older SDKs do.
func TestQueryRoundTrip(t *testing.T) {
	r := newRig(t, nil)
	c := r.client("res_q")
	path := "/" + compat.Account("res_q") + "/jobs/"
	body := "<b>Hi</b> & \"bye\" \t é\n"
	sent := c.xml(path, "SendMessage", "MessageBody", body, "DelaySeconds", "0",
		"MessageAttribute.1.Name", "my_attribute_name_1", "MessageAttribute.1.Value.StringValue", "my_attribute_value_1", "MessageAttribute.1.Value.DataType", "String").Result
	if sent.MessageID == "" || sent.MD5 != md5hex([]byte(body)) || sent.MD5A != "8ef4d60dbc8efda9f260e1dfd09d29f3" {
		t.Errorf("sent %+v", sent)
	}
	c.xml(path, "SendMessage", "MessageBody", "2", "MessageAttribute.1.Name", "b", "MessageAttribute.1.Value.BinaryValue", "AAH/", "MessageAttribute.1.Value.DataType", "Binary")
	got := c.xml(path, "ReceiveMessage", "MaxNumberOfMessages", "10", "VisibilityTimeout", "30", "AttributeName.1", "All", "MessageAttributeName.1", "All").Result.Messages
	if len(got) != 2 || got[0].Body != body || got[0].MD5OfBody != sent.MD5 || got[0].MessageID != sent.MessageID || len(got[0].Attributes) != 4 {
		t.Fatalf("received %+v", got)
	}
	if a := got[0].Message; len(a) != 1 || a[0].Name != "my_attribute_name_1" || a[0].Value.StringValue != "my_attribute_value_1" || a[0].Value.DataType != "String" {
		t.Errorf("attributes %+v", a)
	}
	if a := got[1].Message; len(a) != 1 || a[0].Value.BinaryValue != "AAH/" || a[0].Value.StringValue != "" {
		t.Errorf("a binary attribute: %+v", a)
	}
	c.xml(path, "ChangeMessageVisibility", "ReceiptHandle", got[0].ReceiptHandle, "VisibilityTimeout", "60")
	c.xml(path, "DeleteMessage", "ReceiptHandle", got[0].ReceiptHandle)

	batch := c.xml(path, "SendMessageBatch",
		"SendMessageBatchRequestEntry.1.Id", "test_msg_001", "SendMessageBatchRequestEntry.1.MessageBody", "test message body 1",
		"SendMessageBatchRequestEntry.2.Id", "test_msg_002", "SendMessageBatchRequestEntry.2.MessageBody", "test message body 2", "SendMessageBatchRequestEntry.2.DelaySeconds", "60",
		"SendMessageBatchRequestEntry.2.MessageAttribute.1.Name", "test_attribute_name_1", "SendMessageBatchRequestEntry.2.MessageAttribute.1.Value.StringValue", "test_attribute_value_1", "SendMessageBatchRequestEntry.2.MessageAttribute.1.Value.DataType", "String",
		"SendMessageBatchRequestEntry.3.Id", "bad", "SendMessageBatchRequestEntry.3.MessageBody", "x", "SendMessageBatchRequestEntry.3.DelaySeconds", "901").Result
	if s := batch.Sent; len(s) != 2 || s[0].ID != "test_msg_001" || s[0].MD5 != "0e024d309850c78cba5eabbeff7cae71" || s[1].MD5A != "ba056227cfd9533dba1f72ad9816d233" {
		t.Errorf("batch sent %+v", s)
	}
	if f := batch.Failed; len(f) != 1 || f[0].ID != "bad" || f[0].Code != "InvalidParameterValue" || f[0].SenderFault != "true" {
		t.Errorf("batch failed %+v", f)
	}
	if d := c.xml(path, "DeleteMessageBatch", "DeleteMessageBatchRequestEntry.1.Id", "a", "DeleteMessageBatchRequestEntry.1.ReceiptHandle", got[1].ReceiptHandle).Result.Deleted; len(d) != 1 || d[0].ID != "a" {
		t.Errorf("deleted %+v", d)
	}
	at := c.xml(path, "GetQueueAttributes", "AttributeName.1", "ApproximateNumberOfMessagesDelayed").Result.Attributes
	if len(at) != 1 || at[0].Name != "ApproximateNumberOfMessagesDelayed" || at[0].Value != "1" {
		t.Errorf("attributes %+v", at)
	}
	c.form(path, "SendMessage").failed(t, "no body", 400, "MissingParameter", "MessageBody")
	c.form("/1/other", "SendMessage", "MessageBody", "x").failed(t, "another queue", 400, "QueueDoesNotExist", "jobs")
	c.form("/", "SendMessage", "MessageBody", "x").failed(t, "no queue", 400, "MissingParameter", "SQS_QUEUE_URL")
	c.form(path, "ReceiveMessage", "WaitTimeSeconds", "soon").failed(t, "not a number", 400, "InvalidParameterValue", "WaitTimeSeconds")
	c.form(path, "SendMessage", "MessageBody", "x", "MessageAttribute.1.Name", "b", "MessageAttribute.1.Value.BinaryValue", "%%", "MessageAttribute.1.Value.DataType", "Binary").failed(t, "not base64", 400, "InvalidParameterValue", "base64")
	c.send(c.request("/", "application/x-www-form-urlencoded", "", []byte("a=b"))).failed(t, "no action", 400, "MissingAction", "Action=SendMessage")
	c.send(c.request("/", "application/x-www-form-urlencoded", "", []byte("a=%zz"))).failed(t, "not a form", 400, "MalformedQueryString")
}

// TestCelery is the second half of case 18: what kombu does on start, over
// both protocols: list with a prefix, create, then count.
func TestCelery(t *testing.T) {
	r := newRig(t, nil)
	c := r.client("res_q")
	want := c.url + "/" + compat.Account("res_q") + "/jobs"
	if u := c.xml("/", "ListQueues", "QueueNamePrefix", "jo").Result.QueueURLs; !slices.Equal(u, []string{want}) {
		t.Errorf("ListQueues: %v, want %s", u, want)
	}
	if u := c.xml("/", "ListQueues", "QueueNamePrefix", "celery").Result.QueueURLs; len(u) != 0 {
		t.Errorf("ListQueues with another prefix: %v", u)
	}
	if u := c.xml("/", "CreateQueue", "QueueName", "jobs", "Attribute.1.Name", "VisibilityTimeout", "Attribute.1.Value", "1800").Result.QueueURLs; !slices.Equal(u, []string{want}) {
		t.Errorf("CreateQueue of the queue there is: %v", u)
	}
	for _, prefix := range []any{nil, "", "jobs"} {
		in := map[string]any{}
		if prefix != nil {
			in["QueueNamePrefix"] = prefix
		}
		if got := c.json("ListQueues", in).map_(t); !reflect.DeepEqual(got, map[string]any{"QueueUrls": []any{want}}) {
			t.Errorf("ListQueues %v: %v", prefix, got)
		}
	}
	if got := c.json("ListQueues", map[string]any{"QueueNamePrefix": "x"}).map_(t); len(got) != 0 {
		t.Errorf("ListQueues: %v", got)
	}
	if got := c.json("CreateQueue", map[string]any{"QueueName": "jobs", "Attributes": map[string]string{"VisibilityTimeout": "1800"}}).map_(t); got["QueueUrl"] != want {
		t.Errorf("CreateQueue: %v", got)
	}
	c.json("CreateQueue", map[string]any{"QueueName": "celery"}).failed(t, "a new queue", 400, "UnsupportedOperation", "celery", "canvas", "jobs")
	c.form("/", "CreateQueue", "QueueName", "celery").failed(t, "a new queue", 400, "UnsupportedOperation", "canvas")
	if a := c.on("GetQueueAttributes", map[string]any{"AttributeNames": []string{"ApproximateNumberOfMessages"}}).map_(t); !reflect.DeepEqual(a, map[string]any{"Attributes": map[string]any{"ApproximateNumberOfMessages": "0"}}) {
		t.Errorf("the count: %v", a)
	}

	// From outside the URL is the public one.
	r.Apply(r.env, map[string]*domain.Resource{"res_q": compattest.Res(domain.KindQueue, "jobs", compattest.On(map[string]any{"public": true, "addresses": []string{"203.0.113.9"}}))})
	c.url = r.outside()
	c.change = func(q *http.Request) { q.Header.Set("X-Test-Client", "203.0.113.9") }
	public := "https://kild.example.com/sqs/" + compat.Account("res_q") + "/jobs"
	if got := c.queue(); got != public {
		t.Errorf("public URL %s, want %s", got, public)
	}
	if s := c.xml("/"+compat.Account("res_q")+"/jobs", "SendMessage", "MessageBody", "x").Result; s.MessageID == "" {
		t.Error("not sent from outside")
	}
	c.change = func(q *http.Request) { q.Header.Set("X-Test-Client", "198.51.100.1") }
	c.on("SendMessage", map[string]any{"MessageBody": "x"}).failed(t, "an address not allowed", 403, "AccessDenied", "198.51.100.1", "allowed addresses")
}

// TestQueueAttributes: the names and forms autoscalers and Terraform read.
func TestQueueAttributes(t *testing.T) {
	cfg := compattest.On(nil)
	cfg["visibility"], cfg["maxAttempts"], cfg["delay"], cfg["maxBytes"] = 45_000, 7, 3000, 2048
	r := newRig(t, cfg)
	c := r.client("res_q")
	c.region = "eu-west-1"
	got := c.ok("GetQueueAttributes", map[string]any{"AttributeNames": []string{"All"}})["Attributes"]
	arn := "arn:aws:sqs:eu-west-1:" + compat.Account("res_q") + ":jobs"
	want := map[string]any{"QueueArn": arn, "ApproximateNumberOfMessages": "0", "ApproximateNumberOfMessagesNotVisible": "0", "ApproximateNumberOfMessagesDelayed": "0",
		"VisibilityTimeout": "45", "DelaySeconds": "3", "MaximumMessageSize": "2048", "ReceiveMessageWaitTimeSeconds": "0", "RedrivePolicy": `{"deadLetterTargetArn":"` + arn + `","maxReceiveCount":7}`}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("attributes\n%v, want\n%v", got, want)
	}
	if got := c.ok("GetQueueAttributes", nil); len(got) != 0 {
		t.Errorf("no names asked: %v", got)
	}
	c.on("GetQueueAttributes", map[string]any{"AttributeNames": []string{"Nope"}}).failed(t, "an unknown name", 400, "InvalidAttributeName", "Nope")
	c.ok("SendMessage", map[string]any{"MessageBody": "later"}) // the queue's delay
	c.ok("SendMessage", map[string]any{"MessageBody": "now", "DelaySeconds": 0})
	if n := c.counts(); n != [3]string{"1", "0", "1"} {
		t.Errorf("counts %v", n)
	}
	c.on("SendMessage", map[string]any{"MessageBody": strings.Repeat("x", 2049)}).failed(t, "over the queue's own limit", 400, "InvalidParameterValue", "2048", "Settings")
}

func TestURLFromBeforeARename(t *testing.T) {
	r := newRig(t, nil)
	c := r.client("res_q")
	want := c.url + "/" + compat.Account("res_q") + "/jobs"
	// A service deployed before the queue was renamed still has the old URL.
	old := strings.TrimSuffix(want, "jobs") + "old-name"
	if out := c.json("SendMessage", map[string]any{"QueueUrl": old, "MessageBody": "x"}).map_(t); out["MessageId"] == nil {
		t.Errorf("the URL from before a rename: %v", out)
	}
	c.json("SendMessage", map[string]any{"QueueUrl": c.url + "/123456789012/old-name", "MessageBody": "x"}).failed(t, "another queue's URL", 400, "QueueDoesNotExist")
}
