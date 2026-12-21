package inspector

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"

	"github.com/lu2000luk/kild/core/config"
)

// maxDecoded caps what a compressed body may expand to when shown (a zip bomb stays small).
const maxDecoded = 8 << 20

// CaptureHeader is one header line as shown.
type CaptureHeader struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Masked bool   `json:"masked,omitempty" doc:"The value is hidden (inspector.redact.headers); the reveal permission (Edit on the environment) shows it."`
}

// CaptureParam is one query parameter as shown.
type CaptureParam struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Masked bool   `json:"masked,omitempty"`
}

// CaptureBody is a request or response body as shown: decoded when it was
// compressed, split into parts when multipart, base64 when binary.
type CaptureBody struct {
	Size      int64             `json:"size" doc:"The full length on the wire."`
	Kept      int               `json:"kept" doc:"Bytes kept (inspector.body.max_bytes)."`
	Truncated bool              `json:"truncated"`
	Encoding  string            `json:"encoding,omitempty" doc:"Content-Encoding as sent (gzip, deflate, zstd, br)."`
	Decoded   bool              `json:"decoded" doc:"Shown decoded from encoding; the stored bytes are the raw ones."`
	Kind      string            `json:"kind" enum:"empty,json,text,form,multipart,binary"`
	Text      string            `json:"text,omitempty"`
	Base64    string            `json:"base64,omitempty" doc:"A binary body, base64."`
	Parts     []CaptureBodyPart `json:"parts,omitempty"`
	Form      []CaptureParam    `json:"form,omitempty" doc:"A form body's fields."`
	Note      string            `json:"note,omitempty"`
	Raw       string            `json:"raw,omitempty" doc:"The stored bytes as sent, base64, when asked for (raw=true): what kild inspector replay --to sends."`
}

// CaptureBodyPart is one part of a multipart body.
type CaptureBodyPart struct {
	Name        string `json:"name,omitempty"`
	Filename    string `json:"filename,omitempty"`
	ContentType string `json:"contentType,omitempty"`
	Size        int    `json:"size"`
	Text        string `json:"text,omitempty"`
	Base64      string `json:"base64,omitempty"`
}

// CaptureSignature is what a recording's signature header says about a replay.
type CaptureSignature struct {
	Provider         string `json:"provider" doc:"stripe, github, slack, standard, shopify, twilio, paddle."`
	Header           string `json:"header"`
	Timestamped      bool   `json:"timestamped" doc:"The signature covers a time: the receiver refuses it once older than its tolerance."`
	ToleranceSeconds int    `json:"toleranceSeconds,omitempty"`
	AgeSeconds       int64  `json:"ageSeconds,omitempty"`
	Resign           bool   `json:"resign" doc:"Kild can sign a replay again with the secret you give."`
	Note             string `json:"note"`
}

// CaptureForward is one capture URL target's delivery of a recording.
type CaptureForward struct {
	Target   string    `json:"target"`
	State    string    `json:"state" enum:"pending,done,failed"`
	Attempts int       `json:"attempts"`
	Status   int       `json:"status,omitempty"`
	Error    string    `json:"error,omitempty"`
	NextAt   time.Time `json:"nextAt,omitzero"`
}

// CaptureDetail is one recording with its headers and bodies.
type CaptureDetail struct {
	CaptureSummary
	Host            string            `json:"host,omitempty"`
	Remote          string            `json:"remote,omitempty" doc:"The client's address as the router saw it."`
	Query           []CaptureParam    `json:"query"`
	RequestHeaders  []CaptureHeader   `json:"requestHeaders"`
	Request         CaptureBody       `json:"request"`
	ResponseHeaders []CaptureHeader   `json:"responseHeaders"`
	Response        CaptureBody       `json:"response"`
	Signature       *CaptureSignature `json:"signature,omitempty"`
	Replayable      bool              `json:"replayable"`
	NotReplayable   string            `json:"notReplayable,omitempty" doc:"Why Replay is off, and what to change."`
	Revealed        bool              `json:"revealed" doc:"Masked values are shown: the caller has the reveal permission and asked for it."`
	Forwards        []CaptureForward  `json:"forwards,omitempty"`
}

// Redaction is the masking lists of one environment.
type Redaction struct {
	Headers map[string]bool // canonical names
	Query   map[string]bool // lower case
}

