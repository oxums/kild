package resp

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// The Redis serialization protocol [resp]: requests are arrays of bulk
// strings (or an inline line), answers one typed value each, in order.
//
// Lengths come from the client, so nothing is allocated for one before its
// bytes arrive and it passed its limit. Before AUTH the limits are Redis's own
// (src/networking.c: "unauthenticated multibulk length", 10 arguments, and
// "unauthenticated bulk length", 16 KiB). After it, an argument over the
// value limit is read and thrown away: the command fails, the connection stays.
//
// [resp]: https://redis.io/docs/latest/develop/reference/protocol-spec/

const (
	preAuthArgs  = 10
	preAuthBulk  = 16 << 10
	protoMaxBulk = 512 << 20 // Redis's proto-max-bulk-len: past it the stream is not Redis
	protoMaxArgs = 1 << 20   // Redis allows 1024*1024 arguments on older versions
	argOverhead  = 64        // what an argument costs besides its bytes, for the command's budget
)

// limits for one command.
type limits struct {
	args    int
	bulk    int  // one argument
	command int  // all of them
	strict  bool // before AUTH: past a limit the connection ends
}

// errProto ends the connection: what follows cannot be read as commands.
type errProto string

func (e errProto) Error() string { return "Protocol error: " + string(e) }

// errTooBig is a command that was read to its end and dropped.
type errTooBig struct {
	name string // the command, when its name was read
	size int    // the argument's or the command's size
	all  bool   // the whole command was over its budget, not one argument
}

func (e *errTooBig) Error() string { return fmt.Sprintf("a command of %d bytes was dropped", e.size) }

type reader struct {
	*bufio.Reader
	n int // bytes read since the last take
}

func (r *reader) line() ([]byte, error) {
	b, err := r.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) {
		return nil, errProto("too big mbulk count or inline request")
	}
	if err != nil {
		return nil, err
	}
	r.n += len(b)
	return bytes.TrimSuffix(b[:len(b)-1], []byte("\r")), nil
}

func (r *reader) length(b []byte, what string) (int, error) {
	n, err := strconv.Atoi(string(b))
	if err != nil {
		return 0, errProto("invalid " + what + " length")
	}
	return n, nil
}

// command reads the next command; an empty one is nil, nil.
func (r *reader) command(l limits) ([][]byte, error) {
	b, err := r.line()
	if err != nil {
		return nil, err
	}
	if len(b) == 0 {
		return nil, nil
	}
	if b[0] != '*' { // inline, as typed into telnet
		if len(b) > l.bulk {
			return nil, errProto("too big inline request")
		}
		out, ok := words(b)
		if !ok {
			return nil, errProto("unbalanced quotes in request")
		}
		if len(out) > 0 { // a web page made to post here, as Redis refuses it
			if n := strings.ToUpper(string(out[0])); n == "POST" || n == "HOST:" || n == "GET" && len(out) == 3 && bytes.HasPrefix(out[2], []byte("HTTP/")) {
				return nil, errProto("this is a Redis address, not a web server")
			}
		}
		return out, nil
	}
	n, err := r.length(b[1:], "multibulk")
	if err != nil {
		return nil, err
	}
	if n <= 0 {
		return nil, nil
	}
	if l.strict && n > l.args {
		return nil, errProto("unauthenticated multibulk length")
	}
	if n > protoMaxArgs {
		return nil, errProto("invalid multibulk length")
	}
	var out [][]byte // grows as arguments arrive, never to a length only announced
	var big *errTooBig
	total := 0
	for range n {
		b, err := r.line()
		if err != nil {
			return nil, noEOF(err)
		}
		if len(b) == 0 || b[0] != '$' {
			return nil, errProto(fmt.Sprintf("expected '$', got %q", string(b[:min(len(b), 1)])))
		}
		size, err := r.length(b[1:], "bulk")
		if err != nil {
			return nil, err
		}
		if size < 0 || size > protoMaxBulk {
			return nil, errProto("invalid bulk length")
		}
		if l.strict && size > l.bulk {
			return nil, errProto("unauthenticated bulk length")
		}
		total += size + argOverhead
		if big == nil && (size > l.bulk || total > l.command) {
			big = &errTooBig{size: size, all: size <= l.bulk}
			if big.all {
				big.size = total
			}
			if len(out) > 0 {
				big.name = string(out[0])
			}
			out = nil
		}
		if big != nil {
			if _, err := io.CopyN(io.Discard, r.Reader, int64(size)); err != nil {
				return nil, noEOF(err)
			}
		} else {
			arg, err := r.bulk(size)
			if err != nil {
				return nil, err
			}
			out = append(out, arg)
		}
		r.n += size
		if end, err := r.line(); err != nil {
			return nil, noEOF(err)
		} else if len(end) != 0 {
			return nil, errProto("invalid bulk length")
		}
	}
	if big != nil {
		return nil, big
	}
	return out, nil
}

