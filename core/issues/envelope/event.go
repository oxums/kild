package envelope

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
)

// Event is the part of an event that Kild reads. SDKs send most fields in more than one shape: a field in
// a shape nobody documents is left out, it does not cost the event.
type Event struct {
	ID          text
	Time        time.Time // zero: it says none, or none that can be read
	Type        text      // "": an error; else a transaction, a CSP report …
	Platform    text
	Level       text
	Logger      text
	Transaction text
	ServerName  text
	Release     text
	Environment text
	Message     string
	Fingerprint []string
	Tags        [][2]string
	Exceptions  []Exception // innermost first
	Breadcrumbs []Breadcrumb
	URL         string
	UserAgent   string
	Browser, OS Named
	TraceID     text
	SpanID      text
	SDK         Named
	Images      []Image
}

// Named is something with a version.
type Named struct {
	Name    text `json:"name"`
	Version text `json:"version"`
}

// Exception is one error of a chain.
type Exception struct {
	Type   text
	Module text // the package or namespace of the type
	Value  text
	Frames []Frame // newest call last
}

// Frame is one call.
type Frame struct {
	Filename text              `json:"filename"`
	AbsPath  text              `json:"abs_path"`
	Function text              `json:"function"`
	Module   text              `json:"module"`
	Line     number            `json:"lineno"`
	Column   number            `json:"colno"`
	InApp    *bool             `json:"in_app"`
	Before   []json.RawMessage `json:"pre_context"`
	Code     *text             `json:"context_line"`
	After    []json.RawMessage `json:"post_context"`
}

// Breadcrumb is something that happened before the error.
type Breadcrumb struct {
	Time     time.Time
	Type     text
	Category text
	Level    text
	Message  text
	Data     map[string]string // url, method, status_code, from, to; the rest is not read
}

// Image names a file's source map.
type Image struct {
	Type     text `json:"type"`
	CodeFile text `json:"code_file"`
	DebugID  text `json:"debug_id"`
}

// Limits are how many entries of an event's lists are read.
type Limits struct{ Exceptions, Frames, Breadcrumbs, Tags int }

const (
	maxImages      = 100
	maxFingerprint = 20
)

// text is a JSON string, number or boolean; anything else is empty.
type text string

func (t *text) UnmarshalJSON(b []byte) error {
	*t = ""
	switch {
	case len(b) == 0 || b[0] == '{' || b[0] == '[' || b[0] == 'n':
	case b[0] == '"':
		var s string
		_ = json.Unmarshal(b, &s) // the decoder checked it
		*t = text(s)
	default:
		*t = text(b)
	}
	return nil
}

// number is a whole number that is not negative, or 0.
type number int

func (n *number) UnmarshalJSON(b []byte) error {
	*n = 0
	var f float64
	if json.Unmarshal(bytes.Trim(b, `"`), &f) == nil && f > 0 && f < 1<<31 {
		*n = number(f)
	}
	return nil
}

