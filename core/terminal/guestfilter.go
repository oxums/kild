package terminal

import (
	"slices"
	"strings"
)

// guestFilter is the output filter of shared terminals (D402). Whoever claims
// a guest's session has the guest's output replayed into their own terminal,
// so what a terminal does beyond drawing is let through by an allow list:
// OSC only for titles, colours, the directory and prompt marks, and no DCS,
// APC, PM or SOS strings, no title report (CSI 21 t: a title that is typed
// back into the shell, CVE-2003-0063), no DECRQSS (CVE-2008-2383). C1 controls
// count like their ESC forms; a UTF-8 terminal reads them as C2 80 to C2 9F
// (https://dgl.cx/term, CWE-150). It keeps state across chunks.
//
// With replay set it also drops the questions a terminal answers (device
// attributes, cursor position, modes): they were asked and answered once, and
// the answers would be typed into the shell of whoever reads the replay.
type guestFilter struct {
	replay bool
	state  int
	seq    []byte // the sequence read so far, in its ESC form
	c1     bool   // the last byte was C2
	utf8   int    // continuation bytes still to come: 80 to 9F among them are text
}

const (
	gfText   = iota
	gfEsc    // after ESC
	gfInter  // ESC and intermediates (charset selection)
	gfCSI    // CSI parameters
	gfOSC    // an OSC held until it ends or grows too long
	gfDrop   // inside a dropped string
	gfDropST // inside a dropped string, after ESC
	gfOSCST  // inside an OSC, after ESC
)

// maxGuestSeq bounds what is held back: longer sequences are dropped.
const maxGuestSeq = 4096

// guestOSC are the operating system commands that only draw or inform.
var guestOSC = map[string]bool{"0": true, "1": true, "2": true, "4": true, "7": true, "10": true, "11": true, "12": true,
	"104": true, "110": true, "111": true, "112": true, "133": true}

func (f *guestFilter) Write(in []byte) []byte {
	out := make([]byte, 0, len(in))
	for _, c := range in {
		if f.c1 {
			f.c1 = false
			if c >= 0x80 && c <= 0x9f { // a C1 control: ESC and c-0x40
				out = f.step(out, 0x1b)
				out = f.step(out, c-0x40)
				continue
			}
			out = f.step(out, 0xc2)
			if c >= 0xa0 && c <= 0xbf {
				out = f.step(out, c)
				continue
			}
		}
		switch {
		case f.utf8 > 0 && c >= 0x80 && c <= 0xbf:
			f.utf8--
		case c == 0xc2:
			f.c1, f.utf8 = true, 0
			continue
		case c >= 0xc3 && c <= 0xdf:
			f.utf8 = 1
		case c >= 0xe0 && c <= 0xef:
			f.utf8 = 2
		case c >= 0xf0 && c <= 0xf4:
			f.utf8 = 3
		case c >= 0x80 && c <= 0x9f: // a bare C1 byte: a terminal that is not in UTF-8 mode obeys it
			f.utf8 = 0
			out = f.step(out, 0x1b)
			out = f.step(out, c-0x40)
			continue
		default:
			f.utf8 = 0
		}
		out = f.step(out, c)
	}
	return out
}