// words splits an inline line as Redis does (sds.c sdssplitargs): "..." with
// \n, \r, \t, \b, \a and \xHH, '...' with \', and a space after each. False:
// the quotes do not match.
func words(b []byte) (out [][]byte, ok bool) {
	space := func(c byte) bool { return c == ' ' || c >= '\t' && c <= '\r' }
	for i := 0; ; {
		for i < len(b) && space(b[i]) {
			i++
		}
		if i == len(b) {
			return out, true
		}
		word := []byte{}
		quote := byte(0)
		for ; i < len(b); i++ {
			c := b[i]
			if quote == 0 {
				if space(c) {
					break
				}
				if c == '"' || c == '\'' {
					quote = c
				} else {
					word = append(word, c)
				}
				continue
			}
			if c == quote {
				if i+1 < len(b) && !space(b[i+1]) {
					return nil, false
				}
				quote = 0
				i++
				break
			}
			if c == '\\' && i+1 < len(b) && (quote == '"' || b[i+1] == '\'') {
				i++
				c = b[i]
				if quote == '"' {
					if c == 'x' && i+2 < len(b) {
						if n, err := strconv.ParseUint(string(b[i+1:i+3]), 16, 8); err == nil {
							word = append(word, byte(n))
							i += 2
							continue
						}
					}
					if j := strings.IndexByte("nrtba", c); j >= 0 {
						c = "\n\r\t\b\a"[j]
					}
				}
			}
			word = append(word, c)
		}
		if quote != 0 {
			return nil, false
		}
		out = append(out, word)
	}
}

// bulk reads size bytes, growing with what really arrives.
func (r *reader) bulk(size int) ([]byte, error) {
	const step = 64 << 10
	if size <= step {
		b := make([]byte, size)
		_, err := io.ReadFull(r.Reader, b)
		return b, noEOF(err)
	}
	var b bytes.Buffer
	b.Grow(step)
	_, err := io.CopyN(&b, r.Reader, int64(size))
	return b.Bytes(), noEOF(err)
}

func noEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// writer writes answers in the connection's protocol version.
type writer struct {
	*bufio.Writer
	v3 bool
	n  int // bytes written since the last take
}

func (w *writer) head(t byte, n int64) {
	b := make([]byte, 0, 24)
	b = append(b, t)
	b = strconv.AppendInt(b, n, 10)
	b = append(b, '\r', '\n')
	w.n += len(b)
	_, _ = w.Write(b) // bufio keeps the first error for Flush
}

func (w *writer) raw(s string) {
	w.n += len(s)
	_, _ = w.WriteString(s)
}

var oneLine = strings.NewReplacer("\r", " ", "\n", " ")

func (w *writer) simple(s string) { w.raw("+" + s + "\r\n") }
func (w *writer) fail(s string)   { w.raw("-" + oneLine.Replace(s) + "\r\n") }
func (w *writer) integer(n int64) { w.head(':', n) }
func (w *writer) array(n int)     { w.head('*', int64(n)) }
func (w *writer) str(s string)    { w.head('$', int64(len(s))); w.raw(s); w.raw("\r\n") }
func (w *writer) boolInt(b bool) {
	if b {
		w.integer(1)
	} else {
		w.integer(0)
	}
}

func (w *writer) bulk(b []byte) {
	w.head('$', int64(len(b)))
	w.n += len(b)
	_, _ = w.Write(b)
	w.raw("\r\n")
}

func (w *writer) null() {
	if w.v3 {
		w.raw("_\r\n")
	} else {
		w.raw("$-1\r\n")
	}
}

// dict starts a map of n pairs: a flat array in RESP2.
func (w *writer) dict(n int) {
	if w.v3 {
		w.head('%', int64(n))
	} else {
		w.array(2 * n)
	}
}

// push starts an out-of-band message of n values: an array in RESP2.
func (w *writer) push(n int) {
	if w.v3 {
		w.head('>', int64(n))
	} else {
		w.array(n)
	}
}
