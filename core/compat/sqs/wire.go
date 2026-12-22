package sqs

import (
	"crypto/md5" //nolint:gosec // the SQS API's checksums are MD5
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// The two protocols of the SQS API (2012-11-05). Newer SDKs send JSON with an
// X-Amz-Target header, older ones and Celery's kombu a form with Action and
// numbered parameters, answered in XML. Both are read into one input and
// written from one output.
// https://docs.aws.amazon.com/AWSSimpleQueueService/latest/SQSDeveloperGuide/sqs-making-api-requests.html

const (
	target   = "AmazonSQS."
	jsonType = "application/x-amz-json-1.0"
	xmlSpace = "http://queue.amazonaws.com/doc/2012-11-05/"
)

// attribute is a message attribute's value.
type attribute struct {
	StringValue *string `json:"StringValue,omitempty" xml:"StringValue,omitempty"`
	BinaryValue []byte  `json:"BinaryValue,omitempty" xml:"-"`
	Base64      string  `json:"-" xml:"BinaryValue,omitempty"`
	DataType    string  `json:"DataType" xml:"DataType"`
}

// entry is one entry of a batch, or a request that is not one.
type entry struct {
	ID                      string               `json:"Id"`
	MessageBody             *string              `json:"MessageBody"`
	DelaySeconds            *int                 `json:"DelaySeconds"`
	MessageAttributes       map[string]attribute `json:"MessageAttributes"`
	MessageSystemAttributes map[string]attribute `json:"MessageSystemAttributes"`
	MessageDeduplicationID  string               `json:"MessageDeduplicationId"`
	MessageGroupID          string               `json:"MessageGroupId"`
	ReceiptHandle           string               `json:"ReceiptHandle"`
	VisibilityTimeout       *int                 `json:"VisibilityTimeout"`
}

type input struct {
	entry
	QueueURL                    string            `json:"QueueUrl"`
	QueueName                   string            `json:"QueueName"`
	QueueNamePrefix             string            `json:"QueueNamePrefix"`
	Entries                     []entry           `json:"Entries"`
	AttributeNames              []string          `json:"AttributeNames"`
	MessageSystemAttributeNames []string          `json:"MessageSystemAttributeNames"`
	MessageAttributeNames       []string          `json:"MessageAttributeNames"`
	MaxNumberOfMessages         *int              `json:"MaxNumberOfMessages"`
	WaitTimeSeconds             *int              `json:"WaitTimeSeconds"`
	Attributes                  map[string]string `json:"Attributes"`
}

// parse reads a request's action and parameters.
func parse(r *http.Request, body []byte) (action string, isJSON bool, in *input, err error) {
	in = &input{}
	if t := r.Header.Get("X-Amz-Target"); t != "" {
		action, ok := strings.CutPrefix(t, target)
		if !ok {
			return t, true, in, fail("UnsupportedOperation", "X-Amz-Target %q is not an SQS action. This address speaks the SQS API only", t)
		}
		if len(body) == 0 {
			return action, true, in, nil
		}
		if err := json.Unmarshal(body, in); err != nil {
			return action, true, in, fail("InvalidParameterValue", "the body is not the JSON of an SQS request: %v", err)
		}
		return action, true, in, nil
	}
	f, err := url.ParseQuery(string(body))
	if err != nil {
		return "", false, in, fail("MalformedQueryString", "the body is not a form (application/x-www-form-urlencoded): %v", err)
	}
	if action = f.Get("Action"); action == "" {
		return "", false, in, fail("MissingAction", "the request names no action: send Action=SendMessage as a form, or an X-Amz-Target header with JSON. Use an AWS SDK with this address as the endpoint")
	}
	if err := in.form(f); err != nil {
		return action, false, in, err
	}
	if in.QueueURL == "" { // the query protocol posts to the queue's own URL
		in.QueueURL = r.URL.Path
	}
	return action, false, in, nil
}

// form reads numbered form parameters: MessageAttribute.1.Value.StringValue.
func (in *input) form(f url.Values) error {
	in.QueueURL, in.QueueName, in.QueueNamePrefix = f.Get("QueueUrl"), f.Get("QueueName"), f.Get("QueueNamePrefix")
	if err := in.read(f, ""); err != nil {
		return err
	}
	in.AttributeNames = list(f, "AttributeName")
	in.MessageSystemAttributeNames = list(f, "MessageSystemAttributeName")
	in.MessageAttributeNames = list(f, "MessageAttributeName")
	var err error
	if in.MaxNumberOfMessages, err = number(f, "MaxNumberOfMessages"); err != nil {
		return err
	}
	if in.WaitTimeSeconds, err = number(f, "WaitTimeSeconds"); err != nil {
		return err
	}
	for _, kind := range []string{"SendMessage", "DeleteMessage", "ChangeMessageVisibility"} {
		for i := 1; f.Has(fmt.Sprintf("%sBatchRequestEntry.%d.Id", kind, i)); i++ {
			var e entry
			p := fmt.Sprintf("%sBatchRequestEntry.%d.", kind, i)
			e.ID = f.Get(p + "Id")
			if err := e.read(f, p); err != nil {
				return err
			}
			in.Entries = append(in.Entries, e)
		}
	}
	return nil
}

func (e *entry) read(f url.Values, p string) (err error) {
	if f.Has(p + "MessageBody") {
		b := f.Get(p + "MessageBody")
		e.MessageBody = &b
	}
	e.MessageDeduplicationID, e.MessageGroupID, e.ReceiptHandle = f.Get(p+"MessageDeduplicationId"), f.Get(p+"MessageGroupId"), f.Get(p+"ReceiptHandle")
	if e.DelaySeconds, err = number(f, p+"DelaySeconds"); err != nil {
		return err
	}
	if e.VisibilityTimeout, err = number(f, p+"VisibilityTimeout"); err != nil {
		return err
	}
	if e.MessageAttributes, err = attributes(f, p+"MessageAttribute."); err != nil {
		return err
	}
	e.MessageSystemAttributes, err = attributes(f, p+"MessageSystemAttribute.")
	return err
}

func attributes(f url.Values, p string) (map[string]attribute, error) {
	var out map[string]attribute
	for i := 1; f.Has(p + strconv.Itoa(i) + ".Name"); i++ {
		n := p + strconv.Itoa(i)
		a := attribute{DataType: f.Get(n + ".Value.DataType")}
		if f.Has(n + ".Value.StringValue") {
			s := f.Get(n + ".Value.StringValue")
			a.StringValue = &s
		}
		if v := f.Get(n + ".Value.BinaryValue"); v != "" {
			b, err := base64.StdEncoding.DecodeString(v)
			if err != nil {
				return nil, fail("InvalidParameterValue", "message attribute %s: BinaryValue is not base64", f.Get(n+".Name"))
			}
			a.BinaryValue = b
		}
		if out == nil {
			out = map[string]attribute{}
		}
		out[f.Get(n+".Name")] = a
	}
	return out, nil
}

func number(f url.Values, name string) (*int, error) {
	v := f.Get(name)
	if v == "" {
		return nil, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return nil, fail("InvalidParameterValue", "%s is %q: send a whole number", name, v)
	}
	return &n, nil
}

func list(f url.Values, name string) (out []string) {
	for i := 1; f.Has(name + "." + strconv.Itoa(i)); i++ {
		out = append(out, f.Get(name+"."+strconv.Itoa(i)))
	}
	if out == nil && f.Get(name) != "" {
		out = []string{f.Get(name)}
	}
	return out
}

// Outputs. The XML tags are the query protocol's flattened lists.

type names map[string]string

func (m names) MarshalXML(e *xml.Encoder, start xml.StartElement) error {
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if err := e.EncodeElement(struct{ Name, Value string }{k, m[k]}, start); err != nil {
			return err
		}
	}
	return nil
}