func (f *guestFilter) step(out []byte, c byte) []byte {
	if c == 0x18 || c == 0x1a { // CAN and SUB end any sequence
		f.state, f.seq = gfText, f.seq[:0]
		return out
	}
	switch f.state {
	case gfText:
		switch {
		case c == 0x1b:
			f.state, f.seq = gfEsc, append(f.seq[:0], c)
		case c == 0x05 && f.replay: // ENQ asks for the answerback
		default:
			out = append(out, c)
		}
	case gfEsc, gfInter:
		switch {
		case c == 0x1b: // starts anew: letting it through as an end would hide the next sequence
			f.state, f.seq = gfEsc, append(f.seq[:0], c)
		case c < 0x20: // terminals run controls inside a sequence
			out = append(out, c)
		case c == 0x7f:
		case c >= 0x80 || len(f.seq) > maxGuestSeq:
			out, f.state = append(out, c), gfText
		case c <= 0x2f:
			f.state, f.seq = gfInter, append(f.seq, c)
		case f.state == gfInter: // charsets and line sizes; not ESC % (leaves UTF-8) or ESC SP (8-bit answers)
			if strings.IndexByte("()*+-./#", f.seq[1]) >= 0 {
				out = append(append(out, f.seq...), c)
			}
			f.state = gfText
		case c == '[':
			f.state, f.seq = gfCSI, append(f.seq, c)
		case c == ']':
			f.state, f.seq = gfOSC, append(f.seq, c)
		case c == 'P' || c == 'X' || c == '^' || c == '_':
			f.state = gfDrop
		case c == 'Z' && f.replay: // DECID
			f.state = gfText
		default:
			out, f.state = append(append(out, f.seq...), c), gfText
		}
	case gfCSI:
		switch {
		case c == 0x1b: // cut short: a new sequence starts
			f.state, f.seq = gfEsc, append(f.seq[:0], c)
		case c < 0x20:
			out = append(out, c)
		case c == 0x7f:
		case c >= 0x80:
			out, f.state = append(out, c), gfText
		case len(f.seq) > maxGuestSeq:
			f.state = gfText
		default:
			f.seq = append(f.seq, c)
			if c >= 0x40 && c <= 0x7e {
				if f.allowedCSI() {
					out = append(out, f.seq...)
				}
				f.state = gfText
			}
		}
	case gfOSC:
		switch {
		case c == 0x07:
			out, f.state = f.osc(out), gfText
		case c == 0x1b:
			f.state = gfOSCST
		case c < 0x20: // what a control does inside a string differs between terminals
		case len(f.seq) > maxGuestSeq:
			f.state = gfDrop
		default:
			f.seq = append(f.seq, c)
		}
	case gfOSCST:
		if c == '\\' {
			out, f.state = f.osc(out), gfText
			return out
		}
		f.state, f.seq = gfEsc, append(f.seq[:0], 0x1b) // ESC ends the string; what follows starts anew
		return f.step(out, c)
	case gfDrop:
		switch c {
		case 0x07: // xterm ends only OSC with BEL, others all strings: ending here can only show more text
			f.state = gfText
		case 0x1b:
			f.state = gfDropST
		}
	case gfDropST:
		if c == '\\' {
			f.state = gfText
			return out
		}
		f.state, f.seq = gfEsc, append(f.seq[:0], 0x1b)
		return f.step(out, c)
	}
	return out
}

// osc passes a complete OSC of the allow list, always ended with BEL.
func (f *guestFilter) osc(out []byte) []byte {
	body := string(f.seq[2:])
	num, rest := body, ""
	for i := range len(body) {
		if body[i] == ';' {
			num, rest = body[:i], body[i+1:]
			break
		}
	}
	if !guestOSC[num] {
		return out
	}
	if f.replay && slices.Contains(strings.Split(rest, ";"), "?") { // asks for a colour
		return out
	}
	return append(append(out, f.seq...), 0x07)
}

// replayCSI are the control sequences of a replay, by private prefix and
// intermediates: they draw or set a mode. Everything a terminal answers is not here.
var replayCSI = map[string]string{"": "@ABCDEFGHIJKLMPSTXZ`abdefghlmrsu", "?": "hlJKsr", ">": "mu", "<": "u", "=": "u", " ": "q", "!": "p", "\"": "q"}

func (f *guestFilter) allowedCSI() bool {
	final, params := f.seq[len(f.seq)-1], string(f.seq[2:len(f.seq)-1])
	if final == 't' || final == 'i' { // window operations (move, resize, report the title), printing
		return false
	}
	if !f.replay {
		return true
	}
	kind := strings.TrimLeft(params, "0123456789;:")
	if kind != "" && kind[0] >= '<' && kind[0] <= '?' { // a private prefix; what follows are parameters and intermediates
		kind = kind[:1] + strings.TrimLeft(kind[1:], "0123456789;:")
	}
	return strings.IndexByte(replayCSI[kind], final) >= 0
}

// replayFilter cleans kept output for another person's terminal. A sequence
// cut off at the end is left out.
func replayFilter(b []byte) []byte {
	for i := 0; i < 3 && len(b) > 0 && b[0] >= 0x80 && b[0] <= 0xbf; i++ {
		b = b[1:] // the buffer starts in the middle of a character
	}
	return (&guestFilter{replay: true}).Write(b)
}