// Parse reads an event's JSON.
func Parse(b []byte, lim Limits) (*Event, error) {
	var w struct {
		ID          text            `json:"event_id"`
		Timestamp   text            `json:"timestamp"`
		Type        text            `json:"type"`
		Platform    text            `json:"platform"`
		Level       text            `json:"level"`
		Logger      text            `json:"logger"`
		Transaction text            `json:"transaction"`
		ServerName  text            `json:"server_name"`
		Release     text            `json:"release"`
		Environment text            `json:"environment"`
		Message     json.RawMessage `json:"message"`
		Logentry    json.RawMessage `json:"logentry"`
		Fingerprint json.RawMessage `json:"fingerprint"`
		Tags        json.RawMessage `json:"tags"`
		Exception   json.RawMessage `json:"exception"`
		Stacktrace  json.RawMessage `json:"stacktrace"`
		Breadcrumbs json.RawMessage `json:"breadcrumbs"`
		Request     json.RawMessage `json:"request"`
		Contexts    json.RawMessage `json:"contexts"`
		SDK         json.RawMessage `json:"sdk"`
		DebugMeta   json.RawMessage `json:"debug_meta"`
	}
	if b = bytes.TrimSpace(b); len(b) == 0 || b[0] != '{' {
		return nil, fmt.Errorf("%w: the event is no JSON object", ErrBroken)
	}
	if err := json.Unmarshal(b, &w); err != nil {
		return nil, fmt.Errorf("%w: the event is no JSON: %v", ErrBroken, err)
	}
	e := &Event{ID: w.ID, Time: clock(w.Timestamp), Type: w.Type, Platform: w.Platform, Level: w.Level, Logger: w.Logger, Transaction: w.Transaction,
		ServerName: w.ServerName, Release: w.Release, Environment: w.Environment}
	for _, raw := range []json.RawMessage{w.Logentry, w.Message} {
		if e.Message = message(raw); e.Message != "" {
			break
		}
	}
	for _, t := range first[text](w.Fingerprint, maxFingerprint) {
		e.Fingerprint = append(e.Fingerprint, string(t))
	}
	e.Tags = pairs(w.Tags, lim.Tags)

	type trace struct {
		Frames json.RawMessage `json:"frames"`
	}
	type exception struct {
		Type       text            `json:"type"`
		Module     text            `json:"module"`
		Value      text            `json:"value"`
		Stacktrace json.RawMessage `json:"stacktrace"`
	}
	frames := func(raw json.RawMessage) []Frame {
		var t trace
		object(raw, &t)
		return newest[Frame](t.Frames, lim.Frames)
	}
	for _, x := range first[exception](w.Exception, lim.Exceptions) {
		if x.Type == "" && x.Value == "" && len(x.Stacktrace) == 0 {
			continue
		}
		e.Exceptions = append(e.Exceptions, Exception{Type: x.Type, Module: x.Module, Value: x.Value, Frames: frames(x.Stacktrace)})
	}
	if len(e.Exceptions) == 1 && len(e.Exceptions[0].Frames) == 0 { // older SDKs put it beside the exception
		e.Exceptions[0].Frames = frames(w.Stacktrace)
	}

	type crumb struct {
		Timestamp text            `json:"timestamp"`
		Type      text            `json:"type"`
		Category  text            `json:"category"`
		Level     text            `json:"level"`
		Message   text            `json:"message"`
		Data      json.RawMessage `json:"data"`
	}
	for _, c := range newest[crumb](w.Breadcrumbs, lim.Breadcrumbs) {
		var d struct {
			URL    text `json:"url"`
			Method text `json:"method"`
			Status text `json:"status_code"`
			From   text `json:"from"`
			To     text `json:"to"`
		}
		object(c.Data, &d)
		data := map[string]string{}
		for k, v := range map[string]text{"url": d.URL, "method": d.Method, "status_code": d.Status, "from": d.From, "to": d.To} {
			if v != "" {
				data[k] = string(v)
			}
		}
		e.Breadcrumbs = append(e.Breadcrumbs, Breadcrumb{Time: clock(c.Timestamp), Type: c.Type, Category: c.Category, Level: c.Level, Message: c.Message, Data: data})
	}

	var req struct {
		URL     text            `json:"url"`
		Headers json.RawMessage `json:"headers"`
	}
	object(w.Request, &req)
	e.URL = string(req.URL)
	for _, h := range pairs(req.Headers, 200) {
		if strings.EqualFold(h[0], "User-Agent") {
			e.UserAgent = h[1]
		}
	}
	var ctx struct {
		Browser Named `json:"browser"`
		OS      Named `json:"os"`
		Trace   struct {
			TraceID text `json:"trace_id"`
			SpanID  text `json:"span_id"`
		} `json:"trace"`
	}
	object(w.Contexts, &ctx)
	e.Browser, e.OS, e.TraceID, e.SpanID = ctx.Browser, ctx.OS, ctx.Trace.TraceID, ctx.Trace.SpanID
	object(w.SDK, &e.SDK)
	var meta struct {
		Images json.RawMessage `json:"images"`
	}
	object(w.DebugMeta, &meta)
	for _, i := range first[Image](meta.Images, maxImages) {
		if i.Type == "sourcemap" {
			e.Images = append(e.Images, i)
		}
	}
	return e, nil
}