type attrs map[string]attribute

func (m attrs) MarshalXML(e *xml.Encoder, start xml.StartElement) error {
	for _, k := range slices.Sorted(maps.Keys(m)) {
		a := m[k]
		if a.BinaryValue != nil {
			a.Base64 = base64.StdEncoding.EncodeToString(a.BinaryValue)
		}
		if err := e.EncodeElement(struct {
			Name  string
			Value attribute
		}{k, a}, start); err != nil {
			return err
		}
	}
	return nil
}

type message struct {
	MessageID              string `json:"MessageId" xml:"MessageId"`
	ReceiptHandle          string
	MD5OfBody              string
	Body                   string
	Attributes             names  `json:",omitempty" xml:"Attribute"`
	MD5OfMessageAttributes string `json:",omitempty" xml:",omitempty"`
	MessageAttributes      attrs  `json:",omitempty" xml:"MessageAttribute"`
}

type sent struct {
	ID                           string `json:"Id,omitempty" xml:"Id,omitempty"`
	MessageID                    string `json:"MessageId" xml:"MessageId"`
	MD5OfMessageBody             string
	MD5OfMessageAttributes       string `json:",omitempty" xml:",omitempty"`
	MD5OfMessageSystemAttributes string `json:",omitempty" xml:",omitempty"`
	SequenceNumber               string `json:",omitempty" xml:",omitempty"`
}

