// Package wit reads what a WebAssembly component imports and exports out of
// its binary (D363), without compiling or running it. The file may come from
// anyone: nothing is allocated from a count or a size it states, every length
// is checked against what is left, and names are bounded, because they end up
// in messages, logs and the dashboard.
//
// The format is https://github.com/WebAssembly/component-model/blob/main/design/mvp/Binary.md:
// a preamble, then sections (id, size, body). Only the import (10) and export
// (11) sections of the outermost component are read; the rest, nested
// components included, is skipped by its size.
package wit

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxName    = 512     // bytes of one name; WASI's longest is under 100
	maxSection = 4 << 20 // bytes of one import or export section
)

// Component is what a component asks its runner for and what it offers.
type Component struct {
	Imports []string // full names, "wasi:http/types@0.2.12"; types alone are left out, they ask for nothing
	Exports []string
}

// Read reads a component's imports and exports; more than max of either is refused.
func Read(r io.Reader, max int) (*Component, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	var head [8]byte
	if _, err := io.ReadFull(br, head[:]); err != nil {
		return nil, broken("it ends inside its first 8 bytes", err)
	}
	switch string(head[:]) {
	case "\x00asm\x0d\x00\x01\x00":
	case "\x00asm\x01\x00\x00\x00":
		return nil, errors.New("it is a core WebAssembly module, not a component: build for WASI 0.2 (in Rust the target wasm32-wasip2), or wrap the module with `wasm-tools component new`")
	default:
		return nil, errors.New("it does not start like a WebAssembly component of the format Kild reads (version 13): build it with a current toolchain")
	}
	c := &Component{}
	for {
		id, err := br.ReadByte()
		if errors.Is(err, io.EOF) {
			return c, nil
		} else if err != nil {
			return nil, broken("it could not be read", err)
		}
		size, err := uleb(br)
		if err != nil {
			return nil, broken("a section has no valid size", err)
		}
		if id != 10 && id != 11 {
			if n, err := io.CopyN(io.Discard, br, int64(size)); err != nil {
				return nil, broken(fmt.Sprintf("a section of %d bytes ends after %d", size, n), err)
			}
			continue
		}
		if size > maxSection {
			return nil, broken(fmt.Sprintf("its list of imports or exports is %d bytes, over the %d Kild reads", size, maxSection), nil)
		}
		s := &section{r: io.LimitedReader{R: br, N: int64(size)}}
		if id == 10 {
			c.Imports, err = s.names(c.Imports, max, s.importType)
		} else {
			c.Exports, err = s.names(c.Exports, max, s.exportOf)
		}
		if err == nil && s.r.N != 0 {
			err = fmt.Errorf("%d bytes are left over", s.r.N)
		}
		if err != nil {
			return nil, broken("its list of imports or exports is damaged", err)
		}
	}
}

func broken(what string, err error) error {
	if err != nil {
		what += " (" + err.Error() + ")"
	}
	return errors.New("the component cannot be read: " + what + ". The file was damaged or cut short, or a tool wrote it in a format newer than Kild knows: build it again, and update Kild if that does not help")
}

type byteReader interface {
	io.Reader
	io.ByteReader
}

// uleb reads an unsigned LEB128 number of at most 32 bits.
func uleb(r io.ByteReader) (uint32, error) {
	var v uint64
	for i := range 5 {
		b, err := r.ReadByte()
		if err != nil {
			return 0, eof(err)
		}
		v |= uint64(b&0x7f) << (7 * i)
		if b < 0x80 {
			if v > 1<<32-1 {
				break
			}
			return uint32(v), nil
		}
	}
	return 0, errors.New("a number is over 32 bits")
}