// object reads what is an object. Fields of another type than expected stay empty.
func object(raw json.RawMessage, v any) {
	if len(raw) > 0 && raw[0] == '{' {
		_ = json.Unmarshal(raw, v) // the syntax was checked with the whole event
	}
}

// each calls f for the entries of a list, written as [...] or {"values": [...]}, until it returns false.
func each(raw json.RawMessage, f func(d *json.Decoder) bool) {
	if len(raw) > 0 && raw[0] == '{' {
		var w struct {
			Values json.RawMessage `json:"values"`
		}
		object(raw, &w)
		raw = w.Values
	}
	if len(raw) == 0 || raw[0] != '[' {
		return
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if _, err := d.Token(); err != nil {
		return
	}
	for d.More() {
		if !f(d) {
			return
		}
	}
}

// first are the first n entries of a list. One that has another type is an empty one.
func first[T any](raw json.RawMessage, n int) (out []T) {
	each(raw, func(d *json.Decoder) bool {
		if len(out) >= n {
			return false
		}
		var v T
		_ = d.Decode(&v) // another type: empty
		out = append(out, v)
		return true
	})
	return out
}

// newest are the last n entries of a list. No more than that is held at once.
func newest[T any](raw json.RawMessage, n int) []T {
	if n <= 0 {
		return nil
	}
	var ring []T
	at := 0
	each(raw, func(d *json.Decoder) bool {
		var v T
		_ = d.Decode(&v)
		if len(ring) < n {
			ring = append(ring, v)
		} else {
			ring[at] = v
			at = (at + 1) % n
		}
		return true
	})
	return append(ring[at:len(ring):len(ring)], ring[:at]...)
}

// pairs reads {"a": "b"} and [["a", "b"]], in the order they were written.
func pairs(raw json.RawMessage, n int) (out [][2]string) {
	if len(raw) == 0 {
		return nil
	}
	if raw[0] == '[' {
		for _, p := range first[json.RawMessage](raw, n) {
			if kv := first[text](p, 2); len(kv) == 2 && kv[0] != "" {
				out = append(out, [2]string{string(kv[0]), string(kv[1])})
			}
		}
		return out
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return nil
	}
	for d.More() && len(out) < n {
		k, err := d.Token()
		var v text
		if err != nil || d.Decode(&v) != nil {
			return out
		}
		if k, _ := k.(string); k != "" {
			out = append(out, [2]string{k, string(v)})
		}
	}
	return out
}

func message(raw json.RawMessage) string {
	var w struct {
		Formatted text `json:"formatted"`
		Message   text `json:"message"`
	}
	if object(raw, &w); w.Formatted != "" {
		return string(w.Formatted)
	}
	if w.Message != "" {
		return string(w.Message)
	}
	var t text
	if len(raw) > 0 {
		_ = t.UnmarshalJSON(raw)
	}
	return string(t)
}

// clock reads a time as SDKs write it: seconds since 1970, or RFC 3339 with or without a zone.
func clock(t text) time.Time {
	at := readClock(t)
	if y := at.Year(); y < 1 || y > 9999 { // JSON has no such time, and what is kept with it would be lost
		return time.Time{}
	}
	return at
}

func readClock(t text) time.Time {
	var sec float64
	if json.Unmarshal([]byte(t), &sec) == nil {
		if sec <= 0 || sec > 1<<36 {
			return time.Time{}
		}
		whole, part := math.Modf(sec)
		return time.Unix(int64(whole), int64(part*1e9)).UTC()
	}
	for _, f := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999"} {
		if at, err := time.Parse(f, string(t)); err == nil {
			return at.UTC()
		}
	}
	return time.Time{}
}

// Clock reads the time an envelope says it was sent.
func Clock(s string) time.Time { return clock(text(s)) }

// Lines are lines of source code around a frame's own.
func Lines(raw []json.RawMessage, n int, last bool) []string {
	if len(raw) > n {
		if last {
			raw = raw[len(raw)-n:]
		} else {
			raw = raw[:n]
		}
	}
	out := make([]string, len(raw))
	for i, r := range raw {
		var t text
		_ = t.UnmarshalJSON(r)
		out[i] = string(t)
	}
	return out
}
