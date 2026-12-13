package dr

// Error explains a failed export or import: what happened, why, and how to
// fix it (Cmd is a copyable command). The CLI and the API show it as is.
type Error struct {
	Code string `json:"code"`
	What string `json:"what"`
	Why  string `json:"why,omitempty"`
	Fix  string `json:"fix,omitempty"`
	Cmd  string `json:"command,omitempty"`
	Err  error  `json:"-"`
}

func (e *Error) Error() string {
	s := e.What
	if e.Why != "" {
		s += ": " + e.Why
	}
	if e.Fix != "" {
		s += " " + e.Fix
	}
	if e.Cmd != "" {
		s += " " + e.Cmd
	}
	return s
}

func (e *Error) Unwrap() error { return e.Err }
