// Package envelope reads what Sentry's SDKs send: an envelope, or the bare
// event of the older store address. Only the documented format is used, none
// of Sentry's code.
//
// The addresses are open to the internet, so everything here has a limit
// before it is read: the body as it was sent, what comes out of it unpacked,
// the event, and how many entries of each list are looked at. Bugsink unpacked
// first and counted later, and a few kilobytes of Brotli took its memory
// (CVE-2025-64508); it also used the event's id as a file name.
//
// Sources: Sentry's developer documentation on envelopes, authentication,
// event payloads and rate limits.
package envelope

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

var (
	// ErrTooLarge: the envelope or its event is over a limit.
	ErrTooLarge = errors.New("too large")
	// ErrBroken: this is not an envelope.
	ErrBroken = errors.New("not an envelope")
	// ErrEncoding: the body is packed in a way Kild does not know.
	ErrEncoding = errors.New("unknown Content-Encoding")
)

// maxWindow is the most a decoder may look back, and so what it holds in memory at once: Brotli's largest
// window without its "large window" mode, which the decoder refuses.
const maxWindow = 16 << 20

// Unpack undoes a Content-Encoding and stops at max bytes. It never holds more than its window.
func Unpack(encoding string, body io.Reader, max int64) (io.Reader, func(), error) {
	done := func() {}
	r := body
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "identity":
	case "gzip", "x-gzip":
		z, err := gzip.NewReader(body)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: the body is no gzip: %v", ErrBroken, err)
		}
		r = z
	case "deflate":
		z, err := zlib.NewReader(body)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: the body is no deflate: %v", ErrBroken, err)
		}
		r = z
	case "br":
		r = brotli.NewReader(body)
	case "zstd":
		z, err := zstd.NewReader(body, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true), zstd.WithDecoderMaxWindow(maxWindow), zstd.WithDecoderMaxMemory(uint64(max)+maxWindow)) //nolint:gosec // not negative
		if err != nil {
			return nil, nil, fmt.Errorf("%w: the body is no zstd: %v", ErrBroken, err)
		}
		r, done = z, z.Close
	default:
		return nil, nil, fmt.Errorf("%w: %.40q", ErrEncoding, encoding)
	}
	return &capped{r: r, left: max}, done, nil
}

// capped fails at the limit, where io.LimitReader would look like the end.
type capped struct {
	r    io.Reader
	left int64
}

func (c *capped) Read(p []byte) (int, error) {
	if c.left < 0 {
		return 0, ErrTooLarge
	}
	if int64(len(p)) > c.left+1 {
		p = p[:c.left+1]
	}
	n, err := c.r.Read(p)
	if c.left -= int64(n); c.left < 0 {
		return n, ErrTooLarge
	}
	return n, err
}

// Envelope is what one request brought.
type Envelope struct {
	ID     text   // of the event: PHP's SDK says it only here
	DSN    string // from its first line; a tunnel sends the key only there
	SentAt string // by the clock of the sender
	Event  []byte // JSON; nil: none
	Others int    // items Kild does not keep: transactions, sessions, replays, attachments …
}

// maxItems of an envelope are looked at. SDKs send a handful, and a hundred bytes of Brotli can be millions.
const maxItems = 100

type header struct {
	ID     text   `json:"event_id"`
	DSN    text   `json:"dsn"`
	SentAt text   `json:"sent_at"`
	Type   text   `json:"type"`
	Length *int64 `json:"length"`
}

// maxFirst is how long an envelope's first line may be for a sender who shows no key anywhere else.
const maxFirst = 16 << 10

// DSN reads no more than the first line of an envelope that is still packed, and returns the DSN in it. It is for
// requests that show no key before their body: nothing of them is worth reading on without one.
func DSN(encoding string, body io.Reader) (string, error) {
	r, done, err := Unpack(encoding, body, maxFirst)
	if err != nil {
		return "", err
	}
	defer done()
	var line []byte
	for buf := make([]byte, 1024); ; {
		n, err := r.Read(buf)
		if i := bytes.IndexByte(buf[:n], '\n'); i >= 0 {
			line = append(line, buf[:i]...)
			break
		}
		line = append(line, buf[:n]...)
		if errors.Is(err, io.EOF) {
			break
		}
		if errors.Is(err, ErrTooLarge) {
			return "", fmt.Errorf("%w: its first line is longer than %d bytes", ErrBroken, maxFirst)
		}
		if err != nil {
			return "", fmt.Errorf("%w: %v", ErrBroken, err)
		}
	}
	var h header
	if json.Unmarshal(line, &h) != nil {
		return "", fmt.Errorf("%w: its first line is no JSON object", ErrBroken)
	}
	return string(h.DSN), nil
}

// Read reads an unpacked envelope. maxEvent bounds its event, and every line and item without a length.
func Read(b []byte, maxEvent int) (*Envelope, error) {
	line, rest, _ := bytes.Cut(b, []byte("\n"))
	var h header
	if len(line) > maxEvent || json.Unmarshal(line, &h) != nil {
		return nil, fmt.Errorf("%w: its first line is no JSON object", ErrBroken)
	}
	e := &Envelope{ID: h.ID, DSN: string(h.DSN), SentAt: string(h.SentAt)}
	for n := 0; len(rest) > 0; n++ {
		if n == maxItems {
			return nil, fmt.Errorf("%w: the envelope has more than %d items", ErrTooLarge, maxItems)
		}
		line, rest, _ = bytes.Cut(rest, []byte("\n"))
		if len(bytes.TrimSpace(line)) == 0 { // the last newline, or one too many
			continue
		}
		h = header{}
		if len(line) > maxEvent || json.Unmarshal(line, &h) != nil {
			return nil, fmt.Errorf("%w: an item's first line is no JSON object", ErrBroken)
		}
		var item []byte
		if h.Length != nil {
			n := *h.Length
			if n < 0 || n > int64(len(rest)) {
				return nil, fmt.Errorf("%w: an item says it has %d bytes, and %d follow", ErrBroken, n, len(rest))
			}
			item, rest = rest[:n], rest[n:]
			if len(rest) > 0 {
				if rest[0] != '\n' {
					return nil, fmt.Errorf("%w: an item is longer than its length says", ErrBroken)
				}
				rest = rest[1:]
			}
		} else {
			item, rest, _ = bytes.Cut(rest, []byte("\n"))
		}
		if h.Type != "event" || e.Event != nil { // at most one, says the format
			e.Others++
			continue
		}
		if len(item) > maxEvent {
			return nil, fmt.Errorf("%w: the event has %d bytes", ErrTooLarge, len(item))
		}
		e.Event = item
	}
	return e, nil
}

// Key is the public key a request brings along: in the query, as browsers send it to do without a
// preflight, or in a header. Empty: none, look at the DSN in the envelope.
func Key(r *http.Request) string {
	if k := r.URL.Query().Get("sentry_key"); k != "" {
		return k
	}
	for _, name := range []string{"X-Sentry-Auth", "Authorization"} {
		v := r.Header.Get(name)
		scheme, rest, _ := strings.Cut(v, " ")
		if !strings.EqualFold(scheme, "Sentry") {
			continue
		}
		for _, part := range strings.Split(rest, ",") {
			if k, v, _ := strings.Cut(strings.TrimSpace(part), "="); k == "sentry_key" {
				return strings.TrimSpace(v)
			}
		}
	}
	return ""
}

// KeyOf is the public key in a DSN.
func KeyOf(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil || u.User == nil {
		return ""
	}
	return u.User.Username()
}