// RedactionFor reads inspector.redact.* along a chain.
func RedactionFor(cfg *config.Resolver, ch config.Chain) Redaction {
	r := Redaction{Headers: map[string]bool{}, Query: map[string]bool{}}
	for _, h := range strings.Split(SetRedactHeaders.Get(cfg, ch), ",") {
		if h = strings.TrimSpace(h); h != "" {
			r.Headers[http.CanonicalHeaderKey(h)] = true
		}
	}
	for _, q := range strings.Split(SetRedactQuery.Get(cfg, ch), ",") {
		if q = strings.TrimSpace(q); q != "" {
			r.Query[strings.ToLower(q)] = true
		}
	}
	return r
}

// Mask is what a hidden value shows: its length only.
func Mask(v string) string {
	return "•••••••• (" + strconv.Itoa(len(v)) + " characters)"
}

func headers(h http.Header, red Redaction, reveal bool) []CaptureHeader {
	names := make([]string, 0, len(h))
	for k := range h {
		names = append(names, k)
	}
	sort.Strings(names)
	out := []CaptureHeader{}
	for _, k := range names {
		for _, v := range h[k] {
			if red.Headers[http.CanonicalHeaderKey(k)] && !reveal {
				out = append(out, CaptureHeader{Name: k, Value: Mask(v), Masked: true})
			} else {
				out = append(out, CaptureHeader{Name: k, Value: v})
			}
		}
	}
	return out
}

func params(raw string, red Redaction, reveal bool) []CaptureParam {
	out := []CaptureParam{}
	for _, kv := range strings.Split(raw, "&") {
		if kv == "" {
			continue
		}
		k, v, _ := strings.Cut(kv, "=")
		k, _ = url.QueryUnescape(k)
		v, _ = url.QueryUnescape(v)
		if red.Query[strings.ToLower(k)] && !reveal {
			out = append(out, CaptureParam{Name: k, Value: Mask(v), Masked: true})
		} else {
			out = append(out, CaptureParam{Name: k, Value: v})
		}
	}
	return out
}

// View is a recording as shown: masked unless reveal.
func (r *Record) View(red Redaction, reveal, raw bool, now time.Time) CaptureDetail {
	d := CaptureDetail{CaptureSummary: r.Summary(), Host: r.Parts.Host, Remote: r.Parts.Remote, Revealed: reveal,
		Query:          params(r.Parts.Query, red, reveal),
		RequestHeaders: headers(r.Parts.ReqHeader, red, reveal), ResponseHeaders: headers(r.Parts.RespHeader, red, reveal),
		Request:  ShowBody(r.Parts.ReqBody, r.ReqBytes, r.Parts.ReqHeader.Get("Content-Type"), r.Parts.ReqHeader.Get("Content-Encoding")),
		Response: ShowBody(r.Parts.RespBody, r.RespBytes, r.Parts.RespHeader.Get("Content-Type"), r.Parts.RespHeader.Get("Content-Encoding"))}
	if r.Has(FlagStreamed) {
		d.Response.Note = "A stream (" + r.Parts.RespHeader.Get("Content-Type") + "): passed on as it came, its body is not kept."
	}
	if raw {
		d.Request.Raw = base64.StdEncoding.EncodeToString(r.Parts.ReqBody)
	}
	d.Signature = DetectSignature(r.Parts.ReqHeader, r.At, now)
	d.NotReplayable = r.notReplayable()
	d.Replayable = d.NotReplayable == ""
	return d
}

func (r *Record) notReplayable() string {
	switch {
	case r.Has(FlagTruncated):
		return fmt.Sprintf("The body was %d bytes and only %d were kept (inspector.body.max_bytes), so a replay would send something else. Raise the setting to keep whole bodies of future requests.", r.ReqBytes, len(r.Parts.ReqBody))
	case r.Has(FlagIncomplete):
		return "The client left before sending the whole body, so there is no complete request to send again."
	case r.Has(FlagLoop):
		return "This request was stopped at the replay hop limit (inspector.replay.max_hops); replaying it would loop again."
	}
	return ""
}

