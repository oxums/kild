package terminal

// oscFilter drops the operating-system commands that reach outside the
// terminal (docs/06-networking.md "web terminal"): OSC 52 writes the
// clipboard, OSC 8 makes links that a click would follow. Everything else
// passes untouched. It keeps state across chunks, since a sequence can be
// split anywhere.
type oscFilter struct {
	state   int    // 0 text, 1 after ESC, 2 reading the OSC number, 3 dropping, 4 dropping after ESC
	pending []byte // ESC ] and digits held until we know the command
}

const maxOSCNumber = 8 // longer numbers are not ones we drop: pass them through

func (f *oscFilter) Write(in []byte) []byte {
	out := make([]byte, 0, len(in))
	for _, c := range in {
		switch f.state {
		case 0:
			if c == 0x1b {
				f.state, f.pending = 1, append(f.pending[:0], c)
				continue
			}
			out = append(out, c)
		case 1:
			if c == ']' {
				f.state, f.pending = 2, append(f.pending, c)
				continue
			}
			out = append(out, f.pending...)
			f.pending = f.pending[:0]
			f.state = 0
			if c == 0x1b {
				f.state, f.pending = 1, append(f.pending, c)
				continue
			}
			out = append(out, c)
		case 2:
			switch {
			case c >= '0' && c <= '9' && len(f.pending) < 2+maxOSCNumber:
				f.pending = append(f.pending, c)
			case c == ';' && (string(f.pending[2:]) == "52" || string(f.pending[2:]) == "8"):
				f.state, f.pending = 3, f.pending[:0]
			default:
				out = append(out, f.pending...)
				f.pending = f.pending[:0]
				f.state = 0
				if c == 0x1b {
					f.state, f.pending = 1, append(f.pending, c)
					continue
				}
				out = append(out, c)
			}
		case 3: // inside a dropped sequence: ends with BEL or ESC \
			switch c {
			case 0x07:
				f.state = 0
			case 0x1b:
				f.state = 4
			}
		case 4:
			if c == '\\' {
				f.state = 0
			} else if c != 0x1b {
				f.state = 3
			}
		}
	}
	return out
}