func eof(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// section reads one import or export section and never past its end.
type section struct{ r io.LimitedReader }

func (s *section) Read(p []byte) (int, error) { return s.r.Read(p) }

func (s *section) ReadByte() (byte, error) {
	if s.r.N <= 0 {
		return 0, io.ErrUnexpectedEOF
	}
	b, err := s.r.R.(byteReader).ReadByte()
	if err == nil {
		s.r.N--
	}
	return b, eof(err)
}

// names appends the section's names to list. rest reads what follows a name
// and says whether the entry is only a type.
func (s *section) names(list []string, max int, rest func() (typeOnly bool, err error)) ([]string, error) {
	n, err := uleb(s)
	if err != nil {
		return nil, err
	}
	for range n { // ends at the section's end, whatever n says
		name, err := s.name()
		if err != nil {
			return nil, err
		}
		typeOnly, err := rest()
		if err != nil {
			return nil, fmt.Errorf("after %q: %w", name, err)
		}
		if typeOnly {
			continue
		}
		if len(list) >= max {
			return nil, fmt.Errorf("it has more than %d", max)
		}
		list = append(list, name)
	}
	return list, nil
}

// name reads an import or export name with its attributes.
func (s *section) name() (string, error) {
	form, err := s.ReadByte()
	if err != nil {
		return "", err
	}
	if form > 2 {
		return "", fmt.Errorf("a name has the unknown form %d", form)
	}
	name, err := s.str()
	if err != nil || form < 2 {
		return name, err
	}
	n, err := uleb(s)
	if err != nil {
		return "", err
	}
	for range n {
		kind, err := s.ReadByte()
		if err != nil {
			return "", err
		}
		if kind > 2 {
			return "", fmt.Errorf("the name %q has the unknown attribute %d", name, kind)
		}
		v, err := s.str()
		if err != nil {
			return "", err
		}
		if kind == 1 && len(name)+len(v) <= maxName { // the version's end: a:b/c@0.2 and .12
			name += v
		}
	}
	return name, nil
}

func (s *section) str() (string, error) {
	n, err := uleb(s)
	if err != nil {
		return "", err
	}
	if n > maxName || int64(n) > s.r.N {
		return "", fmt.Errorf("a name of %d bytes does not fit", n)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(s, b); err != nil {
		return "", eof(err)
	}
	if !utf8.Valid(b) || strings.ContainsFunc(string(b), func(c rune) bool { return !unicode.IsPrint(c) }) {
		return "", errors.New("a name is not printable text")
	}
	return string(b), nil
}

func (s *section) importType() (bool, error) {
	kind, err := s.ReadByte()
	if err != nil {
		return false, err
	}
	switch kind {
	case 0: // a core module
		if b, err := s.ReadByte(); err != nil {
			return false, err
		} else if b != 0x11 {
			return false, fmt.Errorf("unknown core type %d", b)
		}
		_, err = uleb(s)
	case 1, 4, 5: // a function, a component, an instance
		_, err = uleb(s)
	case 2: // a value: equal to another one, or of a type
		if _, err = s.ReadByte(); err == nil {
			_, err = uleb(s)
		}
	case 3: // a type: equal to another one, or a resource
		b, berr := s.ReadByte()
		if err = berr; err == nil && b == 0 {
			_, err = uleb(s)
		} else if err == nil && b != 1 {
			err = fmt.Errorf("unknown bound %d", b)
		}
	default:
		err = fmt.Errorf("unknown kind %d", kind)
	}
	return kind == 3, err
}

func (s *section) exportOf() (bool, error) {
	sort, err := s.ReadByte()
	if err != nil {
		return false, err
	}
	if sort > 5 {
		return false, fmt.Errorf("unknown kind %d", sort)
	}
	if sort == 0 {
		if _, err := s.ReadByte(); err != nil {
			return false, err
		}
	}
	if _, err := uleb(s); err != nil {
		return false, err
	}
	ascribed, err := s.ReadByte()
	if err != nil {
		return false, err
	}
	switch ascribed {
	case 0:
	case 1:
		if _, err := s.importType(); err != nil {
			return false, err
		}
	default:
		return false, fmt.Errorf("unknown ascription %d", ascribed)
	}
	return sort == 3, nil
}