// ShowBody decodes a kept body for display.
func ShowBody(b []byte, size int64, contentType, encoding string) CaptureBody {
	out := CaptureBody{Size: size, Kept: len(b), Truncated: size > int64(len(b)), Encoding: strings.ToLower(strings.TrimSpace(encoding))}
	if len(b) == 0 {
		out.Kind = "empty"
		return out
	}
	data := b
	switch out.Encoding {
	case "", "identity":
		out.Encoding = ""
	case "gzip", "x-gzip", "deflate", "zstd":
		if dec, err := decode(b, out.Encoding); len(dec) > 0 {
			data, out.Decoded = dec, true
			if err != nil {
				out.Note = "Decoded as far as the kept bytes go (" + err.Error() + ")."
			}
		} else if err != nil {
			out.Note = "Could not decode " + out.Encoding + ": " + err.Error() + "; shown as sent."
		}
	default:
		out.Note = "Encoded with " + out.Encoding + ", which Kild does not decode; shown as sent."
	}
	mt, mp, _ := mime.ParseMediaType(contentType)
	switch {
	case strings.HasPrefix(mt, "multipart/") && mp["boundary"] != "":
		out.Kind = "multipart"
		out.Parts = parts(data, mp["boundary"])
		if len(out.Parts) > 0 {
			return out
		}
		out.Note = strings.TrimSpace(out.Note + " The parts could not be read; shown whole.")
	case mt == "application/x-www-form-urlencoded" && utf8.Valid(data):
		out.Kind, out.Text = "form", string(data)
		out.Form = append(out.Form, params(string(data), Redaction{}, true)...)
		return out
	}
	if !text(data) {
		out.Kind, out.Base64 = "binary", base64.StdEncoding.EncodeToString(data)
		return out
	}
	out.Text = string(data)
	out.Kind = "text"
	if mt == "application/json" || strings.HasSuffix(mt, "+json") || (mt == "" && (data[0] == '{' || data[0] == '[')) {
		out.Kind = "json"
	}
	return out
}

// text reports whether b reads as text: valid UTF-8 without NUL bytes.
func text(b []byte) bool { return utf8.Valid(b) && !bytes.ContainsRune(b, 0) }

func decode(b []byte, enc string) ([]byte, error) {
	var r io.Reader
	switch enc {
	case "gzip", "x-gzip":
		z, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		r = z
	case "deflate":
		r = flate.NewReader(bytes.NewReader(b))
	case "zstd":
		z, err := zstd.NewReader(bytes.NewReader(b), zstd.WithDecoderMaxMemory(maxDecoded))
		if err != nil {
			return nil, err
		}
		defer z.Close()
		r = z
	}
	out, err := io.ReadAll(io.LimitReader(r, maxDecoded))
	if err == nil && len(out) == maxDecoded {
		err = fmt.Errorf("cut at %d MiB decoded", maxDecoded>>20)
	}
	return out, err
}

func parts(b []byte, boundary string) []CaptureBodyPart {
	mr := multipart.NewReader(bytes.NewReader(b), boundary)
	var out []CaptureBodyPart
	for len(out) < 200 {
		p, err := mr.NextPart()
		if err != nil {
			break
		}
		data, _ := io.ReadAll(io.LimitReader(p, maxDecoded))
		bp := CaptureBodyPart{Name: p.FormName(), Filename: p.FileName(), ContentType: p.Header.Get("Content-Type"), Size: len(data)}
		if text(data) {
			bp.Text = string(data)
		} else {
			bp.Base64 = base64.StdEncoding.EncodeToString(data)
		}
		out = append(out, bp)
	}
	return out
}