type done struct {
	ID string `json:"Id" xml:"Id"`
}

type failed struct {
	ID          string `json:"Id" xml:"Id"`
	Code        string
	Message     string
	SenderFault bool
}

// output is every action's result; each fills the fields it has.
type output struct {
	QueueURL   string    `json:"QueueUrl,omitempty" xml:"QueueUrl,omitempty"`
	QueueURLs  []string  `json:"QueueUrls,omitempty" xml:"-"`
	Attributes names     `json:",omitempty" xml:"Attribute"`
	Messages   []message `json:",omitempty" xml:"Message"`
	*sent      `xml:",omitempty"`
	batch      *batch
}

type batch struct {
	of         string // SendMessageBatch, DeleteMessageBatch…
	Successful []any
	Failed     []failed
}

func (b *batch) bad(id string, err error) {
	e := asError(err)
	b.Failed = append(b.Failed, failed{ID: id, Code: e.code(), Message: e.Msg, SenderFault: e.Status < 500})
}

// encode writes a result in the protocol the client speaks.
func (o *output) encode(action, requestID string, isJSON bool) []byte {
	if isJSON {
		var v any = o
		if o.batch != nil {
			m := map[string]any{"Successful": o.batch.Successful}
			if o.batch.Successful == nil {
				m["Successful"] = []any{}
			}
			if len(o.batch.Failed) > 0 { // SDKs test whether the list is there
				m["Failed"] = o.batch.Failed
			}
			v = m
		}
		b, _ := json.Marshal(v) // plain structs of strings: cannot fail
		return b
	}
	var b strings.Builder
	b.WriteString(xml.Header)
	e := xml.NewEncoder(&b)
	root := xml.StartElement{Name: xml.Name{Local: action + "Response"}, Attr: []xml.Attr{{Name: xml.Name{Local: "xmlns"}, Value: xmlSpace}}}
	result := xml.StartElement{Name: xml.Name{Local: action + "Result"}}
	_ = e.EncodeToken(root)
	el := func(v any, name string) { _ = e.EncodeElement(v, xml.StartElement{Name: xml.Name{Local: name}}) }
	if o.batch != nil {
		_ = e.EncodeToken(result)
		for _, s := range o.batch.Successful {
			el(s, o.batch.of+"ResultEntry")
		}
		for _, f := range o.batch.Failed {
			el(f, "BatchResultErrorEntry")
		}
		_ = e.EncodeToken(result.End())
	} else {
		_ = e.EncodeToken(result)
		if o.QueueURL != "" {
			el(o.QueueURL, "QueueUrl")
		}
		for _, u := range o.QueueURLs {
			el(u, "QueueUrl")
		}
		_ = o.Attributes.MarshalXML(e, xml.StartElement{Name: xml.Name{Local: "Attribute"}})
		for _, m := range o.Messages {
			el(m, "Message")
		}
		if o.sent != nil {
			el(o.MessageID, "MessageId")
			el(o.MD5OfMessageBody, "MD5OfMessageBody")
			for _, x := range [][2]string{{"MD5OfMessageAttributes", o.MD5OfMessageAttributes}, {"MD5OfMessageSystemAttributes", o.MD5OfMessageSystemAttributes}, {"SequenceNumber", o.SequenceNumber}} {
				if x[1] != "" {
					el(x[1], x[0])
				}
			}
		}
		_ = e.EncodeToken(result.End())
	}
	el(struct{ RequestId string }{requestID}, "ResponseMetadata") //nolint:revive // the element's name
	_ = e.EncodeToken(root.End())
	_ = e.Flush()
	return []byte(b.String())
}