// DetectSignature names the provider of a signature header and whether a
// replay will be refused for its age. Tolerances are each provider's
// documented default; the receiver may use another.
func DetectSignature(h http.Header, at, now time.Time) *CaptureSignature {
	age := int64(now.Sub(at) / time.Second)
	timed := func(sig *CaptureSignature) *CaptureSignature {
		sig.AgeSeconds = age
		if age > int64(sig.ToleranceSeconds) {
			sig.Note = fmt.Sprintf("%s signs a timestamp and its libraries refuse one older than %s; this one is %s old, so a replay with the original signature will be refused. Sign it again with the endpoint's secret, or relax the check while testing.",
				title(sig.Provider), dur(sig.ToleranceSeconds), dur(int(age)))
		} else {
			sig.Note = fmt.Sprintf("%s signs a timestamp: a replay with the original signature works for %s after the request, then it is refused. Signing again with the secret always works.", title(sig.Provider), dur(sig.ToleranceSeconds))
		}
		return sig
	}
	switch {
	case h.Get("Stripe-Signature") != "":
		return timed(&CaptureSignature{Provider: "stripe", Header: "Stripe-Signature", Timestamped: true, ToleranceSeconds: 300, Resign: true})
	case h.Get("X-Slack-Signature") != "":
		return timed(&CaptureSignature{Provider: "slack", Header: "X-Slack-Signature", Timestamped: true, ToleranceSeconds: 300, Resign: true})
	case h.Get("Webhook-Signature") != "":
		return timed(&CaptureSignature{Provider: "standard", Header: "Webhook-Signature", Timestamped: true, ToleranceSeconds: 300, Resign: true})
	case h.Get("Svix-Signature") != "":
		return timed(&CaptureSignature{Provider: "standard", Header: "Svix-Signature", Timestamped: true, ToleranceSeconds: 300, Resign: true})
	case h.Get("Paddle-Signature") != "":
		return timed(&CaptureSignature{Provider: "paddle", Header: "Paddle-Signature", Timestamped: true, ToleranceSeconds: 5})
	case h.Get("X-Hub-Signature-256") != "" || h.Get("X-Hub-Signature") != "":
		name := "X-Hub-Signature-256"
		if h.Get(name) == "" {
			name = "X-Hub-Signature"
		}
		return &CaptureSignature{Provider: "github", Header: name, Resign: true,
			Note: "GitHub signs the body only, with no timestamp: a replay with the original signature is accepted for as long as the secret is the same."}
	case h.Get("X-Shopify-Hmac-Sha256") != "":
		return &CaptureSignature{Provider: "shopify", Header: "X-Shopify-Hmac-Sha256",
			Note: "Shopify signs the body only: a replay with the original signature is accepted while the secret is the same."}
	case h.Get("X-Twilio-Signature") != "":
		return &CaptureSignature{Provider: "twilio", Header: "X-Twilio-Signature",
			Note: "Twilio signs the full URL with the body: a replay to any other address than the one Twilio called is refused."}
	}
	return nil
}

func title(p string) string {
	switch p {
	case "standard":
		return "The sender (Standard Webhooks)"
	case "github":
		return "GitHub"
	}
	return strings.ToUpper(p[:1]) + p[1:]
}

func dur(sec int) string {
	switch {
	case sec < 120:
		return strconv.Itoa(sec) + " seconds"
	case sec < 7200:
		return strconv.Itoa(sec/60) + " minutes"
	case sec < 2*86400:
		return strconv.Itoa(sec/3600) + " hours"
	}
	return strconv.Itoa(sec/86400) + " days"
}

// Curl is a recording as a curl command against base (the service's
// address or any URL). Values masked in d stay masked: a command built from
// a masked view never holds a secret.
func Curl(d CaptureDetail, base string) string {
	var b strings.Builder
	u := strings.TrimRight(base, "/") + d.Path
	if q := queryString(d.Query); q != "" {
		u += "?" + q
	}
	b.WriteString("curl -X " + d.Method + " " + shellQuote(u))
	skip := []string{"Content-Length", "Connection", "Keep-Alive", "Transfer-Encoding", "Te", "Trailer", "Upgrade", "Proxy-Connection",
		"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "Forwarded", "X-Real-Ip", "Accept-Encoding"}
	decoded := d.Request.Decoded
	for _, h := range d.RequestHeaders {
		name := http.CanonicalHeaderKey(h.Name)
		if slices.Contains(skip, name) || (decoded && name == "Content-Encoding") {
			continue
		}
		b.WriteString(" \\\n  -H " + shellQuote(h.Name+": "+h.Value))
	}
	switch {
	case d.Request.Kind == "empty":
	case d.Request.Kind == "binary" || d.Request.Kind == "multipart" && d.Request.Text == "":
		b.WriteString(" \\\n  --data-binary @body.bin  # binary body: save it from the Webhooks tab (Copy body) first")
	default:
		b.WriteString(" \\\n  --data-binary " + shellQuote(d.Request.Text))
	}
	return b.String()
}

func queryString(ps []CaptureParam) string {
	parts := make([]string, 0, len(ps))
	for _, p := range ps {
		parts = append(parts, url.QueryEscape(p.Name)+"="+url.QueryEscape(p.Value))
	}
	return strings.Join(parts, "&")
}

// shellQuote quotes s for a POSIX shell.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