// apiError is an error of the SQS API: AWS's code, and Kild's words.
type apiError struct {
	Code   string // the JSON protocol's name: QueueDoesNotExist
	Msg    string
	Status int
}

func (e *apiError) Error() string { return e.Msg }

func fail(code, format string, a ...any) *apiError {
	status := http.StatusBadRequest
	switch code {
	case "RequestThrottled", // boto3's default retries look for 403 (botocore data/_retry.json, sqs)
		"AccessDenied", "InvalidClientTokenId", "SignatureDoesNotMatch", "RequestTimeTooSkewed", "MissingAuthenticationToken", "IncompleteSignature":
		status = http.StatusForbidden
	case "ServiceUnavailable":
		status = http.StatusServiceUnavailable
	case "InternalFailure":
		status = http.StatusInternalServerError
	}
	return &apiError{Code: code, Msg: fmt.Sprintf(format, a...), Status: status}
}

// legacy are the errors whose query protocol code differs from their name:
// the JSON protocol sends it along in x-amzn-query-error, and SDKs match on it.
var legacy = map[string]string{
	"QueueDoesNotExist":            "AWS.SimpleQueueService.NonExistentQueue",
	"UnsupportedOperation":         "AWS.SimpleQueueService.UnsupportedOperation",
	"TooManyEntriesInBatchRequest": "AWS.SimpleQueueService.TooManyEntriesInBatchRequest",
	"EmptyBatchRequest":            "AWS.SimpleQueueService.EmptyBatchRequest",
	"BatchEntryIdsNotDistinct":     "AWS.SimpleQueueService.BatchEntryIdsNotDistinct",
	"BatchRequestTooLong":          "AWS.SimpleQueueService.BatchRequestTooLong",
	"InvalidBatchEntryId":          "AWS.SimpleQueueService.InvalidBatchEntryId",
}

func (e *apiError) code() string {
	if c := legacy[e.Code]; c != "" {
		return c
	}
	return e.Code
}

func (e *apiError) write(w http.ResponseWriter, requestID string, isJSON bool) int {
	who := "Sender"
	if e.Status >= 500 {
		who = "Receiver"
	}
	var b []byte
	if isJSON {
		w.Header().Set("Content-Type", jsonType)
		w.Header().Set("X-Amzn-Query-Error", e.code()+";"+who)
		b, _ = json.Marshal(map[string]string{"__type": "com.amazonaws.sqs#" + e.Code, "message": e.Msg})
	} else {
		w.Header().Set("Content-Type", "text/xml")
		type detail struct{ Type, Code, Message string }
		b, _ = xml.Marshal(struct {
			XMLName   xml.Name `xml:"ErrorResponse"`
			Space     string   `xml:"xmlns,attr"`
			Error     detail
			RequestID string `xml:"RequestId"`
		}{Space: xmlSpace, Error: detail{who, e.code(), e.Msg}, RequestID: requestID})
		b = append([]byte(xml.Header), b...)
	}
	w.WriteHeader(e.Status)
	n, _ := w.Write(b)
	return n
}

func md5hex(b []byte) string {
	h := md5.Sum(b) //nolint:gosec // the SQS API's checksum
	return hex.EncodeToString(h[:])
}

// md5Attributes is the checksum SDKs check attributes with: sorted by name,
// each part with its length before it.
// https://docs.aws.amazon.com/AWSSimpleQueueService/latest/SQSDeveloperGuide/sqs-message-metadata.html#sqs-attributes-md5-message-digest-calculation
func md5Attributes(m map[string]attribute) string {
	if len(m) == 0 {
		return ""
	}
	var b []byte
	part := func(p []byte) {
		b = binary.BigEndian.AppendUint32(b, uint32(len(p))) //nolint:gosec // bounded by the message size
		b = append(b, p...)
	}
	for _, name := range slices.Sorted(maps.Keys(m)) {
		a := m[name]
		part([]byte(name))
		part([]byte(a.DataType))
		if strings.HasPrefix(a.DataType, "Binary") {
			b = append(b, 2)
			part(a.BinaryValue)
		} else {
			b = append(b, 1)
			part([]byte(*a.StringValue))
		}
	}
	return md5hex(b)
}
